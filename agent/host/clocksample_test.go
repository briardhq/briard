package host

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"briard.io/agent/guestagent"
	"briard.io/agent/hass"
	"briard.io/agent/quadlet"
	"briard.io/shared/api"
	"briard.io/shared/model"
	"briard.io/shared/notify"
)

// The clock sample's fixtures. `night` is any moment; the sampler has no window.
var night = time.Date(2026, 9, 23, 3, 12, 0, 0, time.Local)

func clockFixture(t *testing.T) (Config, *fakeStatus, *[]takenMember, *clockSampler) {
	t.Helper()
	took := &[]takenMember{}
	f := &fakeStatus{took: took, volume: map[string]string{"home-assistant": `{"name":"home-assistant"}`}}
	cfg := Config{
		Apps:  []model.AppSpec{{Name: "home-assistant"}},
		clock: func() time.Time { return night },
	}
	return cfg, f, took, newClockSampler()
}

// TestClockSampleTakesOneAnInterval is the history's floor: an app nobody restarts is
// still compared with an hour ago -- and only once an hour, because the observe loop asks on every
// cycle and a sampler that took one each time would snapshot a household every few seconds.
func TestClockSampleTakesOneAnInterval(t *testing.T) {
	cfg, f, took, n := clockFixture(t)
	cfg.consider(context.Background(), f, n, cfg.Apps, true, night, func(string, ...any) {})
	if len(*took) != 1 {
		t.Fatalf("took %d members, want one: %v", len(*took), *took)
	}
	svc, tr, _, ok := quadlet.ParseSnapshotMember((*took)[0].member)
	if !ok || svc != "home-assistant" || tr != quadlet.TriggerClock {
		t.Errorf("member = %q, want home-assistant's clock sample", (*took)[0].member)
	}
	cfg.consider(context.Background(), f, n, cfg.Apps, true, night.Add(30*time.Minute), func(string, ...any) {})
	if len(*took) != 1 {
		t.Errorf("a cycle inside the interval took another member: %v", *took)
	}
	cfg.consider(context.Background(), f, n, cfg.Apps, true, night.Add(clockInterval), func(string, ...any) {})
	if len(*took) != 2 {
		t.Errorf("took %d members after an interval, want the next one", len(*took))
	}
}

// TestClockSampleCountsAnyRecentMember: "hourly unless a recent one exists". A start the guest
// sampled is a sample, and an agent that restarted with an empty record must read the ring rather
// than take a member of bytes that have not changed.
func TestClockSampleCountsAnyRecentMember(t *testing.T) {
	cfg, f, took, _ := clockFixture(t)
	start := night.Add(-10 * time.Minute)
	f.members = map[string][]quadlet.SnapshotEntry{"home-assistant": {{
		Member: quadlet.SnapshotMember("home-assistant", quadlet.TriggerStart, start),
		Meta:   quadlet.SnapshotMeta{Trigger: quadlet.TriggerStart, TakenAt: start},
	}}}
	cfg.consider(context.Background(), f, newClockSampler(), cfg.Apps, true, night, func(string, ...any) {})
	if len(*took) != 0 {
		t.Errorf("a ten-minute-old start member did not count: %v", *took)
	}
	old := night.Add(-2 * time.Hour)
	f.members["home-assistant"][0].Member = quadlet.SnapshotMember("home-assistant", quadlet.TriggerStart, old)
	cfg.consider(context.Background(), f, newClockSampler(), cfg.Apps, true, night, func(string, ...any) {})
	if len(*took) != 1 {
		t.Errorf("a two-hour-old member stopped the sample being taken: %v", *took)
	}
}

// TestClockSampleFailureWaitsAnInterval: a volume that is having trouble is not helped by being
// asked every cycle, and the next sample costs the same as this one.
func TestClockSampleFailureWaitsAnInterval(t *testing.T) {
	cfg, f, took, n := clockFixture(t)
	f.snapErr = errors.New("no space left on device")
	var logged int
	logf := func(string, ...any) { logged++ }
	for i := 0; i < 5; i++ {
		cfg.consider(context.Background(), f, n, cfg.Apps, true, night.Add(time.Duration(i)*time.Minute), logf)
	}
	if len(*took) != 1 {
		t.Errorf("a failing take was retried inside the interval: %d attempts", len(*took))
	}
	if logged == 0 {
		t.Error("the failure was silent; a ring that stopped filling must say so")
	}
}

// TestClockSampleOnlyOnTheServingNode: the volume is mounted on one node. A secondary asking for a
// member is asking about data it does not hold, and the guest would refuse -- but the host must
// not ask, because "the ring is per volume" is a property of the product, not of the error.
func TestClockSampleOnlyOnTheServingNode(t *testing.T) {
	cfg, f, took, n := clockFixture(t)
	cfg.consider(context.Background(), f, n, cfg.Apps, false, night, func(string, ...any) {})
	if len(*took) != 0 {
		t.Errorf("a secondary took a member: %v", *took)
	}
}

func metaOf(t *testing.T, raw string) quadlet.SnapshotMeta {
	t.Helper()
	var meta quadlet.SnapshotMeta
	if err := json.Unmarshal([]byte(raw), &meta); err != nil {
		t.Fatalf("sidecar does not parse: %v", err)
	}
	return meta
}

// TestClockSampleIsCrashConsistentWhenTheAppCannotHoldStill: it is the one member taken against a
// running app, so the undo picker and the recorder check are entitled to know before trusting it.
// A Home Assistant that is down, too old for the view, or whose lock broke all land here.
func TestClockSampleIsCrashConsistentWhenTheAppCannotHoldStill(t *testing.T) {
	cfg, f, took, n := clockFixture(t)
	f.held = false
	var logged []string
	cfg.consider(context.Background(), f, n, cfg.Apps, true, night, func(s string, a ...any) {
		logged = append(logged, fmt.Sprintf(s, a...))
	})
	if len(*took) != 1 {
		t.Fatalf("took %d members, want one: %v", len(*took), *took)
	}
	meta := metaOf(t, (*took)[0].sidecar)
	if meta.Consistency != quadlet.Crash {
		t.Errorf("consistency = %q, want crash -- the app went on writing", meta.Consistency)
	}
	if meta.Trigger != quadlet.TriggerClock {
		t.Errorf("meta = %+v, want a clock member", meta)
	}
	// And it says so: "the clock sample is crash-consistent again" is how a household would learn
	// that Home Assistant stopped answering, or that an upgrade moved the API this leans on;
	// silence would hide that until somebody read a sidecar.
	if !strings.Contains(strings.Join(logged, "\n"), "without holding the app still") {
		t.Errorf("nothing said the app did not hold still: %v", logged)
	}
}

// TestClockSampleIsQuiescedWhenTheAppHeldStill: the whole point of asking. Home
// Assistant offers the mechanism its own backups use, and a member taken across it is
// application-consistent rather than something HA has to recover from.
func TestClockSampleIsQuiescedWhenTheAppHeldStill(t *testing.T) {
	cfg, f, took, n := clockFixture(t)
	f.held = true
	cfg.consider(context.Background(), f, n, cfg.Apps, true, night, func(string, ...any) {})
	if len(*took) != 1 {
		t.Fatalf("took %d members, want one: %v", len(*took), *took)
	}
	if got := metaOf(t, (*took)[0].sidecar).Consistency; got != quadlet.Quiesced {
		t.Errorf("consistency = %q, want quiesced", got)
	}
}

// TestTheHostNeverClaimsTheAppHeldStill keeps the class honest across the channel: the host
// renders `crash` and only the guest upgrades it, because only the guest watched the app hold. A
// host that rendered `quiesced` hopefully would turn every failure between here and the snapshot
// into a member that lies.
func TestTheHostNeverClaimsTheAppHeldStill(t *testing.T) {
	cfg, f, took, n := clockFixture(t)
	f.held = true // the guest upgrades it; what the HOST asked for is what this is about
	cfg.consider(context.Background(), f, n, cfg.Apps, true, night, func(string, ...any) {})
	if len(*took) != 1 {
		t.Fatalf("took %d members, want one: %v", len(*took), *took)
	}
	if got := metaOf(t, (*took)[0].asked).Consistency; got != quadlet.Crash {
		t.Errorf("the host asked for %q; it may only ever ask for crash", got)
	}
}

// TestClockSampleFallsBackOnAGuestThatCannotAsk: an older guest has no quiesced take, and the answer
// is the plain one — a member that says crash-consistent, which is what it is. Refusing to take a
// sample at all would leave the ring a hole for the sake of a label.
func TestClockSampleFallsBackOnAGuestThatCannotAsk(t *testing.T) {
	cfg, f, took, n := clockFixture(t)
	f.noQuiesce = true
	cfg.consider(context.Background(), f, n, cfg.Apps, true, night, func(string, ...any) {})
	if len(*took) != 1 {
		t.Fatalf("took %d members, want one: %v", len(*took), *took)
	}
	if got := metaOf(t, (*took)[0].sidecar).Consistency; got != quadlet.Crash {
		t.Errorf("consistency = %q, want crash", got)
	}
}

// TestClockSampleRefusesAnOlderGuest: the ring's verbs are capability-gated, and a guest that does not
// advertise data.member would take the old data.snapshot instead -- an unlabelled member, which is
// the one thing the sidecar exists to prevent.
func TestClockSampleRefusesAnOlderGuest(t *testing.T) {
	cfg, f, took, n := clockFixture(t)
	f.noRing = true
	cfg.consider(context.Background(), f, n, cfg.Apps, true, night, func(string, ...any) {})
	if len(*took) != 0 {
		t.Errorf("a guest without the ring's verbs was asked for a member: %v", *took)
	}
}

// The recorder check's fixtures, in a zone of their own so "05:30 local" is the zone's and not
// the test machine's.
var athens, _ = time.LoadLocation("Europe/Athens")

func dbFixture(t *testing.T) (Config, fakeStatus, *fakeDB, *dbChecker, *fakeNotifier) {
	t.Helper()
	db := &fakeDB{}
	cfg := Config{Node: "anchor-1", Apps: []model.AppSpec{{Name: "home-assistant"}}}
	return cfg, fakeStatus{db: db}, db, &dbChecker{loc: athens}, &fakeNotifier{}
}

func localAt(day, h, m int) time.Time { return time.Date(2026, 10, day, h, m, 0, 0, athens) }

// recorderStores keeps one alert store per fixture notifier across a test's asks: as in
// production, a clean check asserts "intact", which the store drops unless a damage is open --
// so a quiet night delivers nothing.
var recorderStores = map[*fakeNotifier]*alertStore{}

func askRecorder(cfg Config, g fakeStatus, d *dbChecker, n *fakeNotifier, at time.Time) {
	st := recorderStores[n]
	if st == nil {
		st = newAlertStore(filepath.Join(os.TempDir(), fmt.Sprintf("briard-alerts-%d.json", time.Now().UnixNano())), n, func(string, ...any) {})
		recorderStores[n] = st
	}
	quiet := func(string, ...any) {}
	cfg.takeReports(context.Background(), g, &outboxCollector{recorder: d}, st, quiet)
	cfg.checkRecorder(context.Background(), g, d, cfg.Apps, true, at.UTC(), quiet)
}

// TestTheRecorderCheckStartsOnceANightAtHalfPastFive: after the update window and Home
// Assistant's own purge, in the household's zone, once per night however often the loop asks.
func TestTheRecorderCheckStartsOnceANightAtHalfPastFive(t *testing.T) {
	cfg, g, db, d, n := dbFixture(t)
	askRecorder(cfg, g, d, n, localAt(1, 5, 29))
	if db.starts != 0 {
		t.Fatal("started before 05:30")
	}
	askRecorder(cfg, g, d, n, localAt(1, 5, 30))
	db.finish(hass.DBReport{Verdict: hass.VerdictClean})
	askRecorder(cfg, g, d, n, localAt(1, 5, 31)) // collects
	askRecorder(cfg, g, d, n, localAt(1, 5, 45))
	if db.starts != 1 {
		t.Fatalf("started %d times in one night, want once", db.starts)
	}
	askRecorder(cfg, g, d, n, localAt(2, 6, 31))
	if db.starts != 1 {
		t.Fatal("started after the window closed: an agent restart at noon must not check then")
	}
	askRecorder(cfg, g, d, n, localAt(3, 6, 10))
	if db.starts != 2 {
		t.Fatal("a late agent inside the window did not start the check")
	}
	if len(n.alerts) != 0 || len(db.restored) != 0 {
		t.Errorf("a clean night alerted or restored: %v %v", n.alerts, db.restored)
	}
}

// TestTheRecorderCheckNeverWaitsInTheLoop: starting it is one short call, and its report comes
// through the outbox whenever it is done, never waited for.
func TestTheRecorderCheckNeverWaitsInTheLoop(t *testing.T) {
	cfg, g, db, d, n := dbFixture(t)
	askRecorder(cfg, g, d, n, localAt(1, 5, 30))
	for i := 1; i <= 20; i++ {
		askRecorder(cfg, g, d, n, localAt(1, 5, 30+i))
	}
	if !db.running || db.starts != 1 || len(db.restored) != 0 {
		t.Fatalf("running=%t starts=%d restored=%v", db.running, db.starts, db.restored)
	}
	db.finish(hass.DBReport{Verdict: hass.VerdictCorrupt, Candidate: "/m", CandidateAt: localAt(1, 1, 0)})
	askRecorder(cfg, g, d, n, localAt(1, 5, 51))
	if len(db.restored) != 1 {
		t.Fatalf("the report was not acted on once it came: %v", db.restored)
	}
}

// TestALostCheckHoldsUpNoNight: a check whose report never comes (the guest agent restarted)
// keeps the next night from nothing.
func TestALostCheckHoldsUpNoNight(t *testing.T) {
	cfg, g, db, d, n := dbFixture(t)
	askRecorder(cfg, g, d, n, localAt(1, 5, 30))
	db.running = false // gone without a report
	askRecorder(cfg, g, d, n, localAt(2, 5, 30))
	if db.starts != 2 {
		t.Fatalf("the next night did not start a check: starts=%d", db.starts)
	}
}

// TestTheRecorderCheckNeedsTheVolumeAndHomeAssistant: only the serving node holds the ring, and
// a node without Home Assistant has nothing to check.
func TestTheRecorderCheckNeedsTheVolumeAndHomeAssistant(t *testing.T) {
	cfg, g, db, d, _ := dbFixture(t)
	cfg.checkRecorder(context.Background(), g, d, cfg.Apps, false, localAt(1, 5, 31), func(string, ...any) {})
	cfg.checkRecorder(context.Background(), g, d, []model.AppSpec{{Name: "mosquitto"}}, true, localAt(1, 5, 31), func(string, ...any) {})
	if db.starts != 0 {
		t.Fatalf("started %d times on a node that should not", db.starts)
	}
}

// TestADamagedRecorderReachesTheHousehold: repaired or not, damage is an alert, not only a row,
// and the restore is asked for exactly the member the report named.
func TestADamagedRecorderReachesTheHousehold(t *testing.T) {
	for _, tc := range []struct {
		name       string
		rep        hass.DBReport
		restoreErr error
		want       string // in the alert's body
	}{
		{"repaired", hass.DBReport{Verdict: hass.VerdictCorrupt, Candidate: "/m", CandidateAt: localAt(1, 1, 0)}, nil, "Thu 1 Oct, 01:00"},
		{"no candidate", hass.DBReport{Verdict: hass.VerdictCorrupt, Why: "no held copy checked clean"}, nil, "no held copy checked clean"},
		{"the restore refused", hass.DBReport{Verdict: hass.VerdictCorrupt, Candidate: "/m", CandidateAt: localAt(1, 1, 0)}, errors.New("not restoring: schema 48 newer than 47"), "schema 48 newer than 47"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, g, db, d, n := dbFixture(t)
			db.restoreErr = tc.restoreErr
			askRecorder(cfg, g, d, n, localAt(1, 5, 30))
			db.finish(tc.rep)
			askRecorder(cfg, g, d, n, localAt(1, 5, 31))
			if tc.rep.Candidate != "" && (len(db.restored) != 1 || db.restored[0] != tc.rep.Candidate) {
				t.Fatalf("restored %v, want the report's candidate", db.restored)
			}
			if len(n.alerts) != 1 || n.alerts[0].Kind == notify.Resolved {
				t.Fatalf("alerts %v, want one that is not a resolve", n.alerts)
			}
			if !strings.Contains(n.alerts[0].Body, tc.want) {
				t.Errorf("alert body %q does not say %q", n.alerts[0].Body, tc.want)
			}
		})
	}
}

// TestALongCheckIsWaitedFor: the walk back through the copies has no deadline, so the host keeps
// waiting for as long as the guest runs it, past the window and past midnight, and
// starts no second check meanwhile.
func TestALongCheckIsWaitedFor(t *testing.T) {
	cfg, g, db, d, n := dbFixture(t)
	askRecorder(cfg, g, d, n, localAt(1, 5, 30))
	for h := 1; h <= 26; h++ {
		askRecorder(cfg, g, d, n, localAt(1, 5, 30).Add(time.Duration(h)*time.Hour))
	}
	if db.starts != 1 {
		t.Fatalf("starts=%d: a long check was doubled", db.starts)
	}
	db.finish(hass.DBReport{Verdict: hass.VerdictCorrupt, Candidate: "/m", CandidateAt: localAt(1, 1, 0)})
	askRecorder(cfg, g, d, n, localAt(2, 8, 0))
	if len(db.restored) != 1 {
		t.Fatalf("the late report was not acted on: %v", db.restored)
	}
}

// fakeFilesTick is a guest's files tier tick: started in the background, its report in the
// outbox once it is done.
type fakeFilesTick struct {
	starts  int
	running bool
	report  *guestagent.FilesTickReport
}

func (f *fakeFilesTick) FilesTick(context.Context) (bool, error) {
	if f.running {
		return false, nil
	}
	f.starts++
	f.running = true
	return true, nil
}

func (f *fakeFilesTick) SupportsFilesTick() bool { return true }

// finish ends the running tick with this report.
func (f *fakeFilesTick) finish(r guestagent.FilesTickReport) { f.running, f.report = false, &r }

// tickCycle is one turn of the loop for the files tier: the outbox take, which hands over a
// finished tick's report once, then the tick.
func tickCycle(ctx context.Context, cfg Config, g *fakeFilesTick, u *filesTickScheduler, serving bool, now time.Time, n notify.Notifier, logf func(string, ...any)) {
	if g.report != nil {
		rep := *g.report
		g.report = nil
		cfg.filesTickReported(ctx, u, rep, now, n, logf)
	}
	cfg.tickFiles(ctx, g, u, serving, now, logf)
}

// Every five minutes, on the node that holds the volume, and never waited for: the loop starts a
// tick, keeps cycling while it runs, collects its report, and starts the next one five minutes
// after the last began.
func TestTheUserTickRunsEveryFiveMinutesAndIsNeverWaitedFor(t *testing.T) {
	cfg, g, u, n := Config{Node: "n1"}, &fakeFilesTick{}, &filesTickScheduler{}, &fakeNotifier{}
	at := time.Date(2026, 11, 2, 12, 0, 0, 0, time.UTC)
	tickCycle(context.Background(), cfg, g, u, false, at, n, t.Logf)
	if g.starts != 0 {
		t.Fatal("a node that does not hold the volume started a tick")
	}
	tickCycle(context.Background(), cfg, g, u, true, at, n, t.Logf)
	tickCycle(context.Background(), cfg, g, u, true, at.Add(5*time.Second), n, t.Logf) // still running
	if g.starts != 1 || len(n.alerts) != 0 {
		t.Fatalf("starts %d alerts %v", g.starts, n.alerts)
	}
	g.finish(guestagent.FilesTickReport{Volume: 100e9, FilesCap: 86e9, FilesFree: 80e9, Target: 4e9})
	tickCycle(context.Background(), cfg, g, u, true, at.Add(10*time.Second), n, t.Logf)
	if len(n.alerts) != 1 || n.alerts[0].Kind != notify.Resolved {
		t.Fatalf("a tick with room did not assert the condition resolved: %v", n.alerts)
	}
	tickCycle(context.Background(), cfg, g, u, true, at.Add(4*time.Minute), n, t.Logf)
	if g.starts != 1 {
		t.Error("a tick started before five minutes had passed")
	}
	tickCycle(context.Background(), cfg, g, u, true, at.Add(5*time.Minute), n, t.Logf)
	if g.starts != 2 {
		t.Error("no tick five minutes after the last")
	}
}

// A short user tier reaches the household, as an open condition with the free space in it; a tick
// that measured nothing (no app has a files area yet) says nothing either way.
func TestAShortUserTierReachesTheHousehold(t *testing.T) {
	cfg, n := Config{Node: "n1"}, &fakeNotifier{}
	for _, rep := range []guestagent.FilesTickReport{
		{},
		{Volume: 100e9, FilesCap: 20e9, FilesFree: 0.4e9, Target: 1e9, Short: true},
	} {
		g, u := &fakeFilesTick{}, &filesTickScheduler{}
		tickCycle(context.Background(), cfg, g, u, true, time.Now(), n, t.Logf)
		g.finish(rep)
		tickCycle(context.Background(), cfg, g, u, true, time.Now(), n, t.Logf)
	}
	if len(n.alerts) != 1 {
		t.Fatalf("alerts %v, want one: the unmeasured tick says nothing", n.alerts)
	}
	a := n.alerts[0]
	if a.Key != "files-storage-short" || a.Kind != notify.Open || a.Severity != notify.Warning || !strings.Contains(a.Body, "0.4 GB is left") {
		t.Errorf("alert %+v", a)
	}
}

// A resize of the data volume that ends makes the files tick due at once, however lately one ran:
// every cap is a share of the volume's size. One that changed nothing owes none, and a tick that
// was running when the resize ended is collected first, since it may have read the size before.
func TestAResizeThatEndsStartsTheFilesTick(t *testing.T) {
	rig := newResizeRig(t)
	g, u, n := &fakeFilesTick{}, &filesTickScheduler{}, &fakeNotifier{}
	at := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	tick := func(after time.Duration) {
		tickCycle(context.Background(), rig.cfg, g, u, true, at.Add(after), n, t.Logf)
	}
	grow := func(amount string, confirm bool) {
		t.Helper()
		if o := rig.resize(context.Background(), amount, confirm); o.State != api.OutcomeDone {
			t.Fatalf("resize %s: %+v", amount, o)
		}
	}
	tick(0)
	g.finish(guestagent.FilesTickReport{})
	tick(5 * time.Second)
	grow("+2G", false) // says what it would do
	tick(10 * time.Second)
	if g.starts != 1 {
		t.Fatalf("starts %d: a resize that changed nothing started a tick", g.starts)
	}

	grow("+2G", true)
	tick(15 * time.Second)
	if g.starts != 2 {
		t.Fatalf("starts %d: no tick after the volume grew, 15 s after the last", g.starts)
	}
	g.finish(guestagent.FilesTickReport{})
	tick(20 * time.Second)
	tick(25 * time.Second)
	if g.starts != 2 {
		t.Fatalf("starts %d: a second tick for one resize", g.starts)
	}

	// The next tick in its turn is running when a second resize ends.
	tick(5*time.Minute + 15*time.Second)
	grow("+1G", true)
	tick(5*time.Minute + 20*time.Second)
	if g.starts != 3 {
		t.Fatalf("starts %d while one runs", g.starts)
	}
	g.finish(guestagent.FilesTickReport{})
	tick(5*time.Minute + 25*time.Second)
	tick(5*time.Minute + 30*time.Second)
	if g.starts != 4 {
		t.Errorf("starts %d: the tick that ran through the resize was the last", g.starts)
	}

	// A guest found with a tick of its own running, as after an agent restart.
	g2, u2 := &fakeFilesTick{running: true}, &filesTickScheduler{last: at}
	grow("+1G", true)
	tickCycle(context.Background(), rig.cfg, g2, u2, true, at.Add(time.Minute), n, t.Logf)
	g2.finish(guestagent.FilesTickReport{})
	tickCycle(context.Background(), rig.cfg, g2, u2, true, at.Add(time.Minute+5*time.Second), n, t.Logf)
	tickCycle(context.Background(), rig.cfg, g2, u2, true, at.Add(time.Minute+10*time.Second), n, t.Logf)
	if g2.starts != 1 {
		t.Errorf("starts %d: the guest's own tick was taken for the one owed", g2.starts)
	}
}
