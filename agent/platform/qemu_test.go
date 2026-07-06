package platform

import (
	"strings"
	"testing"
)

func TestQEMUArgsFullSpec(t *testing.T) {
	got := strings.Join(qemuArgs(QEMUSpec{
		Accel:       "kvm:tcg",
		MemoryMB:    2048,
		Cores:       2,
		DiskImage:   "/var/lib/briard/guest.qcow2",
		DataDisk:    "/dev/vg/drbd0",
		ControlSock: "/run/briard/ctl.sock",
		ServiceTap:  "svc0",
		SystemTap:   "sys0",
	}), " ")
	for _, want := range []string{
		"accel=kvm:tcg",
		"-m 2048",
		"-smp 2",
		"-display none",
		"virtio-serial-pci",
		"socket,id=briardctl,path=/run/briard/ctl.sock,server=on,wait=off",
		"virtserialport,chardev=briardctl,name=briard.control",
		"file=/var/lib/briard/guest.qcow2",
		"file=/dev/vg/drbd0",
		"user,id=net0",                                    // eth0: throwaway user-net
		"tap,id=net1,ifname=svc0,script=no,downscript=no", // eth1: service NIC (VIP)
		"tap,id=net2,ifname=sys0,script=no,downscript=no", // eth2: system NIC (DRBD)
	} {
		if !strings.Contains(got, want) {
			t.Errorf("qemuArgs missing %q\ngot: %s", want, got)
		}
	}
}

// A data node's two tap NICs must enumerate in a stable order: service on net1
// (eth1, VIP), system on net2 (eth2, DRBD). net1 must precede net2 in the argv.
func TestQEMUArgsTwoNICOrder(t *testing.T) {
	got := strings.Join(qemuArgs(QEMUSpec{Accel: "tcg", ControlSock: "/s", ServiceTap: "svc0", SystemTap: "sys0"}), " ")
	i1, i2 := strings.Index(got, "ifname=svc0"), strings.Index(got, "ifname=sys0")
	if i1 < 0 || i2 < 0 {
		t.Fatalf("both taps must appear:\n%s", got)
	}
	if i1 > i2 {
		t.Errorf("service NIC (net1/eth1) must precede system NIC (net2/eth2):\n%s", got)
	}
}

// The system NIC alone still gets the throwaway net0 (so it's a tap, not net0).
func TestQEMUArgsSystemTapOnly(t *testing.T) {
	got := strings.Join(qemuArgs(QEMUSpec{Accel: "tcg", ControlSock: "/s", SystemTap: "sys0"}), " ")
	if !strings.Contains(got, "user,id=net0") || !strings.Contains(got, "tap,id=net2,ifname=sys0") {
		t.Errorf("system-tap-only spec should have net0 (user) + net2 (tap):\n%s", got)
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
