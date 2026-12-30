package cli

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"briard.io/agent/host"
	"briard.io/shared/api"
)

// TestReportSendsOnlyAfterYes: `briard report send` prints the text, and nothing but a typed yes
// sends it.
func TestReportSendsOnlyAfterYes(t *testing.T) {
	var got []api.Report
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var rep api.Report
		_ = json.NewDecoder(r.Body).Decode(&rep)
		got = append(got, rep)
		_ = json.NewEncoder(w).Encode(api.ReportReceipt{Reference: "K7QX"})
	}))
	defer s.Close()
	t.Setenv("CASA_URL", s.URL)
	dir, in := host.FailuresDir, reportInput
	defer func() { host.FailuresDir, reportInput = dir, in }()
	host.FailuresDir = t.TempDir()
	put := func(id, text string, age time.Duration) {
		b, _ := json.Marshal(host.Failure{ID: id, Kind: "guest", Title: "it broke", At: time.Now().Add(-age), Text: text})
		if err := os.WriteFile(filepath.Join(host.FailuresDir, id+".json"), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	run := func(typed string, args ...string) (int, string) {
		reportInput = strings.NewReader(typed)
		var out bytes.Buffer
		code := runReport(t.Context(), args, &out, &out)
		return code, out.String()
	}
	if code, out := run(""); code != 0 || !strings.Contains(out, "no reports") {
		t.Errorf("no reports: %d %q", code, out)
	}
	put("aaaaaa", "the older text", 2*time.Hour)
	put("bbbbbb", "the newer text", time.Hour)
	if code, out := run(""); code != 0 || !strings.Contains(out, "aaaaaa") || !strings.Contains(out, "bbbbbb") {
		t.Errorf("list: %d %q", code, out)
	}
	if code, out := run("", "show"); code != 0 || !strings.Contains(out, "the newer text") || strings.Contains(out, "older") {
		t.Errorf("show: %d %q", code, out)
	}
	for _, typed := range []string{"", "\n", "n\n", "send\n"} {
		if code, out := run(typed, "send"); code == 0 || !strings.Contains(out, "nothing was sent") {
			t.Errorf("answered %q: %d %q", typed, code, out)
		}
	}
	if len(got) != 0 {
		t.Fatalf("%d reports were sent without a yes", len(got))
	}
	if code, out := run("y\nme@example.org\n", "send", "aaaaaa"); code != 0 || !strings.Contains(out, "K7QX") {
		t.Errorf("send: %d %q", code, out)
	}
	if len(got) != 1 || got[0].Text != "the older text" || got[0].Contact != "me@example.org" {
		t.Errorf("sent %+v", got)
	}
	if code, out := run("y\n\n", "send", "aaaaaa"); code != 0 || !strings.Contains(out, "already sent") || len(got) != 1 {
		t.Errorf("sent again: %d %q, %d sends", code, out, len(got))
	}
}
