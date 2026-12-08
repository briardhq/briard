package host

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"
	"time"

	"briard.io/shared/api"
	"briard.io/shared/notify"
)

// The data volume resized by the node itself: grown while it fills, and shrunk a part a night
// once it has room it does not use, by the same acts `briard storage resize` runs
// (storageresize.go).
//
// Nothing here remembers a run. Every look reads the volume and decides from what it reads, so
// there is no day's total and no goal to lose across a restart.
//
// What is read is room: what a writer can still write before it is refused. That is less than the
// filesystem's free space by what the files tier holds back for the apps' own data and what btrfs
// keeps for itself, and only the files tick measures it, with the quota tree, every five minutes
// (guestagent, FilesTickReport.Room). The tick reads the filesystem's own free count beside it,
// and between ticks the loop reads that count alone, which starts no process in the guest, and
// takes the same difference off it. A copy over a home network writes half a gigabyte between two
// cycles of the loop, and a great deal between two ticks.
//
// A reading taken before the volume last changed size is never used (filesTickScheduler.room), so
// each grow is followed by a tick, which sets the caps from the new size, before the next is
// considered.
//
// The grow is made the moment it is due: a volume that fills cannot wait. The shrink waits for the
// night, since nothing is lost by a computer that gets its room back a day later, and it is the
// direction that costs: the filesystem moves what is stored, and past its first cut there is no
// way back. It runs in the backup's hour once tonight's backup is behind the node (backup.go), so
// what it moves is backed up first and the two do not share the disk, and it is over before the
// hour the updates begin in. A grow at noon is therefore never undone before the night.
//
// The household reads of it where it reads of everything the node did by itself: each resize is
// an event in the alert record, and a volume short of room that this computer cannot grow is a
// condition there, open until either changes.

const (
	// Under autoRoomHigh of room the volume grows by autoStep. Under autoRoomLow it grows by
	// autoStepDeep: a look that finds the room that far down is watching it go fast, or comes
	// late, and how deep it finds it is all it has to tell the two speeds apart.
	autoRoomHigh = 2 << 30
	autoRoomLow  = 1 << 30
	autoStep     = 2 << 30
	autoStepDeep = 4 << 30
	// autoValveMargin keeps the grow ahead of the files tier's valve, which deletes old versions
	// of the household's files once the tier's free space is under its target. On a volume large
	// enough for that target to pass autoRoomLow the two lines rise with it, this far apart.
	autoValveMargin = 1 << 30
	// autoHostReserve is what a grow nobody asked for leaves free on this computer. An amount and
	// not a share of the disk: what a computer needs for itself does not grow with its disk. A
	// grow asked for by hand goes further (hostDiskReserve), so the last of the disk is given
	// by a person.
	autoHostReserve = 10 << 30
	// A night's shrink is made once the room is autoShrinkOver past where a grow leaves it
	// (the upper line and one step), and gives back one part in autoShrinkShare of what is past
	// it, in whole GiB: most of it within a week, with nothing to remember from night to night.
	// The band between the two is what keeps a volume from being shrunk into its next grow.
	autoShrinkOver  = 4 << 30
	autoShrinkShare = 4
	// autoRoomAge is how old the tick's reading may be: three ticks, past which the ticks are
	// failing and what they last said is not acted on.
	autoRoomAge = 3 * filesTickEvery
	// autoRetry spaces the looks after one that could not read or could not grow.
	autoRetry = time.Minute
)

// volumeFreer is what a look needs of the guest (guestagent.Client).
type volumeFreer interface {
	VolumeFree(ctx context.Context) (int64, error)
	SupportsVolumeFree() bool
}

// autoResizer paces the node's own resizes. It holds nothing about the volume: only when the next
// look may be taken, after one that failed, and the night it last shrank on, as the other night
// jobs hold theirs, so an agent restarted inside the hour may shrink a second time and no worse.
type autoResizer struct {
	mu     sync.Mutex
	next   time.Time
	shrunk string // the local date of the last night's shrink
}

// night reports whether the shrink of the local date day is still to make.
func (a *autoResizer) night(day string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.shrunk != day
}

func (a *autoResizer) spent(day string) {
	a.mu.Lock()
	a.shrunk = day
	a.mu.Unlock()
}

// wait puts the next look off until `until`. Called from the act as well as the loop.
func (a *autoResizer) wait(until time.Time) {
	a.mu.Lock()
	a.next = until
	a.mu.Unlock()
}

func (a *autoResizer) waiting(now time.Time) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return now.Before(a.next)
}

// autoThresholds are the two lines of room for a files tier whose valve's target is target (0
// where no app has a files area).
func autoThresholds(target int64) (low, high int64) {
	low = max(autoRoomLow, target)
	return low, max(autoRoomHigh, low+autoValveMargin)
}

// autoResize is the loop's look at the data volume, every cycle on a lone node that serves: it
// grows a volume whose room has fallen under the line, and at night shrinks one with room to
// spare. It never waits on the guest for more than one short read, and what it starts runs as an
// act, off the loop.
func (cfg Config) autoResize(ctx context.Context, r guestReader, u *filesTickScheduler, b *backupScheduler, a *autoResizer, serving bool, now time.Time, n notify.Notifier, logf func(string, ...any)) {
	rz := cfg.resize
	// A replicated volume's size is every member's, and is not resized on one machine.
	if !serving || rz == nil || rz.path == "" || cfg.dataDisk() == "" || cfg.Resource.DiskfulPeers() >= 2 {
		return
	}
	if u.room == nil || now.Sub(u.roomAt) > autoRoomAge || a.waiting(now) || cfg.acts.inFlight() {
		return
	}
	if _, ok := rz.pending(); ok {
		return
	}
	f, ok := r.(volumeFreer)
	if !ok || !f.SupportsVolumeFree() {
		return
	}
	fctx, cancel := context.WithTimeout(ctx, dbCallTimeout)
	free, err := f.VolumeFree(fctx)
	cancel()
	if err != nil {
		a.wait(now.Add(autoRetry))
		logf("resize: the data volume's free space could not be read (%v); it is looked at again in %s", err, autoRetry)
		return
	}
	room := free - (*u.room.Free - u.room.Room)
	low, high := autoThresholds(u.room.Target)
	if room >= high {
		// Said at every look: the record keeps it only where the condition was open.
		fireAlert(ctx, n, logf, storageCanGrow(cfg.Node, "it has room again"))
		cfg.autoShrink(ctx, r, b, a, room, high+autoStep, now, n, logf)
		return
	}
	step := int64(autoStep)
	if room < low {
		step = autoStepDeep
	}
	cfg.autoGrow(ctx, r, a, room, step, now, n, logf)
}

// autoGrow grows the volume by step, or by what this computer can give of it in whole GiB, as the
// agent's own act.
func (cfg Config) autoGrow(ctx context.Context, r guestReader, a *autoResizer, room, step int64, now time.Time, n notify.Notifier, logf func(string, ...any)) {
	rz := cfg.resize
	g, ok := r.(volumeGrower)
	if !ok || !g.SupportsVolumeGrow() {
		return
	}
	from, err := rz.fileLen(cfg.dataDisk())
	if err != nil {
		a.wait(now.Add(autoRetry))
		logf("resize: the data volume's disk could not be read (%v); it is looked at again in %s", err, autoRetry)
		return
	}
	// A free space that cannot be read (0) gives nothing: nobody is here to be refused by the
	// fill, and a grow nobody asked for is made only on a reading that says there is room.
	dir := filepath.Dir(cfg.dataDisk())
	hostFree := rz.free(dir)
	fits := (hostFree - autoHostReserve) >> 30 << 30
	step = min(step, fits)
	if step < 1<<30 {
		a.wait(now.Add(autoRetry))
		fireAlert(ctx, n, logf, storageCannotGrow(cfg.Node, dir, room, hostFree))
		return
	}
	fireAlert(ctx, n, logf, storageCanGrow(cfg.Node, "this computer has room to grow it again"))
	rec := resizeRecord{Kind: "grow", From: from, To: from + step, Own: true}
	if err := rz.begin(rec); err != nil {
		a.wait(now.Add(autoRetry))
		logf("resize: recording a grow of the data volume: %v", err)
		return
	}
	started := cfg.acts.runInternal(api.DirectiveStorageResize, func() {
		logf("resize: the data volume has %s of room left; growing it from %s to %s", gb(max(room, 0)), gb(rec.From), gb(rec.To))
		detail, err := cfg.runResize(ctx, g, rec, logf)
		if err != nil {
			a.wait(time.Now().Add(autoRetry))
			logf("resize: %v", err)
			return
		}
		logf("resize: %s", detail)
		cfg.resizedByItself(ctx, rec, n, logf)
	})
	if !started {
		rz.end() // the slot was taken between the question and the claim: nothing was begun
	}
}

// autoShrink gives this computer back a part of the room the volume does not use, once a night,
// as the agent's own act. goal is the room a grow leaves: the shrink never takes the volume under
// it, nor under the size a volume is made at.
func (cfg Config) autoShrink(ctx context.Context, r guestReader, b *backupScheduler, a *autoResizer, room, goal int64, now time.Time, n notify.Notifier, logf func(string, ...any)) {
	if b == nil || room <= goal+autoShrinkOver {
		return
	}
	local := now.In(b.loc)
	day, mins := local.Format(time.DateOnly), local.Hour()*60+local.Minute()
	if mins < backupAt || mins >= backupAt+backupWindow || !b.over(day) || !a.night(day) {
		return
	}
	g, ok := r.(volumeShrinker)
	if !ok || !g.SupportsVolumeShrink() || !g.SupportsVolumeGrow() {
		return
	}
	rz := cfg.resize
	from, err := rz.fileLen(cfg.dataDisk())
	if err != nil {
		a.wait(now.Add(autoRetry))
		logf("resize: the data volume's disk could not be read (%v); it is looked at again in %s", err, autoRetry)
		return
	}
	made, err := parseSize(cfg.DataSize)
	if err != nil {
		a.spent(day)
		logf("resize: the data volume is not shrunk: the size a volume is made at cannot be told (%v)", err)
		return
	}
	step := ((room-goal)/autoShrinkShare + 1<<30 - 1) >> 30 << 30
	rec := resizeRecord{Kind: "shrink", From: from, To: max(from-step, made, shrinkFloor), Own: true}
	if rec.From-rec.To < 1<<30 {
		return
	}
	started := cfg.acts.runInternal(api.DirectiveStorageResize, func() {
		pctx, cancel := context.WithTimeout(ctx, time.Minute)
		_, err := shrinkPlan(pctx, g, rec)
		cancel()
		if err != nil {
			logf("resize: tonight's shrink of the data volume is not made: %v", err)
			return
		}
		if err := rz.begin(rec); err != nil {
			logf("resize: recording a shrink of the data volume: %v", err)
			return
		}
		logf("resize: the data volume has %s of room; shrinking it from %s to %s", gb(room), gb(rec.From), gb(rec.To))
		detail, err := cfg.runShrink(ctx, g, rec, logf)
		if err != nil {
			logf("resize: %v", err)
			return
		}
		logf("resize: %s", detail)
		cfg.resizedByItself(ctx, rec, n, logf)
	})
	if started {
		a.spent(day) // tonight's shrink is this one, whatever comes of it
	}
}

// storageResized is the record of a resize the node made by itself: what the volume was and is,
// and what the computer has left (0 when that could not be read, and is then not said).
// resizedByItself writes the event a finished resize ends in when the node began it by itself:
// a command's resize has its answer, and no event.
func (cfg Config) resizedByItself(ctx context.Context, rec resizeRecord, n notify.Notifier, logf func(string, ...any)) {
	if rec.Own {
		fireAlert(ctx, n, logf, storageResized(cfg.Node, rec, cfg.resize.free(filepath.Dir(cfg.dataDisk()))))
	}
}

func storageResized(node string, rec resizeRecord, hostFree int64) notify.Alert {
	title, why := "Briard: the storage for your apps grew", "was filling up, so Briard grew it"
	if rec.Kind == "shrink" {
		title, why = "Briard: the storage for your apps shrank", "had room it was not using, so Briard shrank it"
	}
	body := fmt.Sprintf("The storage for your apps on machine %s %s from %s to %s.", node, why, gb(rec.From), gb(rec.To))
	if hostFree > 0 {
		body += fmt.Sprintf(" This computer has %s free.", gb(hostFree))
	}
	return notify.Alert{Key: "storage-resized", Kind: notify.Event, Severity: notify.Info, Title: title, Body: body}
}

// storageCannotGrow is the condition of a volume short of room on a computer that cannot give it
// more: dir is where its disk is, hostFree what is free there (0 when that could not be read).
func storageCannotGrow(node, dir string, room, hostFree int64) notify.Alert {
	has := fmt.Sprintf("the free space on the disk holding it (%s) could not be read", dir)
	if hostFree > 0 {
		has = fmt.Sprintf("this computer has %s free on the disk holding it (%s)", gb(hostFree), dir)
	}
	return notify.Alert{
		Key:      "storage-cannot-grow",
		Kind:     notify.Open,
		Severity: notify.Warning,
		Title:    "Briard: the storage for your apps is running out and cannot grow",
		Body: fmt.Sprintf("The storage for your apps on machine %s has %s left, and %s. Briard grows the storage by itself "+
			"only while that leaves the computer %s. When the storage runs out, your apps will fail to save what they are given. "+
			"Free some space on that disk, or remove what you no longer need from your apps.",
			node, gb(max(room, 0)), has, gb(autoHostReserve)),
	}
}

// storageCanGrow closes that condition; why is what changed.
func storageCanGrow(node, why string) notify.Alert {
	return notify.Alert{
		Key:   "storage-cannot-grow",
		Kind:  notify.Resolved,
		Title: "Briard: the storage for your apps is no longer running out",
		Body:  fmt.Sprintf("The storage for your apps on machine %s: %s.", node, why),
	}
}
