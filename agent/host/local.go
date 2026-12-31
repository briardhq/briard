// The local admin door — the surface `briard` (the operator CLI) talks to. The host agent
// otherwise only dials: out to the cloud (the report, whose answer carries the directives) and in
// to the guest's virtio-serial socket. The CLI cannot simply do the work itself: the agent holds
// the guest control channel, so a second process driving guest verbs would fight it for the wire.
//
// So the CLI is an injector: it hands the agent an api.Directive over this socket, and the agent
// applies it through the exact path the cloud's directives take (the observe loop's run, then
// dispatch); the tray and the guest's admin port (adminport.go) inject the same way. shared/api
// already names the cloud twin of this gesture, DirectivePath ("admin: enqueue a directive for a
// node"), so this is that endpoint's local door, not a second way to drive a node, and a CLI that
// sees little production use cannot rot: it is a different doorway onto a permanently hot path,
// exercised by every cloud-driven install.
//
// Root-only by construction: the socket is set to 0600 and the agent runs as root. On Windows the
// socket's DACL is the same gate -- connect needs write on the socket file there too -- and admits
// SYSTEM, Administrators and the install user's account alone (restrictDoor).
package host

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"sync"
	"time"

	"briard.io/agent/install"
	"briard.io/shared/api"
	"briard.io/shared/notify"
)

// localRequest is one locally submitted directive (the admin socket's or the guest admin port's)
// plus the channel its terminal outcome returns on. The observe loop is the only consumer: it
// decides the lane a directive runs on (acts.go), and one place must own that decision.
type localRequest struct {
	d    api.Directive
	resp chan api.DirectiveOutcome
}

// askers is what Run and its two doors share about the requests in hand, so that a stop loses no
// answer. The doors live on the context a stop ends, and an ordinary stop finishes the act in
// flight first (acts.go, stopAfter), minutes later: over says when the loop has ended and
// answers nothing more, which is when a door may give up on an answer. And the answer the loop
// gives as it ends is written by a door's goroutine, so Run waits for the doors to have written
// what they hold before the process ends. nil is a door with no Run behind it: every method is
// safe, and such a door gives up a second after its context ends.
type askers struct {
	mu      sync.Mutex
	held    int           // requests a door has read and not answered on the wire
	ended   bool          // over is closed
	over    chan struct{} // closed when Run's loop has ended
	settled chan struct{} // closed once ended and nothing is held
	settle  sync.Once
}

func newAskers() *askers {
	return &askers{over: make(chan struct{}), settled: make(chan struct{})}
}

// asked and answered bracket one request at a door: read, and its answer written.
func (a *askers) asked() {
	if a == nil {
		return
	}
	a.mu.Lock()
	a.held++
	a.mu.Unlock()
}

func (a *askers) answered() {
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.held--
	if a.ended && a.held == 0 {
		a.settle.Do(func() { close(a.settled) })
	}
}

// end is Run's way out: the loop answers nothing more, and the doors get bound to write what they
// hold. Past bound the process ends anyway, and an asker reads a closed connection.
func (a *askers) end(bound time.Duration) {
	a.mu.Lock()
	a.ended = true
	close(a.over)
	idle := a.held == 0
	a.mu.Unlock()
	if idle {
		return
	}
	select {
	case <-a.settled:
	case <-time.After(bound):
	}
}

// doorFlush bounds Run's wait for the doors on its way out: a write to a local socket, and the
// second a door gives the stop's own answer.
const doorFlush = 2 * time.Second

// outcome is a door's wait for the loop's answer to a request the loop has taken. No deadline
// while the node runs: an act legitimately takes minutes, and a door that gave up early would
// report a failure for an act that went on to succeed. Once ctx has ended there are two stops.
// An ordinary one finishes the act in flight, and the loop answers its asker before it ends, so
// the door waits for the loop's end and then takes what the loop left. A shutdown aborts the act
// and the loop ends beside it: the door names the act that was cut, after the second that covers
// the stop directive itself, which ends this context and is answered a moment after by the loop
// that cancelled.
func (a *askers) outcome(ctx context.Context, d api.Directive, resp <-chan api.DirectiveOutcome) api.DirectiveOutcome {
	select {
	case o := <-resp:
		return o
	case <-ctx.Done():
	}
	if a != nil && !shuttingDown(ctx) {
		select {
		case o := <-resp:
			return o
		case <-a.over:
		}
		select {
		case o := <-resp:
			return o
		default:
			return api.DirectiveOutcome{ID: d.ID, State: api.OutcomeFailed, Detail: "briard stopped before the " + d.Kind + " was answered"}
		}
	}
	select {
	case o := <-resp:
		return o
	case <-time.After(time.Second):
		return api.DirectiveOutcome{ID: d.ID, State: api.OutcomeFailed, Detail: "briard was shut down while the " + d.Kind + " was running"}
	}
}

// serveLocal accepts on the admin socket until ctx is cancelled, handing each submitted directive
// to the observe loop and returning the loop's outcome to the caller.
//
// Every failure here is non-fatal and logged: a node that cannot open its admin door still serves,
// and losing the CLI is an inconvenience where refusing to run would be an outage. That matters
// most on a box where something else already holds the path — the door is worth strictly less
// than the node.
func serveLocal(ctx context.Context, sock, owner string, reqs chan<- localRequest, asks *askers, logf func(string, ...any)) {
	if sock == "" {
		return // explicitly disabled
	}
	if err := os.MkdirAll(filepath.Dir(sock), 0o700); err != nil {
		logf("admin socket: %v (local CLI unavailable)", err)
		return
	}
	// A socket left behind by an unclean stop would refuse the bind. The agent is the only
	// writer of this path, so removing it is safe and makes a restart reliable.
	_ = os.Remove(sock)
	ln, err := net.Listen("unix", sock)
	if err != nil {
		logf("admin socket: listen %s: %v (local CLI unavailable)", sock, err)
		return
	}
	// Shut to all but the agent's own (restrictDoor), after every bind: the bind makes a new
	// file. A door we cannot prove is shut is one we close.
	if err := restrictDoor(sock, owner); err != nil {
		logf("admin socket: restricting %s: %v (local CLI unavailable)", sock, err)
		_ = ln.Close()
		return
	}
	logf("admin socket listening at %s", sock)
	go func() {
		<-ctx.Done()
		_ = ln.Close() // unblocks Accept below
	}()
	for {
		conn, err := ln.Accept()
		if err != nil {
			if ctx.Err() == nil {
				logf("admin socket: accept: %v (local CLI unavailable)", err)
			}
			return
		}
		go handleLocal(ctx, conn, reqs, asks, logf)
	}
}

// handleLocal reads one directive, waits for the observe loop to apply it, and writes back the
// terminal outcome. One directive per connection: the CLI is a one-shot, and a request/response
// pair with no framing beyond JSON's own is the least machinery that carries an outcome home.
//
// There is deliberately no read deadline on the wait. A locally-submitted upgrade legitimately
// runs for minutes (bounded by UpgradeBudget, 15 by default), and a CLI that gave up early would
// report a failure for an op that went on to succeed — the worst answer an admin tool can give.
// A stop is no deadline either (outcome).
func handleLocal(ctx context.Context, conn net.Conn, reqs chan<- localRequest, asks *askers, logf func(string, ...any)) {
	defer conn.Close()
	failed := func(detail string) api.DirectiveOutcome {
		return api.DirectiveOutcome{State: api.OutcomeFailed, Detail: detail}
	}
	var d api.Directive
	if err := json.NewDecoder(conn).Decode(&d); err != nil {
		writeOutcome(conn, failed("bad request: "+err.Error()))
		return
	}
	if d.Kind == "" {
		writeOutcome(conn, api.DirectiveOutcome{ID: d.ID, State: api.OutcomeFailed, Detail: "directive has no kind"})
		return
	}
	// What is asked through the door is a line in the log, so an act can be dated. The two reads a
	// tray polls every few seconds change nothing, and a line each would be most of the log.
	if d.Kind != api.DirectiveStatus && d.Kind != api.DirectiveDrive {
		logf("admin socket: directive kind=%s submitted locally", d.Kind)
	}
	// Counted from here, not from the connection: a client that connected and said nothing is
	// owed nothing at a stop.
	asks.asked()
	defer asks.answered()
	// Buffered so the observe loop's send never blocks, even if the CLI hung up mid-op.
	resp := make(chan api.DirectiveOutcome, 1)
	select {
	case reqs <- localRequest{d: d, resp: resp}:
	case <-ctx.Done():
		writeOutcome(conn, failed("agent is shutting down"))
		return
	}
	writeOutcome(conn, asks.outcome(ctx, d, resp))
}

// writeOutcome is best-effort: the caller may already be gone, and the agent has done (or
// refused) the work either way — the outcome the cloud cares about rides its own path.
func writeOutcome(conn net.Conn, o api.DirectiveOutcome) {
	_ = json.NewEncoder(conn).Encode(o)
}

// LocalStatus is a status directive's answer, as JSON in the outcome's Detail: what the tray
// shows. Everything in it is already on this host -- the last tick's health, the alert store,
// the act lane, the lease's refusal, the catalog's view over the installed-app cache -- so
// asking costs no read of the guest.
type LocalStatus struct {
	Serving   bool `json:"serving"`   // the last tick found the node healthy
	Attention int  `json:"attention"` // alerts needing attention now (notify.Attention)
	Updating  bool `json:"updating"`  // an update of the agent, the guest's image or its OS is in flight
	// Refused is why the node cannot serve until the household acts, and what to do (the network
	// refusal's own line, lease.go), or "" when nothing refuses. Waiting does not end it, so a
	// tray waiting for the page stops on it.
	Refused string `json:"refused,omitempty"`
	// DriverOff says that Briard has turned the network driver off, so that no app can be reached
	// until the household turns it on again (api.DirectiveDriverRetry).
	DriverOff bool `json:"driver_off,omitempty"`
	// Updates is every installed app the catalog offers an update for, in its order: an
	// offer, not a fault, so it is counted apart from Attention.
	Updates []AppUpdate `json:"updates,omitempty"`
}

// AppUpdate is one offered update: the app by its catalog name and its title, and the version on
// offer.
type AppUpdate struct {
	Name    string `json:"name"`
	Title   string `json:"title"`
	Version string `json:"version"`
}

// updates is the offers in the catalog's view now.
func (cfg Config) updates() []AppUpdate {
	var out []AppUpdate
	for _, r := range cfg.catalog.view(cfg.installedByName(func(string, ...any) {})).Releases() {
		if r.Update {
			out = append(out, AppUpdate{Name: r.Name, Title: r.Title, Version: r.Latest})
		}
	}
	return out
}

// updateKinds are the acts the tray calls an update.
var updateKinds = map[string]bool{
	api.DirectiveAgentUpdate:      true,
	install.DirectiveUpdateVM:     true,
	install.DirectiveUpdateVMAuto: true,
	api.DirectiveUpgradeSystem:    true,
}

func (cfg Config) applyStatus(d api.Directive, n notify.Notifier) api.DirectiveOutcome {
	st := LocalStatus{Serving: cfg.healthy != nil && cfg.healthy.Load(), Updating: updateKinds[cfg.acts.kind()], DriverOff: cfg.driverOff()}
	if detail, fix := cfg.lease.refusal(); detail != "" {
		st.Refused = detail + "; " + fix
	}
	if s, ok := n.(*alertStore); ok {
		recs, _ := s.snapshot()
		st.Attention = len(notify.Attention(recs))
	}
	st.Updates = cfg.updates()
	b, err := json.Marshal(st)
	if err != nil {
		return api.DirectiveOutcome{ID: d.ID, State: api.OutcomeFailed, Detail: err.Error()}
	}
	return api.DirectiveOutcome{ID: d.ID, State: api.OutcomeDone, Detail: string(b)}
}

// holdDoor answers the local door until `until` fires or ctx ends, beating as it goes, for the
// stretches when the loop is not there to: the install finishing (finish.go), the disks being
// made (disks.go) and the recovery ladder (guestrecover.go). As in the network's wait (waitTick),
// a stop is the one directive taken; anything else is refused at once with the reason, read
// afresh each time so a wait that moves on can say so. The alternative is what the channel does
// with no reader: a CLI that blocks until the agent exits, which to the person at the machine is
// an agent that wedged.
func (cfg Config) holdDoor(ctx context.Context, local <-chan localRequest, refusal func() string, until <-chan struct{}, logf func(string, ...any)) error {
	tick := time.NewTicker(netTick)
	defer tick.Stop()
	for {
		cfg.beat.Beat()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-until:
			return nil
		case <-tick.C:
		case req := <-local:
			if req.d.Kind == api.DirectiveStop {
				req.resp <- cfg.applyStop(req.d, logf)
				continue
			}
			why := refusal()
			logf("admin socket: refusing %s -- %s", req.d.Kind, why)
			req.resp <- api.DirectiveOutcome{ID: req.d.ID, State: api.OutcomeFailed, Detail: why}
		}
	}
}
