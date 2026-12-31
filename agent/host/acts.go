package host

import (
	"context"
	"slices"
	"sync"

	"briard.io/agent/install"
	"briard.io/shared/api"
	"briard.io/shared/notify"
)

// The observe loop keeps ticking while a directive runs. A directive run on the loop would hold
// the tick for its whole budget, and with it the guest's liveness observation, the recovery
// ladder and every CLI or dashboard request, so a guest that froze early in an install would go
// unnoticed until the budget expired. The control channel serves reads beside an act
// (guestfirmware.ServeFrames), so the directives that only talk to the guest leave the loop in
// two lanes, and the loop keeps only what holds nothing:
//
//   - Acts run off the loop, one at a time: an install, a restore, a handover, the agent update,
//     and the relaunchers (an OS update, `config set`, a pairing, a rescue), which stop the guest
//     and bring it back on a new channel. A second act while one runs is refused "busy", not
//     queued: a queue holds a household's intent for minutes with nothing to tell it, and a
//     refusal is honest at once.
//   - Pulls run off the loop whenever asked, beside an act: doctor, an app's history and storage,
//     the backup's list and run, the dashboard code, the casa claim, the debug console; what the
//     household reaches for during an install.
//   - On the loop, instant and holding nothing: noop, log, a cert request's keygen, status,
//     alert-dismiss, driver-retry, stop, wish.
//
// A relauncher kills the channel the loop reads, on purpose. The loop sees it die and returns to
// Run, which owns what happens when a channel dies and asks this lane first: a relauncher in
// flight means wait for it and adopt the channel it re-established; nothing in flight means the
// recovery ladder.
// Outcomes come back through one channel the loop drains each cycle, so a directive's closing
// bookkeeping (the cloud's pending outcome, the CLI's answer, adopting what was installed) stays
// on the loop. The lane is Run's, like pendingOutcomes, and outlives any one observe() call: an
// act that spans a channel bounce finishes on the client it started with, or, when that channel
// dies under it, on the one Run re-establishes (follow), and still reports through here.
type actLane struct {
	mu       sync.Mutex
	busy     string          // the kind of the act in flight, "" when none
	sent     map[string]bool // IDs sent off the loop whose result the loop has not drained yet
	done     chan struct{}   // closed when the act in flight ends; Run waits on it for a relauncher
	results  chan actResult
	stopping bool // the agent is stopping: no new act (stopAfter)
	// The channel Run holds now, and a signal closed each time it is replaced: what an act whose
	// own client died waits on (follow).
	cur   any // a guestReader; held as any, since an act asserts the slice it drives (follow)
	moved chan struct{}
}

// actResult is a directive's outcome on its way back to the loop, with what the loop needs to
// finish it: the directive (what to adopt) and, for a local one, whom to answer.
type actResult struct {
	d  api.Directive
	o  api.DirectiveOutcome
	rq *localRequest // nil for a cloud directive, whose outcome joins pendingOutcomes
}

func newActLane() *actLane {
	// Buffered past anything in flight: one act plus a handful of pulls, and the loop drains it
	// every cycle. A send never waits on the loop, so a directive's goroutine cannot be held
	// by the loop it is reporting to.
	return &actLane{results: make(chan actResult, 16), sent: map[string]bool{}, moved: make(chan struct{})}
}

// BusyPrefix begins the refusal of an act asked for while another is in flight, the first start's
// finish of the install included (finishBusy): the one answer a caller may read as "not now" rather
// than "no" (the update run defers its image step on it).
const BusyPrefix = "busy: "

// offLoopActs are the kinds that run off the loop one at a time; offLoopPulls the kinds that run
// off the loop whenever asked; relaunchers the acts that replace the control channel, which Run
// waits for instead of recovering. Every other kind runs on the loop (the comment above says why).
var (
	relaunchers = map[string]bool{
		install.DirectiveUpdateVM:     true,
		install.DirectiveUpdateVMAuto: true,
		api.DirectiveUpgradeSystem:    true,
		api.DirectiveConfigSet:        true,
		api.DirectivePair:             true,
		api.DirectiveUnpair:           true,
		api.DirectiveRescue:           true,
		leaseRelaunch:                 true, // internal: the guest takes a new address (lease.go)
	}
	offLoopActs = map[string]bool{
		api.DirectiveAppInstall:       true,
		api.DirectiveAppPrewarm:       true,
		api.DirectiveAppRestore:       true,
		api.DirectiveAppCacheEmpty:    true, // stops the app and starts it again, as a restore does
		api.DirectiveAppUninstall:     true, // stops the app and removes it
		api.DirectiveBackupRestore:    true, // a restic restore then an app restore: an act, like the one it ends in
		api.DirectiveHandover:         true,
		api.DirectiveSync:             true,
		api.DirectiveCert:             true,
		api.DirectiveAgentUpdate:      true,
		install.DirectiveUpdateVM:     true,
		install.DirectiveUpdateVMAuto: true,
		api.DirectiveUpgradeSystem:    true,
		api.DirectiveConfigSet:        true,
		api.DirectiveBackupFolder:     true, // a read, then config.env written: one at a time, as config-set
		api.DirectiveStorageResize:    true, // the data volume grown under the running guest (storageresize.go)
		api.DirectiveStorageMove:      true, // the disks copied and switched under the running guest (storagemove.go)
		api.DirectivePair:             true,
		api.DirectiveUnpair:           true,
		api.DirectiveRescue:           true,
	}
	offLoopPulls = map[string]bool{
		api.DirectiveDoctor:     true,
		api.DirectiveAppMembers: true,
		api.DirectiveAppUsage:   true, // answers at once; the walk is the guest's background
		api.DirectiveBackupList: true, // restic reads the repository: seconds
		// `briard backup` waits on the scheduler's run, minutes to an hour: off the loop, and holding
		// no act's turn -- the run is the scheduler's, in the guest's background, as at 02:00.
		api.DirectiveBackupNow:   true,
		api.DirectiveDashboard:   true,
		api.DirectiveCasaClaim:   true,
		api.DirectiveCasaRecheck: true,
		api.DirectiveCatalogRead: true, // one read of the list: up to catalogReadBudget
		api.DirectiveDebugArm:    true,
		api.DirectiveDebugDisarm: true,
		api.DirectiveReportShow:  true, // waits for a record still being gathered (showWait)
		api.DirectiveReportSend:  true, // one POST, bounded by its client
	}
)

// inFlight reports whether an act is running off the loop. nil-safe: a loop built without a
// lane (tests) runs everything on itself and never has one.
func (a *actLane) inFlight() bool {
	return a.kind() != ""
}

// kind is the kind of the act in flight, "" when none. nil-safe like inFlight.
func (a *actLane) kind() string {
	if a == nil {
		return ""
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.busy
}

// claim takes the act slot for kind, or reports what holds it.
func (a *actLane) claim(kind string) (held string, ok bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.stopping {
		return "stop of this agent", false
	}
	if a.busy != "" {
		return a.busy, false
	}
	a.busy, a.done = kind, make(chan struct{})
	return "", true
}

func (a *actLane) release() {
	a.mu.Lock()
	a.busy = ""
	close(a.done)
	a.mu.Unlock()
}

// relaunching reports whether the act in flight is one that replaces the control channel, and
// hands back what to wait on until it is over. nil-safe like inFlight.
func (a *actLane) relaunching() (kind string, done <-chan struct{}, ok bool) {
	if a == nil {
		return "", nil, false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if !relaunchers[a.busy] {
		return "", nil, false
	}
	return a.busy, a.done, true
}

// run dispatches one directive on its lane. It returns the outcome at once for a kind that runs
// on the loop (or an act refused as busy), and ok=false for one it sent off the loop, whose
// outcome arrives later on the lane's results channel.
func (cfg Config) run(ctx context.Context, d api.Directive, o origin, rq *localRequest, r guestReader, up upgrader, n notify.Notifier, cr *certRequester, cs *casaRunner, su selfUpdater, logf func(string, ...any)) (api.DirectiveOutcome, bool) {
	a := cfg.acts
	if a == nil || !(offLoopActs[d.Kind] || offLoopPulls[d.Kind]) {
		return cfg.dispatch(ctx, d, o, r, up, n, cr, cs, su, logf), true
	}
	if offLoopActs[d.Kind] {
		if held, ok := a.claim(d.Kind); !ok {
			logf("directive kind=%s refused: busy with %s", d.Kind, held)
			return api.DirectiveOutcome{ID: d.ID, State: api.OutcomeFailed,
				Detail: BusyPrefix + "a " + held + " is in progress on this machine; try again when it finishes"}, true
		}
	}
	a.mu.Lock()
	a.sent[d.ID] = true
	a.mu.Unlock()
	go func() {
		if offLoopActs[d.Kind] {
			defer a.release()
		}
		a.results <- actResult{d: d, o: cfg.dispatch(ctx, d, o, r, up, n, cr, cs, su, logf), rq: rq}
	}()
	return api.DirectiveOutcome{}, false
}

// drained forgets a directive the loop has taken off the results channel: from here its outcome
// is the loop's own (pendingOutcomes), not the lane's.
func (a *actLane) drained(id string) {
	a.mu.Lock()
	delete(a.sent, id)
	a.mu.Unlock()
}

// ours reports whether the cloud's directive id is still this node's to finish: running off the
// loop, or finished with its outcome not yet acknowledged. The cloud re-delivers a directive on
// every report until an outcome reaches it (at-least-once), and a report runs off the loop, so
// its reply can arrive after the act it names has started or even ended. Running such a copy
// again repeats a whole act; refusing it as busy reports a failed outcome under the running
// act's own ID. Neither answers anything, so the copy is skipped. nil-safe like inFlight.
func (a *actLane) ours(id string, pending []api.DirectiveOutcome) bool {
	if slices.ContainsFunc(pending, func(o api.DirectiveOutcome) bool { return o.ID == id }) {
		return true
	}
	if a == nil {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.sent[id]
}

// runInternal runs f as an act the agent started itself -- one no directive asked for, so its
// outcome goes to the log and nowhere else. It reports false, running nothing, while another act
// holds the slot. Without a lane (tests) f runs inline.
func (a *actLane) runInternal(kind string, f func()) bool {
	if a == nil {
		f()
		return true
	}
	if _, ok := a.claim(kind); !ok {
		return false
	}
	go func() {
		defer a.release()
		f()
	}()
	return true
}

// ch is the lane's results channel for the loop's select; nil -- never ready -- without a lane.
func (a *actLane) ch() <-chan actResult {
	if a == nil {
		return nil
	}
	return a.results
}

// finish is the loop's end of a directive, wherever it ran: the CLI's answer or the cloud's
// pending outcome, then adopting what an install changed. On the loop, because pendingOutcomes
// and cfg.Apps are the loop's own.
func (cfg *Config) finish(res actResult, pending *[]api.DirectiveOutcome, logf func(string, ...any)) {
	if res.rq != nil {
		res.rq.resp <- res.o // answer the CLI first; adopting is bookkeeping it need not wait on
	} else if res.o.ID != "" {
		res.o.Report = "" // this machine's own; a report is the household's to send
		*pending = append(*pending, res.o)
	}
	cfg.adoptInstalledApps(res.d, res.o, logf)
}

// state reports the kind of the act in flight ("" when none) and whether the agent has begun to
// stop. nil-safe like inFlight.
func (a *actLane) state() (kind string, stopping bool) {
	if a == nil {
		return "", false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.busy, a.stopping
}

// stopAfter is the stop path, and what makes a stop the self-update's safe point: it returns the
// context the loop and its acts run on, which ends only once parent has ended and the act in
// flight has finished. From parent's end the lane refuses every new act, so the stop ends
// between acts; until the act ends the loop keeps running (beating, and talking to the guest,
// whose deadman counts the host's silence) exactly as it did while the act ran. Bounded by the
// act's own budget and, above it, by the service manager's stop timeout. nil-safe: without a lane
// it is parent. A shutdown is the other stop (stop.go): parent ended with ErrShutdown, the node
// is going down, and the loop and the act in flight end at once, the act named as aborted.
func (a *actLane) stopAfter(parent context.Context, logf func(string, ...any)) context.Context {
	if a == nil {
		return parent
	}
	ctx, cancel := context.WithCancel(context.WithoutCancel(parent))
	go func() {
		<-parent.Done()
		a.mu.Lock()
		a.stopping = true
		kind, done := a.busy, a.done
		a.mu.Unlock()
		switch {
		case kind == "":
		case shuttingDown(parent):
			logf("shutting down: aborting the %s in flight", kind)
		default:
			logf("stopping: finishing the %s in flight first; no new acts", kind)
			<-done
			logf("stopping: the %s finished", kind)
		}
		cancel()
	}()
	return ctx
}

// holding records the channel Run holds now. Run calls it each time round its loop, so a
// channel it re-established -- dialled, recovered or adopted from an upgrade -- is what an act
// whose own client died finds here. nil-safe like inFlight.
func (a *actLane) holding(r any) {
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.cur == r {
		return
	}
	a.cur = r
	close(a.moved)
	a.moved = make(chan struct{})
}

// channelAfter waits until Run holds a channel other than old, and returns it; false when ctx
// ends first, or on a nil lane (a test's, or a node that dispatches on the loop).
func (a *actLane) channelAfter(ctx context.Context, old any) (any, bool) {
	if a == nil {
		return nil, false
	}
	for {
		a.mu.Lock()
		cur, moved := a.cur, a.moved
		a.mu.Unlock()
		if cur != nil && cur != old {
			return cur, true
		}
		select {
		case <-moved:
		case <-ctx.Done():
			return nil, false
		}
	}
}

// follow points an act whose channel died under it at the one Run re-establishes, and reports
// whether it did. The channel can die mid-act through no fault of the act: a guest that stalls
// long enough for the liveness rule to close the channel (guestfirmware.Conn) and then carries
// on, which the observe loop's reconnect recovers in seconds. An act that kept calling the dead
// client would fail the rest of its steps the same way (a health gate read as a failed install,
// then a revert that cannot reach the guest either), so it waits for the reconnect, bounded by
// its own ctx, and carries on there; on a guest that does not come back it ends with its ctx.
func (cfg Config) follow(ctx context.Context, g *appInstaller, logf func(string, ...any)) bool {
	next, ok := cfg.acts.channelAfter(ctx, *g)
	if !ok {
		return false
	}
	i, ok := next.(appInstaller)
	if !ok {
		return false
	}
	logf("the control channel was re-established; the act carries on over it")
	*g = i
	return true
}
