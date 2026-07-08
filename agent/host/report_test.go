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

// fakeUpgrader records the UpgradePayload call the upgrade directive drives.
type fakeUpgrader struct {
	spec           model.ServiceSpec
	oldImg, newImg string
	err            error
	called         bool
}

func (f *fakeUpgrader) UpgradePayload(_ context.Context, spec model.ServiceSpec, oldImage, newImage string) (guest.SnapshotRef, error) {
	f.called, f.spec, f.oldImg, f.newImg = true, spec, oldImage, newImage
	return guest.SnapshotRef{}, f.err
}

func TestApplyDirective(t *testing.T) {
	var logs []string
	logf := func(f string, a ...any) { logs = append(logs, fmt.Sprintf(f, a...)) }
	spec := model.ServiceSpec{Name: "dummy", Image: "img:v0"}
	applyDirective(context.Background(), api.Directive{Kind: api.DirectiveLog, Payload: "x"}, nil, spec, "img:v0", logf)
	applyDirective(context.Background(), api.Directive{Kind: api.DirectiveNoop}, nil, spec, "img:v0", logf)
	applyDirective(context.Background(), api.Directive{Kind: "weird"}, nil, spec, "img:v0", logf)
	joined := strings.Join(logs, "\n")
	for _, want := range []string{"kind=log payload=\"x\"", "kind=noop acked", `kind="weird" unhandled`} {
		if !strings.Contains(joined, want) {
			t.Errorf("logs missing %q\ngot:\n%s", want, joined)
		}
	}
}

// An upgrade directive drives Manager.UpgradePayload with the *served* image as the
// baseline (not the static spec) and the directive payload as the new image, and on
// success returns the new image so the node advances its reported/rollback baseline.
func TestApplyDirectiveUpgrade(t *testing.T) {
	up := &fakeUpgrader{}
	spec := model.ServiceSpec{Name: "dummy", Image: "briard-dummy:v0", DataDir: "/var/lib/briard/dummy"}
	got := applyDirective(context.Background(), api.Directive{Kind: api.DirectiveUpgrade, Payload: "briard-dummy:v1"}, up, spec, "briard-dummy:v0", func(string, ...any) {})
	if !up.called || up.oldImg != "briard-dummy:v0" || up.newImg != "briard-dummy:v1" || up.spec.Name != "dummy" {
		t.Errorf("UpgradePayload call = %+v (called=%v), want dummy v0->v1", up, up.called)
	}
	if got != "briard-dummy:v1" {
		t.Errorf("served after upgrade = %q, want briard-dummy:v1", got)
	}
}

// Chained upgrades revert to the *previous* image, not the original: after v0->v1, a
// v1->v2 upgrade uses v1 as its baseline (the rollback target), from the served value
// the observe loop threads through.
func TestApplyDirectiveUpgradeChains(t *testing.T) {
	up := &fakeUpgrader{}
	spec := model.ServiceSpec{Name: "dummy", Image: "briard-dummy:v0", DataDir: "/d"}
	served := "briard-dummy:v0"
	served = applyDirective(context.Background(), api.Directive{Kind: api.DirectiveUpgrade, Payload: "briard-dummy:v1"}, up, spec, served, func(string, ...any) {})
	served = applyDirective(context.Background(), api.Directive{Kind: api.DirectiveUpgrade, Payload: "briard-dummy:v2"}, up, spec, served, func(string, ...any) {})
	if up.oldImg != "briard-dummy:v1" || up.newImg != "briard-dummy:v2" {
		t.Errorf("second upgrade baseline = %q->%q, want v1->v2", up.oldImg, up.newImg)
	}
	if served != "briard-dummy:v2" {
		t.Errorf("served = %q, want briard-dummy:v2", served)
	}
}

// A rolled-back upgrade leaves the served image unchanged (the baseline it reverted to).
func TestApplyDirectiveUpgradeRollbackKeepsBaseline(t *testing.T) {
	up := &fakeUpgrader{err: fmt.Errorf("health-gate tripped")}
	spec := model.ServiceSpec{Name: "dummy", Image: "briard-dummy:v0", DataDir: "/d"}
	got := applyDirective(context.Background(), api.Directive{Kind: api.DirectiveUpgrade, Payload: "briard-dummy:v1"}, up, spec, "briard-dummy:v0", func(string, ...any) {})
	if got != "briard-dummy:v0" {
		t.Errorf("served after rollback = %q, want the unchanged baseline briard-dummy:v0", got)
	}
}

// A node with no payload (witness / empty spec) ignores an upgrade directive.
func TestApplyDirectiveUpgradeIgnoredWithoutTarget(t *testing.T) {
	up := &fakeUpgrader{}
	got := applyDirective(context.Background(), api.Directive{Kind: api.DirectiveUpgrade, Payload: "x"}, up, model.ServiceSpec{}, "", func(string, ...any) {})
	if up.called {
		t.Error("must not upgrade when the node has no payload spec")
	}
	if got != "" {
		t.Errorf("served = %q, want unchanged empty", got)
	}
}
