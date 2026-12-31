// briard-ndis carries the guest's frames between qemu and the household's network card on Windows,
// beside the PC's own use of that card, over WinpkFilter's driver: what a macvtap child (or, on a
// radio, an ipvtap child) is on Linux.
//
// It is a program and a Windows service of its own so that the guest's network outlives the agent's
// restarts and updates. The driver only gives it a copy of what passes, so a briard-ndis that dies
// or hangs costs the guest its network and the PC nothing.
//
// This file is the decisions, with no Windows in it.
package main

import (
	"encoding/binary"
	"fmt"
	"net"
	"net/netip"

	"briard.io/agent/nic"
)

type mac [6]byte

var (
	be = binary.BigEndian
	le = binary.LittleEndian
)

// The guest's two network cards. A frame's destinations among them are a set, one bit each.
const (
	systemLink = iota
	serviceLink
	linkCount
)

// shape decides where a frame goes. The driver hands over a copy of what the PC sends and of what
// the card receives; the PC keeps its own of both.
//
// On a cable the guest is on the network with MACs of its own. With a shared MAC (nic.NdisSpec) its
// frames leave with the PC's, and what comes back is told apart by address. Towards this PC, and
// between the guest's two cards, it keeps its own MACs in both.
type shape struct {
	pc      mac // the PC's MAC on this card
	shared  bool
	macs    [linkCount]mac
	told    map[netip.Addr]int     // the guest's IPv4 addresses, as the agent gave them, and the card each is on
	learned map[netip.Addr]*learnt // its IPv6 addresses, as it used them
	own     map[netip.Addr]bool    // this PC's addresses, never the guest's whatever anybody says
	clock   uint64
}

type learnt struct {
	link int
	used uint64 // shape.clock when it last sent from it
}

// learnMax bounds the learnt addresses. The guest drops an address without saying so (a temporary
// one after a day, all of them when the household's prefix changes), and each is a line in the
// driver's table; the one unused longest makes room.
const learnMax = 32

// newShape is the shape a spec asks for. The PC's own MAC and addresses are the caller's to fill in.
func newShape(s nic.NdisSpec) (*shape, error) {
	sh := &shape{shared: s.SharedMAC, told: map[netip.Addr]int{}, learned: map[netip.Addr]*learnt{}}
	for i, l := range [linkCount]nic.NdisLink{s.SystemLink, s.ServiceLink} {
		h, err := net.ParseMAC(l.MAC)
		if err != nil || len(h) != 6 {
			return nil, fmt.Errorf("the guest's MAC %q: %v", l.MAC, err)
		}
		sh.macs[i] = mac(h)
		for _, a := range l.Addrs {
			ip, err := netip.ParseAddr(a)
			if err != nil || !ip.Is4() {
				return nil, fmt.Errorf("the guest's address %q is not an IPv4 address", a)
			}
			sh.told[ip] = i
		}
	}
	return sh, nil
}

const (
	etherIPv4 = 0x0800
	etherARP  = 0x0806
	etherIPv6 = 0x86DD
)

func macAt(f []byte, i int) mac { return mac(f[i : i+6]) }

func addr4(b []byte) netip.Addr { return netip.AddrFrom4([4]byte(b)) }
func addr6(b []byte) netip.Addr { return netip.AddrFrom16([16]byte(b)) }

// linkOf is the guest's card with this MAC, or -1.
func (s *shape) linkOf(m mac) int {
	for i := range s.macs {
		if s.macs[i] == m {
			return i
		}
	}
	return -1
}

// holder is the guest's card an address is on, or -1.
func (s *shape) holder(a netip.Addr) int {
	if s.own[a] {
		return -1
	}
	if i, ok := s.told[a]; ok {
		return i
	}
	if l := s.learned[a]; l != nil {
		return l.link
	}
	return -1
}

// learn records the IPv6 address a frame of the guest's came from. It says whether that changed what
// the driver has to be told.
func (s *shape) learn(link int, f []byte) bool {
	if be.Uint16(f[12:]) != etherIPv6 || len(f) < 54 {
		return false
	}
	a := addr6(f[22:38])
	// Duplicate address detection asks for the address it is about to take, from none.
	if a.IsUnspecified() && len(f) >= 78 && f[20] == 58 && f[54] == 135 {
		a = addr6(f[62:78])
	}
	if a.IsUnspecified() || a.IsMulticast() || s.own[a] {
		return false
	}
	s.clock++
	if l := s.learned[a]; l != nil {
		l.used = s.clock
		moved := l.link != link
		l.link = link
		return moved
	}
	if len(s.learned) >= learnMax {
		var oldest netip.Addr
		for b, l := range s.learned {
			if !oldest.IsValid() || l.used < s.learned[oldest].used {
				oldest = b
			}
		}
		delete(s.learned, oldest)
	}
	s.learned[a] = &learnt{link, s.clock}
	return true
}

// fromGuest says where a frame from one of the guest's cards goes: to its other card, out of the PC's
// card, up to this PC. One with a MAC that is not that card's own goes nowhere: nothing could come
// back to it.
func (s *shape) fromGuest(link int, f []byte) (links uint, wire, host bool) {
	if macAt(f, 6) != s.macs[link] {
		return 0, false, false
	}
	dst := macAt(f, 0)
	if f[0]&1 != 0 {
		return (1<<linkCount - 1) &^ (1 << link), true, true
	}
	if dst == s.pc {
		return 0, false, true
	}
	if i := s.linkOf(dst); i >= 0 {
		return 1 << i &^ (1 << link), false, false
	}
	return 0, true, false
}

// dress gives a frame about to leave the PC's card the PC's MAC, when that is shared, wherever the
// frame carries the guest's: the source, ARP's sender, and IPv6 neighbour discovery's link-layer
// option.
func (s *shape) dress(f []byte) {
	if !s.shared {
		return
	}
	copy(f[6:12], s.pc[:])
	switch be.Uint16(f[12:]) {
	case etherARP:
		if len(f) >= 42 {
			copy(f[22:28], s.pc[:])
		}
	case etherIPv6:
		at := map[byte]int{133: 62, 134: 70, 135: 78, 136: 78} // where each message's options start
		if len(f) < 62 || f[20] != 58 || at[f[54]] == 0 {
			return
		}
		end := min(54+int(be.Uint16(f[18:])), len(f))
		for i := at[f[54]]; i+8 <= end && f[i+1] != 0; i += 8 * int(f[i+1]) {
			if f[i] == 1 || f[i] == 2 {
				copy(f[i+2:i+8], s.pc[:])
			}
		}
		complete(f)
	}
}

// announcement is what tells the network where each of the guest's addresses is: an ARP announcement,
// or for IPv6 an unsolicited neighbour advertisement, dressed as anything else of the guest's.
func (s *shape) announcement() (fs [][]byte) {
	for a, i := range s.told {
		if s.own[a] {
			continue
		}
		f := append([]byte{255, 255, 255, 255, 255, 255}, s.macs[i][:]...)
		f = append(f, 0x08, 0x06, 0, 1, 0x08, 0, 6, 4, 0, 1)
		f = append(append(f, s.macs[i][:]...), a.AsSlice()...)
		f = append(append(f, 0, 0, 0, 0, 0, 0), a.AsSlice()...)
		fs = append(fs, f)
	}
	for a, l := range s.learned {
		if s.own[a] {
			continue
		}
		everyone := netip.MustParseAddr("ff02::1")
		f := append([]byte{0x33, 0x33, 0, 0, 0, 1}, s.macs[l.link][:]...)
		f = append(f, 0x86, 0xdd, 0x60, 0, 0, 0, 0, 32, 58, 255)
		f = append(append(f, a.AsSlice()...), everyone.AsSlice()...)
		f = append(f, 136, 0, 0, 0, 0x20, 0, 0, 0) // to replace what a neighbour has
		f = append(append(f, a.AsSlice()...), 2, 1)
		f = append(f, s.macs[l.link][:]...)
		complete(f)
		fs = append(fs, f)
	}
	for _, f := range fs {
		s.dress(f)
	}
	return fs
}

// toGuest says which of the guest's cards get a frame the PC's card received (sent false) or this PC
// sent (sent true), and makes the frame what the guest should see.
func (s *shape) toGuest(f []byte, sent bool) (links uint) {
	src, dst := macAt(f, 6), macAt(f, 0)
	if s.linkOf(src) >= 0 || !sent && src == s.pc {
		return 0 // the guest's own frame, or this station's, repeated by the access point
	}
	if f[0]&1 != 0 {
		links = 1<<linkCount - 1
	} else if i := s.linkOf(dst); i >= 0 {
		links = 1 << i
	} else if s.shared && !sent && dst == s.pc {
		i := s.holder(destination(f))
		if i < 0 {
			return 0
		}
		links = 1 << i
		copy(f, s.macs[i][:])
		if be.Uint16(f[12:]) == etherARP {
			copy(f[32:38], s.macs[i][:])
		}
	}
	if links != 0 && sent {
		complete(f)
	}
	return links
}

func destination(f []byte) (a netip.Addr) {
	switch be.Uint16(f[12:]) {
	case etherIPv4:
		if len(f) >= 34 {
			a = addr4(f[30:34])
		}
	case etherARP:
		if len(f) >= 42 {
			a = addr4(f[38:42])
		}
	case etherIPv6:
		if len(f) >= 54 {
			a = addr6(f[38:54])
		}
	}
	return a
}

// complete fills in the checksums of a frame that has not been through a card: Windows leaves them
// to the hardware, and the guest would drop every such frame.
func complete(f []byte) {
	var proto byte
	var body []byte
	var pseudo uint32
	switch be.Uint16(f[12:]) {
	case etherIPv4:
		if len(f) < 34 || f[14]>>4 != 4 {
			return
		}
		head, total := int(f[14]&15)*4, int(be.Uint16(f[16:]))
		if head < 20 || total < head || 14+total > len(f) {
			return
		}
		f[24], f[25] = 0, 0
		be.PutUint16(f[24:], ^fold(sum(f[14:14+head], 0)))
		if be.Uint16(f[20:])&0x3fff != 0 {
			return // a fragment: Windows summed the whole datagram before it cut it up
		}
		proto, body = f[23], f[14+head:14+total]
		pseudo = sum(f[26:34], uint32(proto)+uint32(len(body)))
	case etherIPv6:
		if len(f) < 54 {
			return
		}
		size := int(be.Uint16(f[18:]))
		if 54+size > len(f) {
			return
		}
		proto, body = f[20], f[54:54+size]
		pseudo = sum(f[22:54], uint32(proto)+uint32(len(body)))
	}
	at := 0
	switch {
	case proto == 6 && len(body) >= 20:
		at = 16
	case proto == 17 && len(body) >= 8:
		if at = 6; body[6] == 0 && body[7] == 0 {
			return // none, which IPv4 allows
		}
	case proto == 58 && len(body) >= 4:
		at = 2
	default:
		return
	}
	body[at], body[at+1] = 0, 0
	c := ^fold(sum(body, pseudo))
	if c == 0 && proto == 17 {
		c = 0xffff
	}
	be.PutUint16(body[at:], c)
}

func sum(b []byte, s uint32) uint32 {
	for ; len(b) >= 2; b = b[2:] {
		s += uint32(be.Uint16(b))
	}
	if len(b) == 1 {
		s += uint32(b[0]) << 8
	}
	return s
}

func fold(s uint32) uint16 {
	for s > 0xffff {
		s = s&0xffff + s>>16
	}
	return uint16(s)
}

// rule is one line of what the driver does by itself, first match first: only the frames that may
// concern the guest are handed over, and the PC's own traffic never comes near this program.
type rule struct {
	sent, received bool
	pass           bool         // not handed over at all
	dst            mac          // zero for any
	kind           uint16       // EtherType, 0 for any
	to             netip.Prefix // zero for any
}

// rules is the driver's table for the guest as it is known now.
func (s *shape) rules() []rule {
	var rs []rule
	for _, m := range s.macs {
		// What this PC sends to the guest goes out of the card too, where nobody takes it. The mode
		// that would keep it in takes the frames that are to be copied as well, and the PC loses ARP.
		rs = append(rs, rule{sent: true, received: !s.shared, dst: m})
	}
	if s.shared {
		mine := func(a netip.Addr) {
			if !s.own[a] {
				rs = append(rs, rule{received: true, dst: s.pc, to: netip.PrefixFrom(a, a.BitLen())})
			}
		}
		for a := range s.told {
			mine(a)
		}
		for a := range s.learned {
			mine(a)
		}
		rs = append(rs, rule{received: true, kind: etherARP}) // answers come to the shared MAC
	}
	for _, p := range []string{"224.0.0.0/4", "ff00::/8"} {
		rs = append(rs, rule{sent: true, received: true, to: netip.MustParsePrefix(p)})
	}
	return append(rs, rule{sent: true, received: true, dst: mac{255, 255, 255, 255, 255, 255}},
		rule{sent: true, received: true, pass: true})
}
