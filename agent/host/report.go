package host

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"briard.io/agent/guest"
	"briard.io/shared/api"
	"briard.io/shared/model"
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

// upgrader is the slice of guest.Manager the upgrade directive drives -- narrow so the
// dispatch is unit-testable without a live control channel.
type upgrader interface {
	UpgradePayload(ctx context.Context, spec model.ServiceSpec, oldImage, newImage string) (guest.SnapshotRef, error)
}

// applyDirective acts on a directive from the controller (V1.1d down-channel) and
// returns the payload image the node serves afterwards. The `upgrade` directive (V1.2)
// drives guest.Manager.UpgradePayload -- health-gated with auto-rollback, pinning the
// image so a failover mid-window converges. `served` is the current image: it's the
// upgrade baseline (the rollback target) and, on success, advances to the new image so
// the caller reports the new version and a later upgrade reverts to *this* one, not the
// original. On any non-advancing outcome (other kinds, ignore, or a rolled-back upgrade)
// served is returned unchanged. Runs synchronously in the observe loop: an upgrading
// node is legitimately "busy" and its status stalls until it finishes (the controller
// then reads it degraded, which it is). Unknown kinds are logged, not fatal.
func applyDirective(ctx context.Context, d api.Directive, up upgrader, spec model.ServiceSpec, served string, logf func(string, ...any)) string {
	switch d.Kind {
	case api.DirectiveNoop:
		logf("directive kind=noop acked")
	case api.DirectiveLog:
		logf("directive kind=log payload=%q", d.Payload)
	case api.DirectiveUpgrade:
		if up == nil || spec.Name == "" || d.Payload == "" {
			logf("directive kind=upgrade ignored (no payload/upgrader/target on this node)")
			return served
		}
		uctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
		defer cancel()
		logf("directive kind=upgrade: payload %s -> %s", served, d.Payload)
		if _, err := up.UpgradePayload(uctx, spec, served, d.Payload); err != nil {
			logf("directive upgrade failed (rolled back): %v", err)
			return served // rolled back to the baseline
		}
		logf("directive upgrade applied: now serving %s", d.Payload)
		return d.Payload
	default:
		logf("directive kind=%q unhandled", d.Kind)
	}
	return served
}
