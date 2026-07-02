package guest

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"briard.io/shared/model"
)

// fakeControl records the guest-channel calls Manager makes and returns canned data.
type fakeControl struct {
	started, stopped        []string
	active                  bool
	activeErr               error
	generation              int
	snapDataDir, snapTo     string
	snapErr                 error
	restoreFrom, restoreDir string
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
func (f *fakeControl) Generation(context.Context) (int, error) { return f.generation, nil }
func (f *fakeControl) Snapshot(_ context.Context, dataDir, dest string) error {
	f.snapDataDir, f.snapTo = dataDir, dest
	return f.snapErr
}
func (f *fakeControl) Restore(_ context.Context, dataDir, src string) error {
	f.restoreDir, f.restoreFrom = dataDir, src
	return nil
}

var haSpec = model.ServiceSpec{Name: "home-assistant", Image: "ghcr.io/home-assistant:pinned", DataDir: "/data/ha"}

func newManager(ctl control, healthURL string) *Manager {
	return NewManager(ctl, Config{
		HealthURL: healthURL,
		idFn:      func() string { return "ID" },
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

// Snapshot cuts at the service's DataDir, names a per-service subvolume, and pins the
// current generation into a self-contained ref.
func TestSnapshotProducesPinnedRef(t *testing.T) {
	f := &fakeControl{generation: 7}
	m := newManager(f, "")
	ref, err := m.Snapshot(context.Background(), haSpec)
	if err != nil {
		t.Fatal(err)
	}
	want := SnapshotRef{
		Service:    "home-assistant",
		DataDir:    "/data/ha",
		Subvolume:  "/data/ha/.snapshots/home-assistant-ID",
		Generation: 7,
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
