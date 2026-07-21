package host

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"time"

	"briard.io/agent/guest"
	"briard.io/shared/api"
	"briard.io/shared/model"
	"briard.io/shared/notify"
)

// certRequester holds the node-side state of the CSR renewal handshake (V2.2b). On a
// DirectiveCertRequest it generates a fresh keypair + CSR -- the private key stays home
// ([[cloud-issues-certs-not-node]]) -- stashing the key until the signed cert returns and
// queuing the CSR to ride the next report up. On the DirectiveCert it pairs the returned
// cert with the stashed key and writes both to the replicated volume. In-memory only: a
// restart drops the stash, and the cloud simply re-requests a CSR on its next tick.
type certRequester struct {
	name       string // the DNS name in flight
	keyPEM     string // the stashed private key awaiting its cert
	pendingCSR []byte // DER CSR to upload on the next report; cleared once uploaded
}

// request generates a keypair + CSR for name, stashing the key and queuing the CSR upload.
func (cr *certRequester) request(name string) error {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{
		Subject:  pkix.Name{CommonName: name},
		DNSNames: []string{name},
	}, key)
	if err != nil {
		return err
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return err
	}
	cr.name = name
	cr.keyPEM = string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}))
	cr.pendingCSR = der
	return nil
}

// keyFor returns the stashed key paired with name (a cert just arrived), or "" when the node
// holds no matching key -- e.g. a restart lost the stash, so the cloud must re-request.
func (cr *certRequester) keyFor(name string) string {
	if cr != nil && cr.name == name {
		return cr.keyPEM
	}
	return ""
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
// applyDirective returns the op's terminal outcome (V2.3): done, rolled-back (an upgrade the
// health-gate reverted), or failed (couldn't apply / no clean revert). The caller reports it
// back so the cloud moves the intent terminal -- the durable answer a post-outage reconcile
// polls. Re-delivery of an already-applied directive is an idempotent no-op that re-reports done.
func applyDirective(ctx context.Context, d api.Directive, up upgrader, spec model.ServiceSpec, current string, n notify.Notifier, cr *certRequester, logf func(string, ...any)) api.DirectiveOutcome {
	done := api.DirectiveOutcome{ID: d.ID, State: api.OutcomeDone}
	failed := func(detail string) api.DirectiveOutcome {
		return api.DirectiveOutcome{ID: d.ID, State: api.OutcomeFailed, Detail: detail}
	}
	rolledBack := func(detail string) api.DirectiveOutcome {
		return api.DirectiveOutcome{ID: d.ID, State: api.OutcomeRolledBack, Detail: detail}
	}
	switch d.Kind {
	case api.DirectiveNoop:
		logf("directive kind=noop acked")
		return done
	case api.DirectiveLog:
		logf("directive kind=log payload=%q", d.Payload)
		return done
	case api.DirectiveUpgrade:
		if up == nil || spec.Name == "" || d.Payload == "" {
			logf("directive kind=upgrade ignored (no payload/upgrader/target on this node)")
			return failed("no payload/upgrader/target on this node")
		}
		uctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
		defer cancel()
		logf("directive kind=upgrade: payload %s -> %s", current, d.Payload)
		if _, err := up.UpgradePayload(uctx, spec, current, d.Payload); err != nil {
			logf("directive upgrade failed (rolled back): %v", err)
			escalate(ctx, n, spec.Name, "payload upgrade", current+" -> "+d.Payload, err)
			return rolledBack(err.Error())
		}
		logf("directive upgrade applied: now serving %s", d.Payload)
		return done
	case api.DirectiveUpgradeSystem:
		if up == nil || spec.Name == "" || d.Payload == "" {
			logf("directive kind=upgrade-system ignored (no target/upgrader on this node)")
			return failed("no target/upgrader on this node")
		}
		// The whole-OS switch is heavier than a payload re-pin (activation, service
		// restarts), so give it a longer bound.
		uctx, cancel := context.WithTimeout(ctx, 15*time.Minute)
		defer cancel()
		logf("directive kind=upgrade-system: switch to %s", d.Payload)
		if _, err := up.Upgrade(uctx, spec, d.Payload); err != nil {
			logf("directive upgrade-system failed (rolled back): %v", err)
			escalate(ctx, n, spec.Name, "OS upgrade", d.Payload, err)
			return rolledBack(err.Error())
		}
		logf("directive upgrade-system applied: now running %s", d.Payload)
		return done
	case api.DirectiveCertRequest:
		if up == nil || d.Payload == "" || cr == nil {
			logf("directive kind=cert-request ignored (no payload/target on this node)")
			return failed("no target on this node")
		}
		if err := cr.request(d.Payload); err != nil {
			logf("directive cert-request (%s): could not build CSR: %v", d.Payload, err)
			return failed(err.Error())
		}
		logf("directive cert-request: generated a keypair + CSR for %s (uploads on the next report)", d.Payload)
		return done
	case api.DirectiveCert:
		if up == nil || d.Payload == "" {
			logf("directive kind=cert ignored (no payload/target on this node)")
			return failed("no target on this node")
		}
		var b api.CertBundle
		if err := json.Unmarshal([]byte(d.Payload), &b); err != nil {
			logf("directive cert: bad payload: %v", err)
			return failed("bad payload")
		}
		key := cr.keyFor(b.Name)
		if key == "" {
			logf("directive cert (%s): no matching key held -- awaiting a fresh cert-request", b.Name)
			return failed("no matching key held")
		}
		cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		if err := up.WriteCert(cctx, b.Cert, key); err != nil {
			logf("directive cert (%s) failed: %v", b.Name, err)
			escalate(ctx, n, b.Name, "cert renewal", b.Name, err)
			return failed(err.Error())
		}
		logf("directive cert applied: renewed cert for %s written to the volume", b.Name)
		return done
	default:
		logf("directive kind=%q unhandled", d.Kind)
		return failed("unhandled kind " + d.Kind)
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
