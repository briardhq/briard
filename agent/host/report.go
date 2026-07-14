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
	"briard.io/agent/notify"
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

// upgrader is the slice of guest.Manager the upgrade directives drive -- narrow so the
// dispatch is unit-testable without a live control channel. UpgradePayload is the payload
// re-pin (§7.7 primary case); Upgrade is the whole-OS system-closure switch (the rarer,
// heavier case). Both pin so a failover converges.
type upgrader interface {
	UpgradePayload(ctx context.Context, spec model.ServiceSpec, oldImage, newImage string) (guest.SnapshotRef, error)
	Upgrade(ctx context.Context, spec model.ServiceSpec, target string) (guest.SnapshotRef, error)
	Converge(ctx context.Context, spec model.ServiceSpec, target string) error // V2.0c: host-driven failover code↔data converge
	WriteCert(ctx context.Context, cert, key string) error                     // V1.6b: apply a renewed cert to the vol
}

// applyDirective acts on a directive from the controller (V1.1d down-channel). The
// `upgrade` directive (V1.2) drives guest.Manager.UpgradePayload -- health-gated with
// auto-rollback, pinning the image so a failover mid-window converges. `current` is the
// image the node serves right now (read from the guest by the caller): it's the upgrade
// baseline, i.e. UpgradePayload's rollback target. The new version isn't tracked
// in-memory -- the next observe cycle reads it back from the guest's pin -- so a chained
// v0->v1->v2 and a converged survivor both report ground truth. Runs synchronously in the
// observe loop: an upgrading node is legitimately "busy" and its status stalls until it
// finishes (the controller then reads it degraded, which it is). Unknown kinds: logged.
func applyDirective(ctx context.Context, d api.Directive, up upgrader, spec model.ServiceSpec, current string, n notify.Notifier, logf func(string, ...any)) {
	switch d.Kind {
	case api.DirectiveNoop:
		logf("directive kind=noop acked")
	case api.DirectiveLog:
		logf("directive kind=log payload=%q", d.Payload)
	case api.DirectiveUpgrade:
		if up == nil || spec.Name == "" || d.Payload == "" {
			logf("directive kind=upgrade ignored (no payload/upgrader/target on this node)")
			return
		}
		uctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
		defer cancel()
		logf("directive kind=upgrade: payload %s -> %s", current, d.Payload)
		if _, err := up.UpgradePayload(uctx, spec, current, d.Payload); err != nil {
			logf("directive upgrade failed (rolled back): %v", err)
			escalate(ctx, n, spec.Name, "payload upgrade", current+" -> "+d.Payload, err)
			return
		}
		logf("directive upgrade applied: now serving %s", d.Payload)
	case api.DirectiveUpgradeSystem:
		if up == nil || spec.Name == "" || d.Payload == "" {
			logf("directive kind=upgrade-system ignored (no target/upgrader on this node)")
			return
		}
		// The whole-OS switch is heavier than a payload re-pin (activation, service
		// restarts), so give it a longer bound.
		uctx, cancel := context.WithTimeout(ctx, 15*time.Minute)
		defer cancel()
		logf("directive kind=upgrade-system: switch to %s", d.Payload)
		if _, err := up.Upgrade(uctx, spec, d.Payload); err != nil {
			logf("directive upgrade-system failed (rolled back): %v", err)
			escalate(ctx, n, spec.Name, "OS upgrade", d.Payload, err)
			return
		}
		logf("directive upgrade-system applied: now running %s", d.Payload)
	case api.DirectiveCert:
		if up == nil || d.Payload == "" {
			logf("directive kind=cert ignored (no payload/target on this node)")
			return
		}
		var b api.CertBundle
		if err := json.Unmarshal([]byte(d.Payload), &b); err != nil {
			logf("directive cert: bad payload: %v", err)
			return
		}
		cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		if err := up.WriteCert(cctx, b.Cert, b.Key); err != nil {
			logf("directive cert (%s) failed: %v", b.Name, err)
			escalate(ctx, n, b.Name, "cert renewal", b.Name, err)
			return
		}
		logf("directive cert applied: renewed cert for %s written to the volume", b.Name)
	default:
		logf("directive kind=%q unhandled", d.Kind)
	}
}

// escalate pushes an alert when an upgrade fails (B.9 / V1.3): upgrades are rare, so this
// isn't fatigue -- and a failure includes a *wedged* rollback (the RollbackTimeout expired
// mid-recovery), the case B.9 exists to surface instead of hanging silently. Best-effort;
// nil notifier (witness) is a no-op.
func escalate(ctx context.Context, n notify.Notifier, service, kind, target string, cause error) {
	if n == nil {
		return
	}
	nctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	_ = n.Notify(nctx, notify.Alert{
		Level: notify.Warning,
		Title: "Briard: " + kind + " failed",
		Body:  fmt.Sprintf("service %s: %s to %s failed and rolled back — %v", service, kind, target, cause),
	})
}
