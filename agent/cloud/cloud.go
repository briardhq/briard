package cloud

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"briard.io/shared/api"
)

// CloudClient is the agent↔cloud seam -- the one path to the control plane (AGENTS §5).
// Report fuses status-up + directives-down into the single node-initiated call the wire
// actually makes (shared/api ReportRequest/ReportResponse), so it works from behind NAT.
// HTTP talks to the real control plane; Stub keeps tests off the network.
type CloudClient interface {
	Register(ctx context.Context, info api.NodeInfo) (api.Assignment, error)
	Report(ctx context.Context, status api.NodeStatus) ([]api.Directive, error)
}

// HTTP is the real CloudClient: it speaks the shared/api seam to the control plane over
// HTTP. Node-initiated (outbound POST), so it works from behind NAT -- the v2-cloud shape.
type HTTP struct {
	reportURL   string
	registerURL string
	token       string // bearer presented on every call (V2.0g); "" -> none
	hc          *http.Client
}

// NewHTTP builds a client that talks to base (the controller/cloud root URL), presenting
// token as a bearer on every call (token "" -> no Authorization header).
func NewHTTP(base, token string) *HTTP {
	base = strings.TrimRight(base, "/")
	return &HTTP{
		reportURL:   base + api.ReportPath,
		registerURL: base + api.RegisterPath,
		token:       token,
		hc:          &http.Client{Timeout: 5 * time.Second},
	}
}

// auth sets the bearer header on req when a token is configured.
func (h *HTTP) auth(req *http.Request) {
	if h.token != "" {
		req.Header.Set("Authorization", "Bearer "+h.token)
	}
}

// Report POSTs this node's status up to the control plane and returns any directives it
// hands back in the same response.
func (h *HTTP) Report(ctx context.Context, st api.NodeStatus) ([]api.Directive, error) {
	body, err := json.Marshal(api.ReportRequest{Status: st})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, h.reportURL, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	h.auth(req)
	resp, err := h.hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("controller %s: %s", h.reportURL, resp.Status)
	}
	var rr api.ReportResponse
	if err := json.NewDecoder(resp.Body).Decode(&rr); err != nil {
		return nil, err
	}
	return rr.Directives, nil
}

// Register POSTs this node's NodeInfo up and returns the tenant/role Assignment the cloud
// hands back -- the node's first-contact identity call.
func (h *HTTP) Register(ctx context.Context, info api.NodeInfo) (api.Assignment, error) {
	body, err := json.Marshal(info)
	if err != nil {
		return api.Assignment{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, h.registerURL, bytes.NewReader(body))
	if err != nil {
		return api.Assignment{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	h.auth(req)
	resp, err := h.hc.Do(req)
	if err != nil {
		return api.Assignment{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return api.Assignment{}, fmt.Errorf("cloud %s: %s", h.registerURL, resp.Status)
	}
	var a api.Assignment
	if err := json.NewDecoder(resp.Body).Decode(&a); err != nil {
		return api.Assignment{}, err
	}
	return a, nil
}

// Stub is an in-memory CloudClient for tests and standalone wiring: Report returns its
// canned directives and drops the status; Register returns its canned Assignment.
type Stub struct {
	Assignment api.Assignment
	Directives []api.Directive
}

func (s Stub) Register(context.Context, api.NodeInfo) (api.Assignment, error) {
	return s.Assignment, nil
}
func (s Stub) Report(context.Context, api.NodeStatus) ([]api.Directive, error) {
	return s.Directives, nil
}

var (
	_ CloudClient = (*HTTP)(nil)
	_ CloudClient = Stub{}
)
