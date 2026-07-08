package api

import "briard.io/shared/model"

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
	NodeName string
	Role     model.Role
}

// Assignment is the cloud's answer: which tenant/role this node belongs to.
type Assignment struct {
	Tenant string
	Role   model.Role
}

// NodeStatus is the periodic state a node reports up. Per DESIGN §12 this
// carries health *signals*, never user-home contents.
type NodeStatus struct {
	NodeName string            `json:"node_name"`
	Role     model.Role        `json:"role"`
	Quorum   model.QuorumState `json:"quorum"`
	Healthy  bool              `json:"healthy"`
	// Image is the payload OCI ref this node is currently serving (V1.2). It makes a
	// rolling update observable through the seam: the controller confirms convergence
	// to the new image, not just a health blip. Empty on a witness (no payload).
	Image string `json:"image,omitempty"`
	// System is the NixOS system closure this node is currently running (V1.2, whole-OS
	// rolling update): the store path of /run/current-system. Ground truth for the OS
	// rollout -- the controller confirms the serving node switched to the target closure.
	// Empty on a witness (or when unread).
	System string `json:"system,omitempty"`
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
)

// The north-bound control seam (V1.1d). A node POSTs its status up and gets any
// pending directives back in the same response -- poll-based + node-initiated, so it
// works from behind NAT (the v2-cloud shape). Versioned paths so node<->controller
// can't silently drift.
const (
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
