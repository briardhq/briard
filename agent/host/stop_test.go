package host

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"briard.io/internal/testsock"
	"briard.io/shared/api"
	"briard.io/shared/model"
)

// A SIGTERM is a shutdown only while the machine is stopping. Every other answer of `systemctl
// is-system-running` (the ordinary ones, the boot's, a failed query's empty line) is a stop, which
// drains and leaves the guest serving: reading one as a shutdown would abort an update's act and
// power a serving guest off.
func TestASigtermIsAShutdownOnlyWhileTheMachineStops(t *testing.T) {
	for state, want := range map[string]error{
		"stopping":     ErrShutdown,
		"running":      nil,
		"degraded":     nil,
		"starting":     nil,
		"initializing": nil,
		"maintenance":  nil,
		"offline":      nil,
		"unknown":      nil,
		"":             nil,
	} {
		if got := StopCause(state); !errors.Is(got, want) || (want == nil) != (got == nil) {
			t.Errorf("StopCause(%q) = %v, want %v", state, got, want)
		}
	}
}

// The stop directive aborts the act in flight: the other stop, through the real loop. With a sync
// held open, the directive is answered at once naming the act, the node's context ends as a
// shutdown, and the loop ends without waiting for the act: the drain TestAStopFinishesTheActInFlight
// proves is exactly what a shutdown must not do.
func TestTheStopDirectiveAbortsTheActInFlight(t *testing.T) {
	cfg := loopConfig(t)
	cfg.acts = newActLane()
	release := make(chan struct{})
	defer close(release)
	var handoffs, cycles int32
	g := actingGuest{fakeStatus: fakeStatus{qs: model.QuorumState{Primary: true, Quorate: true}}, release: release, handoffs: &handoffs, cycles: &cycles}
	local := make(chan localRequest)
	node, down := context.WithCancelCause(context.Background())
	defer down(nil)
	cfg.down = down
	var mu sync.Mutex
	var logged []string
	logf := func(f string, a ...any) { mu.Lock(); logged = append(logged, fmt.Sprintf(f, a...)); mu.Unlock() }
	ctx := cfg.acts.stopAfter(node, logf)
	done := make(chan error, 1)
	go func() {
		done <- cfg.observe(ctx, g, nil, nil, nil, nil, nil, nil, "", local, &[]api.DirectiveOutcome{}, logf)
	}()
	submit(local, api.DirectiveSync)
	for !cfg.acts.inFlight() {
		time.Sleep(time.Millisecond)
	}
	o := await(t, "the stop", submit(local, api.DirectiveStop), time.Second)
	if o.State != api.OutcomeDone || !strings.Contains(o.Detail, "aborted the sync in flight") {
		t.Fatalf("the stop = %+v, want done, naming the aborted sync", o)
	}
	if !shuttingDown(node) {
		t.Fatalf("the stop did not end the node's context as a shutdown (cause %v)", context.Cause(node))
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("the loop waited on the act in flight: the shutdown drained")
	}
	mu.Lock()
	defer mu.Unlock()
	if !slices.ContainsFunc(logged, func(l string) bool { return strings.Contains(l, "shutting down: aborting the sync in flight") }) {
		t.Errorf("no log line names the aborted act: %q", logged)
	}
}

// A shutdown with nothing in flight ends the loop at once, like a stop.
func TestAShutdownWithNothingInFlightIsImmediate(t *testing.T) {
	a := newActLane()
	node, down := context.WithCancelCause(context.Background())
	ctx := a.stopAfter(node, quiet)
	down(ErrShutdown)
	select {
	case <-ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("an idle lane held the shutdown")
	}
}

// A stop directive during a drain is refused, never quietly folded into it: a drain ends with the
// guest still running, so answering "stopping" would leave `briard stop` reporting a node down
// that is serving.
func TestAStopDirectiveDuringADrainIsRefused(t *testing.T) {
	a := newActLane()
	if _, ok := a.claim(api.DirectiveSync); !ok {
		t.Fatal("claim")
	}
	defer a.release()
	parent, stop := context.WithCancel(context.Background())
	a.stopAfter(parent, quiet)
	stop()
	for _, stopping := a.state(); !stopping; _, stopping = a.state() {
		time.Sleep(time.Millisecond)
	}
	cfg := Config{acts: a, down: func(error) { t.Error("a stop during a drain started a shutdown") }}
	if o := cfg.applyStop(api.Directive{ID: "s1", Kind: api.DirectiveStop}, quiet); o.State != api.OutcomeFailed || !strings.Contains(o.Detail, "already stopping") {
		t.Fatalf("a stop during a drain = %+v, want refused as already stopping", o)
	}
}

// The stop's answer outlives the context it ends. The loop cancels the node's context and sends
// the outcome a moment later, so the door must still hand that outcome to the CLI rather than
// "agent shut down": otherwise `briard stop` could never name the act it aborted.
func TestTheDoorAnswersAStopThatEndedItsContext(t *testing.T) {
	sock := filepath.Join(testsock.Dir(t), "admin.sock")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	reqs := make(chan localRequest)
	go serveLocal(ctx, sock, "", reqs, nil, quiet)
	go func() {
		rq := <-reqs
		cancel()
		time.Sleep(50 * time.Millisecond)
		rq.resp <- api.DirectiveOutcome{ID: rq.d.ID, State: api.OutcomeDone, Detail: "aborted the sync in flight"}
	}()
	o := dialAdmin(t, sock, api.Directive{ID: "s1", Kind: api.DirectiveStop})
	if o.State != api.OutcomeDone || o.Detail != "aborted the sync in flight" {
		t.Fatalf("outcome = %+v, want the stop's own answer", o)
	}
}

// Submit tells the two ways of getting no answer apart, because `briard stop` acts on the
// difference: nobody listening is the fallback's case, an agent that hung up is a stop under way.
func TestSubmitNamesNoAgentAndNoOutcome(t *testing.T) {
	dir := testsock.Dir(t)
	if _, err := Submit(context.Background(), filepath.Join(dir, "absent.sock"), api.Directive{Kind: api.DirectiveStop}); !errors.Is(err, ErrNoAgent) {
		t.Errorf("no socket: %v, want ErrNoAgent", err)
	}
	sock := filepath.Join(dir, "hangup.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		if c, err := ln.Accept(); err == nil {
			var d api.Directive
			_ = json.NewDecoder(c).Decode(&d)
			c.Close()
		}
	}()
	if _, err := Submit(context.Background(), sock, api.Directive{Kind: api.DirectiveStop}); !errors.Is(err, ErrNoOutcome) {
		t.Errorf("a hang-up: %v, want ErrNoOutcome", err)
	}
}

// doorRig is the admin socket with a Run's askers behind it and a test standing in for the loop:
// took is each request the loop has taken.
func doorRig(t *testing.T, ctx context.Context) (sock string, asks *askers, took chan localRequest) {
	t.Helper()
	sock = filepath.Join(testsock.Dir(t), "admin.sock")
	asks = newAskers()
	reqs := make(chan localRequest)
	took = make(chan localRequest, 1)
	go serveLocal(ctx, sock, "", reqs, asks, quiet)
	go func() { took <- <-reqs }()
	return sock, asks, took
}

// An ordinary stop finishes the act in flight, however long after the stop began, and the loop
// answers its asker as it ends: the door hands that answer over, not a sentence of its own, and
// Run's way out waits until it is written.
func TestTheDoorWaitsOutAnOrdinaryStopForTheActsAnswer(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sock, asks, took := doorRig(t, ctx)
	ended := make(chan struct{})
	go func() {
		rq := <-took
		cancel()
		time.Sleep(1500 * time.Millisecond) // past the second a door gives a shutdown
		rq.resp <- api.DirectiveOutcome{ID: rq.d.ID, State: api.OutcomeDone, Detail: "the data volume grew"}
		asks.end(5 * time.Second)
		close(ended)
	}()
	o := dialAdmin(t, sock, api.Directive{ID: "r1", Kind: api.DirectiveStorageResize})
	if o.State != api.OutcomeDone || o.Detail != "the data volume grew" {
		t.Fatalf("outcome = %+v, want the act's own answer", o)
	}
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Fatal("Run's way out is still waiting on a door that has answered")
	}
}

// A request the loop took and never answered: the door says so once the loop has ended, by the
// request's name, and not before.
func TestTheDoorNamesARequestALoopEndedWithoutAnswering(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sock, asks, took := doorRig(t, ctx)
	answered := make(chan api.DirectiveOutcome, 1)
	go func() { answered <- dialAdmin(t, sock, api.Directive{ID: "u1", Kind: api.DirectiveAppUsage}) }()
	<-took
	cancel()
	select {
	case o := <-answered:
		t.Fatalf("the door answered %+v while the loop was still running", o)
	case <-time.After(1200 * time.Millisecond):
	}
	asks.end(5 * time.Second)
	select {
	case o := <-answered:
		if want := "briard stopped before the " + api.DirectiveAppUsage + " was answered"; o.State != api.OutcomeFailed || o.Detail != want {
			t.Fatalf("outcome = %+v, want %q", o, want)
		}
	case <-time.After(5 * time.Second): // written before end returned; the client reads it in its own time
		t.Fatal("the door never answered once the loop had ended")
	}
}

// A shutdown aborts the act and the loop ends beside it: the door names the act that was cut.
func TestTheDoorNamesTheActAShutdownCut(t *testing.T) {
	ctx, down := context.WithCancelCause(context.Background())
	defer down(nil)
	sock, _, took := doorRig(t, ctx)
	go func() {
		<-took
		down(ErrShutdown)
	}()
	o := dialAdmin(t, sock, api.Directive{ID: "r1", Kind: api.DirectiveStorageResize})
	if want := "briard was shut down while the " + api.DirectiveStorageResize + " was running"; o.State != api.OutcomeFailed || o.Detail != want {
		t.Fatalf("outcome = %+v, want %q", o, want)
	}
}

// Run's way out waits for nothing when no door holds a request, and no longer than its bound for
// one that never writes.
func TestAskersEndWaitsOnlyForWhatIsHeld(t *testing.T) {
	idle := newAskers()
	idle.asked()
	idle.answered()
	start := time.Now()
	idle.end(5 * time.Second)
	if d := time.Since(start); d > time.Second {
		t.Fatalf("an idle door held Run's way out for %v", d)
	}
	held := newAskers()
	held.asked()
	start = time.Now()
	held.end(100 * time.Millisecond)
	if d := time.Since(start); d < 100*time.Millisecond || d > 2*time.Second {
		t.Fatalf("a door that never wrote held Run's way out for %v, want its bound", d)
	}
	held.answered() // late, after the end: nothing to wake, nothing to break
	held.asked()
	held.answered()
}
