package host

import (
	"context"
	"time"

	"briard.io/agent/guestagent"
	"briard.io/agent/nic"
)

// The guest's way to this machine's address on the household's LAN. The guest is one machine among
// the household's, and an app that is to use a program on this one is given this one's LAN address,
// as any other machine would be. It is the household's own to fix in their router, and it means the
// same from every node of a flock: an app that moved to another node goes on reaching this one over
// the LAN. From this node a kernel keeps the frames of a macvtap or ipvtap child from its parent,
// so here alone the guest is told to take the private link: the mirror of the VIP's route
// (viproute.go).
//
// What the guest sends comes from its service address, so this machine's own firewall judges it as it
// would another machine of the LAN. Where host and guest share the LAN already, or briard-ndis
// carries the frames between them, there is no private link and nothing to do.

// hostRouter is the guest's net.host.
type hostRouter interface {
	RouteHost(ctx context.Context, r guestagent.HostRoute) error
}

// hostLANAgain is how often the guest is told the same again, for the route its kernel drops with the
// link or with the service address it is sent from.
const hostLANAgain = 5 * time.Minute

// hostLAN keeps the guest's route. It lives for the observe loop, like the vipRouter.
type hostLAN struct {
	addr func(dev string) string // nic.LANAddr
	now  func() time.Time
	told guestagent.HostRoute
	at   time.Time
	said string // the last failure, so that it is logged once
}

func newHostLAN() *hostLAN { return &hostLAN{addr: nic.LANAddr, now: time.Now} }

// tick tells the guest when either address is another one. A guest that holds no service address runs
// no app, and its route went with the address. A machine that has no LAN address now, its cable out or
// its lease not there yet, changes nothing: apps keep the way they had.
func (h *hostLAN) tick(ctx context.Context, cfg Config, vip vipAnswer, r hostRouter, logf func(string, ...any)) {
	if cfg.net == nil || cfg.WitnessTap == "" || cfg.hostNodeIP() == "" || ctx.Err() != nil {
		return
	}
	served := wantVIPRoute(vip.cidr, vip.err)
	if served == "" {
		h.told = guestagent.HostRoute{}
		return
	}
	lan := h.addr(cfg.net.Parent)
	if lan == "" {
		return
	}
	want := guestagent.HostRoute{Host: lan, Dev: cfg.privDev(), Via: cfg.hostNodeIP(), From: served}
	if want == h.told && h.now().Sub(h.at) < hostLANAgain {
		return
	}
	rctx, cancel := context.WithTimeout(ctx, vipVerbTimeout)
	defer cancel()
	if err := r.RouteHost(rctx, want); err != nil {
		h.told = guestagent.HostRoute{} // it may have been done in part, over what was told before
		if err.Error() != h.said {
			h.said = err.Error()
			logf("host route: %v -- apps cannot reach this machine at %s; trying again", err, lan)
		}
		return
	}
	if want != h.told {
		logf("host route: apps reach this machine at %s over the private link", lan)
	}
	h.told, h.at, h.said = want, h.now(), ""
}
