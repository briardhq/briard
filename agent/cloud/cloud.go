package cloud

import (
	"context"

	"briard.io/shared/api"
)

// CloudClient is the agent↔cloud seam. The filestub impl lets the whole cloud
// stay stubbed in v0; the http impl (later) talks to the real control plane over
// the same shared/api contract, so the agent is unchanged.
type CloudClient interface {
	Register(ctx context.Context, info api.NodeInfo) (api.Assignment, error)
	ReportStatus(ctx context.Context, status api.NodeStatus) error
	PollDirectives(ctx context.Context) ([]api.Directive, error)
}

// Stub is an in-memory CloudClient for core tests and v0 wiring. The file-backed
// v0 impl (reads directives from local YAML) lands when core needs it.
type Stub struct {
	Assignment api.Assignment
	Directives []api.Directive
}

func (s Stub) Register(context.Context, api.NodeInfo) (api.Assignment, error) {
	return s.Assignment, nil
}
func (Stub) ReportStatus(context.Context, api.NodeStatus) error { return nil }
func (s Stub) PollDirectives(context.Context) ([]api.Directive, error) {
	return s.Directives, nil
}

var _ CloudClient = Stub{}
