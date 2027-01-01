package nic

import (
	"context"
	"fmt"
	"strings"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"
)

// vswitchComponent is the ComponentId of a Hyper-V virtual network adapter: the card an external
// virtual switch gives this PC in exchange for the real one it takes.
const vswitchComponent = "vms_mp"

// servable reports whether briard-ndis can serve the guest over a: a card, or what holds this PC's
// address in a card's place, which is the household's own bridge or its external virtual switch. A
// VPN's adapter is neither, whatever default route it holds.
func servable(a adapter) bool {
	if isHardware(a.index) {
		return true
	}
	id := componentID(a.guid)
	return strings.EqualFold(id, bridgeComponent) || strings.EqualFold(id, vswitchComponent)
}

// ndisHost: a machine with briard's bridge serves over it, whatever else is installed.
//
// ⚠️ A list of adapters that cannot be read shows no bridge either, and answers no.
func ndisHost() bool {
	if len(adapters()) == 0 || IsBridge(BridgeName) {
		return false
	}
	s, err := openNdis(windows.SERVICE_QUERY_STATUS)
	if err != nil {
		return false
	}
	s.Close()
	return true
}

func openNdis(access uint32) (*mgr.Service, error) {
	m, err := windows.OpenSCManager(nil, nil, windows.SC_MANAGER_CONNECT)
	if err != nil {
		return nil, fmt.Errorf("the service manager: %w", err)
	}
	defer windows.CloseServiceHandle(m)
	h, err := windows.OpenService(m, windows.StringToUTF16Ptr(NdisName), access)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", NdisName, err)
	}
	return &mgr.Service{Name: NdisName, Handle: h}, nil
}

// ndisCard shares this PC's MAC on a radio, whose access point carries no other, and on anything
// that is not a card, which knows the MACs behind it and drops the rest.
func ndisCard(dev string) (guid string, shared, ok bool) {
	a, ok := byName(adapters(), dev)
	if !ok {
		return "", false, false
	}
	return a.guid, a.ifType == windows.IF_TYPE_IEEE80211 || !isHardware(a.index), true
}

func hasIP(guid string) bool {
	a, ok := byGUID(adapters(), guid)
	return ok && a.ipBound
}

// swallowed reads whether IP is bound to dev: a bridge or a virtual switch takes it off its members.
func swallowed(dev string) bool {
	a, ok := byName(adapters(), dev)
	return ok && !a.ipBound
}

// loopback is Windows' own loopback adapter, by the name it has on this machine.
func loopback() string {
	for _, a := range adapters() {
		if a.ifType == windows.IF_TYPE_SOFTWARE_LOOPBACK {
			return a.name
		}
	}
	return ""
}

func convergeNdis(ctx context.Context, s Spec) error {
	lo := loopback()
	if lo == "" {
		return fmt.Errorf("nic: this machine has no loopback adapter")
	}
	for _, a := range s.Addrs {
		a.Dev = lo
		if err := ensureAddr(ctx, a); err != nil {
			return err
		}
	}
	sv, err := openNdis(windows.SERVICE_QUERY_STATUS | windows.SERVICE_START)
	if err != nil {
		return err
	}
	defer sv.Close()
	if st, err := sv.Query(); err != nil {
		return fmt.Errorf("ask %s its state: %w", NdisName, err)
	} else if st.State != svc.Stopped {
		return nil
	}
	if err := sv.Start(); err != nil && err != windows.ERROR_SERVICE_ALREADY_RUNNING {
		return fmt.Errorf("start %s: %w", NdisName, err)
	}
	return nil
}

func convergedNdis(s Spec) bool {
	lo := loopback()
	for _, a := range s.Addrs {
		if a.CIDR != "" && !hasAddr(lo, a.CIDR) {
			return false
		}
	}
	sv, err := openNdis(windows.SERVICE_QUERY_STATUS)
	if err != nil {
		return false
	}
	defer sv.Close()
	st, err := sv.Query()
	return err == nil && st.State != svc.Stopped
}

// RemoveNdisAddrs takes this node's own addresses off Windows' loopback, where convergeNdis put them.
func RemoveNdisAddrs(ctx context.Context, ips ...string) error {
	lo := loopback()
	for _, ip := range ips {
		if cidr := ip + "/32"; ip != "" && hasAddr(lo, cidr) {
			if err := delAddr(ctx, Addr{CIDR: cidr, Dev: lo}); err != nil {
				return fmt.Errorf("taking %s off %s: %w", ip, lo, err)
			}
		}
	}
	return nil
}
