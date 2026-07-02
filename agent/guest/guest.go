package guest

import (
	"context"
	"net/http"
	"path"
	"strconv"
	"time"

	"briard.io/agent/guestagent"
	"briard.io/shared/model"
)

// GuestManager is the host↔guest boundary and the upgrade/rollback mechanism.
// The guest is the VM that carries the payload; this seam starts/stops/
// health-checks it and snapshots/restores its data — the {code+data} rollback
// unit (DESIGN §7.4). ("unit" here is the systemd/rollback sense, not the guest.)
//
// Scope is asymmetric on purpose (§7.4): payload lifecycle, health and data
// snapshot/restore are per-service (contain the data blast radius); the code half
// (the NixOS generation) is whole-VM and lives in the upgrade sequence, not here.
// So Snapshot/Restore move only data; SnapshotRef.Generation is the *pin* the
// sequence uses to revert the matching generation alongside.
type GuestManager interface {
	Start(ctx context.Context, spec model.ServiceSpec) error
	Stop(ctx context.Context, spec model.ServiceSpec) error
	Health(ctx context.Context, spec model.ServiceSpec) (Health, error)
	Snapshot(ctx context.Context, spec model.ServiceSpec) (SnapshotRef, error)
	Restore(ctx context.Context, ref SnapshotRef) error
}

// Health is the guest's health-gate signal.
type Health struct {
	Running bool // the payload unit is active
	Ready   bool // passed its /healthz
}

// SnapshotRef identifies a pre-upgrade {data} snapshot, self-contained so the
// upgrade sequence can restore it without re-deriving. Per-service (one subvolume,
// never the whole volume — §7.4) and pinned to the generation it was taken under.
type SnapshotRef struct {
	Service    string // ServiceSpec.Name
	DataDir    string // the live subvolume this snapshot restores over
	Subvolume  string // the RO snapshot subvolume path in the guest
	Generation int    // NixOS generation at snapshot time (the code↔data pin)
}

// control is the guest-side surface Manager drives — satisfied by *guestagent.Client
// (asserted below), faked in tests.
type control interface {
	PayloadStart(ctx context.Context, unit string) error
	PayloadStop(ctx context.Context, unit string) error
	PayloadActive(ctx context.Context, unit string) (bool, error)
	Snapshot(ctx context.Context, dataDir, dest string) error
	Restore(ctx context.Context, dataDir, src string) error
	Generation(ctx context.Context) (int, error)
}

var _ control = (*guestagent.Client)(nil)

// Config carries Manager policy not derivable from a ServiceSpec.
type Config struct {
	// HealthURL is probed for readiness (the payload's /healthz, reached at its VIP).
	HealthURL string
	// HTTPClient probes HealthURL; nil defaults to a short-timeout client.
	HTTPClient *http.Client
	// idFn generates the per-snapshot id; nil defaults to a timestamp.
	idFn func() string
}

// Manager is the real GuestManager: it maps the seam onto guest control-channel
// verbs (guestagent) plus a host-side readiness probe.
type Manager struct {
	ctl control
	cfg Config
}

// NewManager wires a Manager to the guest control channel.
func NewManager(ctl control, cfg Config) *Manager {
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{Timeout: 5 * time.Second}
	}
	if cfg.idFn == nil {
		cfg.idFn = func() string { return strconv.FormatInt(time.Now().UnixNano(), 10) }
	}
	return &Manager{ctl: ctl, cfg: cfg}
}

// unitOf is the payload's systemd unit for a service (Podman oci-container unit).
func unitOf(spec model.ServiceSpec) string { return "podman-" + spec.Name + ".service" }

func (m *Manager) Start(ctx context.Context, spec model.ServiceSpec) error {
	return m.ctl.PayloadStart(ctx, unitOf(spec))
}

func (m *Manager) Stop(ctx context.Context, spec model.ServiceSpec) error {
	return m.ctl.PayloadStop(ctx, unitOf(spec))
}

func (m *Manager) Health(ctx context.Context, spec model.ServiceSpec) (Health, error) {
	running, err := m.ctl.PayloadActive(ctx, unitOf(spec))
	if err != nil {
		return Health{}, err
	}
	ready := running && m.cfg.HealthURL != "" && m.probeReady(ctx)
	return Health{Running: running, Ready: ready}, nil
}

// probeReady GETs the health endpoint; a 200 means ready. Any error is "not ready" —
// the health-gate treats a non-answering payload as a rollback trigger (§7.4).
func (m *Manager) probeReady(ctx context.Context) bool {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, m.cfg.HealthURL, nil)
	if err != nil {
		return false
	}
	resp, err := m.cfg.HTTPClient.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

func (m *Manager) Snapshot(ctx context.Context, spec model.ServiceSpec) (SnapshotRef, error) {
	gen, err := m.ctl.Generation(ctx)
	if err != nil {
		return SnapshotRef{}, err
	}
	dest := path.Join(spec.DataDir, ".snapshots", spec.Name+"-"+m.cfg.idFn())
	if err := m.ctl.Snapshot(ctx, spec.DataDir, dest); err != nil {
		return SnapshotRef{}, err
	}
	return SnapshotRef{Service: spec.Name, DataDir: spec.DataDir, Subvolume: dest, Generation: gen}, nil
}

func (m *Manager) Restore(ctx context.Context, ref SnapshotRef) error {
	return m.ctl.Restore(ctx, ref.DataDir, ref.Subvolume)
}

// Stub is a no-op GuestManager for core tests and v0 wiring.
type Stub struct{}

func (Stub) Start(context.Context, model.ServiceSpec) error { return nil }
func (Stub) Stop(context.Context, model.ServiceSpec) error  { return nil }
func (Stub) Health(context.Context, model.ServiceSpec) (Health, error) {
	return Health{Running: true, Ready: true}, nil
}
func (Stub) Snapshot(_ context.Context, spec model.ServiceSpec) (SnapshotRef, error) {
	return SnapshotRef{Service: spec.Name, DataDir: spec.DataDir, Subvolume: "stub"}, nil
}
func (Stub) Restore(context.Context, SnapshotRef) error { return nil }

var (
	_ GuestManager = Stub{}
	_ GuestManager = (*Manager)(nil)
)
