package host

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"briard.io/agent/platform"
	"briard.io/agent/reportcard"
	"briard.io/shared/api"
	"briard.io/shared/atomicfile"
)

// `briard storage move <folder>`: this node's disks moved to another folder on this machine,
// while the apps run.
//
// The guest takes no part. QEMU copies the disk the guest is attached to into the new file
// (platform.MirrorDisk) and, asked to, switches the drive onto it; the guest sees nothing change.
// Each disk is its own move and its own config.env key, the data disk first and then the state
// disk, so two disks in two folders is a state a node can be in, and the next move resolves it:
// to either disk's folder moves the other, to a new folder moves both.
//
// The copy is write-blocking: once it has caught up, every write the guest makes lands in both
// files before the guest is told it is done, so it stays caught up under any load. The switch is
// then a pause of a moment, in this order:
//
//  1. the VM paused: its disks drained, and every file it has open flushed, the copy included;
//  2. the copy read back as caught up, every byte of it (Done == Total);
//  3. for the data disk, its LUKS header backup copied beside the new file;
//  4. config.env's key rewritten to the new file, one rename: from here a start opens the copy;
//  5. QEMU asked to switch the drive, and the drive read back as the new file;
//  6. the VM run on.
//
// Paused, nothing is written, and the two files are the same bytes from step 1 until step 6, so
// whichever file config.env names is whole at every moment: a power cut anywhere starts the node
// on a whole disk. That also gives the one way out of step 5 when QEMU does not say it switched:
// QEMU is ended, and the host launches it again on the file config.env names, which is whole.
// The old file is deleted once config.env is read back naming the new one.
//
// A cancel is honoured while the copy runs, the one part that takes time; from the pause on, the
// move finishes in a moment. A move is not resumed after a restart: its copy dies with QEMU. What
// it began is recorded before anything is made (moveRecord), so a restart that interrupts it
// knows what to delete -- the copy, or the old file -- by what config.env names (tidyMove).

// moveRecordName is the record's file, in the agent's state directory.
const moveRecordName = "move.json"

// movePoll is how often a move reads its copy, and moveProgress how often it says how far it is.
var movePoll = 500 * time.Millisecond

const moveProgress = 30 * time.Second

// moveFolderName is the folder a move makes inside one the household named that holds things of
// its own (a drive's root, their Documents), so what it closes to everyone but the machine's
// administrators is a folder of briard's alone.
const moveFolderName = "Briard"

// moveRecord is a disk's move this node began and has not finished: which disk, where it was,
// where it goes.
type moveRecord struct {
	Disk string `json:"disk"` // "data" or "state"
	From string `json:"from"`
	To   string `json:"to"`
}

var errMoveCancelled = errors.New("cancelled")

// moveDisk is one of the node's disks, as a move needs it.
type moveDisk struct {
	name, drive, key, path string
}

// moveVM is what a move needs of the running VM (platform.Guest).
type moveVM interface {
	Running(ctx context.Context) (bool, error)
	MirrorDisk(ctx context.Context, drive, target string) error
	Mirror(ctx context.Context, drive string) (platform.DiskMirror, error)
	CompleteMirror(ctx context.Context, drive string) error
	CancelMirror(ctx context.Context, drive string) error
	DiskFile(ctx context.Context, drive string) (string, error)
	Pause(ctx context.Context) error
	Resume(ctx context.Context) error
	Quit(ctx context.Context) error
}

// mover holds the move in flight, and the record a restart left. One per agent, made by Run and
// shared by every copy of the Config, as the resizer is.
type mover struct {
	path string // the record's file; "" on a node with no state directory, which moves nothing

	mu        sync.Mutex
	rec       *moveRecord        // the record, nil when no move is in flight or left to tidy
	running   bool               // a move's act carries it now
	stop      context.CancelFunc // ends the copy in flight; nil when none is running
	cancelled bool               // a cancel was accepted
	switching bool               // past the point a cancel is honoured
	next      time.Time          // no tidy before this

	// What the move does to the machine, here so a test can stand in for them.
	vm     moveVM                                                // nil: the VM this agent runs
	free   func(dir string) int64                                // the free bytes of the drive dir is on; 0 when unreadable
	remote func(dir string) bool                                 // platform.RemoteFS
	alloc  func(ctx context.Context, path string, n int64) error // platform.AllocateForCopy
	closed func(ctx context.Context, dir string) error
	logf   func(string, ...any)
}

// newMover reads the record a previous run left, if any.
func newMover(stateDir string, logf func(string, ...any)) *mover {
	m := &mover{
		free:   func(dir string) int64 { return int64(reportcard.DiskFreeMB(dir)) << 20 },
		remote: platform.RemoteFS,
		alloc:  platform.AllocateForCopy,
		closed: restrictDiskFolder,
		logf:   logf,
	}
	if stateDir == "" {
		return m
	}
	m.path = filepath.Join(stateDir, moveRecordName)
	raw, err := os.ReadFile(m.path)
	if errors.Is(err, os.ErrNotExist) {
		return m
	}
	var rec moveRecord
	if err == nil {
		err = json.Unmarshal(raw, &rec)
	}
	if err == nil && (rec.Disk != "data" && rec.Disk != "state" || !filepath.IsAbs(rec.From) || !filepath.IsAbs(rec.To)) {
		err = fmt.Errorf("it says %+v", rec)
	}
	if err != nil {
		logf("move: the record at %s cannot be used (%v); nothing is tidied from it", m.path, err)
		return m
	}
	m.rec = &rec
	logf("move: a move of the %s disk from %s to %s was begun and not finished; what it left is tidied once the VM runs", rec.Disk, rec.From, rec.To)
	return m
}

// begin records a disk's move before anything is made, and hands back the context its copy runs
// on, which a cancel ends.
func (m *mover) begin(ctx context.Context, rec moveRecord) (context.Context, error) {
	raw, err := json.Marshal(rec)
	if err != nil {
		return nil, err
	}
	if err := atomicfile.Write(m.path, raw, 0o600, 0o700); err != nil {
		return nil, err
	}
	cctx, stop := context.WithCancel(ctx)
	m.mu.Lock()
	m.rec, m.running, m.stop, m.switching = &rec, true, stop, false
	if m.cancelled {
		stop()
	}
	m.mu.Unlock()
	return cctx, nil
}

// end forgets the disk's move: it finished, or what it left is gone.
func (m *mover) end() {
	if err := os.Remove(m.path); err != nil && !errors.Is(err, os.ErrNotExist) {
		m.logf("move: removing %s: %v", m.path, err)
	} else if err := atomicfile.SyncDir(filepath.Dir(m.path)); err != nil {
		m.logf("move: flushing %s: %v", filepath.Dir(m.path), err)
	}
	m.mu.Lock()
	if m.stop != nil {
		m.stop()
	}
	m.rec, m.stop, m.switching = nil, nil, false
	m.mu.Unlock()
}

// leave marks the act over with the record kept: what is left of it is tidied later (tidyMove).
func (m *mover) leave() {
	m.mu.Lock()
	if m.stop != nil {
		m.stop()
	}
	m.running, m.stop, m.cancelled, m.next = false, nil, false, time.Now().Add(resizeRetry)
	m.mu.Unlock()
}

// switchNow is the point past which a cancel is refused, taken under the lock a cancel takes:
// false when a cancel got there first.
func (m *mover) switchNow() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.cancelled {
		return false
	}
	m.switching = true
	return true
}

// pending is the move in flight or left to tidy, if any. nil-safe.
func (m *mover) pending() (moveRecord, bool) {
	if m == nil {
		return moveRecord{}, false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.rec == nil {
		return moveRecord{}, false
	}
	return *m.rec, true
}

// due reports whether a record waits to be tidied and its time has come. nil-safe.
func (m *mover) due(now time.Time) bool {
	if m == nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.rec != nil && !m.running && !now.Before(m.next)
}

// moveVM is the VM a move drives: the stand-in a test set, else this node's.
func (cfg Config) moveVM() moveVM {
	if cfg.move != nil && cfg.move.vm != nil {
		return cfg.move.vm
	}
	return platform.Adopt(cfg.guestSpec())
}

// nodeDisks is this node's disks as a move takes them, in the order it moves them.
func (cfg Config) nodeDisks() []moveDisk {
	var ds []moveDisk
	if p := cfg.dataDisk(); p != "" {
		ds = append(ds, moveDisk{name: "data", drive: platform.DataDriveID, key: "DATA_DISK", path: p})
	}
	if p := cfg.stateDisk(); p != "" {
		ds = append(ds, moveDisk{name: "state", drive: platform.StateDriveID, key: "STATE_DISK", path: p})
	}
	return ds
}

// sameDir reports whether a and b are one folder: the same file where both can be read, else the
// same path, case aside on Windows.
func sameDir(a, b string) bool {
	if fa, err := os.Stat(a); err == nil {
		if fb, err := os.Stat(b); err == nil {
			return os.SameFile(fa, fb)
		}
	}
	a, b = filepath.Clean(a), filepath.Clean(b)
	if runtime.GOOS == "windows" {
		return strings.EqualFold(a, b)
	}
	return a == b
}

// moveFolder is where a move to folder puts the disks. The folder itself when it is the state
// directory, does not exist, is empty, or already holds one of this node's disks; else a Briard
// folder inside it, which must be one of those itself. A folder holding things of the
// household's own is never the one a move restricts to the machine's administrators.
func (cfg Config) moveFolder(folder string) (string, error) {
	if !filepath.IsAbs(folder) {
		return "", fmt.Errorf("%q is not a full path", folder)
	}
	folder = filepath.Clean(folder)
	ours := func(dir string) (bool, error) {
		if sameDir(dir, cfg.stateDir()) {
			return true, nil
		}
		for _, d := range cfg.nodeDisks() {
			if sameDir(dir, filepath.Dir(d.path)) {
				return true, nil
			}
		}
		ents, err := os.ReadDir(dir)
		if errors.Is(err, os.ErrNotExist) {
			return true, nil
		}
		if err != nil {
			return false, err
		}
		return len(ents) == 0, nil
	}
	if ok, err := ours(folder); err != nil || ok {
		return folder, err
	}
	inner := filepath.Join(folder, moveFolderName)
	ok, err := ours(inner)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", fmt.Errorf("%s holds files of its own, and so does %s in it: name an empty folder, or one that does not exist yet", folder, inner)
	}
	return inner, nil
}

// existing is dir, or the nearest folder above it that exists: where a folder not yet made will be.
func existing(dir string) string {
	for {
		if _, err := os.Stat(dir); err == nil {
			return dir
		}
		up := filepath.Dir(dir)
		if up == dir {
			return dir
		}
		dir = up
	}
}

// readConfigKey is key's value in the config.env at path, read now: what a destructive step is
// gated on. An error is a file that could not be read, which answers nothing.
func readConfigKey(path, key string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	v := ""
	for _, line := range strings.Split(string(b), "\n") {
		if k, val, ok := strings.Cut(strings.TrimSpace(line), "="); ok && strings.TrimSpace(k) == key {
			v = strings.TrimSpace(val) // the last line wins, as setConfigKey leaves one
		}
	}
	return v, nil
}

// copyDurably copies src to dst whole: tmp + fsync + rename, as every node-local fact is written.
func copyDurably(src, dst string) error {
	b, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	return atomicfile.Write(dst, b, 0o600, 0o700)
}

// applyStorageMove is the move directive: an act, so nothing that restarts the guest or installs
// into it runs beside it.
func (cfg Config) applyStorageMove(ctx context.Context, d api.Directive, logf func(string, ...any)) api.DirectiveOutcome {
	failed := func(format string, a ...any) api.DirectiveOutcome {
		return api.DirectiveOutcome{ID: d.ID, State: api.OutcomeFailed, Detail: fmt.Sprintf(format, a...)}
	}
	var s api.StorageMove
	if err := json.Unmarshal([]byte(d.Payload), &s); err != nil {
		return failed("bad move payload: %v", err)
	}
	m := cfg.move
	disks := cfg.nodeDisks()
	if m == nil || m.path == "" || len(disks) == 0 {
		return failed("this machine holds no disks to move")
	}
	if rec, ok := m.pending(); ok {
		return failed("the move of the %s disk to %s has not been tidied yet; it is, once the VM runs", rec.Disk, rec.To)
	}
	if rec, ok := cfg.resize.pending(); ok {
		return failed("a %s of the data volume is in flight; the move waits until it has finished", rec.what())
	}
	to, err := cfg.moveFolder(s.Folder)
	if err != nil {
		return failed("%v", err)
	}
	var moving []moveDisk
	var need int64
	for _, dk := range disks {
		if sameDir(filepath.Dir(dk.path), to) {
			continue
		}
		fi, err := os.Stat(dk.path)
		if err != nil {
			return failed("reading the %s disk: %v", dk.name, err)
		}
		if _, err := os.Lstat(filepath.Join(to, filepath.Base(dk.path))); err == nil {
			return failed("%s already holds a file named %s that is not this node's", to, filepath.Base(dk.path))
		}
		need += fi.Size()
		if dk.name == "data" {
			need += luksHeaderSize
		}
		moving = append(moving, dk)
	}
	if len(moving) == 0 {
		return api.DirectiveOutcome{ID: d.ID, State: api.OutcomeDone, Detail: "this node's disks are in " + to + " already; nothing changed"}
	}
	at := existing(to)
	if m.remote(at) {
		return failed("%s is on a network share: a disk there would stop your apps whenever the network does", to)
	}
	free := m.free(at)
	room := "the free space there could not be read"
	if free > 0 {
		room = fmt.Sprintf("its drive has %s free", gb(free))
		if free < need {
			return failed("%v: the move to %s takes %s, and %s", errHostDiskFull, to, gb(need), room)
		}
	}
	vm := cfg.moveVM()
	if running, err := vm.Running(ctx); err != nil || !running {
		return failed("briard's VM is not running, and a move copies the disks while it runs: start briard, then move them")
	}
	var names []string
	for _, dk := range moving {
		names = append(names, "the "+dk.name+" disk")
	}
	what := strings.Join(names, " and ")
	if !s.Confirm {
		return api.DirectiveOutcome{ID: d.ID, State: api.OutcomeDone,
			Detail: fmt.Sprintf("this would move %s to %s while your apps run, taking %s there (%s). Nothing was changed", what, to, gb(need), room)}
	}

	// The folder, made and closed to everyone but the machine's administrators before anything is
	// written into it. Never the state directory, which the install closed already.
	if !sameDir(to, cfg.stateDir()) {
		ents, err := os.ReadDir(to)
		if errors.Is(err, os.ErrNotExist) {
			if err := os.MkdirAll(to, 0o700); err != nil {
				return failed("making %s: %v", to, err)
			}
		} else if err != nil {
			return failed("reading %s: %v", to, err)
		}
		if len(ents) == 0 {
			if err := m.closed(ctx, to); err != nil {
				return failed("closing %s to everyone but this machine's administrators: %v", to, err)
			}
		}
	}
	mctx, done := cfg.beat.budget(ctx, resizeBudget(need))
	defer done()
	var said []string
	for i, dk := range moving {
		// A switch QEMU did not confirm ends the VM, which is launched again on config.env's
		// file: the next disk is copied only from a running VM, so the move stops here.
		if i > 0 {
			if running, err := vm.Running(mctx); err != nil || !running {
				return failed("%s; briard's VM is starting again on it, and the move is run again after that for the rest", strings.Join(said, "; "))
			}
		}
		detail, err := cfg.moveOne(mctx, vm, dk, filepath.Join(to, filepath.Base(dk.path)), logf)
		if err != nil {
			logf("move: %v", err)
			if len(said) > 0 {
				return failed("%s; %v", strings.Join(said, "; "), err)
			}
			return failed("%v", err)
		}
		logf("move: %s", detail)
		said = append(said, detail)
		// An old file not deleted yet is in the record, which the next disk's would replace: the
		// move stops here, and is run again once it is tidied.
		if rec, ok := m.pending(); ok && dk != moving[len(moving)-1] {
			return failed("%s; its old file at %s is deleted shortly, and the move is run again after that for the rest", strings.Join(said, "; "), rec.From)
		}
	}
	return api.DirectiveOutcome{ID: d.ID, State: api.OutcomeDone, Detail: strings.Join(said, "; ")}
}

// moveOne moves one disk to target: the copy, the switch, the old file deleted.
func (cfg Config) moveOne(ctx context.Context, vm moveVM, dk moveDisk, target string, logf func(string, ...any)) (string, error) {
	m := cfg.move
	cctx, err := m.begin(ctx, moveRecord{Disk: dk.name, From: dk.path, To: target})
	if err != nil {
		return "", fmt.Errorf("recording the move of the %s disk: %w", dk.name, err)
	}
	fi, err := os.Stat(dk.path)
	if err != nil {
		m.end()
		return "", fmt.Errorf("reading the %s disk: %w", dk.name, err)
	}
	// Taken back: the copy and its header, nothing that was the disk. Each is a file this move
	// made, named in the record before it was.
	undo := func(why error) (string, error) {
		if err := vm.CancelMirror(context.WithoutCancel(ctx), dk.drive); err != nil {
			logf("move: ending the copy of the %s disk: %v", dk.name, err)
		}
		gone := []string{target}
		if dk.name == "data" && !sameDir(filepath.Dir(target), filepath.Dir(dk.path)) {
			gone = append(gone, filepath.Join(filepath.Dir(target), luksHeaderName))
		}
		for _, p := range gone {
			if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
				logf("move: %v; it is deleted later", err)
				m.leave()
				return "", fmt.Errorf("the %s disk stays at %s: %w", dk.name, dk.path, why)
			}
		}
		m.end()
		m.mu.Lock()
		m.running, m.cancelled = false, false
		m.mu.Unlock()
		return "", fmt.Errorf("the %s disk stays at %s: %w", dk.name, dk.path, why)
	}
	logf("move: copying the %s disk (%s) from %s to %s", dk.name, gb(fi.Size()), dk.path, target)
	// Why the copy ended once cctx did: a cancel, or the agent's own stop.
	ended := func() error {
		if ctx.Err() == nil {
			return errMoveCancelled
		}
		return fmt.Errorf("interrupted: %w", context.Cause(ctx))
	}
	reserving := time.Now()
	if err := m.alloc(cctx, target, fi.Size()); err != nil {
		if cctx.Err() != nil {
			return undo(ended())
		}
		return undo(fmt.Errorf("making its copy: %w", err))
	}
	// Seconds where the drive's room is taken without writing it, minutes where its zeros are.
	logf("move: the %s disk's copy is reserved (%s)", dk.name, time.Since(reserving).Round(100*time.Millisecond))
	if err := vm.MirrorDisk(cctx, dk.drive, target); err != nil {
		if cctx.Err() != nil {
			return undo(ended())
		}
		return undo(err)
	}
	said := time.Now()
	for {
		select {
		case <-cctx.Done():
			return undo(ended())
		case <-time.After(movePoll):
		}
		cfg.beat.Beat()
		st, err := vm.Mirror(cctx, dk.drive)
		if err != nil {
			if cctx.Err() != nil {
				continue // the cancel, or the stop, is read at the top
			}
			return undo(fmt.Errorf("reading its copy: %w", err))
		}
		if st.Status == "" || st.Status == "concluded" || st.Err != "" {
			return undo(fmt.Errorf("its copy ended (%s %s)", st.Status, st.Err))
		}
		if st.Ready && st.Synced {
			break
		}
		if time.Since(said) >= moveProgress && st.Total > 0 {
			logf("move: the %s disk: %s of %s copied", dk.name, gb(st.Done), gb(st.Total))
			said = time.Now()
		}
	}
	if !m.switchNow() {
		return undo(errMoveCancelled)
	}
	return cfg.switchDisk(context.WithoutCancel(ctx), vm, dk, target, undo, logf)
}

// switchDisk is the pause: the VM held, config.env changed, QEMU switched, the VM run on.
func (cfg Config) switchDisk(ctx context.Context, vm moveVM, dk moveDisk, target string, undo func(error) (string, error), logf func(string, ...any)) (string, error) {
	m := cfg.move
	if err := vm.Pause(ctx); err != nil {
		return undo(fmt.Errorf("pausing the VM: %w", err))
	}
	paused := time.Now()
	resume := func() {
		if err := vm.Resume(ctx); err != nil {
			logf("move: running the VM on: %v", err)
		}
		logf("move: the VM was paused for %s", time.Since(paused).Round(time.Millisecond))
	}
	st, err := vm.Mirror(ctx, dk.drive)
	if err != nil || !st.Ready || !st.Synced || st.Done != st.Total {
		resume()
		return undo(fmt.Errorf("its copy was not caught up under the pause (%+v, %v)", st, err))
	}
	if dk.name == "data" {
		hdr := filepath.Join(filepath.Dir(dk.path), luksHeaderName)
		if _, err := os.Stat(hdr); err == nil && !sameDir(filepath.Dir(target), filepath.Dir(dk.path)) {
			if err := copyDurably(hdr, filepath.Join(filepath.Dir(target), luksHeaderName)); err != nil {
				resume()
				return undo(fmt.Errorf("copying its LUKS header backup: %w", err))
			}
		}
	}
	path := cfg.configPathForMessage()
	if err := setConfigKey(path, dk.key, target, false); err != nil {
		resume()
		return undo(fmt.Errorf("recording it in %s: %w", path, err))
	}
	// config.env names the copy: from here the copy is the disk, and nothing takes it back.
	cfg.setDisk(dk.name, target)
	switched := vm.CompleteMirror(ctx, dk.drive)
	if switched == nil {
		var now string
		now, switched = vm.DiskFile(ctx, dk.drive)
		if switched == nil && !sameFilePath(now, target) {
			switched = fmt.Errorf("the VM's drive reads %s", now)
		}
	}
	if switched != nil {
		// QEMU did not say it switched. The VM is paused, both files are the same bytes, and
		// config.env names the copy: ended here, it is launched again on the copy, whole.
		logf("move: the VM's switch to %s was not confirmed (%v); restarting the VM on it", target, switched)
		if err := vm.Quit(ctx); err != nil {
			logf("move: ending the VM: %v", err)
		}
	} else {
		resume()
	}
	logf("move: the %s disk is %s", dk.name, target)
	if err := cfg.tidyFrom(dk, target); err != nil {
		logf("move: %v; it is deleted later", err)
		m.leave()
	} else {
		m.end()
		m.mu.Lock()
		m.running = false
		m.mu.Unlock()
	}
	return fmt.Sprintf("the %s disk is moved to %s", dk.name, target), nil
}

// sameFilePath reports whether a and b name one file.
func sameFilePath(a, b string) bool {
	if fa, err := os.Stat(a); err == nil {
		if fb, err := os.Stat(b); err == nil {
			return os.SameFile(fa, fb)
		}
	}
	return filepath.Clean(a) == filepath.Clean(b)
}

// setDisk makes the moved disk's new file the one every later launch, resize and read names.
func (cfg Config) setDisk(name, path string) {
	if cfg.disksLive == nil {
		return
	}
	p := *cfg.disksLive.Load()
	if name == "data" {
		p.data = path
	} else {
		p.state = path
	}
	cfg.disksLive.Store(&p)
}

// tidyFrom deletes a moved disk's old file, and the data disk's old header backup, once
// config.env is read back naming the new file: the old file is the disk until it does.
func (cfg Config) tidyFrom(dk moveDisk, target string) error {
	now, err := readConfigKey(cfg.configPathForMessage(), dk.key)
	if err != nil {
		return fmt.Errorf("reading config.env before deleting %s: %w", dk.path, err)
	}
	if !sameFilePath(now, target) {
		return fmt.Errorf("config.env names %q, not %s; %s is kept", now, target, dk.path)
	}
	gone := []string{dk.path}
	if dk.name == "data" && !sameDir(filepath.Dir(target), filepath.Dir(dk.path)) {
		gone = append(gone, filepath.Join(filepath.Dir(dk.path), luksHeaderName))
	}
	for _, p := range gone {
		if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

// applyStorageMoveCancel ends the move in flight while its copy runs.
func (cfg Config) applyStorageMoveCancel(d api.Directive, logf func(string, ...any)) api.DirectiveOutcome {
	m := cfg.move
	failed := func(why string) api.DirectiveOutcome {
		return api.DirectiveOutcome{ID: d.ID, State: api.OutcomeFailed, Detail: why}
	}
	if m == nil {
		return failed("no move is in flight")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	switch {
	case !m.running || m.rec == nil:
		return failed("no move is in flight")
	case m.switching:
		return failed("the " + m.rec.Disk + " disk's copy is done and the move finishes in a moment")
	}
	m.cancelled = true
	if m.stop != nil {
		m.stop()
	}
	logf("move: cancel accepted for the %s disk's move to %s", m.rec.Disk, m.rec.To)
	return api.DirectiveOutcome{ID: d.ID, State: api.OutcomeDone,
		Detail: "the move of the " + m.rec.Disk + " disk is cancelled; it stays at " + m.rec.From}
}

// tidyMove deletes what a move a restart interrupted left: the copy, when config.env still names
// the old file, or the old file, when it names the copy. Read from config.env now, and nothing is
// deleted on any other answer, an unreadable file included. Run on the loop, once the VM runs.
func (cfg Config) tidyMove(ctx context.Context, logf func(string, ...any)) {
	m := cfg.move
	rec, ok := m.pending()
	if !ok || cfg.acts.inFlight() {
		return
	}
	dk := moveDisk{name: rec.Disk, drive: platform.DataDriveID, key: "DATA_DISK", path: rec.From}
	if rec.Disk == "state" {
		dk.drive, dk.key = platform.StateDriveID, "STATE_DISK"
	}
	retry := func() {
		m.mu.Lock()
		m.next = time.Now().Add(resizeRetry)
		m.mu.Unlock()
	}
	now, err := readConfigKey(cfg.configPathForMessage(), dk.key)
	switch {
	case err != nil:
		logf("move: reading config.env to tidy the %s disk's move: %v", rec.Disk, err)
		retry()
		return
	case sameFilePath(now, rec.To):
		if err := cfg.tidyFrom(dk, rec.To); err != nil {
			logf("move: %v", err)
			retry()
			return
		}
		logf("move: the %s disk's move to %s is finished: its old file is deleted", rec.Disk, rec.To)
	case sameFilePath(now, rec.From):
		vm := cfg.moveVM()
		if err := vm.CancelMirror(ctx, dk.drive); err != nil {
			logf("move: ending the %s disk's copy: %v", rec.Disk, err)
		}
		gone := []string{rec.To}
		if rec.Disk == "data" && !sameDir(filepath.Dir(rec.To), filepath.Dir(rec.From)) {
			gone = append(gone, filepath.Join(filepath.Dir(rec.To), luksHeaderName))
		}
		for _, p := range gone {
			if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
				logf("move: deleting %s: %v", p, err)
				retry()
				return
			}
		}
		logf("move: the %s disk's move to %s did not finish; its copy is deleted, and the disk stays at %s", rec.Disk, rec.To, rec.From)
	default:
		logf("move: config.env names %q for the %s disk, neither end of its move from %s to %s; nothing is deleted", now, rec.Disk, rec.From, rec.To)
		retry()
		return
	}
	m.end()
}
