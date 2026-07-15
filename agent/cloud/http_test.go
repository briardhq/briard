package cloud

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"briard.io/shared/api"
)

// HTTP.Report POSTs a well-formed report to ReportPath and returns the directives handed
// back (the fused status-up + directives-down call).
func TestReportRoundTrip(t *testing.T) {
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

	ds, err := NewHTTP(srv.URL).Report(context.Background(), api.NodeStatus{NodeName: "n1"})
	if err != nil {
		t.Fatal(err)
	}
	if len(ds) != 1 || ds[0].Kind != api.DirectiveLog || ds[0].Payload != "hi" {
		t.Errorf("directives = %+v, want one log/hi", ds)
	}
}

// A control-plane error surfaces (so the observe loop can log + ride it out), not a panic.
func TestReportServerError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer srv.Close()
	if _, err := NewHTTP(srv.URL).Report(context.Background(), api.NodeStatus{NodeName: "n1"}); err == nil {
		t.Error("expected an error on 500")
	}
}
