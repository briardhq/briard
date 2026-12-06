package host

import (
	"context"
	"path/filepath"
	"sync"
	"time"

	"briard.io/shared/api"
)

// The data volume resized by the node itself: grown while it fills, by the same act
// `briard storage resize` runs (storageresize.go).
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
// look may be taken, after one that failed, and whether the last one found the computer unable to
// give more, so that is said once.
type autoResizer struct {
	mu      sync.Mutex
	next    time.Time
	blocked bool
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

// block records whether the computer could give the volume no more, and reports a change.
func (a *autoResizer) block(blocked bool) (changed bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	changed = a.blocked != blocked
	a.blocked = blocked
	return changed
}

// autoThresholds are the two lines of room for a files tier whose valve's target is target (0
// where no app has a files area).
func autoThresholds(target int64) (low, high int64) {
	low = max(autoRoomLow, target)
	return low, max(autoRoomHigh, low+autoValveMargin)
}

// autoResize is the loop's look at the data volume, every cycle on a lone node that serves: it
// grows a volume whose room has fallen under the line. It never waits on the guest for more than
// one short read, and what it starts runs as an act, off the loop.
func (cfg Config) autoResize(ctx context.Context, r guestReader, u *filesTickScheduler, a *autoResizer, serving bool, now time.Time, logf func(string, ...any)) {
	rz := cfg.resize
	// A replicated volume's size is every member's, and is not resized on one machine.
	if !serving || rz == nil || rz.path == "" || cfg.DataDisk == "" || cfg.Resource.DiskfulPeers() >= 2 {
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
	room := free - (u.room.Free - u.room.Room)
	low, high := autoThresholds(u.room.Target)
	if room >= high {
		if a.block(false) {
			logf("resize: the data volume has %s of room again", gb(room))
		}
		return
	}
	step := int64(autoStep)
	if room < low {
		step = autoStepDeep
	}
	cfg.autoGrow(ctx, r, a, room, step, now, logf)
}

// autoGrow grows the volume by step, or by what this computer can give of it in whole GiB, as the
// agent's own act.
func (cfg Config) autoGrow(ctx context.Context, r guestReader, a *autoResizer, room, step int64, now time.Time, logf func(string, ...any)) {
	rz := cfg.resize
	g, ok := r.(volumeGrower)
	if !ok || !g.SupportsVolumeGrow() {
		return
	}
	from, err := rz.fileLen(cfg.DataDisk)
	if err != nil {
		a.wait(now.Add(autoRetry))
		logf("resize: the data volume's disk could not be read (%v); it is looked at again in %s", err, autoRetry)
		return
	}
	// A free space that cannot be read (0) gives nothing: nobody is here to be refused by the
	// fill, and a grow nobody asked for is made only on a reading that says there is room.
	hostFree := rz.free(filepath.Dir(cfg.DataDisk))
	fits := (hostFree - autoHostReserve) >> 30 << 30
	step = min(step, fits)
	if step < 1<<30 {
		a.wait(now.Add(autoRetry))
		if a.block(true) {
			has := "this computer's free space could not be read"
			if hostFree > 0 {
				has = "this computer has " + gb(hostFree) + " free"
			}
			logf("resize: the data volume has %s of room left and is not grown: %s, and a grow nobody asked for leaves it %s",
				gb(max(room, 0)), has, gb(autoHostReserve))
		}
		return
	}
	a.block(false)
	rec := resizeRecord{Kind: "grow", From: from, To: from + step}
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
	})
	if !started {
		rz.end() // the slot was taken between the question and the claim: nothing was begun
	}
}
