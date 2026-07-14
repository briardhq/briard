package guestagent

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
)

// wire is guestagent's private framing for the host<->guest control channel
// (DESIGN §8.7): length-prefixed JSON request/response over any io.ReadWriteCloser
// -- a net.Pipe in tests, a virtio-serial port in the guest. It is the guest
// link's only transport, so it stays unexported; the public surface is
// Client / Serve / Executor.

const maxFrame = 8 << 20 // 8 MiB cap so a corrupt length prefix can't allocate wildly

type request struct {
	ID      uint64          `json:"id"`
	Verb    string          `json:"verb"`
	Payload json.RawMessage `json:"payload,omitempty"`
}

type response struct {
	ID      uint64          `json:"id"`
	Error   string          `json:"error,omitempty"`
	Payload json.RawMessage `json:"payload,omitempty"`
}

func writeFrame(w io.Writer, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if len(b) > maxFrame {
		return fmt.Errorf("guestagent: frame too large (%d bytes)", len(b))
	}
	var hdr [4]byte
	binary.BigEndian.PutUint32(hdr[:], uint32(len(b)))
	if _, err := w.Write(hdr[:]); err != nil {
		return err
	}
	_, err = w.Write(b)
	return err
}

func readFrame(r io.Reader, v any) error {
	var hdr [4]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return err
	}
	n := binary.BigEndian.Uint32(hdr[:])
	if n > maxFrame {
		return fmt.Errorf("guestagent: frame too large (%d bytes)", n)
	}
	b := make([]byte, n)
	if _, err := io.ReadFull(r, b); err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

// conn is the host end: synchronous, serialized calls over the single stream
// (§8.7's lowest-common-denominator contract).
type conn struct {
	mu     sync.Mutex
	rw     io.ReadWriteCloser
	nextID uint64
}

func (c *conn) call(ctx context.Context, verb string, arg, reply any) error {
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
	c.mu.Lock()
	defer c.mu.Unlock()
	c.nextID++
	id := c.nextID

	// A stuck guest verb must not hang the host forever (the guest serves verbs
	// synchronously, so a slow one blocks our read indefinitely). Watch ctx and, on
	// cancel/deadline, close the channel to unblock the pending write/read. The channel
	// is single-shot after that -- its framing is desynced -- so the caller re-dials.
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		select {
		case <-ctx.Done():
			_ = c.rw.Close()
		case <-stop:
		}
	}()

	if err := writeFrame(c.rw, request{ID: id, Verb: verb, Payload: payload}); err != nil {
		return channelDown(ctx, err)
	}
	var resp response
	if err := readFrame(c.rw, &resp); err != nil {
		return channelDown(ctx, err)
	}
	if resp.ID != id {
		// Framing desynced -- the channel is single-shot after this, re-dial (B.22a).
		return fmt.Errorf("%w: reply id %d != request id %d", ErrChannelDown, resp.ID, id)
	}
	if resp.Error != "" {
		return errors.New(resp.Error)
	}
	if reply != nil && len(resp.Payload) > 0 {
		return json.Unmarshal(resp.Payload, reply)
	}
	return nil
}

func (c *conn) close() error { return c.rw.Close() }

// ctxOr prefers the context's error (cancel/deadline) over the I/O error it caused
// -- e.g. the "closed pipe" from the watcher closing the channel on timeout.
func ctxOr(ctx context.Context, err error) error {
	if cerr := ctx.Err(); cerr != nil {
		return cerr
	}
	return err
}

// ErrChannelDown marks a transport-level failure of the control channel: a write/read
// failed, or a per-call deadline closed it mid-frame. The channel is single-shot after
// any of these (its framing is desynced), so the host re-dials (host.Run's reconnect
// loop, B.22a). A *verb* error -- the guest ran the request and returned an error string
// -- is NOT this: the round-trip completed, the channel is fine, so callers see the plain
// error and keep using the connection. A mid-call deadline wraps *both* ErrChannelDown and
// context.DeadlineExceeded, so a bounded op still detects its timeout while the observe
// loop still detects the dead channel.
var ErrChannelDown = errors.New("guestagent: control channel down")

func channelDown(ctx context.Context, err error) error {
	return fmt.Errorf("%w: %w", ErrChannelDown, ctxOr(ctx, err))
}

// serve is the guest end: read requests, dispatch to d, write responses, until
// the connection closes (returns nil on EOF) or ctx is done.
func serve(ctx context.Context, rw io.ReadWriteCloser, d dispatchFunc) error {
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
		resp := response{ID: req.ID}
		if result, herr := d(ctx, req.Verb, req.Payload); herr != nil {
			resp.Error = herr.Error()
		} else if result != nil {
			if b, merr := json.Marshal(result); merr != nil {
				resp.Error = merr.Error()
			} else {
				resp.Payload = b
			}
		}
		if err := writeFrame(rw, resp); err != nil {
			return err
		}
	}
}

// dispatchFunc handles one request verb and returns a result to marshal back.
type dispatchFunc func(ctx context.Context, verb string, payload json.RawMessage) (any, error)
