package guestfirmware

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"
)

// The framing of the host<->guest control channel: length-prefixed JSON request/response over any
// io.ReadWriteCloser (a net.Pipe in tests, a virtio-serial port in the guest). It is the guest
// link's only transport, and it lives in the firmware, the half of the protocol the image bakes:
// the pushed agent layers its own verbs on this framing and never redefines it.

const maxFrame = 8 << 20 // 8 MiB cap so a corrupt length prefix can't allocate wildly

type request struct {
	ID      uint64          `json:"id"`
	Verb    string          `json:"verb"`
	Payload json.RawMessage `json:"payload,omitempty"`
}

// cancelRequest is the payload of VerbCancel: the id of the request to stop.
type cancelRequest struct {
	ID uint64 `json:"id"`
}

type response struct {
	ID      uint64          `json:"id"`
	Error   string          `json:"error,omitempty"`
	Payload json.RawMessage `json:"payload,omitempty"`
}

// ringID is the one frame the guest writes unasked: a response with this id and nothing in it,
// the guest saying it has something for the host to come and take. The host's ids start from
// the clock (NewConn), so no call ever waits on it, and a host that does not know the ring drops
// it like any reply nothing waits on. It carries nothing, so a second ring while one waits is
// the same ring, and what the host does about it is an ordinary call.
const ringID = 0

func writeFrame(w io.Writer, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if len(b) > maxFrame {
		return fmt.Errorf("guestfirmware: frame too large (%d bytes)", len(b))
	}
	// One Write for header+payload: two Writes could tear a frame if the channel is closed
	// between them (Conn.Call's liveness rule closes it under concurrent calls),
	// byte-desyncing the peer (which frame-level resync can't recover). A single small write
	// lands whole, so a dropped session leaves at most a *complete* stale frame -- skippable by id.
	frame := make([]byte, 4+len(b))
	binary.BigEndian.PutUint32(frame[:4], uint32(len(b)))
	copy(frame[4:], b)
	_, err = w.Write(frame)
	return err
}

func readFrame(r io.Reader, v any) error {
	var hdr [4]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return err
	}
	n := binary.BigEndian.Uint32(hdr[:])
	if n > maxFrame {
		return fmt.Errorf("guestfirmware: frame too large (%d bytes)", n)
	}
	b := make([]byte, n)
	if _, err := io.ReadFull(r, b); err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

// Conn is the host end: calls multiplexed over the single stream, matched to their replies
// by id. Any number may be in flight; the guest answers them in whatever order it serves them.
//
// A call's deadline abandons that call -- its reply, if it ever comes, is dropped, and the
// guest is told to stop it (VerbCancel), so a hung act does not hold the guest's act lane --
// and leaves the channel up for everything else, with one exception that is the liveness rule:
// missLimit calls unanswered at their deadlines within missWindow close the channel, so the host
// re-dials (which restarts the guest agent, as every new connection does) and, failing that,
// climbs the recovery ladder. One unanswered call is never enough, whatever else did or did not
// answer meanwhile: a handler that waits on something outside the agent -- an in-guest HTTP
// probe of an app that is slow to answer -- leaves every call in flight unanswered at once, and
// a slow app is not a dead guest. A guest that answers nothing misses every call it is sent and
// is closed within a few status cycles; one whose handlers have all wedged behind a frame loop
// that still runs is closed the same way, which a rule keyed on "any frame arrived" would not do.
type Conn struct {
	rw io.ReadWriteCloser
	// wmu serialises frames onto the stream: writeFrame is one Write, but two of them must
	// not interleave.
	wmu sync.Mutex
	// mu guards everything below.
	mu      sync.Mutex
	nextID  uint64
	pending map[uint64]chan response
	// misses are the calls the liveness rule above counts: sent, and unanswered at their
	// deadlines, newest last. alive says whether any frame has ever arrived, because the rule
	// applies only to a connection that has proven itself once.
	misses []miss
	alive  bool
	// readErr is why the reader stopped; set once, after which every call fails with it.
	// closedFor is why the liveness rule closed the stream, set just before it does, so the
	// reader reports the rule's reason (the verbs left unanswered) and not the closed socket.
	readErr   error
	closedFor error
	readDone  chan struct{}
	readOnce  sync.Once
	// rings holds the guest's ring until the host comes for it: room for one, because a ring
	// carries nothing and two waiting are one.
	rings chan struct{}
}

// The liveness rule's numbers: three calls unanswered at their deadlines within a minute. A
// status cycle's calls share their deadlines, so a guest that answers nothing misses one or two
// calls a cycle and is closed within two or three cycles.
const (
	missLimit  = 3
	missWindow = time.Minute
)

// miss is one call the liveness rule counted: when its deadline passed, and its verb, which
// the closing error names.
type miss struct {
	at   time.Time
	verb string
}

// NewConn wraps a stream in a host-side Conn. Request ids start from the wall clock, not 1,
// because the stream outlives the process at both ends: QEMU keeps the guest port open across a
// host re-dial, so an agent killed mid-call leaves its reply in the channel for its successor to
// read. A reply whose id nothing waits on is dropped, which separates two sessions only while
// their ids differ, and ids restarting at 1 collide on the one frame every session has, the reply
// to its hello. A clock base makes a later session's ids strictly greater than an earlier one's,
// so a leftover frame is decidably stale rather than coincidentally distinguishable.
func NewConn(rw io.ReadWriteCloser) *Conn {
	return &Conn{rw: rw, nextID: uint64(time.Now().UnixNano()), pending: map[uint64]chan response{}, readDone: make(chan struct{}), rings: make(chan struct{}, 1)}
}

// Rings is the guest's rings, read from the first call on: something waits in its outbox.
func (c *Conn) Rings() <-chan struct{} { return c.rings }

// reader is the one goroutine that reads the stream, started by the first call. Every frame
// goes to the call waiting on its id, or nowhere: a reply to an abandoned call, or one left by
// a previous session, is dropped. A ring is handed on without waiting: the reader never blocks
// on anything but the stream, or every reply would wait behind it. It ends on the first read
// error, failing every pending call.
func (c *Conn) reader() {
	for {
		var resp response
		err := readFrame(c.rw, &resp)
		if err == nil && resp.ID == ringID {
			// No answer, so no proof for the liveness rule that the guest answers.
			select {
			case c.rings <- struct{}{}:
			default:
			}
			continue
		}
		c.mu.Lock()
		if err != nil {
			c.readErr = err
			if c.closedFor != nil {
				c.readErr = c.closedFor
			}
			for id, ch := range c.pending {
				delete(c.pending, id)
				close(ch)
			}
			c.mu.Unlock()
			close(c.readDone)
			return
		}
		c.alive = true
		if ch, ok := c.pending[resp.ID]; ok {
			delete(c.pending, resp.ID)
			ch <- resp
		}
		c.mu.Unlock()
	}
}

func (c *Conn) Call(ctx context.Context, verb string, arg, reply any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	var payload json.RawMessage
	if arg != nil {
		b, err := json.Marshal(arg)
		if err != nil {
			return err
		}
		payload = b
	}
	c.readOnce.Do(func() { go c.reader() })

	c.mu.Lock()
	if c.readErr != nil {
		c.mu.Unlock()
		return channelDown(ctx, c.readErr)
	}
	c.nextID++
	id := c.nextID
	ch := make(chan response, 1)
	c.pending[id] = ch
	c.mu.Unlock()

	c.wmu.Lock()
	err := writeFrame(c.rw, request{ID: id, Verb: verb, Payload: payload})
	c.wmu.Unlock()
	if err != nil {
		c.abandon(id)
		_ = c.rw.Close() // a stream that will not take a frame is not a channel
		return channelDown(ctx, err)
	}

	select {
	case resp, ok := <-ch:
		if !ok {
			c.mu.Lock()
			rerr := c.readErr
			c.mu.Unlock()
			return channelDown(ctx, rerr)
		}
		if resp.Error != "" {
			return errors.New(resp.Error)
		}
		if reply != nil && len(resp.Payload) > 0 {
			return json.Unmarshal(resp.Payload, reply)
		}
		return nil
	case <-ctx.Done():
		c.abandon(id)
		c.mu.Lock()
		alive := c.alive
		var down []miss
		if alive && errors.Is(ctx.Err(), context.DeadlineExceeded) {
			down = c.missed(verb, time.Now())
		}
		c.mu.Unlock()
		switch {
		case down != nil:
			// The liveness rule: missLimit calls unanswered within missWindow, on a connection
			// that used to answer. Close, so the reader ends and the host re-dials; the error
			// carries the timeout, the dead channel and the verbs that went unanswered -- and so
			// does every call the close fails, the reader's error being this reason.
			c.mu.Lock()
			c.closedFor = errors.New(missedVerbs(down))
			c.mu.Unlock()
			_ = c.rw.Close()
			return fmt.Errorf("%w: %w (%s)", ErrChannelDown, ctx.Err(), missedVerbs(down))
		case !alive:
			// Nothing has ever arrived here: not a guest that stopped answering but one that
			// has not answered yet -- the handshake's case, where the guest agent may be
			// between an EOF and its restart and the request written meanwhile is lost with
			// the port it held. The caller decides; sending again on this same connection is
			// what reaches the agent that opens the port next.
			return ctx.Err()
		default:
			// This call's own deadline (or its caller's cancel, which the rule never counts):
			// the channel stays up, and the guest is told to stop the request.
			c.cancel(id)
			return ctx.Err()
		}
	}
}

// missed counts one call unanswered at its deadline, drops the ones older than missWindow, and
// returns the window's misses when they reach missLimit -- the liveness rule's verdict -- or
// nil. Called with c.mu held.
func (c *Conn) missed(verb string, now time.Time) []miss {
	keep := c.misses[:0]
	for _, m := range c.misses {
		if now.Sub(m.at) < missWindow {
			keep = append(keep, m)
		}
	}
	c.misses = append(keep, miss{at: now, verb: verb})
	if len(c.misses) < missLimit {
		return nil
	}
	return append([]miss(nil), c.misses...)
}

// missedVerbs names what went unanswered, for the error that closes the channel.
func missedVerbs(ms []miss) string {
	verbs := make([]string, len(ms))
	for i, m := range ms {
		verbs[i] = m.verb
	}
	return fmt.Sprintf("%d calls unanswered within %s: %s", len(ms), missWindow, strings.Join(verbs, ", "))
}

// cancel tells the guest to stop the request with this id: fire-and-forget, its own id, its
// reply dropped by the reader like any other reply nothing waits on. An older firmware answers
// "unknown verb", which costs the same nothing. A write error here is the stream going away,
// which the reader reports on its own.
func (c *Conn) cancel(id uint64) {
	payload, _ := json.Marshal(cancelRequest{ID: id})
	c.mu.Lock()
	c.nextID++
	cid := c.nextID
	c.mu.Unlock()
	c.wmu.Lock()
	_ = writeFrame(c.rw, request{ID: cid, Verb: VerbCancel, Payload: payload})
	c.wmu.Unlock()
}

// abandon forgets a call: its reply, if one comes, is dropped by the reader.
func (c *Conn) abandon(id uint64) {
	c.mu.Lock()
	delete(c.pending, id)
	c.mu.Unlock()
}

func (c *Conn) Close() error { return c.rw.Close() }

// ctxOr prefers the context's error (cancel/deadline) over the I/O error it caused
// -- e.g. the "closed pipe" from the channel being closed on a timeout.
func ctxOr(ctx context.Context, err error) error {
	if cerr := ctx.Err(); cerr != nil {
		return cerr
	}
	return err
}

// ErrChannelDown marks a transport-level failure of the control channel: a write or read
// failed, or the guest left too many calls unanswered (Conn's liveness rule). The host re-dials
// on it (host.Run's reconnect loop). A *verb* error -- the guest ran the request and returned an
// error string -- is not this: the round-trip completed, the channel is fine, so callers see
// the plain error and keep using the connection. Nor is a deadline on one call short of the
// rule: that is the call's own context.DeadlineExceeded, and the channel stays up. When the
// liveness rule does close it, the error wraps *both*, so a bounded op still sees its timeout
// while the observe loop sees the dead channel.
var ErrChannelDown = errors.New("guestfirmware: control channel down")

func channelDown(ctx context.Context, err error) error {
	return fmt.Errorf("%w: %w", ErrChannelDown, ctxOr(ctx, err))
}

// ServeFrames is the guest end: read requests, dispatch each to d in its own goroutine, write
// responses as they complete, until the connection closes (returns nil on EOF) or ctx is done.
//
// Two lanes. A verb for which act reports true takes the one act mutex, so acts run one at a time
// in arrival order: a pull, a converge, a format, a ring write never interleave. Every other verb
// runs at once beside whatever act is in flight (the handshake, a status read, a health probe, the
// host's push of an alert copy all answer while an install pulls its image), which is what lets
// the host tell a slow guest from a dead one. The host matches replies by id, so answering out of
// order is the protocol working, not a fault.
//
// ⚠️ Cancellation closes the connection here, and only between replies. The blocking read on a
// virtio-serial port cannot be interrupted by a context, so something has to close the port out
// from under it. Closing it the instant ctx is done would lose the in-flight replies, and for
// `os.poweroff` the reply lost is always the one the host waits on: the shutdown that verb starts
// is what SIGTERMs this process, so the race is the guaranteed outcome, not a rare interleaving.
// A lost reply reads as EOF, indistinguishable from a crashed agent, and the host escalates to the
// ACPI power button on a guest that did exactly as it was asked. So the close waits for every
// reply owed (each handler holds the connection open for its run; the close takes it from all of
// them at once) and nothing after it: the loop reads no further request once ctx is done, so the
// wait is bounded by what was in flight. An act keeps running to its end whether the host is
// listening or not, and the caller's own exit deadline remains the backstop for a handler that
// never returns.
//
// An act stops early only if the host cancels it: VerbCancel names a request in flight, and the
// loop handles it here, never d. The request's context is cancelled, exec.CommandContext kills its
// child, the handler returns, and whatever it held (the act mutex above all) is free again. The
// host sends it when a deadline abandons a call on a guest that is still answering (Conn.Call);
// it keeps a hung act from holding the guest's act lane until the next restart. A cancel for an
// id nothing is running is a no-op, answered like any other request so the host's Conn can drop
// the reply.
//
// The one frame written unasked is the ring (ringID), one for each receive on ring (nil for
// none): written between replies like any of them.
func ServeFrames(ctx context.Context, rw io.ReadWriteCloser, d DispatchFunc, act func(verb string) bool, ring <-chan struct{}) error {
	var (
		open    sync.RWMutex   // held (read) by every handler for its run; taken (write) to close
		writing sync.Mutex     // one reply on the stream at a time
		acting  sync.Mutex     // one act at a time
		wg      sync.WaitGroup // every handler, so the return waits for them
		// inflight is the cancel for every request still being handled, by id, for VerbCancel.
		inflightMu sync.Mutex
		inflight   = map[uint64]context.CancelFunc{}
	)
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
		case <-done:
			return
		}
		open.Lock() // let every answer owed reach the host
		rw.Close()
		open.Unlock()
	}()
	if ring != nil {
		go func() {
			for {
				select {
				case <-ring:
				case <-ctx.Done():
					return
				case <-done:
					return
				}
				// Holding open, as a handler does, so the close waits for a ring being written.
				open.RLock()
				writing.Lock()
				_ = writeFrame(rw, response{ID: ringID})
				writing.Unlock()
				open.RUnlock()
			}
		}()
	}
	defer wg.Wait()

	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		var req request
		if err := readFrame(rw, &req); err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrClosedPipe) {
				return nil
			}
			return err
		}
		hctx, hcancel := context.WithCancel(ctx)
		inflightMu.Lock()
		inflight[req.ID] = hcancel
		inflightMu.Unlock()
		wg.Add(1)
		go func(req request) {
			defer wg.Done()
			defer func() {
				inflightMu.Lock()
				delete(inflight, req.ID)
				inflightMu.Unlock()
				hcancel()
			}()
			open.RLock()
			defer open.RUnlock()
			if req.Verb == VerbCancel {
				var c cancelRequest
				if err := json.Unmarshal(req.Payload, &c); err == nil {
					inflightMu.Lock()
					if cancel, ok := inflight[c.ID]; ok {
						cancel()
					}
					inflightMu.Unlock()
				}
				writing.Lock()
				defer writing.Unlock()
				_ = writeFrame(rw, response{ID: req.ID})
				return
			}
			if act(req.Verb) {
				acting.Lock()
				defer acting.Unlock()
			}
			resp := response{ID: req.ID}
			if result, herr := d(hctx, req.Verb, req.Payload); herr != nil {
				resp.Error = herr.Error()
			} else if result != nil {
				if b, merr := json.Marshal(result); merr != nil {
					resp.Error = merr.Error()
				} else {
					resp.Payload = b
				}
			}
			writing.Lock()
			defer writing.Unlock()
			// A write that fails is a stream that is gone; the read loop sees the same and ends.
			_ = writeFrame(rw, resp)
		}(req)
	}
}

// DispatchFunc handles one request verb and returns a result to marshal back.
type DispatchFunc func(ctx context.Context, verb string, payload json.RawMessage) (any, error)
