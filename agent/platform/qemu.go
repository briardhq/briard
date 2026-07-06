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
	ServiceTap  string // host tap for the guest's service NIC (-> guest eth1, the VIP); empty = no NIC
	SystemTap   string // host tap for the guest's system NIC (-> guest eth2, private DRBD subnet §3); empty = none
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
	// eth0 is a throwaway user-net so the tapped NICs enumerate predictably from
	// eth1 (the guest uses net.ifnames=0). eth1 = service NIC (the VIP, on the LAN);
	// eth2 = system NIC (the private DRBD replication subnet) -- the two-subnet
	// model, DESIGN §3. A data node has both; single-node bring-up (agent-bringup)
	// needs only the service tap. NOTE: a witness (no service NIC) would shift the
	// system NIC to eth1 -- the witness NIC ordering is settled in V1.1a(iii).
	if s.ServiceTap != "" || s.SystemTap != "" {
		args = append(args, "-netdev", "user,id=net0", "-device", "virtio-net-pci,netdev=net0")
	}
	if s.ServiceTap != "" {
		args = append(args,
			"-netdev", "tap,id=net1,ifname="+s.ServiceTap+",script=no,downscript=no",
			"-device", "virtio-net-pci,netdev=net1")
	}
	if s.SystemTap != "" {
		args = append(args,
			"-netdev", "tap,id=net2,ifname="+s.SystemTap+",script=no,downscript=no",
			"-device", "virtio-net-pci,netdev=net2")
	}
	return args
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
