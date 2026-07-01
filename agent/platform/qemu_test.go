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
		ServiceTap:  "tap0",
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
		"user,id=net0",
		"tap,id=net1,ifname=tap0,script=no,downscript=no",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("qemuArgs missing %q\ngot: %s", want, got)
		}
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
