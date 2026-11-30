package host

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"briard.io/shared/api"
	"briard.io/shared/model"
	"briard.io/shared/notify"
	"briard.io/shared/telemetry"
)

// rt0 is the redundancy tests' clock: one instant, past nothing, so only the grace test moves it.
var rt0 = time.Date(2026, 10, 10, 12, 0, 0, 0, time.UTC)

type fakeNotifier struct{ alerts []notify.Alert }

func (f *fakeNotifier) Notify(_ context.Context, a notify.Alert) error {
	f.alerts = append(f.alerts, a)
	return nil
}

// qstat is a reading with no peer detail -- a guest too old to report peers. The alerter may
// then say only what the count supports, so these readings can never classify as "alone".
func qstat(quorate bool, connected int) model.Cluster {
	return model.Cluster{QuorumState: model.QuorumState{Quorate: quorate, Connected: connected}}
}

// seen is the same reading plus the peer list the alerter actually classifies on.
func seen(quorate bool, connected int, peers ...model.PeerState) model.Cluster {
	c := qstat(quorate, connected)
	c.Peers = peers
	return c
}

var (
	// An anchor that is up carries storage and is fully replicated -- a copy that could take
	// over. A witness is connected but diskless, so it is a vote and never a copy: the two are
	// what the peer count cannot tell apart.
	anchorUp    = model.PeerState{Name: "n2", Connected: true, Diskful: true, UpToDate: true}
	anchorGone  = model.PeerState{Name: "n2"}
	anchor3Up   = model.PeerState{Name: "n3", Connected: true, Diskful: true, UpToDate: true}
	anchor3Gone = model.PeerState{Name: "n3"}
	witnessUp   = model.PeerState{Name: "w01", Connected: true}
	witnessGone = model.PeerState{Name: "w01"}
)

// The alerter primes silently, warns once on a full->reduced edge, does not re-fire while
// steadily reduced, and fires recovered on the way back -- the no-fatigue contract.
func TestRedundancyAlerter(t *testing.T) {
	fn := &fakeNotifier{}
	a := newRedundancyAlerter(testStore(t, fn), "n1", 2, func(string, ...any) {})
	ctx := context.Background()

	a.observe(ctx, qstat(true, 2), rt0) // prime full -- no alert
	a.observe(ctx, qstat(true, 2), rt0) // steady full -- no alert
	if len(fn.alerts) != 0 {
		t.Fatalf("no alert expected while full, got %+v", fn.alerts)
	}
	a.observe(ctx, qstat(true, 1), rt0) // lost a replica -> warning
	if len(fn.alerts) != 1 || fn.alerts[0].Kind != notify.Open {
		t.Fatalf("expected one warning, got %+v", fn.alerts)
	}
	a.observe(ctx, qstat(true, 1), rt0) // steady reduced -- must NOT re-fire
	if len(fn.alerts) != 1 {
		t.Errorf("re-fired on a steady degrade: %+v", fn.alerts)
	}
	a.observe(ctx, qstat(true, 2), rt0) // reconnected -> recovered
	if len(fn.alerts) != 2 || fn.alerts[1].Kind != notify.Resolved {
		t.Errorf("expected a recovered alert, got %+v", fn.alerts)
	}
}

// Starting already reduced primes silently (no startup false-positive) -- and since nothing was
// announced, nothing is resolved when it clears: an all-clear for a problem nobody heard of is
// noise. The next real loss is announced.
func TestRedundancyAlerterPrimesReduced(t *testing.T) {
	fn := &fakeNotifier{}
	a := newRedundancyAlerter(testStore(t, fn), "n1", 2, func(string, ...any) {})
	a.observe(context.Background(), qstat(true, 1), rt0) // first reading reduced -> prime, no warning
	if len(fn.alerts) != 0 {
		t.Fatalf("must prime silently, not warn on the first reading: %+v", fn.alerts)
	}
	a.observe(context.Background(), qstat(true, 2), rt0) // converged: nothing was open, nothing to resolve
	if len(fn.alerts) != 0 {
		t.Errorf("resolved a condition that was never announced: %+v", fn.alerts)
	}
	a.observe(context.Background(), qstat(true, 1), rt0) // a real loss after convergence
	if len(fn.alerts) != 1 || fn.alerts[0].Kind != notify.Open {
		t.Errorf("expected the loss to be announced, got %+v", fn.alerts)
	}
}

// The grace is time, not readings: a loop that ticks twice in the second after bring-up, before
// the peer has connected, must not open a Critical "no second copy" that resolves seconds later.
// A peer still absent after redundancyConvergeFor is lost, and is announced without waiting
// for a full reading that may never come.
func TestRedundancyAlerterConvergeGraceIsTime(t *testing.T) {
	fn := &fakeNotifier{}
	a := newRedundancyAlerter(testStore(t, fn), "n1", 2, func(string, ...any) {})
	ctx := context.Background()
	booting := seen(true, 1, anchorGone, witnessUp)
	a.observe(ctx, booting, rt0)
	a.observe(ctx, booting, rt0)
	a.observe(ctx, booting, rt0.Add(redundancyConvergeFor-time.Second))
	if len(fn.alerts) != 0 {
		t.Fatalf("opened inside the startup grace: %+v", fn.alerts)
	}
	a.observe(ctx, booting, rt0.Add(redundancyConvergeFor))
	if len(fn.alerts) != 1 || fn.alerts[0].Title != "Briard: no second copy" {
		t.Errorf("a peer absent past the grace must be announced, got %+v", fn.alerts)
	}
}

// A non-quorate reading (outage / minority partition) holds state without firing -- the
// agent can't tell minority from true outage; that's the controller's fleet view.
func TestRedundancyAlerterNotQuorateHolds(t *testing.T) {
	fn := &fakeNotifier{}
	a := newRedundancyAlerter(testStore(t, fn), "n1", 2, func(string, ...any) {})
	ctx := context.Background()
	a.observe(ctx, qstat(true, 2), rt0)  // prime full
	a.observe(ctx, qstat(false, 0), rt0) // not quorate -- hold, no alert
	if len(fn.alerts) != 0 {
		t.Fatalf("not-quorate must not alert, got %+v", fn.alerts)
	}
	a.observe(ctx, qstat(true, 1), rt0) // quorate again but reduced -> warning
	if len(fn.alerts) != 1 || fn.alerts[0].Kind != notify.Open {
		t.Errorf("expected a warning after recovering to quorate-but-reduced, got %+v", fn.alerts)
	}
}

// A nil alerter (witness) and a single-node cluster (peers==0) have no redundancy signal.
func TestRedundancyAlerterNilAndSingleNode(t *testing.T) {
	var nilA *redundancyAlerter
	nilA.observe(context.Background(), qstat(true, 0), rt0) // must not panic

	fn := &fakeNotifier{}
	single := newRedundancyAlerter(testStore(t, fn), "n1", 0, func(string, ...any) {})
	single.observe(context.Background(), qstat(true, 0), rt0)
	if len(fn.alerts) != 0 {
		t.Errorf("single-node has no redundancy to lose, got %+v", fn.alerts)
	}
}

// On the shipped anchor+anchor+witness flock, losing the witness and losing the peer anchor both
// read as connected 1-of-2, and only the second leaves the household's data on a single disk.
// The count cannot tell them apart; the peer list can, and the owner must be told which happened.
func TestRedundancyAlerterSaysWhichCopyWentAway(t *testing.T) {
	for _, tc := range []struct {
		name      string
		lost      model.Cluster
		wantTitle string
		wantBody  string
	}{
		{
			name:      "the witness went, both copies are intact",
			lost:      seen(true, 1, anchorUp, witnessGone),
			wantTitle: "Briard: reduced redundancy",
			wantBody:  "Another machine still holds a full copy",
		},
		{
			name:      "the peer anchor went, the house is on one disk",
			lost:      seen(true, 1, anchorGone, witnessUp),
			wantTitle: "Briard: no second copy",
			wantBody:  "no second copy of your files",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fn := &fakeNotifier{}
			a := newRedundancyAlerter(testStore(t, fn), "n1", 2, func(string, ...any) {})
			ctx := context.Background()
			a.observe(ctx, seen(true, 2, anchorUp, witnessUp), rt0) // prime full
			a.observe(ctx, tc.lost, rt0)
			if len(fn.alerts) != 1 {
				t.Fatalf("expected exactly one alert, got %+v", fn.alerts)
			}
			if fn.alerts[0].Title != tc.wantTitle {
				t.Errorf("title = %q, want %q", fn.alerts[0].Title, tc.wantTitle)
			}
			if !strings.Contains(fn.alerts[0].Body, tc.wantBody) {
				t.Errorf("body = %q, want it to contain %q", fn.alerts[0].Body, tc.wantBody)
			}
		})
	}
}

// A node already reported as reduced that then loses its last usable copy must say so: with
// only two states that transition reads as "more of what we already told you", and a pair
// stops being a pair in silence.
func TestRedundancyAlerterFiresOnReducedToAlone(t *testing.T) {
	fn := &fakeNotifier{}
	a := newRedundancyAlerter(testStore(t, fn), "n1", 3, func(string, ...any) {})
	ctx := context.Background()

	a.observe(ctx, seen(true, 3, anchorUp, anchor3Up, witnessUp), rt0)     // prime full
	a.observe(ctx, seen(true, 2, anchorUp, anchor3Gone, witnessUp), rt0)   // one anchor gone -> reduced
	a.observe(ctx, seen(true, 1, anchorGone, anchor3Gone, witnessUp), rt0) // the last copy gone -> alone
	if len(fn.alerts) != 2 {
		t.Fatalf("expected a warning for each state, got %+v", fn.alerts)
	}
	if fn.alerts[0].Title != "Briard: reduced redundancy" {
		t.Errorf("first alert = %q, want the reduced warning", fn.alerts[0].Title)
	}
	if fn.alerts[1].Title != "Briard: no second copy" || fn.alerts[1].Kind != notify.Open {
		t.Errorf("second alert = %+v, want the no-second-copy warning", fn.alerts[1])
	}
	// And back to full is still one recovered, from either degraded state.
	a.observe(ctx, seen(true, 3, anchorUp, anchor3Up, witnessUp), rt0)
	if len(fn.alerts) != 3 || fn.alerts[2].Kind != notify.Resolved {
		t.Errorf("expected recovered from alone, got %+v", fn.alerts)
	}
}

// An unknown is not an alarm (the reconnect check's rule for boot ids): a guest too old to report
// peers sends none, and the alerter must fall back to what the count supports, announcing no lost
// copy and claiming no surviving one it cannot see.
func TestRedundancyAlerterWithoutPeerDetailClaimsNothing(t *testing.T) {
	fn := &fakeNotifier{}
	a := newRedundancyAlerter(testStore(t, fn), "n1", 2, func(string, ...any) {})
	ctx := context.Background()
	a.observe(ctx, qstat(true, 2), rt0) // prime full
	a.observe(ctx, qstat(true, 1), rt0) // reduced, and nothing known about who is left
	if len(fn.alerts) != 1 {
		t.Fatalf("expected one alert, got %+v", fn.alerts)
	}
	if fn.alerts[0].Title != "Briard: reduced redundancy" {
		t.Errorf("no peer detail must not read as a lost copy: title = %q", fn.alerts[0].Title)
	}
	if strings.Contains(fn.alerts[0].Body, "still holds a full copy") {
		t.Errorf("must not claim a surviving copy it never saw: %q", fn.alerts[0].Body)
	}
}

// A peer that is connected but still resyncing is not a copy that can be failed over to, and
// the owner is better served by the stronger statement: the second copy is not usable yet.
func TestRedundancyAlerterResyncingPeerIsNotACopy(t *testing.T) {
	fn := &fakeNotifier{}
	a := newRedundancyAlerter(testStore(t, fn), "n1", 2, func(string, ...any) {})
	ctx := context.Background()
	resyncing := model.PeerState{Name: "n2", Connected: true, Diskful: true} // UpToDate false
	a.observe(ctx, seen(true, 2, anchorUp, witnessUp), rt0)
	a.observe(ctx, seen(true, 1, resyncing, witnessGone), rt0)
	if len(fn.alerts) != 1 || fn.alerts[0].Title != "Briard: no second copy" {
		t.Errorf("a resyncing peer is not a usable copy, got %+v", fn.alerts)
	}
}

// The clock alert fires only after an hour of continuous "no", once, and clears on "yes"; an
// unknown neither starts nor clears the hour, and reads are paced.
func TestClockAlerter(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 9, 28, 12, 0, 0, 0, time.UTC)
	answer, reads := "", 0
	fn := &fakeNotifier{}
	st := testStore(t, fn)
	c := &clockAlerter{read: func(context.Context) string { reads++; return answer }}
	at := func(d time.Duration, a string) {
		answer = a
		c.observe(ctx, st, "n1", t0.Add(d), func(string, ...any) {})
	}

	at(0, "no") // just booted: the hour starts
	at(time.Minute, "no")
	if reads != 1 {
		t.Fatalf("read %d times inside one clockReadEvery, want 1", reads)
	}
	at(30*time.Minute, "") // unknown: the hour keeps running, nothing fires
	at(55*time.Minute, "no")
	if len(fn.alerts) != 0 {
		t.Fatalf("fired before an hour of \"no\": %+v", fn.alerts)
	}
	at(time.Hour, "no")
	if len(fn.alerts) != 1 || fn.alerts[0].Kind != notify.Open || !strings.Contains(fn.alerts[0].Body, "n1") {
		t.Fatalf("want one warning naming the node, got %+v", fn.alerts)
	}
	at(2*time.Hour, "no") // steady: no fatigue
	at(3*time.Hour, "")   // unknown does not clear
	if len(fn.alerts) != 1 {
		t.Fatalf("re-fired or cleared on a steady/unknown reading: %+v", fn.alerts)
	}
	at(4*time.Hour, "yes")
	if len(fn.alerts) != 2 || fn.alerts[1].Kind != notify.Resolved {
		t.Fatalf("want a recovered alert, got %+v", fn.alerts)
	}
	// A short unsync after the recovery starts a fresh hour rather than inheriting the old one.
	at(5*time.Hour, "no")
	at(5*time.Hour+30*time.Minute, "yes")
	at(6*time.Hour, "no")
	at(6*time.Hour+50*time.Minute, "no")
	if len(fn.alerts) != 2 {
		t.Fatalf("a run of \"no\" under an hour fired: %+v", fn.alerts)
	}
}

// A host whose answer can never be read (no timedatectl, an unreadable W32Time setting) never
// alerts.
func TestClockAlerterUnknownNeverFires(t *testing.T) {
	fn := &fakeNotifier{}
	c := &clockAlerter{read: func(context.Context) string { return "" }}
	t0 := time.Now()
	for d := time.Duration(0); d < 5*time.Hour; d += clockReadEvery {
		c.observe(context.Background(), fn, "n1", t0.Add(d), func(string, ...any) {})
	}
	if len(fn.alerts) != 0 {
		t.Fatalf("an unknown clock alerted: %+v", fn.alerts)
	}
}

// TestAppAlerter walks the app condition through the readings a node actually takes, via
// the real store so its dedup is the one under test: down only past the grace, a crash-loop's
// starting readings do not break the run, a blip followed by a long start never opens, an unknown
// says nothing, only running and healthy together resolves, and a node that hands the volume over
// resolves what it opened -- each app on its own key.
func TestAppAlerter(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 10, 8, 12, 0, 0, 0, time.UTC)
	at := func(m int) time.Time { return t0.Add(time.Duration(m) * time.Minute) }
	ha := func(state, health string) []api.AppStatus {
		return []api.AppStatus{{Name: "home-assistant", State: state, Health: health}}
	}
	var (
		stopped   = ha(api.StateStopped, "")
		starting  = ha(api.StateRunning, api.StateStarting)
		unhealthy = ha(api.StateRunning, api.StateUnhealthy)
		healthy   = ha(api.StateRunning, api.StateHealthy)
		unknown   = ha("", "")
	)
	type reading struct {
		min            int
		svcs           []api.AppStatus
		known, serving bool
	}
	on := func(min int, svcs []api.AppStatus) reading { return reading{min, svcs, true, true} }
	run := func(t *testing.T, rs ...reading) []notify.Alert {
		fn := &fakeNotifier{}
		n, a := testStore(t, fn), &appAlerter{}
		for _, r := range rs {
			a.observe(ctx, n, "n1", r.svcs, r.known, r.serving, at(r.min), t.Logf)
		}
		return fn.alerts
	}
	kinds := func(as []notify.Alert) string {
		var out []string
		for _, a := range as {
			out = append(out, string(a.Kind))
		}
		return strings.Join(out, ",")
	}

	for _, c := range []struct {
		name string
		rs   []reading
		want string
	}{
		{"down inside the grace", []reading{on(0, stopped), on(9, stopped)}, ""},
		{"down past the grace", []reading{on(0, stopped), on(10, stopped), on(20, stopped)}, "open"},
		{"crash-loop", []reading{on(0, stopped), on(4, starting), on(8, stopped), on(9, starting), on(11, stopped)}, "open"},
		{"blip then a long start", []reading{on(0, stopped), on(1, starting), on(30, starting)}, ""},
		{"running and unhealthy", []reading{on(0, unhealthy), on(10, unhealthy)}, "open"},
		{"healthy resets the run", []reading{on(0, stopped), on(5, healthy), on(12, stopped)}, ""},
		{"unknown says nothing", []reading{on(0, unknown), on(30, unknown)}, ""},
		{"opens then resolves", []reading{on(0, stopped), on(10, stopped), on(11, healthy), on(12, healthy)}, "open,resolved"},
		{"unknown neither breaks nor resolves", []reading{on(0, stopped), on(10, stopped), on(11, unknown), on(12, stopped)}, "open"},
		{"handed over resolves", []reading{on(0, stopped), on(10, stopped), {11, unknown, true, false}}, "open,resolved"},
		{"a failed read is not a handover", []reading{on(0, stopped), on(10, stopped), {11, unknown, false, false}}, "open"},
		{"a standby never opens", []reading{{0, unknown, true, false}, {30, unknown, true, false}}, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := kinds(run(t, c.rs...)); got != c.want {
				t.Fatalf("alerts = %q, want %q", got, c.want)
			}
		})
	}

	t.Run("each app on its own key", func(t *testing.T) {
		two := []api.AppStatus{
			{Name: "home-assistant", State: api.StateStopped},
			{Name: "mosquitto", State: api.StateRunning, Health: api.StateHealthy},
		}
		as := run(t, on(0, two), on(10, two))
		if len(as) != 1 || as[0].Key != "app:home-assistant" || as[0].Severity != notify.Critical {
			t.Fatalf("alerts = %+v, want one critical open for home-assistant only", as)
		}
		if !strings.Contains(as[0].Body, "has not been running") {
			t.Errorf("body %q does not say the app is not running", as[0].Body)
		}
	})
	t.Run("a running app says it is not answering", func(t *testing.T) {
		as := run(t, on(0, unhealthy), on(10, unhealthy))
		if len(as) != 1 || !strings.Contains(as[0].Body, "without answering") {
			t.Fatalf("alerts = %+v, want the running-but-not-answering body", as)
		}
	})
}

// A process of an app killed for memory is one notice for as long as it keeps happening: it
// opens on a record within the day and says how many there are, takes its second title when
// they are often, closes on records all older than a day, and a reading that says nothing (no
// record, or not read) neither opens it nor closes it before the day is up.
func TestAppMemoryAlerter(t *testing.T) {
	ctx := context.Background()
	// The store's clock in testStore starts here and gives each record the next minute.
	t0 := time.Date(2026, 10, 7, 12, 0, 0, 0, time.UTC)
	at := func(h float64) time.Time { return t0.Add(time.Duration(h * float64(time.Hour))) }
	type reading struct {
		hour  float64   // when the host reads
		kills []float64 // the hours of the records the guest reports, oldest first
	}
	k := func(hours ...float64) []float64 { return hours }
	run := func(t *testing.T, rs ...reading) (alerts []notify.Alert, logged int) {
		fn := &fakeNotifier{}
		n, a := testStore(t, fn), &appMemoryAlerter{}
		logf := func(f string, args ...any) {
			if strings.HasPrefix(f, "memory:") {
				logged++
			}
		}
		for _, r := range rs {
			p := telemetry.AppResources{Name: "audiobookshelf", RSSKB: 300 << 10}
			for _, h := range r.kills {
				p.OOMKills = append(p.OOMKills, at(h).Unix())
			}
			a.observe(ctx, n, "n1", []telemetry.AppResources{p}, at(r.hour), logf)
		}
		return fn.alerts, logged
	}
	// "open" is the first title, "often" the second.
	kinds := func(as []notify.Alert) string {
		var out []string
		for _, a := range as {
			kind := string(a.Kind)
			if a.Kind == notify.Open && a.Title == appMemoryOftenTitle("audiobookshelf") {
				kind = "often"
			}
			out = append(out, kind)
		}
		return strings.Join(out, ",")
	}
	for _, c := range []struct {
		name   string
		rs     []reading
		want   string
		logged int
	}{
		{"no record says nothing", []reading{{1, nil}, {30, nil}}, "", 0},
		{"a kill opens once, however often it is read", []reading{{1, k(0.5)}, {1.1, k(0.5)}, {2, k(0.5)}}, "open", 1},
		{"a second kill is a line in the log, not a second notice", []reading{{1, k(0.5)}, {2, k(0.5, 1.5)}, {3, k(0.5, 1.5)}}, "open", 2},
		{"a third within the day is told again, as often", []reading{{1, k(0.5)}, {2, k(0.5, 1.5)}, {3, k(0.5, 1.5, 2.5)}, {4, k(0.5, 1.5, 2.5)}}, "open,often", 3},
		{"a loop found at the first reading opens as often", []reading{{1, k(0.5, 0.6, 0.7, 0.8)}}, "often", 1},
		{"three kills, only two of them within the day, are not often", []reading{{30, k(0.5, 20, 29)}}, "open", 1},
		{"often stays often while the count falls, then closes",
			[]reading{{3, k(0.5, 1.5, 2.5)}, {25, k(0.5, 1.5, 2.5)}, {26, k(0.5, 1.5, 2.5)}, {27, k(0.5, 1.5, 2.5)}}, "often,resolved", 1},
		{"a day without one closes it", []reading{{1, k(0.5)}, {24.4, k(0.5)}, {24.6, k(0.5)}, {25, k(0.5)}}, "open,resolved", 1},
		{"a record already a day old never opens", []reading{{30, k(0.5)}}, "", 0},
		{"a reading with no record does not close it within the day", []reading{{1, k(0.5)}, {2, nil}, {23, nil}}, "open", 1},
		{"...and closes it once it has been open a day", []reading{{1, k(0.5)}, {2, nil}, {26, nil}, {27, nil}}, "open,resolved", 1},
		{"a kill after it closed opens it again", []reading{{1, k(0.5)}, {25, k(0.5)}, {40, k(0.5, 39.5)}}, "open,resolved,open", 2},
	} {
		t.Run(c.name, func(t *testing.T) {
			as, logged := run(t, c.rs...)
			if got := kinds(as); got != c.want {
				t.Errorf("alerts = %q, want %q", got, c.want)
			}
			if logged != c.logged {
				t.Errorf("%d kills in the log, want %d", logged, c.logged)
			}
		})
	}

	as, _ := run(t, reading{1, k(0.5)}, reading{3, k(0.5, 1.5, 2.5)})
	if len(as) != 2 || as[0].Key != "app-memory:audiobookshelf" || as[0].Severity != notify.Warning || as[1].Severity != notify.Warning {
		t.Fatalf("alerts = %+v, want two warnings on the app's own key", as)
	}
	if !strings.Contains(as[0].Body, "audiobookshelf") || !strings.Contains(as[0].Body, "n1") {
		t.Errorf("body %q names neither the app nor the machine", as[0].Body)
	}
	if !strings.Contains(as[0].Body, " once in the last day") || !strings.Contains(as[1].Body, " 3 times in the last day") {
		t.Errorf("bodies %q and %q do not say how many times", as[0].Body, as[1].Body)
	}
	var full []float64
	for i := range telemetry.OOMKillsKept {
		full = append(full, 0.5+float64(i)/100)
	}
	if as, _ := run(t, reading{1, full}); len(as) != 1 || !strings.Contains(as[0].Body, "20 times or more") {
		t.Errorf("alerts = %+v, want a full reading to say it may be more", as)
	}
}

// An app over its peak is told to the household once every reading for thirty minutes was over
// it, not before, and the notice closes at the first reading that is not. What it holds is its
// memory and its swap together; an app with no declared memory has no peak, and one that could
// not be read starts the count again without closing anything.
func TestAppPeakAlerter(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 10, 7, 12, 0, 0, 0, time.UTC)
	specs := []model.AppSpec{{Name: "audiobookshelf", MinMemoryMB: 128, PeakMemoryMB: 400}, {Name: "unmeasured"}}
	type reading struct {
		min        int // minutes after t0
		anon, swap int // MB; anon 0 is an app that could not be read
	}
	run := func(t *testing.T, rs ...reading) (kinds string, logged []string) {
		fn := &fakeNotifier{}
		n, a := testStore(t, fn), &appPeakAlerter{}
		logf := func(f string, args ...any) {
			if strings.HasPrefix(f, "memory:") {
				logged = append(logged, fmt.Sprintf(f, args...))
			}
		}
		for _, r := range rs {
			ps := []telemetry.AppResources{
				{Name: "audiobookshelf", RSSKB: int64(r.anon) << 10, SwapKB: int64(r.swap) << 10},
				{Name: "unmeasured", RSSKB: 4096 << 10},
			}
			a.observe(ctx, n, "n1", specs, ps, t0.Add(time.Duration(r.min)*time.Minute), logf)
		}
		var out []string
		for _, al := range fn.alerts {
			if al.Key != appOverPeakKey("audiobookshelf") {
				t.Errorf("an alert for %q: only the app with a peak can pass one", al.Key)
			}
			out = append(out, string(al.Kind))
		}
		return strings.Join(out, ","), logged
	}
	every := func(from, to, anon, swap int) (rs []reading) {
		for m := from; m <= to; m++ {
			rs = append(rs, reading{m, anon, swap})
		}
		return rs
	}
	for _, c := range []struct {
		name   string
		rs     []reading
		want   string
		logged int
	}{
		{"within its peak says nothing", every(0, 60, 300, 50), "", 0},
		{"exactly its peak is within it", every(0, 60, 400, 0), "", 0},
		{"over for 29 minutes is not yet told", every(0, 29, 450, 0), "", 1},
		{"over for 30 is", every(0, 30, 450, 0), "open", 1},
		{"...and told once, however long it lasts", every(0, 240, 450, 0), "open", 1},
		{"swap counts: 300 MB held and 150 parked", every(0, 30, 300, 150), "open", 1},
		{"a reading within the peak starts the count again", append(append(every(0, 20, 450, 0), reading{21, 380, 0}), every(22, 51, 450, 0)...), "", 3},
		{"...and thirty minutes after it the notice opens", append(append(every(0, 20, 450, 0), reading{21, 380, 0}), every(22, 52, 450, 0)...), "open", 3},
		{"back under closes it", append(every(0, 30, 450, 0), reading{31, 390, 0}), "open,resolved", 2},
		{"an app that could not be read starts the count again", append(append(every(0, 20, 450, 0), reading{21, 0, 0}), every(22, 51, 450, 0)...), "", 2},
		{"...and closes nothing by itself", append(every(0, 30, 450, 0), reading{31, 0, 0}), "open", 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, logged := run(t, c.rs...)
			if got != c.want {
				t.Errorf("alerts = %q, want %q", got, c.want)
			}
			if len(logged) != c.logged {
				t.Errorf("logged %d lines, want %d: %q", len(logged), c.logged, logged)
			}
		})
	}
	// What the household reads names the app, what it holds and what was expected.
	fn := &fakeNotifier{}
	n, a := testStore(t, fn), &appPeakAlerter{}
	for m := 0; m <= 30; m++ {
		a.observe(ctx, n, "n1", specs, []telemetry.AppResources{{Name: "audiobookshelf", RSSKB: 450 << 10, SwapKB: 62 << 10}}, t0.Add(time.Duration(m)*time.Minute), func(string, ...any) {})
	}
	if len(fn.alerts) != 1 || fn.alerts[0].Severity != notify.Warning ||
		!strings.Contains(fn.alerts[0].Body, "holds 512 MB now") || !strings.Contains(fn.alerts[0].Body, "more than 400 MB for 30 minutes") {
		t.Errorf("the notice: %+v", fn.alerts)
	}
}

// A restart the agent made for memory counts with the kernel's kills in the app's one notice,
// which then says what Briard did; a third in a day says it keeps happening; and a restart a
// day old is forgotten.
func TestAppMemoryAlerterCountsTheAgentsOwnRestarts(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 10, 7, 12, 0, 0, 0, time.UTC)
	at := func(h float64) time.Time { return t0.Add(time.Duration(h * float64(time.Hour))) }
	fn := &fakeNotifier{}
	n, a := testStore(t, fn), &appMemoryAlerter{}
	logged := 0
	logf := func(f string, _ ...any) {
		if strings.HasPrefix(f, "memory:") {
			logged++
		}
	}
	read := func(h float64, kills ...float64) {
		p := telemetry.AppResources{Name: "audiobookshelf", RSSKB: 300 << 10}
		for _, k := range kills {
			p.OOMKills = append(p.OOMKills, at(k).Unix())
		}
		a.observe(ctx, n, "n1", []telemetry.AppResources{p}, at(h), logf)
	}
	read(0.5)
	if len(fn.alerts) != 0 {
		t.Fatalf("an alert with nothing having happened: %+v", fn.alerts)
	}
	a.restarted("audiobookshelf", at(1))
	read(1.1)
	if len(fn.alerts) != 1 || fn.alerts[0].Kind != notify.Open || !strings.Contains(fn.alerts[0].Body, "once in the last day") ||
		!strings.Contains(fn.alerts[0].Body, "so Briard restarted it") {
		t.Fatalf("after one restart: %+v", fn.alerts)
	}
	if logged != 0 {
		t.Errorf("a restart was logged as a kill: %d lines", logged)
	}
	// A kill by the kernel after it: two in the day, the newest the kernel's, so the body is the kill's.
	read(2.1, 2)
	a.restarted("audiobookshelf", at(3))
	read(3.1, 2)
	if got := fn.alerts[len(fn.alerts)-1]; len(fn.alerts) != 2 || got.Title != appMemoryOftenTitle("audiobookshelf") || !strings.Contains(got.Body, "3 times") {
		t.Fatalf("after two restarts and a kill: %d alerts, the last %+v", len(fn.alerts), got)
	}
	// A day after the last of them, with the journal's record gone too, it closes.
	read(27.2)
	if got := fn.alerts[len(fn.alerts)-1]; got.Kind != notify.Resolved {
		t.Errorf("a day after the last restart the notice is still %s", got.Kind)
	}
	if len(a.restarts) != 0 {
		t.Errorf("restarts a day old are still kept: %v", a.restarts)
	}
}
