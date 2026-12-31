package host

import (
	"encoding/json"
	"reflect"
	"slices"
	"testing"
	"time"

	"briard.io/agent/nic"
	"briard.io/agent/platform"
)

// Under briard-ndis the guest has its two network cards, on briard-ndis' sockets; it reaches this
// host through slirp, and this host reaches its restart gate through qemu. Both node IPs are this
// host's to hold, whatever the card is: a radio and a household's own bridge change nothing here.
func TestNetSpecAndSubstrateUnderNdis(t *testing.T) {
	for _, sel := range []nic.Selection{{Dev: "Ethernet", Ndis: true}, {Dev: "Wi-Fi", Wireless: true, Ndis: true}} {
		cfg := macvtapCfg()
		s := cfg.netSpec(sel)
		if !s.Ndis || s.Bridge || s.Ipvtap || s.PrivTap != "" || len(s.Routes) != 0 {
			t.Errorf("spec = %+v", s)
		}
		if want := []nic.Addr{{CIDR: "10.42.7.129/32"}, {CIDR: "10.42.7.1/32"}}; !slices.Equal(s.Addrs, want) {
			t.Errorf("addrs = %+v, want %+v", s.Addrs, want)
		}
		cfg.WitnessDev = "eth3"
		cfg = cfg.applySubstrate(sel)
		cfg.net = &s
		if cfg.VIPParent != "" {
			t.Errorf("VIPParent = %q: the guest has a card for its service address", cfg.VIPParent)
		}
		if d, via := cfg.privDev(), cfg.privVia(); d != platform.SlirpDev || via != platform.SlirpGateway {
			t.Errorf("the guest's way to this host: %q via %q", d, via)
		}
		q := cfg.guestSpec()
		if q.NetMode != platform.NetNdis || q.SystemTap != ndisPath(nic.NdisSystemNIC) || q.ServiceTap != ndisPath(nic.NdisServiceNIC) || q.WitnessTap != "" {
			t.Errorf("guest = %+v", q)
		}
		if q.ForwardAddr != "10.42.7.1" || q.ForwardPort != 7790 {
			t.Errorf("forwarded: %s:%d", q.ForwardAddr, q.ForwardPort)
		}
	}
	if q := macvtapCfg().applySubstrate(nic.Selection{}).guestSpec(); q.ForwardAddr != "" {
		t.Errorf("macvtap forwards %s", q.ForwardAddr)
	}
}

// What briard-ndis is told: the card, whether the MAC is shared, and the guest's cards with the
// address on each. The household's own address outranks the leased one, somebody's "try again" is
// kept, and a card that is gone leaves what was said standing.
func TestNdisSpec(t *testing.T) {
	cfg := macvtapCfg()
	cfg.Node, cfg.FlockID = "n1", "f1"
	cfg.net = &nic.Spec{Parent: "Wi-Fi", Ndis: true}
	cfg.lease = &vipLeaser{named: func() bool { return cfg.VIPAddr != "" }, spec: *cfg.net, rec: leaseRecord{Addr: "192.168.1.50/24"}}
	card := func(dev string) (string, bool, bool) { return "{" + dev + "}", dev == "Wi-Fi", dev != "gone" }
	retry := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	was := nic.NdisSpec{Card: "{old}", Retry: retry}

	got, ok := cfg.ndisSpec(was, card)
	want := nic.NdisSpec{Card: "{Wi-Fi}", SharedMAC: true, Retry: retry,
		SystemLink:  nic.NdisLink{MAC: deriveMAC("n1", "sys"), Addrs: []string{"10.42.7.1"}},
		ServiceLink: nic.NdisLink{MAC: cfg.serviceMAC(), Addrs: []string{"192.168.1.50"}}}
	if !ok || !reflect.DeepEqual(got, want) {
		t.Errorf("told %+v (%v)\nwant %+v", got, ok, want)
	}
	// Written and read back, it is what it was: a file that says so already is not written again.
	b, _ := json.MarshalIndent(got, "", "  ")
	var back nic.NdisSpec
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatal(err)
	}
	if again, _ := cfg.ndisSpec(back, card); !reflect.DeepEqual(again, got) {
		t.Errorf("told again %+v", again)
	}

	cfg.VIPAddr = "192.168.1.9/24"
	if got, _ := cfg.ndisSpec(was, card); !slices.Equal(got.ServiceLink.Addrs, []string{"192.168.1.9"}) {
		t.Errorf("a named address: %v", got.ServiceLink.Addrs)
	}
	cfg.net.Parent = "gone"
	if got, ok := cfg.ndisSpec(was, card); ok || !reflect.DeepEqual(got, was) {
		t.Errorf("a card that is gone: %+v (%v)", got, ok)
	}
}

// The host leases the flock's address under briard-ndis on a cable too, so that a move between
// cable and Wi-Fi never changes who asks; and the lease goes on from the card the guest moved to.
func TestTheLeaseMovesWithTheCard(t *testing.T) {
	cable, radio := nic.Spec{Parent: "Ethernet", Ndis: true}, nic.Spec{Parent: "Wi-Fi", Ndis: true}
	if !singleAnchor(cable) || !singleAnchor(radio) {
		t.Fatal("the host does not lease under briard-ndis")
	}
	now := time.Now()
	l := &vipLeaser{named: func() bool { return false }, spec: cable, now: func() time.Time { return now },
		rec: leaseRecord{Addr: "192.168.1.50/24", Renew: now.Add(time.Hour)}, wake: make(chan struct{}, 1)}
	l.moveTo(radio)
	if l.parent() != "Wi-Fi" || l.held() != "192.168.1.50/24" || l.due().After(now) || len(l.wake) != 1 {
		t.Errorf("on %s with %s, due in %s, woken %d", l.parent(), l.held(), l.due().Sub(now), len(l.wake))
	}
}
