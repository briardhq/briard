package host

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"briard.io/shared/api"
	"briard.io/shared/notify"
)

// testRecorder is a recorder over a temp dir, on a node with a name, whose logs say what logs says.
func testRecorder(t *testing.T, logs func(args []string) string) *failureRecorder {
	t.Helper()
	dir := t.TempDir()
	cfg := Config{Version: "v6.test", Node: "briard-node-3f9a2c", FlockName: "briard-attic"}
	return &failureRecorder{dir: filepath.Join(dir, "reports"), cfg: cfg, state: dir, logf: t.Logf,
		run: func(_ context.Context, args ...string) string { return logs(args) }}
}

// settled is the record once its logs are in.
func settled(t *testing.T, dir, id string) Failure {
	t.Helper()
	for range 500 {
		if f, err := readFailure(dir, id); err == nil && !f.Making {
			return f
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("record %s was never completed", id)
	return Failure{}
}

// reportServer files every report and counts them.
func reportServer(t *testing.T, got *[]api.Report) string {
	t.Helper()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var rep api.Report
		if err := json.NewDecoder(r.Body).Decode(&rep); err != nil || r.URL.Path != api.FailureReportPath {
			http.Error(w, "no", http.StatusBadRequest)
			return
		}
		*got = append(*got, rep)
		_ = json.NewEncoder(w).Encode(api.ReportReceipt{Reference: "K7QX"})
	}))
	t.Cleanup(s.Close)
	return s.URL
}

func TestAFailedInstallIsRecordedAndNamedByItsAlertAndOutcome(t *testing.T) {
	r := testRecorder(t, func(args []string) string {
		return "host  | " + strings.Join(args, " ") + " on briard-node-3f9a2c, briard-attic"
	})
	st := newAlertStore(filepath.Join(t.TempDir(), "alerts.json"), nil, t.Logf)
	st.failures = r
	id := escalate(t.Context(), st, t.Logf, "mealie", "app install", "3.1.0", afterRolledBack, errors.New("never healthy"))
	if id == "" {
		t.Fatal("a failed install made no record")
	}
	if rec, _ := st.latest(failedChangeKey + "app-install"); rec.Report != id {
		t.Errorf("the alert names report %q, the outcome %q", rec.Report, id)
	}
	f := settled(t, r.dir, id)
	if f.Kind != failedChangeKey+"app-install" || f.Step != "mealie" || f.Release != "v6.test" {
		t.Errorf("record = kind %q step %q release %q", f.Kind, f.Step, f.Release)
	}
	for _, want := range []string{"never healthy", "logs -host", "logs -guest", "doctor", "v6.test"} {
		if !strings.Contains(f.Text, want) {
			t.Errorf("the text does not hold %q:\n%s", want, f.Text)
		}
	}
	for _, name := range []string{"briard-node-3f9a2c", "briard-attic"} {
		if strings.Contains(f.Text, name) {
			t.Errorf("the text names this home: %q\n%s", name, f.Text)
		}
	}
}

func TestOnlyFailuresAreRecorded(t *testing.T) {
	r := testRecorder(t, func([]string) string { return "" })
	for _, c := range []struct {
		key  string
		kind notify.Kind
		want bool
	}{
		{"updates", notify.Open, true}, {"updates", notify.Resolved, false},
		{finishAlertKey, notify.Open, true}, {"guest", notify.Open, true}, {"address", notify.Open, true},
		{failedChangeKey + "guest-os-upgrade", notify.Event, true},
		{"disk", notify.Open, false}, {"clock", notify.Open, false}, {"quorum", notify.Open, false},
	} {
		st := newAlertStore(filepath.Join(t.TempDir(), "alerts.json"), nil, t.Logf)
		st.failures = r
		if c.kind == notify.Resolved {
			// Something to resolve, or the store drops it.
			_ = st.Notify(t.Context(), notify.Alert{Key: c.key, Kind: notify.Open, Title: "t"})
		}
		_ = st.Notify(t.Context(), notify.Alert{Key: c.key, Kind: c.kind, Title: "t"})
		rec, ok := st.latest(c.key)
		if !ok || rec.Kind != c.kind {
			t.Fatalf("%s: the store's latest is %+v", c.key, rec)
		}
		if (rec.Report != "") != c.want {
			t.Errorf("%s %s: report %q, want one: %v", c.key, c.kind, rec.Report, c.want)
		}
		if rec.Report != "" {
			settled(t, r.dir, rec.Report) // the goroutine is done with the temp dir
		}
	}
}

func TestRecordsAreKeptForTwoWeeksAndTenDeep(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "reports")
	put := func(id string, age time.Duration) {
		if err := writeFailure(dir, Failure{ID: id, At: time.Now().Add(-age), Text: id}); err != nil {
			t.Fatal(err)
		}
	}
	put("old", api.ReportKeptFor+time.Hour)
	for i := range 12 {
		put(fmt.Sprintf("r%02d", i), time.Duration(20-i)*time.Hour)
	}
	pruneFailures(dir)
	fs, err := ReadFailures(dir)
	if err != nil || len(fs) != failuresKept || fs[0].ID != "r02" || fs[9].ID != "r11" {
		t.Errorf("kept %d records (%v), want r02 to r11: %+v", len(fs), err, fs)
	}
	if _, err := os.Stat(filepath.Join(dir, "old.json")); err == nil {
		t.Error("a record past two weeks is still on the disk")
	}
}

// What is sent is what was read: the record's own text, once, and only as it was shown.
func TestSendingARecord(t *testing.T) {
	var got []api.Report
	base := reportServer(t, &got)
	dir := filepath.Join(t.TempDir(), "reports")
	f := Failure{ID: "a1b2c3", Kind: "guest", Release: "v6.test", OS: "Debian 13", At: time.Now(), Text: "what was shown"}
	shown := f.Hash()
	f.Making = true
	if err := writeFailure(dir, f); err != nil {
		t.Fatal(err)
	}
	if _, err := SendFailure(t.Context(), dir, base, f.ID, shown, ""); err == nil {
		t.Error("a report still being gathered was sent")
	}
	f.Making, f.Text = false, "another text by now"
	if err := writeFailure(dir, f); err != nil {
		t.Fatal(err)
	}
	if _, err := SendFailure(t.Context(), dir, base, f.ID, shown, ""); err == nil {
		t.Error("a report that changed after it was shown was sent")
	}
	if _, err := SendFailure(t.Context(), dir, base, "nosuch", "", ""); err == nil {
		t.Error("a record that does not exist was sent")
	}
	if len(got) != 0 {
		t.Fatalf("%d refused sends reached the server", len(got))
	}
	f.Text = "what was shown"
	if err := writeFailure(dir, f); err != nil {
		t.Fatal(err)
	}
	// A send that does not arrive says so, and leaves the record to be sent again.
	if _, err := SendFailure(t.Context(), dir, "http://127.0.0.1:1", f.ID, shown, ""); err == nil {
		t.Error("a send nobody answered was called sent")
	}
	for range 2 { // the second press sends nothing more
		ref, err := SendFailure(t.Context(), dir, base, f.ID, shown, " me@example.org ")
		if err != nil || ref != "K7QX" {
			t.Fatalf("SendFailure = %q, %v", ref, err)
		}
	}
	want := api.Report{Kind: "guest", Release: "v6.test", OS: "Debian 13", Text: "what was shown", Contact: "me@example.org"}
	if len(got) != 1 || got[0] != want {
		t.Errorf("the server got %+v, want one %+v", got, want)
	}
}

// The dialog's two directives: the text whole, then the same text sent.
func TestReportDirectives(t *testing.T) {
	var got []api.Report
	base := reportServer(t, &got)
	r := testRecorder(t, func([]string) string { return "a line" })
	id := r.record(notify.Alert{Key: "guest", Kind: notify.Open, Title: "Briard: the VM does not answer"}, nil)
	o := applyReportShow(t.Context(), api.Directive{ID: "1", Payload: id}, r.dir)
	var v api.ReportView
	if err := json.Unmarshal([]byte(o.Detail), &v); err != nil || o.State != api.OutcomeDone || !strings.Contains(v.Text, "a line") {
		t.Fatalf("show = %+v (%v)", o, err)
	}
	cfg := Config{CasaURL: base}
	send := func(s api.ReportSend) api.DirectiveOutcome {
		b, _ := json.Marshal(s)
		return cfg.applyReportSend(t.Context(), api.Directive{ID: "2", Payload: string(b)}, r.dir, t.Logf)
	}
	if o := send(api.ReportSend{ID: id}); o.State == api.OutcomeDone || len(got) != 0 {
		t.Errorf("a send naming no text was taken: %+v", o)
	}
	if o := send(api.ReportSend{ID: id, Hash: v.Hash}); o.State != api.OutcomeDone || o.Detail != "K7QX" {
		t.Errorf("send = %+v", o)
	}
	if len(got) != 1 || got[0].Text != v.Text {
		t.Errorf("what arrived is not what was shown: %+v", got)
	}
}

// The record's name stays on this machine: the cloud's own outcome carries none.
func TestACloudOutcomeNamesNoReport(t *testing.T) {
	var cfg Config
	cfg.acts = newActLane()
	var pending []api.DirectiveOutcome
	cfg.finish(actResult{o: api.DirectiveOutcome{ID: "c1", State: api.OutcomeFailed, Report: "a1b2c3"}}, &pending, t.Logf)
	if len(pending) != 1 || pending[0].Report != "" {
		t.Errorf("pending for the cloud: %+v", pending)
	}
}
