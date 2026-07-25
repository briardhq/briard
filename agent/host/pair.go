package host

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"briard.io/agent/drbd"
	"briard.io/agent/guestagent"
	"briard.io/shared/api"
)

// guestMesher is the slice of the guest client the pairing reconcile drives: give the node its
// replication-subnet address, then either adjust the running resource in place (the primary) or
// bring it up fresh (a blank joiner). *guestagent.Client satisfies it; a fake drives the test.
type guestMesher interface {
	ConfigureNet(ctx context.Context, dev, cidr, vipDev string) error
	Adjust(ctx context.Context, req guestagent.ProvisionRequest) error
	BringUp(ctx context.Context, spec guestagent.BringUpSpec) error
}

// applyPair handles a DirectivePair (V3.6b runtime anchor pairing): parse the target mesh and
// reconcile this node's DRBD to it, returning the terminal outcome (announce-before-act, V2.3).
// The op is idempotent -- a re-delivered pair directive reconciles to the same mesh -- so a retry
// re-reports done.
func (cfg Config) applyPair(ctx context.Context, g guestMesher, d api.Directive, logf func(string, ...any)) api.DirectiveOutcome {
	failed := func(detail string) api.DirectiveOutcome {
		return api.DirectiveOutcome{ID: d.ID, State: api.OutcomeFailed, Detail: detail}
	}
	var spec api.MeshSpec
	if err := json.Unmarshal([]byte(d.Payload), &spec); err != nil {
		return failed("bad mesh payload: " + err.Error())
	}
	logf("directive kind=pair: reconcile %s to a %d-peer mesh (join=%t)", spec.Resource, len(spec.Peers), spec.Join)
	// A blank join resyncs the whole volume from the primary; bound it generously but finitely.
	pctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	if err := cfg.reconcileMesh(pctx, g, spec, logf); err != nil {
		logf("directive pair failed: %v", err)
		return failed(err.Error())
	}
	logf("directive pair applied: node is in the %d-peer mesh", len(spec.Peers))
	return api.DirectiveOutcome{ID: d.ID, State: api.OutcomeDone}
}

// reconcileMesh makes this node's DRBD match the target mesh (V3.6b). Both sides first take a
// routable replication-subnet address (a single node ran over loopback). Then:
//   - the existing serving primary (Join=false) ADJUSTS the running resource in place -- its disk
//     stays attached and UpToDate, quorum just widens as the joiners connect;
//   - a blank joiner (Join=true) BRINGS UP fresh as a NON-seed, so it attaches its fresh replica
//     and resyncs from the primary as SyncTarget (never declares itself UpToDate -- no split-brain).
//
// The node finds its own placement (disk vs diskless) by matching cfg.Node to a peer stanza, so a
// witness bring-up is diskless with no promoter. Blank-join only: invalidating an already-seeded
// joiner to re-home it is V3.6c.
func (cfg Config) reconcileMesh(ctx context.Context, g guestMesher, spec api.MeshSpec, logf func(string, ...any)) error {
	target := drbd.Resource{Name: spec.Resource, Device: spec.Device}
	self := -1
	for i, p := range spec.Peers {
		target.Peers = append(target.Peers, drbd.Peer{Name: p.Name, NodeID: p.NodeID, Address: p.Address, Disk: p.Disk})
		if p.Name == cfg.Node {
			self = i
		}
	}
	if self < 0 {
		return fmt.Errorf("pair: this node %q is not in the target mesh", cfg.Node)
	}

	// Give this node its replication-subnet NIC address before touching DRBD (DRBD binds/connects
	// there). Skipped when the sender didn't provide one (e.g. the address is already configured).
	if spec.SystemDev != "" {
		if err := g.ConfigureNet(ctx, spec.SystemDev, spec.SystemCIDR, cfg.VIPDev); err != nil {
			return fmt.Errorf("pair: configure %s: %w", spec.SystemDev, err)
		}
	}

	diskless := target.Peers[self].Disk == ""
	var promoter []string
	if !diskless {
		promoter = cfg.Promoter // a witness runs no promoter
	}

	if spec.Join {
		logf("pair: joining as %s (diskless=%t) -- fresh bring-up + resync from the primary", cfg.Node, diskless)
		return g.BringUp(ctx, guestagent.BringUpSpec{
			Resource:  target,
			Diskless:  diskless,
			FreshInit: false, // NEVER seed a joiner: attach + resync as SyncTarget
			Promoter:  promoter,
		})
	}

	// The existing serving primary: apply the wider mesh to the RUNNING resource -- no create-md,
	// no restart, the disk is never touched (Adjust asserts exactly `drbdadm adjust`).
	logf("pair: adjusting the serving primary %s in place to the %d-peer mesh", cfg.Node, len(target.Peers))
	req := guestagent.ProvisionRequest{Resource: target.Name, ResConfig: target.Config()}
	if len(promoter) > 0 {
		req.ReactorConfig = drbd.ReactorConfig(target.Name, promoter)
	}
	return g.Adjust(ctx, req)
}
