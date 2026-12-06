package host

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"briard.io/agent/drbd"
	"briard.io/agent/guestagent"
	"briard.io/agent/guestfirmware"
	"briard.io/shared/api"
)

// fakeShrink is the shrinking half of the test's guest: a filesystem on the rig's disk, whose
// layers stand 64 MiB under the disk as the growing half's do, taken down a step at a time.
type fakeShrink struct {
	disk     string // the data disk's file: the size the guest sees is its length
	noShrink bool

	smu   sync.Mutex
	fs    int64 // the filesystem's size; 0 until first asked, then the disk's less the layers
	used  int64 // what it holds
	steps []string

	// at runs when a step is asked for, before it does anything; an error is the step's answer.
	at func(ctx context.Context, step string) error
	// needs replaces what the backing step says the disk can be cut to.
	needs *int64
	// seen replaces the disk the cut step reports.
	seen *int64
}

const fakeLayers = 64 << 20

func (g *fakeShrink) SupportsVolumeShrink() bool { return !g.noShrink }

func (g *fakeShrink) setFilesystem(size int64) {
	g.smu.Lock()
	g.fs = size
	g.smu.Unlock()
}

func (g *fakeShrink) asked() []string {
	g.smu.Lock()
	defer g.smu.Unlock()
	return append([]string(nil), g.steps...)
}

func (g *fakeShrink) VolumeShrink(ctx context.Context, size int64, step string) (guestagent.VolumeShrunk, error) {
	fi, err := os.Stat(g.disk)
	if err != nil {
		return guestagent.VolumeShrunk{}, err
	}
	disk := fi.Size()
	g.smu.Lock()
	g.steps = append(g.steps, step)
	if g.fs == 0 {
		g.fs = disk - fakeLayers
	}
	at := g.at
	g.smu.Unlock()
	if at != nil {
		if err := at(ctx, step); err != nil {
			return guestagent.VolumeShrunk{}, err
		}
	}
	g.smu.Lock()
	defer g.smu.Unlock()
	r := guestagent.VolumeShrunk{Disk: disk, Target: size - fakeLayers}
	switch step {
	case guestagent.VolumeShrinkPlan:
		r.Free = g.fs - g.used
	case guestagent.VolumeShrinkFilesystem:
		if r.Target < g.used {
			return r, errors.New("volume.shrink: btrfs filesystem resize: ERROR: unable to resize: No space left on device")
		}
		g.fs = r.Target
	case guestagent.VolumeShrinkBacking:
		if g.fs > r.Target {
			return r, fmt.Errorf("volume.shrink: the filesystem is %d bytes, more than the %d this leaves its volume: nothing under it is cut", g.fs, r.Target)
		}
		r.Needs = size
		if g.needs != nil {
			r.Needs = *g.needs
		}
	case guestagent.VolumeShrinkCut:
		if disk != size {
			return r, fmt.Errorf("volume.shrink: the disk is %d bytes, not %d", disk, size)
		}
		r.Needs = size
		if g.seen != nil {
			r.Disk = *g.seen
		}
	}
	r.Data, r.Filesystem = r.Target, g.fs
	if step == guestagent.VolumeShrinkPlan || step == guestagent.VolumeShrinkFilesystem {
		r.Data = disk - fakeLayers
	}
	return r, nil
}

// onDisk is the record as a restart would read it.
func (rig *resizeRig) onDisk(t *testing.T) (resizeRecord, bool) {
	t.Helper()
	raw, err := os.ReadFile(rig.rz.path)
	if errors.Is(err, os.ErrNotExist) {
		return resizeRecord{}, false
	}
	var rec resizeRecord
	if err == nil {
		err = json.Unmarshal(raw, &rec)
	}
	if err != nil {
		t.Fatal(err)
	}
	return rec, true
}

// restart gives the node a new agent, which reads the record the last one left.
func (rig *resizeRig) restart(t *testing.T) {
	t.Helper()
	rig.attach(t, filepath.Dir(rig.rz.path))
}

// asIs fails the test unless the volume is the 4 GiB it was with nothing recorded: the disk never
// cut, and the filesystem its full size.
func (rig *resizeRig) asIs(t *testing.T, when string) {
	t.Helper()
	if got := rig.size(t); got != 4*testGiB {
		t.Errorf("%s: the disk is %d bytes, not the 4 GiB it was", when, got)
	}
	if rec, ok := rig.onDisk(t); ok {
		t.Errorf("%s: a resize is recorded: %+v", when, rec)
	}
	if _, ok := rig.rz.pending(); ok {
		t.Errorf("%s: a resize is in flight", when)
	}
	if len(rig.shown) != 0 || len(rig.cuts) != 0 || len(rig.extends) != 0 {
		t.Errorf("%s: shown %v, cut %v, extended %v", when, rig.shown, rig.cuts, rig.extends)
	}
	if fs := rig.guest.fs; fs != 0 && fs != 4*testGiB-fakeLayers {
		t.Errorf("%s: the filesystem is %d bytes, not the %d it was", when, fs, 4*testGiB-fakeLayers)
	}
	for _, s := range rig.guest.asked() {
		if s == guestagent.VolumeShrinkBacking || s == guestagent.VolumeShrinkCut {
			t.Errorf("%s: the guest was asked for %v", when, rig.guest.asked())
			break
		}
	}
}

func steps(s ...string) string { return strings.Join(s, " ") }

// ★ The shrink, end to end: recorded, the filesystem taken down, its point of no return recorded
// before the first cut, the layers cut, and the disk cut last, to the size the guest read.
func TestStorageResizeShrinks(t *testing.T) {
	rig := newResizeRig(t)
	var atBacking, atShow resizeRecord
	rig.guest.at = func(_ context.Context, step string) error {
		if step == guestagent.VolumeShrinkBacking {
			atBacking, _ = rig.onDisk(t)
			if len(rig.shown) != 0 || rig.size(t) != 4*testGiB {
				t.Errorf("the disk was cut before the layers on it: shown %v, size %d", rig.shown, rig.size(t))
			}
		}
		return nil
	}
	show := rig.rz.show
	rig.rz.show = func(ctx context.Context, size int64) error {
		atShow, _ = rig.onDisk(t)
		return show(ctx, size)
	}
	o := rig.resize(context.Background(), "-1G", true)
	if o.State != api.OutcomeDone || !strings.Contains(o.Detail, "shrank from 4.00 GB to 3.00 GB") {
		t.Fatalf("outcome = %+v", o)
	}
	want := steps(guestagent.VolumeShrinkPlan, guestagent.VolumeShrinkFilesystem, guestagent.VolumeShrinkBacking, guestagent.VolumeShrinkCut)
	if got := steps(rig.guest.asked()...); got != want {
		t.Errorf("the guest was asked for %q, want %q", got, want)
	}
	if atBacking.State != shrinkCommitted || atShow.State != shrinkCommitted {
		t.Errorf("the record said %q at the first cut and %q at the disk's, want committed at both", atBacking.State, atShow.State)
	}
	if rig.size(t) != 3*testGiB || len(rig.shown) != 1 || rig.shown[0] != 3*testGiB {
		t.Errorf("size = %d, shown = %v", rig.size(t), rig.shown)
	}
	if _, ok := rig.onDisk(t); ok || len(rig.cuts) != 0 || len(rig.extends) != 0 || len(rig.guest.calls) != 0 {
		t.Errorf("after the shrink: recorded=%v cuts=%v extends=%v grows=%v", ok, rig.cuts, rig.extends, rig.guest.calls)
	}
	// And it grows again.
	if o := rig.resize(context.Background(), "+1G", true); o.State != api.OutcomeDone || rig.size(t) != 4*testGiB {
		t.Errorf("a grow after the shrink: %+v, size %d", o, rig.size(t))
	}
}

func TestStorageResizeShrinkWithoutConfirmationChangesNothing(t *testing.T) {
	rig := newResizeRig(t)
	o := rig.resize(context.Background(), "-1G", false)
	if o.State != api.OutcomeDone || !strings.Contains(o.Detail, "would shrink the data volume from 4.00 GB to 3.00 GB") || !strings.Contains(o.Detail, "Nothing was changed") {
		t.Errorf("outcome = %+v", o)
	}
	if got := steps(rig.guest.asked()...); got != guestagent.VolumeShrinkPlan {
		t.Errorf("the guest was asked for %q", got)
	}
	rig.asIs(t, "unconfirmed")
}

// ★ What is refused is refused with nothing changed: under the floor, without twice what goes
// free, on a guest that cannot, or one whose answer does not match the disk.
func TestStorageResizeShrinkRefusals(t *testing.T) {
	goes := testGiB // the filesystem's step down for -1G: its layers stand the same under both sizes
	cases := []struct {
		name   string
		amount string
		setup  func(rig *resizeRig)
		want   string
	}{
		{"under the floor", "-4G", nil, "not shrunk under"},
		{"a byte under the floor", "-3G", func(rig *resizeRig) { _ = os.Truncate(rig.disk, 4*testGiB-1) }, "not shrunk under"},
		{"a byte short of twice what goes", "-1G", func(rig *resizeRig) { rig.guest.used = 4*testGiB - fakeLayers - 2*goes + 1 }, "not enough free space in the data volume"},
		{"a full volume", "-1G", func(rig *resizeRig) { rig.guest.used = 4*testGiB - fakeLayers }, "not enough free space in the data volume"},
		{"not whole GiB", "-1.5G", nil, "whole number of GiB"},
		{"a guest that cannot shrink", "-1G", func(rig *resizeRig) { rig.guest.noShrink = true }, "briard update -vm"},
		{"a guest that cannot grow it back", "-1G", func(rig *resizeRig) { rig.guest.unsupported = true }, "briard update -vm"},
		{"a guest that cannot say", "-1G", func(rig *resizeRig) {
			rig.guest.at = func(context.Context, string) error {
				return errors.New("volume.shrink: the data volume is not mounted")
			}
		}, "not mounted"},
		{"a replicated volume", "-1G", func(rig *resizeRig) {
			rig.cfg.Resource = drbd.Resource{Peers: []drbd.Peer{{Name: "a", Disk: "/dev/x"}, {Name: "b", Disk: "/dev/x"}}}
		}, "replicated"},
		{"a grow in flight", "-1G", func(rig *resizeRig) {
			_ = rig.rz.begin(resizeRecord{Kind: "grow", From: 4 * testGiB, To: 4 * testGiB})
			rig.rz.idle()
		}, "already in flight"},
	}
	for _, c := range cases {
		for _, confirm := range []bool{false, true} {
			rig := newResizeRig(t)
			if c.setup != nil {
				c.setup(rig)
			}
			before := rig.size(t)
			o := rig.resize(context.Background(), c.amount, confirm)
			if o.State != api.OutcomeFailed || !strings.Contains(o.Detail, c.want) {
				t.Errorf("%s (confirm=%v): outcome = %+v, want a refusal saying %q", c.name, confirm, o, c.want)
			}
			asked := steps(rig.guest.asked()...)
			if rig.size(t) != before || len(rig.shown) != 0 || len(rig.guest.calls) != 0 || (asked != "" && asked != guestagent.VolumeShrinkPlan) {
				t.Errorf("%s (confirm=%v): size %d, shown %v, grows %v, asked %q", c.name, confirm, rig.size(t), rig.shown, rig.guest.calls, asked)
			}
			if _, ok := rig.onDisk(t); ok && c.name != "a grow in flight" {
				t.Errorf("%s (confirm=%v): a resize is recorded", c.name, confirm)
			}
		}
	}
	// The edge, allowed: exactly twice what goes free.
	rig := newResizeRig(t)
	rig.guest.used = 4*testGiB - fakeLayers - 2*testGiB
	if o := rig.resize(context.Background(), "-1G", true); o.State != api.OutcomeDone || rig.size(t) != 3*testGiB {
		t.Errorf("-1G with exactly twice as much free: %+v, size %d", o, rig.size(t))
	}
}

// moving makes the guest's filesystem step wait, as one that has data to move does, until its
// request is ended or release is closed. reached closes when it waits.
func (rig *resizeRig) moving() (reached, release chan struct{}) {
	reached, release = make(chan struct{}), make(chan struct{})
	var once sync.Once
	rig.guest.at = func(ctx context.Context, step string) error {
		if step != guestagent.VolumeShrinkFilesystem {
			return nil
		}
		wait := false
		once.Do(func() { wait = true })
		if !wait {
			return nil
		}
		close(reached)
		select {
		case <-ctx.Done():
			// The channel's answer to a request the host ended: the guest killed what ran.
			return fmt.Errorf("volume.shrink: %w", context.Cause(ctx))
		case <-release:
			return nil
		}
	}
	return reached, release
}

// ★ A cancel while the filesystem moves ends the move and takes the shrink back: nothing under
// the filesystem was cut, the filesystem is read at its full size again, nothing is recorded.
func TestStorageResizeShrinkCancelDuringTheMove(t *testing.T) {
	rig := newResizeRig(t)
	reached, _ := rig.moving()
	done := make(chan api.DirectiveOutcome, 1)
	go func() { done <- rig.resize(context.Background(), "-1G", true) }()
	<-reached
	if o := rig.cancel(); o.State != api.OutcomeDone || !strings.Contains(o.Detail, "cancelled") || !strings.Contains(o.Detail, "4.00 GB") {
		t.Errorf("cancel = %+v", o)
	}
	o := <-done
	if o.State != api.OutcomeFailed || !strings.Contains(o.Detail, "not shrunk (cancelled)") || !strings.Contains(o.Detail, "as it was") {
		t.Errorf("the resize's outcome = %+v", o)
	}
	rig.asIs(t, "after a cancel")
	if len(rig.guest.calls) != 1 || rig.guest.calls[0] != 4*testGiB {
		t.Errorf("the filesystem was put back by %v, want one grow to the 4 GiB the disk is", rig.guest.calls)
	}
	if o := rig.cancel(); o.State != api.OutcomeFailed || !strings.Contains(o.Detail, "no resize") {
		t.Errorf("a second cancel = %+v", o)
	}
}

// ★ A cancel accepted as the move ends is still honoured: the filesystem, at its new size, is
// grown back, and no layer under it is cut.
func TestStorageResizeShrinkCancelAsTheMoveEnds(t *testing.T) {
	rig := newResizeRig(t)
	var cancelled api.DirectiveOutcome
	rig.guest.at = func(_ context.Context, step string) error {
		if step == guestagent.VolumeShrinkFilesystem {
			rig.rz.mu.Lock()
			rig.rz.stop = nil // the cancel finds a move it has nothing to end: it finished
			rig.rz.mu.Unlock()
			cancelled = rig.cancel()
		}
		return nil
	}
	o := rig.resize(context.Background(), "-1G", true)
	if cancelled.State != api.OutcomeDone {
		t.Errorf("cancel = %+v", cancelled)
	}
	if o.State != api.OutcomeFailed || !strings.Contains(o.Detail, "as it was") {
		t.Errorf("the resize's outcome = %+v", o)
	}
	rig.asIs(t, "after a cancel as the move ended")
	if len(rig.guest.calls) != 1 {
		t.Errorf("the filesystem was put back by %v", rig.guest.calls)
	}
}

// ★ From the first cut a cancel is refused, and the shrink finishes.
func TestStorageResizeShrinkCancelIsRefusedPastThePointOfNoReturn(t *testing.T) {
	rig := newResizeRig(t)
	var cancelled api.DirectiveOutcome
	rig.guest.at = func(_ context.Context, step string) error {
		if step == guestagent.VolumeShrinkBacking {
			cancelled = rig.cancel()
		}
		return nil
	}
	o := rig.resize(context.Background(), "-1G", true)
	if cancelled.State != api.OutcomeFailed || !strings.Contains(cancelled.Detail, "past the point") {
		t.Errorf("cancel = %+v", cancelled)
	}
	if o.State != api.OutcomeDone || rig.size(t) != 3*testGiB || len(rig.guest.calls) != 0 {
		t.Errorf("the resize's outcome = %+v, size %d, grows %v", o, rig.size(t), rig.guest.calls)
	}
}

// A filesystem that does not go down to the size is the guest's to refuse, and the shrink goes
// back with its reason.
func TestStorageResizeShrinkTheFilesystemRefuses(t *testing.T) {
	rig := newResizeRig(t)
	rig.guest.at = func(_ context.Context, step string) error {
		if step == guestagent.VolumeShrinkFilesystem {
			return errors.New("volume.shrink: btrfs filesystem resize: ERROR: unable to resize: No space left on device")
		}
		return nil
	}
	o := rig.resize(context.Background(), "-1G", true)
	if o.State != api.OutcomeFailed || !strings.Contains(o.Detail, "not shrunk") || !strings.Contains(o.Detail, "No space left") || !strings.Contains(o.Detail, "as it was") {
		t.Errorf("outcome = %+v", o)
	}
	rig.asIs(t, "after the filesystem refused")
}

// ★ A shutdown, or a VM that goes away, while the filesystem moves leaves the shrink recorded as
// it was; the next launch cuts nothing off the disk's file; the resume finishes it.
func TestStorageResizeShrinkSurvivesAnInterruptedMove(t *testing.T) {
	for name, interrupt := range map[string]func(rig *resizeRig, down context.CancelCauseFunc){
		"a shutdown": func(rig *resizeRig, down context.CancelCauseFunc) { down(ErrShutdown) },
		"a VM that went away": func(rig *resizeRig, _ context.CancelCauseFunc) {
			rig.guest.smu.Lock()
			rig.guest.at = func(context.Context, string) error { return guestfirmware.ErrChannelDown }
			rig.guest.smu.Unlock()
		},
	} {
		rig := newResizeRig(t)
		ctx, down := context.WithCancelCause(context.Background())
		var done chan api.DirectiveOutcome
		if name == "a shutdown" {
			reached, _ := rig.moving()
			done = make(chan api.DirectiveOutcome, 1)
			go func() { done <- rig.resize(ctx, "-1G", true) }()
			<-reached
			interrupt(rig, down)
		} else {
			// The plan is answered, and the channel is down from the step after it.
			rig.guest.at = func(_ context.Context, step string) error {
				if step == guestagent.VolumeShrinkPlan {
					return nil
				}
				return guestfirmware.ErrChannelDown
			}
			done = make(chan api.DirectiveOutcome, 1)
			done <- rig.resize(ctx, "-1G", true)
		}
		o := <-done
		down(nil)
		if o.State != api.OutcomeFailed || !strings.Contains(o.Detail, "resumes by itself") {
			t.Errorf("%s: outcome = %+v", name, o)
		}
		if rec, ok := rig.onDisk(t); !ok || rec.Kind != "shrink" || rec.State != "" || rig.size(t) != 4*testGiB || len(rig.guest.calls) != 0 {
			t.Fatalf("%s: record %+v (%v), size %d, grows %v: want the shrink recorded as begun and nothing put back", name, rec, ok, rig.size(t), rig.guest.calls)
		}

		rig.guest.at = nil
		rig.restart(t)
		rig.cfg.cutBackHalfGrownDisk(rig.logf)()
		if rig.size(t) != 4*testGiB || len(rig.cuts) != 0 {
			t.Fatalf("%s: the launch cut the disk of a shrink: size %d, cuts %v", name, rig.size(t), rig.cuts)
		}
		if !rig.rz.due(time.Now()) || !rig.cfg.resumeResize(context.Background(), rig.guest, nil, rig.logf) {
			t.Fatalf("%s: the resume did not start", name)
		}
		if _, ok := rig.onDisk(t); ok || rig.size(t) != 3*testGiB || len(rig.shown) != 1 {
			t.Errorf("%s: after the resume: recorded=%v size=%d shown=%v", name, ok, rig.size(t), rig.shown)
		}
	}
}

// ★ A restart reads where the shrink stood. Committed, it goes on from the cuts, never asks the
// filesystem to move again, and refuses a cancel; cancelled, it goes back and asks for no step
// down at all; whatever length the file has, a launch cuts nothing off it.
func TestStorageResizeShrinkResumesFromItsRecord(t *testing.T) {
	// Committed, the filesystem already down, in each place the cuts can have stopped: before
	// the disk's, and after it.
	for _, cut := range []bool{false, true} {
		rig := newResizeRig(t)
		rig.guest.setFilesystem(3*testGiB - fakeLayers)
		if err := rig.rz.write(resizeRecord{Kind: "shrink", From: 4 * testGiB, To: 3 * testGiB, State: shrinkCommitted}); err != nil {
			t.Fatal(err)
		}
		if cut {
			_ = os.Truncate(rig.disk, 3*testGiB)
		}
		rig.restart(t)
		rig.cfg.cutBackHalfGrownDisk(rig.logf)()
		if o := rig.cancel(); o.State != api.OutcomeFailed || !strings.Contains(o.Detail, "past the point") {
			t.Errorf("cut=%v: a cancel of a committed shrink = %+v", cut, o)
		}
		if !rig.cfg.resumeResize(context.Background(), rig.guest, nil, rig.logf) {
			t.Fatalf("cut=%v: the resume did not start", cut)
		}
		if got, want := steps(rig.guest.asked()...), steps(guestagent.VolumeShrinkBacking, guestagent.VolumeShrinkCut); got != want {
			t.Errorf("cut=%v: the guest was asked for %q, want %q", cut, got, want)
		}
		if _, ok := rig.onDisk(t); ok || rig.size(t) != 3*testGiB || len(rig.cuts) != 0 || len(rig.guest.calls) != 0 {
			t.Errorf("cut=%v: recorded=%v size=%d cuts=%v grows=%v", cut, ok, rig.size(t), rig.cuts, rig.guest.calls)
		}
	}

	// Cancelled and not yet put back.
	rig := newResizeRig(t)
	rig.guest.setFilesystem(3*testGiB - fakeLayers)
	if err := rig.rz.write(resizeRecord{Kind: "shrink", From: 4 * testGiB, To: 3 * testGiB, State: shrinkCancelled}); err != nil {
		t.Fatal(err)
	}
	rig.restart(t)
	rig.cfg.cutBackHalfGrownDisk(rig.logf)()
	if !rig.rz.due(time.Now()) || !rig.cfg.resumeResize(context.Background(), rig.guest, nil, rig.logf) {
		t.Fatal("the resume of a cancelled shrink did not start")
	}
	if got := steps(rig.guest.asked()...); got != "" {
		t.Errorf("a cancelled shrink asked the guest for %q", got)
	}
	rig.asIs(t, "after a cancelled shrink was resumed")
	if len(rig.guest.calls) != 1 || rig.guest.calls[0] != 4*testGiB {
		t.Errorf("grows = %v", rig.guest.calls)
	}
}

// A cancel of a shrink that waits to resume is recorded, so a restart reads it too, and the
// shrink is due at once to go back.
func TestStorageResizeShrinkCancelWhileItWaitsToResume(t *testing.T) {
	rig := newResizeRig(t)
	if err := rig.rz.write(resizeRecord{Kind: "shrink", From: 4 * testGiB, To: 3 * testGiB}); err != nil {
		t.Fatal(err)
	}
	rig.restart(t)
	rig.rz.idle() // it tried, and waits a minute
	if rig.rz.due(time.Now()) {
		t.Fatal("a shrink that just stopped short is due at once: the test proves nothing")
	}
	if o := rig.cancel(); o.State != api.OutcomeDone {
		t.Errorf("cancel = %+v", o)
	}
	if rec, ok := rig.onDisk(t); !ok || rec.State != shrinkCancelled {
		t.Errorf("the record after the cancel: %+v (%v)", rec, ok)
	}
	if !rig.rz.due(time.Now()) {
		t.Error("the cancelled shrink is not due")
	}
	rig.restart(t) // and a restart in between changes nothing
	if !rig.cfg.resumeResize(context.Background(), rig.guest, nil, rig.logf) {
		t.Fatal("the resume did not start")
	}
	rig.asIs(t, "after the cancel")
	if got := steps(rig.guest.asked()...); got != "" {
		t.Errorf("the guest was asked for %q", got)
	}
}

// ★ The disk is cut only on the guest's own read that its layers fit under the cut, and the
// shrink ends only on the file's length and the guest's read of the disk it then sees. Short of
// any of them it stays recorded, past cancelling, and the resume finishes it.
func TestStorageResizeShrinkCutsTheDiskOnlyOnTheGuestsRead(t *testing.T) {
	over, zero, wrong := 3*testGiB+1, int64(0), 4*testGiB
	cases := []struct {
		name    string
		setup   func(rig *resizeRig)
		wantCut bool // the disk's file is cut by the first run
	}{
		{"layers a byte past the cut", func(rig *resizeRig) { rig.guest.needs = &over }, false},
		{"an answer that names no size", func(rig *resizeRig) { rig.guest.needs = &zero }, false},
		{"layers that were not cut", func(rig *resizeRig) {
			rig.guest.at = func(_ context.Context, step string) error {
				if step == guestagent.VolumeShrinkBacking {
					return errors.New("volume.shrink: pvresize: cannot resize")
				}
				return nil
			}
		}, false},
		{"a disk that was not cut", func(rig *resizeRig) {
			rig.rz.show = func(context.Context, int64) error { return nil }
		}, false},
		{"a disk that could not be cut", func(rig *resizeRig) {
			rig.rz.show = func(context.Context, int64) error { return errors.New("qmp: no such device") }
		}, false},
		{"a file whose length cannot be read after the cut", func(rig *resizeRig) {
			show := rig.rz.show
			rig.rz.show = func(ctx context.Context, size int64) error {
				rig.rz.fileLen = func(string) (int64, error) { return 0, errors.New("input/output error") }
				return show(ctx, size)
			}
		}, true},
		{"a file of another length after the cut", func(rig *resizeRig) {
			show := rig.rz.show
			rig.rz.show = func(ctx context.Context, size int64) error {
				rig.rz.fileLen = func(string) (int64, error) { return size + 4096, nil }
				return show(ctx, size)
			}
		}, true},
		{"a guest that sees another disk", func(rig *resizeRig) { rig.guest.seen = &wrong }, true},
	}
	for _, c := range cases {
		rig := newResizeRig(t)
		c.setup(rig)
		o := rig.resize(context.Background(), "-1G", true)
		if o.State != api.OutcomeFailed || !strings.Contains(o.Detail, "resumes by itself") {
			t.Errorf("%s: outcome = %+v", c.name, o)
		}
		if got := rig.size(t) == 3*testGiB; got != c.wantCut {
			t.Errorf("%s: the disk is %d bytes after the first run", c.name, rig.size(t))
		}
		if rec, ok := rig.onDisk(t); !ok || rec.State != shrinkCommitted {
			t.Errorf("%s: the record is %+v (%v), want the shrink committed", c.name, rec, ok)
		}
		if len(rig.guest.calls) != 0 {
			t.Errorf("%s: a shrink past its first cut was grown back: %v", c.name, rig.guest.calls)
		}
		if o := rig.cancel(); o.State != api.OutcomeFailed {
			t.Errorf("%s: cancel = %+v", c.name, o)
		}
		rig.guest.needs, rig.guest.seen, rig.guest.at = nil, nil, nil
		rig.restart(t)
		if !rig.cfg.resumeResize(context.Background(), rig.guest, nil, rig.logf) {
			t.Fatalf("%s: the resume did not start", c.name)
		}
		if _, ok := rig.onDisk(t); ok || rig.size(t) != 3*testGiB {
			t.Errorf("%s: after the resume: recorded=%v size=%d", c.name, ok, rig.size(t))
		}
	}
}

// A shrink that cannot be put back stays recorded as cancelled, and is put back by the resume.
func TestStorageResizeShrinkThatCannotBePutBackIsTriedAgain(t *testing.T) {
	rig := newResizeRig(t)
	reached, _ := rig.moving()
	rig.guest.err = errors.New("volume.grow: the channel went away")
	done := make(chan api.DirectiveOutcome, 1)
	go func() { done <- rig.resize(context.Background(), "-1G", true) }()
	<-reached
	rig.cancel()
	o := <-done
	if o.State != api.OutcomeFailed || !strings.Contains(o.Detail, "tried again by itself") {
		t.Errorf("outcome = %+v", o)
	}
	if rec, ok := rig.onDisk(t); !ok || rec.State != shrinkCancelled {
		t.Fatalf("the record is %+v (%v)", rec, ok)
	}
	rig.guest.err = nil
	rig.restart(t)
	if !rig.cfg.resumeResize(context.Background(), rig.guest, nil, rig.logf) {
		t.Fatal("the resume did not start")
	}
	rig.asIs(t, "after the second try")
}

// A record the shrink cannot write stops it short of the step the record stands for: no cut
// without its point of no return on disk, no cancel accepted that a restart would not read.
func TestStorageResizeShrinkRecordsBeforeItActs(t *testing.T) {
	// The directory the record lives in goes away under a running shrink.
	rig := newResizeRig(t)
	rig.guest.at = func(_ context.Context, step string) error {
		if step == guestagent.VolumeShrinkFilesystem {
			dir := filepath.Dir(rig.rz.path)
			_ = os.RemoveAll(dir)
			return os.WriteFile(dir, nil, 0o600) // a file where the directory was: nothing is written under it
		}
		return nil
	}
	o := rig.resize(context.Background(), "-1G", true)
	if o.State != api.OutcomeFailed || !strings.Contains(o.Detail, "could not be recorded") {
		t.Errorf("outcome = %+v", o)
	}
	for _, s := range rig.guest.asked() {
		if s == guestagent.VolumeShrinkBacking {
			t.Errorf("the layers were cut with no record of it: %v", rig.guest.asked())
		}
	}
	if rig.size(t) != 4*testGiB || len(rig.shown) != 0 {
		t.Errorf("size %d, shown %v", rig.size(t), rig.shown)
	}
	if o := rig.cancel(); o.State != api.OutcomeFailed || !strings.Contains(o.Detail, "recording it") {
		t.Errorf("a cancel that cannot be recorded = %+v", o)
	}
}

// A shrink record never cuts the disk's file before a launch, whatever its length.
func TestCutBackHalfGrownDiskLeavesAShrinkAlone(t *testing.T) {
	for _, state := range []string{"", shrinkCommitted, shrinkCancelled} {
		for _, size := range []int64{8 * testGiB, 6 * testGiB, 4 * testGiB, 3 * testGiB} {
			rig := newResizeRig(t)
			if err := rig.rz.write(resizeRecord{Kind: "shrink", From: 8 * testGiB, To: 4 * testGiB, State: state}); err != nil {
				t.Fatal(err)
			}
			rig.restart(t)
			if err := os.Truncate(rig.disk, size); err != nil {
				t.Fatal(err)
			}
			rig.cfg.cutBackHalfGrownDisk(rig.logf)()
			if rig.size(t) != size || len(rig.cuts) != 0 {
				t.Errorf("state %q, %d bytes: the launch left %d, cuts %v", state, size, rig.size(t), rig.cuts)
			}
		}
	}
}

func TestParseResizeAmount(t *testing.T) {
	for in, want := range map[string]int64{"+16G": 16 * testGiB, "-4G": -4 * testGiB, "+1G": testGiB} {
		if got, err := parseResizeAmount(in); err != nil || got != want {
			t.Errorf("%q = %d, %v; want %d", in, got, err, want)
		}
	}
	for _, in := range []string{"", "4G", "-", "+", "-0G", "+0G", "-1.5G", "--4G", "-4M", "G"} {
		if got, err := parseResizeAmount(in); err == nil {
			t.Errorf("%q = %d, want an error", in, got)
		}
	}
}
