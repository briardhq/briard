package host

import (
	"context"
	"slices"

	"briard.io/agent/guest"
	"briard.io/agent/nic"
)

// The copy: the host duty the wireless substrate adds. ipvlan delivers a frame from the wire to a
// child only when its destination is an address configured on that child (nic/ipvtap.go), and the
// guest's addresses live in the guest, so every tick the host copies the guest's live node IP and
// VIP onto the children in nic.HoldNS, and follows the VIP when it moves. The service NIC's IPv6
// addresses are copied onto its child the same way, every scope, because Matter reaches the guest
// over them: link-local for a device on the LAN, a ULA or a global address for one behind a Thread
// border router. LAN reach waits on the copy for at most one tick. The VIP is the host's to lease
// on this substrate (lease.go), and every reply to the host's requests is broadcast, so the lease
// waits on nothing here.
//
// ⚠️ The gate: never copy an address the host holds on the parent. ipvlan checks duplicates among
// its children and never against the parent, so it accepts the copy, and the host then drops off
// the LAN in both directions until it is removed. Checked against the host's current addresses
// every tick, because the host's own lease can move under it.

// ipv6Reader is the guest's net.ipv6: the IPv6 addresses a device holds, every scope, bare.
type ipv6Reader interface {
	IPv6(ctx context.Context, dev string) ([]string, error)
}

// ipvtapCopier is the copy's machinery. On Config like beat, because it outlives one tick.
type ipvtapCopier struct {
	// hold, hold6 and hostAddrs are nic.Hold, nic.HoldIPv6 and the parent's addresses of both
	// families, as fields so the gate is testable without a live namespace. Not a seam -- a test
	// double inside one component.
	hold      func(context.Context, map[string][]string) error
	hold6     func(context.Context, map[string][]string) error
	hostAddrs func(string) []string
}

func newIPvtapCopier() *ipvtapCopier {
	return &ipvtapCopier{hold: nic.Hold, hold6: nic.HoldIPv6, hostAddrs: func(dev string) []string {
		return append(nic.IPv4s(dev), nic.IPv6s(dev)...)
	}}
}

// tick is one pass of the copy. It changes nothing on any substrate but ipvtap. vip is the
// cycle's one answer to net.vip; v6 asks net.ipv6.
func (c *ipvtapCopier) tick(ctx context.Context, cfg Config, vip guest.VIPReader, v6 ipv6Reader, logf func(string, ...any)) {
	if c == nil || cfg.net == nil || !cfg.net.Ipvtap || ctx.Err() != nil {
		return
	}
	host := c.hostAddrs(cfg.net.Parent)
	want := map[string][]string{cfg.net.SystemTap: nil}
	if node := cfg.guestNodeIP(); node != "" && !slices.Contains(host, node) {
		want[cfg.net.SystemTap] = []string{node}
	}
	// The VIP the guest holds now. A guest that does not answer leaves the service child as it
	// is: the read fails on a channel blip far more often than the address moves, and on this
	// substrate there is no peer the address could have moved to. The next answer settles it.
	if svc := cfg.net.ServiceTap; svc != "" && cfg.VIPDev != "" {
		rctx, cancel := context.WithTimeout(ctx, vipVerbTimeout)
		cidr, err := vip.VIP(rctx, cfg.VIPDev)
		cancel()
		if ctx.Err() != nil {
			return // a shutdown, not a guest that stopped answering (viproute.go says why)
		}
		if err == nil {
			want[svc] = nil
			if a := wantVIPRoute(cidr, nil); a != "" && !slices.Contains(host, a) {
				want[svc] = []string{a}
			}
		}
	}
	// The service NIC's IPv6 addresses, by the same rules: none held is an empty child, a guest
	// that does not answer (or one too old to know the verb) leaves the child as it is, and the
	// host's own addresses are never held. A guest that derived its link-local from the MAC it
	// shares with the host holds the host's own; the gate keeps the host on its LAN.
	var want6 map[string][]string
	if svc := cfg.net.ServiceTap; svc != "" && cfg.VIPDev != "" {
		rctx, cancel := context.WithTimeout(ctx, vipVerbTimeout)
		addrs, err := v6.IPv6(rctx, cfg.VIPDev)
		cancel()
		if ctx.Err() != nil {
			return
		}
		if err == nil {
			want6 = map[string][]string{svc: nil}
			for _, a := range addrs {
				if !slices.Contains(host, a) {
					want6[svc] = append(want6[svc], a)
				}
			}
		}
	}
	step, cancel := context.WithTimeout(ctx, vipVerbTimeout)
	defer cancel()
	if err := c.hold(step, want); err != nil {
		logf("network: could not copy the guest's addresses onto its ipvtap children: %v", err)
	}
	if want6 != nil {
		if err := c.hold6(step, want6); err != nil {
			logf("network: could not copy the guest's IPv6 addresses onto its ipvtap child: %v", err)
		}
	}
}
