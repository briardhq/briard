package host

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"briard.io/agent/guestagent"
	"briard.io/agent/guestfirmware"
	"briard.io/agent/platform"
	"briard.io/agent/reportcard"
	"briard.io/shared/api"
	"briard.io/shared/atomicfile"
	"briard.io/shared/notify"
)

// `briard storage resize`: the data volume grown, or shrunk, while the apps run.
//
// A grow first; the shrink is its mirror, further down (runShrink).
//
// Three phases, and only the first takes time. The fill extends the disk's thick file, which the
// guest does not see: instant where the host can reserve without writing, the zeros written where
// it cannot. Then QEMU is told the new size, and from there the guest takes every layer above the
// disk out to it (guestagent, volume.grow), which is seconds.
//
// Showing the guest the new size is the point of no return. Before it nothing but the file's
// length has changed, so a cancel stops the fill and cuts the file back; after it the resize
// finishes, and the way back is a resize the other way.
//
// What is begun is recorded on this machine before the first byte, as two sizes, and the record
// is removed when the filesystem holds the new one. It is what refuses a second resize across a
// restart, what the agent resumes from, and the size a cancel cuts back to. A resume gives the
// same steps again from the top: each reads what is there and does nothing when it is done.
//
// A launch opens the file at whatever length it has. A file filled to its new size is the new
// disk, and the resume carries on from there. A fill a restart cut short is cut back to the old
// size before the guest is launched over it (cutBackHalfGrownDisk), and starts again: the guest
// is given the size the disk had or the size it goes to, and none between.

// resizeRecordName is the record's file, in the agent's state directory.
const resizeRecordName = "resize.json"

// resizeChunk is how much of the file one write extends. Each is flushed, so a cancel or a
// shutdown waits for one at most, and a power cut leaves the file a whole number of them long.
const resizeChunk = 128 << 20

// resizeRetry spaces the resumes of a resize that could not finish: the guest was not up, or a
// step failed. Each resume reads the whole stack, so a failing one is not given every cycle.
const resizeRetry = time.Minute

// resizeProgress is how often a fill says how far it is: nothing where the host reserves at once,
// a line or two a minute where it writes the zeros.
const resizeProgress = 30 * time.Second

// errResizeCancelled is the cause a fill ends with when `briard storage resize cancel` ended it.
var errResizeCancelled = errors.New("cancelled")

// resizeRecord is a resize this node began and has not finished: the data disk's size before it
// and the size it goes to, in bytes.
type resizeRecord struct {
	Kind string `json:"kind"` // "grow" or "shrink"
	From int64  `json:"from"`
	To   int64  `json:"to"`
	// State is where a shrink stands, written before the step it names: "" while the filesystem
	// moves what is stored past its new end, shrinkCommitted from the first cut under it, and
	// shrinkCancelled once a cancel was accepted or the filesystem refused, from which the only
	// way on is back. A grow has no states to record: its file's length says them.
	State string `json:"state,omitempty"`
	// Own says the node began this resize by itself, with nobody asking: its end is an event in
	// the alert record, whoever carries it there.
	Own bool `json:"own,omitempty"`
}

const (
	shrinkCommitted = "committed"
	shrinkCancelled = "cancelled"
)

// what names the resize in a sentence.
func (rec resizeRecord) what() string {
	if rec.Kind == "shrink" {
		return "shrink"
	}
	return "grow"
}

var (
	errNoResize        = errors.New("no resize is in flight")
	errResizeCommitted = errors.New("the resize is past the point it can be cancelled")
)

// resizer holds the resize in flight. One per agent, made by Run and shared by every copy of the
// Config, since the act, the loop's cancel and a bring-up's cut-back all meet here.
type resizer struct {
	path string // the record's file; "" on a node with no state directory, which resizes nothing

	// file is held across every change to the data disk's length -- one chunk of a fill, a
	// cut-back -- so a launch never cuts a file a fill is extending.
	file sync.Mutex

	mu        sync.Mutex
	rec       *resizeRecord           // the record, nil when no resize is in flight
	running   bool                    // an act carries it now; false while it waits to be resumed
	stop      context.CancelCauseFunc // ends the fill in flight; nil when none is running
	cancelled bool                    // a cancel was accepted, and the act has yet to act on it
	committed bool                    // the guest has been shown the new size
	next      time.Time               // no resume before this
	ended     bool                    // a resize has ended since resized was last asked

	// What the resize does to the machine, here so a test can stand in for them.
	extend  func(path string, size int64) error         // platform.ExtendThick
	show    func(ctx context.Context, size int64) error // the guest shown the disk's new size
	free    func(dir string) int64                      // the host's free bytes; 0 when unreadable
	fileLen func(path string) (int64, error)            // the data disk file's length
	cut     func(path string, size int64) error         // the file cut back to size, durably
	logf    func(string, ...any)
}

// newResizer reads the record a previous run left, if any. A record that cannot be read is said
// and set aside: it names no sizes, so there is nothing to resume and nothing to cut back to.
func newResizer(stateDir string, logf func(string, ...any)) *resizer {
	r := &resizer{
		extend: platform.ExtendThick,
		free:   func(dir string) int64 { return int64(reportcard.DiskFreeMB(dir)) << 20 },
		fileLen: func(path string) (int64, error) {
			fi, err := os.Stat(path)
			if err != nil {
				return 0, err
			}
			return fi.Size(), nil
		},
		cut:  cutFile,
		logf: logf,
	}
	if stateDir == "" {
		return r
	}
	r.path = filepath.Join(stateDir, resizeRecordName)
	raw, err := os.ReadFile(r.path)
	if errors.Is(err, os.ErrNotExist) {
		return r
	}
	var rec resizeRecord
	if err == nil {
		err = json.Unmarshal(raw, &rec)
	}
	grow := rec.Kind == "grow" && rec.From > 0 && rec.To > rec.From && rec.State == ""
	shrink := rec.Kind == "shrink" && rec.To > 0 && rec.From > rec.To &&
		(rec.State == "" || rec.State == shrinkCommitted || rec.State == shrinkCancelled)
	if err == nil && !grow && !shrink {
		err = fmt.Errorf("it says %q from %d to %d, %q", rec.Kind, rec.From, rec.To, rec.State)
	}
	if err != nil {
		logf("resize: the record at %s cannot be used (%v); no resize is resumed from it", r.path, err)
		return r
	}
	r.rec, r.committed = &rec, rec.State == shrinkCommitted
	if rec.State == shrinkCancelled {
		logf("resize: a shrink of the data volume from %s to %s was cancelled and its filesystem not yet read at its full size; that is done once the VM serves", gb(rec.From), gb(rec.To))
		return r
	}
	logf("resize: a %s of the data volume from %s to %s was begun and not finished; it resumes once the VM serves", rec.what(), gb(rec.From), gb(rec.To))
	return r
}

// cutFile truncates the file at path to size and flushes it.
func cutFile(path string, size int64) error {
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := f.Truncate(size); err != nil {
		return err
	}
	return f.Sync()
}

// pending is the resize in flight, if there is one. nil-safe.
func (r *resizer) pending() (resizeRecord, bool) {
	if r == nil {
		return resizeRecord{}, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.rec == nil {
		return resizeRecord{}, false
	}
	return *r.rec, true
}

// write puts rec in the record's file, whole.
func (r *resizer) write(rec resizeRecord) error {
	raw, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	return atomicfile.Write(r.path, raw, 0o600, 0o700)
}

// begin records a resize before anything is changed.
func (r *resizer) begin(rec resizeRecord) error {
	if err := r.write(rec); err != nil {
		return err
	}
	r.mu.Lock()
	r.rec, r.running = &rec, true
	r.mu.Unlock()
	return nil
}

// resume claims a resize that waits, for the act about to carry it on. It reports false when
// there is none or one is being carried already.
func (r *resizer) resume() (resizeRecord, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.rec == nil || r.running {
		return resizeRecord{}, false
	}
	r.running = true
	return *r.rec, true
}

// end forgets the resize: it finished, or was cancelled and its file cut back. A record that
// outlives this through a power cut is one whose every step is already done, which the resume
// reads and ends again.
func (r *resizer) end() {
	if err := os.Remove(r.path); err != nil && !errors.Is(err, os.ErrNotExist) {
		r.logf("resize: removing %s: %v", r.path, err)
	} else if err := atomicfile.SyncDir(filepath.Dir(r.path)); err != nil {
		r.logf("resize: flushing %s: %v", filepath.Dir(r.path), err)
	}
	r.mu.Lock()
	r.rec, r.running, r.stop, r.cancelled, r.committed = nil, false, nil, false, false
	r.ended = true
	r.mu.Unlock()
}

// resized reports, once, that a resize has ended since it was last asked: the volume may have a
// new size, and what is set from its size (the files tier's caps) is due again. nil-safe.
func (r *resizer) resized() bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	ended := r.ended
	r.ended = false
	return ended
}

// filling marks a fill in flight and hands back the context it runs on, which a cancel ends: at
// once, when the cancel was accepted before the fill began.
func (r *resizer) filling(ctx context.Context) context.Context {
	fctx, stop := context.WithCancelCause(ctx)
	r.mu.Lock()
	r.stop = stop
	if r.cancelled {
		stop(errResizeCancelled)
	}
	r.mu.Unlock()
	return fctx
}

// commit is the point of no return, taken under the lock a cancel takes: it reports false when a
// cancel got there first, and from true on a cancel is refused.
func (r *resizer) commit() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cancelled {
		return false
	}
	r.committed = true
	return true
}

// commitShrink is a shrink's point of no return, recorded before the first cut and taken under
// the lock a cancel takes: false when a cancel got there first, and from true on a cancel is
// refused, across a restart too. An error is a record that could not be written, and no cut.
func (r *resizer) commitShrink() (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.rec == nil || r.cancelled || r.rec.State == shrinkCancelled {
		return false, nil
	}
	if r.rec.State != shrinkCommitted {
		rec := *r.rec
		rec.State = shrinkCommitted
		if err := r.write(rec); err != nil {
			return false, err
		}
		r.rec = &rec
	}
	r.committed = true
	return true, nil
}

// cancelShrink records that a shrink goes back and not on, which a restart then reads, and hands
// back what ends the filesystem's step in flight, if one is. It refuses a shrink that has begun
// to cut. A shrink that waits is made due at once, since going back is all that is left of it.
func (r *resizer) cancelShrink() (stop context.CancelCauseFunc, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	switch {
	case r.rec == nil:
		return nil, errNoResize
	case r.committed || r.rec.State == shrinkCommitted:
		return nil, errResizeCommitted
	}
	if r.rec.State != shrinkCancelled {
		rec := *r.rec
		rec.State = shrinkCancelled
		if err := r.write(rec); err != nil {
			return nil, err
		}
		r.rec = &rec
	}
	r.cancelled, r.next = true, time.Time{}
	return r.stop, nil
}

// idle marks the act over without ending the resize: it stopped short and resumes later.
func (r *resizer) idle() {
	r.mu.Lock()
	r.running, r.stop, r.cancelled, r.next = false, nil, false, time.Now().Add(resizeRetry)
	r.mu.Unlock()
}

// due reports whether a resize waits to be resumed and its retry time has come. nil-safe.
func (r *resizer) due(now time.Time) bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.rec != nil && !r.running && !now.Before(r.next)
}

// volumeGrower is what a resize needs of the guest (guestagent.Client).
type volumeGrower interface {
	VolumeGrow(ctx context.Context, size int64) (guestagent.VolumeGrown, error)
	SupportsVolumeGrow() bool
}

// volumeShrinker is what a shrink needs of it: the steps down, and the grow that puts a
// filesystem back when a shrink is cancelled.
type volumeShrinker interface {
	volumeGrower
	VolumeShrink(ctx context.Context, size int64, step string) (guestagent.VolumeShrunk, error)
	SupportsVolumeShrink() bool
}

// shrinkFloor is the smallest data volume a shrink leaves.
const shrinkFloor = 1 << 30

// resizeBudget bounds a grow of n bytes: the fill at the pace of a slow spinning disk
// (provisionBudget's ~10 MB/s), and the guest's steps with room to spare.
func resizeBudget(n int64) time.Duration {
	return 10*time.Minute + time.Duration(n/(10<<20))*time.Second
}

// parseResizeAmount reads the amount `briard storage resize` takes: a sign and a whole number of
// GiB, negative for a shrink. The sign is the direction, said by whoever asks, so a mistyped
// number cannot turn one into the other.
func parseResizeAmount(s string) (int64, error) {
	if s == "" {
		return 0, errors.New("say how much to add or take, with its sign: +16G, -4G")
	}
	switch s[0] {
	case '+':
		return parseSize(s[1:])
	case '-':
		n, err := parseSize(s[1:])
		return -n, err
	}
	return 0, fmt.Errorf("%q has no sign: say how much to add as +16G, or to take as -4G", s)
}

// applyStorageResize is the resize directive: an act, so nothing that restarts the guest or
// installs into it runs beside it.
func (cfg Config) applyStorageResize(ctx context.Context, d api.Directive, r guestReader, logf func(string, ...any)) api.DirectiveOutcome {
	failed := func(format string, a ...any) api.DirectiveOutcome {
		return api.DirectiveOutcome{ID: d.ID, State: api.OutcomeFailed, Detail: fmt.Sprintf(format, a...)}
	}
	var s api.StorageResize
	if err := json.Unmarshal([]byte(d.Payload), &s); err != nil {
		return failed("bad resize payload: %v", err)
	}
	amount, err := parseResizeAmount(s.Amount)
	if err != nil {
		return failed("%v", err)
	}
	rz := cfg.resize
	if rz == nil || rz.path == "" || cfg.dataDisk() == "" {
		return failed("this machine holds no data volume to resize")
	}
	// The replicated volume's size is every member's: grown on one machine, DRBD would keep the
	// size the smallest of them has, and this machine's disk would hold room nothing uses.
	if cfg.Resource.DiskfulPeers() >= 2 {
		return failed("this machine's data is replicated with another's, and their volume is not resized on one machine")
	}
	if rec, ok := rz.pending(); ok {
		return failed("a %s of the data volume from %s to %s is already in flight and finishes by itself; `briard storage resize cancel` ends it", rec.what(), gb(rec.From), gb(rec.To))
	}
	if amount < 0 {
		return cfg.applyStorageShrink(ctx, d, s, -amount, r, logf)
	}
	g, ok := r.(volumeGrower)
	if !ok || !g.SupportsVolumeGrow() {
		return failed("the VM this machine runs cannot grow its volume; `briard update -vm` brings one that can")
	}
	from, err := rz.fileLen(cfg.dataDisk())
	if err != nil {
		return failed("reading the data volume's size: %v", err)
	}
	rec := resizeRecord{Kind: "grow", From: from, To: from + amount}
	// The host's free space, less what it keeps for itself (hostDiskReserve). Unreadable (0), the
	// fill is what refuses a host that cannot back it, as it is for the state disk.
	free := rz.free(filepath.Dir(cfg.dataDisk()))
	room := "this computer's free space could not be read"
	if free > 0 {
		room = fmt.Sprintf("this computer has %s free and keeps %s for itself", gb(free), gb(hostDiskReserve))
		if free < amount+hostDiskReserve {
			return failed("%v: growing the data volume from %s to %s takes %s, and %s", errHostDiskFull, gb(rec.From), gb(rec.To), gb(amount), room)
		}
	}
	if !s.Confirm {
		return api.DirectiveOutcome{ID: d.ID, State: api.OutcomeDone,
			Detail: fmt.Sprintf("this would grow the data volume from %s to %s while your apps run, taking %s of this computer's disk (%s). Nothing was changed",
				gb(rec.From), gb(rec.To), gb(amount), room)}
	}
	if err := rz.begin(rec); err != nil {
		return failed("recording the resize: %v", err)
	}
	logf("resize: growing the data volume from %s to %s", gb(rec.From), gb(rec.To))
	detail, err := cfg.runResize(ctx, g, rec, logf)
	if err != nil {
		logf("resize: %v", err)
		return failed("%v", err)
	}
	logf("resize: %s", detail)
	return api.DirectiveOutcome{ID: d.ID, State: api.OutcomeDone, Detail: detail}
}

// runResize carries a recorded grow to its end, from wherever it stands: the fill, the guest
// shown the new size, the guest's layers, the record removed. An error that leaves the record
// in place is a resize that resumes; one that removed it put the disk back as it was.
func (cfg Config) runResize(ctx context.Context, g volumeGrower, rec resizeRecord, logf func(string, ...any)) (string, error) {
	rz := cfg.resize
	rctx, done := cfg.beat.budget(ctx, resizeBudget(rec.To-rec.From))
	defer done()
	cur, err := rz.fileLen(cfg.dataDisk())
	if err != nil {
		rz.idle()
		return "", fmt.Errorf("the data volume's disk could not be read (%v); the grow to %s resumes by itself", err, gb(rec.To))
	}
	// A file already at its new size may have been shown to the guest by the run that filled it:
	// that run is past the point of no return from its first step, and nothing below cuts the
	// file (a cancel reads the same length and refuses). Only a file short of its new size is
	// filled, and only that branch puts it back.
	if cur < rec.To {
		fctx := rz.filling(rctx)
		if err := cfg.fillDataDisk(fctx, rec, logf); err != nil {
			switch {
			case errors.Is(context.Cause(fctx), errResizeCancelled):
				return "", cfg.undoFill(rec, "cancelled")
			case fctx.Err() != nil:
				// The agent is stopping or the budget ran out: the record stays, and the grow resumes.
				rz.idle()
				return "", fmt.Errorf("the grow of the data volume to %s was interrupted (%v) and resumes by itself", gb(rec.To), context.Cause(fctx))
			}
			// The host could not back the file: nothing above it has changed, so it goes back.
			return "", cfg.undoFill(rec, err.Error())
		}
		if !rz.commit() {
			return "", cfg.undoFill(rec, "cancelled")
		}
	}

	show := rz.show
	if show == nil {
		show = platform.Adopt(cfg.guestSpec()).ResizeDataDisk
	}
	if err := show(rctx, rec.To); err != nil {
		rz.idle()
		return "", fmt.Errorf("the data volume's disk is grown to %s and the VM could not be shown it (%v); the grow resumes by itself", gb(rec.To), err)
	}
	grown, err := g.VolumeGrow(rctx, rec.To)
	if err != nil {
		rz.idle()
		return "", fmt.Errorf("the data volume's disk is grown to %s and the VM did not take all of it (%v); the grow resumes by itself", gb(rec.To), err)
	}
	// Read back as sizes: the disk the guest sees, and a filesystem that fills its volume. A
	// lone node mounts what it grows, so no filesystem there is a grow that has not finished.
	if grown.Disk < rec.To || grown.Filesystem <= 0 || grown.Data-grown.Filesystem >= 1<<20 {
		rz.idle()
		return "", fmt.Errorf("the data volume's disk is grown to %s and the VM reports a disk of %d bytes, a volume of %d and a filesystem of %d; the grow resumes by itself", gb(rec.To), grown.Disk, grown.Data, grown.Filesystem)
	}
	rz.end()
	return fmt.Sprintf("the data volume grew from %s to %s; your apps have %s to keep their data in", gb(rec.From), gb(rec.To), gb(grown.Filesystem)), nil
}

// fillDataDisk extends the data disk's file to the record's size, a chunk at a time, until it is
// there or ctx ends. Each chunk starts from the file's own length, so a fill resumed after a
// restart, or one whose file a launch cut back under it, carries on from what is there.
func (cfg Config) fillDataDisk(ctx context.Context, rec resizeRecord, logf func(string, ...any)) error {
	rz := cfg.resize
	said := time.Now()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		rz.file.Lock()
		cur, err := rz.fileLen(cfg.dataDisk())
		if err == nil && cur < rec.From {
			err = fmt.Errorf("the data volume's disk is %d bytes, less than the %d it had when the grow began", cur, rec.From)
		}
		if err != nil || cur >= rec.To {
			rz.file.Unlock()
			return err
		}
		next := min(cur+resizeChunk, rec.To)
		err = rz.extend(cfg.dataDisk(), next)
		rz.file.Unlock()
		if err != nil {
			return fmt.Errorf("%w: %v", errHostDiskFull, err)
		}
		if time.Since(said) >= resizeProgress {
			logf("resize: the data volume's disk is %s of %s", gb(next), gb(rec.To))
			said = time.Now()
		}
	}
}

// undoFill puts the disk back as it was before a grow whose fill did not finish, and forgets the
// grow. Only ever before the guest was shown a new size, which is what makes cutting the file
// safe: nothing has read or written past the old end.
func (cfg Config) undoFill(rec resizeRecord, why string) error {
	rz := cfg.resize
	rz.file.Lock()
	cur, err := rz.fileLen(cfg.dataDisk())
	if err == nil && cur > rec.From {
		err = rz.cut(cfg.dataDisk(), rec.From)
	}
	rz.file.Unlock()
	if err != nil {
		// The record stays: the next start cuts the file back before it launches the guest, and
		// the grow would then resume. Said plainly, since a cancel that asked for neither got both.
		rz.idle()
		return fmt.Errorf("the grow of the data volume stopped (%s) and its disk could not be put back to %s (%v); it resumes by itself, and `briard storage resize cancel` ends it", why, gb(rec.From), err)
	}
	rz.end()
	return fmt.Errorf("the data volume was not grown (%s); it is %s, as it was", why, gb(rec.From))
}

// applyStorageResizeCancel is the cancel directive, on the loop: the act it ends holds the act
// slot, so it cannot wait its turn behind it. To an act it only says stop; the act puts the disk
// back and answers whoever asked for the resize.
func (cfg Config) applyStorageResizeCancel(d api.Directive, logf func(string, ...any)) api.DirectiveOutcome {
	failed := func(format string, a ...any) api.DirectiveOutcome {
		return api.DirectiveOutcome{ID: d.ID, State: api.OutcomeFailed, Detail: fmt.Sprintf(format, a...)}
	}
	none := func() api.DirectiveOutcome { return failed("no resize of the data volume is in flight") }
	tooLate := func(rec resizeRecord, why string) api.DirectiveOutcome {
		return failed("the grow of the data volume to %s is past the point it can be cancelled: %s", gb(rec.To), why)
	}
	stopped := func(rec resizeRecord) api.DirectiveOutcome {
		logf("resize: cancel asked on the admin socket")
		return api.DirectiveOutcome{ID: d.ID, State: api.OutcomeDone,
			Detail: fmt.Sprintf("the grow of the data volume is cancelled; its disk goes back to %s", gb(rec.From))}
	}
	rz := cfg.resize
	rec, ok := rz.pending()
	if !ok {
		return none()
	}
	if rec.Kind == "shrink" {
		return cfg.cancelStorageShrink(d, rec, logf)
	}
	// A fill in flight is told to stop, without waiting for the chunk it is writing.
	rz.mu.Lock()
	committed, stop := rz.committed, rz.stop
	if !committed && stop != nil {
		rz.cancelled = true
	}
	rz.mu.Unlock()
	switch {
	case committed:
		return tooLate(rec, "the VM has the new size and is taking it, which is seconds")
	case stop != nil:
		stop(errResizeCancelled)
		return stopped(rec)
	}
	// No fill is in flight: the resize waits to be resumed, or its act is at its first step.
	// Which side of the point of no return it stands on is read off the file, since the guest
	// is shown the new size only once the file has it. Held under the file's lock, so no fill
	// moves the answer while it is acted on.
	rz.file.Lock()
	defer rz.file.Unlock()
	cur, err := rz.fileLen(cfg.dataDisk())
	if err != nil {
		return failed("the grow of the data volume could not be cancelled: reading its disk: %v", err)
	}
	if cur >= rec.To {
		return tooLate(rec, "its disk is grown, and the VM takes it as soon as it serves")
	}
	rz.mu.Lock()
	switch {
	case rz.rec == nil:
		rz.mu.Unlock()
		return none()
	case rz.committed:
		rz.mu.Unlock()
		return tooLate(rec, "the VM has the new size and is taking it, which is seconds")
	case rz.running:
		// An act carries it and has not begun to fill, or began while this waited for the lock:
		// its fill ends as it starts, and the act puts the disk back.
		rz.cancelled = true
		if rz.stop != nil {
			rz.stop(errResizeCancelled)
		}
		rz.mu.Unlock()
		return stopped(rec)
	}
	rz.mu.Unlock()
	// It waits to be resumed, and only this loop starts a resume: the disk is put back here.
	if cur > rec.From {
		if err := rz.cut(cfg.dataDisk(), rec.From); err != nil {
			return failed("the grow of the data volume could not be cancelled: cutting its disk back: %v", err)
		}
	}
	logf("resize: cancelled on the admin socket while it waited to resume; the disk is %s again", gb(rec.From))
	rz.end()
	return api.DirectiveOutcome{ID: d.ID, State: api.OutcomeDone,
		Detail: fmt.Sprintf("the grow of the data volume is cancelled; its disk is %s, as it was", gb(rec.From))}
}

// resumeResize carries on a resize a restart interrupted, as the agent's own act, once the node
// serves: the guest's last step needs the volume mounted. It reports whether it started one.
// One the node began by itself ends in the event it would have ended in uninterrupted.
func (cfg Config) resumeResize(ctx context.Context, r guestReader, n notify.Notifier, logf func(string, ...any)) bool {
	rz := cfg.resize
	if cfg.acts.inFlight() {
		return false
	}
	rec, ok := rz.resume()
	if !ok {
		return false
	}
	if rec.Kind == "shrink" {
		return cfg.resumeShrink(ctx, rec, r, n, logf)
	}
	g, ok := r.(volumeGrower)
	if !ok || !g.SupportsVolumeGrow() {
		rz.idle()
		logf("resize: the grow of the data volume to %s waits: the VM this machine runs cannot grow its volume", gb(rec.To))
		return false
	}
	started := cfg.acts.runInternal(api.DirectiveStorageResize, func() {
		logf("resize: resuming the grow of the data volume from %s to %s", gb(rec.From), gb(rec.To))
		detail, err := cfg.runResize(ctx, g, rec, logf)
		if err != nil {
			logf("resize: %v", err)
			return
		}
		logf("resize: %s", detail)
		cfg.resizedByItself(ctx, rec, n, logf)
	})
	if !started {
		rz.idle() // the slot was taken between the question and the claim: it waits again
	}
	return started
}

// cutBackHalfGrownDisk is a launch's question about the data disk: is its file part-way through
// a grow? Then it is cut back to the size it had, so the guest about to be launched sees the
// disk it has always seen, and the grow starts again from there. It hands back what the caller
// calls once the guest is launched: a fill in flight waits until then, so the file the guest
// opens is the one this left.
//
// The cut is gated on three things read here, each of which must be so: a record, the file's
// length, and that length strictly between the record's two sizes. Nothing lives past the old
// end of such a file: the layers above the disk are taken out to a new size only by the guest
// being asked to, and it is asked only once the file is filled to the end. A length that cannot
// be read cuts nothing.
func (cfg Config) cutBackHalfGrownDisk(logf func(string, ...any)) (launched func()) {
	rz := cfg.resize
	rec, ok := rz.pending()
	// A shrink's file is cut by QEMU in one step, once every layer above it has been taken under
	// the cut: it is never part-way, and never this function's to cut.
	if !ok || rec.Kind != "grow" || cfg.dataDisk() == "" {
		return func() {}
	}
	rz.file.Lock()
	cur, err := rz.fileLen(cfg.dataDisk())
	switch {
	case err != nil:
		logf("resize: the data volume's disk could not be read before the launch (%v); it is launched as it is", err)
	case cur <= rec.From || cur >= rec.To:
	default:
		if err := rz.cut(cfg.dataDisk(), rec.From); err != nil {
			logf("resize: the data volume's disk is %s, part-way to %s, and could not be cut back to %s (%v); the VM is launched over it as it is", gb(cur), gb(rec.To), gb(rec.From), err)
		} else {
			logf("resize: the data volume's disk was %s, part-way from %s to %s; cut back before the launch, and the grow starts again", gb(cur), gb(rec.From), gb(rec.To))
		}
	}
	return rz.file.Unlock
}

// The shrink. `briard storage resize -<n>G`: the grow's phases in the other order, and the slow
// one is the guest's.
//
// The filesystem goes first, moving what is stored past its new end to room before it, which
// takes as long as there is to move. Then, in seconds, the guest cuts each layer under it down
// to what a disk of the new size holds (guestagent, volume.shrink), and last QEMU is told the
// new size and cuts the file, which is where this machine gets its room back.
//
// The first cut is the point of no return, and it is recorded before it is made. Before it a
// cancel ends the filesystem's move (the guest kills it, which leaves the filesystem its size)
// and nothing is changed; a cancel accepted is recorded too, so a restart goes back and not on.
// Going back is one grow of the filesystem into the volume it never left, which is nothing to
// do in every case but a move that had just finished. After the first cut the shrink finishes.
//
// Every cut is the guest's but the last, and the last is made only on the guest's own read of
// how much of the disk its layers occupy.

// applyStorageShrink is the resize directive for an amount to take: amount is positive here.
func (cfg Config) applyStorageShrink(ctx context.Context, d api.Directive, s api.StorageResize, amount int64, r guestReader, logf func(string, ...any)) api.DirectiveOutcome {
	failed := func(format string, a ...any) api.DirectiveOutcome {
		return api.DirectiveOutcome{ID: d.ID, State: api.OutcomeFailed, Detail: fmt.Sprintf(format, a...)}
	}
	rz := cfg.resize
	g, ok := r.(volumeShrinker)
	if !ok || !g.SupportsVolumeShrink() || !g.SupportsVolumeGrow() {
		return failed("the VM this machine runs cannot shrink its volume; `briard update -vm` brings one that can")
	}
	from, err := rz.fileLen(cfg.dataDisk())
	if err != nil {
		return failed("reading the data volume's size: %v", err)
	}
	rec := resizeRecord{Kind: "shrink", From: from, To: from - amount}
	if rec.To < shrinkFloor {
		return failed("the data volume is %s, and it is not shrunk under %s", gb(from), gb(shrinkFloor))
	}
	plan, err := shrinkPlan(ctx, g, rec)
	if err != nil {
		return failed("%v", err)
	}
	if !s.Confirm {
		return api.DirectiveOutcome{ID: d.ID, State: api.OutcomeDone,
			Detail: fmt.Sprintf("this would shrink the data volume from %s to %s while your apps run, giving %s back to this computer (the volume has %s free). "+
				"What is stored in the part that goes is moved first, which can take a while, and until it ends nothing else is installed or updated. Nothing was changed",
				gb(rec.From), gb(rec.To), gb(amount), gb(plan.Free))}
	}
	if err := rz.begin(rec); err != nil {
		return failed("recording the resize: %v", err)
	}
	logf("resize: shrinking the data volume from %s to %s", gb(rec.From), gb(rec.To))
	detail, err := cfg.runShrink(ctx, g, rec, logf)
	if err != nil {
		logf("resize: %v", err)
		return failed("%v", err)
	}
	logf("resize: %s", detail)
	return api.DirectiveOutcome{ID: d.ID, State: api.OutcomeDone, Detail: detail}
}

// shrinkPlan asks the guest what a shrink would leave, and refuses one whose volume cannot be
// told or would be left too full, whoever asked for it.
func shrinkPlan(ctx context.Context, g volumeShrinker, rec resizeRecord) (guestagent.VolumeShrunk, error) {
	plan, err := g.VolumeShrink(ctx, rec.To, guestagent.VolumeShrinkPlan)
	if err != nil {
		return plan, fmt.Errorf("the VM could not say what its volume holds: %v", err)
	}
	if plan.Disk != rec.From {
		return plan, fmt.Errorf("the VM sees a data disk of %d bytes and its file is %d: not shrinking a volume whose size cannot be told", plan.Disk, rec.From)
	}
	// Twice what goes must be free, so as much again is still free once it has gone: a volume is
	// not shrunk into being full. The filesystem refuses by itself what does not fit at all.
	goes := plan.Filesystem - plan.Target
	if plan.Free < 2*goes {
		return plan, fmt.Errorf("not enough free space in the data volume: shrinking it from %s to %s takes %s of it, which needs %s free, and it has %s free",
			gb(rec.From), gb(rec.To), gb(goes), gb(2*goes), gb(plan.Free))
	}
	return plan, nil
}

// runShrink carries a recorded shrink to its end from wherever it stands. An error that leaves
// the record in place is a shrink that resumes, on or back as the record says; one that removed
// it left the volume as it was.
func (cfg Config) runShrink(ctx context.Context, g volumeShrinker, rec resizeRecord, logf func(string, ...any)) (string, error) {
	rz := cfg.resize
	rctx, done := cfg.beat.budget(ctx, resizeBudget(rec.From-rec.To))
	defer done()
	if rec.State == shrinkCancelled {
		return "", cfg.undoShrink(rctx, g, rec, "cancelled")
	}
	if rec.State != shrinkCommitted {
		fctx := rz.filling(rctx)
		_, err := g.VolumeShrink(fctx, rec.To, guestagent.VolumeShrinkFilesystem)
		switch {
		case err == nil:
		case errors.Is(context.Cause(fctx), errResizeCancelled):
			return "", cfg.undoShrink(rctx, g, rec, "cancelled")
		case fctx.Err() != nil || errors.Is(err, guestfirmware.ErrChannelDown):
			// The agent is stopping, the budget ran out or the VM went away: what was moved stays
			// moved, the record stays, and the shrink resumes with less to do.
			rz.idle()
			return "", fmt.Errorf("the shrink of the data volume to %s was interrupted (%v) and resumes by itself", gb(rec.To), err)
		default:
			// The guest's own refusal: the filesystem does not go down to this size. Nothing under
			// it was cut, so the shrink goes back.
			return "", cfg.undoShrink(rctx, g, rec, err.Error())
		}
		ok, err := rz.commitShrink()
		if err != nil {
			rz.idle()
			return "", fmt.Errorf("the shrink of the data volume to %s could not be recorded past its filesystem (%v); it resumes by itself", gb(rec.To), err)
		}
		if !ok {
			return "", cfg.undoShrink(rctx, g, rec, "cancelled")
		}
	}

	stops := func(format string, a ...any) (string, error) {
		rz.idle()
		return "", fmt.Errorf("the data volume's filesystem is shrunk for a disk of %s and %s; the shrink resumes by itself", gb(rec.To), fmt.Sprintf(format, a...))
	}
	cutTo, err := g.VolumeShrink(rctx, rec.To, guestagent.VolumeShrinkBacking)
	if err != nil {
		return stops("the VM did not cut every layer under it (%v)", err)
	}
	// The disk is cut on the guest's read of how much of it the layers occupy, and on nothing
	// less: an answer that names no size, or one past the cut, cuts nothing.
	if cutTo.Needs <= 0 || cutTo.Needs > rec.To {
		return stops("the VM reports that its layers occupy %d bytes of the disk, which is not within the %d it is cut to", cutTo.Needs, rec.To)
	}
	show := rz.show
	if show == nil {
		show = platform.Adopt(cfg.guestSpec()).ResizeDataDisk
	}
	if err := show(rctx, rec.To); err != nil {
		return stops("the disk could not be cut (%v)", err)
	}
	if cur, err := rz.fileLen(cfg.dataDisk()); err != nil || cur != rec.To {
		return stops("the disk's file is %d bytes after the cut (%v)", cur, err)
	}
	seen, err := g.VolumeShrink(rctx, rec.To, guestagent.VolumeShrinkCut)
	if err != nil {
		return stops("the VM did not confirm the disk it now sees (%v)", err)
	}
	if seen.Disk != rec.To || seen.Filesystem <= 0 || seen.Filesystem > seen.Data || seen.Data-seen.Filesystem >= 1<<20 {
		return stops("the VM reports a disk of %d bytes, a volume of %d and a filesystem of %d", seen.Disk, seen.Data, seen.Filesystem)
	}
	rz.end()
	return fmt.Sprintf("the data volume shrank from %s to %s; your apps have %s to keep their data in, and this computer has %s back",
		gb(rec.From), gb(rec.To), gb(seen.Filesystem), gb(rec.From-rec.To)), nil
}

// undoShrink takes a shrink back: only ever before the first cut, so all there can be to undo is
// a filesystem smaller than the volume it is on, and growing it into that volume is the guest's
// grow at the size the disk still has. Recorded first, so a restart goes back too.
func (cfg Config) undoShrink(ctx context.Context, g volumeShrinker, rec resizeRecord, why string) error {
	rz := cfg.resize
	stays := func(err error) error {
		rz.idle()
		return fmt.Errorf("the data volume was not shrunk (%s), and its filesystem could not be read at its full size again (%v); that is tried again by itself", why, err)
	}
	if _, err := rz.cancelShrink(); err != nil {
		return stays(err)
	}
	back, err := g.VolumeGrow(ctx, rec.From)
	if err != nil {
		return stays(err)
	}
	if back.Disk != rec.From || back.Filesystem <= 0 || back.Data-back.Filesystem >= 1<<20 {
		return stays(fmt.Errorf("the VM reports a disk of %d bytes, a volume of %d and a filesystem of %d", back.Disk, back.Data, back.Filesystem))
	}
	rz.end()
	return fmt.Errorf("the data volume was not shrunk (%s); it is %s, as it was", why, gb(rec.From))
}

// cancelStorageShrink is the cancel directive for a shrink, on the loop. It records the cancel
// and ends the filesystem's move if one is in flight; the act, running or resumed, takes the
// shrink back and answers whoever asked for it.
func (cfg Config) cancelStorageShrink(d api.Directive, rec resizeRecord, logf func(string, ...any)) api.DirectiveOutcome {
	failed := func(format string, a ...any) api.DirectiveOutcome {
		return api.DirectiveOutcome{ID: d.ID, State: api.OutcomeFailed, Detail: fmt.Sprintf(format, a...)}
	}
	stop, err := cfg.resize.cancelShrink()
	switch {
	case errors.Is(err, errNoResize):
		return failed("no resize of the data volume is in flight")
	case errors.Is(err, errResizeCommitted):
		return failed("the shrink of the data volume to %s is past the point it can be cancelled: what was stored past its new end is moved, and the rest is seconds", gb(rec.To))
	case err != nil:
		return failed("the shrink of the data volume could not be cancelled: recording it: %v", err)
	}
	logf("resize: cancel asked on the admin socket")
	if stop != nil {
		stop(errResizeCancelled)
	}
	return api.DirectiveOutcome{ID: d.ID, State: api.OutcomeDone,
		Detail: fmt.Sprintf("the shrink of the data volume is cancelled; the volume stays %s", gb(rec.From))}
}

// resumeShrink is resumeResize for a shrink the caller has claimed.
func (cfg Config) resumeShrink(ctx context.Context, rec resizeRecord, r guestReader, n notify.Notifier, logf func(string, ...any)) bool {
	rz := cfg.resize
	g, ok := r.(volumeShrinker)
	if !ok || !g.SupportsVolumeShrink() || !g.SupportsVolumeGrow() {
		rz.idle()
		logf("resize: the shrink of the data volume to %s waits: the VM this machine runs cannot shrink its volume", gb(rec.To))
		return false
	}
	started := cfg.acts.runInternal(api.DirectiveStorageResize, func() {
		if rec.State == shrinkCancelled {
			logf("resize: taking back the cancelled shrink of the data volume from %s to %s", gb(rec.From), gb(rec.To))
		} else {
			logf("resize: resuming the shrink of the data volume from %s to %s", gb(rec.From), gb(rec.To))
		}
		detail, err := cfg.runShrink(ctx, g, rec, logf)
		if err != nil {
			logf("resize: %v", err)
			return
		}
		logf("resize: %s", detail)
		cfg.resizedByItself(ctx, rec, n, logf)
	})
	if !started {
		rz.idle() // the slot was taken between the question and the claim: it waits again
	}
	return started
}
