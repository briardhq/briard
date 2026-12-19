package main

// The History: what happened to an app, and undoing it.
//
// This is the dashboard's half of the ring, relayed exactly like the install button — `app-members`
// to list, `app-restore` to act, both on the host's guest-may-ask allowlist because their blast
// radius is one app's data and code on this node. The CLI's `briard app history` / `app undo` are
// the same two directives typed, and neither front end decides anything the other does not: the
// rows are quadlet.History's.
//
// The History is a section of its own: every installed app's timeline on one page, newest first,
// a line down the page with a mark per moment. An app with an update or a change in its History
// has a card; the apps that only ran normally share one, each folded. Inside a card a run of quiet
// moments folds into one line, so what happened is what the eye lands on.
//
// Undo lands before the event, and everything above it goes too. Pointing at a row (hovering, or
// tapping it on a touch screen) cuts the line there: that row and every row above it are struck
// out — exactly what its Undo discards — so the page shows the consequence before the button is
// pressed. This is deliberately the opposite of Photoshop's history panel, whose states are the
// moment after an action: ours have gaps, "after A" can be hours older than "before B", and a
// household wants the most recent moment that excludes the change.

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"html/template"
	"log"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	"briard.io/agent/quadlet"
	"briard.io/shared/api"
	"briard.io/shared/manifest"
)

// restoreBudget bounds the wait for the host's answer. A restore stops the app, puts a
// subvolume back and converges: seconds, unless an image has to be fetched first.
const restoreBudget = 20 * time.Minute

// restoreOp is one undo this page asked for, from the click until the host answers. In memory
// like the installs beside it: it outlives neither the operation nor this process.
type restoreOp struct {
	Started      time.Time
	What         string
	Done, Failed bool
	Detail       string
	// Backup says it is a restore from the backup (backup.go), which the Backup page shows.
	Backup bool
}

// appPageView is an app's page: its card, with the one button, and its storage. History is read
// for what its newest member says about the app as it runs now (the About card's lines).
// Storage is the card rendered in the page (/apps/<app>?storage, the link a browser without a
// script follows); nil otherwise, and the card loads itself.
type appPageView struct {
	App     *appView
	History historyView
	Storage *storageView
}

// historyPageView is the History page: a card per app that has something to say, then the apps
// whose History holds nothing but quiet moments, folded into one card. Error stands for the whole
// page when no app's History could be read, which is one failure and not one per app.
type historyPageView struct {
	Cards, Quiet []historyView
	Error        string
}

// historyView is one app's history, with what the newest member says about the app as it runs now.
type historyView struct {
	App   string
	Title string // the app as a person names it
	Icon  template.URL
	// Version is what the app runs now; OnDisk what its image holds on this machine (the
	// manifest's installed size). Both "" when the ring is empty or says nothing.
	Version, OnDisk string
	Rows            []rowView // newest first here, unlike the CLI: a page is read from the top
	// Timeline is Rows as the card draws them: a run of quiet rows is one line that unfolds.
	Timeline []momentView
	// Banner is the row whose undo returns an unhealthy app to its last healthy state, or nil while
	// the app is healthy.
	Banner  *rowView
	Op      *restoreOpView
	Refresh bool
	Error   string
}

// Moments counts the rows, for the line an app folded away is listed by.
func (h historyView) Moments() string { return moments(len(h.Rows)) }

// momentView is one line of a timeline: a row, or two or more quiet rows in a row folded into
// one line (Run, newest first) that says which days they span.
type momentView struct {
	rowView
	Run  []rowView
	Span string
}

func (m momentView) Moments() string { return moments(len(m.Run)) }

func moments(n int) string {
	switch n {
	case 0:
		return "Nothing yet"
	case 1:
		return "1 moment"
	}
	return fmt.Sprintf("%d moments", n)
}

// The marks on the line, by what the row is.
const (
	kindUpdate = "update" // an arrow up
	kindUndo   = "undo"   // an arrow turning back
	kindChange = "change" // a dot
	kindQuiet  = "quiet"  // a ring
	kindNow    = "now"    // the newest row while the app runs normally: a ring in the page's green
)

// rowView is one event as a household reads it.
type rowView struct {
	Point string // the member that undoing this row puts back
	// Day is the event's day, on the first row of each day in its list and "" on the others; Time
	// its time of day. Kind is its mark on the line.
	Day, Time, Kind string
	day             string    // the day whether or not this row shows it
	at              time.Time // the event's time
	What            string
	Note            string // the point's consistency phrase, empty for an ordinary clean point
	// Back is the exact moment undoing this row goes back to — the confirm step says it, since it
	// differs from When for a detected change.
	Back    string
	Version string
	// MovesCode says the point runs a different version of the app than the one running now,
	// which is the difference between undoing an edit and the designed {code identity + data} rollback.
	// Told by the manifests, never by the versions a person reads: the version may stay while what
	// runs under it moves. Moved names what does when it stays (manifest.Release.Moved).
	MovesCode bool
	Moved     string
	// Caption is the red-marked line under a row whose app did not start cleanly after it.
	Caption string
	// Offer says this row is the banner's undo (quadlet.Unhealthy).
	Offer bool
}

type restoreOpView struct {
	Running bool
	Failed  bool
	What    string
	Detail  string
	Since   string
}

// confirmView is the page between the button and the act. An undo discards everything since the
// point, which is not a thing to do on one click.
type confirmView struct {
	App, Title, Point, What, Back string
	Note                          string
	MovesCode                     bool
	From, To, Moved               string
}

// historyPage is the History page's view over the installed apps, in the order the Apps page
// lists them. The rings are asked for one after another: the port answers one question at a time.
func (a *app) historyPage(ctx context.Context, apps []*appView) historyPageView {
	var p historyPageView
	unread := 0
	for _, av := range apps {
		if !av.Installed {
			continue
		}
		h := a.history(ctx, av.Name)
		eventful := slices.ContainsFunc(h.Rows, func(r rowView) bool { return r.Kind != kindQuiet && r.Kind != kindNow })
		switch {
		case h.Error != "":
			unread++
			fallthrough
		case eventful, h.Banner != nil, h.Op != nil && (h.Op.Running || h.Op.Failed):
			p.Cards = append(p.Cards, h)
		default:
			p.Quiet = append(p.Quiet, h)
		}
	}
	if unread > 0 && unread == len(p.Cards) && len(p.Quiet) == 0 {
		p.Error, p.Cards = p.Cards[0].Error, nil
	}
	return p
}

// showApp is one app's page: its card as the home shows it, what it is and what it keeps.
func (a *app) showApp(w http.ResponseWriter, r *http.Request, self device, app string) {
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	v := appPageView{App: a.view(ctx, r, self).app(app), History: a.history(ctx, app)}
	v.App.Here = true
	if r.URL.Query().Has("storage") {
		s := a.storage(ctx, app)
		v.Storage = &s
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := page.ExecuteTemplate(w, "app-page", v); err != nil {
		log.Printf("dashboard: app page: %v", err)
	}
}

// history is the card's view: the rows, the banner, and the undo in flight if there is one.
func (a *app) history(ctx context.Context, app string) historyView {
	v := historyView{App: app, Title: a.appTitle(app)}
	if l := a.listed(app); l != nil {
		v.Icon = icon(l.Icon)
	}
	rows, running, err := a.rows(ctx, app)
	if err != nil {
		v.Error = err.Error()
	} else {
		v.Rows, v.Timeline = rows, timeline(rows)
		if running != nil {
			v.Version = running.Shown()
			if running.InstalledSize > 0 {
				v.OnDisk = gb(running.InstalledSize)
			}
		}
		for i := range rows {
			if rows[i].Offer {
				v.Banner = &rows[i]
			}
		}
	}
	a.mu.Lock()
	if op, ok := a.restores[app]; ok {
		v.Op = &restoreOpView{Running: !op.Done, Failed: op.Failed, What: op.What, Detail: op.Detail,
			Since: op.Started.In(zone()).Format("15:04")}
		// The list below already shows an undo that ended well as its newest row. A restore from
		// the backup is the Backup page's to say.
		if op.Done && !op.Failed && !op.Backup {
			delete(a.restores, app)
		}
	}
	a.mu.Unlock()
	v.Refresh = v.Op != nil && v.Op.Running
	return v
}

// rows asks the host for the ring and renders its history for the page, with the manifest the
// app runs now (nil when the ring is empty or its newest member does not say).
func (a *app) rows(ctx context.Context, app string) ([]rowView, *manifest.Manifest, error) {
	o, err := a.port.Submit(ctx, api.Directive{Kind: api.DirectiveAppMembers, Payload: app})
	if err != nil {
		return nil, nil, err
	}
	if o.State != api.OutcomeDone {
		return nil, nil, fmt.Errorf("%s", o.Detail)
	}
	var members []quadlet.SnapshotEntry
	if err := json.Unmarshal([]byte(o.Detail), &members); err != nil {
		return nil, nil, fmt.Errorf("the machine's answer did not parse: %w", err)
	}
	newest, newestRaw := runningManifest(members)
	var running string
	if newest != nil {
		running = newest.Shown()
	}
	offer, unhealthy := quadlet.Unhealthy(members)
	var out []rowView
	loc := zone()
	for i, h := range quadlet.History(members, loc) {
		pm, perr := manifestOf(h.Point.Meta.Manifest)
		v := pm.Shown()
		back, _ := quadlet.SnapshotMemberTime(h.Point.Member)
		row := rowView{
			Point:     h.Point.Member,
			Time:      h.At.In(loc).Format("15:04"),
			Kind:      kindOf(h.Reasons),
			day:       dayWords(h.At, a.now(), loc),
			at:        h.At.In(loc),
			What:      h.What,
			Note:      h.Point.Meta.Consistency.Note(),
			Back:      back.In(loc).Format("Mon 2 Jan 2006, 15:04:05"),
			Version:   v,
			MovesCode: perr == nil && newest != nil && h.Point.Meta.Manifest != newestRaw,
			Caption:   h.Caption,
			Offer:     unhealthy && h.Point.Member == offer.Member,
		}
		if row.MovesCode && v == running {
			row.Moved = pm.Release().Moved(newest.Release())
		}
		if i == 0 && row.Kind == kindQuiet {
			row.Kind = kindNow
		}
		if i == 0 || row.day != out[i-1].day {
			row.Day = row.day
		}
		out = append(out, row)
	}
	return out, newest, nil
}

// kindOf is a row's mark: what its event was, the one that changed the most when it was several.
// An event that says nothing of itself (an app that did not start cleanly, alone) is a change.
func kindOf(reasons []quadlet.Reason) string {
	rank := []string{kindChange, kindQuiet, kindChange, kindUndo, kindUpdate}
	most := 0
	for _, r := range reasons {
		n := 2
		switch r.Kind {
		case quadlet.ReasonUnhealthy:
			n = 0
		case quadlet.ReasonQuiet:
			n = 1
		case quadlet.ReasonAppUndo, quadlet.ReasonHassRestore, quadlet.ReasonDBRestore:
			n = 3
		case quadlet.ReasonAppUpdate:
			n = 4
		}
		most = max(most, n)
	}
	return rank[most]
}

// timeline folds the rows for a card: two or more quiet rows in a row become one line that
// unfolds. The row under a fold names its day again, and so does the first row inside one, since
// neither has a row above it in its list to share the day with.
func timeline(rows []rowView) []momentView {
	var out []momentView
	for i := 0; i < len(rows); {
		j := i
		for j < len(rows) && rows[j].Kind == kindQuiet {
			j++
		}
		if j-i < 2 {
			m := momentView{rowView: rows[i]}
			if len(out) > 0 && out[len(out)-1].Run != nil {
				m.Day = m.day
			}
			out = append(out, m)
			i++
			continue
		}
		run := slices.Clone(rows[i:j])
		run[0].Day = run[0].day
		out = append(out, momentView{Run: run, Span: span(run[len(run)-1].at, run[0].at)})
		i = j
	}
	return out
}

// span is the days a fold covers, the month said once when both ends are in it.
func span(from, to time.Time) string {
	switch {
	case from.YearDay() == to.YearDay() && from.Year() == to.Year():
		return to.Format("Mon 2 Jan")
	case from.Month() == to.Month() && from.Year() == to.Year():
		return from.Format("Mon 2") + " – " + to.Format("Mon 2 Jan")
	}
	return from.Format("Mon 2 Jan") + " – " + to.Format("Mon 2 Jan")
}

// dayWords is a row's day as a person says it: today and yesterday by name, anything older by its
// date.
func dayWords(at, now time.Time, loc *time.Location) string {
	at, now = at.In(loc), now.In(loc)
	y, m, d := now.Date()
	today := time.Date(y, m, d, 0, 0, 0, 0, loc)
	switch {
	case !at.Before(today) && at.Before(today.AddDate(0, 0, 1)):
		return "Today"
	case !at.Before(today.AddDate(0, 0, -1)) && at.Before(today):
		return "Yesterday"
	}
	return at.Format("Mon 2 Jan")
}

// runningManifest is what the app is on now, read off the newest member: a derivation rather than
// a question asked, which holds because every start takes a member, the newest is never pruned,
// and an update always restarts the app — so the newest member is pinned to the identity running
// now. An empty ring has no answer and marks nothing, the right failure: an unmarked row says
// less, never something false.
func runningManifest(members []quadlet.SnapshotEntry) (*manifest.Manifest, string) {
	var newest quadlet.SnapshotEntry
	var at time.Time
	for _, m := range members {
		if t, ok := quadlet.SnapshotMemberTime(m.Member); ok && t.After(at) {
			newest, at = m, t
		}
	}
	m, err := manifestOf(newest.Meta.Manifest)
	if err != nil {
		return nil, ""
	}
	return &m, newest.Meta.Manifest
}

// manifestOf is a member's pinned manifest; the zero one, which shows no version, when it does
// not parse.
func manifestOf(raw string) (manifest.Manifest, error) {
	m, _, err := manifest.Parse([]byte(raw))
	return m, err
}

// requestUndo is the button, and the page between it and the act -- always two steps: an undo
// discards everything since the point it puts back, including, on a mis-click, the afternoon the
// household actually wanted. The confirmation names the exact moment it goes back to and whether
// the app's version moves with it. (The undo is itself in the history and can be undone; the
// confirmation says so rather than relying on it.)
func (a *app) requestUndo(w http.ResponseWriter, r *http.Request) {
	point := r.FormValue("point")
	app, _, _, ok := quadlet.ParseSnapshotMember(point)
	if !ok {
		http.Error(w, "that is not a point this machine took\n", http.StatusBadRequest)
		return
	}
	if r.FormValue("confirm") != "yes" {
		a.confirmUndo(w, r, app, point)
		return
	}
	a.mu.Lock()
	if op, running := a.restores[app]; running && !op.Done {
		a.mu.Unlock()
		http.Redirect(w, r, "/history#"+app, http.StatusSeeOther)
		return
	}
	a.restores[app] = &restoreOp{Started: a.now(), What: r.FormValue("what")}
	a.mu.Unlock()
	// In the background, like an install: the host stops the app, puts the subvolume back and
	// converges, and a browser should not hold a request open across it. The page refreshes and
	// says where it got to.
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), restoreBudget)
		defer cancel()
		o, err := a.port.Submit(ctx, api.Directive{Kind: api.DirectiveAppRestore, Payload: point})
		a.mu.Lock()
		defer a.mu.Unlock()
		op := a.restores[app]
		op.Done = true
		switch {
		case err != nil:
			op.Failed, op.Detail = true, err.Error()
		case o.State != api.OutcomeDone:
			op.Failed, op.Detail = true, o.Detail
		default:
			op.Detail = o.Detail
		}
		log.Printf("dashboard: undo %s to %s: outcome=%+v err=%v", app, point, o, err)
	}()
	http.Redirect(w, r, "/history#"+app, http.StatusSeeOther)
}

// confirmUndo renders the step between. It re-reads the history rather than trusting the form,
// because a point can be pruned between the listing and the click and "the point is gone" must be
// said here rather than discovered by the restore.
func (a *app) confirmUndo(w http.ResponseWriter, r *http.Request, app, point string) {
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	rows, running, err := a.rows(ctx, app)
	if err != nil {
		http.Error(w, "could not read this app's history: "+err.Error()+"\n", http.StatusBadGateway)
		return
	}
	var chosen *rowView
	for i := range rows {
		if rows[i].Point == point {
			chosen = &rows[i]
			break
		}
	}
	if chosen == nil {
		http.Error(w, "that point is no longer on this machine\n", http.StatusNotFound)
		return
	}
	v := confirmView{App: app, Title: a.appTitle(app), Point: point, What: cmp.Or(chosen.What, chosen.Caption), Back: chosen.Back,
		Note: chosen.Note, MovesCode: chosen.MovesCode, To: chosen.Version, Moved: chosen.Moved}
	// The version is said whether or not it moves: what an undo does is the confirmation's to say,
	// and the timeline names a version only where its event's title does.
	if running != nil {
		v.From = running.Shown()
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := page.ExecuteTemplate(w, "confirm", v); err != nil {
		log.Printf("dashboard: confirm page: %v", err)
	}
}

// appOfPath reads the app name out of /apps/<app>, or "" for a path that names none.
func appOfPath(path string) string {
	name := strings.TrimPrefix(path, "/apps/")
	if name == path || name == "" || strings.Contains(name, "/") {
		return ""
	}
	return name
}

// localtime is the guest's zone link, which the host sets at every bring-up (sys.timezone).
var localtime = "/etc/localtime"

// zone is the household's timezone as the guest holds it now, read at each render. Not time.Local:
// Go fixes that at its first use, and this process starts before the host has pushed the zone, so
// the page would show the History in UTC for the rest of the boot. No link, or one that does not
// parse, is UTC, which is what the guest is until it is told.
func zone() *time.Location {
	b, err := os.ReadFile(localtime)
	if err != nil {
		return time.UTC
	}
	loc, err := time.LoadLocationFromTZData("Local", b)
	if err != nil {
		return time.UTC
	}
	return loc
}
