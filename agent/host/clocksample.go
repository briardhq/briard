package host

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"briard.io/agent/docker"
	"briard.io/agent/guestagent"
	"briard.io/agent/hass"
	"briard.io/agent/quadlet"
	"briard.io/shared/api"
	"briard.io/shared/model"
	"briard.io/shared/notify"
)

// The clock sample: a ring member taken by the clock rather than by an event, whenever an app's
// newest member is an hour old. Every other member is taken at an app start or an operation, and a
// stable Home Assistant can run for a month without restarting; the clock's sample still compares
// it with an hour ago -- a detected change lands within the hour it happened, and quiet time still
// gets its restore points -- so undo's granularity is the interval, not the uptime.
//
// Hourly, and measured cheap: the recorder lock costs 76 ms p95 at 100 writes/s and did not break
// under that load, and Home Assistant runs its automations with the recorder down entirely (only
// history waits). "Unless a recent one exists": any member counts, so an app that restarts often
// is sampled by its starts and the clock adds nothing.
//
// Scheduled by the host, taken by the guest: the host owns cadence and policy, the guest owns the
// volume and does the work. It rides the observe loop rather than its own timer because that loop
// already runs on a cadence, knows whether this node is serving, and holds the channel -- a second
// scheduler would need all three again.
//
// ⚠️ It is the one member taken against a running app, so the one that has to ask the app to hold
// still, and the one whose class is decided by whether it did. Home Assistant offers exactly the
// mechanism its own backups use (a truncating WAL checkpoint plus a held transaction,
// agent/hass/quiesce.go); an app that offers nothing gets a member that says crash-consistent,
// which is what it is. A member whose trustworthiness nobody can tell is what the ring refuses to
// ship, and the class keeps that true when the asking fails.
const clockInterval = time.Hour

// clockSampleBudget bounds one app's sample on the observe loop: in the guest it is the hold
// and release (two HTTP exchanges each, 10 s clients), a btrfs snapshot, the ring's settle and
// prune. Generous, because a sample is an act the guest cannot abandon; bounded, because
// a loop read with no bound is a loop that can stop.
const clockSampleBudget = 2 * time.Minute

// memberTaker is the slice of the guest a member costs: read the manifest it is pinned to, ask for
// the member, and — only when this process has forgotten — read back what the ring already holds.
type memberTaker interface {
	// QuiescedSnapshot takes a member of a running app, asking it to hold still across the
	// snapshot, and answers whether it did. The guest writes that sidecar itself.
	QuiescedSnapshot(ctx context.Context, app, dataDir, dest, sidecar string) (bool, string, error)
	SupportsQuiescedSnapshot() bool
	AppInstalled(ctx context.Context, name string) (string, error)
	Snapshot(ctx context.Context, dataDir, dest, sidecar string) error
	SupportsSnapshotMember() bool
	Members(ctx context.Context, app string) ([]quadlet.SnapshotEntry, error)
	SupportsMembers() bool
}

// clockSampler remembers each app's newest member. It lives for one observe() call (one channel
// session), like the reparenter and the VIP router: "is the newest member an hour old" is not a
// question one cycle can answer cheaply.
type clockSampler struct {
	newest map[string]time.Time // app -> the newest member this process knows of
}

func newClockSampler() *clockSampler { return &clockSampler{newest: map[string]time.Time{}} }

// consider takes a clock sample for every app whose newest member is an interval old. Serving
// only: the volume is mounted on one node, and a secondary asking for a member would be asking
// about data it does not hold. The in-memory record is the fast path, not the truth: the guest
// takes members this process never hears of (every start), and every observe() call starts with
// an empty map. So an app whose record is an interval old is checked against the ring, the durable
// answer, and the map keeps that check to about once per app per interval.
func (cfg Config) consider(ctx context.Context, g memberTaker, c *clockSampler, apps []model.AppSpec, serving bool, now time.Time, logf func(string, ...any)) {
	if !serving || !g.SupportsSnapshotMember() {
		return
	}
	for _, s := range apps {
		if now.Sub(c.newest[s.Name]) < clockInterval {
			continue
		}
		if at, ok := cfg.newestMember(ctx, g, s.Name); ok && now.Sub(at) < clockInterval {
			c.newest[s.Name] = at
			continue
		}
		at := cfg.takenAt()
		member := quadlet.SnapshotMember(s.Name, quadlet.TriggerClock, at)
		// Recorded whether or not it works: a failure waits an interval rather than being retried
		// every cycle. A volume having trouble is not helped by being asked again, and the next
		// sample costs the same as this one. The ring is a convenience; the app is the product.
		c.newest[s.Name] = at
		if err := cfg.takeRunning(ctx, g, s.Name, member, quadlet.TriggerClock, at, logf); err != nil {
			logf("clock %s: could not take a sample (%v)", s.Name, err)
			continue
		}
		logf("clock %s: took %s", s.Name, member)
	}
}

// takeRunning takes the clock's member of a running app, asking the app to hold still if the guest
// can ask; a guest too old to ask gets the plain take, a member that says crash-consistent, which
// is exactly what it is.
//
// ⚠️ The sidecar is rendered saying `crash` either way, and the guest upgrades it when the app
// actually held. The host cannot see whether a lock survived -- Home Assistant reports that to
// whoever released it -- so the claim is made by the only party that watched it, and every failure
// in between leaves the member saying the weaker, true thing.
func (cfg Config) takeRunning(ctx context.Context, g memberTaker, app, member string, tr quadlet.Trigger, at time.Time, logf func(string, ...any)) error {
	if !g.SupportsQuiescedSnapshot() {
		return cfg.takeMember(ctx, g, app, member, tr, quadlet.Crash, nil, at, logf)
	}
	raw, err := g.AppInstalled(ctx, app)
	if err != nil {
		return fmt.Errorf("read the running manifest: %w", err)
	}
	sidecar, err := json.Marshal(quadlet.SnapshotMeta{
		App: app, Trigger: tr, TakenAt: at,
		Consistency: quadlet.Crash, Manifest: raw,
	})
	if err != nil {
		return err
	}
	held, why, err := g.QuiescedSnapshot(ctx, app, quadlet.DataRoot(app), member, string(sidecar))
	if err != nil {
		return err
	}
	if !held {
		// Not a failure, and the log line says so: the member exists and is as good as any live
		// snapshot, which is what its class now says. The reason is worth a line because "the
		// clock sample is crash-consistent again" is how a household would find out that Home
		// Assistant stopped answering, or that an upgrade moved the API this leans on.
		logf("%s %s: taken without holding the app still (%s)", app, tr, why)
	}
	return nil
}

// newestMember is when the ring's newest member of this app was taken, by the time in its
// name — the check that makes an agent restart, or a start sample the guest took, count.
//
// A guest that cannot list says no, and the take that follows is refused by its own capability
// gate if it cannot happen either. Both directions are safe: the worst case is a second member of
// bytes that have not changed, which copy-on-write makes nearly free and the next take replaces.
func (cfg Config) newestMember(ctx context.Context, g memberTaker, app string) (time.Time, bool) {
	if !g.SupportsMembers() {
		return time.Time{}, false
	}
	members, err := g.Members(ctx, app)
	if err != nil {
		return time.Time{}, false
	}
	var newest time.Time
	for _, m := range members {
		if at, ok := quadlet.SnapshotMemberTime(m.Member); ok && at.After(newest) {
			newest = at
		}
	}
	return newest, !newest.IsZero()
}

// The nightly recorder check, 05:30 local: after the guest-update window (03:00 plus up to two
// hours) and Home Assistant's own 04:12 purge, so it reads the database after both have finished
// with it. The guest does the work (agent/hass/dbcheck.go says what and why); this schedules it,
// asks for the restore a corrupt report names, and tells the household.
//
// The check never blocks this loop: it reads read-only members and can take minutes, so the guest
// runs it in the background, and while the guest says it is running one ordinary short call a
// cycle asks for the report. The walk back through the copies has no deadline, because it only
// reads; the restore runs in line, leased for its budget, because it stops the app and must not
// overlap any other operation on it. Once a night per agent life: a failure is logged and waits a
// day; an agent down at 05:30 still starts it within the window, one down for the whole window
// skips that night. The night's "done" is held in memory, so an agent restarted inside the window
// -- the update timer can fire until 06:00 -- checks again; that costs minutes of reads, since
// the check only reads, and a repair the first one made reads clean to the second.
const (
	dbCheckAt       = 5*60 + 30 // minutes after local midnight
	dbCheckWindow   = 60        // minutes after dbCheckAt a late agent may still start it
	dbRestoreBudget = 10 * time.Minute
	dbCallTimeout   = 5 * time.Second
)

// recorderChecker is the slice of the guest the check costs.
type recorderChecker interface {
	HassDBCheck(ctx context.Context) (bool, error)
	HassDBCheckResult(ctx context.Context) (hass.DBCheckState, error)
	HassDBRestore(ctx context.Context, member string) error
}

// dbChecker remembers the local date it last started a check, in the household's zone, and
// since when it has been waiting for one's report.
type dbChecker struct {
	loc     *time.Location
	done    string
	waiting time.Time // zero when no report is awaited
}

func newDBChecker() *dbChecker { return &dbChecker{loc: householdLocation()} }

// householdLocation is the zone "tonight" is in for the nightly jobs: the host's, as the
// household set it.
func householdLocation() *time.Location {
	if tz := localTimezone("/"); tz != "" {
		if l, err := time.LoadLocation(tz); err == nil {
			return l
		}
	}
	return time.Local
}

// checkRecorder collects a check that is running, or starts tonight's if it is due: this node
// serves, it runs Home Assistant, and the local time is inside tonight's window.
func (cfg Config) checkRecorder(ctx context.Context, g recorderChecker, d *dbChecker, apps []model.AppSpec, serving bool, now time.Time, n notify.Notifier, logf func(string, ...any)) {
	if !serving || !slices.ContainsFunc(apps, func(s model.AppSpec) bool { return s.Name == hass.Name }) {
		return
	}
	if !d.waiting.IsZero() {
		cfg.collectRecorder(ctx, g, d, n, logf)
		return
	}
	local := now.In(d.loc)
	day := local.Format(time.DateOnly)
	mins := local.Hour()*60 + local.Minute()
	if d.done == day || mins < dbCheckAt || mins >= dbCheckAt+dbCheckWindow {
		return
	}
	d.done = day
	sctx, cancel := context.WithTimeout(ctx, dbCallTimeout)
	started, err := g.HassDBCheck(sctx)
	cancel()
	if err != nil {
		logf("hass-db: could not start the nightly check: %v", err)
		return
	}
	if !started {
		// The guest is still running one, or holds a finished one's report nobody collected (this
		// loop restarted): that report is as good as tonight's, and may name a restore.
		logf("hass-db: the guest has a check running or a report waiting; collecting that one")
	}
	d.waiting = now
}

// collectRecorder asks for a started check's report, and acts on it once it has come.
func (cfg Config) collectRecorder(ctx context.Context, g recorderChecker, d *dbChecker, n notify.Notifier, logf func(string, ...any)) {
	sctx, cancel := context.WithTimeout(ctx, dbCallTimeout)
	s, err := g.HassDBCheckResult(sctx)
	cancel()
	switch {
	case err != nil, s.Report == nil && s.Running:
		return // asked again next cycle
	case s.Report == nil:
		// Not running and no report: the guest agent restarted and lost it.
		logf("hass-db: tonight's check left no report")
		d.waiting = time.Time{}
		return
	}
	d.waiting = time.Time{}
	rep := *s.Report
	logf("hass-db: verdict=%q checked=%s candidate=%s %s", rep.Verdict, rep.Checked, rep.Candidate, rep.Why)
	if rep.Verdict != hass.VerdictCorrupt {
		// A clean check ends a damage this host could not repair earlier; the store drops the
		// resolve when nothing is open, which is every other night.
		fireAlert(ctx, n, logf, recorderIntact(cfg.Node))
		return
	}
	if rep.Candidate == "" {
		fireAlert(ctx, n, logf, recorderAlert(cfg.Node, rep.Why, time.Time{}, d.loc))
		return
	}
	bctx, cancel := cfg.beat.budget(ctx, dbRestoreBudget)
	defer cancel()
	if err := g.HassDBRestore(bctx, rep.Candidate); err != nil {
		logf("hass-db: the restore from %s failed: %v", rep.Candidate, err)
		fireAlert(ctx, n, logf, recorderAlert(cfg.Node, err.Error(), time.Time{}, d.loc))
		return
	}
	fireAlert(ctx, n, logf, recorderAlert(cfg.Node, "", rep.CandidateAt, d.loc))
	fireAlert(ctx, n, logf, recorderIntact(cfg.Node)) // the repair ends an earlier unrepaired damage
}

// recorderIntact resolves an open "damaged" alert: written by the store only if one is open.
func recorderIntact(node string) notify.Alert {
	return notify.Alert{
		Key:   "recorder-damaged",
		Kind:  notify.Resolved,
		Title: "Briard: Home Assistant's history is intact again",
		Body:  fmt.Sprintf("Home Assistant's history database on machine %s passed its check.", node),
	}
}

// recorderAlert is what the household is told when the check found damage: repaired from a copy
// taken at `from`, or not, and why. A History row alone is not enough: nothing else would make
// anyone look. Two keys, not one: a damage this host could not repair is a condition (it holds
// until a check passes or a repair lands), while a repair is an event -- it carries the data-loss
// and undo words, which must not ride on a "resolved" the reader skims past.
func recorderAlert(node, why string, from time.Time, loc *time.Location) notify.Alert {
	if from.IsZero() {
		return notify.Alert{
			Key:      "recorder-damaged",
			Kind:     notify.Open,
			Severity: notify.Warning,
			Title:    "Briard: Home Assistant's history is damaged",
			Body: fmt.Sprintf("Home Assistant's history database on machine %s is damaged and briard could not repair it (%s). "+
				"Home Assistant will start an empty history when it next reads the damaged part.", node, why),
		}
	}
	return notify.Alert{
		Key:      "recorder-repaired",
		Kind:     notify.Event,
		Severity: notify.Info,
		Title:    "Briard: Home Assistant's history was repaired",

		Body: fmt.Sprintf("Home Assistant's history database on machine %s was damaged. Briard put back the last good copy, from %s; "+
			"history recorded after that is lost. Undoing \"Restored corrupted database\" in the app's History puts the damaged copy back.",
			node, from.In(loc).Format("Mon 2 Jan, 15:04")),
	}
}

// The files tier's tick, every five minutes on the node that holds the volume: the versions'
// hourly members where due, their retention, the allocation rule's cap and its valve
// (agent/guestagent/filestier.go). It acts -- the cap moves as apps grow, and the valve makes
// room before an upload meets EDQUOT -- which is what earns it a cadence. Started in the guest's
// background and collected over later cycles, like the recorder check: the valve waits on the
// btrfs cleaner, and nothing here may wait with it.
const filesTickEvery = 5 * time.Minute

// filesTicker is the slice of the guest the tick costs.
type filesTicker interface {
	FilesTick(ctx context.Context) (bool, error)
	FilesTickResult(ctx context.Context) (guestagent.FilesTickState, error)
	SupportsFilesTick() bool
}

// filesTickScheduler remembers when it last started a tick, whether one's report is awaited,
// whether one is owed out of turn, and the last one's reading of the volume's room.
type filesTickScheduler struct {
	last    time.Time
	waiting bool
	owed    bool // the volume's size may have changed since the caps were set from it
	// room is the newest report that read the volume's room, and when it came in: what the
	// volume's own resizing reads between ticks (storageauto.go). Dropped when the volume's size
	// changes, so nothing is decided on a reading of the size it had.
	room   *guestagent.FilesTickReport
	roomAt time.Time
}

// tickFiles collects a tick that is running, or starts the next one when it is due. A resize of
// the data volume that has ended makes one due at once: every cap is a share of the volume's
// size, and a volume grown for a writer is no use to it under the caps of the size it had.
func (cfg Config) tickFiles(ctx context.Context, g filesTicker, u *filesTickScheduler, serving bool, now time.Time, n notify.Notifier, logf func(string, ...any)) {
	if !serving || !g.SupportsFilesTick() {
		return
	}
	if cfg.resize.resized() {
		u.owed, u.room = true, nil
	}
	if u.waiting {
		cfg.collectFilesTick(ctx, g, u, now, n, logf)
		return
	}
	if now.Sub(u.last) < filesTickEvery && !u.owed {
		return
	}
	u.last = now // a failure waits a tick rather than being retried every cycle
	sctx, cancel := context.WithTimeout(ctx, dbCallTimeout)
	started, err := g.FilesTick(sctx)
	cancel()
	if err != nil {
		u.owed = false
		logf("files tier: could not start the tick: %v", err)
		return
	}
	// A tick the guest was already running may have read the volume before it changed: the one
	// owed stays owed, and starts once that one's report is in.
	if started {
		u.owed = false
	} else {
		logf("files tier: the guest has a tick running or a report waiting; collecting that one")
	}
	u.waiting = true
}

// collectFilesTick asks for a started tick's report, and tells the household what it means.
func (cfg Config) collectFilesTick(ctx context.Context, g filesTicker, u *filesTickScheduler, now time.Time, n notify.Notifier, logf func(string, ...any)) {
	sctx, cancel := context.WithTimeout(ctx, dbCallTimeout)
	s, err := g.FilesTickResult(sctx)
	cancel()
	switch {
	case err != nil, s.Report == nil && s.Running:
		return // asked again next cycle
	case s.Report == nil:
		logf("files tier: the tick left no report") // the guest agent restarted and lost it
		u.waiting = false
		return
	}
	u.waiting = false
	rep := *s.Report
	// A report from before the volume changed size reads a room it no longer has.
	if rep.Free != nil && !u.owed {
		u.room, u.roomAt = &rep, now
	}
	// One line a tick, twelve an hour: what the cap is and what the tick did is the trail a full disk is read back from.
	logf("files tier: cap=%d free=%d target=%d slack=%d took=%d pruned=%d shed=%d expired=%d short=%t errors=%q",
		rep.FilesCap, rep.FilesFree, rep.Target, rep.Slack, len(rep.Taken), len(rep.Pruned), len(rep.Shed), len(rep.Expired), rep.Short, rep.Errors)
	if rep.Volume == 0 {
		return // nothing measured: no app has a files area, or the read failed (logged above)
	}
	fireAlert(ctx, n, logf, filesStorageAlert(cfg.Node, rep))
}

// filesStorageAlert is a condition: open while the files tier is short of its target and the valve
// cannot make the room without cutting into the last five days of file versions (including a node
// whose app state has grown into the room with no versions to give), resolved once there is room.
// It is every app's warning too: while the tier keeps its target free, no app in either tier is at
// its cap. Asserted every tick; the store decides what is news.
func filesStorageAlert(node string, rep guestagent.FilesTickReport) notify.Alert {
	if !rep.Short {
		return notify.Alert{
			Key:   "files-storage-short",
			Kind:  notify.Resolved,
			Title: "Briard: there is room for your files again",
			Body:  fmt.Sprintf("The space for your apps' files on machine %s has room again.", node),
		}
	}
	return notify.Alert{
		Key:      "files-storage-short",
		Kind:     notify.Open,
		Severity: notify.Warning,
		Title:    "Briard: storage for your files is running out",
		Body: fmt.Sprintf("Storage on machine %s is running low: %.1f GB is left for your apps' files, and briard cannot "+
			"make more room by removing older versions of them without losing the last five days. "+
			"When it runs out, new uploads will fail; your apps keep running, and none of them can take the last "+
			"of the space from the others.", node, float64(max(rep.FilesFree, 0))/(1<<30)),
	}
}

// A container engine's reconcile with its record, after an undo or a restore put the record
// back under a newer store (agent/docker). It runs in the guest, from the engine's own unit, and
// what it could not bring back is the household's to deal with, told once. The host asks how it
// went only when one may be due -- after an act (an undo, a restore, an update's revert), at a
// promotion, and on a new channel, which may be a new guest -- and only until the guest says none
// is: every cycle while the engine runs it, once a minute while it waits for the engine.
const reconcileWaitEvery = time.Minute

// reconcileAsker is the slice of the guest the asking costs.
type reconcileAsker interface {
	EngineReconcile(ctx context.Context) (docker.ReconcileState, error)
	SupportsEngineReconcile() bool
}

// reconcileWatch is whether the host asks, and not before when.
type reconcileWatch struct {
	asking bool
	next   time.Time
}

// ask starts the asking, at the next cycle.
func (w *reconcileWatch) ask() { w.asking, w.next = true, time.Time{} }

// watchReconcile asks, when the watch says to, and tells the household what a finished
// reconcile could not bring back.
func (cfg Config) watchReconcile(ctx context.Context, g reconcileAsker, w *reconcileWatch, serving bool, now time.Time, n notify.Notifier, logf func(string, ...any)) {
	if !w.asking || !serving || now.Before(w.next) {
		return
	}
	if !g.SupportsEngineReconcile() {
		w.asking = false
		return
	}
	sctx, cancel := context.WithTimeout(ctx, dbCallTimeout)
	s, err := g.EngineReconcile(sctx)
	cancel()
	if err != nil {
		logf("docker: could not ask how the reconcile went: %v", err)
		w.next = now.Add(reconcileWaitEvery)
		return
	}
	if s.Report != nil {
		logf("docker: the reconcile ended; down: %q", s.Report.Down)
		if len(s.Report.Down) > 0 {
			fireAlert(ctx, n, logf, reconcileAlert(cfg.Node, *s.Report))
		}
	}
	switch {
	case !s.Due:
		w.asking = false
	case !s.Running:
		w.next = now.Add(reconcileWaitEvery)
	}
}

// reconcileAlert is an event: what did not come back after an undo or a restore, which Briard
// does not try again.
func reconcileAlert(node string, rep docker.Report) notify.Alert {
	return notify.Alert{
		Key:      "docker-reconcile",
		Kind:     notify.Event,
		Severity: notify.Warning,
		Title:    "Briard: some Docker projects did not come back",
		Body: fmt.Sprintf("After the undo or restore of Docker on machine %s, briard could not bring back: %s. "+
			"They are stopped; deploy them again in Arcane.", node, strings.Join(rep.Down, ", ")),
	}
}

// reconcileAfter are the acts after which a reconcile may be due: the two that put data back,
// and an install, whose failed update puts the data of the version it leaves back.
var reconcileAfter = map[string]bool{
	api.DirectiveAppRestore:    true,
	api.DirectiveBackupRestore: true,
	api.DirectiveAppInstall:    true,
}

// after starts the asking when the act just finished is one of them.
func (w *reconcileWatch) after(kind string) {
	if reconcileAfter[kind] {
		w.ask()
	}
}
