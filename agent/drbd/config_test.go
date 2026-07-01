package drbd

import (
	"strings"
	"testing"
)

// The 2-disk + diskless-witness topology (DESIGN §2; the M0.3 harness shape).
func witnessResource() Resource {
	return Resource{
		Name:   "r0",
		Device: "/dev/drbd0",
		Peers: []Peer{
			{Name: "node1", NodeID: 0, Address: "10.0.0.1:7789", Disk: "/dev/vdb"},
			{Name: "node2", NodeID: 1, Address: "10.0.0.2:7789", Disk: "/dev/vdb"},
			{Name: "witness", NodeID: 2, Address: "10.0.0.3:7789"},
		},
	}
}

func TestResourceConfig(t *testing.T) {
	const want = `resource r0 {
	net {
		protocol C;
	}
	options {
		auto-promote no;
		quorum majority;
		on-no-quorum io-error;
		on-suspended-primary-outdated force-secondary;
	}
	on node1 {
		node-id 0;
		address 10.0.0.1:7789;
		volume 0 {
			device /dev/drbd0;
			disk /dev/vdb;
			meta-disk internal;
		}
	}
	on node2 {
		node-id 1;
		address 10.0.0.2:7789;
		volume 0 {
			device /dev/drbd0;
			disk /dev/vdb;
			meta-disk internal;
		}
	}
	on witness {
		node-id 2;
		address 10.0.0.3:7789;
		volume 0 {
			device /dev/drbd0;
			disk none;
		}
	}
	connection-mesh {
		hosts node1 node2 witness;
	}
}
`
	if got := witnessResource().Config(); got != want {
		t.Errorf("Config() mismatch:\n--- got ---\n%s\n--- want ---\n%s", got, want)
	}
}

// The witness is diskless — the sole "disk none" (single-primary is preserved by
// auto-promote no; a diskless voter never carries data). Guards the branch.
func TestResourceConfigDisklessWitness(t *testing.T) {
	got := witnessResource().Config()
	if n := strings.Count(got, "disk none;"); n != 1 {
		t.Errorf("want exactly 1 diskless volume, got %d", n)
	}
	if n := strings.Count(got, "meta-disk internal;"); n != 2 {
		t.Errorf("want 2 disk-backed volumes with meta-disk, got %d", n)
	}
}

func TestReactorConfigStartOrder(t *testing.T) {
	const want = `[[promoter]]
[promoter.resources.r0]
start = [ "briard-data.service", "podman-briard-payload.service", "briard-vip.service" ]
`
	got := ReactorConfig("r0", []string{
		"briard-data.service",
		"podman-briard-payload.service",
		"briard-vip.service",
	})
	if got != want {
		t.Errorf("ReactorConfig() mismatch:\n--- got ---\n%s\n--- want ---\n%s", got, want)
	}
}
