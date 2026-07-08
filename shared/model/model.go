package model

// Role classifies a node by observed uptime (DESIGN §2; OVERVIEW tiers).
type Role string

const (
	RoleAnchor        Role = "anchor"
	RoleOpportunistic Role = "opportunistic"
	RoleWitness       Role = "witness"
)

// StorageClass selects a workload's storage + HA semantics (DESIGN §5).
type StorageClass string

const (
	StorageCritical StorageClass = "critical" // DRBD, synchronous, no SPOF
	StorageBulk     StorageClass = "bulk"     // NAS/SMB, weaker, isolated SPOF
)

// QuorumState is DRBD's view of this node, read as ground truth (DESIGN §2).
// The agent follows it; it never overrides it.
type QuorumState struct {
	Primary   bool `json:"primary"`   // is this node the DRBD primary?
	Quorate   bool `json:"quorate"`   // does this node currently have quorum?
	Connected int  `json:"connected"` // peers connected right now
}

// ServiceSpec describes the payload the unit should run.
type ServiceSpec struct {
	Name    string // e.g. "home-assistant"
	Image   string // pinned OCI image ref (DESIGN §8.5)
	DataDir string // path on the DRBD volume
}
