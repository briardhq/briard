package api

import "briard.io/shared/model"

// Host<->guest control protocol versioning (DESIGN §8.7, B.8). The host and guest agents
// version this wire protocol so they can evolve on independent cadences and so the host
// detects skew during a rolling update/failover -- a survivor's guest may run a newer OS
// generation (thus a newer guest agent) than the host was built against. The host
// handshakes on connect and refuses a guest whose protocol it can't speak: a safe
// deferral (bring-up/upgrade fails -> rollback / no promotion) beats silent misbehaviour.
const (
	GuestProtocol    = 1 // the current host<->guest wire protocol version
	MinGuestProtocol = 1 // the oldest guest protocol this host can still drive
)

// GuestHello is the guest's handshake reply: its protocol version plus the verbs it
// supports (fine-grained capability negotiation on top of the coarse version gate).
type GuestHello struct {
	Version      int      `json:"version"`
	Capabilities []string `json:"capabilities,omitempty"`
}

// EnrollRequest asks an overlay provider to admit this node to the tenant network.
type EnrollRequest struct {
	Tenant   string
	NodeName string
}

// NodeIdentity is who this node is on the overlay after enrollment.
type NodeIdentity struct {
	Name    string
	Address string // overlay address
}

// NodeInfo is what a node tells the cloud about itself at registration.
type NodeInfo struct {
	NodeName string     `json:"node_name"`
	Role     model.Role `json:"role"`
}

// Assignment is the cloud's answer: which tenant/role this node belongs to.
type Assignment struct {
	Tenant string     `json:"tenant"`
	Role   model.Role `json:"role"`
}

// NodeStatus is the periodic state a node reports up. Per DESIGN §12 this
// carries health *signals*, never user-home contents.
type NodeStatus struct {
	NodeName string            `json:"node_name"`
	Role     model.Role        `json:"role"`
	Quorum   model.QuorumState `json:"quorum"`
	Healthy  bool              `json:"healthy"`
	// Tenant is the tenant this node was assigned at registration (V2.0f). Single-tenant
	// today (DefaultTenant); the cloud treats it as advisory -- authoritative binding of
	// tenant to the node's identity is V2.1b, so the controller keys storage on its own
	// tenant, not this self-asserted value. Empty on a node that hasn't registered.
	Tenant string `json:"tenant,omitempty"`
	// Image is the payload OCI ref this node is currently serving (V1.2). It makes a
	// rolling update observable through the seam: the controller confirms convergence
	// to the new image, not just a health blip. Empty on a witness (no payload).
	Image string `json:"image,omitempty"`
	// System is the NixOS system closure this node is currently running (V1.2, whole-OS
	// rolling update): the store path of /run/current-system. Ground truth for the OS
	// rollout -- the controller confirms the serving node switched to the target closure.
	// Empty on a witness (or when unread).
	System string `json:"system,omitempty"`
	// Overlay is this node's remote-reach state (V1.5). Nil when the node runs no
	// overlay (standalone / LAN-only, the default) -- the overlay is off the failover
	// critical path, so it reports as a signal, never a gate.
	Overlay *OverlayStatus `json:"overlay,omitempty"`
	// Resources is the node's appliance + agent resource telemetry (V1.7b): the numeric
	// input to the soak's *trend* oracle. Nil until first measured; best-effort per field.
	Resources *NodeResources `json:"resources,omitempty"`
}

// NodeResources is the resource telemetry a node reports up each observe cycle (V1.7b) --
// the numeric input to the soak's *trend* oracle (V1.md §5): a leak or unbounded growth
// shows as a rising post-warmup slope or a crossed ceiling across a run, on a build aged
// this way. Product-honest beyond the soak: a managed service wants appliance disk/mem
// health regardless. It is a *signal*, never a gate -- every field is best-effort (0 means
// unread this cycle, never a hard failure of the observe loop). Distinct from
// NodeStatus.Image, which identifies the payload, not its footprint.
//
// Two scopes in one struct: the Agent* fields are the host-side product daemon's own
// footprint (measured in-process via /proc/self on every node, witness included -- the "does
// the agent leak over days" surface); the rest are the appliance (guest), read via the
// sys.resources verb (zero on a witness / payload-less node, which has no payload or volume).
type NodeResources struct {
	AgentRSSKB int64 `json:"agent_rss_kb,omitempty"` // host agent (product daemon) resident set
	AgentFDs   int   `json:"agent_fds,omitempty"`    // host agent open file descriptors

	PayloadRSSKB  int64   `json:"payload_rss_kb,omitempty"`  // payload container resident set
	PayloadFDs    int     `json:"payload_fds,omitempty"`     // payload open fds (leaks earlier than RSS)
	Load1         float64 `json:"load1,omitempty"`           // 1-min load average = cpu-at-rest
	VolumeUsedKB  int64   `json:"volume_used_kb,omitempty"`  // used space on the DRBD data volume
	SnapshotCount int     `json:"snapshot_count,omitempty"`  // btrfs snapshots on the volume (V1.2 GC)
	LogSizeKB     int64   `json:"log_size_kb,omitempty"`     // systemd journal on-disk size
	PodmanStoreKB int64   `json:"podman_store_kb,omitempty"` // container/code store size

	// PayloadRestarts + KernelErrors are guest-internal soak signals (no-silent-restarts /
	// no-bad-kernel-log) that ride the telemetry because the L2 guest is reachable only over
	// the host↔guest channel -- not machinectl/journalctl, which hit the L1 container and its
	// shared host kernel. The guest reports mechanism (the payload unit's NRestarts; recent
	// warning+ kernel lines, normally empty); the oracle applies policy (a climb; a bad-pattern
	// scan). Complements ShellSubstrate, which covers the host/L1 layer (qemu OOM, KVM).
	PayloadRestarts uint64   `json:"payload_restarts,omitempty"` // payload unit NRestarts (crash-loop)
	KernelErrors    []string `json:"kernel_errors,omitempty"`    // recent guest kernel warning+ lines
}

// OverlayStatus is a node's remote-reach health, mirrored from overlay.Health (V1.5).
type OverlayStatus struct {
	Up      bool `json:"up"`
	Relayed bool `json:"relayed,omitempty"` // peer connectivity is via relay, not direct
	PeersUp int  `json:"peers_up,omitempty"`
}

// Directive is an instruction the controller sends down (upgrade, config, role change).
type Directive struct {
	Kind    string `json:"kind"`              // e.g. DirectiveNoop, DirectiveLog; "upgrade" (V1.2)
	Payload string `json:"payload,omitempty"` // opaque to transport; interpreted by the agent
}

// Directive kinds the agent understands. V1.1d proves the down-channel with cheap,
// safe directives; V1.2 adds "upgrade" (routed to guest.Manager).
const (
	DirectiveNoop    = "noop"    // acknowledge only -- proves the round-trip
	DirectiveLog     = "log"     // agent logs Payload -- push a marker/instruction to a node
	DirectiveUpgrade = "upgrade" // Payload = the new payload OCI image ref; the agent runs
	//                              guest.Manager.UpgradePayload (health-gated, auto-rollback),
	//                              which pins it so a failover converges (V1.2 rolling update).
	DirectiveUpgradeSystem = "upgrade-system" // Payload = target system closure store path; the
	//                              agent runs guest.Manager.Upgrade (whole-OS switch, health-gated,
	//                              auto-rollback), pinning it so a failover converges (V1.2).
	DirectiveCert = "cert" // Payload = a JSON CertBundle; the agent writes it to the DRBD volume
	//                        where the TLS terminator hot-reloads it (V1.6b renewal, cloud-scheduled).
)

// CertBundle is a renewed cert + key the controller pushes down (JSON-encoded into a
// DirectiveCert's Payload). The cloud/controller schedules + issues (it holds the DNS
// token — [[cloud-issues-certs-not-node]]); the node just applies it to the replicated
// volume. (Product refinement: the key should be node-generated via a CSR so it never
// leaves home; v1's controller runs on L0 = home, so it may generate it here.)
type CertBundle struct {
	Name string `json:"name"`
	Cert string `json:"cert"` // full chain PEM
	Key  string `json:"key"`  // private key PEM
}

// The north-bound control seam (V1.1d). A node POSTs its status up and gets any
// pending directives back in the same response -- poll-based + node-initiated, so it
// works from behind NAT (the v2-cloud shape). Versioned paths so node<->controller
// can't silently drift.
const (
	RegisterPath  = "/v1/register"  // node -> cloud: NodeInfo up, Assignment (tenant/role) back
	ReportPath    = "/v1/report"    // node -> controller: status up, directives down
	ClusterPath   = "/v1/cluster"   // read the aggregate fleet view + verdict
	DirectivePath = "/v1/directive" // admin: enqueue a directive for a node
)

// ReportRequest is a node's periodic status report.
type ReportRequest struct {
	Status NodeStatus `json:"status"`
}

// ReportResponse carries any directives queued for the reporting node.
type ReportResponse struct {
	Directives []Directive `json:"directives,omitempty"`
}

// EnqueueRequest queues a directive for a node (admin, DirectivePath).
type EnqueueRequest struct {
	Node      string    `json:"node"`
	Directive Directive `json:"directive"`
}

// Fleet health verdicts (the controller's one-word answer; mirrors fleet-status.sh).
const (
	VerdictHealthy    = "HEALTHY"
	VerdictDegraded   = "DEGRADED"
	VerdictOutage     = "OUTAGE"
	VerdictSplitBrain = "SPLIT-BRAIN"
)

// NodeReport is a node's latest status plus how stale it is.
type NodeReport struct {
	Status NodeStatus `json:"status"`
	AgeSec int        `json:"age_sec"` // since last report; large => not reporting
	Down   bool       `json:"down"`    // never reported, or stale past the threshold
}

// ClusterView is the controller's aggregate answer (ClusterPath): the fleet a v2 cloud
// would render, plus a one-word verdict and the reasons behind a non-healthy one.
type ClusterView struct {
	Verdict string       `json:"verdict"`
	Reasons []string     `json:"reasons,omitempty"`
	Nodes   []NodeReport `json:"nodes"`
}

// HealthReport is an aggregate health signal (placeholder; grows with §7/§12).
type HealthReport struct {
	NodeName string
	OK       bool
}

// ClusterState is the cloud's view of a tenant's nodes (placeholder).
type ClusterState struct {
	Tenant string
	Nodes  []NodeStatus
}
