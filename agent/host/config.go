package host

import (
	"os"
	"strconv"
	"strings"
	"time"

	"briard.io/agent/drbd"
	"briard.io/shared/model"
)

// promoterUnits is the ordered drbd-reactor promoter chain for a data node: mount
// the DRBD volume -> start the payload container -> claim the VIP (the same unit
// order the M5.3b driver drives).
var promoterUnits = []string{"briard-data.service", "podman-briard-payload.service", "briard-vip.service"}

// ConfigFromEnv builds a Config from the environment, mirroring the M5.3b driver's
// single-node contract. Multi-node peer wiring + witness topology is V1.1a; the
// cloud-enrollment config source is V1.1d.
func ConfigFromEnv() Config {
	node := env("NODE", "guest")
	role := model.Role(env("ROLE", string(model.RoleAnchor)))
	// The full connection mesh comes from PEERS (identical on every node — DRBD
	// matches self by the `on <name>` stanza to the guest hostname). With PEERS
	// unset we keep the single-node self-peer from PEER_ADDR/DATA_DEV.
	peers := parsePeers(os.Getenv("PEERS"))
	if len(peers) == 0 {
		peers = []drbd.Peer{{
			Name: node, NodeID: 0,
			Address: env("PEER_ADDR", "127.0.0.1:7789"),
			Disk:    env("DATA_DEV", "/dev/vdb"),
		}}
	}
	cfg := Config{
		QEMUBinary:  env("QEMU", "qemu-system-x86_64"),
		Accel:       env("ACCEL", "kvm:tcg"),
		MemoryMB:    atoi(os.Getenv("MEMORY_MB"), 2048),
		Cores:       atoi(os.Getenv("CORES"), 2),
		GuestDisk:   os.Getenv("GUEST_DISK"),
		DataDisk:    os.Getenv("DATA_DISK"),
		ControlSock: env("CONTROL_SOCK", "/run/briard-ctl.sock"),
		ServiceTap:  os.Getenv("SERVICE_TAP"),
		SystemTap:   os.Getenv("SYSTEM_TAP"),
		SerialLog:   os.Getenv("GUEST_SERIAL"),
		Node:        node,
		Role:        role,
		SystemDev:   os.Getenv("SYSTEM_DEV"),  // e.g. eth1 (the DRBD NIC); "" -> single-node, no DRBD NIC
		SystemCIDR:  os.Getenv("SYSTEM_CIDR"), // e.g. 10.0.0.2/24
		VIPDev:      os.Getenv("VIP_DEV"),     // e.g. eth2 on a data node; "" -> guest's baked default (eth1)
		Resource: drbd.Resource{
			Name:   env("RESOURCE", "r0"),
			Device: env("DEVICE", "/dev/drbd0"),
			Peers:  peers,
		},
		// Exactly one node seeds a fresh cluster (skip-initial-sync); the rest sync
		// from it. The first peer is that node by convention (single-node: itself).
		FreshInit: node == peers[0].Name,
		// A diskless node has no payload/VIP to probe (nor a service NIC to reach it), so
		// its health follows quorum ("" -> healthy == quorate); data nodes probe the VIP.
		HealthURL:       disklessOr(role, "", env("HEALTH_URL", "http://192.168.1.100:8080/healthz")),
		StatusEvery:     durEnv("STATUS_EVERY", 10*time.Second),
		BringUpBudget:   durEnv("BRINGUP_BUDGET", 5*time.Minute),
		ControllerURL:   os.Getenv("CONTROLLER_URL"),                                // "" -> standalone, no north-bound report
		ControllerToken: os.Getenv("CONTROLLER_TOKEN"),                              // bearer on seam calls (V2.0g); "" -> no auth
		AssignmentCache: env("ASSIGNMENT_CACHE", "/var/lib/briard/assignment.json"), // V2.0f cold-boot cache
		NotifyURL:       os.Getenv("NOTIFY_URL"),                                    // ntfy topic URL for alerts (V1.3); "" -> log-only
		TelemetryPath:   os.Getenv("TELEMETRY_PATH"),                                // out-of-band soak collector file (V2.1h); "" -> don't write
		MetricsWindow:   durEnv("METRICS_WINDOW", time.Hour),                        // cloud aggregate rollup bucket (V2.1f); soak shortens it to exercise rollover
		// Payload upgrade target (V1.2); on a diskless node the payload fields stay empty.
		// Name defaults to the guest's fixed payload unit slug (podman-briard-payload
		// .service): configuration.nix keeps the unit name payload-agnostic (dummy or
		// HA ride the identical slot), so guest.unitOf(Name) must resolve to that unit
		// or an upgrade drives a non-existent podman-<Name>.service. Image is the
		// currently-serving ref (UpgradePayload's rollback target); DataDir is the
		// service subvolume on the DRBD volume.
		Service: disklessOrSpec(role, model.ServiceSpec{
			Name:    env("SERVICE_NAME", "briard-payload"),
			Image:   env("SERVICE_IMAGE", "briard-dummy:v0"),
			DataDir: env("SERVICE_DATADIR", "/var/lib/briard/dummy"),
		}),
		ReactorSnippet:    os.Getenv("REACTOR_SNIPPET"),
		SnapshotRetention: atoi(os.Getenv("SNAPSHOT_RETENTION"), 0),
	}
	if role == model.RoleDiskless {
		cfg.Diskless = true // no metadata, no promoter (M5.2c)
	} else {
		cfg.Promoter = promoterUnits
	}
	return cfg
}

// parsePeers parses the PEERS env into the full DRBD connection mesh. It is the
// same value on every node (DRBD identifies self by matching the guest hostname to
// an `on <name>` stanza), so NodeID is the entry's position and the ordering must
// be identical fleet-wide. Each entry is "name@host[:port]/disk": host defaults to
// port 7789; disk "none" (or empty) is a diskless witness, otherwise it names the
// backing device by bare name under /dev (e.g. "vdb" -> /dev/vdb). Malformed entries
// are skipped. Returns nil for an empty value -- caller keeps the single self-peer.
func parsePeers(s string) []drbd.Peer {
	var peers []drbd.Peer
	for _, entry := range strings.Split(s, ",") {
		entry = strings.TrimSpace(entry)
		name, rest, ok := strings.Cut(entry, "@")
		if !ok || name == "" {
			continue
		}
		addr, disk, _ := strings.Cut(rest, "/")
		if !strings.Contains(addr, ":") {
			addr += ":7789"
		}
		p := drbd.Peer{Name: name, NodeID: len(peers), Address: addr}
		if disk != "" && disk != "none" {
			p.Disk = "/dev/" + disk
		}
		peers = append(peers, p)
	}
	return peers
}

// disklessOr returns w when the role is diskless, else d.
func disklessOr(role model.Role, w, d string) string {
	if role == model.RoleDiskless {
		return w
	}
	return d
}

// disklessOrSpec zeroes the payload spec on a diskless node (no payload to upgrade).
func disklessOrSpec(role model.Role, s model.ServiceSpec) model.ServiceSpec {
	if role == model.RoleDiskless {
		return model.ServiceSpec{}
	}
	return s
}

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func atoi(s string, def int) int {
	if n, err := strconv.Atoi(s); err == nil {
		return n
	}
	return def
}

func durEnv(k string, def time.Duration) time.Duration {
	if d, err := time.ParseDuration(os.Getenv(k)); err == nil {
		return d
	}
	return def
}
