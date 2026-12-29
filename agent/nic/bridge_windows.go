package nic

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os/exec"
	"strings"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// The Windows bridge is built once, at install -- never by convergence. On Linux the agent never
// creates a bridge: a bridge parent is the user's, and the guest gets a port on it. On Windows
// there is no bridge to find and the guest's one tap has to be a member of one, so the agent
// builds it -- but as an act the installer sequences, not drift the tick restores: a Windows bridge
// carries a TAP member only if the bridge object was created with it, and only after the machine
// restarts (measured: six other levers left the member inert). So a bridge somebody deleted is not
// rebuilt by the tick; it is a degraded node that says so, exactly as a missing user bridge is on
// Linux.

// The names a person sees in Network Connections. An unexplained adapter on a stranger's desktop
// is exactly what a helpful relative deletes, so ours say whose they are.
const (
	BridgeName = "Briard bridge"
	TapName    = "Briard guest link"
)

// checksumOffload is the setting the bridge needs off on the member: bridge.sys emits IPv4 frames
// with a zero header checksum when the member offloads it, and a Linux receiver drops them.
const checksumOffload = "*IPChecksumOffloadIPv4"

// BuildBridge bridges member (the household's NIC, by name) with the TAP adapter, and returns what
// it changed on member. Idempotent: our bridge already holding both is left as it is and reported
// with a zero Offload; one a build left with only one of the two carries no guest, ever, so it is
// taken down and built again. It refuses any other bridge -- Windows allows one bridge, and a bridge the user made is
// theirs.
//
// A build that fails, or that leaves a member out, is taken down again and the member's settings put
// back: the household's NIC is as it was, and a re-run starts clean.
//
// The caller owes the machine a restart before the guest's frames will cross the bridge, and
// persists the returned record before anything else can lose it.
func BuildBridge(ctx context.Context, member string) (Offload, error) {
	as := adapters()
	m, ok := byName(as, member)
	if !ok {
		return Offload{}, fmt.Errorf("no adapter named %q to bridge", member)
	}
	// An existing bridge is judged first. Ours is named for us and holds the member; one holding our
	// TAP and no NIC is ours too, from a build cut short before it was named. Any other is not ours to
	// change.
	if b, ok := anyBridge(as); ok {
		other, _, _ := Member(b.name)
		switch {
		case b.name == BridgeName && master(m.name) == b.name:
			if BridgeWhole() {
				return Offload{}, nil
			}
		case other == "" && tapBound():
		default:
			return Offload{}, fmt.Errorf("this machine already has a bridge (%q) that is not ours; Windows allows one", b.name)
		}
		if err := destroyBridge(ctx, b, m.name); err != nil {
			return Offload{}, fmt.Errorf("taking down the half-built %s: %w", b.name, err)
		}
		as = adapters()
	}
	t, ok := tapAdapter(as)
	if !ok {
		return Offload{}, tapAmbiguity(tapCandidates(as))
	}
	// Where netsh cannot create a bridge, Network Connections does, by name, only on a desktop
	// (shellverb_windows.go).
	shell := netshLacks("create")
	if shell && sessionZero() {
		return Offload{}, errors.New("this Windows has no `netsh bridge create`, and builds a bridge only for a " +
			"signed-in user: run the installer from your desktop, as an administrator")
	}
	// Our TAP named for us, before the bridge exists (so the bridge is created with its final member
	// name).
	if t.name != TapName {
		if _, err := powershell(ctx, fmt.Sprintf("Rename-NetAdapter -Name %s -NewName %s -EA Stop", psQuote(t.name), psQuote(TapName))); err != nil {
			return Offload{}, fmt.Errorf("naming the TAP adapter: %w", err)
		}
		t.name = TapName
	}
	for try := 1; ; try++ {
		waitUp(ctx, m.name)
		// Which member goes first matters, and no order holds for every NIC, so a retry takes the other.
		rec, err := buildOnce(ctx, m, t, shell, try%2 == 0)
		if err == nil {
			return rec, nil
		}
		log.Printf("bridge: try %d over %s failed: %v", try, m.name, err)
		// No bridge stood when this build began and Windows allows one, so one here now is its own.
		if b, ok := anyBridge(adapters()); ok {
			if derr := destroyBridge(ctx, b, m.name); derr != nil {
				return rec, fmt.Errorf("%w; and the bridge could not be taken down again: %v", err, derr)
			}
		}
		if perr := putBack(ctx, m.name, rec); perr != nil {
			return rec, fmt.Errorf("%w; and %v", err, perr)
		}
		// Network Connections' own failure is a dialog, and stays failed until a restart: tried once.
		if shell || try == 3 || ctx.Err() != nil {
			return rec, fmt.Errorf("%w; restart Windows, then install again", err)
		}
	}
}

// buildOnce is one build of the bridge over m and t, on a machine that has none. Network Connections
// takes the TAP first, always (shellverb_windows.go). netsh takes the NIC first unless tapFirst: with
// the TAP first, Intel's Wireless-AC 9560 is bound and never comes up under the bridge, which leaves
// the machine with no network, every time; with the NIC first, a TAP was at times left out of a
// bridge over Realtek's RTL8922AE. By GUID, the one adapter id netsh takes that no name or index
// change can make ambiguous.
func buildOnce(ctx context.Context, m, t adapter, shell, tapFirst bool) (Offload, error) {
	first, second := m, t
	if tapFirst {
		first, second = t, m
	}
	var said string // netsh's own words, which name the adapter it left out while it exits 0
	if shell {
		if err := shellVerb(ctx, "createbridge", TapName, m.name); err != nil {
			return Offload{}, fmt.Errorf("Bridge Connections: %w", err)
		}
	} else {
		out, err := exec.CommandContext(ctx, "netsh", "bridge", "create", first.guid, second.guid).CombinedOutput()
		if err != nil {
			return Offload{}, fmt.Errorf("netsh bridge create: %s", firstLine(out, err))
		}
		said = fmt.Sprintf(" (netsh: %s)", strings.Join(strings.Fields(string(out)), " "))
	}
	br, err := waitBridge(ctx, m.name)
	if err != nil {
		return Offload{}, fmt.Errorf("%w%s", err, said)
	}
	// The member's offload after it is bound, never just before: the change removes and re-adds its
	// miniport, and a bridge built meanwhile can miss a member (shellverb_windows.go).
	rec, err := offloadOff(ctx, m)
	if err != nil {
		return rec, err
	}
	if _, err := waitBridge(ctx, m.name); err != nil { // the change restarts the member
		return rec, err
	}
	// The bridge keeps the household's own MAC, so the desktop keeps its identity on the LAN (its
	// DHCP reservation, its router's view of it) through being bridged.
	if _, err := powershell(ctx, fmt.Sprintf("Set-NetAdapterAdvancedProperty -Name %s -RegistryKeyword NetworkAddress -RegistryValue '%s' -EA Stop",
		psQuote(br), m.mac)); err != nil {
		return rec, fmt.Errorf("pinning the bridge's MAC: %w", err)
	}
	if br != BridgeName {
		if _, err := powershell(ctx, fmt.Sprintf("Rename-NetAdapter -Name %s -NewName %s -EA Stop", psQuote(br), psQuote(BridgeName))); err != nil {
			return rec, fmt.Errorf("naming the bridge: %w", err)
		}
	}
	// Both members, read back: `netsh bridge create` answers success for a bridge that took one.
	for _, a := range []adapter{m, t} {
		if err := waitBound(ctx, a.guid); err != nil {
			return rec, fmt.Errorf("Windows left %s out of the bridge: %w%s", a.name, err, said)
		}
	}
	return rec, nil
}

// anyBridge is the machine's bridge, ours or not; Windows allows one.
func anyBridge(as []adapter) (adapter, bool) {
	for _, a := range as {
		if a.name != "" && !a.filter && IsBridge(a.name) {
			return a, true
		}
	}
	return adapter{}, false
}

// BridgeWhole reports whether our bridge stands with our TAP in it. A binding that cannot be read
// counts as there: only a TAP seen to be left out makes the bridge one to build again.
func BridgeWhole() bool {
	t, ok := byName(adapters(), TapName)
	if !ok || !IsBridge(BridgeName) {
		return false
	}
	in, err := bridgeBound(t.guid)
	return in || err != nil
}

// tapBound reports whether our TAP, by our name for it, is seen to be in a bridge.
func tapBound() bool {
	t, ok := byName(adapters(), TapName)
	if !ok {
		return false
	}
	in, err := bridgeBound(t.guid)
	return in && err == nil
}

// waitBound waits up to 15 s for the adapter guid names to be bound to a bridge. A binding that
// cannot be read is no failure of the build.
func waitBound(ctx context.Context, guid string) error {
	for deadline := time.Now().Add(15 * time.Second); ; time.Sleep(time.Second) {
		if in, err := bridgeBound(guid); in || err != nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if time.Now().After(deadline) {
			return errors.New("not bound to it within 15 s")
		}
	}
}

// waitUp gives dev up to 30 s to have its link: a Wi-Fi card just out of a bridge is associating.
// Best-effort, since a build over a NIC with no link is the build's to judge.
func waitUp(ctx context.Context, dev string) {
	for deadline := time.Now().Add(30 * time.Second); !up(dev) && ctx.Err() == nil && time.Now().Before(deadline); {
		time.Sleep(time.Second)
	}
}

// offloadOff records a's IPv4 checksum offload and receive segment coalescing (checksumOffload,
// rscOffloadIPv4 and its like) and turns them off, as a member needs; the record is returned
// even when turning one off fails part-way. An adapter whose driver offers none of them has
// nothing to record or turn off (measured: Realtek's RTL8922AE package has no checksum keyword):
// the property list is read whole, so a failed read stays an error and only a list without the
// keyword reads as absent.
func offloadOff(ctx context.Context, a adapter) (Offload, error) {
	rec := Offload{GUID: a.guid, Keyword: checksumOffload}
	for i, v := range []*string{&rec.Value, &rec.RSC4, &rec.RSC6, &rec.WdiRSC4, &rec.WdiRSC6} {
		val, err := readSetting(ctx, a.name, rec.settings()[i][0])
		if err != nil {
			return Offload{}, err
		}
		*v = val
	}
	if rec == (Offload{GUID: a.guid, Keyword: checksumOffload}) {
		return Offload{}, nil
	}
	for _, s := range rec.settings() {
		if kw, val := s[0], s[1]; val != "" && val != "0" {
			if err := writeSetting(ctx, a.name, kw, "0"); err != nil {
				return rec, fmt.Errorf("turning %s off on %s: %w", kw, a.name, err)
			}
		}
	}
	return rec, nil
}

// readSetting is adapter name's registry value for keyword kw: "" when its driver has no such
// setting (the property list is read whole, so a failed read is an error, never an absence).
func readSetting(ctx context.Context, name, kw string) (string, error) {
	val, err := powershell(ctx, fmt.Sprintf("@(Get-NetAdapterAdvancedProperty -Name %s -AllProperties -EA Stop | Where-Object RegistryKeyword -eq '%s').RegistryValue -join ','",
		psQuote(name), kw))
	if err != nil {
		return "", fmt.Errorf("reading %s on %s: %w", kw, name, err)
	}
	return val, nil
}

// writeSetting sets adapter name's registry value for keyword kw to val, on the list readSetting
// reads: a driver may keep a setting in the registry without offering it as an advanced property
// (Realtek's RTL8922AE and *RscIPv4), and without -AllProperties the set finds nothing to set.
func writeSetting(ctx context.Context, name, kw, val string) error {
	_, err := powershell(ctx, fmt.Sprintf("Set-NetAdapterAdvancedProperty -Name %s -AllProperties -RegistryKeyword '%s' -RegistryValue '%s' -EA Stop",
		psQuote(name), kw, val))
	return err
}

// putBack gives adapter name the values rec holds, keyword by keyword; a "" value is skipped.
func putBack(ctx context.Context, name string, rec Offload) error {
	for _, s := range rec.settings() {
		if kw, val := s[0], s[1]; val != "" {
			if err := writeSetting(ctx, name, kw, val); err != nil {
				return fmt.Errorf("putting %s back to %s on %s: %w", kw, val, name, err)
			}
		}
	}
	return nil
}

// refused holds the GUIDs of the adapters a swap could not bring up under our bridge. Each try takes
// the machine off its network for up to a minute, so one that failed is not offered again (asMember)
// while this process runs; the next start of the agent may try it once more.
var refused sync.Map

// SwapMember moves bridge onto the standalone adapter to: the physical member leaves, and to joins
// (join). The TAP keeps its membership: that is the part bound to the bridge's creation and a
// restart, and a physical member's is not (measured: a live swap carried the guest, both
// directions). It returns to's offload record; prev is the leaving member's, whose value is put back
// once it is standalone again.
//
// ⚠️ Out before in: both uplinks in the bridge at once on one LAN is a loop, so to is added only
// once the leaving member is seen gone, and not at all if it is not.
//
// ⚠️ A swap that fails is undone: to may be the one uplink the machine has, and a NIC bound to a
// bridge it never came up under is a machine with no network until it restarts. to is standalone
// again, and the member that left is back, with prev still its record.
func SwapMember(ctx context.Context, bridge, to string, prev Offload) (Offload, error) {
	as := adapters()
	b, ok := byName(as, bridge)
	if !ok || !IsBridge(bridge) {
		return Offload{}, fmt.Errorf("no bridge named %q", bridge)
	}
	// Hardware, as the selector's candidates are (DefaultRoute): the leaving member is removed
	// before the arriving one is added, so a refusal the add would give must be given here.
	t, ok := byName(as, to)
	if !ok || t.filter || IsBridge(to) || master(to) != "" || t.name == TapName || strings.HasPrefix(t.desc, tapDescription) || !isHardware(t.index) {
		return Offload{}, fmt.Errorf("%q is not a standalone physical adapter to swap into %s", to, bridge)
	}
	// ⚠️ A bridge none of whose members is up is gone, and a restart does not bring it back (measured).
	if master(TapName) != bridge {
		return Offload{}, fmt.Errorf("%s is not up under %s, which would not outlive its member; restart Windows first", TapName, bridge)
	}
	from, _, _ := Member(bridge)
	rec, err := swapOver(ctx, b, from, t, prev)
	if err == nil {
		return rec, nil
	}
	refused.Store(t.guid, true)
	time.Sleep(2 * time.Second) // a removal cut short is still Windows' to finish
	if f, ok := byName(adapters(), from); ok && master(from) != bridge {
		back, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
		defer cancel()
		if _, berr := join(back, b, f); berr != nil {
			return Offload{}, fmt.Errorf("%w; and %s could not be put back: %v", err, from, berr)
		}
	}
	return Offload{}, err
}

// swapOver is SwapMember's one try: from, when there is one, out of b, then t in.
func swapOver(ctx context.Context, b adapter, from string, t adapter, prev Offload) (Offload, error) {
	if from != "" {
		if err := bridgeRemove(ctx, from, b.guid); err != nil {
			return Offload{}, err
		}
		if err := waitMaster(ctx, from, ""); err != nil {
			return Offload{}, fmt.Errorf("%s did not leave %s, so %s was not added: %w", from, b.name, t.name, err)
		}
		if f, ok := byName(adapters(), from); ok && prev.GUID == f.guid {
			// Best-effort: the leaving member works either way; it is the bridge that needs them off.
			_ = putBack(ctx, from, prev)
		}
	}
	return join(ctx, b, t)
}

// join adds the standalone adapter a to the bridge b, whose one other member is the TAP, and returns
// a's offload record. On an error a is standalone again, with its own settings.
//
// ⚠️ Beside a TAP that is up, Intel's Wireless-AC 9560 is bound to the bridge and never comes up under
// it: neither it nor the bridge has a network until Windows restarts. It joins with the TAP switched
// off meanwhile, which is therefore the second try. Not the first: a TAP switched off can fail to come
// back under the bridge, where one left alone carries the guest on.
func join(ctx context.Context, b, a adapter) (Offload, error) {
	rec, err := joinOnce(ctx, b, a, false)
	if err != nil && ctx.Err() == nil {
		log.Printf("bridge: %v; trying again with %s off meanwhile", err, TapName)
		rec, err = joinOnce(ctx, b, a, true)
	}
	return rec, err
}

// joinOnce is one try at join, with the TAP switched off while a joins or left as it is.
//
// The bridge's MAC is re-pinned to a's first, because the bridge keeps the household's MAC
// (BuildBridge): unmoved, the member that left, standalone again, transmits the MAC the bridge still
// carries.
//
// a's offload is turned off after it has joined, never just before (buildOnce).
func joinOnce(ctx context.Context, b, a adapter, off bool) (rec Offload, err error) {
	if _, err := powershell(ctx, fmt.Sprintf("Set-NetAdapterAdvancedProperty -Name %s -RegistryKeyword NetworkAddress -RegistryValue '%s' -EA Stop",
		psQuote(b.name), a.mac)); err != nil {
		return Offload{}, fmt.Errorf("re-pinning the bridge's MAC to %s's: %w", a.name, err)
	}
	tapOn := func() {}
	if off {
		if tapOn, err = tapOff(ctx); err != nil {
			return Offload{}, err
		}
	}
	if netshLacks("add") {
		err = shellVerb(ctx, "addtobridge", a.name)
	} else {
		err = netsh(ctx, "bridge", "add", a.name, "to", b.guid)
	}
	if err == nil {
		err = waitMaster(ctx, a.name, b.name)
	}
	tapOn()
	if err == nil {
		rec, err = offloadOff(ctx, a)
	}
	if err == nil {
		err = waitMaster(ctx, a.name, b.name) // the change restarts the member
	}
	if err == nil {
		return rec, nil
	}
	err = fmt.Errorf("%s did not join %s: %w", a.name, b.name, err)
	out, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	if in, berr := bridgeBound(a.guid); in || berr != nil {
		if oerr := bridgeRemove(out, a.name, b.guid); oerr != nil {
			err = fmt.Errorf("%w; and it could not be taken out again: %v", err, oerr)
		}
	}
	if perr := putBack(out, a.name, rec); perr != nil {
		err = fmt.Errorf("%w; and %v", err, perr)
	}
	return Offload{}, err
}

var (
	cfgmgr32             = windows.NewLazySystemDLL("cfgmgr32.dll")
	procCMLocateDevNodeW = cfgmgr32.NewProc("CM_Locate_DevNodeW")
	procCMDisableDevNode = cfgmgr32.NewProc("CM_Disable_DevNode")
	procCMEnableDevNode  = cfgmgr32.NewProc("CM_Enable_DevNode")
)

// tapOff switches our TAP off and returns what switches it on again. Through the configuration
// manager and without CM_DISABLE_PERSIST, so Windows starts with it on whatever happens in between;
// `Disable-NetAdapter` would leave it off for good.
//
// A TAP that does not come back is logged and is no failure of the adapter that joined: the machine
// is on its network, and a restart brings the TAP up. Taking that adapter out again would cost the
// bridge.
func tapOff(ctx context.Context) (on func(), err error) {
	id, err := powershell(ctx, fmt.Sprintf("(Get-NetAdapter -Name %s -EA Stop).PnPDeviceID", psQuote(TapName)))
	if err != nil || id == "" {
		return nil, fmt.Errorf("finding %s's device instance: %v", TapName, err)
	}
	p, err := windows.UTF16PtrFromString(id)
	if err != nil {
		return nil, err
	}
	var node uint32
	if cr, _, _ := procCMLocateDevNodeW.Call(uintptr(unsafe.Pointer(&node)), uintptr(unsafe.Pointer(p)), 0); cr != 0 {
		return nil, fmt.Errorf("finding %s's device: CONFIGRET %d", TapName, cr)
	}
	const uiNotOK = 0x4 // CM_DISABLE_UI_NOT_OK
	if cr, _, _ := procCMDisableDevNode.Call(uintptr(node), uiNotOK); cr != 0 {
		return nil, fmt.Errorf("switching %s off: CONFIGRET %d", TapName, cr)
	}
	return func() {
		cr, _, _ := procCMEnableDevNode.Call(uintptr(node), 0)
		if err := waitMaster(context.WithoutCancel(ctx), TapName, BridgeName); err != nil {
			log.Printf("bridge: %s is not back under %s (CONFIGRET %d); the VM is on the network again once Windows restarts", TapName, BridgeName, cr)
		}
	}, nil
}

// bridgeRemove takes dev out of the bridge whose GUID is bridge.
func bridgeRemove(ctx context.Context, dev, bridge string) error {
	if netshLacks("remove") {
		if err := shellVerb(ctx, "removefrombridge", dev); err != nil {
			return fmt.Errorf("Remove from Bridge %s: %w", dev, err)
		}
		return nil
	}
	if err := netsh(ctx, "bridge", "remove", dev, "from", bridge); err != nil {
		return fmt.Errorf("netsh bridge remove %s: %w", dev, err)
	}
	return nil
}

// waitMaster waits up to 30 s for dev's bridge to read want ("" for none).
func waitMaster(ctx context.Context, dev, want string) error {
	deadline := time.Now().Add(30 * time.Second)
	for master(dev) != want {
		if time.Now().After(deadline) {
			return errors.New("not within 30 s")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
	return nil
}

// waitBridge waits for the household NIC's new master to appear, and names it. Only the NIC: until
// the restart the TAP does not appear under the bridge in the stack table at all (measured -- it is
// the same fact as the bridge not carrying it yet), so waiting for it waits out the deadline.
func waitBridge(ctx context.Context, member string) (string, error) {
	deadline := time.Now().Add(60 * time.Second)
	for {
		if br := master(member); br != "" {
			return br, nil
		}
		if time.Now().After(deadline) {
			return "", errors.New("the bridge was created, but no bridge holds the member a minute later")
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

// powershell runs one command and returns its trimmed output. The cmdlets are the only interface
// Windows offers to an adapter's advanced properties and names that also restarts the driver to
// apply them.
func powershell(ctx context.Context, cmd string) (string, error) {
	out, err := exec.CommandContext(ctx, "powershell.exe", "-NoProfile", "-NonInteractive", "-Command", cmd).CombinedOutput()
	if err != nil {
		return "", errors.New(firstLine(out, err))
	}
	return strings.TrimSpace(string(out)), nil
}

// psQuote single-quotes a PowerShell string literal, where the one escape is a doubled quote.
func psQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }

// tapDescription is how the tap-windows6 driver describes its adapters ("TAP-Windows Adapter V9",
// "... #2"), which is the one thing about a fresh one that is not up to Windows' naming.
const tapDescription = "TAP-Windows Adapter V9"

// tapAdapter is our TAP: the one already named for us, else the one tap-windows6 adapter that is
// not a bridge member. A filter layer carries its adapter's description as a prefix of its own
// ("TAP-Windows Adapter V9-WFP ..."), and is told apart by IP Helper's own flag. More than one
// candidate is ambiguous and answers nothing: another program's VPN adapter is a TAP too, and
// bridging the wrong one would put its traffic on the LAN.
func tapAdapter(as []adapter) (adapter, bool) {
	if a, ok := byName(as, TapName); ok {
		return a, true
	}
	found := tapCandidates(as)
	if len(found) != 1 {
		return adapter{}, false
	}
	return found[0], true
}

// Member names the household's NIC in bridge -- the member that is not our TAP -- with its link
// speed in bits/s and its carrier, all from one read of the adapters: the tick asks this every
// check, and each read is a full IP Helper walk. The bridge's own speed is the sum of its members
// (measured: 2 Gbps on a gigabit NIC plus the TAP), and its own status the OR, so neither is ever
// the question. ("", 0, false) when there is no such member.
func Member(bridge string) (string, uint64, bool) {
	as, rows := adapters(), stack()
	for _, a := range as {
		if a.name == "" || a.filter || a.name == TapName || masterIn(as, rows, a.name) != bridge {
			continue
		}
		return a.name, speedOf(a.index), a.up
	}
	return "", 0, false
}

// Speed is dev's link speed in bits/s, 0 when it cannot be read.
func Speed(dev string) uint64 {
	a, ok := byName(adapters(), dev)
	if !ok {
		return 0
	}
	return speedOf(a.index)
}

func speedOf(index uint32) uint64 {
	row := windows.MibIfRow2{InterfaceIndex: index}
	if windows.GetIfEntry2Ex(windows.MibIfEntryNormalWithoutStatistics, &row) != nil {
		return 0
	}
	return max(row.TransmitLinkSpeed, row.ReceiveLinkSpeed)
}

// TapInstalled reports whether a tap-windows6 adapter exists, bridged or not.
func TapInstalled() bool {
	for _, a := range adapters() {
		if a.name != "" && !a.filter && (a.name == TapName || strings.HasPrefix(a.desc, tapDescription)) {
			return true
		}
	}
	return false
}

// LinkChanges is a channel that receives when Windows reports a change to an IP interface. A
// bridge member has no IP binding, so its own carrier is never reported; the bridge's is, and its
// link speed, the sum of its members', moves on every edge of a member's carrier (measured: four
// notifications per edge, within milliseconds of the member's own state). A receive says only
// "look again"; the reader reads the member. Registered once per process and never cancelled: a
// callback made by windows.NewCallback is never freed, so one per observe loop would leak one per
// channel re-dial. Notifications that arrive while nobody reads coalesce into one.
func LinkChanges() (<-chan struct{}, error) {
	linkOnce.Do(func() {
		cb := windows.NewCallback(func(_ uintptr, _ *windows.MibIpInterfaceRow, _ uint32) uintptr {
			select {
			case linkChanged <- struct{}{}:
			default:
			}
			return 0
		})
		var h windows.Handle
		if err := windows.NotifyIpInterfaceChange(windows.AF_UNSPEC, cb, nil, false, &h); err != nil {
			linkErr = fmt.Errorf("NotifyIpInterfaceChange: %w", err)
		}
	})
	if linkErr != nil {
		return nil, linkErr
	}
	return linkChanged, nil
}

var (
	linkOnce    sync.Once
	linkChanged = make(chan struct{}, 1)
	linkErr     error
)

// destroyBridge takes the bridge b down and waits for member (the household's NIC, "" for none) to
// stand alone again.
func destroyBridge(ctx context.Context, b adapter, member string) error {
	if netshLacks("destroy") {
		// Without netsh: the bridge goes with its last member, asking nothing. The folder's
		// Delete asks first, and a service or SYSTEM task has no one to answer. Before the
		// install's restart the TAP may not be a member yet, and the household's NIC is the last. One
		// seen not to be bound is passed over: a build that failed may have bound only the other, and
		// Windows offers no "Remove from Bridge" for it.
		for _, dev := range []string{member, TapName} {
			a, ok := byName(adapters(), dev)
			if !ok || !IsBridge(b.name) {
				continue
			}
			if in, err := bridgeBound(a.guid); !in && err == nil {
				continue
			}
			if err := bridgeRemove(ctx, dev, b.guid); err != nil {
				return err
			}
			if err := waitMaster(ctx, dev, ""); err != nil {
				return fmt.Errorf("%s did not leave %s: %w", dev, b.name, err)
			}
		}
		for deadline := time.Now().Add(30 * time.Second); IsBridge(b.name); time.Sleep(time.Second) {
			if time.Now().After(deadline) {
				return fmt.Errorf("%s outlived its last member", b.name)
			}
		}
	} else if err := netsh(ctx, "bridge", "destroy", b.guid); err != nil {
		return fmt.Errorf("netsh bridge destroy: %w", err)
	}
	if member != "" {
		if err := waitMaster(ctx, member, ""); err != nil {
			return fmt.Errorf("%s did not leave %s: %w", member, b.name, err)
		}
	}
	return nil
}

// DestroyBridge undoes BuildBridge (`briard uninstall`): our bridge is destroyed, its member gets
// the values rec recorded back, and our TAP is removed. A bridge that is not ours is never
// touched, and an absent one is already destroyed. The member is found by GUID and the value set
// by registry keyword and value, because a name is the user's to change and a display string is
// localized -- and never to the driver's default: a user who had tuned the setting gets their own
// value back, not the factory one. An empty Value is a driver with no such setting, and restores
// nothing.
//
// The TAP is removed by instance, only once the bridge is gone: the driver's own `tapinstall
// remove <hwid>` removes every instance of the hardware id (measured: "2 device(s) were removed"
// when one was asked for, taking a live bridge member with it), and another program's VPN adapter
// is a TAP too. The driver package itself stays: other programs may use it, and a reinstall's TAP
// comes from it.
func DestroyBridge(ctx context.Context, rec Offload) error {
	if b, ok := byName(adapters(), BridgeName); ok && IsBridge(BridgeName) {
		member, _, _ := Member(BridgeName)
		if err := destroyBridge(ctx, b, member); err != nil {
			return err
		}
	}
	if rec.GUID != "" {
		m, ok := byGUID(adapters(), rec.GUID)
		if !ok {
			return fmt.Errorf("no adapter %s to give its settings back to (%+v)", rec.GUID, rec)
		}
		if err := putBack(ctx, m.name, rec); err != nil {
			return err
		}
	}
	if _, ok := byName(adapters(), TapName); !ok {
		return nil
	}
	id, err := powershell(ctx, fmt.Sprintf("(Get-NetAdapter -Name %s -EA Stop).PnPDeviceID", psQuote(TapName)))
	if err != nil || id == "" {
		return fmt.Errorf("finding %s's device instance: %v", TapName, err)
	}
	if out, err := exec.CommandContext(ctx, "pnputil", "/remove-device", id).CombinedOutput(); err != nil {
		return fmt.Errorf("pnputil /remove-device %s: %s", id, firstLine(out, err))
	}
	return nil
}

// tapCandidates are the tap-windows6 adapters that could be ours: not a filter layer, not a bridge
// member already.
func tapCandidates(as []adapter) []adapter {
	var found []adapter
	rows := stack()
	for _, a := range as {
		if a.name != "" && !a.filter && strings.HasPrefix(a.desc, tapDescription) && masterIn(as, rows, a.name) == "" {
			found = append(found, a)
		}
	}
	return found
}

// tapAmbiguity is the refusal when there is not exactly one candidate, with the way out: none is
// an install that did not finish its driver step; several is never guessed between, since one may
// be another program's VPN -- named, so the person can tell which.
func tapAmbiguity(found []adapter) error {
	if len(found) == 0 {
		return errors.New("no TAP adapter: the tap-windows6 driver installs ours, at install; run the installer again")
	}
	names := make([]string, len(found))
	for i, a := range found {
		names[i] = fmt.Sprintf("%q (%s)", a.name, a.desc)
	}
	return fmt.Errorf("%d TAP adapters (%s), and briard will not pick one: one may be another program's VPN. "+
		"Remove the ones nothing uses (Device Manager > Network adapters), or uninstall TAP-Windows from "+
		"Installed apps if no VPN needs it, then install again", len(found), strings.Join(names, ", "))
}
