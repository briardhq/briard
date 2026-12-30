package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"briard.io/shared/api"
	"briard.io/shared/notify"
)

// reportPort is the host with one record: it shows it, and takes a send of the text it showed.
type reportPort struct {
	view  api.ReportView
	sends []api.ReportSend
	fail  string // why a send does not arrive
}

func (p *reportPort) Submit(_ context.Context, d api.Directive) (api.DirectiveOutcome, error) {
	no := func(why string) (api.DirectiveOutcome, error) {
		return api.DirectiveOutcome{State: api.OutcomeFailed, Detail: why}, nil
	}
	switch d.Kind {
	case api.DirectiveReportShow:
		if d.Payload != "a1b2c3" {
			return no("that report is no longer kept on this machine")
		}
		b, _ := json.Marshal(p.view)
		return api.DirectiveOutcome{State: api.OutcomeDone, Detail: string(b)}, nil
	case api.DirectiveReportSend:
		var s api.ReportSend
		_ = json.Unmarshal([]byte(d.Payload), &s)
		p.sends = append(p.sends, s)
		if p.fail != "" {
			return no(p.fail)
		}
		p.view.Sent = "K7QX"
		return api.DirectiveOutcome{State: api.OutcomeDone, Detail: p.view.Sent}, nil
	}
	return api.DirectiveOutcome{}, errors.New("asked for " + d.Kind)
}

func testReport() *reportPort {
	return &reportPort{view: api.ReportView{Title: "Briard: app install failed", At: galleryClock.Add(-time.Hour), Hash: "h1",
		Text: "what: Briard: app install failed\nwhy: mealie: app install to 3.1.0 failed <and> rolled back\nbriard: v6.26123010.1264718\n\n== the agent's log ==\n" +
			strings.Repeat("2026-10-28T08:29:11+00:00 [pc] briard-agent[812]: app install mealie: warm image: connection reset by peer\n", 30)}}
}

// Opening the dialog reads and sends nothing; its Send sends the text that was shown, by its hash,
// with the address typed; and a reference is what is left.
func TestReportDialog(t *testing.T) {
	r := newRig(t)
	c := r.trust()
	port := testReport()
	r.app.port = port
	ask := func(method, id string, form url.Values, cookie *http.Cookie) (int, string) {
		req, _ := http.NewRequest(method, r.srv.URL+"/report/"+id, strings.NewReader(form.Encode()))
		req.Header.Set("HX-Request", "true")
		if form != nil {
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
		if cookie != nil {
			req.AddCookie(cookie)
		}
		resp, err := noRedirect.Do(req)
		must(t, err)
		return resp.StatusCode, bodyOf(t, resp)
	}
	if code, body := ask("GET", "a1b2c3", nil, nil); code != http.StatusUnauthorized || strings.Contains(body, "rolled back") {
		t.Errorf("the report was shown to a browser the home does not trust: %d", code)
	}
	if code, _ := ask("GET", "..%2Falerts", nil, c); code != http.StatusNotFound {
		t.Errorf("a name that is no record's = %d, want 404", code)
	}
	if _, body := ask("GET", "ffffff", nil, c); !strings.Contains(body, "no longer kept") || strings.Contains(body, "Send") {
		t.Errorf("a record that is gone: %s", body)
	}
	code, body := ask("GET", "a1b2c3", nil, c)
	if code != http.StatusOK || !strings.HasPrefix(body, "<dialog") || !strings.Contains(body, "failed &lt;and&gt; rolled back") {
		t.Fatalf("the dialog = %d %s", code, body)
	}
	if strings.Contains(body, "<details open") {
		t.Error("the text is not folded away")
	}
	if len(port.sends) != 0 {
		t.Fatal("opening the dialog sent the report")
	}
	hash := regexp.MustCompile(`name="hash" value="([^"]*)"`).FindStringSubmatch(body)[1]

	port.fail = "the report was not sent: no route to host"
	if _, body = ask("POST", "a1b2c3", url.Values{"hash": {hash}, "contact": {"ana@example.org"}}, c); !strings.Contains(body, "no route to host") ||
		!strings.Contains(body, `data-copy="report-text"`) || !strings.Contains(body, `value="ana@example.org"`) || !strings.Contains(body, ">Send<") {
		t.Errorf("a send that failed does not say so, or leaves nothing to do: %s", body)
	}
	port.fail = ""
	// The record is another text by now: what is named is still the text that was shown.
	port.view.Hash = "h2"
	_, body = ask("POST", "a1b2c3", url.Values{"hash": {hash}, "contact": {"ana@example.org"}}, c)
	if want := (api.ReportSend{ID: "a1b2c3", Hash: "h1", Contact: "ana@example.org"}); len(port.sends) != 2 || port.sends[1] != want {
		t.Errorf("sends = %+v, want the second %+v", port.sends, want)
	}
	if !strings.Contains(body, "K7QX") || strings.Contains(body, ">Send<") {
		t.Errorf("a report sent does not show its reference, or offers to send it again: %s", body)
	}
	if _, body = ask("POST", "a1b2c3", url.Values{"hash": {hash}}, c); len(port.sends) != 2 || !strings.Contains(body, "K7QX") {
		t.Errorf("a report already sent went again: %+v", port.sends)
	}
}

// The button stands where the failure is told: the alert, its row, and the app's card -- and not on
// a record the host no longer keeps.
func TestReportButtons(t *testing.T) {
	r := alertsRig(t)
	c := r.trust()
	r.contact(t, time.Now())
	r.hostPushes(t, []notify.Record{
		{Alert: notify.Alert{Key: "updates", Kind: notify.Open, Severity: notify.Warning, Title: "Updates stopped"}, At: time.Now(), Report: "a1b2c3"},
		{Alert: notify.Alert{Key: "guest", Kind: notify.Event, Severity: notify.Info, Title: "Long ago"}, At: time.Now().Add(-api.ReportKeptFor), Report: "d4e5f6"},
		{Alert: notify.Alert{Key: "disk", Kind: notify.Open, Severity: notify.Warning, Title: "Disk space low"}, At: time.Now()},
	})
	resp := r.doGet(t, "/activity", c)
	if n := strings.Count(resp, `hx-get="/report/a1b2c3"`); n != 2 {
		t.Errorf("the failure's Report is on the page %d times, want 2 (needs attention, activity): %s", n, resp)
	}
	if strings.Contains(resp, "/report/d4e5f6") || strings.Count(resp, `href="/report/`) != 2 {
		t.Errorf("a Report button with no record behind it: %s", resp)
	}

	must(t, os.Remove(filepath.Join(r.dir, "routes.json")))
	port := newFakePort()
	r.app.port = port
	r.do("POST", "/install/home-assistant", c, nil)
	port.answer <- api.DirectiveOutcome{State: api.OutcomeFailed, Detail: "warm image: reset", Report: "0a0b0c"}
	for _, path := range []string{"/", "/apps"} {
		var body string
		for range 250 {
			if body = r.doGet(t, path, c); strings.Contains(body, "warm image: reset") {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		if !strings.Contains(body, `href="/report/0a0b0c"`) {
			t.Errorf("%s: the failed install has no Report: %s", path, body)
		}
	}
}

func (r *rig) doGet(t *testing.T, path string, c *http.Cookie) string {
	t.Helper()
	req, _ := http.NewRequest("GET", r.srv.URL+path, nil)
	req.AddCookie(c)
	resp, err := noRedirect.Do(req)
	must(t, err)
	return bodyOf(t, resp)
}
