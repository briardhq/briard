package cloud

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"briard.io/shared/api"
)

// The report is api.Report's six fields at FailureReportPath and nothing else: no token, and no
// field a node's identity could ride in.
func TestSendReportPostsTheReportAlone(t *testing.T) {
	var header http.Header
	var path string
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path, header = r.URL.Path, r.Header.Clone()
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		_, _ = w.Write([]byte(`{"reference":"K7Q2-M4"}`))
	}))
	defer srv.Close()
	ref, err := SendReport(context.Background(), srv.URL+"/", api.Report{
		Kind: "install", Step: "vm image", Release: "v1", OS: "Ubuntu", Text: "it broke", Contact: "a@example.org"})
	if err != nil || ref != "K7Q2-M4" {
		t.Fatalf("SendReport = %q, %v", ref, err)
	}
	if path != api.FailureReportPath {
		t.Errorf("path = %q, want %q", path, api.FailureReportPath)
	}
	if got := header.Get("Authorization"); got != "" {
		t.Errorf("a report carries no token, got %q", got)
	}
	want := map[string]any{"kind": "install", "step": "vm image", "release": "v1", "os": "Ubuntu", "text": "it broke", "contact": "a@example.org"}
	if len(body) != len(want) {
		t.Errorf("body = %v, want exactly %v", body, want)
	}
	for k, v := range want {
		if body[k] != v {
			t.Errorf("%s = %v, want %v", k, body[k], v)
		}
	}
}

// A refusal, and an answer with no reference, are errors: the person is told it did not arrive.
func TestSendReportFailsWithoutAReference(t *testing.T) {
	for name, tc := range map[string]struct {
		code int
		body string
		want string
	}{
		"refused":      {http.StatusTooManyRequests, `{"error":"too many reports today"}`, "too many reports today"},
		"no reference": {http.StatusOK, `{}`, "no reference"},
		"not ours":     {http.StatusOK, `<html>sign in to the hotel wifi</html>`, "no reference"},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(tc.code)
			_, _ = w.Write([]byte(tc.body))
		}))
		if ref, err := SendReport(context.Background(), srv.URL, api.Report{Text: "x"}); err == nil || !strings.Contains(err.Error(), tc.want) || ref != "" {
			t.Errorf("%s: SendReport = %q, %v; want an error with %q", name, ref, err, tc.want)
		}
		srv.Close()
	}
	if ref, err := SendReport(context.Background(), "http://127.0.0.1:1", api.Report{Text: "x"}); err == nil ||
		!strings.HasPrefix(err.Error(), "could not reach 127.0.0.1 (") || ref != "" {
		t.Errorf("nothing there: SendReport = %q, %v", ref, err)
	}
}
