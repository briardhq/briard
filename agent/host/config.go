package host

import (
	"os"
	"strconv"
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
		SystemDev:   os.Getenv("SYSTEM_DEV"),  // e.g. eth2; "" -> single-node, no DRBD NIC
		SystemCIDR:  os.Getenv("SYSTEM_CIDR"), // e.g. 10.0.0.2/24
		Resource: drbd.Resource{
			Name:   env("RESOURCE", "r0"),
			Device: env("DEVICE", "/dev/drbd0"),
			Peers: []drbd.Peer{{
				Name: node, NodeID: 0,
				Address: env("PEER_ADDR", "127.0.0.1:7789"),
				Disk:    env("DATA_DEV", "/dev/vdb"),
			}},
		},
		HealthURL:     env("HEALTH_URL", "http://192.168.1.100:8080/healthz"),
		StatusEvery:   durEnv("STATUS_EVERY", 10*time.Second),
		BringUpBudget: durEnv("BRINGUP_BUDGET", 5*time.Minute),
	}
	if role == model.RoleWitness {
		cfg.Diskless = true // witness: no metadata, no promoter (M5.2c)
	} else {
		cfg.Promoter = promoterUnits
	}
	return cfg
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
