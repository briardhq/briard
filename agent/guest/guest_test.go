package guest

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	"briard.io/agent/guestagent"
	"briard.io/shared/model"
)

// fakeControl records the guest-channel calls Manager makes and returns canned data.
type fakeControl struct {
	started, stopped        []string
	active                  bool
	activeErr               error
	system                  string   // current system path (SystemPath)
	switches                []string // closures passed to Switch, in order
	switchErr               error    // Switch returns this (converge can't reach the staged closure)
	stagedBoot              []string // closures passed to StageBoot, in order (V3.17c2)
	stageBootErr            error
	snapDataDir, snapTo     string
	snapErr                 error
	restoreFrom, restoreDir string
	restored                bool
	pins                    []string // image refs passed to PayloadPin, in order
	pinErr                  error
	startErr                error                                  // PayloadStart returns this (to trigger a rollback)
	restoreHangs            bool                                   // Restore blocks until ctx expires (a wedged guest, B.9)
	components              map[string]guestagent.SystemComponents // keyed by closure ("" = booted), V3.17c1
	componentsFor           []string                               // closures Components was asked about, in order
	componentsErr           error
	collected               int // CollectGarbage calls
	collectErr              error
	staged                  []string // closures passed to Stage, in order (V3.17b)
	stagedFrom              []guestagent.StageSource
	stageErr                error
	certs                   []string // cert|key pairs passed to WriteCert, in order
	gcDir, gcPrefix         string
	gcKeep                  int
	ops                     []string // ordered log of maintenance/lifecycle ops (for sequencing)
	paused, resumed         int
	activeHook              func(ctx context.Context) // B.13: inspect the ctx PayloadActive receives
	health                  bool                      // PayloadHealth in-guest result (used when healthVerb is set)
	healthVerb              bool                      // when false, PayloadHealth errors so probeReady falls back to the host-side GET (the default keeps HTTP-server-based tests exercising the fallback)
}

func (f *fakeControl) PayloadStart(_ context.Context, unit string) error {
	f.started = append(f.started, unit)
	f.ops = append(f.ops, "start")
	return f.startErr
}
func (f *fakeControl) PayloadStop(_ context.Context, unit string) error {
	f.stopped = append(f.stopped, unit)
	f.ops = append(f.ops, "stop")
	return nil
}
func (f *fakeControl) PayloadActive(ctx context.Context, _ string) (bool, error) {
	if f.activeHook != nil {
		f.activeHook(ctx)
	}
	return f.active, f.activeErr
}
func (f *fakeControl) PayloadHealth(context.Context, string) (bool, error) {
	if !f.healthVerb {
		return false, errors.New(`guestagent: unknown verb "payload.health"`) // old guest -> probeReady falls back
	}
	return f.health, nil
}
func (f *fakeControl) SystemPath(context.Context) (string, error) { return f.system, nil }
func (f *fakeControl) Components(_ context.Context, closure string) (guestagent.SystemComponents, error) {
	f.componentsFor = append(f.componentsFor, closure)
	return f.components[closure], f.componentsErr
}
func (f *fakeControl) Stage(_ context.Context, closure string, src guestagent.StageSource) error {
	f.staged = append(f.staged, closure)
	f.stagedFrom = append(f.stagedFrom, src)
	f.ops = append(f.ops, "stage")
	return f.stageErr
}
func (f *fakeControl) Switch(_ context.Context, closure string) error {
	f.switches = append(f.switches, closure)
	f.ops = append(f.ops, "switch")
	return f.switchErr
}
func (f *fakeControl) StageBoot(_ context.Context, closure string) error {
	f.stagedBoot = append(f.stagedBoot, closure)
	f.ops = append(f.ops, "stageboot")
	return f.stageBootErr
}

// "storegc", not "gc" -- GCSnapshots already owns "gc" in this log, and the two are
// different operations on different things (btrfs snapshots vs the nix store).
func (f *fakeControl) CollectGarbage(context.Context) error {
	f.collected++
	f.ops = append(f.ops, "storegc")
	return f.collectErr
}
func (f *fakeControl) PayloadPin(_ context.Context, ref string) error {
	f.pins = append(f.pins, ref)
	f.ops = append(f.ops, "pin")
	return f.pinErr
}
func (f *fakeControl) WriteCert(_ context.Context, cert, key string) error {
	f.certs = append(f.certs, cert+"|"+key)
	f.ops = append(f.ops, "cert")
	return nil
}
func (f *fakeControl) Snapshot(_ context.Context, dataDir, dest string) error {
	f.snapDataDir, f.snapTo = dataDir, dest
	f.ops = append(f.ops, "snapshot")
	return f.snapErr
}
func (f *fakeControl) Restore(ctx context.Context, dataDir, src string) error {
	f.restoreDir, f.restoreFrom, f.restored = dataDir, src, true
	f.ops = append(f.ops, "restore")
	if f.restoreHangs { // simulate a wedged guest: block until the (bounded) rollback ctx expires
		<-ctx.Done()
		return ctx.Err()
	}
	return nil
}
func (f *fakeControl) GCSnapshots(_ context.Context, dir, prefix string, keep int) error {
	f.gcDir, f.gcPrefix, f.gcKeep = dir, prefix, keep
	f.ops = append(f.ops, "gc")
	return nil
}
func (f *fakeControl) ReactorPause(context.Context, string) error {
	f.paused++
	f.ops = append(f.ops, "pause")
	return nil
}
func (f *fakeControl) ReactorResume(context.Context, string) error {
	f.resumed++
	f.ops = append(f.ops, "resume")
	return nil
}

var haSpec = model.ServiceSpec{Name: "home-assistant", Image: "ghcr.io/home-assistant:pinned", DataDir: "/data/ha"}

func newManager(ctl control, healthURL string) *Manager {
	return NewManager(ctl, Config{
		HealthURL:    healthURL,
		gateInterval: time.Millisecond, // poll fast in tests; total wait bounded by ctx
		idFn:         func() string { return "ID" },
	})
}

func codeServer(t *testing.T, status int) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// newPromoterManager configures promoter-coordinated quiesce (M3.4).
func newPromoterManager(ctl control, healthURL string) *Manager {
	return NewManager(ctl, Config{
		HealthURL:      healthURL,
		gateInterval:   time.Millisecond,
		ReactorSnippet: "briard",
		idFn:           func() string { return "ID" },
	})
}

func TestStartStopDrivePayloadUnit(t *testing.T) {
	f := &fakeControl{}
	m := newManager(f, "")
	if err := m.Start(context.Background(), haSpec); err != nil {
		t.Fatal(err)
	}
	if err := m.Stop(context.Background(), haSpec); err != nil {
		t.Fatal(err)
	}
	if len(f.started) != 1 || f.started[0] != "podman-home-assistant.service" {
		t.Errorf("started = %v", f.started)
	}
	if len(f.stopped) != 1 || f.stopped[0] != "podman-home-assistant.service" {
		t.Errorf("stopped = %v", f.stopped)
	}
}

func TestHealthReadyOnActiveUnitAnd200(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	m := newManager(&fakeControl{active: true}, srv.URL)
	h, err := m.Health(context.Background(), haSpec)
	if err != nil {
		t.Fatal(err)
	}
	if !h.Running || !h.Ready {
		t.Errorf("Health = %+v, want Running && Ready", h)
	}
}

// A running unit whose /healthz fails is a rollback trigger: Running but not Ready.
func TestHealthNotReadyWhenProbeFails(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	m := newManager(&fakeControl{active: true}, srv.URL)
	h, err := m.Health(context.Background(), haSpec)
	if err != nil {
		t.Fatal(err)
	}
	if !h.Running || h.Ready {
		t.Errorf("Health = %+v, want Running && !Ready", h)
	}
}

// An inactive unit is never probed and never ready.
func TestHealthInactiveUnitSkipsProbe(t *testing.T) {
	m := newManager(&fakeControl{active: false}, "http://127.0.0.1:1/should-not-be-hit")
	h, err := m.Health(context.Background(), haSpec)
	if err != nil {
		t.Fatal(err)
	}
	if h.Running || h.Ready {
		t.Errorf("Health = %+v, want all false", h)
	}
}

func TestHealthPropagatesControlError(t *testing.T) {
	m := newManager(&fakeControl{activeErr: errors.New("channel down")}, "")
	if _, err := m.Health(context.Background(), haSpec); err == nil {
		t.Fatal("expected error")
	}
}

// When the guest supports payload.health, readiness follows the IN-GUEST probe, NOT a host-side
// GET of the VIP — so the health-gate works under a substrate where the host can't reach the VIP
// (macvtap). A failable pair: the host URL always says the opposite of the verb.
func TestHealthPrefersInGuestProbe(t *testing.T) {
	// Host-side GET of this URL would 200, but the in-guest verb says sick: Ready must be false.
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	defer up.Close()
	m := newManager(&fakeControl{active: true, healthVerb: true, health: false}, up.URL)
	if h, err := m.Health(context.Background(), haSpec); err != nil || !h.Running || h.Ready {
		t.Errorf("Health = %+v, err=%v; want Running && !Ready (in-guest false wins over host 200)", h, err)
	}
	// Converse: verb true -> Ready even though the host URL is unreachable (never touched).
	m = newManager(&fakeControl{active: true, healthVerb: true, health: true}, "http://127.0.0.1:1/unreachable")
	if h, err := m.Health(context.Background(), haSpec); err != nil || !h.Ready {
		t.Errorf("Health = %+v, err=%v; want Ready (in-guest true, host URL never touched)", h, err)
	}
}

// B.13: awaitReady must poll on a context detached from the upgrade deadline. Otherwise a
// deadline that fires *inside* a control-channel call closes the channel mid-call, and the
// rollback that reuses that channel then fails to restore. Assert the ctx PayloadActive
// receives does not observe the upgrade ctx's cancellation.
func TestAwaitReadyPollsOnDetachedContext(t *testing.T) {
	srv := codeServer(t, http.StatusServiceUnavailable) // running but never ready → keep polling
	f := &fakeControl{active: true}
	m := newManager(f, srv.URL)

	ctx, cancel := context.WithCancel(context.Background())
	var pollCtxCancelled, fired bool
	f.activeHook = func(hctx context.Context) {
		if fired {
			return
		}
		fired = true
		cancel()                             // simulate the upgrade deadline firing during the call
		pollCtxCancelled = hctx.Err() != nil // fixed: poll ctx is detached, so still live here
	}

	if err := m.AwaitReady(ctx, haSpec); err == nil {
		t.Fatal("awaitReady should return the health-gate deadline error")
	}
	if pollCtxCancelled {
		t.Fatal("health poll ran on the upgrade ctx: a mid-call deadline would close the channel and break rollback (B.13)")
	}
}

// Snapshot cuts at the service's DataDir, names a per-service subvolume, and pins the
// current generation into a self-contained ref.
func TestSnapshotProducesPinnedRef(t *testing.T) {
	f := &fakeControl{system: "/nix/store/old-nixos-system"}
	m := newManager(f, "")
	ref, err := m.Snapshot(context.Background(), haSpec)
	if err != nil {
		t.Fatal(err)
	}
	want := SnapshotRef{
		Service:   "home-assistant",
		DataDir:   "/data/ha",
		Subvolume: "/data/.snapshots/home-assistant-ID",
		System:    "/nix/store/old-nixos-system",
	}
	if ref != want {
		t.Errorf("ref = %+v, want %+v", ref, want)
	}
	if f.snapDataDir != "/data/ha" || f.snapTo != want.Subvolume {
		t.Errorf("snapshot(%q, %q), want (/data/ha, %q)", f.snapDataDir, f.snapTo, want.Subvolume)
	}
}

func TestSnapshotFailsBeforeReturningRef(t *testing.T) {
	m := newManager(&fakeControl{snapErr: errors.New("btrfs boom")}, "")
	if _, err := m.Snapshot(context.Background(), haSpec); err == nil {
		t.Fatal("expected error")
	}
}

// Restore is driven entirely by the self-contained ref (DataDir + Subvolume).
func TestRestoreUsesRefFields(t *testing.T) {
	f := &fakeControl{}
	m := newManager(f, "")
	ref := SnapshotRef{DataDir: "/data/ha", Subvolume: "/data/ha/.snapshots/home-assistant-ID"}
	if err := m.Restore(context.Background(), ref); err != nil {
		t.Fatal(err)
	}
	if f.restoreDir != ref.DataDir || f.restoreFrom != ref.Subvolume {
		t.Errorf("restore(%q, %q), want (%q, %q)", f.restoreDir, f.restoreFrom, ref.DataDir, ref.Subvolume)
	}
}

// A healthy upgrade: quiesce → snapshot → switch to target → start → ready. The new
// system stays (no revert), no data is restored, and the ref pins the old closure.
func TestUpgradeSuccessKeepsNewSystem(t *testing.T) {
	srv := codeServer(t, http.StatusOK)
	f := &fakeControl{active: true, system: "/nix/store/old"}
	m := newManager(f, srv.URL)
	ref, err := m.Upgrade(context.Background(), haSpec, "/nix/store/new")
	if err != nil {
		t.Fatalf("Upgrade: %v", err)
	}
	if !reflect.DeepEqual(f.switches, []string{"/nix/store/new"}) {
		t.Errorf("switches = %v, want [/nix/store/new] (no rollback)", f.switches)
	}
	if f.restored {
		t.Error("success must not restore data")
	}
	if ref.System != "/nix/store/old" {
		t.Errorf("ref.System = %q, want the pre-upgrade closure", ref.System)
	}
	if len(f.stopped) != 1 || len(f.started) != 1 {
		t.Errorf("lifecycle = stop%d/start%d, want quiesce+restart (1/1)", len(f.stopped), len(f.started))
	}
}

// A broken upgrade trips the health-gate: switch to target, never ready, then restore
// {code + data} together — switch back to the old closure AND restore the snapshot.
func TestUpgradeRollsBackOnHealthGate(t *testing.T) {
	srv := codeServer(t, http.StatusServiceUnavailable) // never ready
	f := &fakeControl{active: true, system: "/nix/store/old"}
	m := newManager(f, srv.URL)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	ref, err := m.Upgrade(ctx, haSpec, "/nix/store/new")
	if err == nil {
		t.Fatal("expected a rollback error")
	}
	if !reflect.DeepEqual(f.switches, []string{"/nix/store/new", "/nix/store/old"}) {
		t.Errorf("switches = %v, want [new, old] (forward then revert)", f.switches)
	}
	if !f.restored || f.restoreFrom != ref.Subvolume {
		t.Errorf("data not restored to ref subvolume (restored=%v from=%q)", f.restored, f.restoreFrom)
	}
	if len(f.stopped) != 2 || len(f.started) != 2 {
		t.Errorf("lifecycle = stop%d/start%d, want quiesce+rollback (2/2)", len(f.stopped), len(f.started))
	}
}

// fakeAssessor drives the differential S1 gate: a canned verdict + a record of when it
// was consulted, to assert the baseline is taken before quiesce and Assess after the
// floor.
type fakeAssessor struct {
	verdict     Verdict
	baselineErr error
	assessErr   error
	baseCalls   int
	assessCalls int
	baseline    Baseline
}

func (a *fakeAssessor) Baseline(context.Context) (Baseline, error) {
	a.baseCalls++
	return "pre-sample", a.baselineErr
}

func (a *fakeAssessor) Assess(_ context.Context, base Baseline) (Verdict, string, error) {
	a.assessCalls++
	a.baseline = base
	return a.verdict, string(a.verdict) + "-reason", a.assessErr
}

func managerWithAssessor(ctl control, healthURL string, a ReadinessAssessor) *Manager {
	return NewManager(ctl, Config{
		HealthURL:         healthURL,
		gateInterval:      time.Millisecond,
		ReadinessAssessor: a,
		idFn:              func() string { return "ID" },
	})
}

// A Rollback verdict from the assessor trips the {code+data} rollback even though the
// HTTP-200 floor is satisfied — the differential gate catches what liveness cannot.
func TestUpgradeReadinessRollback(t *testing.T) {
	srv := codeServer(t, http.StatusOK) // floor passes
	f := &fakeControl{active: true, system: "/nix/store/old"}
	a := &fakeAssessor{verdict: VerdictRollback}
	m := managerWithAssessor(f, srv.URL, a)
	if _, err := m.Upgrade(context.Background(), haSpec, "/nix/store/new"); err == nil {
		t.Fatal("expected a rollback error from the readiness gate")
	}
	if a.baseCalls != 1 || a.assessCalls != 1 {
		t.Errorf("assessor calls: baseline=%d assess=%d, want 1/1", a.baseCalls, a.assessCalls)
	}
	if a.baseline != "pre-sample" {
		t.Errorf("Assess got baseline %v, want the token Baseline returned", a.baseline)
	}
	if !reflect.DeepEqual(f.switches, []string{"/nix/store/new", "/nix/store/old"}) {
		t.Errorf("switches = %v, want [new, old] (floor passed, gate reverted)", f.switches)
	}
	if !f.restored {
		t.Error("readiness rollback must restore data too ({code+data})")
	}
}

// A Hold verdict keeps the upgrade (delivery is V3.5) — no rollback, new code stays.
func TestUpgradeReadinessHoldKeeps(t *testing.T) {
	srv := codeServer(t, http.StatusOK)
	f := &fakeControl{active: true, system: "/nix/store/old"}
	a := &fakeAssessor{verdict: VerdictHold}
	m := managerWithAssessor(f, srv.URL, a)
	if _, err := m.Upgrade(context.Background(), haSpec, "/nix/store/new"); err != nil {
		t.Fatalf("Hold must keep the upgrade, got error: %v", err)
	}
	if !reflect.DeepEqual(f.switches, []string{"/nix/store/new"}) {
		t.Errorf("switches = %v, want [new] (Hold keeps, no revert)", f.switches)
	}
	if f.restored {
		t.Error("Hold must not restore data")
	}
}

// A Pass verdict keeps the upgrade silently.
func TestUpgradeReadinessPass(t *testing.T) {
	srv := codeServer(t, http.StatusOK)
	f := &fakeControl{active: true, system: "/nix/store/old"}
	a := &fakeAssessor{verdict: VerdictPass}
	m := managerWithAssessor(f, srv.URL, a)
	if _, err := m.Upgrade(context.Background(), haSpec, "/nix/store/new"); err != nil {
		t.Fatalf("Upgrade: %v", err)
	}
	if f.restored || !reflect.DeepEqual(f.switches, []string{"/nix/store/new"}) {
		t.Errorf("Pass must keep the upgrade (switches=%v restored=%v)", f.switches, f.restored)
	}
}

// The gate degrades safely: a baseline-capture failure falls through to the floor-only
// gate (Assess is never consulted) and the upgrade is kept — S1 never blocks an upgrade
// because its own telemetry failed.
func TestUpgradeReadinessBaselineFailureDegrades(t *testing.T) {
	srv := codeServer(t, http.StatusOK)
	f := &fakeControl{active: true, system: "/nix/store/old"}
	a := &fakeAssessor{verdict: VerdictRollback, baselineErr: errors.New("HA API down")}
	m := managerWithAssessor(f, srv.URL, a)
	if _, err := m.Upgrade(context.Background(), haSpec, "/nix/store/new"); err != nil {
		t.Fatalf("baseline failure must degrade to floor-only, got error: %v", err)
	}
	if a.assessCalls != 0 {
		t.Errorf("Assess consulted %d times after a baseline failure, want 0", a.assessCalls)
	}
	if f.restored {
		t.Error("degraded gate must not roll back (the floor stood)")
	}
}

// An assess failure also degrades to keep (never auto-rollback on our own signal
// breaking), even when the canned verdict would have been Rollback.
func TestUpgradeReadinessAssessFailureDegrades(t *testing.T) {
	srv := codeServer(t, http.StatusOK)
	f := &fakeControl{active: true, system: "/nix/store/old"}
	a := &fakeAssessor{verdict: VerdictRollback, assessErr: errors.New("settle timed out")}
	m := managerWithAssessor(f, srv.URL, a)
	if _, err := m.Upgrade(context.Background(), haSpec, "/nix/store/new"); err != nil {
		t.Fatalf("assess failure must degrade to keep, got error: %v", err)
	}
	if f.restored {
		t.Error("assess failure must not roll back")
	}
}

// UpgradePayload consults the same gate.
func TestUpgradePayloadReadinessRollback(t *testing.T) {
	srv := codeServer(t, http.StatusOK)
	f := &fakeControl{active: true, system: "/nix/store/old"}
	a := &fakeAssessor{verdict: VerdictRollback}
	m := managerWithAssessor(f, srv.URL, a)
	if _, err := m.UpgradePayload(context.Background(), haSpec, "img:old", "img:new"); err == nil {
		t.Fatal("expected a rollback error from the readiness gate")
	}
	if a.assessCalls != 1 {
		t.Errorf("assess calls = %d, want 1", a.assessCalls)
	}
	if !f.restored {
		t.Error("payload readiness rollback must restore data")
	}
}

// Under promoter coordination, a healthy upgrade brackets the swap with pause→resume
// and re-raises the promoter target (payload + VIP) instead of a bare payload start.
func TestUpgradePromoterSuccessSequence(t *testing.T) {
	srv := codeServer(t, http.StatusOK)
	f := &fakeControl{active: true, system: "/nix/store/old"}
	m := newPromoterManager(f, srv.URL)
	if _, err := m.Upgrade(context.Background(), haSpec, "/nix/store/new"); err != nil {
		t.Fatalf("Upgrade: %v", err)
	}
	// No `syspin` step: B.53 removed the whole-OS pin, so an upgrade touches this node's
	// generation and nothing on the replicated volume. The exact-sequence comparison is what
	// enforces that -- an extra op fails it. (Not asserted separately as an absence: the
	// control interface no longer declares SystemPin, so re-introducing one would not compile.)
	// storegc sits at the END, after the gate: commit is the only trigger (V3.17c2 phase C),
	// which is what keeps a collection out of every window where a rollback is still possible.
	// ("gc", the btrfs snapshot prune, is absent only because this fixture sets no retention.)
	want := []string{"pause", "stop", "snapshot", "switch", "start", "storegc", "resume"}
	if !reflect.DeepEqual(f.ops, want) {
		t.Errorf("ops = %v, want %v", f.ops, want)
	}
	if f.paused != 1 || f.resumed != 1 {
		t.Errorf("pause/resume = %d/%d, want 1/1", f.paused, f.resumed)
	}
}

// The negative that gives the one above its meaning: a ROLLED-BACK upgrade must NOT collect.
// The node is back on its old generation, and that generation is exactly what a collection
// would be free to drop -- the single place this mechanism could do real harm.
func TestUpgradeDoesNotCollectTheStoreOnRollback(t *testing.T) {
	srv := codeServer(t, http.StatusServiceUnavailable) // never ready -> rollback
	f := &fakeControl{active: true, system: "/nix/store/old"}
	m := newPromoterManager(f, srv.URL)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if _, err := m.Upgrade(ctx, haSpec, "/nix/store/new"); err == nil {
		t.Fatal("expected a rollback error")
	}
	if f.collected != 0 {
		t.Errorf("collected %d times on a rolled-back upgrade, want 0", f.collected)
	}
}

// A broken upgrade under promoter coordination rolls back {code + data} AND still
// resumes the promoter — recovery must never leave the resource unmanaged.
func TestUpgradePromoterRollbackAlwaysResumes(t *testing.T) {
	srv := codeServer(t, http.StatusServiceUnavailable) // never ready
	f := &fakeControl{active: true, system: "/nix/store/old"}
	m := newPromoterManager(f, srv.URL)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if _, err := m.Upgrade(ctx, haSpec, "/nix/store/new"); err == nil {
		t.Fatal("expected a rollback error")
	}
	// No storegc anywhere: a rolled-back upgrade never reaches commit, so it never collects.
	want := []string{"pause", "stop", "snapshot", "switch", "start", "switch", "stop", "restore", "start", "resume"}
	if !reflect.DeepEqual(f.ops, want) {
		t.Errorf("ops = %v, want %v", f.ops, want)
	}
	if f.resumed != 1 {
		t.Errorf("promoter must resume exactly once even on rollback, got %d", f.resumed)
	}
	// The rollback target is ref.System, read from /run/current-system when the snapshot was
	// taken -- never from a pin. That is why B.53's removal left this leg intact.
	if !reflect.DeepEqual(f.switches, []string{"/nix/store/new", "/nix/store/old"}) {
		t.Errorf("switches = %v, want [new, old]", f.switches)
	}
}

// A snapshot failure aborts before any switch — nothing to roll back.
func TestUpgradeAbortsIfSnapshotFails(t *testing.T) {
	f := &fakeControl{active: true, system: "/nix/store/old", snapErr: errors.New("btrfs boom")}
	m := newManager(f, "")
	if _, err := m.Upgrade(context.Background(), haSpec, "/nix/store/new"); err == nil {
		t.Fatal("expected error")
	}
	if len(f.switches) != 0 {
		t.Errorf("must not switch when snapshot failed, switches = %v", f.switches)
	}
}

// A successful upgrade prunes old snapshots to the retention bound (V1.2b), passing the
// service's snapshot dir/prefix and keep count.
func TestUpgradeGCsSnapshotsWhenRetentionSet(t *testing.T) {
	srv := codeServer(t, http.StatusOK)
	f := &fakeControl{active: true, system: "/nix/store/old"}
	m := NewManager(f, Config{HealthURL: srv.URL, gateInterval: time.Millisecond, SnapshotRetention: 3, idFn: func() string { return "ID" }})
	if _, err := m.Upgrade(context.Background(), haSpec, "/nix/store/new"); err != nil {
		t.Fatal(err)
	}
	if f.gcDir != "/data/.snapshots" || f.gcPrefix != "home-assistant-" || f.gcKeep != 3 {
		t.Errorf("gc = dir=%q prefix=%q keep=%d, want /data/.snapshots home-assistant- 3", f.gcDir, f.gcPrefix, f.gcKeep)
	}
}

// With retention 0 (default), no GC runs — the pre-V1.2b unbounded behaviour.
func TestUpgradeNoGCWhenRetentionZero(t *testing.T) {
	srv := codeServer(t, http.StatusOK)
	f := &fakeControl{active: true, system: "/nix/store/old"}
	m := newManager(f, srv.URL)
	if _, err := m.Upgrade(context.Background(), haSpec, "/nix/store/new"); err != nil {
		t.Fatal(err)
	}
	for _, op := range f.ops {
		if op == "gc" {
			t.Fatalf("must not GC when retention is 0, ops = %v", f.ops)
		}
	}
}

// A healthy payload upgrade re-pins the new image and keeps it (no rollback). The pin
// is the code half (no OS switch); the pre-upgrade image is the rollback point.
func TestUpgradePayloadSuccessKeepsNewImage(t *testing.T) {
	srv := codeServer(t, http.StatusOK)
	f := &fakeControl{active: true}
	m := newManager(f, srv.URL)
	ref, err := m.UpgradePayload(context.Background(), haSpec, "img:v0", "img:v1")
	if err != nil {
		t.Fatalf("UpgradePayload: %v", err)
	}
	if !reflect.DeepEqual(f.pins, []string{"img:v1"}) {
		t.Errorf("pins = %v, want [img:v1] (no rollback)", f.pins)
	}
	if f.restored {
		t.Error("success must not restore data")
	}
	if len(f.switches) != 0 {
		t.Errorf("a payload upgrade must not switch the system, got %v", f.switches)
	}
	if ref.Image != "img:v0" {
		t.Errorf("ref.Image = %q, want the pre-upgrade image", ref.Image)
	}
}

// A broken payload upgrade trips the health-gate: re-pin the new image, never ready,
// then revert {image + data} together — re-pin the old image AND restore the snapshot.
func TestUpgradePayloadRollsBackOnHealthGate(t *testing.T) {
	srv := codeServer(t, http.StatusServiceUnavailable) // never ready
	f := &fakeControl{active: true}
	m := newManager(f, srv.URL)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	ref, err := m.UpgradePayload(ctx, haSpec, "img:v0", "img:v1")
	if err == nil {
		t.Fatal("expected a rollback error")
	}
	if !reflect.DeepEqual(f.pins, []string{"img:v1", "img:v0"}) {
		t.Errorf("pins = %v, want [v1, v0] (forward then revert)", f.pins)
	}
	if !f.restored || f.restoreFrom != ref.Subvolume {
		t.Errorf("data not restored to ref subvolume (restored=%v from=%q)", f.restored, f.restoreFrom)
	}
}

// Under promoter coordination, a broken payload upgrade rolls back {image + data} AND
// still resumes the promoter — recovery must never leave the resource unmanaged.
func TestUpgradePayloadPromoterRollbackAlwaysResumes(t *testing.T) {
	srv := codeServer(t, http.StatusServiceUnavailable)
	f := &fakeControl{active: true}
	m := newPromoterManager(f, srv.URL)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if _, err := m.UpgradePayload(ctx, haSpec, "img:v0", "img:v1"); err == nil {
		t.Fatal("expected a rollback error")
	}
	want := []string{"pause", "stop", "snapshot", "pin", "start", "pin", "stop", "restore", "start", "resume"}
	if !reflect.DeepEqual(f.ops, want) {
		t.Errorf("ops = %v, want %v", f.ops, want)
	}
	if f.resumed != 1 {
		t.Errorf("promoter must resume exactly once even on rollback, got %d", f.resumed)
	}
}

// A wedged guest (restore never completes) must not hang recovery forever: RollbackTimeout
// caps the detached rollback context, so UpgradePayload returns instead of blocking (B.9).
func TestRollbackBoundedByTimeout(t *testing.T) {
	f := &fakeControl{active: true, system: "/nix/store/old", startErr: errors.New("boom"), restoreHangs: true}
	m := NewManager(f, Config{RollbackTimeout: 50 * time.Millisecond, idFn: func() string { return "ID" }})
	done := make(chan error, 1)
	go func() {
		_, err := m.UpgradePayload(context.Background(), haSpec, "img:v0", "img:v1")
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected a rollback error from the wedged restore")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("UpgradePayload hung — the rollback is not bounded (B.9)")
	}
}

// V3.17c1: every boot-critical component, one at a time, must force a reboot — the table
// is exhaustive over the struct on purpose (AGENTS §10: decision logic, enumerated). A
// field added to SystemComponents without a case here is the drift this guards against:
// it would silently be treated as switch-safe, which is the one wrong answer that cannot
// be recovered from, since by the time it matters the running system is already replaced.
func TestActivationForEachComponentForcesReboot(t *testing.T) {
	base := guestagent.SystemComponents{
		Kernel:        "/nix/store/aaa-linux/bzImage",
		Initrd:        "/nix/store/bbb-initrd/initrd",
		KernelModules: "/nix/store/ccc-modules",
		Systemd:       "/nix/store/ddd-systemd",
		KernelParams:  "console=ttyS0 loglevel=4",
	}
	for _, tc := range []struct {
		name  string
		mutit func(*guestagent.SystemComponents)
	}{
		{"kernel", func(c *guestagent.SystemComponents) { c.Kernel = "/nix/store/zzz-linux/bzImage" }},
		{"initrd", func(c *guestagent.SystemComponents) { c.Initrd = "/nix/store/zzz-initrd/initrd" }},
		{"kernel-modules", func(c *guestagent.SystemComponents) { c.KernelModules = "/nix/store/zzz-modules" }},
		{"systemd", func(c *guestagent.SystemComponents) { c.Systemd = "/nix/store/zzz-systemd" }},
		{"kernel-params", func(c *guestagent.SystemComponents) { c.KernelParams = "console=ttyS0 loglevel=7" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target := base
			tc.mutit(&target)
			method, reasons := ActivationFor(base, target)
			if method != ActivateReboot {
				t.Errorf("%s changed but method = %q, want reboot", tc.name, method)
			}
			if !reflect.DeepEqual(reasons, []string{tc.name}) {
				t.Errorf("reasons = %v, want [%s] (the decision must say what forced it)", reasons, tc.name)
			}
		})
	}
}

// An identical target is a switch. This is the assertion that keeps the reboot rule from
// being vacuously "always reboot", which would pass every test above while making every
// update an outage on a single-node green.
func TestActivationForIdenticalIsSwitch(t *testing.T) {
	c := guestagent.SystemComponents{Kernel: "/nix/store/aaa", Initrd: "/nix/store/bbb", KernelModules: "/nix/store/ccc", Systemd: "/nix/store/ddd", KernelParams: "quiet"}
	method, reasons := ActivationFor(c, c)
	if method != ActivateSwitch || reasons != nil {
		t.Errorf("identical components = %q %v, want switch with no reasons", method, reasons)
	}
}

// A real incremental release — new units, new etc, same kernel — is a switch. This is the
// common case V3.17 delivers (measured 74 MB of a 1.6 GB closure), so if it ever reads as
// a reboot the epoch has made every routine update cost a boot.
func TestActivationForUserlandOnlyChangeIsSwitch(t *testing.T) {
	booted := guestagent.SystemComponents{Kernel: "/nix/store/aaa", Initrd: "/nix/store/bbb", KernelModules: "/nix/store/ccc", Systemd: "/nix/store/ddd", KernelParams: "quiet"}
	target := booted // the toplevel/etc/units differ, but none of THESE do
	method, _ := ActivationFor(booted, target)
	if method != ActivateSwitch {
		t.Errorf("userland-only change = %q, want switch", method)
	}
}

// Several at once (a nixpkgs bump) reports all of them, not just the first — the log has
// to be honest about the size of the change it is about to make.
func TestActivationForReportsEveryReason(t *testing.T) {
	booted := guestagent.SystemComponents{Kernel: "a", Initrd: "b", KernelModules: "c", Systemd: "d", KernelParams: "p"}
	target := guestagent.SystemComponents{Kernel: "A", Initrd: "B", KernelModules: "C", Systemd: "d", KernelParams: "p"}
	method, reasons := ActivationFor(booted, target)
	if method != ActivateReboot || !reflect.DeepEqual(reasons, []string{"kernel", "initrd", "kernel-modules"}) {
		t.Errorf("= %q %v, want reboot [kernel initrd kernel-modules]", method, reasons)
	}
}

// ActivationMethod diffs the target against the BOOTED generation, not the current one —
// asserted by which closures it asks about, since after a switch-only update the two differ
// and only the booted one describes the kernel actually running.
func TestActivationMethodDiffsAgainstBooted(t *testing.T) {
	f := &fakeControl{components: map[string]guestagent.SystemComponents{
		"":             {Kernel: "a", Initrd: "b", KernelModules: "c", Systemd: "d", KernelParams: "p"},
		"/nix/store/t": {Kernel: "a", Initrd: "b", KernelModules: "c", Systemd: "d", KernelParams: "p"},
	}}
	m := newManager(f, "")
	method, _, err := m.ActivationMethod(context.Background(), "/nix/store/t")
	if err != nil {
		t.Fatal(err)
	}
	if method != ActivateSwitch {
		t.Errorf("method = %q, want switch", method)
	}
	if !reflect.DeepEqual(f.componentsFor, []string{"", "/nix/store/t"}) {
		t.Errorf("asked about %v, want [\"\" target] — \"\" is the booted generation", f.componentsFor)
	}
}

// B.57: a ZERO-SERVICE node -- the shipped state (V3.15) -- must health-gate on the front
// door alone. Before the fix, unitOf on an empty spec named the nonexistent
// `podman-.service`, systemd said "inactive", and Ready was false forever: every OS upgrade a
// fresh install was offered rolled back, while the same node reported Healthy: true to the
// cloud (cfg.snapshot takes the probe's answer with no such conjunct).
func TestHealthZeroServiceGatesOnTheFrontDoorAlone(t *testing.T) {
	srv := codeServer(t, http.StatusOK)
	f := &fakeControl{active: false} // no payload unit exists, so it cannot be active
	m := newManager(f, srv.URL)

	h, err := m.Health(context.Background(), model.ServiceSpec{})
	if err != nil {
		t.Fatal(err)
	}
	if !h.Ready {
		t.Error("a zero-service node whose front door answers 200 must be Ready")
	}
	if !h.Running {
		t.Error("Running should be vacuously true with no service -- there is no payload to be down")
	}
}

// The converse, so the above is not "always ready": a zero-service node whose FRONT DOOR is
// down is NOT ready. This is exactly the failure V3.17(f) breaks deliberately, so if this
// went vacuous the broken-generation test would too.
func TestHealthZeroServiceUnreadyWhenTheFrontDoorIsDown(t *testing.T) {
	srv := codeServer(t, http.StatusServiceUnavailable)
	m := newManager(&fakeControl{}, srv.URL)
	h, err := m.Health(context.Background(), model.ServiceSpec{})
	if err != nil {
		t.Fatal(err)
	}
	if h.Ready {
		t.Error("front door 503 on a zero-service node must NOT be Ready")
	}
}

// A service-bearing node keeps the old meaning: the unit must be active AND the probe pass.
// Without this, the B.57 fix could have been "drop the conjunct entirely".
func TestHealthWithAServiceStillRequiresTheUnitActive(t *testing.T) {
	srv := codeServer(t, http.StatusOK)
	m := newManager(&fakeControl{active: false}, srv.URL) // probe green, unit down
	h, err := m.Health(context.Background(), haSpec)
	if err != nil {
		t.Fatal(err)
	}
	if h.Ready {
		t.Error("a service node with its unit down must not be Ready however green the probe is")
	}
}

// The whole OS upgrade, end to end, on a zero-service node: it must COMMIT, not roll back.
// Every payload-shaped step (quiesce, data snapshot, restart) is a no-op, and the rollback
// point is the code identity alone -- which is the entirety of an OS upgrade with no service.
func TestUpgradeZeroServiceCommits(t *testing.T) {
	srv := codeServer(t, http.StatusOK)
	f := &fakeControl{system: "/nix/store/old"}
	m := newPromoterManager(f, srv.URL)

	// BOUNDED deliberately. With the B.57 bug present the gate never passes, and AwaitReady
	// polls until its context ends -- so an unbounded one turns a regression into a HANG rather
	// than a failure. Found by mutation: reinstating the bug made this test run forever, which
	// is the least useful way for a test to be right.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	ref, err := m.Upgrade(ctx, model.ServiceSpec{}, "/nix/store/new")
	if err != nil {
		t.Fatalf("a zero-service OS upgrade must commit, got: %v", err)
	}
	if ref.System != "/nix/store/old" {
		t.Errorf("rollback point = %q, want the pre-upgrade closure", ref.System)
	}
	if ref.Subvolume != "" {
		t.Errorf("Subvolume = %q, want empty -- there is no service data to snapshot", ref.Subvolume)
	}
	// It switched once, forward, and never back.
	if !reflect.DeepEqual(f.switches, []string{"/nix/store/new"}) {
		t.Errorf("switches = %v, want just the forward switch", f.switches)
	}
	// No payload verbs at all: naming a unit that does not exist is what broke this.
	for _, op := range f.ops {
		switch op {
		case "start", "stop", "snapshot", "restore":
			t.Errorf("zero-service upgrade ran payload op %q; ops = %v", op, f.ops)
		}
	}
	// The bracket still applies -- an OS switch restarts units, so the promoter is held.
	if f.paused != 1 || f.resumed != 1 {
		t.Errorf("pause/resume = %d/%d, want 1/1 even with no service", f.paused, f.resumed)
	}
}

// And it still ROLLS BACK when the gate trips, code-only. Without this the commit test above
// would be satisfied by an upgrade path that had simply stopped gating.
func TestUpgradeZeroServiceRollsBackOnAFailedGate(t *testing.T) {
	srv := codeServer(t, http.StatusServiceUnavailable) // front door never healthy
	f := &fakeControl{system: "/nix/store/old"}
	m := newPromoterManager(f, srv.URL)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()

	if _, err := m.Upgrade(ctx, model.ServiceSpec{}, "/nix/store/new"); err == nil {
		t.Fatal("a zero-service upgrade whose front door never comes up must roll back")
	}
	if !reflect.DeepEqual(f.switches, []string{"/nix/store/new", "/nix/store/old"}) {
		t.Errorf("switches = %v, want [new, old] -- forward then back", f.switches)
	}
}
