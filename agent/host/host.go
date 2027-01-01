// Package host is the host-side Briard agent (the privileged product daemon): it
// boots the guest VM, drives the agent-owned DRBD bring-up over the control
// channel, and then continuously observes the node's state into an api.NodeStatus.
//
// Config comes from the environment (host.ConfigFromEnv); status is reported up the north-bound
// shared/api seam.
package host

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io/fs"
	"net"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	apps "briard.io/agent/apps"
	"briard.io/agent/cloud"
	"briard.io/agent/drbd"
	"briard.io/agent/guest"
	"briard.io/agent/guestagent"
	"briard.io/agent/guestagent/deadman"
	"briard.io/agent/guestfirmware"
	"briard.io/agent/install"
	"briard.io/agent/nic"
	"briard.io/agent/overlay"
	"briard.io/agent/platform"
	"briard.io/agent/quadlet"
	"briard.io/agent/reportcard"
	"briard.io/agent/selfupdate"
	"briard.io/shared/api"
	"briard.io/shared/dashboard"
	"briard.io/shared/model"
	"briard.io/shared/nodestorage"
	"briard.io/shared/notify"
	"briard.io/shared/sdnotify"
	"briard.io/shared/telemetry"
)

// orNode returns id when set, else the node name: a node with no FlockID (every harness that
// names the node itself) keeps a MAC derived from its name rather than drawing a new DHCP lease.
func orNode(id, node string) string {
	if id != "" {
		return id
	}
	return node
}

// privHostMAC reads the private link's host-end MAC, which the guest pins so it never has to ARP
// across an unnumbered wire. "" on any failure and the guest installs no neighbour entry,
// degrading to ordinary ARP: a bring-up must not fail because a device read did -- but it is
// logged, because on this substrate that ARP does not work.
func (cfg Config) privHostMAC(ctx context.Context, logf func(string, ...any)) string {
	if cfg.WitnessTap == "" {
		return ""
	}
	mac, err := platform.LinkMAC(ctx, cfg.WitnessTap)
	if err != nil {
		logf("private link: cannot read %s's MAC (%v) -- the guest will fall back to ARP, "+
			"which on an unaddressed link sources from the wrong NIC", cfg.WitnessTap, err)
		return ""
	}
	return mac
}

// setNodeRoute installs the host's standing path to its guest's node IP over the private link.
// Skipped -- not an error -- when any of the three facts it needs is absent: a substrate with no
// private link (the host is on-link there and needs no route), a harness that gives the host no
// system address, or a node with no node IP. The setter is a parameter so the skip conditions can
// be tested without a live network.
func (cfg Config) setNodeRoute(ctx context.Context, set func(context.Context, platform.NodeRoute) error) error {
	r, ok := cfg.nodeRoute()
	if !ok {
		return nil
	}
	return set(ctx, r)
}

// nodeRoute is the route setNodeRoute installs, and false when it installs none.
func (cfg Config) nodeRoute() (platform.NodeRoute, bool) {
	if cfg.WitnessTap == "" || cfg.hostNodeIP() == "" || cfg.guestNodeIP() == "" {
		return platform.NodeRoute{}, false
	}
	return platform.NodeRoute{
		GuestIP: cfg.guestNodeIP(),
		Dev:     cfg.WitnessTap,
		Src:     cfg.hostNodeIP(),
		LLAddr:  deriveMAC(cfg.Node, "wit"),
	}, true
}

// hostNodeIP is the host's own address on the system subnet, bare. Empty when this host takes
// none -- then nothing is routed and the guest is told no private host address, which is the
// agent-less harnesses and any node whose substrate puts the host on the LAN anyway.
func (cfg Config) hostNodeIP() string { return bareIP(cfg.SystemHostCIDR) }

// guestNodeIP is the guest's address on the system subnet, bare -- the node IP, and what anything
// reaching this node dials.
func (cfg Config) guestNodeIP() string { return bareIP(cfg.SystemCIDR) }

// bareIP strips the prefix from a CIDR. "" in, "" out: an unset address is not an error here,
// it is a node that has none.
func bareIP(cidr string) string {
	if i := strings.IndexByte(cidr, '/'); i >= 0 {
		return cidr[:i]
	}
	return cidr
}

// deriveMAC returns a stable, unique MAC for a guest NIC from a seed (the node name, or the flock
// id for the VIP's NIC) + NIC role. QEMU's default MAC is identical across guests, so a fleet on a
// shared bridge needs distinct MACs or the NICs collide (ARP never resolves). Keeps QEMU's 52:54:00
// OUI and fills the low 3 bytes from a hash -- deterministic, so a NIC's MAC is stable across
// restarts.
func deriveMAC(node, role string) string {
	h := fnv.New32a()
	fmt.Fprintf(h, "%s/%s", node, role)
	s := h.Sum32()
	return fmt.Sprintf("52:54:00:%02x:%02x:%02x", byte(s>>16), byte(s>>8), byte(s))
}

// Config is the host agent's runtime configuration (ConfigFromEnv). It carries the guest VM
// spec, the DRBD resource + bring-up, and this node's identity.
type Config struct {
	// Guest VM (mapped onto platform.QEMUSpec).
	QEMUBinary  string
	QEMUDataDir string // qemu `-L` firmware dir; "" = qemu's default (set for the relocatable bundle)
	Accel       string
	CPUModel    string // qemu `-cpu`; "" = qemu's default (qemu64, x86-64-v1). See platform.QEMUSpec.
	MemoryMB    int
	Cores       int
	GuestImage  string // the guest OS image, attached read-only: what an OS update swaps; "" -> none
	DataDisk    string
	StateDisk   string // the node-local state disk; "" -> none
	// DataSize is how big the data volume is made when this node has none yet, in whole GiB
	// ("4G"). It is read only at provisioning: growing an existing DRBD-backed volume is a verb,
	// not a config change.
	DataSize    string
	ControlSock string
	// QMPSock is the host end of QEMU's monitor: the channel to the VM itself (ControlSock reaches
	// the guest OS inside it). It makes a clean shutdown possible when the guest agent cannot be
	// reached, and carries a forced reset. Empty = no monitor (every test that never stops a VM).
	QMPSock string
	// AdminSock is the local admin door `briard` submits directives to; "" disables it. Distinct
	// from ControlSock in both direction and peer: there the agent dials the guest, here it
	// listens for an operator.
	AdminSock string
	// InstallUser is the SID of the account that installed this node on Windows -- the one that
	// passed UAC -- and the one account the admin door and the agent's Windows service admit unelevated
	// (restrictDoor, registerService): the tray, and `briard` in that account's own terminal. ""
	// keeps both to SYSTEM and Administrators, as a SYSTEM install leaves them. Unused on Linux,
	// where the door is root's.
	InstallUser string
	// AdminPortSock is the host end of the guest's admin port: a second serial port qemu serves,
	// which the guest's dashboard writes directives to and the agent answers. Same injector
	// semantics as AdminSock, over a wire only the host and this guest see, and restricted to
	// directives whose effect stays inside the guest. "" = no port.
	AdminPortSock string
	ServiceTap    string
	SystemTap     string
	WitnessTap    string // host tap for the guest's private witness NIC (eth3); "" = no witness link
	SerialLog     string
	// Net substrate for the service + system NICs, derived by the agent from the selected parent
	// (applySubstrate): "macvtap" (NetMacvtap, every ordinary Linux parent) = macvtap chardevs,
	// which the NetWrapBin fd-passing wrapper attaches to qemu; "" (NetBridge, a bridge parent) =
	// one host tap opened by name. A wireless parent's ipvtap is set on the launch spec instead
	// (guestSpec). NetWrapBin is required in macvtap mode and unused otherwise.
	NetMode string
	// VIPParent is the guest NIC to build VIPDev on, as a macvlan child carrying the flock MAC.
	// Set only under the bridge substrate, where the host gives the guest one tap and the
	// service identity is therefore the guest's to make. Empty under macvtap, where the host
	// built the device itself and the MAC is pinned at launch.
	VIPParent  string
	NetWrapBin string
	// NICOverride is BRIARD_NIC: the device the operator named for the guest's L2 to hang off,
	// overriding the default-route selection. "" is every ordinary install.
	NICOverride string
	// PrivHostCIDR is this host's own end of the private host<->guest link, on its tap. Pure
	// substrate -- nothing dials it -- but the link must be addressed at both ends or avahi will
	// not join the IPv4 mDNS group on it.
	PrivHostCIDR string

	// Host-side cloud-witness forwarder. A managed pairing directive (MeshSpec.Witness)
	// starts the witness-forwarder here -- host-side, so the mTLS identity + WAN hop stay off the
	// guest. ForwarderBin is the witness-forwarder binary; the Cert/Key/CA are the host-held
	// anchor mTLS identity. Any of them empty -> a pairing that needs a forwarder fails (the node
	// can't reach the cloud witness), which is caught before any DRBD change (bringUpWitness).
	ForwarderBin string
	WitnessCert  string
	WitnessKey   string
	WitnessCA    string

	// Node identity + DRBD bring-up.
	Node string // this node's name
	// FlockID identifies the flock rather than the node; the agent mints it once into pet state
	// at its first start (identity.go). Only the VIP's MAC derives from it, because the VIP is the
	// one thing that must survive moving between nodes: a MAC derived from the node name means
	// node B draws a different DHCP lease, so the address changes on failover -- the one thing a
	// VIP exists not to do. "" falls back to the node name (orNode): every harness that names the
	// node itself.
	FlockID string
	// FlockName is the flock's human-visible name (`brave-elf`), minted beside FlockID and
	// published as `briard-<name>.local`. It is flock-scoped for the same reason the VIP is: the
	// name resolves to the VIP, so a node-scoped name would change identity on failover while the
	// thing it points at did not. It carries no mechanism (not the MAC, not the DHCP client-id, not
	// DRBD's `on <name>`), and that is the entire point: a rename is a label change, so it can
	// never move the address. "" means publish nothing rather than publish a guess.
	FlockName string
	Role      model.Role    // anchor / diskless ("" reserved for plain machines)
	Resource  drbd.Resource // the DRBD resource this node serves
	Promoter  []string      // the promoter chain's units in start order (shared/chain); nil on a witness
	// AppRendered is the union of every runtime-installed app's units, re-derived from the
	// node-local manifest cache at start-up (installedApps) beside Apps; zero when no app is
	// installed. A union rather than a per-app value because its single consumer (bringUp's
	// BringUpSpec.AppUnits/AppImages) wants exactly that: every unit file to write back, every
	// image unit to re-warm, after a guest reboot emptied /run. The renderer app-prefixes unit
	// filenames, so the merge cannot collide.
	AppRendered quadlet.Rendered
	Diskless    bool // this node is a diskless witness
	FreshInit   bool // seed a fresh cluster (skip initial sync); exactly one node
	// DataEncryption is this node's storage policy: what the guest does when it formats the data
	// tier. "auto" (the default) encrypts wherever the guest's CPU has AES and runs in the clear
	// where it does not; "off" is somebody deciding otherwise; "adiantum" is the AES-less cipher, a
	// documented opt-in and never promoted. It lives on the host because it is a decision, and the
	// guest's boot unit has nowhere to read a decision from; it reaches the guest in the rendered
	// storage spec (storage.go), never as an assumption.
	// ⚠️ It applies at format time only: a node whose tier already exists opens what is there, and
	// changing this value does not convert an installed node -- that is the `pvmove` path, a verb,
	// not a config flip.
	DataEncryption nodestorage.Mode

	// System/DRBD NIC address (the system subnet). When SystemDev is set -- every installed
	// node, lone ones included -- the agent configures it on the guest before bring-up so DRBD
	// can use it; "" addresses no system NIC.
	SystemDev  string // guest NIC to address, e.g. "eth1" (the system NIC -- this node's node IP)
	SystemCIDR string // its address/prefix, e.g. "10.0.0.1/24"
	// SystemHostCIDR is the host's own address on the same system subnet, carried on its end of
	// the private link. It exists because a standby has no LAN presence of its own and still has
	// to be dialable by its guest (the witness forwarder) and able to answer on-link, and because
	// the guest needs a source address to reply to when the host dials it (the reboot gate).
	// "" = this host takes no system-subnet address, which is every agent-less harness.
	SystemHostCIDR string
	// WitnessDev is the guest's name for the NIC facing the private link (the far end of
	// WitnessTap), named by the host because the guest bakes no positional knowledge of its own
	// NIC layout.
	WitnessDev string
	// WitnessCIDR is the guest's address on the private link. Pure substrate: nothing dials it,
	// nothing is configured with it, and it never leaves this host's tap. It gives avahi a v4
	// address to join the mDNS group with on that NIC; without it the link speaks mDNS over IPv6
	// only and the name's reachability depends on a stranger's host having v6. Drawn like the
	// system subnet (agent/subnet, subnets.go): the wire never touches the LAN, but the host's
	// routing table is shared, so a fixed range could collide with a household subnet on the host.
	WitnessCIDR string
	// PodSubnet is the pool the guest allocates each private app's network from, first three
	// octets. Drawn with this node's other ranges (agent/subnet) and handed down at every bring-up
	// like the rest of its addressing; the host itself never configures anything in it, which is
	// what keeps a pod unreachable from outside the guest.
	PodSubnet string
	VIPDev    string // guest NIC the promoter claims the VIP on; "" = this node claims no VIP (a witness)
	// VIPAddr is the service address the promoter claims, in CIDR form ("192.168.9.50/24").
	// It is the LAN's address, not ours: a baked one works only on the one subnet it was baked
	// for, and fails green everywhere else (the readiness probe runs in-guest against an address
	// the guest itself owns). "" = DHCP decides -- in the guest, or through the host's lease on
	// a single-anchor substrate (lease.go). Read through vipAddr(), which follows `config set vip`.
	VIPAddr string

	// Observability + north-bound control.
	HealthURL       string        // the reverse proxy's /healthz at the VIP; "" -> at the address the guest holds
	StatusEvery     time.Duration // observe cadence
	BringUpBudget   time.Duration // bounds the launch -> converge phase
	ControllerURL   string        // fleet controller base URL; "" -> don't report up (standalone)
	ControllerToken string        // bearer presented on every seam call; "" -> no auth
	// The casa name service (shared/casa): the cloud's casa API and the Worker that holds the
	// zone. Both have baked defaults -- a household never configures them -- and an env override
	// exists for the lab's rigs alone. A casa node is not a managed one: nothing here needs
	// ControllerURL, and no bearer token exists on this path.
	CasaURL       string
	CasaWorkerURL string
	// ChannelURL is the signed release channel root (install.sh's $CHANNEL): what the vm chain's
	// fetches read vm/<target>/<cpu>/manifest.json from (a guest update, a first start's image).
	// The host chain's fetch lives in the frozen unit below the agent and reads the same root
	// baked into its script.
	ChannelURL string
	// GuestReleaseCache is the node-local record of the last applied guest release -- the exact
	// signed manifest, seeded at install from the installed release. "" -> no record.
	GuestReleaseCache string
	AssignmentCache   string        // where the cloud Assignment is cached for cold-boot; "" -> no persistence
	NotifyURL         string        // alert endpoint (ntfy topic URL); "" -> log-only notifier
	TelemetryPath     string        // where resource telemetry is written for the out-of-band soak collector; "" -> don't write
	MetricsWindow     time.Duration // rollup bucket for the cloud aggregate pipeline; 0 -> 1h (production)
	// UpgradeBudget bounds a whole-OS upgrade: stage, activate, health-gate, and, if the gate never
	// passes, the wait before it reverts. So it is also the number that decides how long a broken
	// update leaves a node degraded, which is why it is named rather than buried. Configurable so
	// the lab need not spend the production interval on every gated act to observe a rollback; the
	// production default is pinned by TestConfigFromEnv_UpgradeBudgetDefault, because a default,
	// once configurable, needs asserting rather than assuming.
	// ⚠️ It also bounds staging, the one step that goes to the network, which is why the default is
	// generous and must stay so: a slow link fetching tens of MB has to fit inside it. A value below
	// boot-plus-settle makes a gate expire before the node is even up, turning a broken-generation
	// test into a timeout test that passes for the wrong reason.
	UpgradeBudget time.Duration

	// What this node runs: the ordered set of installed apps, each naming its data dir, the units
	// that serve it and its manifest identity. An empty set is the shipped state (a witness, or a
	// node nothing has been installed on yet). Never read from the environment: apps are installed
	// at runtime, so this is filled from the node-local manifest cache at bring-up and from the
	// volume when this node promotes. Ordering is by name and therefore deterministic, and nothing
	// more: making it a dependency order is a separate decision, needing a second real app to be
	// decided against. ReactorSnippet enables promoter-coordinated quiesce.
	Apps           []model.AppSpec
	ReactorSnippet string

	// Runtime app install. CatalogURL is the signed catalog list (its version files beside it);
	// AppCache is the directory where installed manifests are kept node-locally, one file per app,
	// so the agent knows what it installed at bring-up, before promotion, when the replicated
	// copies on the volume are not yet mountable. "" disables either. The manifests are stored
	// verbatim: a manifest's content hash is the app's identity (shared/manifest), so re-encoding a
	// set into one array file would destroy the identity of every member; one file of untouched
	// bytes per app keeps the hash true and makes install/uninstall a file op.
	CatalogURL string
	AppCache   string

	// BackupDir is the household's backup folder: the restic repository the host serves the
	// guest (backupstore.go). The installer creates it in the installing person's home and says
	// so here; with no such person it is defaultBackupDir. "" turns the backup off.
	BackupDir string

	// MeshCache is where a runtime pairing's MeshSpec is kept node-locally, for the same reason
	// AppCache exists, closing the same hole one step further out. The mesh arrives as a cloud
	// directive and is applied to the guest, which writes it under /run/briard/drbd.d (tmpfs;
	// /etc/drbd.conf only includes it). But bring-up rewrites the guest's .res from cfg.Resource on
	// every pass, and cfg.Resource comes from the PEERS env, which an install never sets: without
	// this a runtime-paired anchor whose guest rebooted would silently come back rewritten to the
	// single-node self-peer, against on-disk DRBD metadata recording real peers. The host must
	// durably own what it told the guest. The spec is cached rather than the derived
	// drbd.Resource because it is what the cloud actually said; the resource is re-derived from it
	// the same way applyPair derives it. "" disables.
	MeshCache string

	// Mesh is the last pairing this node applied, restored from MeshCache at startup. The zero
	// value reads correctly as "never paired" (the shipped single-node state), since a nil
	// Mesh.Witness is exactly "no cloud witness in this mesh". It is kept whole, not only the
	// drbd.Resource derived from it, because bring-up needs the witness block too: the host-side
	// forwarder is a transient unit that a host reboot ends, and re-creating it is what makes a
	// restored `.res` naming the witness true rather than aspirational (restoreWitnessHop).
	Mesh api.MeshSpec

	// Overlay remote-reach; nil = LAN-only/standalone (the default). The agent
	// brings it up *after* the guest converges -- it's parallel to the failover path, so
	// a failure warns but never fails bring-up -- and reports its health through
	// NodeStatus.Overlay. Enrollment is coordinator-mediated: the setup key lives in the
	// provider's own config, minted by the controller (the node never holds the token).
	Overlay overlay.OverlayProvider

	// Release trust + self-update. UpdateKeyring is the PEM bundle of trusted Ed25519 release
	// public keys the agent verifies the catalog, app manifests and guest releases against; the
	// agent's own update is fetched and verified by the frozen unit below it, under the same
	// keyring file, so nothing here gates it. UpdateBase / UpdateRunDir locate the flat update
	// slots. Version is this agent's running release id -- reported as NodeStatus.AgentVersion and
	// used to make a re-offer of the running version an idempotent no-op.
	UpdateKeyring []byte
	UpdateBase    string
	UpdateRunDir  string
	Version       string

	// beat is the watchdog keep-alive (systemd's on Linux, the warden's on Windows), not
	// configuration: Run builds it (newBeat) and it rides here, as Overlay does, so every method
	// that already holds a cfg can reach it without threading one more argument down a call chain
	// that is deep by design. nil is the ordinary state on Linux outside a WatchdogSec unit (dev
	// runs, the lab fleet) and in tests; every method on it is nil-safe, so a zero Config works
	// everywhere.
	beat *beat

	// telemetry is the goroutine that owns TelemetryPath, and like beat it is machinery rather
	// than configuration: Run builds it and it rides here so writeTelemetry can reach it without
	// threading one more argument through observe. nil = telemetry off (the shipped state, and
	// every unit test); writeTelemetry is nil-safe. See telemetryWriter for why it is a
	// goroutine and not a deadline.
	telemetry *telemetryWriter

	// net is the host-side L2 this node converged to, derived at start-up from the selected device
	// rather than configured. Machinery like beat and telemetry: awaitNetwork fills it and the
	// status tick re-asserts it, so the tick never has to re-select (which would macvtap-probe the
	// parent on every network check). nil means "this agent does not own the network", which is
	// every unit test and every rig that builds its own devices. A pointer because a re-parent
	// changes it and Config is copied everywhere (into the Manager, each observe call, bringUp): a
	// value would leave the new parent visible only to the frame that wrote it, so a channel bounce
	// would resurrect the parent that is no longer there. One goroutine writes it (the observe
	// loop); nothing races.
	net *nic.Spec

	// ipvtap copies the guest's addresses onto its children when net is ipvtap (ipvtap.go).
	// Machinery like beat; nil-safe, and inert on any other substrate. Written by the observe loop
	// only.
	ipvtap *ipvtapCopier
	// lease holds the flock's address lease on a single-anchor substrate, and the refusal when
	// the router leases nothing distinct (lease.go). Machinery like beat; nil-safe. Set by Run.
	lease *vipLeaser
	// moved says, once, that the service address changed (addressmoved.go). Machinery like beat;
	// nil-safe. Set by Run.
	moved *addressWatch
	// hosts keeps this node's names in this machine's hosts file (hostsfile.go). Machinery like
	// beat; nil-safe. Set by Run.
	hosts *hostsFile
	// acts runs the directives that leave the loop (acts.go). Machinery like beat; nil-safe, and
	// nil means everything runs on the loop (tests). Set by Run.
	acts *actLane
	// resize is the data volume's resize in flight, and what cancels it (storageresize.go).
	// Machinery like acts; nil-safe. Set by Run.
	resize *resizer
	// move is the disks' move in flight, and the record a restart left (storagemove.go). Like
	// resize; nil-safe. Set by Run.
	move *mover
	// healthy is the last tick's st.Healthy, which the status directive answers from (local.go).
	// Machinery like beat; nil-safe. Set by Run, written by the observe loop only.
	healthy *atomic.Bool
	// held is the address the guest's service NIC held at the last tick, "" when it held none or
	// did not answer; the drive directive answers from it (drive.go). Machinery like healthy.
	held *atomic.Pointer[string]
	// down starts the node's shutdown (stop.go): it cancels Run's context with ErrShutdown. Set by
	// Run; nil in tests that build a Config by hand.
	down context.CancelCauseFunc
	// sleep tells the household the machine slept (sleep.go). Set by Run, so it outlives observe():
	// the resume it exists to report restarts the guest, which restarts observe, and an alerter made
	// there would prime on the very wake it should tell. Nil in tests that build a Config by hand.
	sleep *sleepAlerter

	// vip is VIPAddr as it stands now: `briard config set vip` changes it at runtime (configset.go),
	// and every bring-up after that must carry the new value. A pointer for net's reason -- Config
	// is copied into the Manager, into observe, into bringUp -- and read through vipAddr(). nil
	// (every unit test) reads VIPAddr itself.
	vip *string
	// backupLive is BackupDir as it stands now, for the same reason -- `config set backup-dir`
	// turns the backup off and on (backup.go) -- and atomic, because the store reads it from its
	// own goroutine. Read through backupFolder().
	backupLive *atomic.Pointer[string]
	// disksLive is DataDisk and StateDisk as they stand now -- `briard storage move` changes them
	// at runtime (storagemove.go), and every launch, resize and read after it must name the new
	// files -- atomic for backupLive's reason. Read through dataDisk() and stateDisk(); nil (every
	// unit test, every Config outside Run) reads the fields themselves.
	disksLive *atomic.Pointer[diskPaths]
	// backupKick asks the scheduler for a run now, outside the nightly window: set by an adoption,
	// so the page shows the adopted folder working within minutes rather than at 02:00, and by
	// `briard backup`.
	backupKick *atomic.Bool
	// backupEnded is how the scheduler's newest run ended, for `briard backup` to wait on: the run
	// stays the scheduler's, so a run asked for and the night's are never two runs at once.
	backupEnded *atomic.Pointer[dashboard.BackupEnd]
	// backupAsked is the local date the newest backup's age was last asked (backupAged): the
	// agent process's, so a guest agent that restarts in every run is asked once a day, not once a
	// session. nil (every unit test that does not set it) asks never.
	backupAsked *atomic.Pointer[string]
	// catalog is what this node knows of the catalog's index and the household's wishes
	// (catalog.go): refreshed by its own watcher, toggled by dispatch, pushed by the loop.
	// nil where it cannot exist, and every caller is nil-safe.
	catalog *catalogState
	// backupCandidate is a folder the household asked to move the backup into, served read-only
	// to the guest while it is read with the household's key (backup-folder); nil while none is.
	backupCandidate *atomic.Pointer[string]
	// backupDocs is where the installing account's Documents last was, for a BACKUP_DIR written as
	// %DOCUMENTS% (backup.go's resolveBackupDir); nil or empty while never read.
	backupDocs *atomic.Pointer[string]

	// readinessSettle overrides how long the S1 gate lets an app's signal settle before it
	// judges it (agent/host/readiness.go). Machinery, not a knob: the production value is the
	// const and nothing sets this but tests, which would otherwise spend a real minute per
	// gated install to observe a verdict the fake already knows. 0 = the shipped window.
	readinessSettle time.Duration

	// clock names the moment a snapshot ring member is taken. Machinery, not a knob:
	// the member's name carries that timestamp, so a test that cannot pin it cannot assert the
	// name it expects. nil = time.Now.
	clock func() time.Time

	// WedgeFIFO is a test fixture, not a product knob: a path the observe loop opens each cycle
	// so agent-watchdog.nix can wedge that goroutine on purpose. Empty everywhere but that test.
	// See wedgeForTest for why this is explicit rather than borrowed from a defect.
	WedgeFIFO string

	// ReparentTier is a test fixture in the same category as WedgeFIFO: it caps the re-parent
	// tiers at a fixed wait so install-macvtap can drive a re-parent without spending the shipped
	// tiers (five minutes and up) of real wall-clock observing a decision the first second
	// already made. Zero everywhere but that test; install.sh writes no such key.
	// ⚠️ It shrinks durations only. "Different subnet" and "cannot tell" are not long waits but an
	// operator's decision, and reparentWait keeps them unreachable from here: a fixture that could
	// reach them would let a rig prove a re-parent the product forbids.
	ReparentTier time.Duration
}

// statusReader is the slice of the guest client the snapshot needs -- kept small so it's
// unit-testable without a live control channel.
type statusReader interface {
	// Cluster reads this node's whole DRBD view (its own quorum state and its peers) from one
	// sample: the same drbd.status verb the QuorumState summary rides, so it reads strictly more
	// from the same call rather than costing another. The peers let the redundancy alert tell "a
	// peer is gone" from "the only other copy of the data is gone"; they stop here and do not ride
	// the cloud wire (shared/model.Cluster).
	Cluster(ctx context.Context, resource string) (model.Cluster, error)

	// AppHealth probes the health URL from inside the guest (macvtap-safe: the
	// host may not be able to reach the VIP). An error (e.g. an old guest that predates the
	// verb) falls the caller back to the legacy host-side probeHealth.
	AppHealth(ctx context.Context, url string) (bool, error)
	// AppHealthOf probes one named app, the guest resolving its address from the routing table it
	// converged. AppHealth probes the node's reverse proxy, this an app's own endpoint, and the
	// observe loop needs both because a node can be up while an app on it is not.
	AppHealthOf(ctx context.Context, app string) (apps.Health, error)
	// VIP reads the address the service NIC actually holds, so the loop can probe an address
	// the host did not choose (a lease acquired by DHCP inside the guest). Resolution is
	// guest.ResolveHealthURL's — the observe loop and the readiness gate must answer "what do
	// we probe?" the same way, and one rule in two packages is two rules waiting to disagree.
	guest.VIPReader
	// IPv6 reads the IPv6 addresses the service NIC holds, which a wireless host copies onto the
	// NIC's ipvtap child as it does the VIP (ipvtap.go).
	ipv6Reader
	// AppActive answers "is this unit up?" for one app, which per-app health rides on. It is not
	// derived from Healthy because Healthy is the reverse proxy at the VIP, which answers 200 on a
	// node running no apps at all.
	AppActive(ctx context.Context, unit string) (bool, error)
	// MDNSPublished reads the name the reverse proxy's responder actually serves (its
	// mdns.published record), for exactly the reason VIP reads the address off the interface:
	// the value we asked for is not evidence of the value in force. "" when this node publishes
	// none.
	MDNSPublished(ctx context.Context) (string, error)
	// MDNSOther reads the address of another briard the reverse proxy heard answering the shared
	// `briard.local` at bring-up; "" when none. The one fact behind the doctor's two-households
	// line, and it is read rather than probed from here: the LAN is the guest's to ask.
	MDNSOther(ctx context.Context) (string, error)
}

// guestReader is what the observe loop and the directives it dispatches read of the guest:
// quorum state, what the volume says this node runs, and the scheduled work the loop carries.
// Reading state from the guest -- not tracking it in-memory -- is what makes it correct across a
// failover, where a survivor converges to what the volume names without ever applying a directive.
type guestReader interface {
	statusReader
	// What the volume says this node runs -- the truth on a node that promoted into somebody
	// else's install, where the node-local cache is empty by construction (adoptVolumeApps).
	volumeReader
	// The hourly clock sample's ring member (clocksample.go): the observe loop is the cadence,
	// so it is also what carries the call that takes one.
	memberTaker
	// ...and the nightly recorder check, on the same cadence (clocksample.go).
	recorderChecker
	// ...and the nightly backup (backup.go).
	backupRunner
	// ...and the files tier's five-minute tick (clocksample.go).
	filesTicker
	// ...and the guest's outbox, taken at its ring (outbox.go).
	outboxTaker
	// ...and the guest's way to this machine, which follows both ends' addresses (hostlan.go).
	hostRouter
	SystemPath(ctx context.Context) (string, error)
	Resources(ctx context.Context, apps map[string]string, dataDir string, soak bool) (telemetry.NodeResources, error)
}

// Run boots the guest, drives bring-up to quorate primary (a witness just comes
// up, it never promotes), then observes the node's status until ctx is cancelled.
// The guest is always stopped on return.
func Run(ctx context.Context, cfg Config, logf func(string, ...any)) (runErr error) {
	logf("%s", versionBanner(cfg.Version)) // name the running build before anything else
	if err := listEntry(cfg.Version); err != nil {
		logf("could not list version %s and its size in Installed apps: %v", cfg.Version, err)
	}
	// Every alert this host raises goes through its store (alertstore.go), which records it and
	// only then pushes it -- to ntfy if a topic URL is configured, else nowhere. A witness has
	// no redundancy signal to report, but what it does raise is recorded like anyone else's.
	var push notify.Notifier
	if cfg.NotifyURL != "" {
		push = notify.Ntfy(cfg.NotifyURL)
	}
	n := newAlertStore(AlertStorePath, push, logf)
	n.failures = newFailureRecorder(cfg, logf)
	// The restart the install owes (restart.go), before anything: a node whose bridge has not been
	// through a boot cannot carry the guest, and the start ends cleanly, saying so.
	if cfg.restartGate(ctx, coldBootSince, n, logf) {
		return nil
	}
	// The way down (stop.go). Whichever return ends Run, a context that ended as a shutdown powers
	// the guest off on the way out, once nothing is left running to relaunch it, and returns nil:
	// a clean exit is the one the service managers leave down.
	ctx, cfg.down = context.WithCancelCause(ctx)
	node := ctx
	// The doors' askers (local.go), ended last of all: after the guest's powerdown on a shutdown,
	// which a door's answer must not hold up.
	asks := newAskers()
	defer asks.end(doorFlush)
	defer cfg.down(nil)
	defer func() {
		if shuttingDown(node) {
			cfg.shutDown(node, logf)
			runErr = nil
		}
	}()
	// The watchdog keep-alive, built before anything that could block so every operation below is
	// covered. nil where nothing watches. Set on the local cfg, which is the copy every call below takes.
	cfg.beat = newBeat(logf)
	cfg.ipvtap = newIPvtapCopier()
	vip := cfg.VIPAddr
	cfg.vip = &vip
	backupDir := cfg.BackupDir
	cfg.backupLive = &atomic.Pointer[string]{}
	cfg.backupLive.Store(&backupDir)
	cfg.disksLive = &atomic.Pointer[diskPaths]{}
	cfg.disksLive.Store(&diskPaths{data: cfg.DataDisk, state: cfg.StateDisk})
	cfg.backupKick = &atomic.Bool{}
	cfg.backupEnded = &atomic.Pointer[dashboard.BackupEnd]{}
	cfg.backupAsked = &atomic.Pointer[string]{}
	cfg.backupCandidate = &atomic.Pointer[string]{}
	cfg.backupDocs = &atomic.Pointer[string]{}
	if docs := cfg.readBackupRecord().Documents; docs != "" {
		cfg.backupDocs.Store(&docs)
	}
	cfg.refreshDocuments(userDocuments, logf)
	cfg.catalog = cfg.newCatalog(ctx, logf)
	// The catalog's index, read now and again whenever it is a day old (catalog.go): it needs only
	// the network, so a first start reads it beside the image fetch, and the first page has the
	// list to show.
	go cfg.catalog.watch(ctx)
	// READY: the agent has started (config read, about to enter its loop), deliberately not "the
	// node is healthy", which a supervisor's readiness must not mean; see the sdnotify package doc
	// for the two costs of that coupling, the fatal one being that an agent whose guest never
	// converges would never arm its watchdog. Sent before the install's finish and bringUp so the
	// watchdog covers them and the recovery ladder, the stretches that most need it, and so a
	// first start's update, which can take longer than a start may, runs after it. No-op when not
	// under Type=notify.
	if err := sdnotify.Ready(); err != nil {
		logf("sd_notify READY failed (non-fatal): %v", err)
	}
	// The local admin door, opened before the network rather than after the guest: the agent
	// survives a network it cannot use, and a surviving agent nobody can ask is only half the fix,
	// since the operator at the box needs the door open exactly when the node is degraded. The
	// wait loops answer on this channel while they wait; the observe loop takes it over after.
	local := make(chan localRequest)
	go serveLocal(ctx, cfg.AdminSock, cfg.InstallUser, local, asks, logf)
	// The install's unfinished half (finish.go), before anything this node is: an install that
	// laid no guest image leaves the self-update and the image to this start, and the update is
	// keyed to nothing of this node's, so everything a first start does past it is the current
	// release's code rather than the installer's. One stat when the image is there. A stop while
	// it waits (by the update it started, among others) is clean.
	if ferr := cfg.finishInstall(ctx, local, n, logf); ferr != nil {
		return nil
	}
	// Who this node is, minted once on a node that has never minted (identity.go). Before
	// everything that is keyed to it: the DRBD `on <name>`, the VM's UUID, the service MAC, the
	// cloud's key for this node and the name the household types. A node that cannot write down
	// its own identity must not go on to use one -- it would mint a different id at the next boot
	// and stop recognising its own replicated metadata.
	cfg, iderr := cfg.mintIdentity(logf)
	if iderr != nil {
		return fmt.Errorf("host: %w", iderr)
	}
	// The telemetry writer, built once here and for the same reason the beat is: it must outlive
	// any single observe() call, since the re-dial loop below runs many of them and a second
	// writer on the same path would be two goroutines racing one file. nil when telemetry is off.
	cfg.telemetry = cfg.newTelemetryWriter(ctx, logf)
	// An app installed at runtime is not described by the environment, so rebuild what this node
	// knows about it from the node-local manifest cache before anything derives from cfg. Not the
	// promoter chain: the chain is static, and what a node runs comes from the volume at
	// promotion, not from this cache. The cache is for everything the host needs before (or
	// without) promotion: which apps to measure and report, and the units to re-render so a
	// standby is warm.
	if specs, rendered, ok := cfg.installedApps(logf); ok {
		names := make([]string, 0, len(specs))
		for _, s := range specs {
			names = append(names, s.Name)
		}
		logf("installed apps %v restored from cache", names)
		cfg.Apps, cfg.AppRendered = specs, rendered
	}
	// A mesh joined at runtime is not described by the environment either, and it is the more
	// dangerous of the two to forget: bring-up rewrites the guest's .res from cfg.Resource every
	// time, so a paired anchor whose guest rebooted would be rewritten back to the single-node
	// self-peer on 127.0.0.1 — against on-disk DRBD metadata recording real peers and a different
	// node-id. Here for installedApps' reason: everything below derives from cfg, so both restores
	// must land before anything reads it.
	if spec, res, ok := cfg.cachedMesh(logf); ok {
		logf("paired mesh restored from cache: %s, %d peers (cloud witness: %t)",
			res.Name, len(res.Peers), spec.Witness != nil)
		cfg.Resource, cfg.Mesh = res, spec
	}
	// The update layout, read below for a reverted update's message to this agent.
	layout := selfupdate.New(cfg.UpdateBase, cfg.UpdateRunDir)
	// The backup folder. The store serving it (started below) is up for the agent's whole life on
	// every node: the guest that dials it is whichever is serving tonight. The fallback folder is
	// the agent's own directory, so the agent makes it; any other folder is the person's, and is
	// never created here.
	if cfg.BackupDir == defaultBackupDir {
		if err := os.MkdirAll(cfg.BackupDir, 0o700); err != nil {
			logf("backup store: %v", err)
		}
	}
	if cfg.BackupDir != "" && cfg.stateDir() != "" && cfg.readBackupRecord().Folder != cfg.BackupDir {
		// Remembered, so that turning the backup off and on again comes back to this folder.
		if err := cfg.updateBackupRecord(func(r *backupRecord) { r.Folder = cfg.BackupDir }); err != nil {
			logf("backup: could not remember the folder: %v", err)
		}
	}
	// The cloud seam, built before the network rather than after the guest: none of it depends on
	// a guest (CloudClient is Register/Report/ReportMetrics; Resolve needs only this node's name,
	// role and zone), and a degraded node needs its voice. A host whose own network is fine but
	// whose selected device cannot carry the guest's L2 waits in awaitNetwork, and the report path
	// must not sit behind that wait. Resolve registers with the cloud and caches the Assignment
	// once at boot, or cold-boots from the cache during a cloud/WAN outage (degrade-to-local;
	// identity is never a boot dependency); nil rep = standalone, and the resolved tenant is
	// tagged onto every report. A first boot reaches this with nothing cached, and Register as its
	// very first call is right: a node that cannot run a guest yet is still a node the fleet
	// should know exists. The casa name service's node half is built whether or not this node is
	// managed: a household claims its name from its own page, and the runner's state (a key, a
	// claim) is pet state loaded here, once, for every channel session the loop below opens.
	cs := cfg.newCasaRunner(cloud.NewCasa(cfg.CasaURL, cfg.CasaWorkerURL))
	var rep cloud.CloudClient
	if cfg.ControllerURL != "" {
		rep = cloud.NewHTTP(cfg.ControllerURL, cfg.ControllerToken)
	}
	// The node tells the cloud its IANA zone at registration, so its home can be
	// given an update window in local time. "" when the host does not say -- the cloud then
	// cannot schedule this home and treats that as a fault, which is the honest outcome.
	assignment := cloud.Resolve(ctx, rep, cfg.AssignmentCache,
		api.NodeInfo{NodeName: cfg.Node, Role: cfg.Role, Timezone: localTimezone("/")}, logf)
	// The host's side of the guest's L2 -- and the substrate fork, derived here from what the
	// selected device turns out to be. After READY on purpose (awaitNetwork says why), and it can
	// block indefinitely on a node with no usable device, which is the point: waiting degraded and
	// answerable beats exiting and leaving nothing to ask.
	dg := &degraded{rep: rep, tenant: assignment.Tenant}
	cfg, err := cfg.awaitNetwork(ctx, local, dg, logf)
	if err != nil {
		return nil // ctx cancelled while waiting for a network device -- a clean shutdown
	}
	// The backup store, from here and not above: its addresses are the ones awaitNetwork
	// numbered this node with. A first start has none on record until then, and a store started
	// without them returns at once -- no backup for the agent's whole life.
	go serveBackupStore(ctx, cfg.backupFolder, cfg.backupCandidateDir, cfg.hostNodeIP(), cfg.backupStoreKey, logf)
	// tether, for a Zigbee stick in this machine, from here for the same reason: what its config
	// says is this node's interface and address.
	go cfg.startTether(ctx, logf)
	// The disks this node runs on, there before anything attaches them (disks.go): the install
	// made them, and a start never does. One missing holds the start here, answering the door,
	// until its drive is back.
	if err := cfg.awaitDisks(ctx, local, logf); err != nil {
		if ctx.Err() != nil {
			return nil // asked to stop while waiting for a disk -- a clean shutdown
		}
		return err
	}
	// A resize of the data volume a restart interrupted (storageresize.go): read before the first
	// bring-up, which asks it whether the disk it is about to launch over is part-way grown.
	cfg.resize = newResizer(cfg.stateDir(), logf)
	// A move of a disk a restart interrupted (storagemove.go): what it left is tidied once the VM
	// runs.
	cfg.move = newMover(cfg.stateDir(), logf)
	// The flock's lease, on a substrate where the host holds it (lease.go): before bring-up, which
	// asks it for the address to push.
	cfg.lease = cfg.newVIPLeaser()
	cfg.moved = newAddressWatch(cfg.stateDir())
	cfg.hosts = &hostsFile{path: hostsPath()}
	// A node that spent time degraded re-resolves its identity, in place. The first Resolve above
	// ran while this node may have had no path to the cloud at all, so it fell back to the cache
	// (possibly an empty one on a first boot); re-asking now that a network exists is what makes
	// the tenant on every later report the real one.
	// ⚠️ In place rather than by restarting, which looks smaller and is not: the only way to make
	// systemd restart us is to exit non-zero, which records `Failed with result 'exit-code'`
	// against a unit that did exactly what it was asked -- a false fault.
	if dg.waited {
		logf("network: a device is available again; re-resolving this node's identity")
		assignment = cloud.Resolve(ctx, rep, cfg.AssignmentCache,
			api.NodeInfo{NodeName: cfg.Node, Role: cfg.Role, Timezone: localTimezone("/")}, logf)
	}
	// Is this the LAN we were on last time? Asked here, before anything overwrites the record, and
	// acted on after the notifier exists. An operator who moved the box and set BRIARD_NIC is the
	// only way a node legitimately reaches a different subnet (we never do it on our own), and
	// what that invalidates is the collision check behind this node's drawn system subnet, which
	// nothing else would ever notice.
	movedLAN := cfg.net != nil && nic.Compare(cfg.recordedNetwork(), nic.Read(ctx, cfg.net.Parent)) == nic.Elsewhere
	// The guest binding every act on the VM drives -- an OS update, a rescue, a reboot (osUpgrade): a
	// guest.Manager for the health-gated phases, plus the VM handle the reboot path needs. guestCfg
	// is hoisted so the binding can rebuild the Manager on a fresh connection.
	guestCfg := guest.Config{
		HealthURL: cfg.HealthURL,
		// The gate resolves its own probe target per call, for the same reason the observe
		// loop does: under DHCP the address is acquired inside the guest, and this gate is a
		// rollback trigger — probing a stale address does not fail loudly, it reverts a
		// healthy node.
		VIPDev:         cfg.VIPDev,
		Diskless:       cfg.Diskless,
		Resource:       cfg.Resource.Name, // what OSReady asks about this node
		ReactorSnippet: cfg.ReactorSnippet,
		// Required for the Manager's step-by-step lines to reach the journal: with no Logf,
		// NewManager installs a no-op, and every "enter maintenance / quiesce / health-gate
		// tripped" line is discarded while looking, in the source, like observability.
		Logf: logf,
	}
	// The recovery ladder's state, for one agent lifetime: a guest that never spoke at bring-up
	// and one that stops speaking later are the same incident book.
	var recovery guestRecovery
	var mgr *osUpgrade
	g, client, err := cfg.bringUp(ctx, cfg.guestSpec(), logf)
	// Before the error is looked at: an emulated guest is the one most likely to overrun its budget.
	tellEmulated(ctx, platform.Adopt(cfg.guestSpec()), n, logf)
	if err != nil {
		// Asked to stop before the guest was up. A cancellation is the shutdown this agent was told
		// to perform, not a failure of it, the distinction drawn the same way as in the observe loop
		// below. Without it a `systemctl restart` landing during bring-up reaches main's log.Fatalf,
		// and systemd records `Failed with result 'exit-code'` against a unit that did exactly what
		// it was asked: a false fault in the first place anyone looks. The context is asked, not the
		// error: the cancellation arrives wrapped in guestfirmware.ErrChannelDown (a different
		// sentinel from errNoChannel), and "were we asked to stop?" needs no wrapping discipline
		// from anything below. Logged rather than swallowed: the error still says how far bring-up
		// had got.
		if ctx.Err() != nil {
			logf("shutting down during bring-up: %v", err)
			return nil
		}
		if !errors.Is(err, errNoChannel) {
			return err
		}
		// The guest never spoke, and that is the ladder's case, not an exit. Exiting looks like a
		// clean give-up and is not, for a guest that is alive and dead inside: the next agent
		// adopts the same qemu, and a clean exit is a normal stop to systemd (Restart=on-failure)
		// and to the SCM alike, which stays down. So the ladder, with no prior client: it
		// relaunches a stopped unit at once, waits the window for a mute one and power-cycles it,
		// tells the household why, and answers the door meanwhile.
		logf("the guest never answered during bring-up (%v); the recovery ladder has it", err)
		mgr = newOSUpgrade(cfg, platform.Adopt(cfg.guestSpec()), nil, guestCfg, logf)
		if client, err = cfg.recoverAnswering(ctx, local, mgr, &recovery, n, logf); err != nil {
			return nil // ctx cancelled while recovering — a clean shutdown
		}
		g = mgr.vm
	} else {
		mgr = newOSUpgrade(cfg, g, client, guestCfg, logf)
	}
	defer client.Close()
	// ...and kept from here on: the renewal outlives any one guest, like the lease it keeps.
	go cfg.lease.run(ctx, logf)
	// No `defer g.Stop()`: an agent restart must be transparent to the guest, and the
	// node's shutdown powers it off cleanly (stop.go), never kills it. The VM's forced destroy
	// (Stop) is only ever the fallback when a clean stop fails: on the recovery ladder, a rescue,
	// and an image rollback.

	// Remote reach: bring the overlay up after convergence. It's off the
	// failover-critical path, so a failure warns but never fails bring-up -- LAN
	// operation is unaffected. Enrollment is idempotent (netbird `up` on an already-
	// enrolled node just reconnects).
	if cfg.Overlay != nil {
		if id, err := cfg.Overlay.EnrollNode(ctx, api.EnrollRequest{NodeName: cfg.Node}); err != nil {
			logf("overlay bring-up failed (non-fatal): %v", err)
		} else {
			logf("overlay up: name=%s addr=%s", id.Name, id.Address)
		}
	}

	// Every node with a guest gets the binding above, not only one running an app: gated on
	// `cfg.hasApp()`, `up` would be nil on a zero-app node (the shipped state and the whole free
	// tier) and its OS could not be updated. The OS is a property of the node; what happens to run
	// on top of it cannot decide whether the node can be updated.
	//
	// Redundancy alerting: a data node warns when it loses a replica connection while still
	// serving. A witness / single-node cluster has no redundancy signal.
	var alerter *redundancyAlerter
	if cfg.Role != model.RoleDiskless {
		if peers := len(cfg.Resource.Peers) - 1; peers > 0 {
			alerter = newRedundancyAlerter(n, cfg.Node, peers, logf)
		}
	}

	// This node is on a different network than it was. The system subnet was drawn against the
	// collision landscape of the old one, so that check is now stale, and it is not ours to fix:
	// the subnet is flock-scoped, and re-drawing it here would break a peer still holding the old
	// one. So the node says so and keeps serving. Acted on here rather than at the comparison
	// above because this is where a notifier exists to say it with.
	if movedLAN {
		logf("network: this node is on a different network than the one it last served on")
		cfg.checkMovedLAN(ctx, n, logf)
	}
	// ...and now the LAN is recorded: after bring-up, so a fingerprint of a network we never
	// actually served on cannot teach the next re-parent decision something unverified.
	cfg.recordNetwork(ctx, logf)
	// What building a Windows bridge cost the household's NIC, said once if it matters (fastnic.go).
	cfg.checkFastNIC(ctx, n, logf)
	// An update this agent replaced and then got back from -- a candidate that did not start, a
	// release refused on this host -- could not report it: the run has no notifier. It left one
	// line, and the agent that came back after the revert says so. Taken once.
	if release, reason, ok := layout.TakeFailure(); ok {
		escalate(ctx, n, logf, "briard-agent", "host bundle update", release, afterRolledBack, errors.New(reason))
	}
	// The one degradation the alerter above cannot report, because the same condition is what stops
	// it being built: a guest replicating to peers this host has no record of. Checked once, here,
	// now that both the channel and the notifier exist — see warnIfMeshForgotten.
	cfg.warnIfMeshForgotten(ctx, client, n, logf)
	// Roll this node's per-cycle resource samples into hourly aggregates and upload
	// them up the cloud seam (never raw). Only a node with apps reporting to a cloud has
	// dashboard metrics (volume/load); a witness or standalone node has none, so the
	// aggregator stays nil and observe skips the upload. Built once here so it survives the
	// reconnect loop (like the alerter).
	var agg *metricsAggregator
	if rep != nil && cfg.hasApp() {
		agg = newMetricsAggregator(cfg.MetricsWindow, logf)
	}

	// The admin door is already listening (above, before the network) and hands directives to
	// `local`. Like it, everything below is started once and outside the re-dial loop, so a bounced
	// guest channel takes none of it down and never re-announces a standing state.
	//
	// The guest chain's nightly timer -- a standalone node converging its OS to stable through
	// the same door; it schedules nothing on a managed or paired node.
	go cfg.announceOSUpdates(ctx, n, logf)
	// The briard chain's nightly has no such door: its timer starts the frozen
	// update unit directly, so a failed run's verdict reaches nobody. This watches that unit and
	// tells the household when this node has stopped updating.
	go cfg.watchUpdates(ctx, n, logf)
	go cfg.watchNdis(ctx, n, logf)
	// The guest's admin port feeds the same channel: a directive the household pressed a button
	// for in the dashboard arrives here exactly as one the operator typed.
	go serveAdminPort(ctx, cfg.AdminPortSock, local, asks, logf)

	// Observe with reconnect. The guest agent serves one connection then exits (systemd restarts
	// it), and the Conn closes the channel when the guest leaves several calls unanswered at their
	// deadlines within a minute (its liveness rule); either way observe returns ErrChannelDown and
	// we re-dial + re-handshake rather than go blind. A warm guest just re-attaches and observe
	// resumes; one unreachable past the recovery window gets its VM restarted, indefinitely at a
	// slow cadence, and the household is told once per incident (guestrecover.go). A cancelled
	// ctx is a clean shutdown.
	//
	// Terminal outcomes live here, not in observe: observe returns on a dead channel, taking
	// anything held in its frame with it, and an OS upgrade always bounces the channel (it
	// restarts the guest). Held there, the outcome that most needs reporting would be the one
	// guaranteed lost, and the controller, still seeing the directive in flight, would re-deliver
	// it. The observed-state backstop cannot cover the gap either: it closes a directive when the
	// reported system matches the target, precisely what a rolled-back upgrade does not do, so a
	// broken release would loop deterministically.
	var pendingOutcomes []api.DirectiveOutcome
	cfg.acts = newActLane() // outlives any one observe(), like pendingOutcomes: an act spans a channel bounce
	cfg.healthy = new(atomic.Bool)
	cfg.held = new(atomic.Pointer[string])
	// A stop ends between acts: from here the loop and its acts run until the stop and the act in
	// flight have both happened, and no act starts once the stop has (acts.go, stopAfter).
	ctx = cfg.acts.stopAfter(ctx, logf)
	cfg.sleep = &sleepAlerter{read: lastSleep, lid: lidAction, shutDown: fastStartup}
	for {
		cfg.acts.holding(client) // what an act whose channel died carries on over (follow)
		served := time.Now()
		err := cfg.observe(ctx, client, mgr, alerter, n, rep, cs, agg, assignment.Tenant, local, &pendingOutcomes, logf)
		if ctx.Err() != nil {
			return nil
		}
		if !errors.Is(err, guestfirmware.ErrChannelDown) {
			return err // observe only returns nil (handled above) or ErrChannelDown
		}
		// How long the channel that just died had been up is the only evidence available for
		// whether this is a new incident or the same guest failing again, and it has to be
		// taken here — recover() is called once per drop and cannot see the stretch before it.
		recovery.served(time.Since(served))
		logf("control channel down (%v); reconnecting", err)
		_ = client.Close()
		// A relauncher in flight killed this channel on purpose (acts.go): an OS update, a
		// config change, a pairing, a rescue stop the guest and bring it back. Wait for it,
		// then adopt what it re-established -- climbing the ladder here would reboot the VM
		// it is halfway through replacing. Nothing in flight is the other case: a guest that
		// went away on its own, which is what the ladder is for.
		if kind, done, ok := cfg.acts.relaunching(); ok {
			logf("control channel replaced by a %s in flight; waiting for it", kind)
			select {
			case <-done:
			case <-ctx.Done():
				return nil
			}
		}
		// An OS upgrade that rebooted the guest has already re-established the
		// channel on its way through, so adopt that one rather than dial. Dialling would not
		// merely duplicate it: the guest agent serves a single connection at a time, so a
		// second dial would block until this one was dropped.
		if mgr != nil && mgr.channel() != client {
			client = mgr.channel()
			logf("adopting the channel the upgrade path re-established")
			continue
		}
		// Wait for the guest to come back, and restart its VM if it does not. Rebinding the
		// Manager is part of the swap the recovery owns — a reboot replaces the channel and the VM
		// together, so Run cannot rebind to a fresh channel without also being told about a
		// fresh VM. The door is answered meanwhile: observe is not running, and nothing else
		// reads it.
		client, err = cfg.recoverAnswering(ctx, local, mgr, &recovery, n, logf)
		if err != nil {
			return nil // ctx cancelled while recovering — clean shutdown
		}
	}
}

// guestSpec describes this node's guest VM. It is derived from cfg (and the host's RAM, for the
// ceiling it may grow to), so any launch -- a reboot, a recovery, an image swap -- rebuilds it
// identically. A guest that grew boots back at the one size every launch boots at (memory.go).
//
// On a wireless parent both tapped NICs carry the parent's MAC, the one an access point carries for
// the station, and launch as ipvtap. Read off cfg.net, the live substrate, rather than off the
// config, so a re-parent between Wi-Fi and wire relaunches the guest the new substrate needs.
func (cfg Config) guestSpec() platform.QEMUSpec {
	s := cfg.baseGuestSpec()
	if cfg.net != nil && cfg.net.Ipvtap {
		mac := parentMAC(cfg.net.Parent)
		s.NetMode, s.SystemMAC, s.ServiceMAC = platform.NetIpvtap, mac, mac
	}
	return s
}

// parentMAC reads dev's MAC. "" when unreadable, which leaves qemu its default -- a guest that
// cannot reach the LAN, where a wrong guess would be one that reaches it as somebody else.
func parentMAC(dev string) string {
	i, err := net.InterfaceByName(dev)
	if err != nil {
		return ""
	}
	return i.HardwareAddr.String()
}

func (cfg Config) baseGuestSpec() platform.QEMUSpec {
	s := platform.QEMUSpec{
		Binary:        cfg.QEMUBinary,
		DataDir:       cfg.QEMUDataDir,
		Accel:         cfg.Accel,
		CPUModel:      cfg.CPUModel,
		MemoryMB:      cfg.MemoryMB,
		MaxMemoryMB:   guestMemoryCeilingMB(reportcard.MemTotalMB()),
		Cores:         cfg.Cores,
		DiskImage:     cfg.GuestImage,
		DataDisk:      cfg.dataDisk(),
		StateDisk:     cfg.stateDisk(),
		MachineUUID:   deriveUUID(cfg.Node),
		ControlSock:   cfg.ControlSock,
		AdminPortSock: cfg.AdminPortSock,
		QMPSock:       cfg.QMPSock,
		ServiceTap:    cfg.ServiceTap,
		// The service NIC carries the VIP and nothing else, so its MAC is the VIP's identity --
		// flock-scoped, not node-scoped (see Config.FlockID). The DRBD and witness NICs stay
		// node-derived: those must differ per node or the NICs collide and ARP never resolves.
		ServiceMAC: cfg.serviceMAC(),
		SystemTap:  cfg.SystemTap,
		SystemMAC:  deriveMAC(cfg.Node, "sys"),
		WitnessTap: cfg.WitnessTap,
		WitnessMAC: deriveMAC(cfg.Node, "wit"),
		NetMode:    cfg.NetMode,
		NetWrapBin: cfg.NetWrapBin,
		SerialLog:  cfg.SerialLog,
		// qemu's own output: the journal under systemd (""), a file under a manager that keeps none.
		UnitLog: guestUnitLog,
	}
	// The guest has no card this host reaches it on, so qemu lets it in at the guest's node IP: to the
	// reboot gate, the one port of the guest's this host opens (gateprobe.go).
	if cfg.NetMode == platform.NetNdis {
		s.ForwardAddr, s.ForwardPort = cfg.guestNodeIP(), deadman.GatePort
	}
	return s
}

// logAcceleration records, once per bring-up, which accelerator this guest actually got, asking
// QEMU (`query-accelerators`) rather than trusting the argv, because Accel is a fallback list and
// the fall back to emulation is silent. It exists for a question asked later: "why is this node
// slow?". Emulation is a supported configuration, not a fault (a host with no virtualisation
// extensions still gets a working briard, which is the point of the tcg fallback), so nothing
// fails; with this line the answer is in the journal from the first boot, and on Windows the
// household is told (tellEmulated). The healthy case is logged too, deliberately, naming
// the accelerator rather than saying "accelerated": a reader who cannot tell "accelerated" from
// "the check never ran" is no better off than with silence, and on a host with more than one
// hypervisor available, which one won is the interesting half.
//
// ⚠️ Not `query-kvm`: it is KVM-shaped, so a WHPX guest reads as emulated, and its `present`
// field says whether KVM is compiled into the binary, not anything about the host. QMP cannot
// tell "no virt extensions" from "/dev/kvm unreadable", so the warning names both and leaves the
// prediction to the install-time report card's virt-flags advisory, which asks the host
// directly: that one is a prediction about a host, this is an observation about a running VM.
// Never fatal: a guest that boots and serves is not made worse by an unanswered question about
// its accelerator.
func logAcceleration(ctx context.Context, g *platform.Guest, spec platform.QEMUSpec, logf func(string, ...any)) {
	if spec.QMPSock == "" {
		return // no monitor to ask (the tests that launch without one); not a finding
	}
	cpu := spec.CPUModel
	if cpu == "" {
		cpu = "qemu default"
	}
	accel, err := g.Accelerator(ctx)
	switch {
	case err != nil:
		logf("could not ask qemu which accelerator is in use (%v); accel was requested as %q", err, spec.Accel)
	case accel != platform.AccelTCG:
		logf("guest accelerated by %s (accel=%q cpu=%q)", accel, spec.Accel, cpu)
	default:
		// Spelled out at length because the reader of this line is, by construction, someone
		// who did not know it applied to them.
		logf("WARNING: this guest is EMULATED, not accelerated — qemu fell back to TCG. "+
			"Either this host has no virtualisation extensions available (check the firmware, or "+
			"nested virt if this host is itself a VM), or it has them and qemu could not use them "+
			"(check /dev/kvm permissions and that the kvm module is loaded). "+
			"It runs correctly but roughly an order of magnitude slower, and disk/crypto-heavy work "+
			"(sha256, TLS, checksums) suffers most. Requested accel=%q cpu=%q. "+
			"This is a supported configuration and nothing fails: start any performance question here.", spec.Accel, cpu)
	}
}

// errNoChannel reports that the guest never spoke: qemu never bound the control socket, a
// launched guest never answered the handshake, or an adopted guest's agent never re-served,
// before the bring-up budget ran out. It is kept distinct from a bring-up *failure* because the
// two deserve opposite treatment — a guest that never spoke is the recovery ladder's case (Run
// enters it rather than exiting: a stopped unit is relaunched, a mute one waited for and then
// power-cycled, and the household told why), whereas a bring-up that got as far as speaking to
// the guest and then failed is a real error the caller must report and act on.
var errNoChannel = errors.New("host: control channel never came up")

// bringUp takes the guest from nothing to converged: launch it (or re-adopt one that outlived an
// agent restart), establish the control channel, apply the runtime identity the image does not
// carry, and converge DRBD. It is one call because a reboot has to redo all of it: a guest back
// from a reboot is the image's baked `guest` again, with unaddressed NICs (SetHostname and
// ConfigureNet are applied at runtime and never baked), so a relaunch that re-established only
// the control channel would leave DRBD unable to match its `on <name>` stanzas. Every step here
// is idempotent precisely so it can be re-driven, which is also why re-adopting an
// already-converged guest costs nothing.
//
// On success the client is live and the caller owns closing it. On any error it is closed
// here, and the guest is left running: bring-up failing is not grounds to destroy a VM (the
// self-fence is a separate, explicit decision).
func (cfg Config) bringUp(ctx context.Context, qspec platform.QEMUSpec, logf func(string, ...any)) (*platform.Guest, *guestagent.Client, error) {
	// Launch the guest as a transient unit (systemd on Linux, a named job object on Windows), or
	// re-adopt one already running. The guest's lifecycle is decoupled from the agent's, so an
	// agent restart (e.g. a self-update) leaves qemu serving; the restarted agent finds it active
	// and re-adopts over the persisted control socket instead of booting a second VM. The budget
	// bounds the whole launch -> converge phase, the launch itself included: the calls that start
	// the VM must not run under the caller's unbounded context, and it is what lets the watchdog
	// lease cover all of bring-up rather than only its tail.
	bringup, cancel := context.WithTimeout(ctx, cfg.BringUpBudget)
	defer cancel()
	// The watchdog rides this operation's own budget: pings until bring-up finishes (the cancel
	// above) or overruns it. See beat.go for why the lease is the budget rather than a flag.
	cfg.beat.Lease(bringup)

	var g *platform.Guest
	adopted := platform.Running(bringup, qspec)
	if adopted {
		logf("re-adopting running guest (%s)", platform.GuestUnit)
		g = platform.Adopt(qspec)
	} else {
		var err error
		cfg.renewNdis(bringup, logf)
		// A data disk a grow left part-way is cut back first, so the guest opens the size it had or
		// the size it goes to, none between (storageresize.go). A fill in flight waits for the launch.
		launched := cfg.cutBackHalfGrownDisk(logf)
		g, err = platform.Launch(bringup, qspec)
		launched()
		if err != nil {
			return nil, nil, fmt.Errorf("host: launch guest: %w", err)
		}
		// A fresh launch is the one moment no qemu of ours runs from any tree but the one just
		// launched: collect the bundles neither link names (PruneQEMUTrees says why
		// here and only here). Best-effort -- disk space, never bring-up, is what it protects.
		if removed, err := selfupdate.New(cfg.UpdateBase, cfg.UpdateRunDir).PruneQEMUTrees(); err != nil {
			logf("pruning old qemu trees: %v", err)
		} else if len(removed) > 0 {
			logf("pruned old qemu trees %v", removed)
		}
		// ...and the guest bundle trees, the same way.
		if removed, err := selfupdate.New(cfg.UpdateBase, cfg.UpdateRunDir).PruneGuestTrees(); err != nil {
			logf("pruning old guest bundle trees: %v", err)
		} else if len(removed) > 0 {
			logf("pruned old guest bundle trees %v", removed)
		}
	}

	// The node's storage spec, rendered by the host because storage policy is the host's. A spec
	// this host cannot build stops bring-up here, before the guest is asked to do anything, rather
	// than inside a unit whose only report is an exit code.
	//
	// The membership this node is in, re-read at every bring-up and not only at the agent's start:
	// a topology transition records the mesh and reboots the guest in the same agent process, so
	// the bring-up that follows must read what was just recorded, not what Run restored an hour
	// ago. The same holds for a recovery relaunch: a guest power-cycled by this process after a
	// runtime pairing must come back on the recorded mesh, not start-up's.
	if spec, res, ok := cfg.cachedMesh(logf); ok {
		cfg.Resource, cfg.Mesh = res, spec
	}
	// A joiner never seeds, on any boot. FreshInit is "am I the first peer" of the mesh the
	// environment described -- true on every node that was installed alone, which is every
	// node. The recorded mesh says which of those joined blank, and that node must never
	// declare itself UpToDate: the row that would (no metadata, LVs existing) is exactly the
	// one a wiped re-joiner reaches.
	freshInit := cfg.FreshInit && !cfg.Mesh.Join
	storage, err := cfg.StorageSpec(cfg.Resource, cfg.Diskless, freshInit)
	if err != nil {
		return nil, nil, fmt.Errorf("host: %w", err)
	}
	// The one-shot convert intent, asserted by an unpair and spent by the bring-up
	// that carries it (cleared below, once converged).
	if word := cfg.convertIntent(); word != "" {
		storage.Resource.Convert = word
		if err := storage.Validate(); err != nil {
			return nil, nil, fmt.Errorf("host: convert intent %q: %w", word, err)
		}
		logf("storage: carrying the one-shot convert intent %q into this bring-up", word)
	}
	spec := guestagent.BringUpSpec{
		Storage:  storage,
		Promoter: cfg.Promoter,
		// The guest's /run is tmpfs, so a reboot took the installed apps' units with it while the
		// host's cache kept the manifests. Re-rendered and their images warmed here, before the
		// chain starts, so a node -- a standby included -- is warm before it promotes;
		// briard-apps starts the apps from the volume once the mount exists.
		AppUnits:  cfg.AppRendered.Files,
		AppImages: cfg.AppRendered.ImageRefs,
	}
	// Establish the control channel. On a fresh launch, dial patiently until qemu binds the
	// socket (dialControl): a "connection refused" before then is a guest still starting, not a
	// fault. On a re-adopt, the prior host's disconnect bounced the in-guest agent (it serves one
	// connection then exits, systemd restarts it), so the handshake must retry with a bounded
	// per-attempt deadline until the guest re-serves — a single blocking handshake would eat the
	// whole bring-up budget. reconnect() is exactly that retry loop. Either way, a channel that
	// never comes up within the budget is errNoChannel, the ladder's case.
	var client *guestagent.Client

	if adopted {
		if client, err = reconnect(bringup, cfg.ControlSock, logf); err != nil {
			return nil, nil, fmt.Errorf("%w: %w", errNoChannel, err)
		}
	} else {
		conn, derr := dialControl(bringup, cfg.ControlSock)
		if derr != nil {
			return nil, nil, fmt.Errorf("%w: %w", errNoChannel, derr)
		}
		client = guestagent.NewClient(conn)
		// Handshake first: learn the verb set this guest serves and the bundle it runs,
		// before sending any real verb. It refuses nothing -- an undressed guest advertises
		// the firmware's five names, which is how the dress below knows to happen at all.
		hello, herr := client.Handshake(bringup)
		if herr != nil {
			// The same silence as a socket that was never bound: qemu is up and the guest inside
			// it said nothing. Tagged so Run takes it to the ladder -- untagged, it is a
			// bring-up error, and Run exits on it.
			err = fmt.Errorf("%w: %w", errNoChannel, herr)
		} else {
			logf("guest bundle %q, %d capabilities", hello.Bundle, len(hello.Capabilities))
		}
	}
	// Dress the guest before any real verb, on both paths: a fresh boot starts as
	// firmware (its scratch is emptied at boot), and an adopt after a host commit is where the new
	// bundle meets a guest still running the old one. A push restarts the guest agent, so the
	// channel is re-established here and the rest of bring-up talks to the dressed guest.
	if err == nil {
		client, err = cfg.dressAndRejoin(bringup, client, logf)
	}
	// Say what the VM actually got, now that qemu is provably up. See logAcceleration.
	logAcceleration(bringup, g, qspec, logf)
	if err == nil {
		// Rename the guest to this node first: DRBD matches the running hostname against
		// the `on <name>` stanzas, so create-md fails until the (baked "guest") image is
		// renamed to cfg.Node. Then address the system NIC -- DRBD binds/connects on it,
		// so it must be up before drbd@<res>.target starts.
		err = client.SetHostname(bringup, cfg.Node)
	}
	// The household's timezone, for what the guest renders for people. Every bring-up, because the
	// guest's /etc forgets it with the boot; it warns rather than fails (pushTimezone).
	// The drive's password beside it, on the same terms (pushDriveAccount).
	if err == nil {
		pushTimezone(bringup, client, localTimezone("/"), logf)
		pushDriveAccount(bringup, client, cfg.driveKey, logf)
	}
	// The service address: the household's if it named one, else -- on a single-anchor substrate --
	// the lease the host holds for the flock, asked for before the guest is told (lease.go). A fresh
	// guest holds nothing yet, which is what lets the host DISCOVER.
	vipAddr, hostLeases := cfg.vipAddr(), false
	if err == nil && cfg.net != nil && vipAddr == "" {
		vipAddr = cfg.lease.acquire(bringup, *cfg.net, !adopted, logf)
		hostLeases = cfg.lease.active()
	}
	// Before the guest takes them: briard-ndis lets nothing through to an address it was not told of.
	cfg.tellNdis(logf)
	// Configure the guest's NICs when a system NIC is given -- which is every installed node,
	// lone ones included: eth1 carries this node's node IP, the one address anything uses to
	// reach it, and DRBD binds there -- or a VIP device or address is (then ConfigureNet records
	// VIP_DEV/VIP_ADDR and skips addressing).
	if err == nil && (cfg.SystemDev != "" || cfg.VIPDev != "" || vipAddr != "") {
		err = client.ConfigureNet(bringup, guestagent.NetConfig{
			Dev: cfg.SystemDev, CIDR: cfg.SystemCIDR, VIPDev: cfg.VIPDev, VIPAddr: vipAddr, VIPLease: hostLeases,
			PrivDev: cfg.privDev(), PrivVia: cfg.privVia(), PrivCIDR: cfg.WitnessCIDR, PrivHostIP: cfg.hostNodeIP(),
			PodSubnet:   cfg.PodSubnet,
			PrivHostMAC: cfg.privHostMAC(bringup, logf),
			// The same MAC the macvtap substrate pins host-side at launch, derived the same way
			// from the same seed -- so the two substrates present the identical L2 identity and
			// only differ in who creates the device holding it.
			VIPParent: cfg.VIPParent, VIPMAC: cfg.serviceMAC(),
			VIPRouter: cfg.vipRouter(bringup),
		})
	}
	// ...and the host's own path back to it. The guest just installed its half; this is the
	// mirror, and it is what makes the node IP mean the same thing from outside the guest as
	// from inside it. Warn rather than fail: a host that cannot reach its own guest is degraded
	// (the ladder reads an unreachable reboot gate as "no opinion" and proceeds, gateprobe.go),
	// not broken, and the rest of bring-up is what the household actually needs.
	if err == nil {
		if rerr := cfg.setNodeRoute(bringup, platform.SetNodeRoute); rerr != nil {
			logf("node route: %v -- this host cannot reach its guest at %s", rerr, cfg.guestNodeIP())
		}
	}
	// Put this anchor's host-side hop to the cloud witness back, if its mesh has one. Here, before
	// DRBD comes up and long before WaitQuorate, because a witness that is not reachable when quorum
	// is being counted is a witness that does not vote -- see restoreWitnessHop for why it is placed
	// at this point and why it warns rather than fails.
	if err == nil {
		cfg.restoreWitnessHop(bringup, client, platformWitness{}, logf)
	}
	// Hand the guest the flock's visible name, separately from addressing and separately from the
	// hostname above -- three identifiers, three calls, because that is what makes any one of them
	// changeable without the others. "" is a node with no minted name (every harness that names
	// the node itself): nothing is published rather than a guess.
	if err == nil && cfg.FlockName != "" {
		err = client.SetMDNSName(bringup, cfg.FlockName)
	}
	// What the installed apps are expected to hold, plugged before the chain starts them. Only
	// into a guest just launched: one that was running holds what it grew to or gave back since,
	// and that is the fact.
	if err == nil && !adopted {
		cfg.plugAppMemory(bringup, readHostMemory(), g.MemoryMB, addGuestMemory(g, client, logf), logf)
	}
	if err == nil {
		err = client.BringUp(bringup, spec)
	}
	if err == nil && len(spec.Promoter) > 0 {
		// A data node converges when quorate: the promoter then makes exactly one of them
		// Primary and runs the chain (storage, VIP, apps), the rest settle Secondary. Gating on
		// quorate (not Primary) is what lets a multi-node cluster's secondaries
		// converge instead of hanging. A witness has no promoter -- it just comes up.
		err = client.WaitQuorate(bringup, cfg.Resource.Name, guestagent.DefaultPollInterval)
	}
	if err != nil {
		_ = client.Close()
		return nil, nil, fmt.Errorf("host: bring-up: %w", err)
	}
	// The intent was spent by the bring-up that just converged; a bring-up that failed
	// above left it for the next one, which is the retry a re-delivered removal relies on.
	if err := cfg.clearConvertIntent(); err != nil {
		logf("storage: could not clear the spent convert intent (%v); the next bring-up will carry it again, harmlessly", err)
	}
	// The volume exists and is open by now, so if this node is encrypted its header is final.
	// Once, beside the volume, and never fatal.
	backupLUKSHeader(qspec.DataDisk, logf)
	logf("CONVERGED node=%s role=%s", cfg.Node, cfg.Role)
	return g, client, nil
}

// reconnect re-dials the control socket and re-handshakes, retrying with backoff until it
// succeeds or ctx is cancelled. It recovers a bounced guest agent (it serves one
// connection then exits, and systemd restarts it) without disturbing a warm guest — the
// host just re-attaches. The first attempt waits one backoff so systemd has a moment to
// restart the agent. A guest that stays unreachable keeps us here until ctx ends; the caller's
// budget decides, and escalating to a VM restart is the recovery ladder's (guestrecover.go).
func reconnect(ctx context.Context, sock string, logf func(string, ...any)) (*guestagent.Client, error) {
	backoff := time.Second
	for attempt := 1; ; attempt++ {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(backoff):
		}
		client, err := connectAndHandshake(ctx, sock)
		if err == nil {
			logf("control channel reconnected (attempt %d)", attempt)
			return client, nil
		}
		logf("reconnect attempt %d failed: %v", attempt, err)
		if backoff < 15*time.Second {
			backoff *= 2
		}
	}
}

// dialControl connects to the guest control socket, retrying until qemu binds it or ctx ends.
// The initial connection must be as patient as the mid-run reconnect: qemu may not have bound
// the socket yet when the agent dials, and a "connection refused" before then is not a fault.
func dialControl(ctx context.Context, sock string) (net.Conn, error) {
	backoff := 200 * time.Millisecond
	for {
		conn, err := net.Dial("unix", sock)
		if err == nil {
			return conn, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(backoff):
		}
		if backoff < 2*time.Second {
			backoff *= 2
		}
	}
}

// A reconnect's handshake is sent again on the same connection until something answers, every
// helloEvery for up to handshakeWindow. The guest agent exits on the EOF a host disconnect gives
// it, and a hello written into the port between that EOF and its close is lost with the port: the
// window is the handler it was finishing, under a second, and a thawed guest lands the first
// hello in it more often than not. Closing on the timeout and re-dialling looks equivalent and is
// not: it gives the fresh agent another EOF and another restart, and a thawed guest comes back
// only on the second to sixth attempt (~100 s, measured). Resending keeps the connection, so the
// agent that opens the port next reads the hello written for it and nobody restarts. A truly
// mute guest is given up on after the window, and the recovery ladder has it.
const (
	helloEvery      = 5 * time.Second
	handshakeWindow = 30 * time.Second
)

// connectAndHandshake dials the control socket and negotiates the protocol — the
// handshake both proves the channel is live and re-learns the (possibly restarted) guest's
// capabilities. Bounded so a mute guest doesn't hang the dial.
func connectAndHandshake(ctx context.Context, sock string) (*guestagent.Client, error) {
	conn, err := net.Dial("unix", sock)
	if err != nil {
		return nil, err
	}
	client := guestagent.NewClient(conn)
	giveUp := time.Now().Add(handshakeWindow)
	for {
		hctx, cancel := context.WithTimeout(ctx, helloEvery)
		_, err := client.Handshake(hctx)
		cancel()
		if err == nil {
			return client, nil
		}
		if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, guestfirmware.ErrChannelDown) || time.Now().After(giveUp) || ctx.Err() != nil {
			_ = client.Close()
			return nil, err
		}
		// Unanswered, on a connection nothing has answered on yet: send it again.
	}
}

// observe reads the node's status on a fixed cadence until ctx is cancelled or the control
// channel drops. A cancelled ctx is a clean shutdown (nil); a dropped channel returns
// ErrChannelDown so Run reconnects.
//
// pending is owned by Run, not by this call: an outcome collected here must survive the channel
// re-dial that an OS upgrade always causes, and a local would not.
func (cfg Config) observe(ctx context.Context, r guestReader, up upgrader, alerter *redundancyAlerter, n notify.Notifier, rep cloud.CloudClient, cs *casaRunner, agg *metricsAggregator, tenant string, local <-chan localRequest, pending *[]api.DirectiveOutcome, logf func(string, ...any)) error {
	t := time.NewTicker(cfg.StatusEvery)
	defer t.Stop()
	cs.newSession()            // a new channel may be a new guest: the page's casa view is pushed again
	cr := &certRequester{}     // node-side CSR handshake state, lives for the observe loop
	su := cfg.newSelfUpdater() // the trigger of the update unit below the agent
	revertAlerted := ""        // the refused guest bundle already alerted on (once per release)
	// The host's own route to the VIP its guest holds, over the private link -- the one address
	// macvtap hides from the machine running the guest and from nobody else. Lives for
	// the observe loop because it remembers what it installed; see viproute.go.
	vr := newVIPRouter(cfg.WitnessTap, cfg.VIPDev, cfg.guestNodeIP(), cfg.hostNodeIP())
	hl := newHostLAN()
	// How long the guest's L2 parent has been gone. Lives for the observe loop for
	// the same reason vr and the recovery counter do: "how long has this been true" is not a
	// question a single tick can answer.
	rp := &reparenter{}
	// The guest's link as last set to follow the household NIC's carrier (linkmirror.go). Lives
	// for the observe loop so each loop starts by setting it, which covers a fresh launch.
	lm := &linkMirror{}
	lc := cfg.linkChanges(logf)
	// Each app's newest ring member, for the hourly clock sample (clocksample.go). Lives for the
	// observe loop for the same reason rp does, and is checked against the ring itself whenever
	// this process's record is an interval old -- so an agent restart costs one listing per app
	// rather than a fresh member.
	ng := newClockSampler()
	// Which night the recorder was last checked (clocksample.go), for the same reason.
	dc := newDBChecker()
	// Which night was last backed up (backup.go), for the same reason.
	bs := newBackupScheduler()
	// When the files tier was last ticked (clocksample.go), for the same reason.
	ut := &filesTickScheduler{}
	// Whether a take of the guest's outbox is owed (outbox.go): from the start, since what the guest
	// spooled while no host listened rang for nobody.
	ob := &outboxCollector{owed: true, backup: bs, recorder: dc, files: ut}
	// When the data volume may next be looked at for a resize of its own (storageauto.go); same reason.
	ar := &autoResizer{}
	// How long the host's clock has gone unsynchronised; lives here for the same reason.
	ca := &clockAlerter{read: reportcard.NTPSynced}
	// How long each installed app has been down (alert.go); same reason.
	sa := &appAlerter{}
	// Whether a process of an installed app was killed for memory (alert.go); same reason.
	am := &appMemoryAlerter{}
	// How long each installed app has held more memory than its entry expects (alert.go); same reason.
	op := &appPeakAlerter{}
	// When the host disk holding this node's disks runs short (disks.go); same reason.
	da := &diskAlerter{read: reportcard.DiskFreeMB}
	// The health of the disks under this node's data (disks.go); same reason.
	sm := &smartAlerter{disks: reportcard.DataDisks, read: reportcard.ReadSMART}
	// When the guest needs more memory (memory.go); its clocks span cycles, so it lives here too.
	mg := &memoryGrower{}
	// ...and when it has memory to give back (memory.go); the same.
	ms := &memoryShrinker{}
	// ...and when, with the machine out of memory, an app is restarted for it (memory.go); the same.
	mr := &memoryReliever{}
	var memSizeNext time.Time // when to next ask the VM its size, to end a memory alert (below)
	// The last resource sample and when the next is due (resourcesEvery on a shipped node, below).
	res := &telemetry.NodeResources{}
	var resNext time.Time
	// The cloud calls in flight, off the loop (below): nil when none.
	var reporting chan reportResult
	var uploading chan uploadResult
	// The alert store generation the guest's copy was last taken at; none yet, this connection.
	alertsPushed := -1
	backupPushed := ""  // the page's backup view last pushed on this connection (backup.go)
	catalogPushed := "" // the page's catalog view, likewise (catalog.go)
	cycle := 0
	// Was this node Primary last cycle? The promotion edge is when what the volume says this node
	// runs can differ from what this host remembers installing -- see adoptVolumeApps. Starts
	// false, so a node that comes up already Primary reads the volume on its first cycle.
	wasPrimary := false
	// An install the volume holds staged and never committed is undone once this node serves
	// (undoPending); set at each promotion edge, cleared once nothing is pending or the undo started.
	undoDue := false
	// Every cfg.beat.Beat() below sits in front of one ctx-bounded call, and that is the whole
	// rule: the watchdog threshold is the longest gap between two pings, so a ping goes wherever a
	// gap would otherwise open. Not one ping per cycle: these calls carry 5s deadlines each, so a
	// slow-but-entirely-healthy iteration can run ~35s and would force a threshold four times
	// larger than it needs to be. A datagram costs nothing; a gap costs detection latency. See
	// beat.go.
	for {
		// How long the observe half of this iteration takes -- loop top to the status line, i.e.
		// every read the loop does before it acts. Logged on the status line so the soak's journal
		// carries it and a slow tick shows up without anyone looking for it.
		tickStart := time.Now()
		// The network checks, every netCheckTicks-th tick and the loop's first (network.go).
		if cycle%netCheckTicks == 0 {
			// The host's side of the guest's L2, re-asserted before anything is read over it.
			// Check-first and silent when nothing moved, which is every check on a host
			// nothing else touches -- but our system-subnet address can sit on a device
			// NetworkManager manages, and NM reconciles addresses on a connection's reactivation.
			cfg.beat.Beat()
			cfg.convergeNetwork(ctx, logf)
			// ...the private link's routes and pinned neighbour, which the kernel drops with the
			// tap (viproute.go), checked before the VIP route's reconcile below so it puts back
			// a dropped VIP route this same tick...
			cfg.restorePrivateLink(ctx, vr, platformLink, logf)
			// ...the LAN record's gateway MAC, if the bring-up could not read it (reparent.go)...
			cfg.completeNetworkRecord(ctx, logf)
			// ...and the harder question the same tick is the only place to ask: has the
			// parent gone away? qemu does not notice — it keeps running with a dead NIC, so the guest
			// is alive, healthy by its own account, and unreachable. Paced, because the repair costs
			// the household a guest restart; see reparent.go for what each tier is paying for.
			if dev, rel := rp.consider(ctx, cfg, time.Now(), logf); dev != "" {
				if err := cfg.reparent(ctx, up, n, dev, rel, logf); err != nil {
					logf("network: %v", err)
				} else if !cfg.net.Ndis {
					// The guest was restarted under us, so this channel is dead and the Manager
					// already holds the new one. Hand back the way an OS upgrade does and let Run
					// adopt it, rather than growing a second way to swap the channel.
					return guestfirmware.ErrChannelDown
				} else {
					*rp = reparenter{} // it goes on from the other card, which was never gone
				}
			}
			// ...and on Windows, the guest's link follows the household NIC's carrier, so the bridge
			// is down to Windows when that NIC is (linkmirror.go).
			cfg.beat.Beat()
			cfg.mirrorLink(ctx, lm, logf)
		}
		// The guest release this node runs, from the host's own record (currentSystem): the host
		// is the authority on which image its guest boots.
		cfg.beat.Beat()
		sys := cfg.currentSystem(ctx, r)
		cfg.beat.Beat()
		// The address, once. Every owner that wants it this cycle -- the health URL below, the
		// ipvtap copier, the host's route, the address watch, casa -- takes this one answer rather
		// than a round trip of its own on a channel that serves one at a time; a dead channel is
		// one failed read they all see the same way.
		cfg.beat.Beat()
		vip := cfg.readVIP(ctx, r)
		// Kept here, ahead of every return below: a guest that stopped answering holds no address,
		// and the drive must not be offered at one it held a tick ago.
		if cfg.held != nil {
			addr := wantVIPRoute(vip.cidr, vip.err)
			cfg.held.Store(&addr)
		}
		st, cl, probe, err := cfg.snapshot(ctx, r, vip, sys)
		// Ahead of the channel-down return, and that placement is the load-bearing part: a dead
		// channel is precisely when the local guest may have stopped serving and a peer may have
		// taken the VIP over, the case where a route left pointing at our own guest replaces a
		// working LAN path with a black hole. Reconciling here withdraws it; reconciling after the
		// return would keep it exactly when it is most wrong. The route deliberately takes the
		// cycle's raw answer, not the snapshot's health resolution, which prefers the configured
		// address when there is one: on a node that is not currently serving, that is an address
		// this guest does not hold. A route may only follow ground truth.
		cfg.beat.Beat()
		// On a wireless parent the guest's addresses are copied onto its ipvtap children first
		// (ipvtap.go). The lease's alert and any relaunch it needs ride the same tick (lease.go).
		cfg.ipvtap.tick(ctx, cfg, vip, r, logf)
		cfg.lease.tick(ctx, cfg.acts, up, n, logf)
		cfg.beat.Beat()
		vr.reconcile(ctx, vip, logf)
		hl.tick(ctx, cfg, vip, r, logf)        // and the guest's way to this machine, its mirror (hostlan.go)
		cfg.moved.tick(ctx, cfg, vip, n, logf) // a changed address, said once
		cfg.beat.Beat()
		cs.tick(ctx, r, vip, logf) // the household's name -- claim poll, address, certificate, the page's view
		cfg.beat.Beat()
		pushAlerts(ctx, r, n, &alertsPushed, logf)           // the page's copy of the alert store, when it moved
		cfg.pushBackupView(ctx, r, bs, &backupPushed, logf)  // the page's view of the backup, when it moved
		cfg.pushCatalogView(ctx, r, n, &catalogPushed, logf) // the page's view of the catalog, when it moved; the wishes' notices
		if errors.Is(err, guestfirmware.ErrChannelDown) {
			return err // channel dead -> Run re-dials; a verb error just reports degraded
		}
		// A cluster the guest did not answer for is not a cluster this node has left. A read
		// error -- a verb refused, or a deadline on a guest busy answering something else --
		// leaves cl empty, and empty reads as "not serving" to the promotion edge below, which
		// would take it for a demotion and then, on the next good read, for a promotion, and
		// re-read the volume for nothing. (The redundancy alerter ignores a non-quorate reading
		// on its own.) This cycle reports degraded and moves no edge on the state it did not get.
		known := err == nil
		// A node that has just promoted may be running apps it was never told about: converge
		// renders from the volume, so the volume -- not this host's memory -- is what
		// it is actually running. Read it once per promotion and re-derive this cycle's report, so
		// the first status the cloud sees from a new primary already names what it serves.
		if primary := cl.Serving(); known && primary != wasPrimary {
			if primary {
				cfg.beat.Beat()
				actx, acancel := context.WithTimeout(ctx, 10*time.Second) // a list and one manifest per app
				cfg.adoptVolumeApps(actx, r, logf)
				acancel()
				undoDue = true
				sctx, cancel := context.WithTimeout(ctx, 5*time.Second)
				st.Apps = cfg.appStatuses(sctx, r, true)
				cancel()
			}
			wasPrimary = primary
		}
		// This machine's own hosts file, once the apps are what the volume says and ahead of the
		// status line, which is what an install waits for before it prints the dashboard's address.
		cfg.hosts.tick(cfg, vip, time.Now(), logf)
		if undoDue && known && cl.Serving() {
			cfg.beat.Beat()
			i, ok := r.(appInstaller)
			undoDue = ok && !cfg.undoPending(ctx, i, logf)
		}
		// A resize of the data volume that a restart interrupted, or that stopped short, carries on
		// once this node serves (resumeResize): its last step needs the volume mounted.
		if known && cl.Serving() && cfg.resize.due(time.Now()) {
			cfg.beat.Beat()
			cfg.resumeResize(ctx, r, n, logf)
		}
		// What a move of a disk a restart interrupted left, deleted once the VM runs (tidyMove).
		if known && cfg.move.due(time.Now()) {
			cfg.beat.Beat()
			cfg.tidyMove(ctx, logf)
		}
		// The clock sample, once an interval per app, on the node that holds the
		// volume. Cheap on every other cycle: a time comparison and nothing else.
		cfg.beat.Beat()
		kctx, kcancel := context.WithTimeout(ctx, clockSampleBudget)
		cfg.consider(kctx, r, ng, cfg.Apps, cl.Serving(), time.Now(), logf)
		kcancel()
		// The guest's outbox, when a take is owed: at the start, after a ring, or after a take that
		// handed something over (outbox.go). Before the runs below, so a report the guest spooled
		// for an earlier session is recorded before tonight's run is asked for.
		cfg.takeOutbox(ctx, r, ob, time.Now(), n, logf)
		// The recorder check, once a night on the node that holds the volume: started in the guest's
		// background, its report taken from the outbox, so it never holds this loop (clocksample.go).
		cfg.checkRecorder(ctx, r, dc, cfg.Apps, cl.Serving(), time.Now(), logf)
		// The backup, once a night on the node that holds the volume, the same way (backup.go).
		cfg.backup(ctx, r, bs, cl.Serving(), time.Now(), n, logf)
		// The files tier, every five minutes on the node that holds the volume, the same way.
		cfg.tickFiles(ctx, r, ut, cl.Serving(), time.Now(), logf)
		// The data volume's own resizing, every cycle on a lone node: one short read, against the
		// tick's last measure of the volume's room (storageauto.go).
		cfg.autoResize(ctx, r, ut, bs, ar, cl.Serving(), time.Now(), n, logf)
		cfg.beat.Beat()
		st.Overlay = cfg.overlayStatus(ctx) // remote-reach signal (nil when no overlay)
		st.Tenant = tenant                  // tag the report with the assigned tenant
		// Resource telemetry is a soak leak-instrument, not product-health: it does not ride
		// the report. Measured each cycle where a soak collects it (TelemetryPath, the gate the
		// lab-only reads already sit behind) and written to the out-of-band collector file the
		// soak reads L0-side; best-effort, never gates the observe loop. On a shipped node its one
		// consumer is the memory grower, whose clocks run in minutes, so it is read once a
		// minute there -- in the guest the read is a dozen processes -- and the status line shows
		// the last sample.
		cfg.beat.Beat()
		fresh := cfg.TelemetryPath != "" || !time.Now().Before(resNext)
		if fresh {
			res = cfg.resources(ctx, r)
			resNext = time.Now().Add(resourcesEvery)
			cfg.writeTelemetry(res, logf) // a handoff, never a write: see telemetryWriter
			// Whether a process of an app was killed for memory, from this reading: no read of its own.
			am.observe(ctx, n, cfg.Node, res.Payloads, time.Now(), logf)
			// ...and whether one has held more than its peak for long enough to say so.
			op.observe(ctx, n, cfg.Node, cfg.Apps, res.Payloads, time.Now(), logf)
		}
		// The guest's memory, at every cycle: the level a guest grows below is read from one file
		// (memory.read), because a guest short of memory has seconds, not the resources sample's
		// minute (memory.go). The pressure the other rule reads stays the last sample's.
		mem := telemetry.NodeResources{MemTotalKB: res.MemTotalKB, MemAvailableKB: res.MemAvailableKB, MemPSISome60: res.MemPSISome60}
		if lr, ok := r.(memoryReader); ok && !fresh && lr.SupportsMemoryRead() {
			mctx, cancel := context.WithTimeout(ctx, 2*time.Second)
			total, avail, err := lr.MemoryRead(mctx)
			cancel()
			if err != nil {
				mem.MemTotalKB = 0 // unread this cycle: says nothing
			} else {
				mem.MemTotalKB, mem.MemAvailableKB = total, avail
			}
		} else if !fresh {
			mem.MemTotalKB = 0 // a guest read only once a minute is decided on once a minute
		}
		steps := mg.decide(time.Now(), &mem)
		grow, grew := steps > 0, false
		onliner, _ := r.(memoryOnliner)
		if fresh && !grow {
			// A guest that has had room to spare for long enough gives a DIMM back (memory.go),
			// and one whose host is short of memory gives back at once what it has room for.
			cfg.beat.Beat()
			window := memShrinkWindow()
			if readHostMemory().short() {
				window = 0
			}
			sctx, cancel := context.WithTimeout(ctx, 20*time.Second)
			ms.shrink(sctx, time.Now(), res, platform.Adopt(cfg.guestSpec()), onliner, window, logf)
			cancel()
		}
		if grow {
			cfg.beat.Beat()
			gctx, cancel := context.WithTimeout(ctx, 15*time.Second)
			vm := platform.Adopt(cfg.guestSpec())
			host := readHostMemory()
			add := addGuestMemory(vm, onliner, logf)
			var size int
			var err error
			for i := range steps {
				if size, err = growGuestMemory(gctx, host, vm.MemoryMB, add); err != nil {
					if i > 0 && errors.Is(err, errNoHostMemory) {
						err = nil // the host gave the first step and has no second: the guest grew
					}
					break
				}
				host.AvailableMB -= platform.MemoryStepMB
			}
			ms.restart()
			cancel()
			if err == nil || errors.Is(err, errNoHostMemory) {
				// ...and whether that growth is worth telling the household about.
				fireAlert(ctx, n, logf, memoryAlert(cfg.Node, size, cfg.expectedMemoryMB(), host, err != nil))
			}

			switch {
			case errors.Is(err, errNoHostMemory):
				mg.refused(time.Now())
				logf("memory: the guest needs more memory at %d MB and the host has none to give (%d MB free of %d, its floor %d): the guest has %d MB available, pressure %.1f%%",
					size, host.AvailableMB, host.TotalMB, hostMemoryFloorMB(host.TotalMB), mem.MemAvailableKB>>10, mem.MemPSISome60)
			case err != nil:
				logf("memory: %v", err)
			default:
				grew = true
				logf("memory: grew the guest to %d MB: available was %d MB of %d, pressure %.1f%%",
					size, mem.MemAvailableKB>>10, mem.MemTotalKB>>10, mem.MemPSISome60)
			}
		} else if now := time.Now(); res.MemTotalKB > 0 && now.After(memSizeNext) && !mg.refusedLately(now) {
			// ...and whether an earlier unusual growth is over. A relaunch returns the memory and so
			// does a guest with room to spare; either way the VM's own size is the fact (MemoryMB
			// follows the VM, and resets with each launch as it does); only the ordinary side is
			// asserted here, because whether a large guest is
			// "growing" or "out" is known only when it asks for more. Not while the host has just
			// refused it (refusedLately): a guest out of memory is not back to normal for being
			// small. On the clock reader's
			// cadence: a QMP question every cycle would be a cost paid forever for a rare answer.
			memSizeNext = now.Add(clockReadEvery)
			qctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			size, err := platform.Adopt(cfg.guestSpec()).MemoryMB(qctx)
			cancel()
			if err == nil && size < int(float64(cfg.expectedMemoryMB())*memoryAlertFactor) {
				fireAlert(ctx, n, logf, memoryReturned(cfg.Node))
			}
		}

		// With the machine out of memory, the app furthest over its peak is restarted (memory.go,
		// memoryReliever). On the resources reading, and not while an act is in flight: the app
		// may be the one being installed or put back, and the next reading asks again.
		if fresh && cfg.acts.kind() == "" {
			rr := res
			if grew {
				rr = nil // the guest was just given memory: this reading is from before it
			}
			host := readHostMemory()
			removable := func() bool {
				qctx, cancel := context.WithTimeout(ctx, 10*time.Second)
				defer cancel()
				m, err := platform.Adopt(cfg.guestSpec()).Memory(qctx)
				return err == nil && slices.ContainsFunc(m.DIMMs, func(d platform.DIMM) bool { return !d.Refused && !d.Leaving })
			}
			if app, held, peak := mr.decide(time.Now(), host, rr, !grow && ms.giving, removable, cfg.Apps); app != "" {
				cfg.restartForMemory(ctx, r, am, app, held, peak, host, logf)
				// The notice at the restart, not a reading later: the same reading, asked again.
				am.observe(ctx, n, cfg.Node, res.Payloads, time.Now(), logf)
			}
		}

		// The deliberate wedge point, off unless a test arms it: a stall in the observe loop
		// mid-cycle, which is what agent-watchdog.nix measures. See wedgeForTest.
		cfg.wedgeForTest(logf)
		// Fold this cycle's sample into the hourly rollup and upload the aggregates
		// (never raw) up the cloud seam -- the product-health subset, deliberately.
		// Best-effort like the rest of telemetry: a failed upload keeps the buckets and
		// retries next cycle; only a success prunes the completed ones.
		if fresh && agg != nil && rep != nil {
			agg.add(time.Now(), res)
			// Off the loop, like the report: one upload in flight; its answer prunes what the
			// snapshot held (the buckets complete when it was taken), never what came after.
			if uploading != nil {
				select {
				case res := <-uploading:
					uploading = nil
					if res.err != nil {
						logf("metrics upload failed: %v", res.err)
					} else {
						agg.prune(res.at)
					}
				default:
				}
			}
			if uploading == nil {
				uploading = make(chan uploadResult, 1)
				go func(out chan<- uploadResult, at time.Time, snap []api.MetricAggregate) {
					mctx, cancel := context.WithTimeout(ctx, 5*time.Second)
					defer cancel()
					out <- uploadResult{at: at, err: rep.ReportMetrics(mctx, cfg.Node, snap)}
				}(uploading, time.Now(), agg.snapshot())
			}
		}
		// The status line carries the guest's memory as read this cycle, the rest as last sampled.
		shown := res
		if mem.MemTotalKB > 0 {
			c := *res
			c.MemTotalKB, c.MemAvailableKB = mem.MemTotalKB, mem.MemAvailableKB
			shown = &c
		}
		logf("status node=%s role=%s primary=%t quorate=%t connected=%d healthy=%t probe=%s apps=%s bundle=%s%s tick=%dms",
			st.NodeName, st.Role, st.Quorum.Primary, st.Quorum.Quorate, st.Quorum.Connected, st.Healthy,
			orDash(probe), orDash(appLog(st.Apps)), orDash(st.GuestBundle), resourceLog(shown),
			time.Since(tickStart).Milliseconds())
		if cfg.healthy != nil {
			cfg.healthy.Store(st.Healthy)
		}
		alerter.observe(ctx, cl, time.Now()) // edge-triggered redundancy warning (nil-safe on witness/single-node)
		cfg.beat.Beat()
		cycle++
		ca.observe(ctx, n, cfg.Node, time.Now(), logf)        // one 5s-bounded read every clockReadEvery
		cfg.sleep.observe(ctx, n, cfg.Node, time.Now(), logf) // two power reads: a sleep since the last tick is an event
		// Each installed app, from this cycle's report: no read of its own.
		sa.observe(ctx, n, cfg.Node, st.Apps, known, cl.Serving(), time.Now(), logf)

		if cfg.stateDisk() != "" {
			da.observe(ctx, n, cfg.Node, cfg.stateDisk(), time.Now(), logf) // one statfs every diskReadEvery
		}
		if cfg.dataDisk() != "" {
			sm.observe(ctx, n, cfg.Node, cfg.dataDisk(), time.Now(), logf) // a background smartctl every smartReadEvery
		}
		if rep != nil {
			// The report runs off the loop, like every cloud call: a goroutine sends it and
			// hands the reply back here, where the next cycle applies it -- the outcomes it
			// carried are acked, the CSR it carried is cleared, the directives it brought are
			// routed to their lanes. One report in flight at a time; a cycle that finds one
			// still out skips its own, and the next report carries the newer status. A slow
			// controller therefore costs directive latency, never liveness.
			if reporting != nil {
				select {
				case res := <-reporting:
					reporting = nil
					if res.err != nil {
						logf("report to controller failed: %v", res.err) // transient: keep observing (outcomes retry)
					} else {
						if res.csr != nil && bytes.Equal(cr.pendingCSR, res.csr) {
							cr.pendingCSR = nil // uploaded; keep the key stashed until the cert returns
						}
						*pending = (*pending)[res.sent:] // acked: what rode this report; later ones stay
						for _, d := range res.directives {
							if cfg.acts.ours(d.ID, *pending) {
								continue // a re-delivered copy of one still in hand (acts.go)
							}
							// Per directive, not per batch: a batch of slow ones would otherwise open
							// exactly the gap this rule exists to close. The legs that block for minutes
							// (the upgrade path, the recovery ladder) take their own lease.
							cfg.beat.Beat()
							if o, done := cfg.run(ctx, d, originCloud, nil, r, up, n, cr, cs, su, logf); done {
								cfg.finish(actResult{d: d, o: o}, pending, logf)
							}
						}
					}
				default:
				}
			}
			if reporting == nil {
				reporting = make(chan reportResult, 1)
				req := api.ReportRequest{Status: st, CSR: cr.pendingCSR, Outcomes: slices.Clone(*pending)}
				go func(out chan<- reportResult, req api.ReportRequest) {
					rctx, cancel := context.WithTimeout(ctx, 5*time.Second)
					defer cancel()
					mdnsNames(rctx, r, &req.Status) // read only when asked: the report, and `briard doctor`
					ds, err := rep.Report(rctx, req)
					out <- reportResult{sent: len(req.Outcomes), csr: req.CSR, directives: ds, err: err}
				}(reporting, req)
			}
		}
	wait:
		select {
		case <-ctx.Done():
			// A stop ends the loop only once the act in flight has finished (acts.go, stopAfter),
			// and that act's result reaches the lane before its end does: the two can be ready
			// together, and the select picks either. Finished here, so the act's asker has the
			// answer the act earned rather than a loop that ended beside it.
			for {
				select {
				case res := <-cfg.acts.ch():
					cfg.acts.drained(res.d.ID)
					cfg.finish(res, pending, logf)
				default:
					return nil
				}
			}
		case <-lc:
			// Windows reported an interface change: a carrier edge mirrored now, not at the next
			// tick (linkmirror.go). It runs the mirror and nothing else, then waits on, so a
			// notification never runs a cycle.
			cfg.beat.Beat()
			cfg.mirrorLink(ctx, lm, logf)
			goto wait
		case <-r.Rings():
			// The guest has something in its outbox: taken now, and the loop waits on, like a link
			// change (outbox.go).
			cfg.beat.Beat()
			cfg.rang(ctx, r, ob, time.Now(), n, logf)
			goto wait
		case rq := <-local:
			// A directive submitted through the local door (the admin socket or the guest's admin
			// port), routed here by the observe loop for exactly the reason cloud directives are:
			// the loop decides the lane (acts.go) -- on itself for one that relaunches the guest,
			// off it for an act or a pull -- and only one place may make that decision. Arriving
			// on the select also wakes the loop, so the asker isn't left waiting out a StatusEvery
			// tick, and the loop then waits on, like a link change: a request is not a cycle. The
			// tray asks for status every 5 s and the page polls while a card moves; each running
			// the tick's reads again would double the agent's idle cost for answers the last tick
			// already holds.
			//
			// Its outcome goes back to the asker and nowhere else, deliberately not appended to
			// pendingOutcomes: outcomes close the loop on an intent the cloud announced, and
			// reporting one for an ID the cloud never issued would be, at best, noise in a ledger
			// whose whole value is that every row answers a question someone asked.
			cfg.beat.Beat()
			if o, done := cfg.run(ctx, rq.d, originLocal, &rq, r, up, n, cr, cs, su, logf); done {
				cfg.finish(actResult{d: rq.d, o: o, rq: &rq}, pending, logf)
			}
			goto wait
		case res := <-cfg.acts.ch():
			// A directive that ran off the loop (acts.go) is finished here, where its
			// bookkeeping lives; it wakes the loop and waits on, like a local request.
			cfg.acts.drained(res.d.ID)
			cfg.finish(res, pending, logf)
			cfg.hosts.tick(cfg, vip, time.Now(), logf) // an app that came or went, before anyone opens it
			goto wait
		case <-t.C:
			cfg.alertGuestRevert(ctx, n, logf, &revertAlerted)
		}
	}
}

// origin is the door a directive arrived through. It is a parameter, never a field on
// api.Directive: that struct is the wire type the cloud sends, so an origin field on it would be
// a claim the sender makes about itself (a cloud could simply say "local"). Only the call site
// knows which door it read from, and a call site cannot be forged. There are exactly two, both in
// observe().
type origin int

const (
	originCloud origin = iota // the controller's down-channel, in the report loop
	originLocal               // the local door: the admin socket, or the guest's admin port (adminport.go)
)

func (o origin) String() string {
	if o == originLocal {
		return "local"
	}
	return "cloud"
}

// localOnlyKinds are the kinds the cloud's down-channel may not carry. An allowlist of the
// exceptions rather than a classification of every kind, so adding an ordinary cloud-driven kind
// stays a one-line change and cannot be broken by forgetting this table. The cost is that a
// future local-only verb must be added here deliberately; TestLocalOnlyKindsAreRefusedFromTheCloud,
// which enumerates them, keeps that honest.
//
// What this buys is narrow, stated exactly so nobody claims more: arming the debug console
// publishes a socket inside the 0700 root QMP directory, which the cloud has no filesystem path
// to and no directive proxies, so this is not what stops a remote root shell (nothing remote
// could reach one anyway). It is that the cloud has no business changing a node's local debug
// state, made structural instead of incidental.
var localOnlyKinds = map[string]bool{
	api.DirectiveDebugArm:      true,
	api.DirectiveDebugDisarm:   true,
	api.DirectiveDoctor:        true,
	api.DirectiveBackupRestore: true,
	api.DirectiveBackupList:    true, // what the household backed up is the household's to see
	api.DirectiveAppUsage:      true, // ...and how much it stores
	api.DirectiveAppCacheEmpty: true, // ...and empties an app's cache, restarting it
	api.DirectiveAppUninstall:  true, // ...and removes an app, keeping its data for 30 days or not
	api.DirectiveBackupNow:     true, // ...and backs it up now
	api.DirectiveBackupFolder:  true, // ...and moves it, as its settings are
	api.DirectiveCasaClaim:     true, // the household claims its own name; the cloud never does
	api.DirectiveCasaRecheck:   true, // ...and asks again whether its network resolves it
	api.DirectiveWish:          true, // ...and wishes for an app from its own page; the cloud only counts it
	api.DirectiveCatalogRead:   true, // ...and reads the catalog's list now
	api.DirectiveConfigSet:     true, // ...and changes its own settings: the address, the backup's
	api.DirectiveStop:          true, // ...and brings its own node down
	api.DirectiveStatus:        true, // ...and asks how it is, as doctor does
	api.DirectiveDrive:         true, // ...and asks where its files are as a drive, and what opens them
	api.DirectiveAlertDismiss:  true, // ...and says it has seen an alert
	api.DirectiveDriverRetry:   true, // ...and turns its network driver on again
	api.DirectiveReportShow:    true, // ...and reads what its machine recorded of a failure
	api.DirectiveReportSend:    true, // ...and sends it, which is nobody else's to press
	// ...and resizes its own data volume, on its own disk, and ends that
	api.DirectiveStorageResize:       true,
	api.DirectiveStorageResizeCancel: true,
	// ...and moves its own disks to another folder on its own machine, and ends that
	api.DirectiveStorageMove:       true,
	api.DirectiveStorageMoveCancel: true,
}

// dispatch routes one directive to the subsystem that can act on it, and is the single place
// that decision is made — the local door and the cloud's down-channel both come
// through here (via run), so "what does this node do with a directive" cannot drift between them.
func (cfg Config) dispatch(ctx context.Context, d api.Directive, o origin, r guestReader, up upgrader, n notify.Notifier, cr *certRequester, cs *casaRunner, su selfUpdater, logf func(string, ...any)) api.DirectiveOutcome {
	if o != originLocal && localOnlyKinds[d.Kind] {
		// Logged, not merely refused: a controller asking for a local-only kind is either a bug
		// in the cloud or someone standing where the cloud stands, and both are worth a line in
		// the node's own journal rather than only an outcome the asker reads.
		logf("directive kind=%s refused: local-only, and this one arrived from the %s", d.Kind, o)
		return api.DirectiveOutcome{ID: d.ID, State: api.OutcomeFailed,
			Detail: "kind " + d.Kind + " is accepted only on this machine's local admin socket"}
	}
	if d.Kind == api.DirectiveDebugArm || d.Kind == api.DirectiveDebugDisarm {
		return cfg.applyDebugConsole(ctx, d, logf)
	}
	if d.Kind == api.DirectiveStatus {
		return cfg.applyStatus(d, n)
	}
	if d.Kind == api.DirectiveDrive {
		return cfg.applyDrive(d, logf)
	}
	if d.Kind == api.DirectiveAlertDismiss {
		return applyAlertDismiss(d, n)
	}
	if d.Kind == api.DirectiveDriverRetry {
		return cfg.applyDriverRetry(ctx, d, n, logf)
	}
	if d.Kind == api.DirectiveReportShow {
		return applyReportShow(ctx, d, FailuresDir)
	}
	if d.Kind == api.DirectiveReportSend {
		return cfg.applyReportSend(ctx, d, FailuresDir, logf)
	}
	if d.Kind == api.DirectiveDoctor {
		return cfg.applyDoctor(ctx, d, r, cs)
	}
	if d.Kind == api.DirectiveStorageResize {
		return cfg.applyStorageResize(ctx, d, r, logf)
	}
	if d.Kind == api.DirectiveStorageResizeCancel {
		return cfg.applyStorageResizeCancel(d, logf)
	}
	if d.Kind == api.DirectiveStorageMove {
		return cfg.applyStorageMove(ctx, d, logf)
	}
	if d.Kind == api.DirectiveStorageMoveCancel {
		return cfg.applyStorageMoveCancel(d, logf)
	}
	if d.Kind == api.DirectiveStop {
		return cfg.applyStop(d, logf)
	}
	if d.Kind == api.DirectiveConfigSet {
		// The backup's settings apply in place (backup.go).
		if out, ok := cfg.applyBackupSetting(ctx, d, r, logf); ok {
			return out
		}
		// The address is applied the way pair applies a membership: record it, then the one act
		// only the upgrader owns -- a guest restart, whose bring-up carries the new value.
		rb, ok := up.(guestRebooter)
		if !ok {
			return api.DirectiveOutcome{ID: d.ID, State: api.OutcomeFailed, Detail: "no VM to restart on this machine"}
		}
		return cfg.applyConfigSet(ctx, d, r, rb, logf)
	}
	if d.Kind == api.DirectiveCasaClaim {
		if cs == nil {
			return api.DirectiveOutcome{ID: d.ID, State: api.OutcomeFailed, Detail: "this machine has no casa client"}
		}
		return cs.claim(ctx, d, logf)
	}
	if d.Kind == api.DirectiveCasaRecheck {
		if cs == nil {
			return api.DirectiveOutcome{ID: d.ID, State: api.OutcomeFailed, Detail: "this machine has no casa client"}
		}
		return cs.recheck(d, logf)
	}
	if d.Kind == api.DirectiveWish {
		return cfg.applyWish(d)
	}
	if d.Kind == api.DirectiveCatalogRead {
		return cfg.applyCatalogRead(ctx, d)
	}
	if d.Kind == api.DirectiveBackupNow {
		return cfg.applyBackupNow(ctx, d)
	}
	if d.Kind == api.DirectiveBackupFolder {
		return cfg.applyBackupFolder(ctx, d, r, logf)
	}
	if d.Kind == api.DirectiveAppUsage {
		u, ok := r.(usageReader)
		if !ok {
			return api.DirectiveOutcome{ID: d.ID, State: api.OutcomeFailed, Detail: "guest client cannot measure an app"}
		}
		return cfg.applyAppUsage(ctx, u, d)
	}
	if d.Kind == api.DirectiveBackupList {
		l, ok := r.(backupLister)
		if !ok {
			return api.DirectiveOutcome{ID: d.ID, State: api.OutcomeFailed, Detail: "guest client cannot read the backup"}
		}
		return cfg.applyBackupList(ctx, l, d)
	}
	if d.Kind == api.DirectiveAppInstall || d.Kind == api.DirectiveAppPrewarm ||
		d.Kind == api.DirectiveAppRestore || d.Kind == api.DirectiveAppMembers || d.Kind == api.DirectiveBackupRestore ||
		d.Kind == api.DirectiveAppCacheEmpty || d.Kind == api.DirectiveAppUninstall {
		// An app install needs the render/provision/bracket verbs, none of which the narrow upgrader has.
		i, ok := r.(appInstaller)
		if !ok {
			return api.DirectiveOutcome{ID: d.ID, State: api.OutcomeFailed, Detail: "guest client cannot install an app"}
		}
		switch d.Kind {
		case api.DirectiveAppPrewarm:
			return cfg.applyAppPrewarm(ctx, i, d, logf)
		case api.DirectiveAppRestore:
			return cfg.applyAppRestore(ctx, i, d, logf)
		case api.DirectiveBackupRestore:
			return cfg.applyBackupRestore(ctx, i, d, logf)
		case api.DirectiveAppMembers:
			return cfg.applyAppMembers(ctx, i, d, logf)
		case api.DirectiveAppCacheEmpty:
			return cfg.applyAppCacheEmpty(ctx, i, d, logf)
		case api.DirectiveAppUninstall:
			return cfg.applyAppUninstall(ctx, i, d, n, logf)
		}
		return cfg.applyAppInstall(ctx, i, d, n, logf)
	}
	if d.Kind == install.DirectiveUpdateVM || d.Kind == install.DirectiveUpdateVMAuto || d.Kind == api.DirectiveUpgradeSystem {
		// The guest chain: a release resolved on the channel, then the image swap.
		// The cloud's `upgrade-system` and the local `update-vm` are the same operation with
		// two spellings of the target -- an exact release id from the cloud, a target word or
		// an id from the CLI and the timer -- so they are one path here.
		return cfg.applyGuestUpdate(ctx, d, r, up, n, logf)
	}
	if d.Kind == api.DirectiveHandover {
		// A planned handover needs the guest's promoter verb, not the upgrader.
		e, ok := r.(guestEvictor)
		if !ok {
			return api.DirectiveOutcome{ID: d.ID, State: api.OutcomeFailed, Detail: "guest client cannot hand over"}
		}
		return cfg.applyHandover(ctx, e, d, logf)
	}
	if d.Kind == api.DirectiveSync {
		// The pre-eviction flush, standalone: the same narrow slice of the guest as the
		// handover it precedes.
		e, ok := r.(guestEvictor)
		if !ok {
			return api.DirectiveOutcome{ID: d.ID, State: api.OutcomeFailed, Detail: "guest client cannot sync"}
		}
		return cfg.applySync(ctx, e, d, logf)
	}
	if d.Kind == api.DirectiveDashboard {
		h, ok := r.(handoffWriter)
		if !ok {
			return api.DirectiveOutcome{ID: d.ID, State: api.OutcomeFailed, Detail: "guest client cannot hand off a dashboard code"}
		}
		return cfg.applyDashboard(ctx, h, d, cs, logf)
	}
	if d.Kind == api.DirectivePair || d.Kind == api.DirectiveUnpair {
		// Runtime anchor pairing needs the guest client's mesh verbs (adjust/bring-up), not the
		// narrow upgrader; r is that client. A topology transition -- a lone node's
		// first pairing, a flock ending -- also needs the one act only the upgrader owns: the
		// guest reboot that re-runs bring-up on the recorded membership.
		m, ok := r.(guestMesher)
		if !ok {
			return api.DirectiveOutcome{ID: d.ID, State: api.OutcomeFailed, Detail: "guest client cannot reconcile a mesh"}
		}
		rb, ok := up.(guestRebooter)
		if !ok {
			return api.DirectiveOutcome{ID: d.ID, State: api.OutcomeFailed, Detail: "no VM to reboot on this machine"}
		}
		if d.Kind == api.DirectiveUnpair {
			sr, ok := r.(statusReader)
			if !ok {
				return api.DirectiveOutcome{ID: d.ID, State: api.OutcomeFailed, Detail: "guest client cannot read the cluster"}
			}
			return cfg.applyUnpair(ctx, m, sr, rb, d, logf)
		}
		out := cfg.applyPair(ctx, m, platformWitness{}, rb, d, logf)
		if out.State != api.OutcomeFailed {
			fireAlert(ctx, n, logf, meshRecorded(cfg.Node)) // a pairing records the mesh here (cacheMesh)
		}
		return out
	}
	return applyDirective(ctx, d, up, n, cr, su, logf, cfg.UpgradeBudget, cfg.beat)

}

// overlayStatus reads the overlay's health for the status snapshot. Nil when no
// overlay is configured; on a read error it reports Up=false (a signal) rather
// than nil -- a transient overlay hiccup must not break the observe loop, since
// the overlay is off the failover-critical path.
func (cfg Config) overlayStatus(ctx context.Context) *api.OverlayStatus {
	if cfg.Overlay == nil {
		return nil
	}
	hctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	h, err := cfg.Overlay.Health(hctx)
	if err != nil {
		return &api.OverlayStatus{Up: false}
	}
	return &api.OverlayStatus{Up: h.Up, Relayed: h.Relayed, PeersUp: h.PeersUp}
}

// resourceLog renders the trend inputs for the status line so a soak's own logs carry the
// growth signals at a glance. Empty when unmeasured.
func resourceLog(r *telemetry.NodeResources) string {
	if r == nil {
		return ""
	}
	// The node-scoped series first, then one clause per app -- named, because the status line
	// is where a human looks first, and "something on this node is restarting" stops being an
	// actionable sentence the moment a node runs more than one thing.
	line := fmt.Sprintf(" agentRSS=%dk agentFDs=%d vol=%dk snaps=%d load1=%.2f kerr=%d",
		r.AgentRSSKB, r.AgentFDs, r.VolumeUsedKB, r.SnapshotCount, r.Load1, len(r.KernelErrors))
	// The guest's memory: available/total, anon, zram parked/cost, cumulative swap-ins, and the
	// last minute's memory stall (some/full).
	line += fmt.Sprintf(" mem=%d/%dk anon=%dk zram=%d/%dk swpin=%d psi=%.2f/%.2f",
		r.MemAvailableKB, r.MemTotalKB, r.AnonKB, r.ZramOrigKB, r.ZramUsedKB, r.PswpIn, r.MemPSISome60, r.MemPSIFull60)
	for _, p := range r.Payloads {
		line += fmt.Sprintf(" %s[rss=%dk fds=%d restarts=%d]", p.Name, p.RSSKB, p.FDs, p.Restarts)
	}
	return line
}

// resources gathers the node's resource telemetry for the soak trend oracle: the
// host agent's own footprint (measured in-process, so it's present on every node -- witness
// included -- as the "does the product daemon leak" surface) plus the appliance's, read from
// the guest via the sys.resources verb. Best-effort throughout: a guest read hiccup degrades to
// agent-only rather than blanking the report or breaking the observe loop. Never nil (the agent
// footprint always measures), so the trend oracle always has a numeric sample.
func (cfg Config) resources(ctx context.Context, r guestReader) *telemetry.NodeResources {
	var res telemetry.NodeResources
	// Every app's footprint, and the guest is asked regardless of whether there are any: load
	// average, journal size, podman-store size and the guest's kernel errors are node-scoped,
	// need neither a unit nor a data dir, and must not go dark on the zero-app node that is the
	// shipped state. A node-scoped fact gated on "has an app" is the app-means-guest conflation
	// one layer out. The guest handles the empty case (gatherResources guards each sub-read).
	//
	// ServingUnit, never a name rebuilt here: a runtime-installed app's units come from the
	// quadlet renderer (briard-<app>-<container>.service), and a guessed name gets no MainPID from
	// systemd -- a zero footprint, and a Restarts crash-loop signal that reads like an app that
	// never restarted.
	units := make(map[string]string, len(cfg.Apps))
	var dataDir string
	for _, spec := range cfg.Apps {
		units[spec.Name] = spec.ServingUnit()
		dataDir = spec.DataDir // any app's data dir names the same volume; df/btrfs measure it
	}
	// The soak-only reads ride only where a soak collects them: TelemetryPath is set by the lab
	// and by nothing that ships, and a shipped node has no consumer for their I/O.
	rctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	if app, err := r.Resources(rctx, units, dataDir, cfg.TelemetryPath != ""); err == nil {
		res = app // appliance fields; agent fields (zero here) filled below
	}
	cancel()
	res.AgentRSSKB, res.AgentFDs = selfResources()
	return &res
}

// telemetryWriter owns the only goroutine that touches TelemetryPath, so that the least
// important thing in the observe loop cannot stop it. Every other call in that loop carries a
// deadline; this one cannot: the standard library has no ctx-aware file write, so a deadline
// handed to os.WriteFile would be decoration (open(2) on a hung mount, an unresponsive NFS or
// FUSE path under TELEMETRY_PATH, blocks uninterruptibly and no timer reaches it). Hence
// isolation rather than a bound: the write runs on its own goroutine and the loop only ever does
// a non-blocking send, so the worst a stuck path can cost is the samples themselves.
//
// Latest-wins, depth 1, drop when the writer is busy: not a concession forced by the channel but
// what the file already meant, since writeTelemetryFile publishes the newest sample by atomic
// rename and keeps no history, so a sample the writer never got to is indistinguishable from one
// it overwrote a cycle later. The kernel lines are the exception, a stream rather than a level:
// the guest returns only the lines logged since its previous read, so an overwritten or dropped
// sample takes its lines with it, and a reader sampling once a minute would see only the last
// tick's. They therefore accumulate until the reader consumes the file (it renames it away; the
// absence is the acknowledgement), and the sender holds a dropped sample's lines for the next.
type telemetryWriter struct {
	ch chan *telemetry.NodeResources
	// dropped edge-triggers the log below, and held keeps the kernel lines of samples that were
	// dropped. Both are touched only by the sender (observe is the sole caller of writeTelemetry,
	// and there is one observe at a time), never by the goroutine, so they need no lock.
	dropped bool
	held    []string
}

// maxUnreadKernelLines bounds the kernel lines the file carries while nobody consumes it. The
// newest are kept: a reader that is gone needs no history, and one that comes back after a storm
// still sees the storm.
const maxUnreadKernelLines = 1000

// newTelemetryWriter starts that goroutine, or returns nil when no path is configured (the
// shipped state, since install.sh sets no TELEMETRY_PATH). writeTelemetry is nil-safe, so a
// Config built without one (every unit test, every standalone node) still works. The goroutine
// is deliberately not joined at shutdown: a writer wedged in open(2) cannot be cancelled by
// anything short of the mount coming back, so waiting for it would reintroduce the hang one call
// further out; the process exits over it instead, which is exactly what a best-effort instrument
// should be allowed to cost.
func (cfg Config) newTelemetryWriter(ctx context.Context, logf func(string, ...any)) *telemetryWriter {
	if cfg.TelemetryPath == "" {
		return nil
	}
	w := &telemetryWriter{ch: make(chan *telemetry.NodeResources, 1)}
	go func() {
		var unread []string // kernel lines written to the file and not yet consumed
		for {
			select {
			case <-ctx.Done():
				return
			case res := <-w.ch:
				// Only a file positively absent was consumed; any other Stat answer keeps the lines.
				if _, err := os.Stat(cfg.TelemetryPath); errors.Is(err, fs.ErrNotExist) {
					unread = nil
				}
				unread = lastLines(append(unread, res.KernelErrors...), maxUnreadKernelLines)
				res.KernelErrors = unread
				cfg.writeTelemetryFile(res, logf)
			}
		}
	}()
	return w
}

// writeTelemetry hands this cycle's resource sample to the writer goroutine, and never waits.
// Nil-safe: no TelemetryPath (or a Config that never started a writer) means telemetry is off.
// The writer gets its own copy, carrying any kernel lines held from dropped samples: the caller
// keeps reading res, and the writer rewrites the copy's kernel lines.
func (cfg Config) writeTelemetry(res *telemetry.NodeResources, logf func(string, ...any)) {
	w := cfg.telemetry
	if w == nil {
		return
	}
	out := *res
	out.KernelErrors = lastLines(append(w.held[:len(w.held):len(w.held)], res.KernelErrors...), maxUnreadKernelLines)
	select {
	case w.ch <- &out:
		w.held = nil
		if w.dropped {
			logf("telemetry writer caught up; sampling again")
			w.dropped = false
		}
	default:
		// The writer is still inside the previous write: a slow or hung TELEMETRY_PATH. Drop
		// this sample and carry on -- the loop this instruments must never wait on it. Edge-
		// triggered, so a path that never comes back says so once instead of every cycle.
		w.held = out.KernelErrors
		if !w.dropped {
			logf("telemetry write is not keeping up (%s); dropping samples until it does", cfg.TelemetryPath)
			w.dropped = true
		}
	}
}

// lastLines keeps the newest n of lines.
func lastLines(lines []string, n int) []string {
	if len(lines) > n {
		return lines[len(lines)-n:]
	}
	return lines
}

// writeTelemetryFile publishes one resource sample to the out-of-band collector file the soak
// reads L0-side -- the internal host→lab channel, kept off the cloud report. Latest-wins via
// atomic write-rename (a reader never sees a torn sample); no history is kept beyond the
// unconsumed kernel lines (see telemetryWriter). Best-effort: a write miss just logs.
// Restart-robustness is irrelevant (scratch file).
//
// Runs on the writer goroutine, never on the observe loop -- see telemetryWriter for why.
func (cfg Config) writeTelemetryFile(res *telemetry.NodeResources, logf func(string, ...any)) {
	b, err := json.Marshal(res)
	if err != nil {
		logf("telemetry marshal failed: %v", err)
		return
	}
	tmp := cfg.TelemetryPath + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		logf("telemetry write failed: %v", err)
		return
	}
	if err := os.Rename(tmp, cfg.TelemetryPath); err != nil {
		logf("telemetry rename failed: %v", err)
	}
}

// wedgeForTest blocks the calling goroutine for as long as WedgeFIFO names a FIFO with no
// reader, and does nothing at all otherwise. It is a fixture, named so, and in the product
// deliberately: the watchdog exists to catch an agent that is alive but has one goroutine stuck
// in an uninterruptible syscall (the observe loop stopped while the runtime, the timers and
// every other goroutine keep running), and the test that proves it has to produce exactly that.
// No bounded call can: the shape the watchdog must catch is precisely the shape the rest of this
// file makes unreachable. So the lever is explicit rather than borrowed from a defect.
//
// Unset everywhere but that test. install.sh writes no such variable, and an unreadable or
// absent path is a silent no-op, the fail-safe direction: a fixture that quietly fails to engage
// makes agent-watchdog.nix go red (no trip) rather than green.
func (cfg Config) wedgeForTest(logf func(string, ...any)) {
	if cfg.WedgeFIFO == "" {
		return
	}
	f, err := os.OpenFile(cfg.WedgeFIFO, os.O_WRONLY, 0)
	if err != nil {
		return // armed but not engaged: nothing there to block on
	}
	logf("wedge fixture: %s got a reader; the observe loop is moving again", cfg.WedgeFIFO)
	_ = f.Close()
}

// parseSelfVmRSSKB pulls the VmRSS kB value out of /proc/self/status. 0 if absent.
func parseSelfVmRSSKB(status []byte) int64 {
	for _, line := range strings.Split(string(status), "\n") {
		if rest, ok := strings.CutPrefix(line, "VmRSS:"); ok {
			if f := strings.Fields(rest); len(f) > 0 {
				n, _ := strconv.ParseInt(f[0], 10, 64)
				return n
			}
		}
	}
	return 0
}

// snapshot reads the node's current state into an api.NodeStatus (what is reported up the
// shared/api seam). A failed Cluster read surfaces as a non-quorate, unhealthy snapshot rather
// than a hard error -- the observe loop must ride out transient control-channel hiccups. The
// read error is returned alongside so the loop can tell a dead channel (ErrChannelDown ->
// reconnect) from a mere degraded read (verb error -> keep observing, report degraded).
//
// It also returns the probe target it resolved, so the caller can say it: without it, "the node
// reports healthy and nobody can reach it" is undiagnosable from a journal, and under DHCP the
// address is in no config file either, so the log is the only place a human can find it.
func (cfg Config) snapshot(ctx context.Context, r statusReader, vip guest.VIPReader, system string) (api.NodeStatus, model.Cluster, string, error) {
	st := api.NodeStatus{NodeName: cfg.Node, Role: cfg.Role, System: system, AgentVersion: cfg.Version}
	// The guest bundle the guest reported in its handshake, named by the release whose
	// bundle it is. The tree a guest was dressed from keeps the id of the release that first
	// fetched it -- an unchanged bundle is hash-skipped by later host updates, never re-pushed --
	// so a guest on the committed tree runs this release's bundle and is reported as such; a
	// guest on anything else (a trial that reverted, a firmware that could not be dressed) is
	// reported as what it runs, and the cloud's convergence check reads the difference. A reader
	// that predates the field (a test fake) reports nothing, like a firmware guest.
	if b, ok := r.(interface{ Bundle() string }); ok {
		st.GuestBundle = b.Bundle()
		if st.GuestBundle != "" && st.GuestBundle == cfg.guestBundleRelease() {
			st.GuestBundle = cfg.Version
		}
	}
	rctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cl, err := r.Cluster(rctx, cfg.Resource.Name)
	if err != nil {
		// The identity half still reports: what is installed is known without the guest, and a
		// dead channel must not read as an uninstall. The state half is left empty, which is the
		// honest answer when nothing could be asked.
		st.Apps = cfg.appStatuses(rctx, r, false)
		return st, cl, "", err // zero QuorumState, Healthy=false
	}
	st.Quorum = cl.QuorumState
	// After the cluster read, because the state is only meaningful on the node that holds the
	// volume -- the apps run on whoever is Primary and nowhere else.
	st.Apps = cfg.appStatuses(rctx, r, cl.Serving())
	// A witness is what "healthy == participating" belongs to, and role is how we know one --
	// not an empty URL. Under DHCP a data node has no configured address either, and the two
	// answers must stay apart: a witness with nothing to probe is healthy when quorate, a data
	// node with no address is a node nobody in the house can reach.
	var probe string
	if cfg.Diskless {
		st.Healthy = cl.Quorate
	} else if url := guest.ResolveHealthURL(rctx, vip, cfg.Diskless, cfg.VIPDev, cfg.HealthURL); url == "" {
		// No address to probe means two opposite things, and telling them apart is the whole
		// of this branch:
		//
		//   - a secondary has none because the VIP is promoter-driven and it was not promoted:
		//     the system working. Its health is participation, exactly as a witness's is (replicating,
		//     quorate and up to date is its whole job; there is nothing else to ask it).
		//     Reporting it unhealthy would leave every correct HA pair permanently degraded in
		//     the cloud's view, a standing "1 node unhealthy" nobody could act on.
		//   - a primary has none because whatever should have given it one did not: the node
		//     the house cannot reach. It stays unhealthy, and must: a primary that reads healthy
		//     because it is quorate is a zombie.
		//
		// Nor does the reverse proxy offer a way out: it is a promoter-chain member, so on a
		// secondary it is not running to answer a /healthz at all.
		//
		// And a secondary is only standing by if there is someone to stand by for. A lone anchor
		// beside a diskless witness, on a release whose reverse proxy fails outright, is demoted
		// by its own OnFailure under a promotion hold, and by participation alone would then read
		// healthy every cycle while the house is dark (measured). What separates it from a pair's
		// standby is what the OS gate already uses: whether a peer could take the work. A standby
		// beside a connected, diskful, up-to-date peer is doing its whole job; a not-Primary
		// anchor with no such peer is a house nobody holds, the free-tier owner's whole picture,
		// so it must read unhealthy. (A guest reporting no peers at all falls on the unhealthy
		// side; the alpha ships host and guest together, so that is not a shape to be soft on.)
		st.Healthy = !cl.Primary && cl.Quorate && cl.UpToDate && cl.PeerCanTakeOver()
	} else {
		probe = url
		// Prefer the in-guest probe (the app-health verb) so the health signal survives a substrate
		// where the host can't reach the VIP (macvtap). Fall back to the legacy host->VIP GET only
		// when the verb errors — an old guest built before it existed, which is always tap-based, so
		// the LAN probe still works there.
		healthy, herr := r.AppHealth(rctx, url)
		if herr != nil {
			healthy = probeHealth(rctx, url)
		}
		st.Healthy = healthy
	}
	return st, cl, probe, nil
}

// reportResult is what a report goroutine hands back: what it sent (so the loop acks exactly
// that) and what the controller answered.
type reportResult struct {
	sent       int    // how many pending outcomes rode it
	csr        []byte // the CSR it carried, nil on an ordinary report
	directives []api.Directive
	err        error
}

// uploadResult is what a metrics upload hands back: when its snapshot was taken, and whether
// it landed.
type uploadResult struct {
	at  time.Time
	err error
}

// mdnsNames adds what the node is publishing to a snapshot -- read when something asks (the
// controller report, `briard doctor`), not every cycle: nothing the loop decides depends on it.
// The name is the one this node is really publishing, not the one it was configured with: a read
// error leaves it empty rather than falling back to cfg.FlockName, because echoing the requested
// name would make a silent conflict-rename permanently invisible, which is the whole failure
// being closed here. Empty is honest: "we do not currently know of a published name".
func mdnsNames(ctx context.Context, r statusReader, st *api.NodeStatus) {
	if name, err := r.MDNSPublished(ctx); err == nil {
		st.PublishedName = name
	}
	if other, err := r.MDNSOther(ctx); err == nil {
		st.OtherBriard = other
	}
}

// vipAnswer is one cycle's answer to net.vip: what the service NIC holds, in CIDR form, or the
// error the read ended in. It is a guest.VIPReader so the cycle's owners of the address take it
// where they took the guest, and it answers the same thing to each of them.
type vipAnswer struct {
	cidr string
	err  error
}

func (a vipAnswer) VIP(context.Context, string) (string, error) { return a.cidr, a.err }

// readVIP asks the guest for the address once, bounded like every other read in the loop. A node
// with no service NIC (a witness) has nothing to ask and answers "none, no error".
func (cfg Config) readVIP(ctx context.Context, r guest.VIPReader) vipAnswer {
	if cfg.VIPDev == "" {
		return vipAnswer{}
	}
	rctx, cancel := context.WithTimeout(ctx, vipVerbTimeout)
	defer cancel()
	cidr, err := r.VIP(rctx, cfg.VIPDev)
	return vipAnswer{cidr: cidr, err: err}
}

// hasApp reports whether this node runs anything at all. The shipped state is false (a node is
// installed before it is given something to run), and it is the "does it run anything" test and
// nothing more: it says nothing about whether the node has a guest. A witness is Diskless; a
// zero-app anchor has a guest, a closure and an OS the cloud may roll, and conflating the two is
// the bug this name exists to prevent.
func (cfg Config) hasApp() bool { return len(cfg.Apps) > 0 }

// appStatuses is what the node reports for the apps it has installed at runtime: one entry per
// app, name plus manifest identity, in cfg.Apps' order (by name, per installedApps). A spec with
// no Manifest is skipped (see the loop for why).
//
// The identity asks the guest nothing: it is a property of what was installed (or of what the
// volume said at promotion, see adoptVolumeApps), not of what the guest happens to answer this
// second, so it comes off the spec, which also keeps it correct on a node whose guest is briefly
// unreachable, where a read-through would have blanked the whole set.
//
// The state has to ask, because it is the opposite kind of fact: what the units are doing right
// now. It is read only on a Primary and only from a live channel; everywhere else the field is
// left empty, which api.AppStatus.State defines as "does not apply / not known" and explicitly
// not as "stopped". A Secondary is not supposed to be running anything, and a node whose read
// failed knows nothing; reporting either as stopped would make an ordinary standby
// indistinguishable from a broken primary, the same conflation this field exists to undo. A
// per-app read error leaves that one app empty and lets the others report: losing the whole set
// because one verb hiccuped is how a real outage gets hidden behind a transient.
func (cfg Config) appStatuses(ctx context.Context, r appStateReader, primary bool) []api.AppStatus {
	var out []api.AppStatus
	for _, s := range cfg.Apps {
		// A spec with no identity must not reach the wire. Every spec is built from signed
		// manifest bytes (specOf), so this cannot happen — and if it ever did, the empty string
		// would land in the field the cloud compares against a catalog hash to confirm a rollout.
		// Dropping the entry says "this node runs something I cannot name"; publishing it says
		// "this node runs the app whose identity is nothing", which a confirmation loop would
		// read as a mismatch it can never resolve.
		if s.Manifest == "" {
			continue
		}
		st := api.AppStatus{Name: s.Name, Manifest: s.Manifest}
		if primary {
			if active, err := r.AppActive(ctx, s.ServingUnit()); err == nil {
				st.State = api.StateStopped
				if active {
					st.State = api.StateRunning
				}
			}
			// Only when it is running. A stopped app is not unhealthy, it is stopped, and State
			// has already said so; probing it would spend a round trip to learn what we know and
			// report the same fact twice under two names. The interesting answer is the one this
			// makes possible: running and unhealthy, a container that came up and does not serve,
			// which every signal we had read as fine. An error leaves it empty rather than
			// unhealthy: the guest cannot resolve an app it has no route for, and a node
			// mid-converge is briefly in exactly that state, so "unhealthy" there would be a false
			// alarm about a healthy household, on a field whose whole value is that someone acts
			// on it. So does unknown: an app our login to it failed for has told us nothing. App
			// health is the guest's one answer (apps.Health), spelled with this field's own
			// values, so it is carried rather than translated.
			if st.State == api.StateRunning {
				if h, err := r.AppHealthOf(ctx, s.Name); err == nil {
					st.Health = string(h)
				}
			}
		}
		out = append(out, st)
	}
	return out
}

// appStateReader is what appStatuses needs of the guest: is this unit up, and does the
// app behind it answer. Narrow interface for DI, not a seam.
type appStateReader interface {
	AppActive(ctx context.Context, unit string) (bool, error)
	// AppHealthOf probes one app by name, the guest resolving its address from the
	// routing table — the steady-state twin of the install gate, and the only reason
	// the two can be trusted to be asking about the same address.
	AppHealthOf(ctx context.Context, app string) (apps.Health, error)
}

// appLog renders the reported apps for the status line: "name@identity" per app, which is what a
// version change looks like from outside, plus "!unhealthy" for one that is running and not
// serving. The mark is here rather than only on the cloud wire because a signal that reaches only
// the cloud is a signal the free tier never gets, and this is the one state nothing else on the
// node makes visible: the unit is up, the promoter is deliberately not watching it, and the
// reverse proxy answers for the node. Empty means not asked or not applicable and prints
// nothing; a standby would otherwise look like a node full of broken apps.
func appLog(svcs []api.AppStatus) string {
	parts := make([]string, 0, len(svcs))
	for _, s := range svcs {
		p := s.Name + "@" + s.Manifest
		if s.Health == api.StateUnhealthy {
			p += "!unhealthy"
		}
		parts = append(parts, p)
	}
	return strings.Join(parts, ",")
}

// probeHealth GETs the health endpoint; a 200 is healthy, anything else
// (including any error) is not.
func probeHealth(ctx context.Context, url string) bool {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return false
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

// orDash renders an empty probe target as "-" rather than nothing, so a witness (health follows
// quorum) and a data node that resolved no address are both visible in the log line instead of
// leaving a blank the reader has to interpret.
func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// serviceMAC is the flock-scoped MAC the VIP rides -- the one identity a failover moves, which is
// why it is derived from the flock id rather than the node's (see Config.FlockID). One function
// because two substrates need the same answer for different reasons: macvtap pins it on the
// host's service-side macvtap at launch, and bridge mode hands it to the guest, which builds the
// device itself. Two derivations would be two chances for the substrates to disagree about who
// this flock is.
func (cfg Config) serviceMAC() string { return deriveMAC(orNode(cfg.FlockID, cfg.Node), "svc") }

// privDev is the guest's name for the private-link NIC, or "" when this substrate has no private
// link at all. WitnessDev alone is not the question, and the difference is a bring-up failure
// rather than a cosmetic one: WitnessDev defaults to "eth3" unconditionally (config.go), but under
// the bridge substrate there is no third NIC (one tap is all Windows can express), so the private
// link does not exist and its jobs live on the shared L2. Sending the guest the name of a device
// that is not there makes it try to bring that device up, which fails the whole net.configure, so
// the node never converges, on the substrate that has no other way to work. The tap is the
// honest question: the host end is the thing whose existence decides whether there is a link,
// and the agent already refuses to route over an absent one (setNodeRoute, vipRouter).
//
// Under briard-ndis there is no such NIC either, and the way to this host is the guest's slirp one.
func (cfg Config) privDev() string {
	if cfg.NetMode == platform.NetNdis {
		return platform.SlirpDev
	}
	if cfg.WitnessTap == "" {
		return ""
	}
	return cfg.WitnessDev
}

// privVia is the next hop to this host on privDev, or "" where the link is direct.
func (cfg Config) privVia() string {
	if cfg.NetMode == platform.NetNdis {
		return platform.SlirpGateway
	}
	return ""
}

// deriveUUID is the guest's DMI product UUID, a pure function of the node name. systemd
// initialises /etc/machine-id from the VM's product UUID when the OS disk carries none, so a
// guest whose OS is disposable is still the same machine every boot -- one journal, one DHCP
// identity -- without a byte of persisted state. Name-based (version 5 bits) so it is visibly
// derived rather than random; keyed with a prefix so it can never collide with deriveMAC's
// hash space even though nothing compares the two.
func deriveUUID(node string) string {
	h := sha256.Sum256([]byte("briard-machine-uuid:" + node))
	b := h[:16]
	b[6] = (b[6] & 0x0f) | 0x50 // version 5: name-based
	b[8] = (b[8] & 0x3f) | 0x80 // RFC 4122 variant
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// currentSystem reports the guest release this node runs (`vm.<date>.<inputs>`), what
// NodeStatus.System carries: the OS moves only by swapping the image, so the host
// is the authority on which release its guest boots, and the record it rewrites when an image
// commits (the release's signed manifest, seeded at install) is the truth. Empty for a
// witness (no guest) or a node with no record; the cloud reads that as "never reported" and
// leaves the node out of a rollout, which is the safe reading.
func (cfg Config) currentSystem(context.Context, guestReader) string {
	if cfg.Diskless {
		return ""
	}
	if m := cfg.cachedGuestRelease(func(string, ...any) {}); m != nil {
		return m.Version
	}
	return ""
}
