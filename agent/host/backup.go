package host

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"briard.io/agent/guestagent"
	"briard.io/agent/platform"
	"briard.io/shared/api"
	"briard.io/shared/atomicfile"
	"briard.io/shared/dashboard"
	"briard.io/shared/notify"
)

// The nightly backup, 02:00 local: the night's quietest hour, before the guest-update window
// (03:00) and the recorder check (05:30). The guest does the work (agent/guestagent's data.backup
// says what goes in and how; the key is the volume's -- the household's, not this node's); this
// schedules it and serves the repository the guest writes to (backupstore.go).
//
// It never blocks this loop (the recorder check's shape): the run starts in the guest's background,
// and its report comes through the guest's outbox when it is over (backupReported). A first run
// copies everything and may take an hour. Once a night, on the node that serves: a run that started
// inside tonight's window is tonight's, whoever started it and whichever agent life it was
// (ranTonight), and a failure is logged and waits a day; an agent down at 02:00 still starts it
// within the window, one down for the whole window skips that night, and a copy a week old is
// caught up at the first tick after the next window (backupAged). A run cut short by a guest
// reboot leaves a lock the next run's unlock clears.
const (
	backupAt          = 2 * 60 // minutes after local midnight
	backupWindow      = 60     // minutes after backupAt a late agent may still start it
	backupCallTimeout = 5 * time.Second
)

// backupHostFacts are the host's own files a fresh install needs to come back as this household
// and could not mint again the same: its address, its name, its claim to that name. Never the
// node id -- that belongs to the hardware, and a new machine is a new node.
var backupHostFacts = []string{flockIDName, flockNameName, casaStateName, casaKeyName}

// backupRunner is the slice of the guest the backup costs.
type backupRunner interface {
	DataBackup(ctx context.Context, url, group string, host map[string][]byte, started time.Time) (bool, error)
}

// backupScheduler remembers the local date it last started a backup, in the household's zone,
// and the start of the run whose report it awaits from the guest's outbox (backupReported).
type backupScheduler struct {
	loc     *time.Location
	done    string
	waiting time.Time // zero when no report is awaited
	offsite offsiteCheck
}

func newBackupScheduler() *backupScheduler {
	return &backupScheduler{loc: householdLocation(), offsite: offsiteCheck{provider: syncProvider, inSync: inSync}}
}

// over reports whether the backup of the local date day is behind this node: it ran and its
// report is in, it could not start, or it is turned off. False until the night's window opens.
func (b *backupScheduler) over(day string) bool {
	return b.done == day && b.waiting.IsZero()
}

// backup starts tonight's run if it is due, and none is awaited: this node serves, and the local
// time is inside tonight's window. A night whose run could not start is recorded as a failed one,
// records nothing, and backupAged tells of a copy grown old and catches it up.
// records nothing.
func (cfg Config) backup(ctx context.Context, g backupRunner, b *backupScheduler, serving bool, now time.Time, n notify.Notifier, logf func(string, ...any)) {
	cfg.refreshDocuments(userDocuments, logf) // a registry read: where the backup folder is, if Documents moved
	if cfg.stateDir() == "" || cfg.hostNodeIP() == "" || !serving {
		return
	}
	// A catch-up asked while a run is awaited is that run: it is not started again.
	catchUp := cfg.backupAged(ctx, b, now, n, logf)
	if !b.waiting.IsZero() {
		return
	}
	b.offsite.tick(cfg.backupFolder(), cfg.readBackupRecord().Nights, now, logf)
	// A kicked run (an adoption, `briard backup`, a catch-up) runs now. Outside the window it does
	// not count as the night, which still runs and finds nearly nothing to add; inside it, it is
	// the night.
	asked := cfg.backupKick != nil && cfg.backupKick.Swap(false)
	if asked {
		// Stamped when taken up, not when this tick began: `briard backup` waits for a run that
		// started after it asked, and it asks before it kicks.
		now = time.Now()
	}
	kicked := asked || catchUp
	local := now.In(b.loc)
	day := local.Format(time.DateOnly)
	mins := local.Hour()*60 + local.Minute()
	if !kicked && (b.done == day || mins < backupAt || mins >= backupAt+backupWindow) {
		return
	}
	if !kicked && ranTonight(cfg.readBackupRecord().Nights, day, b.loc) {
		b.done = day
		return
	}
	if !kicked {
		b.done = day
	}
	if cfg.backupFolder() == "" {
		// Off is the household's decision: whatever was failing is no longer being asked of it.
		fireAlert(ctx, n, logf, backupWorking(cfg.Node, "The nightly backup is turned off."))
		cfg.ended(now, true, "the nightly backup is turned off")
		return
	}
	failed := func(why string) {
		logf("backup: %s", why)
		cfg.ended(now, true, why)
		cfg.recordNight(ctx, dashboard.BackupRun{At: now, Error: cfg.backupFailure(why)}, n, logf)
	}
	url := "http://" + net.JoinHostPort(cfg.hostNodeIP(), backupStorePort) + "/"
	sctx, cancel := context.WithTimeout(ctx, backupCallTimeout)
	// The group is the flock's ID (guestagent.backupRequest.Group says why): shared by every node
	// of the pair, and nobody else's.
	started, err := g.DataBackup(sctx, url, cfg.FlockID, cfg.backupHostFacts(logf), now)
	cancel()
	if err != nil {
		failed("could not start tonight's run: " + err.Error())
		return
	}
	if !started {
		// The guest has a run going that this loop did not start: awaited like one it did. Its
		// report records the night it ran, so whether that was tonight's is ranTonight's to say
		// once it is in; a kick waits for it the same way, and a catch-up is that run.
		logf("backup: the guest has a run going; waiting for its report")
		switch {
		case asked:
			cfg.backupKick.Store(true)
		case !kicked:
			b.done = ""
		}
	}
	b.waiting = now
}

// ranTonight reports whether the record's newest run started inside the window of the local date
// day: that run is the night, whoever started it. The record is what outlives this process, so a
// new channel or an agent restart inside the window does not start a second run -- which, failing
// like the first, would read as two failed nights.
func ranTonight(nights []dashboard.BackupRun, day string, loc *time.Location) bool {
	if len(nights) == 0 {
		return false
	}
	at := nights[0].At.In(loc)
	mins := at.Hour()*60 + at.Minute()
	return at.Format(time.DateOnly) == day && mins >= backupAt && mins < backupAt+backupWindow
}

// backupReported takes a run's report from the guest's outbox, logs it, and records it as the
// night it started -- unless there was nothing to back up. The run is the one this loop awaits,
// or one an earlier loop started (its channel went down before the report was taken): either way
// the report's start is the host's time for it. The outbox hands a report over at least once, so
// one whose run is a night already recorded is that night again, and is not recorded twice.
func (cfg Config) backupReported(ctx context.Context, b *backupScheduler, rep guestagent.BackupReport, n notify.Notifier, logf func(string, ...any)) {
	started := rep.Started
	b.waiting = time.Time{} // the guest runs one at a time: none is going now
	if slices.ContainsFunc(cfg.readBackupRecord().Nights, func(r dashboard.BackupRun) bool { return r.At.Equal(started) }) {
		logf("backup: the run of %s is recorded already", started.Format(time.RFC3339))
		return
	}
	switch {
	case rep.Error != "":
		logf("backup: FAILED (snapshot %q): %s", rep.Snapshot, rep.Error)
		cfg.ended(started, true, rep.Error)
	case rep.Snapshot == "":
		logf("backup: nothing to back up (no app has a snapshot yet)")
		cfg.ended(started, false, "nothing to back up: no app has a snapshot yet")
		return
	default:
		what := strings.Join(rep.Apps, ", ")
		if len(rep.FilesAreas) > 0 {
			what += " and the files of " + strings.Join(rep.FilesAreas, ", ")
		}
		logf("backup: snapshot %s of %s (files: %s): %d files, %d bytes added", rep.Snapshot, what, cmp.Or(rep.FilesSnapshot, "none"), rep.Files, rep.BytesAdded)
		cfg.ended(started, false, fmt.Sprintf("backed up %s: %d files, %s added (snapshot %.8s)", what, rep.Files, sizeWords(rep.BytesAdded), rep.Snapshot))
	}
	night := dashboard.BackupRun{At: started, Snapshot: rep.Snapshot, BytesAdded: rep.BytesAdded, Size: folderSize(cfg.backupFolder()), WrongKey: rep.WrongKey}
	if rep.WrongKey {
		night.Error = "the folder holds a backup made with another key -- an earlier install's? Enter that key on the Backup page to continue it, or choose another folder"
	} else if rep.Error != "" {
		night.Error = cfg.backupFailure(rep.Error)
	}
	cfg.recordNight(ctx, night, n, logf)
}

// recordNight keeps the run, newest first, and says what it means for the household: a second
// failed run in a row opens the backup alert, a good one ends it. Every run counts, however it
// started: a `briard backup` that fails is as much a backup that did not happen as a night.
func (cfg Config) recordNight(ctx context.Context, night dashboard.BackupRun, n notify.Notifier, logf func(string, ...any)) {
	var nights []dashboard.BackupRun
	if err := cfg.updateBackupRecord(func(r *backupRecord) {
		r.Nights = append([]dashboard.BackupRun{night}, r.Nights...)
		if len(r.Nights) > backupNightsKept {
			r.Nights = r.Nights[:backupNightsKept]
		}
		nights = r.Nights
	}); err != nil {
		logf("backup: could not record tonight's run: %v", err)
		nights = []dashboard.BackupRun{night}
	}
	if night.Error == "" {
		fireAlert(ctx, n, logf, backupWorking(cfg.Node, fmt.Sprintf("The backup into %s finished.", cfg.backupFolder())))
		return
	}
	streak := 0
	for streak < len(nights) && nights[streak].Error != "" {
		streak++
	}
	if streak >= backupAlertAfter {
		fireAlert(ctx, n, logf, backupFailing(cfg.Node, streak, night.Error))
	}
}

// backupAlertAfter is how many failed runs in a row reach the household. One is a laptop lid, a
// NAS rebooting, a sync drive not mounted yet; two is something to fix.
const backupAlertAfter = 2

// backupStaleAfter is how old the newest backup may be before the household is told, whatever the
// recorded nights say; backupCatchUpAfter how old before a run starts at once, outside the window.
// A run in the day costs the computer while it is in use, so it waits until the copy is a week old.
const (
	backupStaleAfter   = 3 * 24 * time.Hour
	backupCatchUpAfter = 7 * 24 * time.Hour
)

// backupAged asks once a day, at the first tick after the window, how old the newest backup is:
// older than backupStaleAfter opens the backup alert, older than backupCatchUpAfter also says to
// run one now. Two kinds of night record nothing, so the failed nights never count them: a run
// lost with the guest agent (killed for memory, the guest restarted) reports nothing, and a
// computer off or asleep for the whole window never starts one. Asked while a run is awaited too,
// since a run that hangs never reports. The day is the agent process's (backupAsked), not this
// session's: a guest agent killed in every run starts a new session each time, and would
// otherwise start the catch-up again each time. A good night ends the alert, as it ends the failed
// nights' (recordNight).
func (cfg Config) backupAged(ctx context.Context, b *backupScheduler, now time.Time, n notify.Notifier, logf func(string, ...any)) (catchUp bool) {
	local := now.In(b.loc)
	day := local.Format(time.DateOnly)
	folder := cfg.backupFolder()
	if folder == "" || cfg.backupAsked == nil || local.Hour()*60+local.Minute() < backupAt+backupWindow {
		return false
	}
	if asked := cfg.backupAsked.Load(); asked != nil && *asked == day {
		return false
	}
	cfg.backupAsked.Store(&day)
	newest, ever, ok := cfg.newestBackup(folder)
	if !ok || now.Sub(newest) < backupStaleAfter {
		return false
	}
	// A node with no app left has nothing to back up, and its runs end saying so, with no snapshot.
	if apps, _, _ := cfg.installedApps(logf); len(apps) == 0 {
		return false
	}
	catchUp = now.Sub(newest) >= backupCatchUpAfter
	logf("backup: no backup has finished into %s since %s (ever: %v; catching up: %v)", folder, newest.Format(time.RFC3339), ever, catchUp)
	fireAlert(ctx, n, logf, backupStale(cfg.Node, newest.In(b.loc), ever, catchUp))
	return catchUp
}

// newestBackup is when the newest snapshot in the repository at folder was written, read from the
// folder itself rather than the record, so that a run lost from the very first night counts too.
// With no snapshot it is when this machine was set up (its node id was minted), and ever is false.
// Not ok when the folder is not there: a missing folder is a failed night of its own, and so is
// one that cannot be read.
func (cfg Config) newestBackup(folder string) (newest time.Time, ever, ok bool) {
	if _, err := os.Stat(folder); err != nil {
		return time.Time{}, false, false
	}
	snaps, _ := os.ReadDir(filepath.Join(folder, "snapshots"))
	for _, e := range snaps {
		if fi, err := e.Info(); err == nil && fi.ModTime().After(newest) {
			newest, ever = fi.ModTime(), true
		}
	}
	if ever {
		return newest, true, true
	}
	id, err := os.Stat(filepath.Join(cfg.stateDir(), nodeIDName))
	if err != nil {
		return time.Time{}, false, false
	}
	return id.ModTime(), false, true
}

// backupFailure says what went wrong in the household's terms, from what the host can see of the
// folder itself rather than from the run's own words: a folder that is not there wants a disk
// plugged in, one that cannot be written wants its permissions, anything else is the run's.
func (cfg Config) backupFailure(runErr string) string {
	dir := cfg.backupFolder()
	if _, err := os.Stat(dir); err != nil {
		return fmt.Sprintf("the backup folder %s is not there. If it is on a disk or a network drive, connect it", dir)
	}
	f, err := os.CreateTemp(dir, ".briard-check-")
	if err != nil {
		return fmt.Sprintf("Briard cannot write to the backup folder %s (%v)", dir, err)
	}
	f.Close()
	_ = os.Remove(f.Name())
	return "the backup did not finish: " + runErr
}

// backupFailing is the open alert: the copy is getting old, the data is intact -- a Warning.
func backupFailing(node string, runs int, why string) notify.Alert {
	return notify.Alert{
		Key:      "backup",
		Kind:     notify.Open,
		Severity: notify.Warning,
		Title:    "Briard: the nightly backup is not working",
		Body: fmt.Sprintf("The last %d backups on machine %s did not happen: %s. Your apps and their data are fine; "+
			"the backup copy is what is getting old.", runs, node, why),
	}
}

// backupStale is the same alert when no night failed but none finished either: the runs were lost,
// or the computer was off or asleep at 02:00.
func backupStale(node string, since time.Time, ever, catchUp bool) notify.Alert {
	body := fmt.Sprintf("No backup of machine %s has finished since %s.", node, since.Format("Mon 2 Jan"))
	if !ever {
		body = fmt.Sprintf("No backup of machine %s has finished yet; it was set up on %s.", node, since.Format("Mon 2 Jan"))
	}
	body += " The backup runs at 02:00, and a computer that is off or asleep then misses it."
	if catchUp {
		body += " A backup is running now to catch up."
	}
	return notify.Alert{
		Key:      "backup",
		Kind:     notify.Open,
		Severity: notify.Warning,
		Title:    "Briard: the nightly backup is not working",
		Body:     body + " Your apps and their data are fine; the backup copy is what is getting old.",
	}
}

// backupWorking ends it; the store drops it when nothing is open, which is every other night.
func backupWorking(node, why string) notify.Alert {
	return notify.Alert{
		Key:   "backup",
		Kind:  notify.Resolved,
		Title: "Briard: the nightly backup is working again",
		Body:  fmt.Sprintf("%s (machine %s)", why, node),
	}
}

// backupNightsKept is how many nights this node's record holds, so the page can say what each one
// added: as far back as the oldest the repository keeps (the guest's forget), which is the last
// night of the week before last, 14 days old on a Sunday.
const backupNightsKept = 15

// folderSize is what the folder holds, summed from what each file says it is -- never read, so a
// sync client's placeholder for a file it has moved to the cloud costs nothing. 0 when unreadable.
func folderSize(dir string) int64 {
	if dir == "" {
		return 0
	}
	var n int64
	_ = filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			if fi, err := d.Info(); err == nil {
				n += fi.Size()
			}
		}
		return nil
	})
	return n
}

// The off-site check: whether the folder's sync client -- OneDrive, where Documents is OneDrive's
// (backupFolder, on Windows) -- has uploaded the newest good night. Being under a sync client says
// only that it should upload: OneDrive syncs nothing while nobody is signed in, a full plan stops
// it, sync can be paused. So the answer is per file, from the client's own record (inSync), over
// every file modified since the night started -- which needs nothing recorded and survives an
// agent restart.
//
// A long read, so off the loop as every long read is: a walk of the repository and a handle per
// new file, in a goroutine the tick collects, between runs, on the node that serves. Asked once
// per night and folder, again every offsiteRetry while some file is waiting, and not again once
// the night is all uploaded or the folder is under no sync client. "Could not tell" (an unreadable
// state, a file the client has not taken up yet, a night with no files found) is waiting, never
// synced.
const offsiteRetry = 10 * time.Minute

// offsiteCheck is the check's state, carried by the backup scheduler.
type offsiteCheck struct {
	provider func(dir string) (string, error) // the sync client holding dir (syncProvider)
	inSync   func(path string) error          // nil when that client has uploaded path (inSync)
	// folder and night are what the answer is about: a new one of either asks again.
	folder string
	night  time.Time
	// in and synced are the answer, offsiteAnswer's.
	in      string
	synced  bool
	next    time.Time // when to ask again while waiting
	done    bool      // asked, and settled for this night and folder
	running chan offsiteAnswer
}

// offsiteAnswer is what one check found.
type offsiteAnswer struct {
	folder          string
	night           time.Time
	in              string
	synced          bool
	files, uploaded int
	why             error // why not synced: the folder's sync client could not be read, or the first file that is not uploaded
}

// tick collects a check in flight, or starts one when one is due. nights are the record's, newest
// first; the newest without an error is the one asked about.
func (o *offsiteCheck) tick(folder string, nights []dashboard.BackupRun, now time.Time, logf func(string, ...any)) {
	var night time.Time
	for _, n := range nights {
		if n.Error == "" && n.Snapshot != "" {
			night = n.At
			break
		}
	}
	if folder != o.folder || !night.Equal(o.night) {
		*o = offsiteCheck{provider: o.provider, inSync: o.inSync, folder: folder, night: night, running: o.running}
	}
	if o.running != nil {
		select {
		case a := <-o.running:
			o.running = nil
			if a.folder != o.folder || !a.night.Equal(o.night) {
				return // asked about a folder or a night since replaced; the next tick asks about this one
			}
			if a.in != o.in || a.synced != o.synced {
				switch {
				case a.in == "":
					logf("backup: off-site: %s is in no sync client's folder (%v)", folder, a.why)
				case a.synced:
					logf("backup: off-site: %s has uploaded the night of %s (%d files)", a.in, night.Format(time.DateTime), a.files)
				default:
					logf("backup: off-site: waiting for %s: %d of %d files of the night of %s uploaded (%v)", a.in, a.uploaded, a.files, night.Format(time.DateTime), a.why)
				}
			}
			o.in, o.synced = a.in, a.synced
			o.done = a.in == "" || a.synced
			o.next = now.Add(offsiteRetry)
		default:
		}
		return
	}
	if folder == "" || night.IsZero() || o.done || now.Before(o.next) {
		return
	}
	o.running = make(chan offsiteAnswer, 1)
	go func(out chan<- offsiteAnswer, provider func(string) (string, error), inSync func(string) error) {
		out <- offsiteRead(folder, night, provider, inSync)
	}(o.running, o.provider, o.inSync)
}

// offsiteRead runs the check once: the folder's sync client, then every file modified since the
// night started. A file or directory it could not read counts as not uploaded.
func offsiteRead(folder string, night time.Time, provider func(string) (string, error), inSync func(string) error) offsiteAnswer {
	a := offsiteAnswer{folder: folder, night: night}
	if a.in, a.why = provider(folder); a.in == "" {
		return a
	}
	unread := false
	_ = filepath.WalkDir(folder, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			unread = true
			a.why = cmp.Or(a.why, err)
			return nil
		}
		if d.IsDir() {
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			unread = true
			a.why = cmp.Or(a.why, err)
			return nil
		}
		if fi.ModTime().Before(night) {
			return nil
		}
		a.files++
		if err := inSync(p); err != nil {
			a.why = cmp.Or(a.why, fmt.Errorf("%s: %w", p, err))
			return nil
		}
		a.uploaded++
		return nil
	})
	a.synced = !unread && a.files > 0 && a.uploaded == a.files
	if a.files == 0 && a.why == nil {
		a.why = errors.New("no file of the night found")
	}
	return a
}

// backupHostFacts reads the host facts that exist. An absent one is a node that never had it (no
// casa claim); an unreadable one is logged and left out -- tonight's backup is worth more than
// one missing file.
func (cfg Config) backupHostFacts(logf func(string, ...any)) map[string][]byte {
	out := map[string][]byte{}
	for _, name := range backupHostFacts {
		b, err := os.ReadFile(filepath.Join(cfg.stateDir(), name))
		switch {
		case err == nil:
			out[name] = b
		case !errors.Is(err, fs.ErrNotExist):
			logf("backup: leaving out %s: %v", name, err)
		}
	}
	return out
}

// backupRecordName is the backup's node-local record: the folder, which is a path on this host,
// and what the nights did here. The key and the household's word that it is saved are the
// volume's (guestagent's data.backup.key) -- one household, one key.
const backupRecordName = "backup.json"

// backupRecord is that file. Folder is the folder the backup last ran into, kept while it is off
// so turning it on again knows where; Previous the one it ran into before the household moved it;
// Nights the recent runs, newest first.
type backupRecord struct {
	Folder   string                `json:"folder,omitempty"`
	Previous string                `json:"previous,omitempty"`
	Nights   []dashboard.BackupRun `json:"nights,omitempty"`
	// Documents is where the installing account's Documents last was (refreshDocuments).
	Documents string `json:"documents,omitempty"`
}

// backupFolder is the backup folder as it stands now: `config set backup-dir` turns it off and on
// at runtime, and the store and the nightly tick both read it. backupLive is atomic because the
// store reads it from its own goroutine; nil (every unit test that does not set it) reads
// BackupDir.
func (cfg Config) backupFolder() string {
	return cfg.resolveBackupDir(cfg.backupDir())
}

// backupDir is BACKUP_DIR as written: %DOCUMENTS% still in it (resolveBackupDir).
func (cfg Config) backupDir() string {
	if cfg.backupLive != nil {
		return *cfg.backupLive.Load()
	}
	return cfg.BackupDir
}

// %DOCUMENTS% at the head of BACKUP_DIR stands for the installing account's Documents wherever it
// is now. The Windows install writes the backup folder so (install_windows.go's backupFolder):
// OneDrive's folder backup, turned on later, moves Documents (the folder and its backups with it)
// and re-points the account's Documents there, so a path written once would name a folder that is
// gone. Documents is read from the account's own hive (userDocuments), which Windows loads only
// while the account is logged on: read at every tick, the last answer kept on this node (the
// backup record) for an agent started while nobody is logged on. Not logged on keeps the last
// answer, never a guess; OneDrive moves Documents only while someone is. Never read, the value is
// left as written: no such folder, and the run says so.
const documentsPlaceholder = "%DOCUMENTS%"

// resolveBackupDir is a BACKUP_DIR value with %DOCUMENTS% replaced by the account's Documents now.
func (cfg Config) resolveBackupDir(raw string) string {
	rest, ok := strings.CutPrefix(raw, documentsPlaceholder)
	if !ok || cfg.backupDocs == nil {
		return raw
	}
	if d := cfg.backupDocs.Load(); d != nil && *d != "" {
		return *d + rest
	}
	return raw
}

// refreshDocuments reads where the installing account's Documents is now, and keeps it when it
// moved. read is userDocuments; an error is "not logged on": the last answer stands.
func (cfg Config) refreshDocuments(read func(sid string) (string, error), logf func(string, ...any)) {
	if cfg.backupDocs == nil || cfg.InstallUser == "" {
		return
	}
	docs, err := read(cfg.InstallUser)
	if err != nil || docs == "" {
		return
	}
	old := cfg.backupDocs.Load()
	if old != nil && *old == docs {
		return
	}
	cfg.backupDocs.Store(&docs)
	if err := cfg.updateBackupRecord(func(r *backupRecord) { r.Documents = docs }); err != nil {
		logf("backup: could not remember where Documents is: %v", err)
	}
	if old != nil && *old != "" {
		logf("backup: Documents moved from %s to %s; the backup folder follows it", *old, docs)
	}
}

func (cfg Config) readBackupRecord() backupRecord {
	var rec backupRecord
	if b, err := os.ReadFile(filepath.Join(cfg.stateDir(), backupRecordName)); err == nil {
		_ = json.Unmarshal(b, &rec)
	}
	return rec
}

// updateBackupRecord changes the record and writes it whole (tmp + fsync + rename: the file is the
// only copy of what the household acknowledged).
func (cfg Config) updateBackupRecord(change func(*backupRecord)) error {
	if cfg.stateDir() == "" {
		return errors.New("no state directory")
	}
	rec := cfg.readBackupRecord()
	change(&rec)
	b, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	return atomicfile.Write(filepath.Join(cfg.stateDir(), backupRecordName), b, 0o600, 0o700)
}

// backupView is what the page is told: the folder (in use, or the one it returns to) and the
// record. Not the key: it lives on the volume, and the page, on the same volume, reads it there
// (dashboard.BackupKeyPath); the host acts on the backup, never on the key.
func (cfg Config) backupView() dashboard.Backup {
	rec := cfg.readBackupRecord()
	v := dashboard.Backup{Folder: cfg.backupFolder(), On: cfg.backupFolder() != "", Previous: rec.Previous, Nights: rec.Nights}
	if !v.On {
		v.Folder = cfg.resolveBackupDir(rec.Folder)
		if v.Folder == "" {
			v.Folder = defaultBackupDir // where turning it on goes (applyBackupSetting)
		}
	}
	return v
}

// backupViewGuest is the slice of the guest the page's copy costs.
type backupViewGuest interface {
	DashboardBackup(ctx context.Context, b dashboard.Backup) error
}

// pushBackupView hands the guest the page's view when it differs from what this connection last
// pushed. pushed starts empty with every connection, so a fresh guest is always told. b is the
// scheduler -- the off-site check's last answer, and the run going now -- nil tells the page
// nothing about either.
func (cfg Config) pushBackupView(ctx context.Context, r any, b *backupScheduler, pushed *string, logf func(string, ...any)) {
	g, ok := r.(backupViewGuest)
	if !ok || cfg.stateDir() == "" {
		return
	}
	v := cfg.backupView()
	v.OffsiteUnknown = !offsiteCanTell
	if b != nil {
		v.OffsiteIn, v.OffsiteSynced = b.offsite.in, b.offsite.synced
		v.Running = b.waiting
	}
	if cfg.backupEnded != nil {
		v.Ended = cfg.backupEnded.Load()
	}
	raw, err := json.Marshal(v)
	if err != nil || string(raw) == *pushed {
		return
	}
	pctx, cancel := context.WithTimeout(ctx, backupCallTimeout)
	defer cancel()
	if err := g.DashboardBackup(pctx, v); err != nil {
		logf("backup: dashboard copy: %v", err)
		return
	}
	*pushed = string(raw)
}

// The backup's three settings, through `config set` -- the one runtime writer -- so the page and
// the CLI change them the same way. Applied in place: the store and the tick read backupFolder()
// at every use, so nothing restarts, and the guest is not involved.
//
//   - backup-dir: "" turns it off (BACKUP_DIR="", existing backups left where they are); the
//     folder it last used (with none, the agent's own) turns it on again; any other folder moves
//     it there, once checkBackupFolder has passed it.
//   - backup-key-saved: "yes" records that the household has the key somewhere else -- on the
//     volume beside the key, through the guest: the household's word is the household's.
//   - backup-adopt: the key that opens the backup already in the folder; the household's own key
//     is added to it (the guest's data.backup.adopt) and a run starts now. The typed key is this
//     one directive's payload and is kept nowhere.
const (
	settingBackupDir      = "backup-dir"
	settingBackupKeySaved = "backup-key-saved"
	settingBackupAdopt    = "backup-adopt"
)

// backupSettings are the keys applyBackupSetting answers for.
var backupSettings = map[string]bool{settingBackupDir: true, settingBackupKeySaved: true, settingBackupAdopt: true}

// isBackupSetting says whether a config-set payload names one of the backup's settings -- the only
// config-set the guest's page may ask for (adminport.go).
func isBackupSetting(payload string) bool {
	var s api.ConfigSetting
	if json.Unmarshal([]byte(payload), &s) != nil {
		return false
	}
	return backupSettings[s.Key]
}

// applyBackupSetting applies a config-set naming a backup setting; ok is false for any other key.
func (cfg Config) applyBackupSetting(ctx context.Context, d api.Directive, r any, logf func(string, ...any)) (out api.DirectiveOutcome, ok bool) {
	var s api.ConfigSetting
	if err := json.Unmarshal([]byte(d.Payload), &s); err != nil || !backupSettings[s.Key] {
		return api.DirectiveOutcome{}, false
	}
	failed := func(format string, a ...any) (api.DirectiveOutcome, bool) {
		return api.DirectiveOutcome{ID: d.ID, State: api.OutcomeFailed, Detail: fmt.Sprintf(format, a...)}, true
	}
	done := func(format string, a ...any) (api.DirectiveOutcome, bool) {
		return api.DirectiveOutcome{ID: d.ID, State: api.OutcomeDone, Detail: fmt.Sprintf(format, a...)}, true
	}
	if cfg.backupLive == nil || cfg.stateDir() == "" {
		return failed("this machine keeps no backup settings")
	}
	if s.Key == settingBackupKeySaved {
		if s.Value != "yes" {
			return failed(`%s takes "yes"`, settingBackupKeySaved)
		}
		g, ok := r.(interface {
			DataBackupKey(ctx context.Context, saved bool) (guestagent.BackupKey, error)
		})
		if !ok {
			return failed("no VM on this machine to record it on")
		}
		kctx, cancel := context.WithTimeout(ctx, backupCallTimeout)
		defer cancel()
		if _, err := g.DataBackupKey(kctx, true); err != nil {
			return failed("could not record it: %v", err)
		}
		logf("backup: the household has saved the recovery key")
		return done("noted: the recovery key is saved")
	}
	if s.Key == settingBackupAdopt {
		g, ok := r.(backupAdopter)
		if !ok || !g.SupportsBackupAdopt() {
			return failed("this VM cannot adopt a backup; update the VM first")
		}
		folder := cfg.backupFolder()
		if folder == "" || cfg.hostNodeIP() == "" {
			return failed("the nightly backup is off: turn it on, into the folder that holds the backup, first")
		}
		if !isResticRepository(folder) {
			return failed("%s holds no backup to adopt", folder)
		}
		actx, cancel := context.WithTimeout(ctx, configSetBudget)
		defer cancel()
		url := "http://" + net.JoinHostPort(cfg.hostNodeIP(), backupStorePort) + "/"
		if err := g.DataBackupAdopt(actx, url, s.Value); err != nil {
			return failed("not adopted: %v", err)
		}
		if cfg.backupKick != nil {
			cfg.backupKick.Store(true)
		}
		logf("backup: adopted the backup in %s; a run starts now", folder)
		return done("the backup in %s is now this household's; tonight's copy is being made now", folder)
	}
	// Raw and resolved: the value is kept as given -- %DOCUMENTS% and all, so it keeps following
	// Documents -- and every check is of the folder it names now.
	rawNow, now := cfg.backupDir(), cfg.backupFolder()
	want := s.Value
	last := cfg.readBackupRecord().Folder
	if want != "" && want == cfg.resolveBackupDir(last) {
		want = last // "on" names the folder the page showed; the record has how it was written
	}
	wantDir := cfg.resolveBackupDir(want)
	switch {
	case want == "":
	case want == defaultBackupDir:
		if err := os.MkdirAll(want, 0o700); err != nil {
			return failed("%v", err)
		}
	case wantDir == now || want == last:
		// A folder this backup already uses: nothing to check.
	default:
		if err := checkBackupFolder(wantDir); err != nil {
			return failed("%v", err)
		}
	}
	if want == rawNow {
		return done("the backup is already %s; nothing changed", backupWord(now))
	}
	path := cfg.configPathForMessage()
	if err := setConfigKey(path, "BACKUP_DIR", want, false); err != nil {
		return failed("could not record it in %s: %v", path, err)
	}
	// Moved, not carried: the earlier backups stay where they are, the household's to keep or
	// delete; the next night opens the repository already in the new folder (one the household
	// moved there itself) or starts one, with the same key. Off, the folder is remembered as
	// written, so on comes back to it.
	if err := cfg.updateBackupRecord(func(r *backupRecord) {
		if want == "" {
			r.Folder = cmp.Or(rawNow, r.Folder)
			return
		}
		// The folder it leaves: the record's, or -- never moved before -- the installer's; and
		// only one holding backups, since the page says the earlier backups are in it.
		if left := cfg.resolveBackupDir(cmp.Or(r.Folder, rawNow)); left != "" && left != wantDir && isResticRepository(left) {
			r.Previous = left
		}
		r.Folder = want
	}); err != nil {
		logf("backup: could not remember the folder: %v", err)
	}
	cfg.backupLive.Store(&want)
	logf("backup: %s -> %s, recorded in %s", backupWord(now), backupWord(wantDir), path)
	return done("the nightly backup is now %s", backupWord(wantDir))
}

// backupWord names a BACKUP_DIR value for a person.
func backupWord(dir string) string {
	if dir == "" {
		return "off"
	}
	return "on, into " + dir
}

// checkBackupFolder is what a folder must be before the host, as root, writes the backup into it
// -- and before it serves what is in it to the guest, which may be the one asking:
//
//   - a full path to a folder that exists. Never created here: a missing folder may be a disk not
//     mounted, and creating it would write onto whatever is underneath.
//   - owned by a person, not root: every file is given the folder's owner, so it stays theirs, and
//     no system directory qualifies. Linux only: on Windows the folder's inherited ACL makes the
//     files a person's, and OwnerUID says ErrUnsupported.
//   - empty, or already a restic repository (these backups, moved there by the household, which
//     the next night continues). Hidden files (a sync client's marker) do not count. Anything else
//     is refused: the store answers `GET /config` from the folder, so a folder holding some other
//     `config` (~/.kube, ~/.ssh) would hand that file to whoever asks for the backup's.
//   - writable: a read-only mount is found now, not at 02:00.
func checkBackupFolder(dir string) error {
	if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir {
		return fmt.Errorf("%q is not a full path to a folder (like /home/you/Backups)", dir)
	}
	fi, err := os.Stat(dir)
	if err != nil {
		return fmt.Errorf("there is no folder at %s: create it first", dir)
	}
	if !fi.IsDir() {
		return fmt.Errorf("%s is not a folder", dir)
	}
	uid, err := platform.OwnerUID(dir)
	if err != nil && !errors.Is(err, errors.ErrUnsupported) {
		return fmt.Errorf("%s: %v", dir, err)
	}
	if err == nil && uid == 0 {
		return fmt.Errorf("%s belongs to root: choose a folder a person owns, like one in their home", dir)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("%s cannot be read: %v", dir, err)
	}
	visible := 0
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), ".") {
			visible++
		}
	}
	if visible > 0 && !isResticRepository(dir) {
		return fmt.Errorf("%s already holds other files: choose an empty folder, or one that holds these backups", dir)
	}
	f, err := os.CreateTemp(dir, ".briard-check-")
	if err != nil {
		return fmt.Errorf("%s cannot be written: %v", dir, err)
	}
	f.Close()
	return os.Remove(f.Name())
}

// isResticRepository says whether dir is one: a config file and a keys directory, as every restic
// repository has.
func isResticRepository(dir string) bool {
	c, err := os.Stat(filepath.Join(dir, "config"))
	k, kerr := os.Stat(filepath.Join(dir, "keys"))
	return err == nil && c.Mode().IsRegular() && kerr == nil && k.IsDir()
}

// backupRestorer is the slice of the guest a restore from the backup costs beyond what a restore
// of a ring member already does.
type backupRestorer interface {
	DataBackupRestore(ctx context.Context, url, snapshot, app string) (string, error)
	SupportsBackupRestore() bool
}

// applyBackupRestore puts one app back to one night of the backup: the night's copy becomes a
// ring member (the guest's data.backup.restore), restored as any member is (applyAppRestore) -- so
// the images, the undo point, the stop, the swap, the manifest and the converge are the one path
// History already has, and the restore is a row that can be undone. The materialisation costs
// nothing the household can see: the app keeps running while the night is read in, a night that
// cannot be read leaves the ring as it was, and everything that can refuse refuses before
// applyAppRestore stops anything.
func (cfg Config) applyBackupRestore(ctx context.Context, g appInstaller, d api.Directive, logf func(string, ...any)) api.DirectiveOutcome {
	failed := func(detail string) api.DirectiveOutcome {
		return api.DirectiveOutcome{ID: d.ID, State: api.OutcomeFailed, Detail: detail}
	}
	var req api.BackupRestore
	if err := json.Unmarshal([]byte(d.Payload), &req); err != nil || req.App == "" {
		return failed("the payload does not name an app and a night")
	}
	if req.Snapshot == "" {
		req.Snapshot = "latest"
	}
	br, ok := g.(backupRestorer)
	if !ok || !br.SupportsBackupRestore() {
		return failed("this VM is too old to restore from the backup; update the VM first")
	}
	if cfg.backupFolder() == "" || cfg.hostNodeIP() == "" {
		return failed("the backup is turned off on this machine, so there is no repository to restore from")
	}
	url := "http://" + net.JoinHostPort(cfg.hostNodeIP(), backupStorePort) + "/"
	mctx, cancel := cfg.beat.budget(ctx, installBudget)
	member, err := br.DataBackupRestore(mctx, url, req.Snapshot, req.App)
	cancel()
	if err != nil {
		return failed(fmt.Sprintf("read %s's copy from the backup (nothing was changed): %v", req.App, err))
	}
	logf("backup restore %s: night %s is in the ring as %s; restoring it", req.App, req.Snapshot, member)
	return cfg.applyAppRestore(ctx, g, api.Directive{ID: d.ID, Kind: api.DirectiveAppRestore, Payload: member}, logf)
}

// backupLister is the slice of the guest the Backup page's list costs.
type backupLister interface {
	DataBackupList(ctx context.Context, url, group string) ([]dashboard.BackupListing, error)
	SupportsBackupList() bool
}

// applyBackupList answers what the household's repository holds, for the Backup page's restore:
// every backup newest first, the apps in each. The guest reads it (data.backup.list), from the
// store this host serves it; this node's own record of its runs cannot answer it -- an adopted
// folder's backups, and the apps in any of them, are in the repository alone.
func (cfg Config) applyBackupList(ctx context.Context, g backupLister, d api.Directive) api.DirectiveOutcome {
	failed := func(detail string) api.DirectiveOutcome {
		return api.DirectiveOutcome{ID: d.ID, State: api.OutcomeFailed, Detail: detail}
	}
	if !g.SupportsBackupList() {
		return failed("this VM is too old to list the backup; update the VM first")
	}
	if cfg.backupFolder() == "" || cfg.hostNodeIP() == "" {
		return failed("the backup is turned off on this machine, so there is no repository to list")
	}
	// A folder with no repository yet holds no backup: the first run makes it, so a new install's
	// folder is empty until then, and restic would answer "repository does not exist". Read off the
	// folder this host serves, before the guest is asked.
	if !isResticRepository(cfg.backupFolder()) {
		return api.DirectiveOutcome{ID: d.ID, State: api.OutcomeDone, Detail: "[]"}
	}
	url := "http://" + net.JoinHostPort(cfg.hostNodeIP(), backupStorePort) + "/"
	lctx, cancel := context.WithTimeout(ctx, backupListTimeout)
	defer cancel()
	list, err := g.DataBackupList(lctx, url, cfg.FlockID)
	if err != nil {
		return failed(fmt.Sprintf("read the backup: %v", err))
	}
	raw, err := json.Marshal(list)
	if err != nil {
		return failed(err.Error())
	}
	return api.DirectiveOutcome{ID: d.ID, State: api.OutcomeDone, Detail: string(raw)}
}

// backupListTimeout bounds the list: one restic call for the snapshots and one per backup, a
// handful since the repository keeps two days and two weeks' last.
const backupListTimeout = 2 * time.Minute

// backupCandidateDir is the folder the store serves read-only under /candidate/, "" while none is.
func (cfg Config) backupCandidateDir() string {
	if cfg.backupCandidate == nil {
		return ""
	}
	if p := cfg.backupCandidate.Load(); p != nil {
		return *p
	}
	return ""
}

// The folder move, read first (api.DirectiveBackupFolder): the Backup page's Change asks what the
// folder holds, says it, and moves only once the household has confirmed -- a folder of another
// key's backups with that key, so the switch and the adoption happen together and the backup is
// never left in a folder this household cannot open. The read is with this household's key
// (restic's snapshot list decrypts, so it proves whose backups are there): the guest's own list
// (data.backup.list), pointed at the store's read-only candidate root, set for the read alone and
// cleared after it. One read at a time: a second is refused rather than handed the first's folder.
func (cfg Config) applyBackupFolder(ctx context.Context, d api.Directive, r any, logf func(string, ...any)) api.DirectiveOutcome {
	failed := func(format string, a ...any) api.DirectiveOutcome {
		return api.DirectiveOutcome{ID: d.ID, State: api.OutcomeFailed, Detail: fmt.Sprintf(format, a...)}
	}
	var req api.BackupFolder
	if err := json.Unmarshal([]byte(d.Payload), &req); err != nil || req.Folder == "" {
		return failed("the payload does not name a folder")
	}
	if cfg.backupLive == nil || cfg.stateDir() == "" {
		return failed("this machine keeps no backup settings")
	}
	rawNow, now := cfg.backupDir(), cfg.backupFolder()
	if req.Folder == now {
		return failed("backups are already stored in %s", now)
	}
	if err := checkBackupFolder(req.Folder); err != nil {
		return failed("%v", err)
	}
	check := dashboard.BackupFolderCheck{Folder: req.Folder, Empty: !isResticRepository(req.Folder)}
	if left := cmp.Or(now, cfg.resolveBackupDir(cfg.readBackupRecord().Folder)); left != "" && isResticRepository(left) {
		check.Previous = left
	}
	if !check.Empty {
		l, ok := r.(backupLister)
		if !ok || !l.SupportsBackupList() {
			return failed("this VM is too old to read a backup folder; update the VM first")
		}
		if cfg.hostNodeIP() == "" || cfg.backupCandidate == nil {
			return failed("this machine serves no backup folder to read")
		}
		dir := req.Folder
		if !cfg.backupCandidate.CompareAndSwap(nil, &dir) {
			return failed("another folder is being read; try again in a moment")
		}
		url := "http://" + net.JoinHostPort(cfg.hostNodeIP(), backupStorePort) + "/" + backupCandidateRoot + "/"
		lctx, cancel := context.WithTimeout(ctx, backupListTimeout)
		list, err := l.DataBackupList(lctx, url, cfg.FlockID)
		cancel()
		cfg.backupCandidate.Store(nil)
		switch {
		case err != nil && strings.Contains(err.Error(), guestagent.ResticWrongKey):
			check.OtherKey = true
		case err != nil:
			return failed("the backups in %s could not be read: %v", req.Folder, err)
		}
		for _, b := range list {
			if !b.Own {
				check.Earlier++
				continue
			}
			check.Own++
			if b.At.After(check.Newest) {
				check.Newest = b.At
			}
		}
	}
	if !req.Confirm {
		raw, err := json.Marshal(check)
		if err != nil {
			return failed("%v", err)
		}
		return api.DirectiveOutcome{ID: d.ID, State: api.OutcomeDone, Detail: string(raw)}
	}
	key := strings.TrimSpace(req.Key)
	if check.OtherKey && key == "" {
		return failed("%s holds backups made with another key: enter that key to continue them here", req.Folder)
	}
	before := cfg.readBackupRecord()
	set := func(k, v string) api.DirectiveOutcome {
		payload, _ := json.Marshal(api.ConfigSetting{Key: k, Value: v})
		out, _ := cfg.applyBackupSetting(ctx, api.Directive{ID: d.ID, Kind: api.DirectiveConfigSet, Payload: string(payload)}, r, logf)
		return out
	}
	if out := set(settingBackupDir, req.Folder); out.State != api.OutcomeDone {
		return out
	}
	if !check.OtherKey {
		return api.DirectiveOutcome{ID: d.ID, State: api.OutcomeDone, Detail: fmt.Sprintf("backups are now stored in %s", req.Folder)}
	}
	if out := set(settingBackupAdopt, key); out.State != api.OutcomeDone {
		// Not left in a folder it cannot open: back where it was -- as written, so %DOCUMENTS%
		// keeps following -- and the record as it was.
		if back := set(settingBackupDir, rawNow); back.State != api.OutcomeDone {
			logf("backup: could not go back to %q after the adoption failed: %s", rawNow, back.Detail)
		}
		if err := cfg.updateBackupRecord(func(r *backupRecord) { r.Folder, r.Previous = before.Folder, before.Previous }); err != nil {
			logf("backup: could not restore the folder record: %v", err)
		}
		return failed("the folder was not changed: %s", out.Detail)
	}
	return api.DirectiveOutcome{ID: d.ID, State: api.OutcomeDone, Detail: fmt.Sprintf("backups are now stored in %s, continuing the ones there", req.Folder)}
}

// expandUserProfile puts an account's profile folder in place of %USERPROFILE% -- as the account's
// own shell would, in any case -- in a path read from its hive.
func expandUserProfile(raw, profile string) string {
	const v = "%USERPROFILE%"
	if i := strings.Index(strings.ToUpper(raw), v); i >= 0 {
		return raw[:i] + profile + raw[i+len(v):]
	}
	return raw
}

// backupAdopter is the slice of the guest an adoption costs.
type backupAdopter interface {
	DataBackupAdopt(ctx context.Context, url, password string) error
	SupportsBackupAdopt() bool
}

// ended records how the run started at started ended, for `briard backup` to read and the page to
// say.
func (cfg Config) ended(started time.Time, failed bool, detail string) {
	if cfg.backupEnded != nil {
		cfg.backupEnded.Store(&dashboard.BackupEnd{Started: started, Failed: failed, Detail: detail})
	}
}

// sizeWords is a byte count as the CLI says it.
func sizeWords(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.0f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.0f kB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d bytes", n)
}

// backupNowBudget bounds `briard backup`'s wait: a first run copies everything, and may take an hour.
const backupNowBudget = 90 * time.Minute

// applyBackupNow is `briard backup`: the nightly run, now -- the newest History snapshot of every
// app, into the folder, as at 02:00 -- answered once it has ended. It kicks the scheduler rather
// than starting a run itself: the run, its report and its record stay the scheduler's, so this and
// the night's are never two runs at once (asked during one, it waits for that one, then runs).
// Like an adoption's kick, it does not count as the night: the night still runs. The page asks and
// does not wait (api.BackupNowStart), since a run may take an hour, far past any page request's
// timeout; it follows the run in the view -- the run going, then how it ended (pushBackupView).
func (cfg Config) applyBackupNow(ctx context.Context, d api.Directive) api.DirectiveOutcome {
	failed := func(detail string) api.DirectiveOutcome {
		return api.DirectiveOutcome{ID: d.ID, State: api.OutcomeFailed, Detail: detail}
	}
	if cfg.backupKick == nil || cfg.backupEnded == nil {
		return failed("this agent has no backup scheduler")
	}
	if cfg.backupFolder() == "" {
		return failed("the nightly backup is turned off on this machine; turn it on from the Backup page first")
	}
	asked := time.Now()
	cfg.backupKick.Store(true)
	if d.Payload == api.BackupNowStart {
		return api.DirectiveOutcome{ID: d.ID, State: api.OutcomeDone, Detail: "a backup starts now"}
	}
	ctx, cancel := context.WithTimeout(ctx, backupNowBudget)
	defer cancel()
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return failed("the backup has not ended yet; the Backup page, or `briard logs`, says how it ends")
		case <-tick.C:
			if e := cfg.backupEnded.Load(); e != nil && !e.Started.Before(asked) {
				if e.Failed {
					return failed(e.Detail)
				}
				return api.DirectiveOutcome{ID: d.ID, State: api.OutcomeDone, Detail: e.Detail}
			}
		}
	}
}
