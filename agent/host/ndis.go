package host

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"briard.io/agent/nic"
	"briard.io/agent/platform"
	"briard.io/shared/atomicfile"
)

// On a Windows machine with no bridge of briard's, briard-ndis carries the guest's frames
// (agent/cmd/briard-ndis), and what the agent does for it is to say, in a file, over which card and
// for whom. A move to another card is another line in that file: the guest keeps running and keeps its
// addresses.

// ndisPath is where one of the files briard-ndis and the agent share is.
func ndisPath(name string) string { return filepath.Join(prefixDir, name) }

// ndisTakesUp is how long after a write briard-ndis is on the card it names: it reads the file every
// 2 s.
const ndisTakesUp = 3 * time.Second

// ndisSpec is what briard-ndis is to do now, given what it was last told: that Retry is somebody's act,
// and stays. false while the card is not there, when it is left with what it has.
func (cfg Config) ndisSpec(was nic.NdisSpec, card func(string) (string, bool, bool)) (nic.NdisSpec, bool) {
	guid, shared, ok := card(cfg.net.Parent)
	if !ok {
		return was, false
	}
	s := nic.NdisSpec{Card: guid, SharedMAC: shared, Retry: was.Retry,
		SystemLink:  nic.NdisLink{MAC: deriveMAC(cfg.Node, "sys")},
		ServiceLink: nic.NdisLink{MAC: cfg.serviceMAC()},
	}
	if a := cfg.guestNodeIP(); a != "" {
		s.SystemLink.Addrs = []string{a}
	}
	vip := bareIP(cfg.vipAddr())
	if vip == "" {
		vip = bareIP(cfg.lease.held())
	}
	if vip != "" {
		s.ServiceLink.Addrs = []string{vip}
	}
	return s, true
}

// tellNdis writes what briard-ndis is to do, when that is not what the file says. It does nothing
// on any other substrate.
func (cfg Config) tellNdis(logf func(string, ...any)) {
	if cfg.net == nil || !cfg.net.Ndis {
		return
	}
	ndisSpecMu.Lock()
	defer ndisSpecMu.Unlock()
	path := ndisPath(nic.NdisSpecFile)
	var was nic.NdisSpec
	b, err := os.ReadFile(path)
	if err == nil {
		err = json.Unmarshal(b, &was)
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		logf("network: what %s was last told: %v; writing it again", nic.NdisName, err)
	}
	want, ok := cfg.ndisSpec(was, nic.NdisCard)
	if !ok {
		return
	}
	now, _ := json.MarshalIndent(want, "", "  ")
	if string(now) == string(b) {
		return
	}
	if err := atomicfile.Write(path, now, 0o600, 0o700); err != nil {
		logf("network: could not tell %s what to do: %v", nic.NdisName, err)
		return
	}
	logf("network: told %s to serve the guest over %s (%s, this machine's MAC shared: %v), at %v and %v", nic.NdisName,
		cfg.net.Parent, want.Card, want.SharedMAC, want.SystemLink.Addrs, want.ServiceLink.Addrs)
}

// renewNdis starts briard-ndis again as the guest is about to be launched, the one moment it carries
// nothing: an update replaces its file under it, and it goes on as the release before until then.
func (cfg Config) renewNdis(ctx context.Context, logf func(string, ...any)) {
	if cfg.NetMode != platform.NetNdis {
		return
	}
	err := platform.StopService(ctx, nic.NdisName, 0, logf)
	if err == nil {
		err = platform.StartService(ctx, nic.NdisName)
	}
	if err != nil {
		logf("network: could not start %s again before the guest: %v", nic.NdisName, err)
	}
}

// followNdis is a move under briard-ndis: it is told of the other card, the lease goes on from there,
// and the guest, which felt nothing, is made to say where it is, since on a radio its addresses have
// just changed MAC.
func (cfg Config) followNdis(ctx context.Context, logf func(string, ...any)) {
	cfg.tellNdis(logf)
	cfg.lease.moveTo(*cfg.net)
	select {
	case <-ctx.Done():
		return
	case <-time.After(ndisTakesUp):
	}
	actx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := platform.Adopt(cfg.guestSpec()).AnnounceSelf(actx); err != nil {
		logf("network: could not have the guest announce itself on %s: %v", cfg.net.Parent, err)
	}
}
