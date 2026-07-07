package host

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"briard.io/shared/api"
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

func TestApplyDirective(t *testing.T) {
	var logs []string
	logf := func(f string, a ...any) { logs = append(logs, fmt.Sprintf(f, a...)) }
	applyDirective(api.Directive{Kind: api.DirectiveLog, Payload: "x"}, logf)
	applyDirective(api.Directive{Kind: api.DirectiveNoop}, logf)
	applyDirective(api.Directive{Kind: "weird"}, logf)
	joined := strings.Join(logs, "\n")
	for _, want := range []string{"kind=log payload=\"x\"", "kind=noop acked", `kind="weird" unhandled`} {
		if !strings.Contains(joined, want) {
			t.Errorf("logs missing %q\ngot:\n%s", want, joined)
		}
	}
}
