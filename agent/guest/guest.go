package guest

import (
	"context"

	"briard.io/shared/model"
)

// GuestManager is the host↔guest boundary and the upgrade/rollback mechanism.
// The guest is the VM that carries the payload; this seam starts/stops/
// health-checks it and snapshots/restores its data — the {code+data} rollback
// unit (DESIGN §7.4). ("unit" here is the systemd/rollback sense, not the guest.)
type GuestManager interface {
	Start(ctx context.Context, spec model.ServiceSpec) error
	Stop(ctx context.Context) error
	Health(ctx context.Context) (Health, error)
	Snapshot(ctx context.Context) (SnapshotRef, error)
	Restore(ctx context.Context, ref SnapshotRef) error
}

// Health is the guest's health-gate signal.
type Health struct {
	Running bool
	Ready   bool // passed its /healthz
}

// SnapshotRef identifies a pre-upgrade {data} snapshot.
type SnapshotRef struct {
	ID string
}

// Stub is a no-op GuestManager for core tests and v0 wiring.
type Stub struct{}

func (Stub) Start(context.Context, model.ServiceSpec) error { return nil }
func (Stub) Stop(context.Context) error                     { return nil }
func (Stub) Health(context.Context) (Health, error)         { return Health{Running: true, Ready: true}, nil }
func (Stub) Snapshot(context.Context) (SnapshotRef, error)  { return SnapshotRef{ID: "stub"}, nil }
func (Stub) Restore(context.Context, SnapshotRef) error     { return nil }

var _ GuestManager = Stub{}
