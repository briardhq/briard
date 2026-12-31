package platform

import (
	"context"
	"errors"
	"os/exec"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func TestQEMUArgsFullSpec(t *testing.T) {
	got := strings.Join(qemuArgs(QEMUSpec{
		Accel:         "kvm:tcg",
		MemoryMB:      2048,
		Cores:         2,
		DiskImage:     "/var/lib/briard/guest.qcow2",
		DataDisk:      "/dev/vg/drbd0",
		ControlSock:   "/run/briard/ctl.sock",
		AdminPortSock: "/run/briard/admin-port.sock",
		ServiceTap:    "svc0",
		ServiceMAC:    "52:54:00:aa:bb:cc",
		SystemTap:     "sys0",
		SystemMAC:     "52:54:00:11:22:33",
		WitnessTap:    "wit0",
		WitnessMAC:    "52:54:00:de:ad:be",
	}), " ")
	for _, want := range []string{
		"-nodefaults",
		"-no-user-config", // no host qemu.conf reaches the guest
		"-machine accel=kvm:tcg,hpet=off,vmport=off ",                 // the HPET's 1 kHz tick is an idle qemu's main cost
		"-global PIIX4_PM.disable_s3=1 -global PIIX4_PM.disable_s4=1", // a suspended guest is a hung one
		"virtio-net-pci,romfile=,netdev=net0",                         // eth0 too boots no network ROM
		"-m 2048",
		"-smp 2",
		"-display none",
		"virtio-serial-pci",
		"socket,id=briardctl,path=/run/briard/ctl.sock,server=on,wait=off",
		"virtserialport,chardev=briardctl,name=briard.control",
		"socket,id=briardadmin,path=/run/briard/admin-port.sock,server=on,wait=off",
		"virtserialport,chardev=briardadmin,name=briard.admin",
		"file=/var/lib/briard/guest.qcow2",
		"file=/dev/vg/drbd0",
		"user,id=net0",                                              // eth0: SLIRP user-net, the WAN path
		"tap,id=net1,ifname=sys0,script=no,downscript=no",           // eth1: system NIC (DRBD)
		"virtio-net-pci,romfile=,netdev=net1,mac=52:54:00:11:22:33", // its unique MAC
		"tap,id=net2,ifname=svc0,script=no,downscript=no",           // eth2: service NIC (VIP)
		"virtio-net-pci,romfile=,netdev=net2,mac=52:54:00:aa:bb:cc", // its unique MAC
		"tap,id=net3,ifname=wit0,script=no,downscript=no",           // eth3: witness NIC (guest<->host)
		"virtio-net-pci,romfile=,netdev=net3,mac=52:54:00:de:ad:be", // its unique MAC
	} {
		if !strings.Contains(got, want) {
			t.Errorf("qemuArgs missing %q\ngot: %s", want, got)
		}
	}
}

// A data node's two tap NICs must enumerate in a stable order: system on net1
// (eth1, DRBD), service on net2 (eth2, VIP). net1 must precede net2 in the argv,
// so the DRBD NIC is eth1 everywhere (incl. a witness, which has only that NIC).
func TestQEMUArgsTwoNICOrder(t *testing.T) {
	got := strings.Join(qemuArgs(QEMUSpec{Accel: "tcg", ControlSock: "/s", ServiceTap: "svc0", SystemTap: "sys0"}), " ")
	iSys, iSvc := strings.Index(got, "ifname=sys0"), strings.Index(got, "ifname=svc0")
	if iSys < 0 || iSvc < 0 {
		t.Fatalf("both taps must appear:\n%s", got)
	}
	if iSys > iSvc {
		t.Errorf("system NIC (net1/eth1, DRBD) must precede service NIC (net2/eth2, VIP):\n%s", got)
	}
}

// The witness NIC must enumerate last: system NIC (net1/eth1) < service NIC (net2/eth2) <
// witness NIC (net3/eth3), so eth3 is the private guest<->host link on a uniform
// managed guest. Ordering is by -device position (net.ifnames=0).
func TestQEMUArgsWitnessNICOrder(t *testing.T) {
	got := strings.Join(qemuArgs(QEMUSpec{
		Accel: "tcg", ControlSock: "/s", SystemTap: "sys0", ServiceTap: "svc0", WitnessTap: "wit0",
	}), " ")
	iSys, iSvc, iWit := strings.Index(got, "ifname=sys0"), strings.Index(got, "ifname=svc0"), strings.Index(got, "ifname=wit0")
	if iSys < 0 || iSvc < 0 || iWit < 0 {
		t.Fatalf("all three taps must appear:\n%s", got)
	}
	if !(iSys < iSvc && iSvc < iWit) {
		t.Errorf("NIC order must be system(eth1) < service(eth2) < witness(eth3):\n%s", got)
	}
}

// The system NIC alone (a witness) still gets net0 (SLIRP, the WAN path), and its DRBD tap
// is net1 -> eth1 (no service NIC to precede it, so no placeholder is needed).
func TestQEMUArgsSystemTapOnly(t *testing.T) {
	got := strings.Join(qemuArgs(QEMUSpec{Accel: "tcg", ControlSock: "/s", SystemTap: "sys0"}), " ")
	if !strings.Contains(got, "user,id=net0") || !strings.Contains(got, "tap,id=net1,ifname=sys0") {
		t.Errorf("system-tap-only spec should have net0 (user) + net1 (tap):\n%s", got)
	}
}

// NetMacvtap renders the service + system NICs as fd-attached macvtaps: qemu
// gets `-netdev tap,fd=N` (no ifname=), with the deterministic fd map system NIC 3,
// service NIC 4. MACs still render (pinned onto the macvtap by the launch wrapper).
func TestQEMUArgsMacvtap(t *testing.T) {
	got := strings.Join(qemuArgs(QEMUSpec{
		Accel: "tcg", ControlSock: "/s", NetMode: NetMacvtap,
		SystemTap: "briard-sys", SystemMAC: "52:54:00:11:22:33",
		ServiceTap: "briard-svc", ServiceMAC: "52:54:00:aa:bb:cc",
	}), " ")
	for _, want := range []string{
		"tap,id=net1,fd=3", // system NIC on fd 3
		"virtio-net-pci,romfile=,netdev=net1,mac=52:54:00:11:22:33", // MAC still pinned
		"tap,id=net2,fd=4", // service NIC on fd 4
		"virtio-net-pci,romfile=,netdev=net2,mac=52:54:00:aa:bb:cc",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("macvtap qemuArgs missing %q\ngot: %s", want, got)
		}
	}
	// Macvtap mode must not open the service/system taps by name.
	if strings.Contains(got, "ifname=") {
		t.Errorf("macvtap mode must not use ifname=:\n%s", got)
	}
}

// Even under NetMacvtap, the witness NIC stays a plain tap (ifname=), never fd=: it
// is the private guest<->host link and macvtap would isolate it.
func TestQEMUArgsMacvtapWitnessStaysTap(t *testing.T) {
	got := strings.Join(qemuArgs(QEMUSpec{
		Accel: "tcg", ControlSock: "/s", NetMode: NetMacvtap,
		SystemTap: "briard-sys", ServiceTap: "briard-svc", WitnessTap: "wit0",
	}), " ")
	if !strings.Contains(got, "tap,id=net3,ifname=wit0,script=no,downscript=no") {
		t.Errorf("witness NIC must stay a plain ifname= tap under macvtap:\n%s", got)
	}
	// The service/system NICs are fd-attached; only the witness uses ifname=.
	if strings.Count(got, "ifname=") != 1 {
		t.Errorf("exactly one ifname= (the witness) expected under macvtap:\n%s", got)
	}
}

// Default (empty NetMode == NetBridge) is unchanged: taps opened by ifname=, no fd=.
func TestQEMUArgsBridgeDefault(t *testing.T) {
	got := strings.Join(qemuArgs(QEMUSpec{
		Accel: "tcg", ControlSock: "/s", SystemTap: "sys0", ServiceTap: "svc0",
	}), " ")
	if strings.Contains(got, "fd=") {
		t.Errorf("default (bridge) mode must not use fd=:\n%s", got)
	}
	if !strings.Contains(got, "ifname=sys0") || !strings.Contains(got, "ifname=svc0") {
		t.Errorf("default (bridge) mode must open taps by name:\n%s", got)
	}
}

// LaunchExec in the default (bridge) mode runs qemu directly: the argv is the binary
// followed by qemuArgs, with no wrapper.
func TestLaunchExecBridge(t *testing.T) {
	got := launchExec(QEMUSpec{Binary: "qemu-system-x86_64", Accel: "tcg", ControlSock: "/s", SystemTap: "sys0"})
	if got[0] != "qemu-system-x86_64" {
		t.Errorf("bridge mode must exec qemu directly, got %q", got[0])
	}
	for _, a := range got {
		if a == "--" {
			t.Errorf("bridge mode must not use the wrapper sentinel:\n%v", got)
		}
	}
}

// LaunchExec in macvtap mode runs the fd-passing wrapper: the wrapper binary, then a
// `<dev> <mac> <fd>` triple per macvtap NIC (system NIC fd 3, service NIC fd 4), then `--`, then
// qemu. The MAC is a plain argv word (its colons need no escaping). The witness NIC never
// appears in the triples (it is a plain tap qemu opens by name).
func TestLaunchExecMacvtap(t *testing.T) {
	got := launchExec(QEMUSpec{
		Binary: "qemu-system-x86_64", Accel: "tcg", ControlSock: "/s",
		NetMode: NetMacvtap, NetWrapBin: "/opt/briard/bin/briard-net-wrap",
		SystemTap: "briard-sys", SystemMAC: "52:54:00:11:22:33",
		ServiceTap: "briard-svc", ServiceMAC: "52:54:00:aa:bb:cc",
		WitnessTap: "briard-wit", WitnessMAC: "52:54:00:de:ad:be",
	})
	sep := -1
	for i, a := range got {
		if a == "--" {
			sep = i
			break
		}
	}
	if sep < 0 {
		t.Fatalf("macvtap launchExec must contain a `--` sentinel:\n%v", got)
	}
	head, qemu := got[:sep], got[sep+1:]
	wantHead := []string{
		"/opt/briard/bin/briard-net-wrap",
		"briard-sys", "52:54:00:11:22:33", "3", // system NIC -> fd 3
		"briard-svc", "52:54:00:aa:bb:cc", "4", // service NIC -> fd 4
	}
	if strings.Join(head, " ") != strings.Join(wantHead, " ") {
		t.Errorf("wrapper head mismatch:\n got %v\nwant %v", head, wantHead)
	}
	if qemu[0] != "qemu-system-x86_64" {
		t.Errorf("wrapper must exec qemu after `--`, got %q", qemu[0])
	}
	// The witness MAC must not appear as a triple word (it is not a macvtap).
	if strings.Contains(strings.Join(head, " "), "briard-wit") {
		t.Errorf("witness NIC must not be in the macvtap triples:\n%v", head)
	}
}

// NetIpvtap is macvtap's launch with two differences, both forced by the children: they live in
// nic.HoldNS, so a triple names `<ns>/<dev>`; and their MAC is the parent's and cannot be pinned,
// so a triple's MAC is empty while qemu's mac= still carries the parent's MAC to the guest.
func TestLaunchExecIpvtap(t *testing.T) {
	const parent = "52:54:00:77:77:77"
	s := QEMUSpec{
		Binary: "qemu-system-x86_64", Accel: "tcg", ControlSock: "/s",
		NetMode: NetIpvtap, NetWrapBin: "/opt/briard/bin/briard-net-wrap",
		SystemTap: "briard-sys", SystemMAC: parent,
		ServiceTap: "briard-svc", ServiceMAC: parent,
		WitnessTap: "briard-wit", WitnessMAC: "52:54:00:de:ad:be",
	}
	got := launchExec(s)
	wantHead := []string{
		"/opt/briard/bin/briard-net-wrap",
		"briard-hold/briard-sys", "", "3",
		"briard-hold/briard-svc", "", "4",
		"--",
	}
	if len(got) < len(wantHead) || !slices.Equal(got[:len(wantHead)], wantHead) {
		t.Errorf("wrapper head mismatch:\n got %q\nwant %q", got[:min(len(got), len(wantHead))], wantHead)
	}
	args := strings.Join(qemuArgs(s), " ")
	for _, want := range []string{
		"tap,id=net1,fd=3", "virtio-net-pci,romfile=,netdev=net1,mac=" + parent,
		"tap,id=net2,fd=4", "virtio-net-pci,romfile=,netdev=net2,mac=" + parent,
		"tap,id=net3,ifname=briard-wit,script=no,downscript=no", // the private link is a plain tap
	} {
		if !strings.Contains(args, want) {
			t.Errorf("ipvtap qemuArgs missing %q\ngot: %s", want, args)
		}
	}
}

// The monitor is opt-in per launch: a guest that never needs stopping or
// resetting should carry no total-control socket at all, so empty renders nothing.
func TestQEMUArgsQMPSocket(t *testing.T) {
	off := strings.Join(qemuArgs(QEMUSpec{Accel: "tcg", ControlSock: "/s"}), " ")
	if strings.Contains(off, "-qmp") {
		t.Errorf("no QMPSock must mean no monitor at all:\n%s", off)
	}
	on := strings.Join(qemuArgs(QEMUSpec{Accel: "tcg", ControlSock: "/s", QMPSock: "/run/briard/qmp.sock"}), " ")
	// Wait=off: the guest must never block on a supervisor being attached.
	if !strings.Contains(on, "-qmp unix:/run/briard/qmp.sock,server=on,wait=off") {
		t.Errorf("QMPSock should render a server socket that does not wait:\n%s", on)
	}
}

// QMP addresses block devices by id, so the root drive must carry one -- and it is READ-ONLY:
// the guest writes only to its state disk, so a write to the image is a fault to surface in
// the guest, never bytes landing in a file the host did not size.
func TestQEMUArgsRootDriveID(t *testing.T) {
	got := strings.Join(qemuArgs(QEMUSpec{Accel: "tcg", ControlSock: "/s", DiskImage: "/var/lib/briard/guest.qcow2"}), " ")
	if !strings.Contains(got, "file=/var/lib/briard/guest.qcow2,if=none,format=qcow2,cache="+diskCache+",readonly=on,id="+RootDriveID) || !strings.Contains(got, "virtio-blk-pci,drive="+RootDriveID+",iothread="+IOThreadID+",bootindex=0") {
		t.Errorf("root drive missing id=%s:\n%s", RootDriveID, got)
	}
}

// DataDir renders `-L <dir>` (the bundle's firmware path); empty omits it so a
// distro/Nix qemu keeps its compiled-in default.
func TestQEMUArgsDataDir(t *testing.T) {
	with := strings.Join(qemuArgs(QEMUSpec{Accel: "tcg", ControlSock: "/s", DataDir: "/opt/briard/qemu/share/qemu"}), " ")
	if !strings.Contains(with, "-L /opt/briard/qemu/share/qemu") {
		t.Errorf("DataDir should render -L:\n%s", with)
	}
	without := strings.Join(qemuArgs(QEMUSpec{Accel: "tcg", ControlSock: "/s"}), " ")
	if strings.Contains(without, "-L ") {
		t.Errorf("empty DataDir should omit -L:\n%s", without)
	}
}

// CPUModel renders `-cpu <model>`; empty omits it so qemu keeps its own default. The model the
// agent passes is `max` (agent/host/config.go), never a bare `host`: `host` requires KVM, Accel is
// a kvm:tcg fallback list, and a host that lands on tcg would then not boot at all. This test
// checks the rendering only.
func TestQEMUArgsCPUModel(t *testing.T) {
	with := strings.Join(qemuArgs(QEMUSpec{Accel: "kvm:tcg", ControlSock: "/s", CPUModel: "max"}), " ")
	if !strings.Contains(with, "-cpu max") {
		t.Errorf("CPUModel should render -cpu:\n%s", with)
	}
	without := strings.Join(qemuArgs(QEMUSpec{Accel: "tcg", ControlSock: "/s"}), " ")
	if strings.Contains(without, "-cpu") {
		t.Errorf("empty CPUModel should omit -cpu:\n%s", without)
	}
}

// Without disks/bridge, no -drive/-netdev appear, but the control channel and
// headless flags always do.
func TestQEMUArgsMinimal(t *testing.T) {
	got := strings.Join(qemuArgs(QEMUSpec{Accel: "tcg", MemoryMB: 512, Cores: 1, ControlSock: "/s"}), " ")
	if strings.Contains(got, "-drive") || strings.Contains(got, "-netdev") {
		t.Errorf("minimal spec should have no -drive/-netdev:\n%s", got)
	}
	if !strings.Contains(got, "name=briard.control") || !strings.Contains(got, "-display none") {
		t.Errorf("minimal spec missing control channel or headless:\n%s", got)
	}
}

// The guest unit's stop contract: the half of the unit with no observable effect until the machine
// goes down, so the half that can go missing silently. Stopping the unit SIGTERMs QEMU, a power cut
// to the guest, and systemd stops every unit on a host reboot, so without an ExecStop a user
// rebooting their own host power-cuts the appliance. Three assertions, each failing differently
// in the field:
//
//   - ExecStop names this binary's --guest-shutdown mode against this guest's monitor socket; a
//     wrong socket powers down someone else's VM, or nothing, and looks identical.
//   - Both properties land before the "--" separator. After it they are extra qemu argv: the unit
//     would launch and qemu fail (it ignores nothing) or, worse, start fine and stop dirty. The
//     ordering is invisible in review.
//   - TimeoutStopSec exceeds the grace the ExecStop itself waits. The other order puts systemd's
//     SIGKILL through a shutdown still making progress: it manufactures the power cut the
//     mechanism exists to prevent.
func TestLaunchArgsCleanStopContract(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the systemd unit's ExecStop contract; on Windows the agent stops the guest itself, on preshutdown")
	}
	const sock = "/run/briard/qmp/qmp.sock"
	args := launchArgs(QEMUSpec{Accel: "tcg", ControlSock: "/s", QMPSock: sock})

	sep := -1
	var execStop, timeout string
	for i, a := range args {
		switch {
		case a == "--" && sep < 0:
			sep = i
		case strings.HasPrefix(a, "ExecStop="):
			execStop = a
			if sep >= 0 {
				t.Errorf("ExecStop at %d is AFTER the -- at %d; it would be qemu argv, not a unit property", i, sep)
			}
		case strings.HasPrefix(a, "TimeoutStopSec="):
			timeout = a
			if sep >= 0 {
				t.Errorf("TimeoutStopSec at %d is AFTER the -- at %d", i, sep)
			}
		}
	}
	if sep < 0 {
		t.Fatalf("no -- separator in the systemd-run args: %v", args)
	}
	if !strings.HasSuffix(execStop, " --guest-shutdown="+sock) {
		t.Errorf("ExecStop = %q, want it to end with --guest-shutdown=%s", execStop, sock)
	}
	if !strings.HasPrefix(execStop, "ExecStop=/") {
		t.Errorf("ExecStop = %q, want an absolute binary path (systemd requires one)", execStop)
	}
	if want := "TimeoutStopSec=75"; timeout != want {
		t.Errorf("TimeoutStopSec = %q, want %q", timeout, want)
	}
	if guestStopTimeout <= GuestShutdownGrace {
		t.Errorf("TimeoutStopSec (%s) must exceed the ExecStop's own grace (%s), or systemd kills mid-shutdown",
			guestStopTimeout, GuestShutdownGrace)
	}
}

// No monitor socket, no promise. A unit that advertises a clean stop it has no way to perform
// would burn the whole TimeoutStopSec on every stop and then kill QEMU anyway.
func TestLaunchArgsNoMonitorNoStopContract(t *testing.T) {
	args := strings.Join(launchArgs(QEMUSpec{Accel: "tcg", ControlSock: "/s"}), " ")
	if strings.Contains(args, "ExecStop") || strings.Contains(args, "TimeoutStopSec") {
		t.Errorf("a monitor-less guest should carry no stop contract:\n%s", args)
	}
}

// The guest's qemu waits in epoll, not io_uring, whose wait the kernel counts as I/O wait. Only the
// three io_uring calls are refused, and with ENOSYS (qemu's fallback reads any failure; the
// default action would kill qemu instead).
func TestLaunchArgsNoIOUring(t *testing.T) {
	args := launchArgs(QEMUSpec{Accel: "tcg", ControlSock: "/s"})
	for _, want := range []string{
		"SystemCallFilter=~io_uring_setup io_uring_enter io_uring_register",
		"SystemCallErrorNumber=ENOSYS",
	} {
		if i := slices.Index(args, want); i < 1 || args[i-1] != "-p" {
			t.Errorf("guest unit missing -p %q:\n%v", want, args)
		}
	}
}

// TestUnitAtRest pins the reading the stop path turns on: "deactivating" is a unit that is
// still running its ExecStop, and calling it stopped lets a Launch collide with the
// guest it had just asked to go away. The at-rest set is deliberately small -- anything not
// named here keeps the caller waiting.
func TestUnitAtRest(t *testing.T) {
	for _, tc := range []struct {
		state string
		want  bool
	}{
		{"inactive", true}, // stopped, or never existed -- systemctl says the same for both
		{"failed", true},   // dead, and the unit stays only as a corpse --collect will reap
		{"deactivating", false},
		{"active", false},
		{"activating", false},
		{"reloading", false},
		{"refreshing", false}, // a state this code does not know: wait, do not assume
		{"", false},
	} {
		if got := unitAtRest(tc.state, nil); got != tc.want {
			t.Errorf("unitAtRest(%q) = %v, want %v", tc.state, got, tc.want)
		}
	}
	// A systemctl that failed is not an answer about the unit. Reading its empty output as
	// "inactive" would declare a running guest gone on any transient hiccup.
	if unitAtRest("inactive", errors.New("systemctl: exit status 1")) {
		t.Error("unitAtRest reported at-rest despite a systemctl error")
	}
}

// A unit name is free only once systemctl has forgotten the unit: systemd-run refuses a name
// that is still loaded, and a unit stays loaded through its whole stop and past it, until the
// corpse is collected. Reading "not running" as "free" spends the relaunch attempts within a
// second on a guest that is still stopping.
func TestUnitLoaded(t *testing.T) {
	for _, tc := range []struct {
		state string
		want  bool
	}{
		{"not-found", false}, // systemd has forgotten it -- the only free answer
		{"loaded", true},     // running, stopping, or a corpse: all still hold the name
		{"masked", true},
		{"error", true},
		{"bad-setting", true}, // a reading this code does not know: taken, so the caller waits
		{"", true},
	} {
		if got := unitLoaded(tc.state, nil); got != tc.want {
			t.Errorf("unitLoaded(%q) = %v, want %v", tc.state, got, tc.want)
		}
	}
	// A systemctl that failed is not an answer about the unit. Reading its empty output as
	// "not-found" would launch straight into a name that is still taken -- the failure this
	// wait exists to prevent, reached by trusting a broken systemctl.
	if !unitLoaded("not-found", errors.New("systemctl: exit status 1")) {
		t.Error("unitLoaded reported a free name despite a systemctl error")
	}
}

// The wait is bounded and says what it saw. A unit that never comes free must not hang the
// bring-up budget it is spending, and the two ways to reach the deadline -- a stop that never
// finished, a corpse nobody reaped -- must be told apart in the message.
func TestWaitUnitFreeGivesUpAndNamesTheState(t *testing.T) {
	err := waitUnitFree(context.Background(), "briard-test-nonexistent-unit.service", 0)
	if err == nil {
		t.Skip("systemctl reports this unit as not-found here, so there is nothing to wait for")
	}
	if !strings.Contains(err.Error(), "still loaded") || !strings.Contains(err.Error(), "LoadState") {
		t.Errorf("err = %v, want it to name the unit's LoadState", err)
	}
}

// insideUnit must be able to say yes, or the guard it feeds is decoration, and that guard is the
// only thing between a stop job asking for its own unit's name and a wait that cannot end. The
// positive case borrows a real invocation already running on this machine: a made-up id would
// prove only that two strings compare equal. No systemd, or no running systemd service to borrow
// from, is a skip, the honest answer for a machine that cannot host the question.
func TestInsideUnitRecognisesItsOwnInvocation(t *testing.T) {
	unit, id := borrowedInvocation(t)

	t.Setenv("INVOCATION_ID", id)
	if !insideUnit(unit) {
		t.Errorf("insideUnit(%s) = false while holding that unit's own INVOCATION_ID %s", unit, id)
	}
	// The same environment must not claim membership of a different unit: a guard that answers
	// yes to everything would refuse every legitimate wait, which is the expensive direction.
	if insideUnit("briard-test-nonexistent-unit.service") {
		t.Error("insideUnit claimed membership of a unit that does not exist")
	}
	// And a process systemd did not start is inside nothing.
	t.Setenv("INVOCATION_ID", "")
	if insideUnit(unit) {
		t.Errorf("insideUnit(%s) = true with no INVOCATION_ID in the environment", unit)
	}
}

// borrowedInvocation returns a running unit and its current InvocationID, skipping if this
// machine has no systemd to ask or no running systemd service to ask about.
func borrowedInvocation(t *testing.T) (unit, id string) {
	t.Helper()
	out, err := exec.Command("systemctl", "list-units", "--type=service", "--state=running",
		"--no-legend", "--plain").Output()
	if err != nil {
		t.Skipf("no systemctl to ask here: %v", err)
	}
	for _, line := range strings.Split(string(out), "\n") {
		name, _, ok := strings.Cut(strings.TrimSpace(line), " ")
		if !ok || name == "" {
			continue
		}
		raw, err := exec.Command("systemctl", "show", "-p", "InvocationID", "--value", name).Output()
		if err != nil {
			continue
		}
		if got := strings.TrimSpace(string(raw)); got != "" {
			return name, got
		}
	}
	t.Skip("no running systemd service with an InvocationID to borrow")
	return "", ""
}

// The state disk is attached by serial -- the guest mounts /dev/disk/by-id/virtio-
// briard-state, never a bus position -- and the machine UUID rides -uuid; neither appears when
// unset.
func TestQemuArgsStateDiskAndMachineUUID(t *testing.T) {
	base := QEMUSpec{Accel: "tcg", ControlSock: "/s"}
	without := strings.Join(qemuArgs(base), " ")
	for _, absent := range []string{"briard-state", "-uuid"} {
		if strings.Contains(without, absent) {
			t.Errorf("%q rendered with no state disk / uuid: %s", absent, without)
		}
	}
	base.StateDisk, base.MachineUUID = "/var/lib/briard/state.img", "0f7c1a2b-3c4d-5e6f-8a9b-0c1d2e3f4a5b"
	with := strings.Join(qemuArgs(base), " ")
	for _, want := range []string{
		"-drive file=/var/lib/briard/state.img,if=none,format=raw,cache=" + diskCache + ",werror=report,id=briard-state",
		"-device virtio-blk-pci,drive=briard-state,iothread=briard-io,serial=briard-state",
		"-uuid 0f7c1a2b-3c4d-5e6f-8a9b-0c1d2e3f4a5b",
	} {
		if !strings.Contains(with, want) {
			t.Errorf("missing %q in %s", want, with)
		}
	}
}

// Disks are explicit devices in ascending order -- root, data, state -- with the root marked
// bootable: mixing `-drive if=virtio` with `-device` puts the state disk on a lower PCI slot than
// the root and SeaBIOS boots the blank disk. The guest's vda/vdb/vdc depend on this order.
func TestQemuArgsDisksAreOrderedExplicitDevices(t *testing.T) {
	got := strings.Join(qemuArgs(QEMUSpec{Accel: "tcg", ControlSock: "/s", DiskImage: "/r.qcow2", DataDisk: "/d.img", StateDisk: "/s.img"}), " ")
	root := strings.Index(got, "virtio-blk-pci,drive=briard-root,iothread=briard-io,bootindex=0")
	data := strings.Index(got, "virtio-blk-pci,drive=briard-data")
	state := strings.Index(got, "virtio-blk-pci,drive=briard-state,iothread=briard-io,serial=briard-state")
	if root < 0 || data < 0 || state < 0 || !(root < data && data < state) {
		t.Fatalf("disk devices missing or out of order (root %d, data %d, state %d):\n%s", root, data, state, got)
	}
	if strings.Contains(got, "if=virtio") {
		t.Errorf("a shorthand if=virtio drive survived; it would enumerate after every explicit device:\n%s", got)
	}
	// The two thick disks report a host write error to the guest rather than pausing the VM; the
	// read-only root never writes.
	for _, want := range []string{"file=/d.img,if=none,format=raw,cache=" + diskCache + ",werror=report,id=briard-data", "file=/s.img,if=none,format=raw,cache=" + diskCache + ",werror=report,id=briard-state", "-device virtio-blk-pci,drive=briard-data,iothread=briard-io", "-object iothread,id=briard-io"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q:\n%s", want, got)
		}
	}
}

// Both serial ports, always, ttyS1 second. The guest numbers its ports by -serial position: ttyS0
// is the capture `briard logs` reads, ttyS1 the debug console the guest binds an autologin getty
// to. If the first port is dropped (the risk whenever SerialLog is empty, as on a launch without a
// capture), the debug console silently becomes ttyS0 and the getty binds to the log file.
func TestQEMUArgsSerialPortsAlwaysBothInOrder(t *testing.T) {
	for _, tc := range []struct {
		name, serialLog, wantFirst string
	}{
		{"with a capture", "/var/log/briard/guest.log", "file,id=serial0,path=/var/log/briard/guest.log,append=on"},
		{"without one", "", "null,id=serial0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := strings.Join(qemuArgs(QEMUSpec{Accel: "tcg", ControlSock: "/s", SerialLog: tc.serialLog}), " ")
			if !strings.Contains(got, tc.wantFirst) {
				t.Errorf("serial0 backend missing %q\ngot: %s", tc.wantFirst, got)
			}
			iZero := strings.Index(got, "-serial chardev:serial0")
			iOne := strings.Index(got, "-serial chardev:"+DebugChardevID)
			if iZero < 0 || iOne < 0 {
				t.Fatalf("both -serial ports must appear\ngot: %s", got)
			}
			if iZero > iOne {
				t.Errorf("the capture must be ttyS0 (emitted first), the debug console ttyS1\ngot: %s", got)
			}
		})
	}
}

// The debug console ships disconnected. Nothing about a launch may create a path into the
// guest: the port is null-backed until `briard debug shell` arms it over QMP, so a socket path
// appearing on this command line would mean every node in the field was born open.
func TestQEMUArgsDebugConsoleIsNullBacked(t *testing.T) {
	got := strings.Join(qemuArgs(QEMUSpec{
		Accel: "tcg", ControlSock: "/s", QMPSock: "/run/briard/qmp/guest.sock",
	}), " ")
	if !strings.Contains(got, "-chardev null,id="+DebugChardevID) {
		t.Errorf("the debug console must launch on a null backend\ngot: %s", got)
	}
	if strings.Contains(got, "console.sock") {
		t.Errorf("a launch must never wire the debug console to a socket\ngot: %s", got)
	}
}

// Room to grow is address space and slots, one slot per step; no room renders the plain size.
func TestMemoryArg(t *testing.T) {
	for _, c := range []struct {
		mem, max int
		want     string
	}{
		{1024, 0, "1024"},
		{1024, 1024, "1024"},                                            // no room: nothing to reserve
		{1024, 3072, "1024,slots=8,maxmem=3072M"},                       // 2 GB = eight steps
		{1024, 3000, "1024,slots=8,maxmem=3000M"},                       // a partial step still needs a slot
		{1024, 1024 + 300*MemoryStepMB, "1024,slots=256,maxmem=77824M"}, // capped at QEMU's limit
	} {
		if got := memoryArg(QEMUSpec{MemoryMB: c.mem, MaxMemoryMB: c.max}); got != c.want {
			t.Errorf("memoryArg(%d, %d) = %q, want %q", c.mem, c.max, got, c.want)
		}
	}
}

// On ndis the two NICs are sockets of briard-ndis that qemu goes on connecting to, qemu runs with no
// wrapper, and the guest's node IP is a port qemu listens on: no link joins host and guest there.
func TestNdisNICsAreSocketsAndTheNodeIPIsForwarded(t *testing.T) {
	argv := launchExec(QEMUSpec{
		Binary: "qemu", NetMode: NetNdis, SystemTap: `C:\b\ndis-eth1.sock`, ServiceTap: `C:\b\ndis-eth2.sock`,
		SystemMAC: "52:54:00:00:00:01", ServiceMAC: "52:54:00:00:00:02", ForwardAddr: "10.7.0.1", ForwardPort: 7790,
	})
	if argv[0] != "qemu" {
		t.Errorf("launched through %q", argv[0])
	}
	args := strings.Join(argv, " ")
	for _, want := range []string{
		",hostfwd=tcp:10.7.0.1:7790-:7790 ",
		`-netdev stream,id=` + systemNetdev + `,server=off,addr.type=unix,addr.path=C:\b\ndis-eth1.sock,reconnect-ms=500 -device ` + nicDevice + systemNetdev + ",mac=52:54:00:00:00:01",
		`-netdev stream,id=` + serviceNetdev + `,server=off,addr.type=unix,addr.path=C:\b\ndis-eth2.sock,reconnect-ms=500 -device ` + nicDevice + serviceNetdev + ",mac=52:54:00:00:00:02",
	} {
		if !strings.Contains(args, want) {
			t.Errorf("missing %q in %s", want, args)
		}
	}
	if args := strings.Join(launchExec(QEMUSpec{Binary: "qemu", SystemTap: "tap0"}), " "); strings.Contains(args, "hostfwd") {
		t.Errorf("a substrate with a link to the guest forwards a port: %s", args)
	}
}
