package guest

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	"briard.io/shared/model"
)

// fakeControl records the guest-channel calls Manager makes and returns canned data.
type fakeControl struct {
	started, stopped        []string
	active                  bool
	activeErr               error
	system                  string   // current system path (SystemPath)
	switches                []string // closures passed to Switch, in order
	snapDataDir, snapTo     string
	snapErr                 error
	restoreFrom, restoreDir string
	restored                bool
}

func (f *fakeControl) PayloadStart(_ context.Context, unit string) error {
	f.started = append(f.started, unit)
	return nil
}
func (f *fakeControl) PayloadStop(_ context.Context, unit string) error {
	f.stopped = append(f.stopped, unit)
	return nil
}
func (f *fakeControl) PayloadActive(context.Context, string) (bool, error) {
	return f.active, f.activeErr
}
func (f *fakeControl) SystemPath(context.Context) (string, error) { return f.system, nil }
func (f *fakeControl) Switch(_ context.Context, closure string) error {
	f.switches = append(f.switches, closure)
	return nil
}
func (f *fakeControl) Snapshot(_ context.Context, dataDir, dest string) error {
	f.snapDataDir, f.snapTo = dataDir, dest
	return f.snapErr
}
func (f *fakeControl) Restore(_ context.Context, dataDir, src string) error {
	f.restoreDir, f.restoreFrom, f.restored = dataDir, src, true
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
		Subvolume: "/data/ha/.snapshots/home-assistant-ID",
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
