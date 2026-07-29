package model

// Role is a node's declared flock function (DESIGN §2): anchor = diskful voter
// that may host the workload; diskless = member with no storage peer (carries
// the witness vote and/or radio duties). Plain machines have no role — today
// the agent still defaults to anchor (flock-scoped roles land with the §16
// placement work, V3.0a).
type Role string

const (
	RoleAnchor   Role = "anchor"
	RoleDiskless Role = "diskless"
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

	// Units is the ordered set of systemd units the promoter starts for this service, between
	// the data mount and the VIP (V3.16d/e). Empty means the BAKED slot, whose single unit is
	// derived from Name — so a node that never had a service installed at runtime behaves
	// exactly as before. A runtime install fills this from the quadlet renderer: the pod first,
	// then its members, because starting a pod service does NOT start its containers (proven by
	// the quadlet spike).
	Units []string
	// Unit is the single unit Start/Stop/Health act on — the container that actually serves, so
	// "is the service up?" keeps one answer even when the pod has several members. Empty falls
	// back to the baked slot's derived name.
	Unit string
}
