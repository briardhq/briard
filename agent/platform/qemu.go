package platform

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"briard.io/agent/guestagent"
)

// QEMUSpec describes the guest VM to boot. The Linux v0 backend shells out to
// qemu-system directly (libvirt is a later backend behind this same boundary,
// DESIGN §8.1/§8.3). Accel is a QEMU accel list, e.g. "kvm:tcg" -- KVM where
// available, TCG fallback (the Windows-Home / no-nested-virt case, §8.3).
type QEMUSpec struct {
	Binary      string // qemu-system-x86_64
	Accel       string // e.g. "kvm:tcg"
	MemoryMB    int
	Cores       int
	DiskImage   string // guest OS disk; empty in kernel/initrd boots
	DataDisk    string // backing block device for the DRBD volume -> guest /dev/vdb
	ControlSock string // host end of the virtio-serial control channel (§8.7)
	ServiceTap  string // host tap for the guest's service NIC (the VIP, LAN; -> eth2 on a data node); empty = no NIC
	ServiceMAC  string // MAC for that NIC; empty = QEMU default (fine single-node, collides on a shared fleet bridge)
	SystemTap   string // host tap for the guest's system NIC (private DRBD subnet §3; -> eth1); empty = none
	SystemMAC   string // MAC for that NIC; empty = QEMU default
	WitnessTap  string // host tap for the guest's private witness NIC (guest<->host cloud-witness reach, V3.6c; -> eth3); empty = none
	WitnessMAC  string // MAC for that NIC; empty = QEMU default
	SerialLog   string // if set, capture the guest serial console (ttyS0) to this file; empty = discard
	Unit        string // transient systemd unit name for the guest; empty = GuestUnit (DESIGN §8.8)
	// DataDir is qemu's firmware/BIOS blob directory, passed as `-L`. Empty = qemu's
	// compiled-in default (correct when qemu is a distro/Nix package). The V3.6a relocatable
	// bundle sets it to <prefix>/share/qemu: that qemu's built-in datadir is a /nix/store path
	// absent on a stock host, so SeaBIOS/vgabios would not be found and the guest would not boot.
	DataDir string
}

// qemuArgs renders the QEMU argv (excluding the binary). Pure; unit-tested.
func qemuArgs(s QEMUSpec) []string {
	args := []string{
		"-machine", "accel=" + s.Accel,
		"-m", strconv.Itoa(s.MemoryMB),
		"-smp", strconv.Itoa(s.Cores),
		"-no-reboot",
		"-display", "none",
		// The host<->guest control channel (§8.7): a virtio-serial port named
		// guestagent.ControlPort, backed by a host unix socket QEMU serves.
		"-device", "virtio-serial-pci",
		"-chardev", "socket,id=briardctl,path=" + s.ControlSock + ",server=on,wait=off",
		"-device", "virtserialport,chardev=briardctl,name=" + guestagent.ControlPort,
	}
	if s.DataDir != "" {
		// Point qemu at the bundled firmware dir (V3.6a): its compiled-in datadir is a
		// /nix/store path that does not exist on a stock host, so SeaBIOS/vgabios must be
		// found here or the guest never boots.
		args = append(args, "-L", s.DataDir)
	}
	if s.SerialLog != "" {
		// Capture the guest's ttyS0 console (kernel + systemd) for debugging.
		args = append(args, "-serial", "file:"+s.SerialLog)
	}
	if s.DiskImage != "" {
		args = append(args, "-drive", "file="+s.DiskImage+",if=virtio,media=disk")
	}
	if s.DataDisk != "" {
		args = append(args, "-drive", "file="+s.DataDisk+",if=virtio,format=raw")
	}
	// eth0 is a throwaway user-net so the tapped NICs enumerate predictably (the
	// guest uses net.ifnames=0, so ethN follows -device order). The system/DRBD NIC
	// comes first -> eth1: it is present on *every* fleet node, including a witness,
	// so it earns the low index and a witness needs no placeholder. The service NIC
	// (the VIP, on the LAN) comes second -> eth2 on a data node -- the two-subnet
	// model, DESIGN §3. The witness NIC (a private guest<->host link the host's
	// witness-forwarder answers, V3.6c) comes third -> eth3: uniform on a
	// managed/pair-capable guest, idle until a pairing addresses it (no hotplug, no
	// reboot -- extends c-ii's uniform layout). eth3 assumes the uniform layout
	// (system + service present, as the pairing path always sets them). A
	// single-node/legacy guest with only a service tap has it land on eth1
	// (positional), which the baked default vipDev matches; a data node's VIP moves
	// to eth2, which the agent tells the guest (net.configure).
	if s.ServiceTap != "" || s.SystemTap != "" || s.WitnessTap != "" {
		args = append(args, "-netdev", "user,id=net0", "-device", "virtio-net-pci,netdev=net0")
	}
	if s.SystemTap != "" {
		args = append(args,
			"-netdev", "tap,id=net1,ifname="+s.SystemTap+",script=no,downscript=no",
			"-device", "virtio-net-pci,netdev=net1"+macArg(s.SystemMAC))
	}
	if s.ServiceTap != "" {
		args = append(args,
			"-netdev", "tap,id=net2,ifname="+s.ServiceTap+",script=no,downscript=no",
			"-device", "virtio-net-pci,netdev=net2"+macArg(s.ServiceMAC))
	}
	if s.WitnessTap != "" {
		args = append(args,
			"-netdev", "tap,id=net3,ifname="+s.WitnessTap+",script=no,downscript=no",
			"-device", "virtio-net-pci,netdev=net3"+macArg(s.WitnessMAC))
	}
	return args
}

// macArg renders the ",mac=" suffix for a virtio-net-pci device, or "" to let QEMU
// pick its default. A default MAC is fine for a single guest but is identical across
// guests, so a fleet on a shared bridge must set unique MACs (else the NICs collide).
func macArg(mac string) string {
	if mac == "" {
		return ""
	}
	return ",mac=" + mac
}

// GuestUnit is the transient systemd service the guest VM runs as. The guest is
// launched *by the systemd manager* (via systemd-run), so it lands in its own
// cgroup, a sibling of briard-agent.service — a `systemctl restart briard-agent`
// kills only the agent's cgroup and leaves the guest serving (DESIGN §8.8). The
// agent stays the guest's sole *policy* supervisor (`-p Restart=no`), re-adopts
// the running guest over the persisted control socket after a restart, and stops
// it only for the §2 self-fence VM-destroy backstop. (A `systemd-run --scope` was
// tried first and failed the detach test — its payload stayed in the caller's
// cgroup and died with the agent; see DESIGN §8.8.)
const GuestUnit = "briard-guest.service"

// Guest is a running guest VM, identified by its transient systemd unit.
type Guest struct {
	ControlSock string
	unit        string
}

func (s QEMUSpec) unit() string {
	if s.Unit != "" {
		return s.Unit
	}
	return GuestUnit
}

// Launch boots the guest as a transient systemd service (systemd-run) and waits
// until QEMU has created the control socket. The unit is detached from the agent's
// cgroup (DESIGN §8.8), so it outlives an agent restart. Note the socket exists
// before the guest OS boots, so readiness of the *guest agent* is established later,
// when a call over the channel first succeeds (guestagent.BringUp). ctx bounds only
// the brief systemd-run start call + the socket wait, NOT qemu's lifetime — binding
// qemu to the agent's ctx would re-couple the lifecycles.
func Launch(ctx context.Context, s QEMUSpec) (*Guest, error) {
	unit := s.unit()
	args := []string{
		"--unit=" + unit,
		"--collect", // GC a prior dead instance so re-launch doesn't hit a lingering failed unit
		"-p", "Restart=no",
		"-p", "Description=Briard guest VM (" + unit + ")",
		"--", s.Binary,
	}
	args = append(args, qemuArgs(s)...)
	if out, err := exec.CommandContext(ctx, "systemd-run", args...).CombinedOutput(); err != nil {
		return nil, fmt.Errorf("platform: systemd-run guest: %w: %s", err, out)
	}
	if err := waitForSocket(ctx, s.ControlSock); err != nil {
		_ = stopUnit(unit)
		return nil, err
	}
	return &Guest{ControlSock: s.ControlSock, unit: unit}, nil
}

// Adopt returns a handle to an already-running guest (re-adopt after an agent
// restart, DESIGN §8.8) without launching QEMU. The caller reconnects over the
// persisted control socket; the guest's bring-up is idempotent (B.22b), so
// re-driving it is a no-op on an already-converged node.
func Adopt(s QEMUSpec) *Guest {
	return &Guest{ControlSock: s.ControlSock, unit: s.unit()}
}

// Running reports whether the guest's transient service is currently active — the
// re-adopt probe. Any non-"active" state (inactive/failed/absent) reads as false,
// so the caller launches fresh.
func Running(ctx context.Context, s QEMUSpec) bool {
	out, _ := exec.CommandContext(ctx, "systemctl", "is-active", s.unit()).Output()
	return strings.TrimSpace(string(out)) == "active"
}

// Stop terminates the guest VM by stopping its transient service (the §2 self-fence
// VM-destroy backstop). It is NOT called on a normal agent shutdown — an agent
// restart must be transparent to the guest (DESIGN §8.8). No-op-safe if gone.
func (g *Guest) Stop() error {
	if g == nil || g.unit == "" {
		return nil
	}
	return stopUnit(g.unit)
}

func stopUnit(unit string) error {
	if out, err := exec.Command("systemctl", "stop", unit).CombinedOutput(); err != nil {
		return fmt.Errorf("platform: stop %s: %w: %s", unit, err, out)
	}
	return nil
}

func waitForSocket(ctx context.Context, path string) error {
	for {
		if _, err := os.Stat(path); err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("platform: control socket %s never appeared: %w", path, ctx.Err())
		case <-time.After(50 * time.Millisecond):
		}
	}
}
