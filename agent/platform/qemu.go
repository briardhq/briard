package platform

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strconv"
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
	SerialLog   string // if set, capture the guest serial console (ttyS0) to this file; empty = discard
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
	// model, DESIGN §3. A single-node/legacy guest with only a service tap has it
	// land on eth1 (positional), which the baked default vipDev matches; a data
	// node's VIP moves to eth2, which the agent tells the guest (net.configure).
	if s.ServiceTap != "" || s.SystemTap != "" {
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

// Guest is a running guest VM.
type Guest struct {
	ControlSock string
	cmd         *exec.Cmd
}

// Launch boots the guest via QEMU and waits until it has created the control
// socket (QEMU is up). Note the socket exists before the guest OS boots, so
// readiness of the *guest agent* is established later, when a call over the
// channel first succeeds (guestagent.BringUpGuest).
func Launch(ctx context.Context, s QEMUSpec) (*Guest, error) {
	cmd := exec.CommandContext(ctx, s.Binary, qemuArgs(s)...)
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("platform: launch qemu: %w", err)
	}
	if err := waitForSocket(ctx, s.ControlSock); err != nil {
		_ = cmd.Process.Kill()
		return nil, err
	}
	return &Guest{ControlSock: s.ControlSock, cmd: cmd}, nil
}

// Stop terminates the guest VM (abrupt; the self-fence VM-destroy backstop, §2).
func (g *Guest) Stop() error {
	if g.cmd == nil || g.cmd.Process == nil {
		return nil
	}
	return g.cmd.Process.Kill()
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
