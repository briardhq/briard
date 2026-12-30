package host

import (
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"briard.io/agent/drbd"
	"briard.io/agent/install"
	"briard.io/shared/chain"
	"briard.io/shared/model"
	"briard.io/shared/nodestorage"
)

// promoterUnits is the ordered drbd-reactor promoter chain for a data node, from the one
// definition both halves of the bundle read (shared/chain). The host hands it to
// drbd-reactor as the start-list; the guest agent writes the same order into every member's
// Requires=/After= and into the lone node's target. shared/chain carries why the list is what
// it is, and why nothing in it is conditional.
func promoterUnits() []string { return chain.Members() }

// buildVersion is the agent's release id, stamped at build time:
//
//	-ldflags "-X briard.io/agent/host.buildVersion=<id>"
//
// It is what a self-update converges TO (NodeStatus.AgentVersion) and the idempotency key for a
// re-offered agent-update. Empty in a plain `go build` / test binary -> self-update
// convergence is unobservable (fine: those binaries aren't the ones the cloud rolls out).
var buildVersion string

// Version is the stamped release id, for the CLI that shares this binary (`briard version`).
func Version() string { return buildVersion }

// versionBanner is the line the agent logs once at startup, so the first question on every bug
// report ("which version?") has an answer the reporter can reach. An unstamped binary says so
// rather than logging an empty string: "development build" is a fact a bug report can act on,
// whereas a blank version reads as a formatting bug and invites the reporter to omit the field
// entirely.
func versionBanner(version string) string {
	if version == "" {
		return "briard-agent starting (development build — no version stamped)"
	}
	return "briard-agent starting, version " + version
}

// The install layout, and why it is here rather than in the installer. config.env is written
// once, at install (writeConfig), so every line in it is frozen where no release can reach it. It
// therefore holds only facts about this host -- what the install laid down, who installed it, the
// operator's own overrides -- and every default lives here, in a binary the channel can fix. A
// node whose config.env is missing a key is not a broken node; it is taking the shipped answer.
//
// The roots themselves -- prefixDir, stateDir, runDir and the logs -- are per OS (config_linux.go,
// config_windows.go); everything below derives from them.
var (
	// defaultBackupDir is the backup folder when nobody human installed this node (root, a
	// cloud-init): a server, not a home, so the repository stays beside the agent's own state --
	// the one backup folder the agent creates itself, because it is its own directory.
	defaultBackupDir = filepath.Join(stateDir, "backup")

	// defaultConfigFile is where the install writes this node's configuration. The
	// shipped unit states it in BRIARD_CONFIG so `systemctl cat` answers the question; this is the
	// answer for a hand-run agent, which is told nothing.
	defaultConfigFile = filepath.Join(prefixDir, "config.env")
)

// loadConfigFile makes the file the default layer under the environment, setting only the keys
// the environment has not already spoken for: every os.Getenv below, and every child the agent
// execs, reads it without knowing it exists -- one delivery, the environment, rather than a second
// config mechanism beside it. The point is that a file can be rewritten and a unit cannot: network
// decisions follow what this host can see, which changes (a NIC replaced, a cable moved, the
// household's router swapped); baked into a generated unit they are frozen where no release can
// reach them, while in a file the agent can converge them.
//
// Deliberately dumber than a .env parser -- no quoting, expansion, `export` or multi-line values:
// every value written here is a path, a device name, an address or a duration, and a parser a
// reader can hold in their head is worth more than one that round-trips a shell string. A missing
// file is not an error — the hermetic tests and a hand-run agent have none.
func loadConfigFile(path string) {
	b, err := os.ReadFile(path)
	if err != nil {
		return
	}
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		// Both halves are trimmed, which costs the ability to write a value with a leading or
		// trailing space and buys the ability to hand-edit this file without counting them. No
		// value here can want one: they are paths, device names, addresses and durations.
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		// LookupEnv, not Getenv: an explicitly empty environment entry is a decision — it is how
		// the substrate fork says "this node has no service tap" — so it must win over the file
		// exactly as a non-empty one does.
		if _, set := os.LookupEnv(k); k == "" || set {
			continue
		}
		os.Setenv(k, v)
	}
}

// defaultDataSize is the data volume's size when nothing names one: the agent's, and the installer's
// when it makes the disks (fillEarly, finishDisks).
const defaultDataSize = "4G"

// ConfigFromEnv builds a Config from the environment, with config.env as the default layer under
// it (loadConfigFile).
func ConfigFromEnv() Config {
	loadConfigFile(env("BRIARD_CONFIG", defaultConfigFile))
	// This node's own name, resolved before the struct because the DRBD self-peer below is named
	// after it. Three tiers, the same order every value here uses: the environment, then the record
	// this node minted for itself (identity.go), then defaultNodeName.
	id := recordedIdentity(filepath.Dir(env("ASSIGNMENT_CACHE", filepath.Join(stateDir, "assignment.json"))))
	node := env("NODE", id.node)
	if node == "" {
		node = defaultNodeName
	}
	role := model.Role(env("ROLE", string(model.RoleAnchor)))
	// The full connection mesh comes from PEERS (identical on every node — DRBD matches self by the
	// `on <name>` stanza to the guest hostname); with PEERS unset we keep the single-node self-peer
	// from PEER_ADDR. Its disk is not configurable: every diskful node runs on the one LV the
	// storage seam builds (drbd.DataDevice), so `Peer.Disk` is a diskful/diskless flag, and a disk
	// knob could only express a disagreement with the seam.
	peers := parsePeers(os.Getenv("PEERS"))
	if len(peers) == 0 {
		peers = []drbd.Peer{{
			Name: node, NodeID: 0,
			Address: env("PEER_ADDR", "127.0.0.1:7789"),
			Disk:    drbd.DataDevice,
		}}
	}
	cfg := Config{
		// ⚠️ The bundle and the disks are not defaulted, the other half of the install-layout rule:
		// the install writes their paths -- the qemu tree it extracted, the image, where the disks go
		// (the agent allocates them, disks.go) -- because those are facts about this host, not
		// defaults. An empty one is a decision too: it is how every agent-* rig says "no state disk",
		// "no -L", "no backing image", and a default would hand qemu a path to a file not there.
		QEMUBinary:  env("QEMU", "qemu-system-x86_64"),
		QEMUDataDir: os.Getenv("QEMU_DATADIR"),
		Accel:       env("ACCEL", defaultAccel),
		// `max` = every feature the accelerator can give the guest, which under KVM is the
		// host's own CPU. Under WHPX on an Intel host it needs the qemu we build: its patch for
		// CPUID[0xD] is what lets a guest kernel enable XSAVE there. The escape hatch
		// (BRIARD_CPU=qemu64 at the installer, CPU= here) is for a host where the passthrough
		// itself is the suspect -- one env line beats a release.
		CPUModel: env("CPU", "max"),
		// The size the guest boots at, whatever is installed: enough for the guest by itself to
		// have its growth floor available. What the installed apps are expected to hold is plugged
		// after the boot and before they start, and the guest grows while it runs (memory.go), so
		// this is a floor, not a guess at what the household will install.
		MemoryMB: atoi(os.Getenv("MEMORY_MB"), 768),
		// Every core the agent may run on. A vCPU is an ordinary host thread, scheduled fairly against
		// the agent, qemu's iothread and DRBD's kernel threads, and an idle one costs nothing; a
		// smaller number would only cap a busy guest, which no household asked for.
		Cores:      atoi(os.Getenv("CORES"), runtime.NumCPU()),
		GuestImage: os.Getenv("GUEST_IMAGE"),
		DataDisk:   os.Getenv("DATA_DISK"),
		StateDisk:  os.Getenv("STATE_DISK"),
		// The data volume's size, and the only thing about these disks the agent defaults: it is a
		// number rather than a path, so no rig depends on its absence. Sized for a real app's
		// data -- Home Assistant's `.storage` plus the recorder SQLite outgrows a gigabyte in
		// months, and growing a DRBD-backed volume afterwards is not a one-liner.
		DataSize:    env("DATA_SIZE", defaultDataSize),
		ControlSock: env("CONTROL_SOCK", filepath.Join(runDir, "ctl.sock")),
		// QEMU's own control channel -- the VM, not the guest OS inside it. Without
		// it the host's only way to stop a guest is killing qemu, i.e. a power cut to the
		// machine whose job is not losing data. Its own directory, because platform.Launch
		// makes that directory 0700: QMP is unrestricted control of the VM (it can dump guest
		// RAM to a file), so it must not share a directory with a socket meant to be reachable.
		QMPSock: env("QMP_SOCK", filepath.Join(runDir, "qmp", "guest.sock")),
		// On by default, because an admin door only an expert can find is not a door.
		// The CLI defaults to this same path (agent/cli); keep the two literals in step.
		AdminSock:   env("ADMIN_SOCK", filepath.Join(runDir, "admin.sock")),
		InstallUser: os.Getenv("INSTALL_USER_SID"), // written by the install, from its own token
		// The guest's admin port, beside the control socket it mirrors.
		AdminPortSock: env("ADMIN_PORT_SOCK", adminPortSock),
		// The guest's three NICs, by the name of the host device behind each. `declared` and not
		// `env`: an explicitly empty entry is how a node says it has no such NIC, and the default
		// must not overrule it. Unset -- every shipped install, whose config.env names a tap only
		// when the operator did -- takes the shipped names.
		ServiceTap: declared("SERVICE_TAP", defaultServiceTap), // eth2, where the VIP lives
		SystemTap:  declared("SYSTEM_TAP", defaultSystemTap),   // eth1, the node IP and DRBD
		WitnessTap: declared("WITNESS_TAP", defaultWitnessTap), // eth3, the private host<->guest link
		NetMode:    os.Getenv("NET_MODE"),                      // derived by the agent; "" -> it decides
		VIPParent:  os.Getenv("VIP_PARENT"),                    // bridge substrate only: the NIC the guest builds VIP_DEV on
		NetWrapBin: os.Getenv("NET_WRAP_BIN"),                  // the fd-passing launch wrapper the install laid down
		// The device the guest's L2 hangs off, when an operator named one. The agent asks the same
		// question the report card did, so it reads the same override.
		NICOverride:  os.Getenv("NIC"),
		PrivHostCIDR: os.Getenv("PRIV_HOST_CIDR"), // the host's end of the private link, e.g. 10.11.9.1/24
		// The guest's serial console, captured to the host. Under macvtap the host cannot reach the
		// guest over the network at all, so this file is the only witness to anything inside the VM.
		// `declared`, because an empty entry is how BRIARD_GUEST_SERIAL= switches capture off.
		SerialLog: declared("GUEST_SERIAL", guestConsole),
		// Host-side witness-forwarder identity. Bin + the anchor cert/key/ca; a managed
		// pairing directive (MeshSpec.Witness) starts the forwarder with these. Unset -> a pairing
		// that needs the cloud witness fails fast (before any DRBD change).
		ForwarderBin: os.Getenv("FORWARDER_BIN"),
		WitnessCert:  os.Getenv("WITNESS_CERT"),
		WitnessKey:   os.Getenv("WITNESS_KEY"),
		WitnessCA:    os.Getenv("WITNESS_CA"),
		Node:         node,
		Role:         role,
		// The guest's own kernel names for those NICs, which follow qemu's -netdev order and are
		// therefore ours rather than an operator's. `declared` for the same reason the taps are:
		// "" is how a node says it addresses no system NIC and claims no VIP.
		SystemDev:  declared("SYSTEM_DEV", "eth1"),
		SystemCIDR: os.Getenv("SYSTEM_CIDR"), // this node's node IP, e.g. 10.0.0.1/24
		// The host's own end of the system subnet, and the guest's name for the private NIC. The
		// addresses here are drawn by the agent (applyDraw, below) unless the environment pins them.
		SystemHostCIDR: os.Getenv("SYSTEM_HOST_CIDR"), // e.g. 10.0.0.129/32
		WitnessDev:     env("WITNESS_DEV", "eth3"),
		WitnessCIDR:    os.Getenv("WITNESS_CIDR"),   // the guest's end of the private link, e.g. 10.11.9.2/24
		PodSubnet:      os.Getenv("POD_SUBNET"),     // the pool private app networks come from, e.g. 10.12.7
		VIPDev:         declared("VIP_DEV", "eth2"), // "" -> this node claims no VIP (a witness)
		VIPAddr:        os.Getenv("VIP_ADDR"),       // e.g. 192.168.9.50/24; "" -> DHCP (the LAN owns the value)
		FlockID:        os.Getenv("FLOCK_ID"),       // flock-scoped VIP MAC seed; "" -> fall back to the node name
		FlockName:      os.Getenv("FLOCK_NAME"),     // flock-scoped visible name for mDNS; "" -> publish nothing
		Resource: drbd.Resource{
			Name:   env("RESOURCE", "r0"),
			Device: env("DEVICE", "/dev/drbd0"),
			Peers:  peers,
		},
		// Exactly one node seeds a fresh cluster (skip-initial-sync); the rest sync
		// from it. The first peer is that node by convention (single-node: itself).
		FreshInit: node == peers[0].Name,
		// The node's storage policy, copied by the install from BRIARD_DATA_ENCRYPTION when the
		// operator gave one. Defaulting to auto here rather than to the empty string is what makes
		// every other node behave as the shipped default -- and an unparseable value is refused at
		// bring-up (StorageSpec), not silently rounded to it.
		DataEncryption: nodestorage.Mode(env("DATA_ENCRYPTION", string(nodestorage.ModeAuto))),
		// A diskless node has no VIP to probe (nor a service NIC to reach it), so its health follows
		// quorum ("" -> healthy == quorate); data nodes probe the VIP. The probe target is the
		// reverse proxy (:80), not an app's own port, which keeps it stable across zero and one app:
		// the proxy answers for itself when nothing is installed and forwards the question to the
		// app when something is. An app port probed directly leaves a freshly installed node
		// reporting unhealthy forever, with no reflex able to tell that apart from a broken app.
		//
		// Deliberately no default: a baked address is a guess about someone else's network that
		// agrees with every test we run. Unset means "ask the guest what address it actually holds"
		// (guest.ResolveHealthURL, via VIP_DEV), the only source that can be right on a LAN we have
		// never seen; setting it explicitly pins a probe target.
		HealthURL: disklessOr(role, "", os.Getenv("HEALTH_URL")),
		// The observe cadence.
		StatusEvery:     durEnv("STATUS_EVERY", 5*time.Second),
		BringUpBudget:   durEnv("BRINGUP_BUDGET", 5*time.Minute),
		UpgradeBudget:   durEnv("UPGRADE_BUDGET", 15*time.Minute),                            // the OS-upgrade bound, incl. the degraded wait before a revert
		ControllerURL:   os.Getenv("CONTROLLER_URL"),                                         // "" -> standalone, no north-bound report
		ControllerToken: os.Getenv("CONTROLLER_TOKEN"),                                       // bearer on seam calls; "" -> no auth
		CasaURL:         env("CASA_URL", "https://api.briard.io"),                            // the casa name service; the lab overrides
		CasaWorkerURL:   env("CASA_WORKER_URL", "https://casa.briard.io"),                    // the Worker the node writes its own address at
		AssignmentCache: env("ASSIGNMENT_CACHE", filepath.Join(stateDir, "assignment.json")), // cold-boot cache
		NotifyURL:       os.Getenv("NOTIFY_URL"),                                             // ntfy topic URL for alerts; "" -> log-only
		TelemetryPath:   os.Getenv("TELEMETRY_PATH"),                                         // out-of-band soak collector file; "" -> don't write
		MetricsWindow:   durEnv("METRICS_WINDOW", time.Hour),                                 // cloud aggregate rollup bucket; soak shortens it to exercise rollover
		// A test fixture, read here so it has one home rather than a stray Getenv in the observe
		// loop. agent-watchdog.nix sets it to wedge that goroutine on purpose; nothing else does, and
		// unset is a no-op. See wedgeForTest.
		WedgeFIFO: os.Getenv("WEDGE_FIFO"),
		// The other test fixture, read here for the same reason and with the same contract:
		// install-macvtap sets it to drive a re-parent without waiting out the shipped tier;
		// 0 is the shipped behaviour. See Config.ReparentTier.
		ReparentTier: durEnv("REPARENT_TIER", 0),
		// Apps is not read from the environment, and there is nothing here to read it from: what a
		// node runs is installed at runtime and rebuilt from the node-local manifest cache at
		// bring-up (Run -> installedApps), or read off the volume when this node promotes
		// (adoptVolumeApps); the empty set is the shipped state and every node starts there. The
		// catalog is published signed static content (an apt-mirror, not an API), exactly what the
		// release channel already is, so it lives in the same bucket under the same trust root (the
		// release keyring verifies manifests and artifacts alike), with one publish credential and
		// one thing for a third party to mirror. briard.io itself is the marketing site; an app
		// catalog is not a web page.
		CatalogURL: env("CATALOG_URL", "https://get.briard.io/catalog/latest.json"),
		AppCache:   env("APP_CACHE", filepath.Join(stateDir, "apps")),
		// declared, not env: BACKUP_DIR="" is the household turning the backup off.
		BackupDir:         declared("BACKUP_DIR", defaultBackupDir),
		MeshCache:         env("MESH_CACHE", filepath.Join(stateDir, "mesh.json")),
		ChannelURL:        env("CHANNEL_URL", install.Channel),
		GuestReleaseCache: env("GUEST_RELEASE_CACHE", filepath.Join(stateDir, "guest-release.json")),
		ReactorSnippet:    os.Getenv("REACTOR_SNIPPET"),
		// UPDATE_KEYRING points at a PEM file of trusted Ed25519 release public keys. It gates
		// what the agent fetches itself: the signed catalog (app install), a VM release, and the
		// image a first start fetches. The agent's own update is fetched and verified by the
		// frozen briard-update below it, under the same keyring file, and the agent only starts
		// that unit. Version is baked at build time (buildVersion), overridable by env for tests --
		// it is the running binary's own id, so a committed update reports the new one.
		UpdateKeyring: readFileOrNil(env("UPDATE_KEYRING", filepath.Join(prefixDir, "keyring.pem"))),
		UpdateBase:    env("UPDATE_BASE", filepath.Join(prefixDir, "agent")),
		UpdateRunDir:  env("UPDATE_RUN_DIR", runDir),
		Version:       env("AGENT_VERSION", buildVersion),
	}
	if role == model.RoleDiskless {
		cfg.Diskless = true // no metadata, no promoter
	} else {
		cfg.Promoter = promoterUnits()
	}
	// The addresses this node numbers itself from, derived from the record it already holds
	// (subnets.go). A pure read, so every consumer of a Config -- the CLI, the dashboard, a
	// hand-run agent -- sees the same addresses the running agent does, with no network work and
	// no way for a process with no business numbering anything to draw. The draw belongs to
	// convergence and happens in exactly one place.
	return cfg.applyDraw(cfg.recordedSubnets()).applyIdentity(id)
}

// parsePeers parses the PEERS env into the full DRBD connection mesh. It is the same value on
// every node (DRBD identifies self by matching the guest hostname to an `on <name>` stanza), so
// NodeID is the entry's position and the ordering must be identical fleet-wide. Each entry is
// "name@host[:port]/disk": port defaults to 7789; disk "none" (or empty) is a diskless
// witness, anything else is a diskful node. The field is a flag, not a path: a diskful node's
// backing is one value fleet-wide (drbd.DataDevice, the LV the guest's seam unit builds), so a
// mesh string that could name a different device per node would only be a way to disagree with
// the seam. Malformed entries are skipped. Returns nil for an empty value -- caller keeps the
// single self-peer.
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
			p.Disk = drbd.DataDevice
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

// disklessOrSpecs empties the app set on a diskless node (nothing to upgrade).
func disklessOrSpecs(role model.Role, s []model.AppSpec) []model.AppSpec {
	if role == model.RoleDiskless {
		return nil
	}
	return s
}

// readFileOrNil returns the contents of path, or nil when path is empty or unreadable -- a
// missing/unreadable release keyring simply leaves self-update off (fail-closed), not a crash.
func readFileOrNil(path string) []byte {
	if path == "" {
		return nil
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	return b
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

// declared is env() for a key whose empty value is a decision. env() cannot express one: it falls
// back to the default for an explicitly empty entry, which is right for a URL or a duration and
// wrong for a device name, where "" is how a node says it has no such NIC (the substrate fork).
// So the default here applies only when the key is not declared at all -- exactly the shipped
// install, whose config.env carries a key only when the operator named it.
func declared(k, def string) string {
	if v, ok := os.LookupEnv(k); ok {
		return v
	}
	return def
}
