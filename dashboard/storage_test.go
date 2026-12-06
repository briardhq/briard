package main

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"

	"briard.io/shared/api"
	"briard.io/shared/dashboard"
)

// usageAnswers answers the app page's two reads: the ring (members), and what the app stores --
// whatever the test last set, or a failure when it set an error.
type usageAnswers struct {
	mu    sync.Mutex
	usage dashboard.AppUsage
	fail  string
}

func (u *usageAnswers) set(usage dashboard.AppUsage) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.usage, u.fail = usage, ""
}

func answerUsage(port *fakePort, members string) *usageAnswers {
	u := &usageAnswers{}
	go func() {
		for range port.waiting {
			port.mu.Lock()
			d := port.asked[len(port.asked)-1]
			port.mu.Unlock()
			switch d.Kind {
			case api.DirectiveAppMembers:
				port.answer <- api.DirectiveOutcome{State: api.OutcomeDone, Detail: members}
			case api.DirectiveAppUsage:
				u.mu.Lock()
				raw, _ := json.Marshal(u.usage)
				o := api.DirectiveOutcome{State: api.OutcomeDone, Detail: string(raw)}
				if u.fail != "" {
					o = api.DirectiveOutcome{State: api.OutcomeFailed, Detail: u.fail}
				}
				u.mu.Unlock()
				port.answer <- o
			case api.DirectiveAppCacheEmpty:
				port.answer <- api.DirectiveOutcome{State: api.OutcomeDone}
			default:
				port.answer <- api.DirectiveOutcome{State: api.OutcomeFailed, Detail: "not this test's"}
			}
		}
	}()
	return u
}

// The storage card loads itself: the page asks nothing of it, and offers a way without a script.
// While the guest measures, the card has the totals and counts and asks again; once measured it
// says each area on disk (with its size before compression where compression shrank it), the
// history's size and count, and the room, and stops asking. An app keeping nothing in its files
// area has no files rows.
func TestTheStorageCardLoadsItselfAndStopsAskingOnceMeasured(t *testing.T) {
	r := newRig(t)
	c := r.trust()
	port := newFakePort()
	r.app.port = port
	u := answerUsage(port, ring())

	page := r.get(t, "/apps/home-assistant", c)
	if !strings.Contains(page, `hx-get="/f/storage?app=home-assistant" hx-trigger="load"`) || !strings.Contains(page, `href="/apps/home-assistant?storage"`) {
		t.Fatalf("the page does not load its storage card, or offers no way without a script:\n%s", page)
	}
	port.mu.Lock()
	for _, d := range port.asked {
		if d.Kind == api.DirectiveAppUsage {
			t.Error("rendering the page asked what the app stores; the card asks for itself")
		}
	}
	port.mu.Unlock()

	u.set(dashboard.AppUsage{Measuring: true,
		Data:  &dashboard.TierUsage{Total: 3 << 30, Cap: 40 << 30, Members: 3},
		Files: &dashboard.TierUsage{Total: 50 << 30, Cap: -1, Members: 1}})
	body := r.get(t, "/f/storage?app=home-assistant", c)
	for _, want := range []string{
		`hx-get="/f/storage?app=home-assistant" hx-trigger="every 5s"`,
		"<h3>Data</h3><p>Measuring… (3.00 GB with its history)</p>",
		"<h3>History</h3><p>3 snapshots</p>",
		"<h3>Your files</h3><p>Measuring… (50.00 GB with their versions)</p>",
		"<h3>Versions</h3><p>1 version</p>",
		"Room: up to 40.00 GB for its data and history. No app",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("while measuring, the card does not say %q:\n%s", want, body)
		}
	}

	u.set(dashboard.AppUsage{
		Data:  &dashboard.TierUsage{Total: 3 << 30, Cap: 40 << 30, Members: 3, Measured: true, Current: 2 << 30, Uncompressed: 5 << 30, History: 1 << 30},
		Files: &dashboard.TierUsage{Total: 50 << 30, Cap: 300 << 30, Members: 0, Measured: true, Current: 50 << 30, Uncompressed: 50 << 30}})
	for _, body := range []string{r.get(t, "/f/storage?app=home-assistant", c), card(r.get(t, "/apps/home-assistant?storage", c), "storage")} {
		for _, want := range []string{
			"<h3>Data</h3><p>2.00 GB on disk · 5.00 GB before compression</p>",
			"<h3>History</h3><p>1.00 GB · 3 snapshots</p>",
			"<h3>Your files</h3><p>50.00 GB on disk</p>", // nothing to say when compression bought nothing
			"<h3>Versions</h3><p>None yet</p>",
			"Room: up to 40.00 GB for its data and history, and 300.00 GB for your files and their versions.",
		} {
			if !strings.Contains(body, want) {
				t.Errorf("once measured, the card does not say %q:\n%s", want, body)
			}
		}
		if strings.Contains(body, "hx-trigger") {
			t.Errorf("a measured card still asks again:\n%s", body)
		}
	}

	// An app that mounts no files has no files group, and no rows for them; nor a cache row.
	u.set(dashboard.AppUsage{Data: &dashboard.TierUsage{Total: 3 << 30, Cap: -1, Members: 3}})
	body = r.get(t, "/f/storage?app=home-assistant", c)
	if !strings.Contains(body, "Not measured (3.00 GB with its history)") || strings.Contains(body, "Your files") ||
		strings.Contains(body, "Room") || strings.Contains(body, "Cache") {
		t.Errorf("an unmeasured app with no files area, no cache, and no cap of its own:\n%s", body)
	}

	u.mu.Lock()
	u.fail = "this VM is too old to measure an app; update the VM first"
	u.mu.Unlock()
	if body := r.get(t, "/f/storage?app=home-assistant", c); !strings.Contains(body, "Could not read it: this VM is too old") {
		t.Errorf("a failed read is not said:\n%s", body)
	}
	if resp := r.do("GET", "/f/storage?app=immich", c, nil); resp.StatusCode != http.StatusNotFound {
		t.Errorf("an app not offered has a storage card: %d", resp.StatusCode)
	}
}

// An app with a cache has its row and a Clear: what the cache holds, a word on what clearing
// does, and the room said as covering it. The Clear asks the host to empty the app's cache, once,
// and answers with the card saying so; without a script it comes back to the card's page.
func TestTheCacheHasItsRowAndAClear(t *testing.T) {
	r := newRig(t)
	c := r.trust()
	port := newFakePort()
	r.app.port = port
	u := answerUsage(port, ring())
	u.set(dashboard.AppUsage{
		Data:  &dashboard.TierUsage{Total: 4 << 30, Cap: 40 << 30, Members: 3, Measured: true, Current: 2 << 30, Uncompressed: 2 << 30, History: 1 << 29},
		Cache: &dashboard.TierUsage{Cap: -1, Measured: true, Current: 3 << 29, Uncompressed: 3 << 29}})
	body := r.get(t, "/f/storage?app=home-assistant", c)
	for _, want := range []string{
		"<h3>Cache</h3><p>1.50 GB on disk</p>",
		"Clearing it restarts the app",
		`hx-post="/cache/clear" hx-target="#storage"`,
		`<input type="hidden" name="app" value="home-assistant">`,
		"Room: up to 40.00 GB for its data, cache and history.",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the card does not say %q:\n%s", want, body)
		}
	}

	req, _ := http.NewRequest("POST", r.srv.URL+"/cache/clear", strings.NewReader("app=home-assistant"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("HX-Request", "true")
	req.AddCookie(c)
	resp, err := noRedirect.Do(req)
	must(t, err)
	if card := bodyOf(t, resp); !strings.Contains(card, `id="storage"`) || !strings.Contains(card, "Cleared. The app is starting again") {
		t.Errorf("the Clear does not answer with the card saying so:\n%s", card)
	}
	var asked []api.Directive
	port.mu.Lock()
	for _, d := range port.asked {
		if d.Kind == api.DirectiveAppCacheEmpty {
			asked = append(asked, d)
		}
	}
	port.mu.Unlock()
	if len(asked) != 1 || asked[0].Payload != "home-assistant" {
		t.Errorf("the host was asked %v, want one app-cache-empty for home-assistant", asked)
	}

	resp = r.form("/cache/clear", c, url.Values{"app": {"home-assistant"}})
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/apps/home-assistant?storage" {
		t.Errorf("without a script the Clear answers %d %q", resp.StatusCode, resp.Header.Get("Location"))
	}
	if resp := r.form("/cache/clear", c, url.Values{"app": {"immich"}}); resp.StatusCode != http.StatusNotFound {
		t.Errorf("a Clear for an app not offered answered %d", resp.StatusCode)
	}
	if resp := r.form("/cache/clear", nil, url.Values{"app": {"home-assistant"}}); resp.StatusCode == http.StatusSeeOther && resp.Header.Get("Location") == "/apps/home-assistant?storage" {
		t.Error("a Clear without a session was taken")
	}
}
