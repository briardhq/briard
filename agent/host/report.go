package host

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

// reporter POSTs this node's NodeStatus up to the fleet controller and returns any
// directives it hands back (the shared/api north-bound seam, V1.1d). Node-initiated
// (outbound POST), so it works from behind NAT -- the v2-cloud shape, rehearsed here.
type reporter struct {
	url string
	hc  *http.Client
}

func newReporter(base string) *reporter {
	return &reporter{
		url: strings.TrimRight(base, "/") + api.ReportPath,
		hc:  &http.Client{Timeout: 5 * time.Second},
	}
}

func (r *reporter) report(ctx context.Context, st api.NodeStatus) ([]api.Directive, error) {
	body, err := json.Marshal(api.ReportRequest{Status: st})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := r.hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("controller %s: %s", r.url, resp.Status)
	}
	var rr api.ReportResponse
	if err := json.NewDecoder(resp.Body).Decode(&rr); err != nil {
		return nil, err
	}
	return rr.Directives, nil
}

// applyDirective acts on a directive from the controller. V1.1d handles the cheap,
// safe kinds that prove the down-channel; the switch is the extension point where
// V1.2 adds "upgrade" (routed to guest.Manager). Unknown kinds are logged, not fatal.
func applyDirective(d api.Directive, logf func(string, ...any)) {
	switch d.Kind {
	case api.DirectiveNoop:
		logf("directive kind=noop acked")
	case api.DirectiveLog:
		logf("directive kind=log payload=%q", d.Payload)
	default:
		logf("directive kind=%q unhandled", d.Kind)
	}
}
