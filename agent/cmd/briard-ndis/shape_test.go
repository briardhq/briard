package main

import (
	"net"
	"net/netip"
	"slices"
	"testing"

	"briard.io/agent/nic"
)

var (
	pcMAC    = mac{2, 0, 0, 0, 0, 1}
	sysMAC   = mac{2, 0, 0, 0, 0, 2} // the guest's two
	svcMAC   = mac{2, 0, 0, 0, 0, 4}
	otherMAC = mac{2, 0, 0, 0, 0, 3}
	all      = mac{255, 255, 255, 255, 255, 255}
	sysIP    = netip.MustParseAddr("10.71.100.1")
	svcIP    = netip.MustParseAddr("192.168.1.50")
	otherIP  = netip.MustParseAddr("192.168.1.60")
	svcIP6   = netip.MustParseAddr("fe80::50")
	otherIP6 = netip.MustParseAddr("fe80::60")
)

const (
	toSystem uint = 1 << systemLink
	toLAN    uint = 1 << serviceLink
	toBoth        = toSystem | toLAN
)

func testShape(t *testing.T, shared bool) *shape {
	t.Helper()
	s, err := newShape(nic.NdisSpec{Card: "{x}", SharedMAC: shared,
		SystemLink:  nic.NdisLink{MAC: net.HardwareAddr(sysMAC[:]).String(), Addrs: []string{sysIP.String()}},
		ServiceLink: nic.NdisLink{MAC: net.HardwareAddr(svcMAC[:]).String(), Addrs: []string{svcIP.String()}}})
	if err != nil {
		t.Fatal(err)
	}
	s.pc = pcMAC
	return s
}

func ether(dst, src mac, kind uint16, body ...byte) []byte {
	f := append(append(slices.Clone(dst[:]), src[:]...), byte(kind>>8), byte(kind))
	return append(f, body...)
}

func arp(dst, src mac, op byte, sip, tip netip.Addr, tha mac) []byte {
	b := []byte{0, 1, 8, 0, 6, 4, 0, op}
	b = append(append(b, src[:]...), sip.AsSlice()...)
	return ether(dst, src, etherARP, append(append(b, tha[:]...), tip.AsSlice()...)...)
}

// ip4 is a frame with the checksums an offloading Windows leaves: none, and a partial one.
func ip4(dst, src mac, proto byte, sip, dip netip.Addr, body []byte) []byte {
	h := make([]byte, 20)
	h[0], h[8], h[9] = 0x45, 64, proto
	be.PutUint16(h[2:], uint16(20+len(body)))
	copy(h[12:], sip.AsSlice())
	copy(h[16:], dip.AsSlice())
	return ether(dst, src, etherIPv4, append(h, body...)...)
}

func ip6(dst, src mac, proto byte, sip, dip netip.Addr, body []byte) []byte {
	h := make([]byte, 40)
	h[0], h[6], h[7] = 0x60, proto, 255
	be.PutUint16(h[4:], uint16(len(body)))
	copy(h[8:], sip.AsSlice())
	copy(h[24:], dip.AsSlice())
	return ether(dst, src, etherIPv6, append(h, body...)...)
}

// sound checks a frame's checksums the way a receiver does: everything, itself included, sums to
// all ones.
func sound(t *testing.T, f []byte) {
	t.Helper()
	if be.Uint16(f[12:]) == etherIPv4 {
		if got := fold(sum(f[14:34], 0)); got != 0xffff {
			t.Errorf("the IPv4 header sums to %#x", got)
		}
		b := f[34:]
		if got := fold(sum(b, sum(f[26:34], uint32(f[23])+uint32(len(b))))); got != 0xffff {
			t.Errorf("the body sums to %#x", got)
		}
		return
	}
	b := f[54:]
	if got := fold(sum(b, sum(f[22:54], uint32(f[20])+uint32(len(b))))); got != 0xffff {
		t.Errorf("the body sums to %#x", got)
	}
}

func tcpBody(n int) []byte {
	b := make([]byte, 20+n)
	b[12], b[16], b[17] = 5<<4, 0xbe, 0xef
	for i := range n {
		b[20+i] = byte(i * 7)
	}
	return b
}

func TestASpecThatMakesNoSenseIsRefused(t *testing.T) {
	good := nic.NdisLink{MAC: "02:00:00:00:00:02"}
	for name, l := range map[string]nic.NdisLink{
		"no MAC":          {},
		"a longer MAC":    {MAC: "02:00:00:00:00:02:00:00"},
		"not an address":  {MAC: good.MAC, Addrs: []string{"192.168.1.0/24"}},
		"an IPv6 address": {MAC: good.MAC, Addrs: []string{"fe80::1"}},
	} {
		if _, err := newShape(nic.NdisSpec{SystemLink: good, ServiceLink: l}); err == nil {
			t.Errorf("%s was taken", name)
		}
	}
}

func TestAFrameFromThisPCReachesTheGuestComplete(t *testing.T) {
	s := testShape(t, false)
	udp := []byte{0, 1, 0, 2, 0, 11, 0xbe, 0xef, 1, 2, 3}
	for _, f := range [][]byte{
		ip4(svcMAC, pcMAC, 6, otherIP, svcIP, tcpBody(101)),
		ip4(svcMAC, pcMAC, 17, otherIP, svcIP, udp),
		ip6(svcMAC, pcMAC, 6, otherIP6, svcIP6, tcpBody(100)),
		ip6(svcMAC, pcMAC, 17, otherIP6, svcIP6, udp),
	} {
		if s.toGuest(f, true) != toLAN {
			t.Fatalf("not for the guest: %x", f)
		}
		sound(t, f)
	}
	frag := ip4(svcMAC, pcMAC, 17, otherIP, svcIP, udp)
	frag[20] = 0x20
	s.toGuest(frag, true)
	if frag[40] != 0xbe || frag[41] != 0xef {
		t.Error("a fragment's checksum was rewritten")
	}
}

func TestOnACableTheGuestIsToldApartByMAC(t *testing.T) {
	s := testShape(t, false)
	for name, c := range map[string]struct {
		f    []byte
		sent bool
		want uint
	}{
		"to one card":             {ip4(sysMAC, otherMAC, 6, otherIP, sysIP, tcpBody(0)), false, toSystem},
		"to the other":            {ip4(svcMAC, otherMAC, 6, otherIP, svcIP, tcpBody(0)), false, toLAN},
		"to the PC":               {ip4(pcMAC, otherMAC, 6, otherIP, svcIP, tcpBody(0)), false, 0},
		"to a third machine":      {ip4(otherMAC, pcMAC, 6, otherIP, svcIP, tcpBody(0)), false, 0},
		"to everybody":            {arp(all, otherMAC, 1, otherIP, svcIP, mac{}), false, toBoth},
		"to everybody, by the PC": {arp(all, pcMAC, 1, otherIP, svcIP, mac{}), true, toBoth},
		"the guest's own, back":   {arp(all, svcMAC, 1, svcIP, otherIP, mac{}), false, 0},
	} {
		if got := s.toGuest(c.f, c.sent); got != c.want {
			t.Errorf("%s: %b", name, got)
		}
	}
	f := arp(all, svcMAC, 1, svcIP, otherIP, mac{})
	was := slices.Clone(f)
	if s.dress(f); !slices.Equal(f, was) {
		t.Error("a frame with a MAC of the guest's own was rewritten")
	}
}

func TestWhereTheGuestsFramesGo(t *testing.T) {
	for _, shared := range []bool{false, true} {
		s := testShape(t, shared)
		for name, c := range map[string]struct {
			src, dst   mac
			links      uint
			wire, host bool
		}{
			"everybody":                {svcMAC, all, toSystem, true, true},
			"the PC":                   {svcMAC, pcMAC, 0, false, true},
			"another machine":          {svcMAC, otherMAC, 0, true, false},
			"its other card":           {svcMAC, sysMAC, toSystem, false, false},
			"itself":                   {svcMAC, svcMAC, 0, false, false},
			"from a MAC not the guest": {otherMAC, all, 0, false, false},
			"from its other card's":    {sysMAC, all, 0, false, false},
		} {
			if l, w, h := s.fromGuest(serviceLink, ether(c.dst, c.src, etherIPv4)); l != c.links || w != c.wire || h != c.host {
				t.Errorf("shared %v, %s: links %b wire %v host %v", shared, name, l, w, h)
			}
		}
	}
}

func TestWithASharedMACTheGuestWearsThePCs(t *testing.T) {
	s := testShape(t, true)
	f := arp(all, svcMAC, 1, svcIP, otherIP, mac{})
	if s.dress(f); macAt(f, 6) != pcMAC || macAt(f, 22) != pcMAC {
		t.Errorf("ARP went out as %x / %x", f[6:12], f[22:28])
	}
	// The answer comes to the shared MAC, and is one of the guest's cards' by its address.
	for i, a := range []netip.Addr{sysIP, svcIP} {
		f = arp(pcMAC, otherMAC, 2, otherIP, a, pcMAC)
		if s.toGuest(f, false) != 1<<i || macAt(f, 0) != s.macs[i] || macAt(f, 32) != s.macs[i] {
			t.Errorf("the ARP answer for %v reached the guest as %x", a, f)
		}
		f = ip4(pcMAC, otherMAC, 6, otherIP, a, tcpBody(0))
		if s.toGuest(f, false) != 1<<i || macAt(f, 0) != s.macs[i] {
			t.Errorf("a packet for %v did not reach it", a)
		}
	}
	if s.toGuest(arp(pcMAC, otherMAC, 2, otherIP, netip.MustParseAddr("192.168.1.99"), pcMAC), false) != 0 {
		t.Error("the PC's own answer went to the guest")
	}
	if s.toGuest(arp(all, pcMAC, 1, svcIP, otherIP, mac{}), false) != 0 {
		t.Error("the station's own broadcast, repeated by the access point, went to the guest")
	}
}

func TestNeighbourDiscoveryCarriesTheSharedMAC(t *testing.T) {
	s := testShape(t, true)
	na := make([]byte, 32)
	na[0] = 136
	copy(na[8:], svcIP6.AsSlice())
	na[24], na[25] = 2, 1
	copy(na[26:], svcMAC[:])
	f := ip6(otherMAC, svcMAC, 58, svcIP6, otherIP6, na)
	if !s.learn(serviceLink, f) || s.learn(serviceLink, f) {
		t.Error("an address is news once")
	}
	s.dress(f)
	if macAt(f, 80) != pcMAC {
		t.Errorf("the option carries %x", f[80:86])
	}
	sound(t, f)

	// Duplicate address detection is where the guest first says an address is its own.
	fresh := netip.MustParseAddr("fe80::51")
	ns := make([]byte, 24)
	ns[0] = 135
	copy(ns[8:], fresh.AsSlice())
	s.learn(systemLink, ip6(mac{0x33, 0x33, 255, 0, 0, 0x51}, sysMAC, 58, netip.IPv6Unspecified(), netip.MustParseAddr("ff02::1:ff00:51"), ns))
	if s.holder(fresh) != systemLink {
		t.Error("an address being taken was not learnt")
	}
}

func TestTheGuestIsAnnouncedWhereItIs(t *testing.T) {
	for _, shared := range []bool{false, true} {
		s := testShape(t, shared)
		s.learn(serviceLink, ip6(all, svcMAC, 6, svcIP6, otherIP6, tcpBody(0)))
		wears := func(m mac) mac {
			if shared {
				return pcMAC
			}
			return m
		}
		got := map[netip.Addr]bool{}
		for _, f := range s.announcement() {
			if f[0]&1 == 0 {
				t.Errorf("shared %v: announced to one neighbour alone: % x", shared, f)
			}
			var a netip.Addr
			var says mac
			switch be.Uint16(f[12:]) {
			case etherARP:
				a, says = addr4(f[28:]), mac(f[22:28])
				if addr4(f[38:]) != a {
					t.Errorf("shared %v: an ARP announcement asks for its own address, this one % x", shared, f)
				}
			case etherIPv6:
				a, says = addr6(f[22:38]), mac(f[80:86])
				if f[54] != 136 || addr6(f[62:78]) != a {
					t.Errorf("shared %v: not an advertisement of %v: % x", shared, a, f)
				}
				sound(t, f)
			}
			want := wears(svcMAC)
			if a == sysIP {
				want = wears(sysMAC)
			}
			if says != want || macAt(f, 6) != want {
				t.Errorf("shared %v: %v announced at %v from %v, want %v", shared, a, says, macAt(f, 6), want)
			}
			got[a] = true
		}
		if len(got) != 3 || !got[sysIP] || !got[svcIP] || !got[svcIP6] {
			t.Errorf("shared %v: announced %v", shared, got)
		}
		s.own = map[netip.Addr]bool{svcIP: true, svcIP6: true}
		if fs := s.announcement(); len(fs) != 1 {
			t.Errorf("shared %v: %d announced with two of the three this PC's own", shared, len(fs))
		}
	}
}

func TestLearntAddressesAreBoundedAndTheIdleOneGoes(t *testing.T) {
	s := testShape(t, true)
	from := func(i int) []byte {
		return ip6(otherMAC, svcMAC, 17, netip.AddrFrom16([16]byte{0xfd, 14: byte(i >> 8), 15: byte(i)}), otherIP6, make([]byte, 8))
	}
	for i := range learnMax {
		s.learn(serviceLink, from(i))
	}
	s.learn(serviceLink, from(0)) // still in use
	if !s.learn(serviceLink, from(learnMax)) || len(s.learned) != learnMax {
		t.Fatalf("%d addresses", len(s.learned))
	}
	for i, want := range map[int]int{0: serviceLink, 1: -1, learnMax: serviceLink} {
		if got := s.holder(addr6(from(i)[22:38])); got != want {
			t.Errorf("address %d is on card %d", i, got)
		}
	}
}

func TestNoFrameIsTooShort(t *testing.T) {
	for _, kind := range []uint16{etherIPv4, etherARP, etherIPv6} {
		for n := range 70 {
			for _, sent := range []bool{false, true} {
				s := testShape(t, true)
				f := ether(pcMAC, otherMAC, kind, make([]byte, n)...)
				if n > 6 {
					f[14], f[20] = 0x45, 58
				}
				s.learn(serviceLink, f)
				s.fromGuest(serviceLink, f)
				s.dress(slices.Clone(f))
				s.toGuest(f, sent)
			}
		}
	}
}

func TestTheDriversRulesNameTheGuestAndEndWithThePC(t *testing.T) {
	for _, shared := range []bool{false, true} {
		s := testShape(t, shared)
		s.learn(serviceLink, ip6(otherMAC, svcMAC, 17, svcIP6, otherIP6, make([]byte, 8)))
		rs := s.rules()
		if last := rs[len(rs)-1]; last != (rule{sent: true, received: true, pass: true}) {
			t.Errorf("shared %v: the last rule is %+v", shared, last)
		}
		for i := range s.macs {
			if rs[i] != (rule{sent: true, received: !shared, dst: s.macs[i]}) {
				t.Errorf("shared %v: card %d has %+v", shared, i, rs[i])
			}
		}
		for _, a := range []netip.Addr{sysIP, svcIP, svcIP6} {
			if slices.Contains(rs, rule{received: true, dst: pcMAC, to: netip.PrefixFrom(a, a.BitLen())}) != shared {
				t.Errorf("shared %v: a rule for %v: %v", shared, a, !shared)
			}
		}
	}
}

func TestThePCsOwnAddressIsNeverTheGuests(t *testing.T) {
	s := testShape(t, true)
	v6 := ip6(otherMAC, svcMAC, 17, svcIP6, otherIP6, make([]byte, 8))
	s.learn(serviceLink, v6)
	s.own = map[netip.Addr]bool{svcIP: true, svcIP6: true} // the router gave the PC what the guest had
	if s.toGuest(ip4(pcMAC, otherMAC, 6, otherIP, svcIP, tcpBody(0)), false) != 0 ||
		s.toGuest(ip6(pcMAC, otherMAC, 6, otherIP6, svcIP6, tcpBody(0)), false) != 0 {
		t.Error("the PC's packet went to the guest")
	}
	for _, r := range s.rules() {
		if r.dst == pcMAC && s.own[r.to.Addr()] {
			t.Errorf("the driver was told that %v is the guest's", r.to)
		}
	}
	s = testShape(t, true)
	s.own = map[netip.Addr]bool{svcIP6: true}
	if s.learn(serviceLink, v6) || len(s.learned) != 0 {
		t.Error("the PC's address was learnt as the guest's")
	}
}
