package host

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"briard.io/agent/platform"
	"briard.io/shared/api"
)

// fakeMoveVM stands in for QEMU: a copy that catches up after a few reads (or never, when
// stuck), a switch that the drive is read back as having taken (or not, when refused), and a
// record of what was asked and of what config.env said at each step that matters.
type fakeMoveVM struct {
	t      *testing.T
	cfgEnv string // config.env, read at the pause and at the switch

	mu       sync.Mutex
	running  bool
	stuck    bool // the copy never catches up
	refuse   bool // the switch is not taken: the drive still reads the old file
	reads    map[string]int
	targets  map[string]string // drive -> the file its copy goes to
	files    map[string]string // drive -> the file it reads now
	paused   bool
	calls    []string
	atPause  []string // config.env at each pause
	atSwitch []string // config.env at each switch
}

func newFakeMoveVM(t *testing.T, cfgEnv string, data, state string) *fakeMoveVM {
	return &fakeMoveVM{t: t, cfgEnv: cfgEnv, running: true, reads: map[string]int{}, targets: map[string]string{},
		files: map[string]string{platform.DataDriveID: data, platform.StateDriveID: state}}
}

func (v *fakeMoveVM) call(s string) {
	v.mu.Lock()
	v.calls = append(v.calls, s)
	v.mu.Unlock()
}

func (v *fakeMoveVM) Running(context.Context) (bool, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.running, nil
}
func (v *fakeMoveVM) MirrorDisk(_ context.Context, drive, target string) error {
	v.call("mirror " + drive)
	v.mu.Lock()
	defer v.mu.Unlock()
	if _, err := os.Stat(target); err != nil {
		v.t.Errorf("the copy of %s began before its file was made: %v", drive, err)
	}
	v.targets[drive] = target
	return nil
}
func (v *fakeMoveVM) Mirror(_ context.Context, drive string) (platform.DiskMirror, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if _, ok := v.targets[drive]; !ok {
		return platform.DiskMirror{}, nil
	}
	v.reads[drive]++
	if v.stuck || v.reads[drive] < 3 {
		return platform.DiskMirror{Status: "running", Done: 1, Total: 2}, nil
	}
	return platform.DiskMirror{Status: "ready", Ready: true, Synced: true, Done: 2, Total: 2}, nil
}
func (v *fakeMoveVM) CompleteMirror(_ context.Context, drive string) error {
	v.call("complete " + drive)
	b, _ := os.ReadFile(v.cfgEnv)
	v.mu.Lock()
	defer v.mu.Unlock()
	if !v.paused {
		v.t.Errorf("the switch of %s came with the VM running", drive)
	}
	v.atSwitch = append(v.atSwitch, string(b))
	if !v.refuse {
		v.files[drive] = v.targets[drive]
	}
	delete(v.targets, drive)
	return nil
}
func (v *fakeMoveVM) CancelMirror(_ context.Context, drive string) error {
	v.call("cancel " + drive)
	v.mu.Lock()
	delete(v.targets, drive)
	v.mu.Unlock()
	return nil
}
func (v *fakeMoveVM) DiskFile(_ context.Context, drive string) (string, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.files[drive], nil
}
func (v *fakeMoveVM) Pause(context.Context) error {
	v.call("pause")
	b, _ := os.ReadFile(v.cfgEnv)
	v.mu.Lock()
	v.paused = true
	v.atPause = append(v.atPause, string(b))
	v.mu.Unlock()
	return nil
}
func (v *fakeMoveVM) Resume(context.Context) error {
	v.call("resume")
	v.mu.Lock()
	v.paused = false
	v.mu.Unlock()
	return nil
}
func (v *fakeMoveVM) Quit(context.Context) error {
	v.call("quit")
	v.mu.Lock()
	v.running = false // ended, as QEMU is: the agent launches it again later
	v.mu.Unlock()
	return nil
}

// moveRig is a node as a move sees it: a state directory holding both disks and a LUKS header
// backup, config.env naming them, and a stand-in VM.
type moveRig struct {
	cfg    Config
	vm     *fakeMoveVM
	state  string
	cfgEnv string
	root   string
}

func newMoveRig(t *testing.T) *moveRig {
	was := movePoll
	t.Cleanup(func() { movePoll = was })
	root := t.TempDir()
	state := filepath.Join(root, "state")
	if err := os.MkdirAll(state, 0o700); err != nil {
		t.Fatal(err)
	}
	data, st := filepath.Join(state, "data.img"), filepath.Join(state, "state.img")
	for p, body := range map[string]string{data: "DATA", st: "STATE", filepath.Join(state, luksHeaderName): "HEADER"} {
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cfgEnv := filepath.Join(root, "config.env")
	if err := os.WriteFile(cfgEnv, []byte("GUEST_IMAGE=/x\nDATA_DISK="+data+"\nSTATE_DISK="+st+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BRIARD_CONFIG", cfgEnv)
	cfg := Config{AssignmentCache: filepath.Join(state, "assignment.json"), DataDisk: data, StateDisk: st}
	cfg.disksLive = &atomic.Pointer[diskPaths]{}
	cfg.disksLive.Store(&diskPaths{data: data, state: st})
	vm := newFakeMoveVM(t, cfgEnv, data, st)
	cfg.move = newMover(state, t.Logf)
	cfg.move.vm = vm
	cfg.move.free = func(string) int64 { return 100 << 30 }
	cfg.move.remote = func(string) bool { return false }
	cfg.move.alloc = func(_ context.Context, path string, n int64) error { return os.WriteFile(path, make([]byte, n), 0o600) }
	cfg.move.closed = func(context.Context, string) error { return nil }
	return &moveRig{cfg: cfg, vm: vm, state: state, cfgEnv: cfgEnv, root: root}
}

func (r *moveRig) move(t *testing.T, folder string, confirm bool) api.DirectiveOutcome {
	t.Helper()
	movePoll = time.Millisecond
	payload, _ := json.Marshal(api.StorageMove{Folder: folder, Confirm: confirm})
	return r.cfg.applyStorageMove(context.Background(), api.Directive{Kind: api.DirectiveStorageMove, Payload: string(payload)}, t.Logf)
}

func (r *moveRig) key(t *testing.T, k string) string {
	t.Helper()
	v, err := readConfigKey(r.cfgEnv, k)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// A move to a new folder moves both disks, the data disk first, each copied, then switched in a
// pause during which config.env changes before QEMU is asked to switch. The old files go once
// config.env names the new ones; the header goes with the data disk; every later reader is
// given the new files; nothing is left to tidy.
func TestStorageMoveMovesBothDisksThroughThePause(t *testing.T) {
	r := newMoveRig(t)
	to := filepath.Join(r.root, "big")

	o := r.move(t, to, false)
	if o.State != api.OutcomeDone || !strings.Contains(o.Detail, "this would move the data disk and the state disk to "+to) {
		t.Fatalf("unconfirmed: %+v", o)
	}
	if _, err := os.Stat(to); !errors.Is(err, os.ErrNotExist) || len(r.vm.calls) != 0 {
		t.Fatalf("an unconfirmed move changed something: %v, calls %v", err, r.vm.calls)
	}

	o = r.move(t, to, true)
	if o.State != api.OutcomeDone {
		t.Fatalf("the move: %+v", o)
	}
	want := []string{"mirror " + platform.DataDriveID, "pause", "complete " + platform.DataDriveID, "resume",
		"mirror " + platform.StateDriveID, "pause", "complete " + platform.StateDriveID, "resume"}
	if strings.Join(r.vm.calls, ",") != strings.Join(want, ",") {
		t.Errorf("the VM was asked %v, want %v", r.vm.calls, want)
	}
	newData, newState := filepath.Join(to, "data.img"), filepath.Join(to, "state.img")
	// At each pause config.env still names the old file; at each switch, the new one.
	if !strings.Contains(r.vm.atPause[0], "DATA_DISK="+filepath.Join(r.state, "data.img")) || !strings.Contains(r.vm.atSwitch[0], "DATA_DISK="+newData) {
		t.Errorf("the data disk's switch did not come after config.env named the copy:\nat the pause:\n%s\nat the switch:\n%s", r.vm.atPause[0], r.vm.atSwitch[0])
	}
	if !strings.Contains(r.vm.atSwitch[1], "STATE_DISK="+newState) {
		t.Errorf("the state disk's switch did not come after config.env named the copy:\n%s", r.vm.atSwitch[1])
	}
	if r.key(t, "DATA_DISK") != newData || r.key(t, "STATE_DISK") != newState {
		t.Errorf("config.env names %s and %s", r.key(t, "DATA_DISK"), r.key(t, "STATE_DISK"))
	}
	if r.cfg.dataDisk() != newData || r.cfg.stateDisk() != newState {
		t.Errorf("the running config names %s and %s", r.cfg.dataDisk(), r.cfg.stateDisk())
	}
	for _, p := range []string{"data.img", "state.img", luksHeaderName} {
		if _, err := os.Lstat(filepath.Join(r.state, p)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("the old %s is still there: %v", p, err)
		}
	}
	if b, err := os.ReadFile(filepath.Join(to, luksHeaderName)); err != nil || string(b) != "HEADER" {
		t.Errorf("the header backup did not go with the data disk: %q %v", b, err)
	}
	if _, ok := r.cfg.move.pending(); ok {
		t.Error("a record is left after a move that finished")
	}
	if _, err := os.Lstat(filepath.Join(r.state, moveRecordName)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the record's file is left: %v", err)
	}

	// Moving again to where the disks are changes nothing.
	r.vm.calls = nil
	if o := r.move(t, to, true); o.State != api.OutcomeDone || !strings.Contains(o.Detail, "nothing changed") || len(r.vm.calls) != 0 {
		t.Errorf("a move to where the disks are: %+v, calls %v", o, r.vm.calls)
	}
	// And back to the state directory, which holds things of its own and is still the folder.
	if o := r.move(t, r.state, true); o.State != api.OutcomeDone || r.key(t, "DATA_DISK") != filepath.Join(r.state, "data.img") {
		t.Errorf("a move back to the state directory: %+v, DATA_DISK %s", o, r.key(t, "DATA_DISK"))
	}
	if _, err := os.Stat(filepath.Join(r.state, luksHeaderName)); err != nil {
		t.Errorf("the header backup did not come back with the data disk: %v", err)
	}
}

// Two disks in two folders is a state a node can be in. A move to either folder moves the other
// disk alone; a move to a third moves both.
func TestStorageMoveResolvesDisksInTwoFolders(t *testing.T) {
	r := newMoveRig(t)
	away := filepath.Join(r.root, "away")
	if err := os.MkdirAll(away, 0o700); err != nil {
		t.Fatal(err)
	}
	moved := filepath.Join(away, "data.img")
	if err := os.Rename(filepath.Join(r.state, "data.img"), moved); err != nil {
		t.Fatal(err)
	}
	if err := setConfigKey(r.cfgEnv, "DATA_DISK", moved, false); err != nil {
		t.Fatal(err)
	}
	r.cfg.setDisk("data", moved)

	if o := r.move(t, away, false); !strings.Contains(o.Detail, "this would move the state disk to "+away) {
		t.Errorf("to the data disk's folder: %+v", o)
	}
	if o := r.move(t, r.state, false); !strings.Contains(o.Detail, "this would move the data disk to "+r.state) {
		t.Errorf("to the state disk's folder: %+v", o)
	}
	if o := r.move(t, filepath.Join(r.root, "third"), false); !strings.Contains(o.Detail, "the data disk and the state disk") {
		t.Errorf("to a third folder: %+v", o)
	}
}

// The folder a move puts the disks in: the one named when it is the state directory, absent,
// empty, or one of the disks' own; a Briard folder inside one that holds things of its own, which
// must itself be one of those.
func TestStorageMoveFolder(t *testing.T) {
	r := newMoveRig(t)
	empty := filepath.Join(r.root, "empty")
	full := filepath.Join(r.root, "full")
	fuller := filepath.Join(r.root, "fuller")
	for _, d := range []string{empty, full, filepath.Join(fuller, moveFolderName)} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{filepath.Join(full, "photo.jpg"), filepath.Join(fuller, "photo.jpg"), filepath.Join(fuller, moveFolderName, "notes.txt")} {
		if err := os.WriteFile(f, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for in, want := range map[string]string{
		r.state:                      r.state,
		filepath.Join(r.root, "new"): filepath.Join(r.root, "new"),
		empty:                        empty,
		full:                         filepath.Join(full, moveFolderName),
	} {
		if got, err := r.cfg.moveFolder(in); err != nil || got != want {
			t.Errorf("moveFolder(%s) = %s, %v; want %s", in, got, err, want)
		}
	}
	if _, err := r.cfg.moveFolder(fuller); err == nil {
		t.Error("a folder whose Briard folder holds files of its own was taken")
	}
	if _, err := r.cfg.moveFolder("relative/path"); err == nil {
		t.Error("a relative path was taken")
	}
	// The Briard folder a move made is the disks' own folder from then on.
	if o := r.move(t, full, true); o.State != api.OutcomeDone || r.key(t, "DATA_DISK") != filepath.Join(full, moveFolderName, "data.img") {
		t.Fatalf("a move to a folder of the household's own: %+v", o)
	}
	if got, err := r.cfg.moveFolder(full); err != nil || got != filepath.Join(full, moveFolderName) {
		t.Errorf("moveFolder(%s) after the move = %s, %v", full, got, err)
	}
}

// A cancel during the copy deletes the copy and leaves the disk where it is; the move does not go
// on to the next disk. A cancel once the copy is done, or with no move, is refused.
func TestStorageMoveCancel(t *testing.T) {
	r := newMoveRig(t)
	r.vm.stuck = true
	to := filepath.Join(r.root, "big")
	done := make(chan api.DirectiveOutcome, 1)
	go func() { done <- r.move(t, to, true) }()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, ok := r.cfg.move.pending(); ok {
			r.vm.mu.Lock()
			copying := len(r.vm.targets) > 0
			r.vm.mu.Unlock()
			if copying {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("the copy never began")
		}
		time.Sleep(time.Millisecond)
	}
	if o := r.cfg.applyStorageMoveCancel(api.Directive{}, t.Logf); o.State != api.OutcomeDone {
		t.Fatalf("the cancel: %+v", o)
	}
	o := <-done
	if o.State != api.OutcomeFailed || !strings.Contains(o.Detail, "cancelled") {
		t.Errorf("a cancelled move answered %+v", o)
	}
	if _, err := os.Lstat(filepath.Join(to, "data.img")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the copy is still there: %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(r.state, "data.img")); err != nil || string(b) != "DATA" {
		t.Errorf("the data disk is not where it was: %q %v", b, err)
	}
	if r.key(t, "DATA_DISK") != filepath.Join(r.state, "data.img") || r.cfg.dataDisk() != filepath.Join(r.state, "data.img") {
		t.Error("a cancelled move changed where the data disk is")
	}
	for _, c := range r.vm.calls {
		if strings.HasPrefix(c, "pause") || strings.HasSuffix(c, platform.StateDriveID) {
			t.Errorf("a cancelled move went on to %q (calls %v)", c, r.vm.calls)
		}
	}
	if _, ok := r.cfg.move.pending(); ok {
		t.Error("a record is left after a cancel")
	}
	if o := r.cfg.applyStorageMoveCancel(api.Directive{}, t.Logf); o.State != api.OutcomeFailed {
		t.Errorf("a cancel with no move: %+v", o)
	}
}

// A cancel while the copy's file is still being reserved (Windows writes its zeros, minutes for a
// large disk on a slow drive) ends the reservation then: the move answers cancelled, the half-made
// copy is gone, and no copy was ever started.
func TestStorageMoveCancelDuringTheReservation(t *testing.T) {
	r := newMoveRig(t)
	reserving := make(chan struct{})
	r.cfg.move.alloc = func(ctx context.Context, path string, n int64) error {
		close(reserving)
		<-ctx.Done()
		return ctx.Err()
	}
	to := filepath.Join(r.root, "big")
	done := make(chan api.DirectiveOutcome, 1)
	go func() { done <- r.move(t, to, true) }()
	select {
	case <-reserving:
	case <-time.After(5 * time.Second):
		t.Fatal("the reservation never began")
	}
	if o := r.cfg.applyStorageMoveCancel(api.Directive{}, t.Logf); o.State != api.OutcomeDone {
		t.Fatalf("the cancel: %+v", o)
	}
	var o api.DirectiveOutcome
	select {
	case o = <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the move did not end on the cancel")
	}
	if o.State != api.OutcomeFailed || !strings.Contains(o.Detail, "cancelled") {
		t.Errorf("a move cancelled in its reservation answered %+v", o)
	}
	r.vm.mu.Lock()
	started := len(r.vm.targets)
	r.vm.mu.Unlock()
	if started != 0 {
		t.Errorf("a copy was started after the cancel")
	}
	if _, err := os.Lstat(filepath.Join(to, "data.img")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the copy is still there: %v", err)
	}
	if r.key(t, "DATA_DISK") != filepath.Join(r.state, "data.img") {
		t.Error("a cancelled move changed where the data disk is")
	}
	if _, ok := r.cfg.move.pending(); ok {
		t.Error("a record is left after a cancel")
	}
}

// A switch QEMU does not confirm ends the VM, which is launched again on the file config.env
// names: the copy, whole, since nothing ran between the pause and the end.
func TestStorageMoveRestartsTheVMOnASwitchNotConfirmed(t *testing.T) {
	r := newMoveRig(t)
	r.vm.refuse = true
	to := filepath.Join(r.root, "big")
	// The data disk is switched by the restart; the state disk is not copied from a VM that is
	// not running, and is moved by the next run.
	o := r.move(t, to, true)
	if o.State != api.OutcomeFailed || !strings.Contains(o.Detail, "starting again") {
		t.Fatalf("the move: %+v", o)
	}
	quits, mirrors := 0, 0
	for _, c := range r.vm.calls {
		if c == "quit" {
			quits++
		}
		if strings.HasPrefix(c, "mirror ") {
			mirrors++
		}
	}
	if quits != 1 || mirrors != 1 {
		t.Errorf("the VM was ended %d times and %d copies started, want one of each (calls %v)", quits, mirrors, r.vm.calls)
	}
	if r.key(t, "DATA_DISK") != filepath.Join(to, "data.img") {
		t.Error("config.env does not name the copy the VM is launched on")
	}
	if r.key(t, "STATE_DISK") == filepath.Join(to, "state.img") {
		t.Error("config.env names a state disk copy that was never made")
	}
}

// What a move cannot do it refuses, before anything is made: another resize or move, no VM
// running, a network share, too little room.
func TestStorageMoveRefusals(t *testing.T) {
	to := func(r *moveRig) string { return filepath.Join(r.root, "big") }
	for name, c := range map[string]struct {
		set  func(r *moveRig)
		want string
	}{
		"a resize in flight": {func(r *moveRig) {
			r.cfg.resize = &resizer{rec: &resizeRecord{Kind: "grow", From: 1, To: 2}}
		}, "in flight"},
		"no VM running":   {func(r *moveRig) { r.vm.running = false }, "not running"},
		"a network share": {func(r *moveRig) { r.cfg.move.remote = func(string) bool { return true } }, "network share"},
		"too little room": {func(r *moveRig) { r.cfg.move.free = func(string) int64 { return 1 } }, "not enough free space"},
		"a move to tidy": {func(r *moveRig) {
			r.cfg.move.rec = &moveRecord{Disk: "data", From: "/a", To: "/b"}
		}, "not been tidied"},
	} {
		r := newMoveRig(t)
		c.set(r)
		o := r.move(t, to(r), true)
		if o.State != api.OutcomeFailed || !strings.Contains(o.Detail, c.want) {
			t.Errorf("%s: %+v, want a refusal saying %q", name, o, c.want)
		}
		if _, err := os.Stat(to(r)); !errors.Is(err, os.ErrNotExist) || len(r.vm.calls) != 0 {
			t.Errorf("%s: the refusal changed something: %v, calls %v", name, err, r.vm.calls)
		}
	}
}

// What a restart left: deleted by what config.env names, read then. Naming the old file, the copy
// goes; naming the copy, the old file goes; unreadable, or naming neither, nothing goes.
func TestTidyMoveDeletesByWhatConfigEnvNames(t *testing.T) {
	for name, c := range map[string]struct {
		names    string // what config.env names for DATA_DISK: "from", "to", "neither", or "" for no file
		gone     string // which file is deleted: "from", "to", or ""
		recorded bool   // the record is still there afterwards
	}{
		"the old file named": {"from", "to", false},
		"the copy named":     {"to", "from", false},
		"neither named":      {"neither", "", true},
		"no config.env":      {"", "", true},
	} {
		r := newMoveRig(t)
		from := filepath.Join(r.state, "data.img")
		to := filepath.Join(r.root, "big", "data.img")
		if err := os.MkdirAll(filepath.Dir(to), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(to, []byte("COPY"), 0o600); err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(moveRecord{Disk: "data", From: from, To: to})
		if err := os.WriteFile(filepath.Join(r.state, moveRecordName), raw, 0o600); err != nil {
			t.Fatal(err)
		}
		switch c.names {
		case "":
			os.Remove(r.cfgEnv)
		case "from":
		case "to":
			setConfigKey(r.cfgEnv, "DATA_DISK", to, false)
		case "neither":
			setConfigKey(r.cfgEnv, "DATA_DISK", "/elsewhere/data.img", false)
		}
		r.cfg.move = newMover(r.state, t.Logf)
		r.cfg.move.vm = r.vm
		if !r.cfg.move.due(time.Now()) {
			t.Fatalf("%s: the record read back is not due", name)
		}
		r.cfg.tidyMove(context.Background(), t.Logf)
		for which, p := range map[string]string{"from": from, "to": to} {
			_, err := os.Lstat(p)
			if gone := errors.Is(err, os.ErrNotExist); gone != (which == c.gone) {
				t.Errorf("%s: %s gone = %v, want %v", name, which, gone, which == c.gone)
			}
		}
		if _, ok := r.cfg.move.pending(); ok != c.recorded {
			t.Errorf("%s: the record kept = %v, want %v", name, ok, c.recorded)
		}
	}
}

// `briard uninstall -delete-data` removes the disks where config.env says they are, the data
// disk's header backup with it, and a folder a move put them in once nothing else is in it; a
// folder holding something else stays, and so does the state directory, which is the
// uninstall's own to remove.
func TestRemoveDisksFollowsAMove(t *testing.T) {
	root := t.TempDir()
	state, moved, shared := filepath.Join(root, "state"), filepath.Join(root, "big", "Briard"), filepath.Join(root, "shared")
	for _, d := range []string{state, moved, shared} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	files := []string{filepath.Join(moved, "data.img"), filepath.Join(moved, luksHeaderName), filepath.Join(shared, "state.img"),
		filepath.Join(shared, "photo.jpg"), filepath.Join(state, "identity")}
	for _, f := range files {
		if err := os.WriteFile(f, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cfg := Config{AssignmentCache: filepath.Join(state, "assignment.json"), DataDisk: files[0], StateDisk: files[2]}
	if err := cfg.removeDisks(t.Logf); err != nil {
		t.Fatal(err)
	}
	for _, gone := range []string{files[0], files[1], files[2], moved} {
		if _, err := os.Lstat(gone); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s is left: %v", gone, err)
		}
	}
	for _, kept := range []string{files[3], files[4], shared, state} {
		if _, err := os.Lstat(kept); err != nil {
			t.Errorf("%s was removed: %v", kept, err)
		}
	}
}
