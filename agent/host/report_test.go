package host

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"briard.io/agent/guest"
	"briard.io/shared/api"
	"briard.io/shared/model"
	"briard.io/shared/notify"
)

// fakeUpgrader records the upgrade call a directive drives.
type fakeUpgrader struct {
	spec           model.ServiceSpec
	oldImg, newImg string
	target         string // Upgrade's system closure (whole-OS)
	certCert       string // WriteCert's cert PEM
	certKey        string // WriteCert's key PEM
	err            error
	called         bool
	sysCalled      bool
	convCalled     bool
}

func (f *fakeUpgrader) UpgradePayload(_ context.Context, spec model.ServiceSpec, oldImage, newImage string) (guest.SnapshotRef, error) {
	f.called, f.spec, f.oldImg, f.newImg = true, spec, oldImage, newImage
	return guest.SnapshotRef{}, f.err
}

func (f *fakeUpgrader) Upgrade(_ context.Context, spec model.ServiceSpec, target string) (guest.SnapshotRef, error) {
	f.sysCalled, f.spec, f.target = true, spec, target
	return guest.SnapshotRef{}, f.err
}

func (f *fakeUpgrader) Converge(_ context.Context, spec model.ServiceSpec, target string) error {
	f.convCalled, f.spec, f.target = true, spec, target
	return f.err
}

func (f *fakeUpgrader) WriteCert(_ context.Context, cert, key string) error {
	f.certCert, f.certKey = cert, key
	return f.err
}

func TestApplyDirective(t *testing.T) {
	var logs []string
	logf := func(f string, a ...any) { logs = append(logs, fmt.Sprintf(f, a...)) }
	spec := model.ServiceSpec{Name: "dummy", Image: "img:v0"}
	applyDirective(context.Background(), api.Directive{Kind: api.DirectiveLog, Payload: "x"}, nil, spec, "img:v0", nil, nil, logf)
	applyDirective(context.Background(), api.Directive{Kind: api.DirectiveNoop}, nil, spec, "img:v0", nil, nil, logf)
	applyDirective(context.Background(), api.Directive{Kind: "weird"}, nil, spec, "img:v0", nil, nil, logf)
	joined := strings.Join(logs, "\n")
	for _, want := range []string{"kind=log payload=\"x\"", "kind=noop acked", `kind="weird" unhandled`} {
		if !strings.Contains(joined, want) {
			t.Errorf("logs missing %q\ngot:\n%s", want, joined)
		}
	}
}

// An upgrade directive drives Manager.UpgradePayload with the node's *current* served
// image as the baseline (UpgradePayload's rollback target) and the directive payload as
// the new image. The new version is not tracked in-memory -- the observe loop re-reads it
// from the guest pin next cycle -- so this just asserts the baseline is threaded through.
func TestApplyDirectiveUpgrade(t *testing.T) {
	up := &fakeUpgrader{}
	spec := model.ServiceSpec{Name: "dummy", Image: "briard-dummy:v0", DataDir: "/var/lib/briard/dummy"}
	applyDirective(context.Background(), api.Directive{Kind: api.DirectiveUpgrade, Payload: "briard-dummy:v1"}, up, spec, "briard-dummy:v0", nil, nil, func(string, ...any) {})
	if !up.called || up.oldImg != "briard-dummy:v0" || up.newImg != "briard-dummy:v1" || up.spec.Name != "dummy" {
		t.Errorf("UpgradePayload call = %+v (called=%v), want dummy v0->v1", up, up.called)
	}
}

// The upgrade baseline is whatever the caller read from the guest -- so a node already on
// v1 (converged) chains v1->v2, reverting to v1, not the original v0.
func TestApplyDirectiveUpgradeBaselineIsCurrent(t *testing.T) {
	up := &fakeUpgrader{}
	spec := model.ServiceSpec{Name: "dummy", Image: "briard-dummy:v0", DataDir: "/d"}
	applyDirective(context.Background(), api.Directive{Kind: api.DirectiveUpgrade, Payload: "briard-dummy:v2"}, up, spec, "briard-dummy:v1", nil, nil, func(string, ...any) {})
	if up.oldImg != "briard-dummy:v1" || up.newImg != "briard-dummy:v2" {
		t.Errorf("upgrade baseline = %q->%q, want the current v1->v2", up.oldImg, up.newImg)
	}
}

// An upgrade-system directive drives Manager.Upgrade with the target system closure
// (the whole-OS switch); Upgrade derives its own rollback point from the guest.
func TestApplyDirectiveUpgradeSystem(t *testing.T) {
	up := &fakeUpgrader{}
	spec := model.ServiceSpec{Name: "briard-payload", DataDir: "/var/lib/briard/dummy"}
	applyDirective(context.Background(), api.Directive{Kind: api.DirectiveUpgradeSystem, Payload: "/nix/store/abc-nixos-system"}, up, spec, "img:v0", nil, nil, func(string, ...any) {})
	if !up.sysCalled || up.target != "/nix/store/abc-nixos-system" || up.called {
		t.Errorf("Upgrade call = %+v, want the OS switch to the target closure (not UpgradePayload)", up)
	}
}

// A failed upgrade (rolled back — including a wedged, timed-out rollback) escalates via
// the notifier (B.9): upgrades are rare, so this is a real signal, not fatigue.
func TestApplyDirectiveUpgradeEscalates(t *testing.T) {
	up := &fakeUpgrader{err: fmt.Errorf("health-gate tripped -> rolled back")}
	fn := &fakeNotifier{}
	spec := model.ServiceSpec{Name: "dummy", Image: "briard-dummy:v0"}
	applyDirective(context.Background(), api.Directive{Kind: api.DirectiveUpgrade, Payload: "briard-dummy:v1"}, up, spec, "briard-dummy:v0", fn, nil, func(string, ...any) {})
	if len(fn.alerts) != 1 || fn.alerts[0].Level != notify.Warning {
		t.Fatalf("a failed upgrade must escalate one warning, got %+v", fn.alerts)
	}
	// A successful upgrade must NOT escalate.
	up2, fn2 := &fakeUpgrader{}, &fakeNotifier{}
	applyDirective(context.Background(), api.Directive{Kind: api.DirectiveUpgrade, Payload: "briard-dummy:v1"}, up2, spec, "briard-dummy:v0", fn2, nil, func(string, ...any) {})
	if len(fn2.alerts) != 0 {
		t.Errorf("a successful upgrade must not escalate, got %+v", fn2.alerts)
	}
}

// The V2.2b cert handshake: a cert-request makes the node generate a keypair + CSR and queue
// it for upload; the follow-up cert directive pairs the returned cert with the node's stashed
// key and writes both to the volume. The key is node-generated and never came from the cloud.
func TestApplyDirectiveCert(t *testing.T) {
	up := &fakeUpgrader{}
	cr := &certRequester{}
	// Leg 1: the cloud asks for a CSR.
	applyDirective(context.Background(), api.Directive{Kind: api.DirectiveCertRequest, Payload: "briard.test"}, up, model.ServiceSpec{Name: "briard-payload"}, "", nil, cr, func(string, ...any) {})
	if cr.pendingCSR == nil || cr.keyPEM == "" {
		t.Fatal("cert-request must generate a keypair + a CSR queued for upload")
	}
	if _, err := x509.ParseCertificateRequest(cr.pendingCSR); err != nil {
		t.Fatalf("queued CSR does not parse: %v", err)
	}
	// Leg 3: the signed cert (cert-only) arrives and is paired with the stashed key.
	bundle, _ := json.Marshal(api.CertBundle{Name: "briard.test", Cert: "CERTPEM"})
	applyDirective(context.Background(), api.Directive{Kind: api.DirectiveCert, Payload: string(bundle)}, up, model.ServiceSpec{Name: "briard-payload"}, "", nil, cr, func(string, ...any) {})
	if up.certCert != "CERTPEM" || up.certKey != cr.keyPEM {
		t.Errorf("WriteCert got cert=%q key=%q, want the cert paired with the node's stashed key", up.certCert, up.certKey)
	}
}

// A cert directive with no matching stashed key (e.g. a restart lost it) is skipped, not
// applied with a mismatched key -- the cloud re-requests a CSR on its next tick.
func TestApplyDirectiveCertNoKeySkips(t *testing.T) {
	up := &fakeUpgrader{}
	bundle, _ := json.Marshal(api.CertBundle{Name: "briard.test", Cert: "CERTPEM"})
	applyDirective(context.Background(), api.Directive{Kind: api.DirectiveCert, Payload: string(bundle)}, up, model.ServiceSpec{Name: "briard-payload"}, "", nil, &certRequester{}, func(string, ...any) {})
	if up.certCert != "" {
		t.Errorf("cert with no held key must be skipped, got WriteCert cert=%q", up.certCert)
	}
}

// V2.3: applyDirective returns the terminal outcome the node reports back -- done on success,
// rolled-back on an upgrade the health-gate reverts, failed when it can't apply.
func TestApplyDirectiveOutcome(t *testing.T) {
	spec := model.ServiceSpec{Name: "dummy", Image: "briard-dummy:v0", DataDir: "/d"}
	nolog := func(string, ...any) {}

	if o := applyDirective(context.Background(), api.Directive{ID: "1", Kind: api.DirectiveNoop}, nil, spec, "", nil, nil, nolog); o.ID != "1" || o.State != api.OutcomeDone {
		t.Errorf("noop outcome = %+v, want done id=1", o)
	}
	up := &fakeUpgrader{}
	if o := applyDirective(context.Background(), api.Directive{ID: "2", Kind: api.DirectiveUpgrade, Payload: "briard-dummy:v1"}, up, spec, "briard-dummy:v0", nil, nil, nolog); o.State != api.OutcomeDone {
		t.Errorf("upgrade outcome = %+v, want done", o)
	}
	upErr := &fakeUpgrader{err: fmt.Errorf("gate tripped")}
	if o := applyDirective(context.Background(), api.Directive{ID: "3", Kind: api.DirectiveUpgrade, Payload: "briard-dummy:v1"}, upErr, spec, "briard-dummy:v0", &fakeNotifier{}, nil, nolog); o.State != api.OutcomeRolledBack {
		t.Errorf("failed-upgrade outcome = %+v, want rolled-back", o)
	}
	if o := applyDirective(context.Background(), api.Directive{ID: "4", Kind: "weird"}, nil, spec, "", nil, nil, nolog); o.State != api.OutcomeFailed {
		t.Errorf("unhandled outcome = %+v, want failed", o)
	}
}

// A node with no payload (witness / empty spec) ignores an upgrade directive.
func TestApplyDirectiveUpgradeIgnoredWithoutTarget(t *testing.T) {
	up := &fakeUpgrader{}
	applyDirective(context.Background(), api.Directive{Kind: api.DirectiveUpgrade, Payload: "x"}, up, model.ServiceSpec{}, "", nil, nil, func(string, ...any) {})
	if up.called {
		t.Error("must not upgrade when the node has no payload spec")
	}
}
