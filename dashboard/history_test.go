package main

import (
	"cmp"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	apps1 "briard.io/agent/apps"
	"briard.io/agent/quadlet"
	"briard.io/shared/api"
	"briard.io/shared/routes"
)

// ring is what the host answers `app-members` with: quiet time on an older version
// whose point was taken while the app ran, the update to 2026.8.0 on the point before it, and the
// start after it -- a sample, which anchors nothing and is not a row.
func ring() string {
	manifestOf := func(v string) string {
		return `{"name":"home-assistant","version":"` + v + `","size":622000000,"installedSize":2490000000,"containers":[{"name":"app",` +
			`"image":"ghcr.io/x/ha@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",` +
			`"mounts":[{"tier":"data","dir":"app","path":"/config"}],"primary":true,"port":8123,"healthPath":"/"}]}`
	}
	older := time.Date(2026, 9, 20, 3, 0, 0, 0, time.Local)
	update := older.Add(24 * time.Hour)
	entries := []quadlet.SnapshotEntry{
		{
			Member: quadlet.SnapshotMember("home-assistant", quadlet.TriggerClock, older),
			Meta: quadlet.SnapshotMeta{App: "home-assistant", Trigger: quadlet.TriggerClock,
				TakenAt: older, Consistency: quadlet.Crash, Manifest: manifestOf("2026.6.0"),
				Event: &quadlet.Event{At: older.Add(20 * time.Hour), Reasons: []quadlet.Reason{{Kind: quadlet.ReasonQuiet}}}},
		},
		{
			Member: quadlet.SnapshotMember("home-assistant", quadlet.TriggerAppUpdateBefore, update),
			Meta: quadlet.SnapshotMeta{App: "home-assistant", Trigger: quadlet.TriggerAppUpdateBefore,
				TakenAt: update, Consistency: quadlet.Quiesced, Manifest: manifestOf("2026.7.1"),
				Event: &quadlet.Event{At: update, Reasons: []quadlet.Reason{{Kind: quadlet.ReasonAppUpdate, What: "Updated from 2026.7.1 to 2026.8.0"}}}},
		},
		{
			Member: quadlet.SnapshotMember("home-assistant", quadlet.TriggerStart, update.Add(5*time.Minute)),
			Meta: quadlet.SnapshotMeta{App: "home-assistant", Trigger: quadlet.TriggerStart,
				TakenAt: update.Add(5 * time.Minute), Consistency: quadlet.Quiesced, Manifest: manifestOf("2026.8.0")},
		},
	}
	raw, _ := json.Marshal(entries)
	return string(raw)
}

// postForm submits one of the history page's forms.
func postForm(t *testing.T, r *rig, path string, c *http.Cookie, form url.Values) *http.Response {
	t.Helper()
	req, _ := http.NewRequest("POST", r.srv.URL+path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if c != nil {
		req.AddCookie(c)
	}
	resp, err := noRedirect.Do(req)
	must(t, err)
	return resp
}

func bodyOf(t *testing.T, resp *http.Response) string {
	t.Helper()
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return string(b)
}

// answerMembers lets the fake port answer the next app-members with the ring above.
func answerMembers(port *fakePort) {
	go func() {
		for range port.waiting {
			port.answer <- api.DirectiveOutcome{State: api.OutcomeDone, Detail: ring()}
		}
	}()
}

// answerRings lets the fake port answer each app-members with that app's ring, and with an empty
// one for an app it holds none for.
func answerRings(port *fakePort, rings map[string]string) {
	go func() {
		for range port.waiting {
			port.mu.Lock()
			d := port.asked[len(port.asked)-1]
			port.mu.Unlock()
			port.answer <- api.DirectiveOutcome{State: api.OutcomeDone, Detail: cmp.Or(rings[d.Payload], "[]")}
		}
	}()
}

// installApps routes more apps on the rig, beside the Home Assistant it starts with.
func installApps(t *testing.T, r *rig, names ...string) {
	t.Helper()
	raw, _ := os.ReadFile(filepath.Join(r.dir, "routes.json"))
	var tbl routes.Table
	must(t, json.Unmarshal(raw, &tbl))
	for i, name := range names {
		tbl.Apps = append(tbl.Apps, routes.App{Name: name, Hosts: routes.HostNames("brave-elf", name),
			Address: fmt.Sprintf("10.88.0.%d", 20+i), Routes: []routes.Route{{Listen: routes.ListenName, To: "http://:8080"}}})
	}
	raw, _ = json.Marshal(tbl)
	must(t, os.WriteFile(filepath.Join(r.dir, "routes.json"), raw, 0o644))
}

// The history: the page lists the events the host's ring holds, newest first, each with its Undo.
// A sample that anchors nothing is not a row.
func TestHistoryListsWhatTheHostReports(t *testing.T) {
	r := newRig(t)
	c := r.trust()
	port := newFakePort()
	r.app.port = port
	answerMembers(port)

	resp, body := get(t, r, "/history", c)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("history = %d, want 200", resp.StatusCode)
	}
	for _, want := range []string{
		`id="home-assistant"`,
		"<p>Version 2026.8.0</p>",           // what the app runs, off the newest member's manifest
		"Updated from 2026.7.1 to 2026.8.0", // the events the host recorded, not re-derived here
		"Ran normally",
		`data-size="sm">Undo</button>`,
		`data-kind="update"`,
		`data-kind="quiet"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the page does not say %q:\n%s", want, body)
		}
	}

	// The app's own page says what it runs and what it holds, and leads here for the rest.
	_, about := get(t, r, "/apps/home-assistant", c)
	for _, want := range []string{
		"<h3>Version</h3><p>2026.8.0</p>", // the About card, off the newest member's manifest
		"Its image takes 2.32 GB",
		"Open Home Assistant", // the app's card, on its page too
		`href="/history#home-assistant">History</a>`,
	} {
		if !strings.Contains(about, want) {
			t.Errorf("the app's page does not say %q:\n%s", want, about)
		}
	}
	if strings.Contains(about, "Updated from 2026.7.1 to 2026.8.0") {
		t.Errorf("the app's page lists its history as well:\n%s", about)
	}
	// Newest first on a page, which is the one place this differs from the CLI's listing.
	if strings.Index(body, "Updated from") > strings.Index(body, "Ran normally") {
		t.Errorf("the rows are oldest-first on a page that is read from the top:\n%s", body)
	}
	// A row carries no note on how its point was taken: that is the confirm step's to say.
	if strings.Contains(body, "taken while the app was running") {
		t.Errorf("a row says how its point was taken:\n%s", body)
	}
	if strings.Contains(body, quadlet.SnapshotMember("home-assistant", quadlet.TriggerStart, time.Date(2026, 9, 21, 3, 5, 0, 0, time.Local))) {
		t.Errorf("the start after the update is listed as a row:\n%s", body)
	}
	port.mu.Lock()
	asked := append([]api.Directive(nil), port.asked...)
	port.mu.Unlock()
	for _, d := range asked {
		if d.Kind != api.DirectiveAppMembers {
			t.Errorf("listing the history asked the host for %q", d.Kind)
		}
	}
	// The home's card links to the page; the page's own card does not link to itself. An app
	// the dashboard does not offer has no page.
	if home := r.page(c); !strings.Contains(home, `href="/apps/home-assistant">Details</a>`) {
		t.Errorf("the home's card does not lead to the app's page: %s", home)
	}
	if strings.Contains(about, `href="/apps/home-assistant"`) {
		t.Errorf("the app's page links to itself: %s", about)
	}
	if resp := r.do("GET", "/apps/immich", c, nil); resp.StatusCode != http.StatusNotFound {
		t.Errorf("an app not offered has a page: %d", resp.StatusCode)
	}
}

// The timeline names a version only where an event's own title does. What an undo does to the
// version is the confirmation's to say, every time: that it moves, from what to what, or that it
// stays.
func TestTheConfirmationSaysTheVersion(t *testing.T) {
	r := newRig(t)
	c := r.trust()
	port := newFakePort()
	r.app.port = port
	answerHistory(port, galleryBusy(false))

	_, body := get(t, r, "/history", c)
	if strings.Contains(body, "goes back to") {
		t.Errorf("the timeline says a version an undo goes back to:\n%s", body)
	}
	pointOf := func(what string) string {
		for _, row := range strings.Split(body, `<li class="moment"`)[1:] {
			if strings.Contains(row, what) {
				if m := regexp.MustCompile(`name="point" value="([^"]+)"`).FindStringSubmatch(row); m != nil {
					return m[1]
				}
			}
		}
		t.Fatalf("no row says %q:\n%s", what, body)
		return ""
	}
	for what, want := range map[string]string{
		"Updated from 2026.10.3 to 2026.10.4": "Its version moves too, from 2026.10.4 to 2026.10.3.",
		"Changed automations":                 "Its version stays 2026.10.4.",
	} {
		confirm := bodyOf(t, postForm(t, r, "/undo", c, url.Values{"point": {pointOf(what)}}))
		if !strings.Contains(confirm, want) {
			t.Errorf("undoing %q: the confirmation does not say %q:\n%s", what, want, confirm)
		}
	}
}

// TestHistoryConfirmsBeforeUndoing: a restore discards everything since the point,
// including -- on a mis-click -- the afternoon the household actually wanted. The first press
// must ask nothing of the host.
func TestHistoryConfirmsBeforeUndoing(t *testing.T) {
	r := newRig(t)
	c := r.trust()
	port := newFakePort()
	r.app.port = port
	answerMembers(port)
	member := quadlet.SnapshotMember("home-assistant", quadlet.TriggerAppUpdateBefore,
		time.Date(2026, 9, 21, 3, 0, 0, 0, time.Local))

	resp := postForm(t, r, "/undo", c, url.Values{"point": {member}})
	body := bodyOf(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("first press = %d, want the confirmation page", resp.StatusCode)
	}
	if !strings.Contains(body, "Updated from 2026.7.1 to 2026.8.0") || !strings.Contains(body, "is kept in its History") ||
		!strings.Contains(body, time.Date(2026, 9, 21, 3, 0, 0, 0, time.Local).Format("Mon 2 Jan 2006, 15:04:05")) {
		t.Errorf("the confirmation does not name the change, the exact moment it goes back to, and what it costs:\n%s", body)
	}
	if !strings.Contains(body, `name="confirm" value="yes"`) {
		t.Errorf("the confirmation has no way to go through with it:\n%s", body)
	}
	port.mu.Lock()
	for _, d := range port.asked {
		if d.Kind == api.DirectiveAppRestore {
			t.Errorf("the first press already asked the host to restore: %+v", d)
		}
	}
	port.mu.Unlock()

	// Confirmed: exactly one app-restore, naming the point verbatim -- never an index into a
	// listing that anything taking a member makes stale.
	resp = postForm(t, r, "/undo", c, url.Values{"point": {member}, "confirm": {"yes"}, "what": {"x"}})
	resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("confirmed press = %d, want 303", resp.StatusCode)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		port.mu.Lock()
		asked := append([]api.Directive(nil), port.asked...)
		port.mu.Unlock()
		for _, d := range asked {
			if d.Kind == api.DirectiveAppRestore {
				if d.Payload != member {
					t.Errorf("payload = %q, want the point verbatim %q", d.Payload, member)
				}
				return
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("the confirmed press never reached the host")
}

// TestHistoryRefusesAPointThatIsGone: pruning runs on every take, so a listing a browser has been
// looking at for a while can name a point that no longer exists. The confirmation re-reads the
// ring rather than trusting the form.
func TestHistoryRefusesAPointThatIsGone(t *testing.T) {
	r := newRig(t)
	c := r.trust()
	port := newFakePort()
	r.app.port = port
	answerMembers(port)
	gone := quadlet.SnapshotMember("home-assistant", quadlet.TriggerStart, time.Date(2020, 1, 1, 0, 0, 0, 0, time.Local))
	resp := postForm(t, r, "/undo", c, url.Values{"point": {gone}})
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("a pruned point = %d, want 404", resp.StatusCode)
	}
	port.mu.Lock()
	defer port.mu.Unlock()
	for _, d := range port.asked {
		if d.Kind == api.DirectiveAppRestore {
			t.Errorf("a pruned point was relayed to the host anyway: %+v", d)
		}
	}
}

// TestHistoryNeedsATrustedBrowser: reaching this port is not authentication, and
// these two routes read a household's history and can discard part of it.
func TestHistoryNeedsATrustedBrowser(t *testing.T) {
	r := newRig(t)
	port := newFakePort()
	r.app.port = port
	for _, path := range []string{"/history", "/apps/home-assistant"} {
		if resp := r.do("GET", path, nil, nil); resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s with no session = %d, want 401", path, resp.StatusCode)
		}
	}
	resp := postForm(t, r, "/undo", nil, url.Values{"point": {"x"}})
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("revert with no session = %d, want 401", resp.StatusCode)
	}
	port.mu.Lock()
	defer port.mu.Unlock()
	if len(port.asked) != 0 {
		t.Errorf("an untrusted browser reached the host: %+v", port.asked)
	}
}

// TestHistoryRefusesSomethingThatIsNotAPoint: the member arrives in a form field, and it becomes a
// path the host acts on. A name this machine did not take is refused before anything is relayed.
func TestHistoryRefusesSomethingThatIsNotAPoint(t *testing.T) {
	r := newRig(t)
	c := r.trust()
	port := newFakePort()
	r.app.port = port
	for _, bad := range []string{"", "/etc/passwd", "../../x", "home-assistant"} {
		resp := postForm(t, r, "/undo", c, url.Values{"point": {bad}})
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("member %q = %d, want 400", bad, resp.StatusCode)
		}
	}
	port.mu.Lock()
	defer port.mu.Unlock()
	if len(port.asked) != 0 {
		t.Errorf("a name that is not a point reached the host: %+v", port.asked)
	}
}

// TestHistoryMarksAnAppThatDidNotStart: a row with an `unhealthy` reason carries the red
// mark, and while the app is unhealthy a banner offers the undo back to its last healthy state --
// and says nothing once it is healthy again.
func TestHistoryMarksAnAppThatDidNotStart(t *testing.T) {
	at := time.Date(2026, 9, 21, 3, 0, 0, 0, time.Local)
	point := quadlet.SnapshotMember("home-assistant", quadlet.TriggerAppUpdateBefore, at)
	start := quadlet.SnapshotMember("home-assistant", quadlet.TriggerStart, at.Add(time.Minute))
	members := func(h apps1.Health) string {
		raw, _ := json.Marshal([]quadlet.SnapshotEntry{
			{Member: point, Meta: quadlet.SnapshotMeta{App: "home-assistant", Trigger: quadlet.TriggerAppUpdateBefore, TakenAt: at,
				Event: &quadlet.Event{At: at, Reasons: []quadlet.Reason{{Kind: quadlet.ReasonAppUpdate, What: "Updated to 2026.9.0"},
					{Kind: quadlet.ReasonUnhealthy}}}}},
			{Member: start, Meta: quadlet.SnapshotMeta{App: "home-assistant", Trigger: quadlet.TriggerStart, TakenAt: at.Add(time.Minute), Health: h}},
		})
		return string(raw)
	}
	for _, c := range []struct {
		health apps1.Health
		banner bool
	}{{apps1.Unhealthy, true}, {apps1.Healthy, false}} {
		r := newRig(t)
		cookie := r.trust()
		port := newFakePort()
		r.app.port = port
		go func() {
			for range port.waiting {
				port.answer <- api.DirectiveOutcome{State: api.OutcomeDone, Detail: members(c.health)}
			}
		}()
		_, body := get(t, r, "/history", cookie)
		if !strings.Contains(body, `data-kind="update" data-failed>`) || !strings.Contains(body, `class="what">Updated to 2026.9.0</span>`) || !strings.Contains(body, `class="bad">home-assistant failed to start cleanly after this change.</span>`) {
			t.Errorf("%s: the row that did not start carries no mark:\n%s", c.health, body)
		}
		if got := strings.Contains(body, "is not working"); got != c.banner {
			t.Errorf("%s: banner shown = %t, want %t:\n%s", c.health, got, c.banner, body)
		}
	}
}

// TestHistoryShowsTheHouseholdsHours: times on the page are in the zone the guest holds now, read
// from its link at the render, not Go's time.Local -- which this process fixed at its first use,
// before the host pushed the zone. Tokyo, because it is +9 with no DST, so the hour cannot match
// UTC or the test machine's zone by accident.
func TestHistoryShowsTheHouseholdsHours(t *testing.T) {
	var tokyo string
	for _, dir := range []string{os.Getenv("TZDIR"), "/etc/zoneinfo", "/usr/share/zoneinfo"} {
		if p := dir + "/Asia/Tokyo"; dir != "" {
			if _, err := os.Stat(p); err == nil {
				tokyo = p
				break
			}
		}
	}
	if tokyo == "" {
		t.Skip("no timezone database on this machine")
	}
	raw, err := os.ReadFile(tokyo)
	must(t, err)
	loc, err := time.LoadLocationFromTZData("Asia/Tokyo", raw)
	must(t, err)
	old := localtime
	localtime = tokyo
	defer func() { localtime = old }()

	r := newRig(t)
	c := r.trust()
	port := newFakePort()
	r.app.port = port
	answerMembers(port)
	_, body := get(t, r, "/history", c)
	update := time.Date(2026, 9, 21, 3, 0, 0, 0, time.Local).In(loc) // ring()'s update
	if want := `<span class="day">` + update.Format("Mon 2 Jan") + `</span><span class="time">` + update.Format("15:04") + `</span>`; !strings.Contains(body, want) {
		t.Errorf("the update's row does not read %q in Tokyo:\n%s", want, body)
	}

	// No link at all is UTC, which is what the guest is until the host tells it.
	localtime = "/nonexistent/localtime"
	if zone() != time.UTC {
		t.Errorf("a guest with no zone link renders in %v, want UTC", zone())
	}
}

// A row's day is today and yesterday by name, by the household's own midnight, and older by its
// date.
func TestDayWordsNameTodayAndYesterday(t *testing.T) {
	loc := time.FixedZone("here", 2*3600)
	now := time.Date(2026, 11, 6, 9, 30, 0, 0, loc)
	for _, tc := range []struct {
		at   time.Time
		want string
	}{
		{time.Date(2026, 11, 6, 0, 0, 0, 0, loc), "Today"},
		{time.Date(2026, 11, 6, 9, 15, 0, 0, loc), "Today"},
		{time.Date(2026, 11, 5, 23, 59, 0, 0, loc), "Yesterday"},
		{time.Date(2026, 11, 5, 0, 0, 0, 0, loc), "Yesterday"},
		{time.Date(2026, 11, 4, 23, 59, 0, 0, loc), "Wed 4 Nov"},
		// Stored in UTC, said in the household's zone: 22:30 UTC on the 5th is the 6th here.
		{time.Date(2026, 11, 5, 22, 30, 0, 0, time.UTC), "Today"},
	} {
		if got := dayWords(tc.at, now, loc); got != tc.want {
			t.Errorf("dayWords(%v) = %q, want %q", tc.at, got, tc.want)
		}
	}
}

// TestTimelineFoldsQuietRuns: two or more quiet rows in a row are one line that says its days
// and unfolds; one alone stays a row. A day is said once per list, so the row under a fold and
// the first row inside one say theirs again. The newest row is never folded: while quiet it is
// the app as it runs now.
func TestTimelineFoldsQuietRuns(t *testing.T) {
	loc := time.FixedZone("here", 2*3600)
	at := func(day, hour int) time.Time { return time.Date(2026, 11, day, hour, 0, 0, 0, loc) }
	row := func(kind string, at time.Time, shown bool) rowView {
		r := rowView{Kind: kind, at: at, day: at.Format("Mon 2 Jan"), Point: at.Format(time.RFC3339)}
		if shown {
			r.Day = r.day
		}
		return r
	}
	rows := []rowView{
		row(kindNow, at(30, 8), true),
		row(kindChange, at(29, 21), true),
		row(kindQuiet, at(29, 9), false),
		row(kindQuiet, at(28, 9), true),
		row(kindQuiet, at(27, 9), true),
		row(kindUpdate, at(27, 3), false),
		row(kindQuiet, at(26, 9), true),
		row(kindUndo, at(26, 3), false),
	}
	got := timeline(rows)
	var shape []string
	for _, m := range got {
		if m.Run != nil {
			shape = append(shape, m.Moments()+" "+m.Span+" from "+m.Run[0].Day)
			continue
		}
		shape = append(shape, m.Kind+" "+m.Day)
	}
	want := []string{"now Mon 30 Nov", "change Sun 29 Nov", "3 moments Fri 27 – Sun 29 Nov from Sun 29 Nov",
		"update Fri 27 Nov", "quiet Thu 26 Nov", "undo "}
	if strings.Join(shape, " | ") != strings.Join(want, " | ") {
		t.Errorf("timeline = %q\nwant       %q", shape, want)
	}
	if rows[2].Day != "" || rows[5].Day != "" {
		t.Errorf("folding wrote the days back into the rows it was given: %+v", rows)
	}
	for from, want := range map[time.Time]string{at(29, 9): "Sun 29 Nov", at(27, 9): "Fri 27 – Sun 29 Nov",
		time.Date(2026, 10, 30, 9, 0, 0, 0, loc): "Fri 30 Oct – Sun 29 Nov"} {
		if got := span(from, at(29, 9)); got != want {
			t.Errorf("span(%v) = %q, want %q", from, got, want)
		}
	}
}

// TestHistoryPageSortsTheApps: an app with an update or a change has a card of its own; the apps
// that only ran normally, or have nothing yet, share the last one, each folded; and when no ring
// can be read the page says so once.
func TestHistoryPageSortsTheApps(t *testing.T) {
	r := newRig(t)
	c := r.trust()
	port := newFakePort()
	r.app.port = port
	installApps(t, r, "navidrome", "freshrss")
	at := time.Date(2026, 9, 21, 9, 0, 0, 0, time.Local)
	quiet, _ := json.Marshal([]quadlet.SnapshotEntry{{Member: quadlet.SnapshotMember("navidrome", quadlet.TriggerClock, at),
		Meta: quadlet.SnapshotMeta{App: "navidrome", Trigger: quadlet.TriggerClock, TakenAt: at,
			Event: &quadlet.Event{At: at, Reasons: []quadlet.Reason{{Kind: quadlet.ReasonQuiet}}}}}})
	answerRings(port, map[string]string{"home-assistant": ring(), "navidrome": string(quiet)})

	_, body := get(t, r, "/history", c)
	cards, folded, ok := strings.Cut(body, "<h2>Nothing changed</h2>")
	if !ok {
		t.Fatalf("the page has no card for the apps that only ran normally:\n%s", body)
	}
	if !strings.Contains(cards, `<div class="card wide" id="home-assistant">`) || strings.Contains(cards, `id="navidrome"`) || strings.Contains(cards, `id="freshrss"`) {
		t.Errorf("the cards are not the apps something happened to:\n%s", cards)
	}
	for _, want := range []string{`<details id="navidrome">`, "1 moment<svg", `data-kind="now"`, "Running normally", `<details id="freshrss">`, "Nothing yet"} {
		if !strings.Contains(folded, want) {
			t.Errorf("the folded apps do not say %q:\n%s", want, folded)
		}
	}

	port.mu.Lock()
	port.noPort = true
	port.mu.Unlock()
	_, body = get(t, r, "/history", c)
	if n := strings.Count(body, "Could not read"); n != 1 || !strings.Contains(body, "Could not read the apps' History") {
		t.Errorf("a host that cannot be asked is said %d times, want once for the page:\n%s", n, body)
	}
}

// An undo across an update that kept the version moves code all the same, and the confirmation
// says what goes back under the version that stays: the manifests tell a move, never the
// versions a person reads.
func TestTheConfirmationSaysWhatGoesBackUnderTheSameVersion(t *testing.T) {
	pinned := func(matter, hex string) string {
		return `{"name":"home-assistant","network":"host","containers":[` +
			`{"name":"app","version":"2026.12.1","image":"ghcr.io/x/ha@sha256:` + strings.Repeat("a", 64) + `",` +
			`"mounts":[{"tier":"data","dir":"app","path":"/config"}],"primary":true,"port":8123,"healthPath":"/"},` +
			`{"name":"matter","version":"` + matter + `","image":"ghcr.io/x/matter@sha256:` + strings.Repeat(hex, 64) + `"}]}`
	}
	update := time.Date(2026, 12, 21, 3, 0, 0, 0, time.Local)
	raw, _ := json.Marshal([]quadlet.SnapshotEntry{
		{
			Member: quadlet.SnapshotMember("home-assistant", quadlet.TriggerAppUpdateBefore, update),
			Meta: quadlet.SnapshotMeta{App: "home-assistant", Trigger: quadlet.TriggerAppUpdateBefore,
				TakenAt: update, Consistency: quadlet.Quiesced, Manifest: pinned("1.5.5", "b"),
				Event: &quadlet.Event{At: update, Reasons: []quadlet.Reason{{Kind: quadlet.ReasonAppUpdate, What: "Updated: 2026.12.1 · Matter update"}}}},
		},
		{
			Member: quadlet.SnapshotMember("home-assistant", quadlet.TriggerStart, update.Add(5*time.Minute)),
			Meta: quadlet.SnapshotMeta{App: "home-assistant", Trigger: quadlet.TriggerStart,
				TakenAt: update.Add(5 * time.Minute), Consistency: quadlet.Quiesced, Manifest: pinned("1.5.6", "c")},
		},
	})
	r := newRig(t)
	c := r.trust()
	port := newFakePort()
	r.app.port = port
	answerRings(port, map[string]string{"home-assistant": string(raw)})
	confirm := bodyOf(t, postForm(t, r, "/undo", c, url.Values{"point": {quadlet.SnapshotMember("home-assistant", quadlet.TriggerAppUpdateBefore, update)}}))
	if want := "Its version stays 2026.12.1, and what runs under it goes back too: Matter."; !strings.Contains(confirm, want) {
		t.Errorf("the confirmation does not say %q:\n%s", want, confirm)
	}
}
