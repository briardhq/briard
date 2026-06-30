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
	NodeName string
	Role     model.Role
	Quorum   model.QuorumState
	Healthy  bool
}

// Directive is an instruction the cloud sends down (upgrade, config, role change).
type Directive struct {
	Kind    string // e.g. "upgrade", "set-role"
	Payload string // opaque to transport; interpreted by core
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
