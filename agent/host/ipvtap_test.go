package host

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"

	"briard.io/agent/nic"
)

// fakeVIPGuest answers net.vip.
type fakeVIPGuest struct {
	cidr string
	err  error
}

func (g *fakeVIPGuest) VIP(context.Context, string) (string, error) { return g.cidr, g.err }

// fakeIPv6Guest answers net.ipv6.
type fakeIPv6Guest struct {
	addrs []string
	err   error
}

func (g *fakeIPv6Guest) IPv6(context.Context, string) ([]string, error) { return g.addrs, g.err }

// copierRig is one copier with its doubles, over a wireless node whose guest node IP is 10.42.7.1.
type copierRig struct {
	c     *ipvtapCopier
	host  []string
	held  []map[string][]string
	held6 []map[string][]string
	v6    *fakeIPv6Guest
	lines []string
	cfg   Config
}

func newCopierRig(ipvtap bool) *copierRig {
	r := &copierRig{host: []string{"192.168.7.50", "fe80::b282:e2ff:fe0a:1791"}, v6: &fakeIPv6Guest{}}
	r.c = &ipvtapCopier{
		hold: func(_ context.Context, want map[string][]string) error {
			r.held = append(r.held, want)
			return nil
		},
		hold6: func(_ context.Context, want map[string][]string) error {
			r.held6 = append(r.held6, want)
			return nil
		},
		hostAddrs: func(string) []string { return r.host },
	}
	r.cfg = Config{SystemCIDR: "10.42.7.1/24", VIPDev: "eth2"}
	r.cfg.net = &nic.Spec{Parent: "wlan0", Ipvtap: ipvtap, SystemTap: "briard-drbd0", ServiceTap: "briard0"}
	return r
}

func (r *copierRig) tick(g *fakeVIPGuest) {
	r.c.tick(context.Background(), r.cfg, g, r.v6, func(f string, a ...any) { r.lines = append(r.lines, fmt.Sprintf(f, a...)) })
}

func (r *copierRig) last() map[string][]string { return r.held[len(r.held)-1] }

// Off ipvtap nothing is copied: the copy is this substrate's duty and no other's.
func TestIPvtapCopierInertOffIpvtap(t *testing.T) {
	r := newCopierRig(false)
	r.v6.addrs = []string{"fe80::1c2b:3a4d:5e6f:7081"}
	r.tick(&fakeVIPGuest{cidr: "192.168.7.120/24"})
	if len(r.held) != 0 || len(r.held6) != 0 {
		t.Errorf("a macvtap node had addresses copied: %v %v", r.held, r.held6)
	}
}

// The service NIC's IPv6 addresses, every scope, are held on the service child and followed: a
// rotated one replaces the old, and none empties the child. The system child is never named, so
// its IPv6, which is off, is left alone.
func TestIPvtapCopierHoldsTheGuestsIPv6(t *testing.T) {
	r := newCopierRig(true)
	r.v6.addrs = []string{"fe80::1c2b:3a4d:5e6f:7081", "fd00:7::5"}
	r.tick(&fakeVIPGuest{cidr: "192.168.7.120/24"})
	if got, want := r.held6[len(r.held6)-1], map[string][]string{"briard0": {"fe80::1c2b:3a4d:5e6f:7081", "fd00:7::5"}}; !mapsEqual(got, want) {
		t.Errorf("held %v, want %v", got, want)
	}
	r.v6.addrs = []string{"fe80::1c2b:3a4d:5e6f:7081", "fd00:7::6"}
	r.tick(&fakeVIPGuest{cidr: "192.168.7.120/24"})
	if got := r.held6[len(r.held6)-1]["briard0"]; !slices.Equal(got, []string{"fe80::1c2b:3a4d:5e6f:7081", "fd00:7::6"}) {
		t.Errorf("after the address moved, held %v", got)
	}
	r.v6.addrs = []string{}
	r.tick(&fakeVIPGuest{cidr: "192.168.7.120/24"})
	if got, ok := r.held6[len(r.held6)-1]["briard0"]; !ok || got != nil {
		t.Errorf("with no address the service child must be emptied, held %v (present %v)", got, ok)
	}
}

// A guest that does not answer net.ipv6 -- a blip, or one too old to know the verb -- leaves the
// child's IPv6 as it is, and the IPv4 copy goes on.
func TestIPvtapCopierLeavesTheIPv6OnABlip(t *testing.T) {
	r := newCopierRig(true)
	r.v6.err = errors.New("unknown verb net.ipv6")
	r.tick(&fakeVIPGuest{cidr: "192.168.7.120/24"})
	if len(r.held6) != 0 {
		t.Errorf("a failed read touched the service child's IPv6: %v", r.held6)
	}
	if got := r.last()["briard0"]; !slices.Equal(got, []string{"192.168.7.120"}) {
		t.Errorf("the VIP was not held: %v", got)
	}
}

// The gate holds for IPv6: a guest whose link-local is the host's -- derived from the MAC an
// ipvtap child shares with the host -- never has it held, and its other addresses still are.
func TestIPvtapCopierNeverCopiesTheHostsIPv6(t *testing.T) {
	r := newCopierRig(true)
	r.v6.addrs = []string{"fe80::b282:e2ff:fe0a:1791", "fd00:7::5"}
	r.tick(&fakeVIPGuest{cidr: "192.168.7.120/24"})
	if got := r.held6[len(r.held6)-1]["briard0"]; !slices.Equal(got, []string{"fd00:7::5"}) {
		t.Errorf("held %v: the host's own link-local must never be held", got)
	}
}

// The ordinary tick: the node IP onto the system child, the live VIP onto the service child.
func TestIPvtapCopierHoldsTheGuestsAddresses(t *testing.T) {
	r := newCopierRig(true)
	r.tick(&fakeVIPGuest{cidr: "192.168.7.120/24"})
	want := map[string][]string{"briard-drbd0": {"10.42.7.1"}, "briard0": {"192.168.7.120"}}
	if got := r.last(); !mapsEqual(got, want) {
		t.Errorf("held %v, want %v", got, want)
	}
	// The lease moved: the copy follows it, and the old address is dropped by Hold's diff.
	r.tick(&fakeVIPGuest{cidr: "192.168.7.121/24"})
	if got := r.last()["briard0"]; !slices.Equal(got, []string{"192.168.7.121"}) {
		t.Errorf("after the lease moved, held %v", got)
	}
	// No address (between leases, or a standby): nothing held on the service child.
	r.tick(&fakeVIPGuest{cidr: ""})
	if got, ok := r.last()["briard0"]; !ok || got != nil {
		t.Errorf("with no VIP the service child must be emptied, held %v (present %v)", got, ok)
	}
}

// A guest that does not answer leaves the service child alone -- a channel blip must not cost the
// LAN its reach -- while the node IP, which the host knows itself, is still held.
func TestIPvtapCopierLeavesTheVIPOnABlip(t *testing.T) {
	r := newCopierRig(true)
	r.tick(&fakeVIPGuest{err: errors.New("channel down")})
	got := r.last()
	if _, ok := got["briard0"]; ok {
		t.Errorf("a failed read touched the service child: %v", got)
	}
	if !slices.Equal(got["briard-drbd0"], []string{"10.42.7.1"}) {
		t.Errorf("the node IP was not held: %v", got)
	}
}

// The gate: an address the host holds on the parent is never copied: ipvlan would accept it and
// the host would drop off the LAN. Read each tick, so a host lease that moves is seen.
func TestIPvtapCopierNeverCopiesTheHostsAddress(t *testing.T) {
	r := newCopierRig(true)
	r.host = []string{"192.168.7.50", "10.42.7.1"}
	r.tick(&fakeVIPGuest{cidr: "192.168.7.120/24"})
	if got := r.last()["briard-drbd0"]; got != nil {
		t.Errorf("copied the host's own address onto a child: %v", got)
	}
}

// The gate holds for the VIP too: a guest holding the host's own address -- which no lease of
// ours ever hands it (lease.go) -- leaves the service child empty.
func TestIPvtapCopierNeverCopiesTheHostsAddressAsVIP(t *testing.T) {
	r := newCopierRig(true)
	r.tick(&fakeVIPGuest{cidr: "192.168.7.50/24"})
	if got, ok := r.last()["briard0"]; !ok || got != nil {
		t.Errorf("held the host's own address as the VIP: %v (present %v)", got, ok)
	}
}

func mapsEqual(a, b map[string][]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if w, ok := b[k]; !ok || !slices.Equal(v, w) {
			return false
		}
	}
	return true
}
