package host

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"briard.io/agent/guestagent"
	"briard.io/agent/nic"
)

type hostRoutes struct {
	got []guestagent.HostRoute
	err error
}

func (h *hostRoutes) RouteHost(_ context.Context, r guestagent.HostRoute) error {
	h.got = append(h.got, r)
	return h.err
}

// The guest is told where this machine is on the LAN when it starts to serve, when either address
// moves, and now and then for what its kernel dropped; and it is told nothing while it does not
// serve, while this machine has no LAN address, or where there is no private link.
func TestHostLAN(t *testing.T) {
	cfg := macvtapCfg()
	cfg.WitnessDev = "eth3"
	cfg.net = &nic.Spec{Parent: "eth0"}
	now, lan := time.Now(), "192.168.1.5"
	h := &hostLAN{addr: func(string) string { return lan }, now: func() time.Time { return now }}
	r := &hostRoutes{}
	tell := func(vip string, n int, what string) {
		t.Helper()
		h.tick(t.Context(), cfg, vipAnswer{cidr: vip}, r, quiet)
		if len(r.got) != n {
			t.Fatalf("%s: told %d times, want %d: %+v", what, len(r.got), n, r.got)
		}
	}
	tell("", 0, "a guest that does not serve")
	tell("192.168.1.50/24", 1, "it serves")
	if want := (guestagent.HostRoute{Host: "192.168.1.5", Dev: "eth3", Via: "10.42.7.129", From: "192.168.1.50"}); r.got[0] != want {
		t.Errorf("told %+v, want %+v", r.got[0], want)
	}
	tell("192.168.1.50/24", 1, "nothing changed")
	lan = "192.168.1.6"
	tell("192.168.1.50/24", 2, "this machine's lease moved")
	tell("192.168.1.51/24", 3, "the guest's moved")
	lan = ""
	tell("192.168.1.51/24", 3, "the cable is out")
	lan = "192.168.1.6"
	tell("192.168.1.51/24", 3, "and in again, on the same address")
	tell("", 3, "it stopped serving")
	tell("192.168.1.51/24", 4, "it serves again: the route went with the address")
	now = now.Add(hostLANAgain)
	tell("192.168.1.51/24", 5, "a while later")
	r.err = errors.New("no")
	lan = "192.168.1.7"
	tell("192.168.1.51/24", 6, "a failure")
	tell("192.168.1.51/24", 7, "is tried again")
	r.err, lan = nil, "192.168.1.6"
	tell("192.168.1.51/24", 8, "back to what was told before the failure, which may have left half of its own")

	for _, sel := range []nic.Selection{{Bridge: true}, {Ndis: true}} {
		c := cfg.applySubstrate(sel)
		h, r := newHostLAN(), &hostRoutes{}
		h.addr = func(string) string { return "192.168.1.5" }
		h.tick(t.Context(), c, vipAnswer{cidr: "192.168.1.50/24"}, r, quiet)
		if !slices.Equal(r.got, nil) {
			t.Errorf("%+v: told %+v", sel, r.got)
		}
	}
}
