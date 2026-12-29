package nic

import (
	"context"
	"log"
	"os"
	"strings"
	"testing"
	"time"
)

// Destructive: these bridge a real NIC and take the machine's link down while they do. They run
// only when BRIARD_TEST_BRIDGE names the NIC, on a machine built to be broken
// (lab/vanilla-windows), as an administrator: TestBuildBridge, a restart, then
// TestBridgeAfterRestart -- a Windows bridge shows its TAP as a member, and carries it, only after
// a restart. TestDestroyBridge runs alone on a machine with no bridge and a TAP adapter present,
// and leaves it with neither.

func bridgeMember(t *testing.T) string {
	member := os.Getenv("BRIARD_TEST_BRIDGE")
	if member == "" {
		t.Skip("BRIARD_TEST_BRIDGE names no NIC to bridge")
	}
	return member
}

func TestBuildBridge(t *testing.T) {
	member := bridgeMember(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	rec, err := BuildBridge(ctx, member)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("offload record: %+v", rec)
	if rec.GUID == "" || rec.Keyword != checksumOffload || rec.Value == "" {
		t.Errorf("record = %+v, want the member's GUID and its previous value", rec)
	}
	// Read back from the stack table, not from what BuildBridge said it did.
	if !IsBridge(BridgeName) {
		t.Errorf("no bridge named %q", BridgeName)
	}
	if got := master(member); got != BridgeName {
		t.Errorf("master(%q) = %q, want %q", member, got, BridgeName)
	}
	if _, ok := byName(adapters(), TapName); !ok {
		t.Errorf("the TAP was not named %q", TapName)
	}
	// Idempotent before the restart too: an installer re-run finds its own bridge.
	if again, err := BuildBridge(ctx, member); err != nil || again != (Offload{}) {
		t.Errorf("second build = %+v, %v; want the zero record and no error", again, err)
	}
}

func TestBridgeAfterRestart(t *testing.T) {
	member := bridgeMember(t)
	for _, m := range []string{member, TapName} {
		if got := master(m); got != BridgeName {
			t.Errorf("master(%q) = %q, want %q", m, got, BridgeName)
		}
	}
	// The bridge keeps the household NIC's MAC across the restart -- without the pin it takes the
	// TAP's and the desktop leases a new address.
	as := adapters()
	br, _ := byName(as, BridgeName)
	m, _ := byName(as, member)
	if br.mac == "" || br.mac != m.mac {
		t.Errorf("bridge MAC %q, member MAC %q: want the member's", br.mac, m.mac)
	}
	if again, err := BuildBridge(context.Background(), member); err != nil || again != (Offload{}) {
		t.Errorf("a build after the restart = %+v, %v; want the zero record and no error", again, err)
	}
}

// TestDestroyBridge builds the bridge, destroys it with the record the build returned, and reads
// the member's settings back from the registry: each one the build turned off must be at its
// recorded value again, the checksum offload and both receive segment coalescing values alike.
func TestDestroyBridge(t *testing.T) {
	member := bridgeMember(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	rec, err := BuildBridge(ctx, member)
	if err != nil {
		t.Fatal(err)
	}
	if rec == (Offload{}) {
		t.Skip("a bridge already exists: this test needs to build its own to know what to put back")
	}
	t.Logf("offload record: %+v", rec)
	for _, s := range rec.settings() {
		if kw, want := s[0], s[1]; want != "" {
			if got, err := readSetting(ctx, member, kw); err != nil || got != "0" {
				t.Errorf("%s on %s after the build = %q, %v; want 0", kw, member, got, err)
			}
		}
	}
	if err := DestroyBridge(ctx, rec); err != nil {
		t.Fatal(err)
	}
	if IsBridge(BridgeName) {
		t.Errorf("a bridge named %q survived DestroyBridge", BridgeName)
	}
	// The device removal is asynchronous: the adapter table lists the TAP for a moment after
	// pnputil returns (a read straight after can still show it; the next does not).
	for deadline := time.Now().Add(15 * time.Second); ; time.Sleep(time.Second) {
		_, ok := byName(adapters(), TapName)
		if !ok {
			break
		}
		if time.Now().After(deadline) {
			t.Errorf("the TAP %q survived DestroyBridge", TapName)
			break
		}
	}
	for _, s := range rec.settings() {
		if kw, want := s[0], s[1]; want != "" {
			if got, err := readSetting(ctx, member, kw); err != nil || got != want {
				t.Errorf("%s on %s after the destroy = %q, %v; want %q back", kw, member, got, err, want)
			}
		}
	}
}

// TestBuildLeavesNoHalfBridge has Windows build a bridge over a disabled TAP, which it leaves out: the
// build must fail and leave the machine as it was -- no bridge, the member alone with its settings and its
// link -- and the next one must succeed.
func TestBuildLeavesNoHalfBridge(t *testing.T) {
	member := bridgeMember(t)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	if b, ok := byName(adapters(), BridgeName); ok {
		if err := destroyBridge(ctx, b, member); err != nil {
			t.Fatal(err)
		}
	}
	waitUp(ctx, member)
	tap, ok := tapAdapter(adapters())
	if !ok {
		t.Skip("this test needs a TAP adapter")
	}
	was := map[string]string{}
	for _, kw := range []string{checksumOffload, rscOffloadIPv4, rscOffloadIPv6, wdiRSCOffloadIPv4, wdiRSCOffloadIPv6} {
		v, err := readSetting(ctx, member, kw)
		if err != nil {
			t.Fatal(err)
		}
		was[kw] = v
	}
	enable := func() {
		powershell(ctx, "Get-NetAdapter -InterfaceDescription '"+tapDescription+"*' | Enable-NetAdapter -Confirm:$false")
	}
	defer enable()
	if _, err := powershell(ctx, "Disable-NetAdapter -Name "+psQuote(tap.name)+" -Confirm:$false -EA Stop"); err != nil {
		t.Fatal(err)
	}
	var logged strings.Builder
	log.SetOutput(&logged)
	rec, err := BuildBridge(ctx, member)
	log.SetOutput(os.Stderr)
	t.Logf("record %+v, error %v\n%s", rec, err, logged.String())
	tries := 3
	if netshLacks("create") {
		tries = 1
	}
	if n := strings.Count(logged.String(), "bridge: try "); n != tries {
		t.Errorf("%d failed tries logged, want %d", n, tries)
	}
	if err == nil {
		t.Fatal("the build answered success: nothing was left out, and this proves nothing")
	}
	if b, ok := anyBridge(adapters()); ok {
		t.Errorf("a bridge %q was left behind", b.name)
	}
	if m := master(member); m != "" {
		t.Errorf("%s is still in %q", member, m)
	}
	for kw, want := range was {
		if got, err := readSetting(ctx, member, kw); err != nil || got != want {
			t.Errorf("%s = %q, %v; want %q back", kw, got, err, want)
		}
	}
	waitUp(ctx, member)
	if !up(member) {
		t.Errorf("%s has no link after the undo", member)
	}
	enable()
	if _, err := BuildBridge(ctx, member); err != nil || !BridgeWhole() {
		t.Errorf("the build run again: %v, whole %v", err, BridgeWhole())
	}
}

// TestDestroysABridgeOfTheTapAlone takes the member out of our bridge, which is what a build that
// binds the TAP and never the NIC leaves: the bridge must go all the same, and a build over it must
// end with a whole one.
func TestDestroysABridgeOfTheTapAlone(t *testing.T) {
	member := bridgeMember(t)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	if _, err := BuildBridge(ctx, member); err != nil {
		t.Fatal(err)
	}
	half := func() adapter {
		b, _ := byName(adapters(), BridgeName)
		if err := bridgeRemove(ctx, member, b.guid); err != nil {
			t.Fatal(err)
		}
		if err := waitMaster(ctx, member, ""); err != nil {
			t.Fatal(err)
		}
		if other, _, _ := Member(BridgeName); other != "" || !tapBound() {
			t.Fatal("no bridge is left holding the TAP alone: this proves nothing")
		}
		return b
	}
	b := half()
	if err := destroyBridge(ctx, b, member); err != nil {
		t.Error(err)
	}
	if b, ok := anyBridge(adapters()); ok {
		t.Errorf("a bridge %q outlived its destroy", b.name)
	}
	waitUp(ctx, member)
	if _, err := BuildBridge(ctx, member); err != nil || !BridgeWhole() {
		t.Fatalf("the build after it: %v, whole %v", err, BridgeWhole())
	}
	half()
	if _, err := BuildBridge(ctx, member); err != nil || !BridgeWhole() || master(member) != BridgeName {
		t.Errorf("the build over a bridge of the TAP alone: %v, whole %v, member in %q", err, BridgeWhole(), master(member))
	}
}

// TestRebuildsABridgeWithoutTheTap takes the TAP out of our bridge: that bridge is not whole, and a
// build over it must end with one that is.
func TestRebuildsABridgeWithoutTheTap(t *testing.T) {
	member := bridgeMember(t)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	if _, err := BuildBridge(ctx, member); err != nil {
		t.Fatal(err)
	}
	if !BridgeWhole() {
		t.Fatal("the bridge is not whole after its build")
	}
	b, _ := byName(adapters(), BridgeName)
	if err := bridgeRemove(ctx, TapName, b.guid); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(15 * time.Second); BridgeWhole(); time.Sleep(time.Second) {
		if time.Now().After(deadline) {
			t.Fatal("the bridge still reads whole with its TAP taken out: this proves nothing")
		}
	}
	if _, err := BuildBridge(ctx, member); err != nil {
		t.Fatal(err)
	}
	if !BridgeWhole() {
		t.Error("the bridge is not whole after the build over it")
	}
	if got := master(member); got != BridgeName {
		t.Errorf("master(%q) = %q, want %q", member, got, BridgeName)
	}
}

// swapTo is the standalone NIC the swap tests move our standing bridge onto. They run after the
// restart, over a bridge that carries its TAP (TestBridgeAfterRestart).
func swapTo(t *testing.T) string {
	to := os.Getenv("BRIARD_TEST_SWAP_TO")
	if to == "" {
		t.Skip("BRIARD_TEST_SWAP_TO names no NIC to swap to")
	}
	return to
}

// onlyMember fails unless our bridge holds the NIC in and the TAP, both up in the stack table, and out
// stands alone.
func onlyMember(t *testing.T, in, out string) {
	t.Helper()
	for dev, want := range map[string]string{in: BridgeName, TapName: BridgeName, out: ""} {
		if got := master(dev); got != want {
			t.Errorf("master(%q) = %q, want %q", dev, got, want)
		}
	}
	if o, ok := byName(adapters(), out); !ok {
		t.Errorf("no adapter %q", out)
	} else if bound, err := bridgeBound(o.guid); bound || err != nil {
		t.Errorf("%s is still bound to a bridge: %v, %v", out, bound, err)
	}
}

// TestSwapMember moves the bridge onto the other NIC and back, twice: a second round finds the TAP as
// the first one left it.
func TestSwapMember(t *testing.T) {
	member, to := bridgeMember(t), swapTo(t)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	onlyMember(t, member, to)
	var rec Offload
	for range 2 {
		for _, move := range [][2]string{{member, to}, {to, member}} {
			var err error
			start := time.Now()
			rec, err = SwapMember(ctx, BridgeName, move[1], rec)
			t.Logf("%s to %s in %s: record %+v, error %v", move[0], move[1], time.Since(start).Round(time.Second), rec, err)
			onlyMember(t, move[1], move[0])
			if err != nil {
				t.FailNow()
			}
		}
	}
}

// TestFailedSwapIsUndone stops a swap once the member has left, at three moments from there on: the
// member must be back, the other NIC alone, the TAP on, and the other NIC not offered as a swap again.
func TestFailedSwapIsUndone(t *testing.T) {
	member, to := bridgeMember(t), swapTo(t)
	onlyMember(t, member, to)
	if dev, in := asMember(to); dev != BridgeName || in != to {
		t.Fatalf("asMember(%q) = %q, %q before the swap", to, dev, in)
	}
	stopped := 0
	for _, after := range []time.Duration{0, 3 * time.Second, 6 * time.Second} {
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
		go func() {
			for other := member; other != "" && ctx.Err() == nil; time.Sleep(50 * time.Millisecond) {
				other, _, _ = Member(BridgeName)
			}
			time.Sleep(after)
			cancel()
		}()
		rec, err := SwapMember(ctx, BridgeName, to, Offload{})
		cancel()
		t.Logf("stopped %s after the member left: record %+v, error %v", after, rec, err)
		if err == nil { // done before it was stopped: back by hand, and no evidence
			if _, err := SwapMember(context.Background(), BridgeName, member, rec); err != nil {
				t.Fatal(err)
			}
			continue
		}
		stopped++
		onlyMember(t, member, to)
		if dev, in := asMember(to); dev != BridgeName || in != "" {
			t.Errorf("asMember(%q) = %q, %q after the failed swap; want the bridge as it stands", to, dev, in)
		}
	}
	if stopped == 0 {
		t.Fatal("no swap was stopped: this proves nothing")
	}
}

// TestSettingOnlyInTheRegistry: a setting the driver keeps in the registry and does not offer as an
// advanced property is read and written alike. The keyword is this test's own, planted in the
// adapter's key.
func TestSettingOnlyInTheRegistry(t *testing.T) {
	member := bridgeMember(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	const kw = "*BriardTest"
	m, ok := byName(adapters(), member)
	if !ok {
		t.Fatalf("no adapter %q", member)
	}
	key := `$k = Get-ChildItem 'HKLM:\SYSTEM\CurrentControlSet\Control\Class\{4d36e972-e325-11ce-bfc1-08002be10318}' -EA SilentlyContinue | ` +
		`Where-Object { $_.GetValue('NetCfgInstanceId') -eq '` + m.guid + `' }; `
	if _, err := powershell(ctx, key+`New-ItemProperty -LiteralPath $k.PSPath -Name '`+kw+`' -Value '1' -PropertyType String -Force -EA Stop | Out-Null`); err != nil {
		t.Fatal(err)
	}
	defer powershell(ctx, key+`Remove-ItemProperty -LiteralPath $k.PSPath -Name '`+kw+`'`)
	if shown, err := powershell(ctx, "@(Get-NetAdapterAdvancedProperty -Name "+psQuote(member)+" | Where-Object RegistryKeyword -eq '"+kw+"').Count"); err != nil || shown != "0" {
		t.Fatalf("the planted keyword shows as an advanced property (%q, %v): this proves nothing", shown, err)
	}
	for _, want := range []string{"0", "1"} {
		if err := writeSetting(ctx, member, kw, want); err != nil {
			t.Fatalf("writing %s: %v", want, err)
		}
		if got, err := readSetting(ctx, member, kw); err != nil || got != want {
			t.Errorf("read %q, %v after writing %s", got, err, want)
		}
	}
}

// TestNetshBridgeCommands reads the two command lists Windows prints for `netsh bridge ?` -- 10
// 22H2's, which can make no bridge, and 11 24H2's -- and an output that is not a list at all,
// which must leave netsh the way.
func TestNetshBridgeCommands(t *testing.T) {
	const win10 = `
The following commands are available:

Commands in this context:
?              - Displays a list of commands.
dump           - Displays a configuration script.
help           - Displays a list of commands.
install        - Installs the component corresponding to the current context.
set            - Sets configuration information.
show           - Displays information.
uninstall      - Removes the component corresponding to the current context.

To view help for a command, type the command, followed by a space, and then
 type ?.
`
	const win11 = `
The following commands are available:

Commands in this context:
?              - Displays a list of commands.
add            - Add a network adapter onto an existing bridge.
create         - Create a bridge with two user-provided network adapters.
destroy        - Remove ALL bridged network adapters from the existing bridge and destroy that bridge.
dump           - Displays a configuration script.
help           - Displays a list of commands.
list           - Display all available created bridges.
remove         - Remove network adapter(s) from a bridge, and destroy the bridge when all network adapters are removed.
set            - Sets configuration information.
show           - Displays information.
`
	for _, tc := range []struct {
		name, out string
		lacks     bool
	}{
		{"windows 10", win10, true},
		{"windows 11", win11, false},
		{"no list", "The following command was not found: bridge ?.\n", false},
		{"nothing", "", false},
	} {
		cmds := netshBridgeCommands(tc.out)
		for _, cmd := range []string{"create", "add", "remove", "destroy"} {
			if got := lacks(cmds, cmd); got != tc.lacks {
				t.Errorf("%s: lacks(%q) = %v, want %v", tc.name, cmd, got, tc.lacks)
			}
		}
	}
}
