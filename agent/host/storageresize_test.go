package host

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"briard.io/agent/drbd"
	"briard.io/agent/guestagent"
	"briard.io/shared/api"
)

// resizeRig is a node with a data disk in a temp directory and a resizer whose effects on the
// machine are the test's: the fill extends the file sparsely (no gigabyte is written), the host's
// free space is a number, and showing the guest the disk is a recorded call.
type resizeRig struct {
	cfg   Config
	rz    *resizer
	disk  string
	guest *fakeVolumeGrower

	mu      sync.Mutex
	extends []int64 // every size the fill extended the file to
	shown   []int64 // every size the guest was shown
	cuts    []int64 // every size the file was cut back to
	logs    []string
}

// fakeVolumeGrower is the guest's end: it reports the layers a grown disk gives, or what a test
// says. Its shrinking half is in storageshrink_test.go.
type fakeVolumeGrower struct {
	guestReader
	unsupported bool
	err         error
	grown       *guestagent.VolumeGrown // nil: a volume that took the disk
	calls       []int64

	fakeShrink
}

func (g *fakeVolumeGrower) SupportsVolumeGrow() bool { return !g.unsupported }

func (g *fakeVolumeGrower) VolumeGrow(_ context.Context, size int64) (guestagent.VolumeGrown, error) {
	g.calls = append(g.calls, size)
	if g.err != nil {
		return guestagent.VolumeGrown{}, g.err
	}
	if g.grown != nil {
		return *g.grown, nil
	}
	data := size - 64<<20
	g.setFilesystem(data)
	return guestagent.VolumeGrown{Disk: size, Data: data, Filesystem: data}, nil
}

const testGiB = int64(1) << 30

// newResizeRig makes a node whose data disk is 4 GiB, sparse.
func newResizeRig(t *testing.T) *resizeRig {
	t.Helper()
	dir := t.TempDir()
	rig := &resizeRig{disk: filepath.Join(dir, "data.img"), guest: &fakeVolumeGrower{}}
	rig.guest.disk = rig.disk
	if err := os.WriteFile(rig.disk, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	sparse(t, rig.disk)
	if err := os.Truncate(rig.disk, 4*testGiB); err != nil {
		t.Fatal(err)
	}
	rig.cfg = Config{DataDisk: rig.disk}
	rig.attach(t, filepath.Join(dir, "state"))
	return rig
}

// attach gives the node a resizer read from stateDir, as an agent's start does.
func (rig *resizeRig) attach(t *testing.T, stateDir string) {
	t.Helper()
	rz := newResizer(stateDir, rig.logf)
	rz.extend = func(path string, size int64) error {
		rig.mu.Lock()
		rig.extends = append(rig.extends, size)
		rig.mu.Unlock()
		return os.Truncate(path, size)
	}
	rz.show = func(_ context.Context, size int64) error {
		rig.mu.Lock()
		rig.shown = append(rig.shown, size)
		rig.mu.Unlock()
		// Told a size under its file's, QEMU cuts the file.
		if fi, err := os.Stat(rig.disk); err == nil && fi.Size() > size {
			return os.Truncate(rig.disk, size)
		}
		return nil
	}
	cut := rz.cut
	rz.cut = func(path string, size int64) error {
		rig.mu.Lock()
		rig.cuts = append(rig.cuts, size)
		rig.mu.Unlock()
		return cut(path, size)
	}
	rz.free = func(string) int64 { return 500 * testGiB }
	rig.rz, rig.cfg.resize = rz, rz
}

func (rig *resizeRig) logf(format string, a ...any) {
	rig.mu.Lock()
	rig.logs = append(rig.logs, format)
	rig.mu.Unlock()
}

func (rig *resizeRig) size(t *testing.T) int64 {
	t.Helper()
	fi, err := os.Stat(rig.disk)
	if err != nil {
		t.Fatal(err)
	}
	return fi.Size()
}

func (rig *resizeRig) recorded() bool {
	_, err := os.Stat(rig.rz.path)
	return err == nil
}

func (rig *resizeRig) resize(ctx context.Context, amount string, confirm bool) api.DirectiveOutcome {
	p, _ := json.Marshal(api.StorageResize{Amount: amount, Confirm: confirm})
	return rig.cfg.applyStorageResize(ctx, api.Directive{ID: "d1", Kind: api.DirectiveStorageResize, Payload: string(p)}, rig.guest, rig.logf)
}

func (rig *resizeRig) cancel() api.DirectiveOutcome {
	return rig.cfg.applyStorageResizeCancel(api.Directive{ID: "c1", Kind: api.DirectiveStorageResizeCancel}, rig.logf)
}

// untouched fails the test unless the node is as newResizeRig made it: the disk its old size,
// nothing recorded, the guest never shown anything nor asked to grow.
func (rig *resizeRig) untouched(t *testing.T, when string) {
	t.Helper()
	if got := rig.size(t); got != 4*testGiB {
		t.Errorf("%s: the disk is %d bytes, not the 4 GiB it was", when, got)
	}
	if rig.recorded() {
		t.Errorf("%s: a resize is recorded", when)
	}
	if len(rig.shown) != 0 || len(rig.guest.calls) != 0 {
		t.Errorf("%s: the guest was shown %v and asked to grow %v", when, rig.shown, rig.guest.calls)
	}
}

// ★ The grow, end to end: recorded, the file filled, the guest shown the size and asked to take
// it, in that order, and the record gone once the filesystem holds it.
func TestStorageResizeGrows(t *testing.T) {
	rig := newResizeRig(t)
	o := rig.resize(context.Background(), "+2G", true)
	if o.State != api.OutcomeDone {
		t.Fatalf("outcome = %+v", o)
	}
	if got := rig.size(t); got != 6*testGiB {
		t.Errorf("the disk is %d bytes, want 6 GiB", got)
	}
	if len(rig.shown) != 1 || rig.shown[0] != 6*testGiB || len(rig.guest.calls) != 1 || rig.guest.calls[0] != 6*testGiB {
		t.Errorf("the guest was shown %v and asked to grow %v, want 6 GiB once each", rig.shown, rig.guest.calls)
	}
	if rig.recorded() {
		t.Error("the record outlived the grow")
	}
	// The fill is chunks, so a cancel or a shutdown waits for one, never for the whole.
	if len(rig.extends) != int(2*testGiB/resizeChunk) || rig.extends[0] != 4*testGiB+resizeChunk {
		t.Errorf("the fill extended to %v", rig.extends)
	}
	if len(rig.cuts) != 0 {
		t.Errorf("a grow that finished cut the file: %v", rig.cuts)
	}
}

// Without the confirmation the directive says what it would do and changes nothing.
func TestStorageResizeWithoutConfirmationChangesNothing(t *testing.T) {
	rig := newResizeRig(t)
	o := rig.resize(context.Background(), "+2G", false)
	if o.State != api.OutcomeDone || !strings.Contains(o.Detail, "Nothing was changed") || !strings.Contains(o.Detail, "6.00 GB") {
		t.Errorf("outcome = %+v", o)
	}
	rig.untouched(t, "unconfirmed")
	if len(rig.extends) != 0 {
		t.Errorf("the fill ran: %v", rig.extends)
	}
}

// What is refused is refused with the node untouched, confirmed or not.
func TestStorageResizeRefusals(t *testing.T) {
	cases := []struct {
		name   string
		amount string
		setup  func(rig *resizeRig)
		want   string
	}{
		{"no sign", "16G", nil, "no sign"},
		{"not whole GiB", "+1.5G", nil, "whole number of GiB"},
		{"megabytes", "+500M", nil, "whole number of GiB"},
		{"nothing", "", nil, "say how much"},
		{"a replicated volume", "+1G", func(rig *resizeRig) {
			rig.cfg.Resource = drbd.Resource{Peers: []drbd.Peer{{Name: "a", Disk: "/dev/x"}, {Name: "b", Disk: "/dev/x"}}}
		}, "replicated"},
		{"no data disk", "+1G", func(rig *resizeRig) { rig.cfg.DataDisk = "" }, "no data volume"},
		{"a guest that cannot grow", "+1G", func(rig *resizeRig) { rig.guest.unsupported = true }, "briard update -vm"},
		{"a host without the room", "+10G", func(rig *resizeRig) {
			rig.rz.free = func(string) int64 { return 10*testGiB + hostDiskReserve - 1 }
		}, "not enough free space"},
	}
	for _, c := range cases {
		for _, confirm := range []bool{false, true} {
			rig := newResizeRig(t)
			if c.setup != nil {
				c.setup(rig)
			}
			o := rig.resize(context.Background(), c.amount, confirm)
			if o.State != api.OutcomeFailed || !strings.Contains(o.Detail, c.want) {
				t.Errorf("%s (confirm=%v): outcome = %+v, want a refusal saying %q", c.name, confirm, o, c.want)
			}
			rig.untouched(t, c.name)
		}
	}
}

// A witness beside one anchor is a lone anchor: its volume is not replicated, and grows.
func TestStorageResizeGrowsAnAnchorBesideAWitness(t *testing.T) {
	rig := newResizeRig(t)
	rig.cfg.Resource = drbd.Resource{Peers: []drbd.Peer{{Name: "a", Disk: "/dev/x"}, {Name: "w"}}}
	if o := rig.resize(context.Background(), "+1G", true); o.State != api.OutcomeDone {
		t.Errorf("outcome = %+v", o)
	}
}

// The host keeps its reserve: exactly the room and the reserve is enough, and a free space that
// cannot be read leaves the refusal to the fill.
func TestStorageResizeHostRoom(t *testing.T) {
	rig := newResizeRig(t)
	rig.rz.free = func(string) int64 { return testGiB + hostDiskReserve }
	if o := rig.resize(context.Background(), "+1G", true); o.State != api.OutcomeDone {
		t.Errorf("with exactly the room and the reserve: %+v", o)
	}
	rig = newResizeRig(t)
	rig.rz.free = func(string) int64 { return 0 }
	if o := rig.resize(context.Background(), "+1G", true); o.State != api.OutcomeDone {
		t.Errorf("with unreadable free space: %+v", o)
	}
}

// A fill the host cannot back puts the disk back and forgets the grow: nothing above the file
// has changed.
func TestStorageResizeFillFailurePutsTheDiskBack(t *testing.T) {
	rig := newResizeRig(t)
	extend := rig.rz.extend
	n := 0
	rig.rz.extend = func(path string, size int64) error {
		if n++; n == 3 {
			return errors.New("no space left on device")
		}
		return extend(path, size)
	}
	o := rig.resize(context.Background(), "+2G", true)
	if o.State != api.OutcomeFailed || !strings.Contains(o.Detail, "not grown") || !strings.Contains(o.Detail, "no space left") {
		t.Errorf("outcome = %+v", o)
	}
	rig.untouched(t, "after a failed fill")
}

// blockAt makes the rig's fill wait once the file has reached size, and returns the two ends:
// reached closes when it waits, and closing release lets it go on.
func (rig *resizeRig) blockAt(size int64) (reached, release chan struct{}) {
	reached, release = make(chan struct{}), make(chan struct{})
	extend := rig.rz.extend
	var once sync.Once
	rig.rz.extend = func(path string, to int64) error {
		err := extend(path, to)
		if to >= size {
			once.Do(func() { close(reached); <-release })
		}
		return err
	}
	return reached, release
}

// ★ A cancel during the fill stops it and cuts the file back: the disk is as it was, nothing is
// recorded, and the guest never heard of it.
func TestStorageResizeCancelDuringTheFill(t *testing.T) {
	rig := newResizeRig(t)
	reached, release := rig.blockAt(5 * testGiB)
	done := make(chan api.DirectiveOutcome, 1)
	go func() { done <- rig.resize(context.Background(), "+4G", true) }()
	<-reached
	if o := rig.cancel(); o.State != api.OutcomeDone || !strings.Contains(o.Detail, "cancelled") {
		t.Errorf("cancel = %+v", o)
	}
	close(release)
	o := <-done
	if o.State != api.OutcomeFailed || !strings.Contains(o.Detail, "cancelled") || !strings.Contains(o.Detail, "as it was") {
		t.Errorf("the resize's outcome = %+v", o)
	}
	rig.untouched(t, "after a cancel")
	if len(rig.cuts) != 1 || rig.cuts[0] != 4*testGiB {
		t.Errorf("cuts = %v, want one, back to 4 GiB", rig.cuts)
	}
	if o := rig.cancel(); o.State != api.OutcomeFailed || !strings.Contains(o.Detail, "no resize") {
		t.Errorf("a second cancel = %+v", o)
	}
}

// ★ Once the guest has been shown the new size a cancel is refused, and the file is never cut.
func TestStorageResizeCancelIsRefusedPastThePointOfNoReturn(t *testing.T) {
	rig := newResizeRig(t)
	showing, release := make(chan struct{}), make(chan struct{})
	rig.rz.show = func(context.Context, int64) error { close(showing); <-release; return nil }
	done := make(chan api.DirectiveOutcome, 1)
	go func() { done <- rig.resize(context.Background(), "+1G", true) }()
	<-showing
	if o := rig.cancel(); o.State != api.OutcomeFailed || !strings.Contains(o.Detail, "past the point") {
		t.Errorf("cancel = %+v", o)
	}
	close(release)
	if o := <-done; o.State != api.OutcomeDone {
		t.Errorf("the resize's outcome = %+v", o)
	}
	if len(rig.cuts) != 0 || rig.size(t) != 5*testGiB {
		t.Errorf("cuts = %v, size = %d", rig.cuts, rig.size(t))
	}
}

// ★ A shutdown during the fill leaves the record and the file where they are; the next launch
// cuts the file back to the old size before the guest sees it; the resume fills it again and
// finishes. The guest is shown the new size once, by being told.
func TestStorageResizeSurvivesAShutdownDuringTheFill(t *testing.T) {
	rig := newResizeRig(t)
	reached, release := rig.blockAt(5 * testGiB)
	ctx, down := context.WithCancelCause(context.Background())
	done := make(chan api.DirectiveOutcome, 1)
	go func() { done <- rig.resize(ctx, "+4G", true) }()
	<-reached
	down(ErrShutdown)
	close(release)
	o := <-done
	if o.State != api.OutcomeFailed || !strings.Contains(o.Detail, "resumes by itself") {
		t.Errorf("outcome = %+v", o)
	}
	if !rig.recorded() || rig.size(t) <= 4*testGiB || rig.size(t) >= 8*testGiB {
		t.Fatalf("after the shutdown: recorded=%v size=%d, want the record and a part-grown file", rig.recorded(), rig.size(t))
	}
	if len(rig.shown) != 0 {
		t.Fatalf("the guest was shown %v by a fill that did not finish", rig.shown)
	}

	// The next start: a new agent reads the record, and its first launch asks about the disk.
	rig.extends = nil
	rig.attach(t, filepath.Dir(rig.rz.path))
	if rec, ok := rig.rz.pending(); !ok || rec.From != 4*testGiB || rec.To != 8*testGiB {
		t.Fatalf("the restarted agent read %+v, %v", rec, ok)
	}
	rig.cfg.cutBackHalfGrownDisk(rig.logf)()
	if got := rig.size(t); got != 4*testGiB {
		t.Fatalf("the launch would open a disk of %d bytes, not the 4 GiB the guest has always seen", got)
	}
	if !rig.rz.due(time.Now()) {
		t.Fatal("the resize is not due to resume")
	}
	if !rig.cfg.resumeResize(context.Background(), rig.guest, nil, rig.logf) {
		t.Fatal("the resume did not start")
	}
	if rig.size(t) != 8*testGiB || rig.recorded() || len(rig.shown) != 1 || rig.shown[0] != 8*testGiB {
		t.Errorf("after the resume: size=%d recorded=%v shown=%v", rig.size(t), rig.recorded(), rig.shown)
	}
	if rig.extends[0] != 4*testGiB+resizeChunk {
		t.Errorf("the resumed fill began at %d, not from the old size", rig.extends[0])
	}
}

// An agent restarted under a guest that kept running finds no launch to cut back for, and its
// resume carries the fill on from where the file is.
func TestStorageResizeResumesAFillWhereItStopped(t *testing.T) {
	rig := newResizeRig(t)
	if err := rig.rz.begin(resizeRecord{Kind: "grow", From: 4 * testGiB, To: 8 * testGiB}); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(rig.disk, 6*testGiB); err != nil {
		t.Fatal(err)
	}
	rig.attach(t, filepath.Dir(rig.rz.path))
	if !rig.cfg.resumeResize(context.Background(), rig.guest, nil, rig.logf) {
		t.Fatal("the resume did not start")
	}
	if rig.extends[0] != 6*testGiB+resizeChunk || rig.size(t) != 8*testGiB || rig.recorded() {
		t.Errorf("extends began at %d, size=%d recorded=%v", rig.extends[0], rig.size(t), rig.recorded())
	}
}

// ★ The cut before a launch is gated on a record and a length strictly between its two sizes:
// every other state, an unreadable length included, cuts nothing.
func TestCutBackHalfGrownDiskCutsOnlyAPartGrownFile(t *testing.T) {
	rec := resizeRecord{Kind: "grow", From: 4 * testGiB, To: 8 * testGiB}
	cases := []struct {
		name    string
		record  bool
		size    int64
		readErr error
		want    int64
	}{
		{"no record", false, 6 * testGiB, nil, 6 * testGiB},
		{"the old size", true, 4 * testGiB, nil, 4 * testGiB},
		{"one chunk in", true, 4*testGiB + resizeChunk, nil, 4 * testGiB},
		{"one chunk short", true, 8*testGiB - resizeChunk, nil, 4 * testGiB},
		{"the new size", true, 8 * testGiB, nil, 8 * testGiB},
		{"past the new size", true, 9 * testGiB, nil, 9 * testGiB},
		{"under the old size", true, 3 * testGiB, nil, 3 * testGiB},
		{"a length that cannot be read", true, 6 * testGiB, errors.New("input/output error"), 6 * testGiB},
	}
	for _, c := range cases {
		rig := newResizeRig(t)
		if c.record {
			if err := rig.rz.begin(rec); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Truncate(rig.disk, c.size); err != nil {
			t.Fatal(err)
		}
		if c.readErr != nil {
			rig.rz.fileLen = func(string) (int64, error) { return 0, c.readErr }
		}
		rig.cfg.cutBackHalfGrownDisk(rig.logf)()
		if got := rig.size(t); got != c.want {
			t.Errorf("%s: the disk is %d bytes after the launch's question, want %d", c.name, got, c.want)
		}
	}
	// A node with no resizer at all (a test's, a harness's) asks nothing.
	Config{DataDisk: "/nonexistent"}.cutBackHalfGrownDisk(func(string, ...any) {})()
}

// ★ A file already at its new size may have been shown to the guest by the run that filled it:
// the resume is past the point of no return from its first step, so a cancel is refused, nothing
// is cut, and the grow finishes without writing a byte.
func TestStorageResizeResumeOfAFullFileCannotBeCancelled(t *testing.T) {
	rig := newResizeRig(t)
	if err := rig.rz.begin(resizeRecord{Kind: "grow", From: 4 * testGiB, To: 8 * testGiB}); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(rig.disk, 8*testGiB); err != nil {
		t.Fatal(err)
	}
	rig.attach(t, filepath.Dir(rig.rz.path))
	if o := rig.cancel(); o.State != api.OutcomeFailed || !strings.Contains(o.Detail, "past the point") {
		t.Fatalf("cancel while it waits = %+v", o)
	}
	showing, release := make(chan struct{}), make(chan struct{})
	rig.rz.show = func(_ context.Context, size int64) error {
		close(showing)
		<-release
		rig.mu.Lock()
		rig.shown = append(rig.shown, size)
		rig.mu.Unlock()
		return nil
	}
	done := make(chan bool, 1)
	go func() { done <- rig.cfg.resumeResize(context.Background(), rig.guest, nil, rig.logf) }()
	<-showing
	if o := rig.cancel(); o.State != api.OutcomeFailed || !strings.Contains(o.Detail, "past the point") {
		t.Errorf("cancel while it runs = %+v", o)
	}
	close(release)
	<-done
	if len(rig.extends) != 0 || len(rig.cuts) != 0 || rig.size(t) != 8*testGiB || rig.recorded() {
		t.Errorf("extends=%v cuts=%v size=%d recorded=%v", rig.extends, rig.cuts, rig.size(t), rig.recorded())
	}
}

// A resize waiting to resume with its file short of the new size is cancelled on the spot: the
// file cut back, the record gone.
func TestStorageResizeCancelWhileItWaitsToResume(t *testing.T) {
	rig := newResizeRig(t)
	if err := rig.rz.begin(resizeRecord{Kind: "grow", From: 4 * testGiB, To: 8 * testGiB}); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(rig.disk, 6*testGiB); err != nil {
		t.Fatal(err)
	}
	rig.attach(t, filepath.Dir(rig.rz.path))
	if o := rig.cancel(); o.State != api.OutcomeDone {
		t.Errorf("cancel = %+v", o)
	}
	rig.untouched(t, "after the cancel")
}

// A guest that does not take the disk -- an error, or layers that are not the disk's size --
// leaves the grow recorded and past cancelling; the resume, a minute later, finishes it.
func TestStorageResizeFinishesWhenTheGuestDidNotTakeTheDisk(t *testing.T) {
	short := guestagent.VolumeGrown{Disk: 5 * testGiB, Data: 5*testGiB - 64<<20}
	for name, broke := range map[string]func(g *fakeVolumeGrower){
		"an error":                func(g *fakeVolumeGrower) { g.err = errors.New("the control channel closed") },
		"no filesystem mounted":   func(g *fakeVolumeGrower) { g.grown = &short },
		"a filesystem left short": func(g *fakeVolumeGrower) { s := short; s.Filesystem = 4 * testGiB; g.grown = &s },
		"a disk the guest sees smaller": func(g *fakeVolumeGrower) {
			g.grown = &guestagent.VolumeGrown{Disk: 4 * testGiB, Data: 4 * testGiB, Filesystem: 4 * testGiB}
		},
	} {
		rig := newResizeRig(t)
		broke(rig.guest)
		o := rig.resize(context.Background(), "+1G", true)
		if o.State != api.OutcomeFailed || !strings.Contains(o.Detail, "resumes by itself") {
			t.Errorf("%s: outcome = %+v", name, o)
		}
		if !rig.recorded() || rig.size(t) != 5*testGiB {
			t.Errorf("%s: recorded=%v size=%d", name, rig.recorded(), rig.size(t))
		}
		if o := rig.cancel(); o.State != api.OutcomeFailed || !strings.Contains(o.Detail, "past the point") {
			t.Errorf("%s: cancel = %+v", name, o)
		}
		if len(rig.cuts) != 0 {
			t.Errorf("%s: the file was cut: %v", name, rig.cuts)
		}
		if rig.rz.due(time.Now()) {
			t.Errorf("%s: the resume is due at once, not after %s", name, resizeRetry)
		}
		if !rig.rz.due(time.Now().Add(resizeRetry + time.Second)) {
			t.Errorf("%s: the resume is not due after %s", name, resizeRetry)
		}
		// A second resize is refused while this one waits.
		if o := rig.resize(context.Background(), "+1G", true); o.State != api.OutcomeFailed || !strings.Contains(o.Detail, "already in flight") {
			t.Errorf("%s: a second resize = %+v", name, o)
		}
		rig.guest.err, rig.guest.grown = nil, nil
		if !rig.cfg.resumeResize(context.Background(), rig.guest, nil, rig.logf) || rig.recorded() {
			t.Errorf("%s: the resume did not finish it (recorded=%v)", name, rig.recorded())
		}
	}
}

// A record that cannot be used is said and resumes nothing; one that can is the resize in flight.
func TestNewResizerReadsTheRecord(t *testing.T) {
	for name, raw := range map[string]string{
		"not JSON":          "{",
		"another kind":      `{"kind":"move","from":4,"to":2}`,
		"a shrink upward":   `{"kind":"shrink","from":2,"to":4}`,
		"a state unknown":   `{"kind":"shrink","from":4,"to":2,"state":"halfway"}`,
		"a grow in a state": `{"kind":"grow","from":2,"to":4,"state":"committed"}`,
		"sizes backwards":   `{"kind":"grow","from":8,"to":4}`,
		"no sizes":          `{"kind":"grow"}`,
	} {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, resizeRecordName), []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
		said := false
		rz := newResizer(dir, func(string, ...any) { said = true })
		if _, ok := rz.pending(); ok || !said {
			t.Errorf("%s: pending=%v said=%v", name, ok, said)
		}
	}
	dir := t.TempDir()
	if _, ok := newResizer(dir, func(string, ...any) {}).pending(); ok {
		t.Error("a node with no record has a resize in flight")
	}
	if _, ok := (*resizer)(nil).pending(); ok || (*resizer)(nil).due(time.Now()) {
		t.Error("a nil resizer has a resize in flight")
	}
}

// The resize is this machine's own to ask for: never the cloud's, never the guest's. It is an
// act, so the lane keeps it apart from every other; its cancel is not, or it could never reach
// the act it ends.
func TestStorageResizeDoorsAndLane(t *testing.T) {
	for _, kind := range []string{api.DirectiveStorageResize, api.DirectiveStorageResizeCancel} {
		if !localOnlyKinds[kind] {
			t.Errorf("%s is not local-only", kind)
		}
		if guestMayAsk(api.Directive{Kind: kind}) {
			t.Errorf("the guest may ask for %s", kind)
		}
	}
	if !offLoopActs[api.DirectiveStorageResize] {
		t.Error("the resize is not an act")
	}
	if offLoopActs[api.DirectiveStorageResizeCancel] || offLoopPulls[api.DirectiveStorageResizeCancel] {
		t.Error("the cancel leaves the loop, where the act it ends would hold it off")
	}
	if relaunchers[api.DirectiveStorageResize] {
		t.Error("the resize is listed as restarting the guest")
	}
}

// ★ A cancel that lands after the resize was recorded and before its fill began is honoured by
// the act, not lost: the fill ends as it starts, the disk is as it was, nothing is recorded.
// The same for a resume the loop has just claimed.
func TestStorageResizeCancelBeforeTheFillBegins(t *testing.T) {
	rec := resizeRecord{Kind: "grow", From: 4 * testGiB, To: 8 * testGiB}

	rig := newResizeRig(t)
	if err := rig.rz.begin(rec); err != nil { // the act, at its first step
		t.Fatal(err)
	}
	if o := rig.cancel(); o.State != api.OutcomeDone || !strings.Contains(o.Detail, "goes back") {
		t.Fatalf("cancel = %+v", o)
	}
	if _, err := rig.cfg.runResize(context.Background(), rig.guest, rec, rig.logf); err == nil || !strings.Contains(err.Error(), "cancelled") {
		t.Errorf("the act went on after the cancel: %v", err)
	}
	rig.untouched(t, "after a cancel before the fill")
	if len(rig.extends) != 0 {
		t.Errorf("the fill wrote %v after the cancel", rig.extends)
	}

	rig = newResizeRig(t)
	if err := rig.rz.begin(rec); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(rig.disk, 6*testGiB); err != nil {
		t.Fatal(err)
	}
	rig.attach(t, filepath.Dir(rig.rz.path))
	if _, ok := rig.rz.resume(); !ok { // the loop's claim, before the act's first step
		t.Fatal("the resume was not claimed")
	}
	if rig.rz.due(time.Now()) {
		t.Error("a resize being carried is due to be resumed again")
	}
	if o := rig.cancel(); o.State != api.OutcomeDone {
		t.Fatalf("cancel = %+v", o)
	}
	if _, err := rig.cfg.runResize(context.Background(), rig.guest, rec, rig.logf); err == nil || !strings.Contains(err.Error(), "cancelled") {
		t.Errorf("the resume went on after the cancel: %v", err)
	}
	rig.untouched(t, "after a cancel before the resumed fill")
}

// A fill waits for a launch: from the launch's question about the disk until the guest is
// launched, the file's length does not move, so the guest opens the disk the question left.
func TestStorageResizeFillWaitsForALaunch(t *testing.T) {
	rig := newResizeRig(t)
	if err := rig.rz.begin(resizeRecord{Kind: "grow", From: 4 * testGiB, To: 8 * testGiB}); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(rig.disk, 6*testGiB); err != nil {
		t.Fatal(err)
	}
	rig.attach(t, filepath.Dir(rig.rz.path))
	launched := rig.cfg.cutBackHalfGrownDisk(rig.logf)
	done := make(chan bool, 1)
	go func() { done <- rig.cfg.resumeResize(context.Background(), rig.guest, nil, rig.logf) }()
	time.Sleep(50 * time.Millisecond)
	if got := rig.size(t); got != 4*testGiB {
		t.Errorf("the disk is %d bytes while the guest is being launched, want the 4 GiB the question left", got)
	}
	launched()
	if !<-done || rig.size(t) != 8*testGiB || rig.recorded() {
		t.Errorf("after the launch: size %d, recorded %v", rig.size(t), rig.recorded())
	}
}
