package host

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"briard.io/agent/guest"
	"briard.io/agent/notify"
	"briard.io/shared/api"
	"briard.io/shared/model"
)

// The reporter POSTs a well-formed report to ReportPath and applies the directives
// handed back.
func TestReporterRoundTrip(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != api.ReportPath {
			t.Errorf("path = %q, want %q", r.URL.Path, api.ReportPath)
		}
		var req api.ReportRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatal(err)
		}
		if req.Status.NodeName != "n1" {
			t.Errorf("reported node = %q, want n1", req.Status.NodeName)
		}
		json.NewEncoder(w).Encode(api.ReportResponse{
			Directives: []api.Directive{{Kind: api.DirectiveLog, Payload: "hi"}},
		})
	}))
	defer srv.Close()

	rep := newReporter(srv.URL)
	ds, err := rep.report(context.Background(), api.NodeStatus{NodeName: "n1"})
	if err != nil {
		t.Fatal(err)
	}
	if len(ds) != 1 || ds[0].Kind != api.DirectiveLog || ds[0].Payload != "hi" {
		t.Errorf("directives = %+v, want one log/hi", ds)
	}
}

// A controller error surfaces (so the observe loop can log + ride it out), not a panic.
func TestReporterServerError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer srv.Close()
	if _, err := newReporter(srv.URL).report(context.Background(), api.NodeStatus{NodeName: "n1"}); err == nil {
		t.Error("expected an error on 500")
	}
}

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
	applyDirective(context.Background(), api.Directive{Kind: api.DirectiveLog, Payload: "x"}, nil, spec, "img:v0", nil, logf)
	applyDirective(context.Background(), api.Directive{Kind: api.DirectiveNoop}, nil, spec, "img:v0", nil, logf)
	applyDirective(context.Background(), api.Directive{Kind: "weird"}, nil, spec, "img:v0", nil, logf)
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
	applyDirective(context.Background(), api.Directive{Kind: api.DirectiveUpgrade, Payload: "briard-dummy:v1"}, up, spec, "briard-dummy:v0", nil, func(string, ...any) {})
	if !up.called || up.oldImg != "briard-dummy:v0" || up.newImg != "briard-dummy:v1" || up.spec.Name != "dummy" {
		t.Errorf("UpgradePayload call = %+v (called=%v), want dummy v0->v1", up, up.called)
	}
}

// The upgrade baseline is whatever the caller read from the guest -- so a node already on
// v1 (converged) chains v1->v2, reverting to v1, not the original v0.
func TestApplyDirectiveUpgradeBaselineIsCurrent(t *testing.T) {
	up := &fakeUpgrader{}
	spec := model.ServiceSpec{Name: "dummy", Image: "briard-dummy:v0", DataDir: "/d"}
	applyDirective(context.Background(), api.Directive{Kind: api.DirectiveUpgrade, Payload: "briard-dummy:v2"}, up, spec, "briard-dummy:v1", nil, func(string, ...any) {})
	if up.oldImg != "briard-dummy:v1" || up.newImg != "briard-dummy:v2" {
		t.Errorf("upgrade baseline = %q->%q, want the current v1->v2", up.oldImg, up.newImg)
	}
}

// An upgrade-system directive drives Manager.Upgrade with the target system closure
// (the whole-OS switch); Upgrade derives its own rollback point from the guest.
func TestApplyDirectiveUpgradeSystem(t *testing.T) {
	up := &fakeUpgrader{}
	spec := model.ServiceSpec{Name: "briard-payload", DataDir: "/var/lib/briard/dummy"}
	applyDirective(context.Background(), api.Directive{Kind: api.DirectiveUpgradeSystem, Payload: "/nix/store/abc-nixos-system"}, up, spec, "img:v0", nil, func(string, ...any) {})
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
	applyDirective(context.Background(), api.Directive{Kind: api.DirectiveUpgrade, Payload: "briard-dummy:v1"}, up, spec, "briard-dummy:v0", fn, func(string, ...any) {})
	if len(fn.alerts) != 1 || fn.alerts[0].Level != notify.Warning {
		t.Fatalf("a failed upgrade must escalate one warning, got %+v", fn.alerts)
	}
	// A successful upgrade must NOT escalate.
	up2, fn2 := &fakeUpgrader{}, &fakeNotifier{}
	applyDirective(context.Background(), api.Directive{Kind: api.DirectiveUpgrade, Payload: "briard-dummy:v1"}, up2, spec, "briard-dummy:v0", fn2, func(string, ...any) {})
	if len(fn2.alerts) != 0 {
		t.Errorf("a successful upgrade must not escalate, got %+v", fn2.alerts)
	}
}

// A cert directive (V1.6b) writes the pushed-down cert/key to the volume via the guest.
func TestApplyDirectiveCert(t *testing.T) {
	up := &fakeUpgrader{}
	bundle, _ := json.Marshal(api.CertBundle{Name: "briard.test", Cert: "CERTPEM", Key: "KEYPEM"})
	applyDirective(context.Background(), api.Directive{Kind: api.DirectiveCert, Payload: string(bundle)}, up, model.ServiceSpec{Name: "briard-payload"}, "", nil, func(string, ...any) {})
	if up.certCert != "CERTPEM" || up.certKey != "KEYPEM" {
		t.Errorf("WriteCert got cert=%q key=%q, want the pushed bundle", up.certCert, up.certKey)
	}
}

// A node with no payload (witness / empty spec) ignores an upgrade directive.
func TestApplyDirectiveUpgradeIgnoredWithoutTarget(t *testing.T) {
	up := &fakeUpgrader{}
	applyDirective(context.Background(), api.Directive{Kind: api.DirectiveUpgrade, Payload: "x"}, up, model.ServiceSpec{}, "", nil, func(string, ...any) {})
	if up.called {
		t.Error("must not upgrade when the node has no payload spec")
	}
}
