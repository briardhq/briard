package host

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"briard.io/agent/guestagent"
	"briard.io/shared/api"
)

// fakeMesher records which guest verb the pairing reconcile drove.
type fakeMesher struct {
	netCalled               bool
	netDev, netCIDR, vipDev string
	adjusted                *guestagent.ProvisionRequest
	broughtUp               *guestagent.BringUpSpec
}

func (f *fakeMesher) ConfigureNet(_ context.Context, dev, cidr, vipDev string) error {
	f.netCalled, f.netDev, f.netCIDR, f.vipDev = true, dev, cidr, vipDev
	return nil
}
func (f *fakeMesher) Adjust(_ context.Context, req guestagent.ProvisionRequest) error {
	f.adjusted = &req
	return nil
}
func (f *fakeMesher) BringUp(_ context.Context, spec guestagent.BringUpSpec) error {
	f.broughtUp = &spec
	return nil
}

// threePeerMesh is anchorA (seed/primary) + anchorB (blank joiner) + a diskless witness.
func threePeerMesh() []api.MeshPeer {
	return []api.MeshPeer{
		{Name: "anchorA", NodeID: 0, Address: "10.0.0.1:7789", Disk: "/dev/vdb"},
		{Name: "anchorB", NodeID: 1, Address: "10.0.0.2:7789", Disk: "/dev/vdb"},
		{Name: "witness", NodeID: 2, Address: "10.0.0.3:7789"}, // diskless
	}
}

// The serving primary adjusts the RUNNING resource in place (keeps its data): ConfigureNet to its
// replication address, then Adjust with the full 3-peer config -- never BringUp (which would
// create-md and could re-seed).
func TestReconcileMeshPrimaryAdjustsInPlace(t *testing.T) {
	cfg := Config{Node: "anchorA", Promoter: []string{"briard-vip.service"}, VIPDev: "eth2"}
	spec := api.MeshSpec{Resource: "r0", Device: "/dev/drbd0", Peers: threePeerMesh(),
		Join: false, SystemDev: "eth1", SystemCIDR: "10.0.0.1/24"}
	f := &fakeMesher{}
	if err := cfg.reconcileMesh(context.Background(), f, spec, func(string, ...any) {}); err != nil {
		t.Fatal(err)
	}
	if f.broughtUp != nil {
		t.Error("the primary must NOT bring-up (no create-md on the serving replica)")
	}
	if f.adjusted == nil {
		t.Fatal("the primary must adjust in place")
	}
	if !f.netCalled || f.netCIDR != "10.0.0.1/24" || f.vipDev != "eth2" {
		t.Errorf("configure-net = %+v, want its replication CIDR + the VIP dev", f)
	}
	// The adjusted .res carries the whole widened mesh, and the promoter snippet is (re)written.
	for _, want := range []string{"on anchorA", "on anchorB", "on witness", "connection-mesh"} {
		if !strings.Contains(f.adjusted.ResConfig, want) {
			t.Errorf("adjusted .res missing %q:\n%s", want, f.adjusted.ResConfig)
		}
	}
	if !strings.Contains(f.adjusted.ReactorConfig, "briard-vip.service") {
		t.Errorf("adjusted reactor config = %q, want the promoter unit", f.adjusted.ReactorConfig)
	}
}

// A blank second anchor joins: fresh bring-up as a NON-seed (FreshInit=false), so it attaches and
// resyncs as SyncTarget rather than declaring itself UpToDate (which would split-brain).
func TestReconcileMeshBlankAnchorJoinsAndResyncs(t *testing.T) {
	cfg := Config{Node: "anchorB", Promoter: []string{"briard-vip.service"}, VIPDev: "eth2"}
	spec := api.MeshSpec{Resource: "r0", Device: "/dev/drbd0", Peers: threePeerMesh(),
		Join: true, SystemDev: "eth1", SystemCIDR: "10.0.0.2/24"}
	f := &fakeMesher{}
	if err := cfg.reconcileMesh(context.Background(), f, spec, func(string, ...any) {}); err != nil {
		t.Fatal(err)
	}
	if f.adjusted != nil {
		t.Error("a blank joiner must NOT adjust (it has no running resource to adjust)")
	}
	if f.broughtUp == nil {
		t.Fatal("a blank joiner must bring up")
	}
	if f.broughtUp.FreshInit {
		t.Error("a joiner must NOT FreshInit (never declare UpToDate -- it resyncs from the primary)")
	}
	if f.broughtUp.Diskless {
		t.Error("a disk-bearing anchor must not be diskless")
	}
	if len(f.broughtUp.Promoter) == 0 {
		t.Error("a disk-bearing anchor runs the promoter (it can be promoted on failover)")
	}
	if len(f.broughtUp.Resource.Peers) != 3 {
		t.Errorf("joiner bring-up mesh has %d peers, want 3", len(f.broughtUp.Resource.Peers))
	}
	if f.netCIDR != "10.0.0.2/24" {
		t.Errorf("joiner configure-net CIDR = %q, want 10.0.0.2/24", f.netCIDR)
	}
}

// The diskless witness joins for the quorum vote only: bring up diskless, no promoter.
func TestReconcileMeshWitnessJoinsDisklessNoPromoter(t *testing.T) {
	cfg := Config{Node: "witness", Promoter: []string{"briard-vip.service"}}
	spec := api.MeshSpec{Resource: "r0", Device: "/dev/drbd0", Peers: threePeerMesh(),
		Join: true, SystemDev: "eth1", SystemCIDR: "10.0.0.3/24"}
	f := &fakeMesher{}
	if err := cfg.reconcileMesh(context.Background(), f, spec, func(string, ...any) {}); err != nil {
		t.Fatal(err)
	}
	if f.broughtUp == nil {
		t.Fatal("the witness must bring up")
	}
	if !f.broughtUp.Diskless {
		t.Error("the witness must bring up diskless (no metadata, quorum vote only)")
	}
	if len(f.broughtUp.Promoter) != 0 {
		t.Error("the witness runs no promoter (it never serves)")
	}
}

// A mesh that doesn't list this node is a mistake, not a silent no-op.
func TestReconcileMeshRefusesWhenSelfAbsent(t *testing.T) {
	cfg := Config{Node: "stranger"}
	spec := api.MeshSpec{Resource: "r0", Device: "/dev/drbd0", Peers: threePeerMesh(), Join: true}
	if err := cfg.reconcileMesh(context.Background(), &fakeMesher{}, spec, func(string, ...any) {}); err == nil {
		t.Fatal("a mesh without this node must error, not proceed")
	}
}

// applyPair parses the directive payload and reports the terminal outcome.
func TestApplyPairOutcome(t *testing.T) {
	cfg := Config{Node: "anchorA", Promoter: []string{"briard-vip.service"}}
	payload, _ := json.Marshal(api.MeshSpec{Resource: "r0", Device: "/dev/drbd0",
		Peers: threePeerMesh(), Join: false, SystemDev: "eth1", SystemCIDR: "10.0.0.1/24"})
	f := &fakeMesher{}
	o := cfg.applyPair(context.Background(), f, api.Directive{ID: "p1", Kind: api.DirectivePair, Payload: string(payload)}, func(string, ...any) {})
	if o.State != api.OutcomeDone || o.ID != "p1" {
		t.Errorf("good pair outcome = %+v, want done/p1", o)
	}
	if f.adjusted == nil {
		t.Error("applyPair did not drive the reconcile")
	}

	bad := cfg.applyPair(context.Background(), f, api.Directive{ID: "p2", Kind: api.DirectivePair, Payload: "{not json"}, func(string, ...any) {})
	if bad.State != api.OutcomeFailed {
		t.Errorf("malformed payload outcome = %+v, want failed", bad)
	}
}
