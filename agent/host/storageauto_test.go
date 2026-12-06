package host

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"briard.io/agent/drbd"
	"briard.io/agent/guestagent"
	"briard.io/shared/api"
)

// The guest's free count, for the looks: free is what volume.free answers.
type fakeFree struct {
	free    int64
	freeErr error
	noFree  bool
	asked   int
}

func (f *fakeFree) SupportsVolumeFree() bool { return !f.noFree }

func (f *fakeFree) VolumeFree(context.Context) (int64, error) {
	f.asked++
	return f.free, f.freeErr
}

// autoGuest is a guest that grows its volume and answers the look.
type autoGuest struct {
	*fakeVolumeGrower
	*fakeFree
}

// autoRig is a resize rig whose volume is watched: the files tick's last reading says 3 GiB of
// room where the filesystem counted 5 free, so the tier holds 2 GiB back, and the tests say what
// the filesystem counts now.
type autoRig struct {
	*resizeRig
	g   autoGuest
	u   *filesTickScheduler
	a   *autoResizer
	now time.Time
}

func newAutoRig(t *testing.T) *autoRig {
	t.Helper()
	rig := newResizeRig(t)
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	return &autoRig{
		resizeRig: rig,
		g:         autoGuest{rig.guest, &fakeFree{}},
		u:         &filesTickScheduler{room: &guestagent.FilesTickReport{Room: 3 * testGiB, Free: 5 * testGiB}, roomAt: now},
		a:         &autoResizer{},
		now:       now,
	}
}

// look gives the loop's look a filesystem with this much room for a writer.
func (rig *autoRig) look(room int64) {
	rig.g.free = room + 2*testGiB
	rig.cfg.autoResize(context.Background(), rig.g, rig.u, rig.a, true, rig.now, rig.logf)
}

func (rig *autoRig) said(part string) bool {
	rig.mu.Lock()
	defer rig.mu.Unlock()
	for _, l := range rig.logs {
		if strings.Contains(l, part) {
			return true
		}
	}
	return false
}

// ★ A volume whose room has fallen under the line is grown, by how far it has fallen: 2 GiB
// under 2 GiB of room, 4 GiB under 1. On a volume whose files tier has a large target both lines
// rise with it, so the grow comes before the tier's valve.
func TestTheVolumeGrowsItselfByHowFarItsRoomHasFallen(t *testing.T) {
	half := testGiB / 2
	for _, tc := range []struct {
		name   string
		target int64
		room   int64
		grows  int64
	}{
		{"room to spare", 0, 2 * testGiB, 0},
		{"just under the line", 0, 2*testGiB - 1, 2 * testGiB},
		{"at the lower line", 0, testGiB, 2 * testGiB},
		{"under the lower line", 0, testGiB - 1, 4 * testGiB},
		{"past full", 0, -3 * testGiB, 4 * testGiB},
		{"a small tier's target changes nothing", 1e9, testGiB + half, 2 * testGiB},
		{"a large tier, room to spare", 5 * testGiB, 6 * testGiB, 0},
		{"a large tier, under its line", 5 * testGiB, 5*testGiB + half, 2 * testGiB},
		{"a large tier, under its valve's target", 5 * testGiB, 5*testGiB - 1, 4 * testGiB},
	} {
		rig := newAutoRig(t)
		rig.u.room.Target = tc.target
		rig.look(tc.room)
		if got := rig.size(t) - 4*testGiB; got != tc.grows {
			t.Errorf("%s: the volume grew by %d GiB, want %d", tc.name, got/testGiB, tc.grows/testGiB)
		}
		if rig.recorded() {
			t.Errorf("%s: a record outlived the look", tc.name)
		}
		if tc.grows != 0 && (len(rig.guest.calls) != 1 || rig.guest.calls[0] != 4*testGiB+tc.grows) {
			t.Errorf("%s: the guest was asked to grow %v", tc.name, rig.guest.calls)
		}
	}
}

// What is not looked at, or looked at and left: each leaves the disk as it was.
func TestTheVolumeIsLeftAloneWhenItCannotBeToldOrIsNotThisNodesToResize(t *testing.T) {
	for _, tc := range []struct {
		name    string
		arrange func(rig *autoRig)
		serving bool
		asked   int // how often the guest's free count was read
	}{
		{"a node that does not serve", func(*autoRig) {}, false, 0},
		{"a replicated volume", func(rig *autoRig) {
			rig.cfg.Resource = drbd.Resource{Peers: []drbd.Peer{{Name: "a", Disk: "/dev/x"}, {Name: "b", Disk: "/dev/x"}}}
		}, true, 0},
		{"no reading of the room yet", func(rig *autoRig) { rig.u.room = nil }, true, 0},
		{"a reading three ticks old", func(rig *autoRig) { rig.u.roomAt = rig.now.Add(-autoRoomAge - time.Second) }, true, 0},
		{"a resize in flight", func(rig *autoRig) {
			if err := rig.rz.begin(resizeRecord{Kind: "grow", From: 4 * testGiB, To: 6 * testGiB}); err != nil {
				panic(err)
			}
		}, true, 0},
		{"an act in flight", func(rig *autoRig) {
			rig.cfg.acts = newActLane()
			rig.cfg.acts.claim(api.DirectiveAppInstall)
		}, true, 0},
		{"a guest that cannot say", func(rig *autoRig) { rig.g.noFree = true }, true, 0},
		{"a guest that cannot grow", func(rig *autoRig) { rig.guest.unsupported = true }, true, 1},
		{"a disk that cannot be read", func(rig *autoRig) {
			rig.rz.fileLen = func(string) (int64, error) { return 0, errors.New("gone") }
		}, true, 1},
	} {
		rig := newAutoRig(t)
		tc.arrange(rig)
		rig.g.free = 2 * testGiB // no room at all
		rig.cfg.autoResize(context.Background(), rig.g, rig.u, rig.a, tc.serving, rig.now, rig.logf)
		if len(rig.extends) != 0 || len(rig.shown) != 0 || len(rig.guest.calls) != 0 {
			t.Errorf("%s: the fill ran %v, the guest was shown %v and asked %v", tc.name, rig.extends, rig.shown, rig.guest.calls)
		}
		if rig.g.asked != tc.asked {
			t.Errorf("%s: the free count was read %d times, want %d", tc.name, rig.g.asked, tc.asked)
		}
	}
}

// A free count that cannot be read is not acted on, and is asked for again a minute on, not on
// every cycle.
func TestAnUnreadableVolumeIsLookedAtAgainInAMinute(t *testing.T) {
	rig := newAutoRig(t)
	rig.g.freeErr = errors.New("not on btrfs")
	rig.look(0)
	rig.now = rig.now.Add(30 * time.Second)
	rig.look(0)
	if rig.g.asked != 1 || rig.size(t) != 4*testGiB {
		t.Fatalf("asked %d times, disk %d", rig.g.asked, rig.size(t))
	}
	rig.g.freeErr = nil
	rig.now = rig.now.Add(31 * time.Second)
	rig.look(0)
	if rig.size(t) != 8*testGiB {
		t.Errorf("the disk is %d bytes a minute on, want 8 GiB", rig.size(t))
	}
}

// The computer keeps 10 GiB of a grow nobody asked for: a step that does not fit takes what does,
// in whole GiB, and one that leaves under a GiB is not made, which is said once and not on
// every cycle. A free space that cannot be read gives nothing.
func TestTheVolumesOwnGrowLeavesTheComputerItsReserve(t *testing.T) {
	for _, tc := range []struct {
		name     string
		hostFree int64
		grows    int64
	}{
		{"room for the step", 14 * testGiB, 4 * testGiB},
		{"room for part of it", 13*testGiB + testGiB/2, 3 * testGiB},
		{"room for one", 11 * testGiB, testGiB},
		{"under a whole GiB", 11*testGiB - 1, 0},
		{"at the reserve", 10 * testGiB, 0},
		{"unreadable", 0, 0},
	} {
		rig := newAutoRig(t)
		rig.rz.free = func(string) int64 { return tc.hostFree }
		rig.look(0)
		if got := rig.size(t) - 4*testGiB; got != tc.grows {
			t.Errorf("%s: the volume grew by %d bytes, want %d GiB", tc.name, got, tc.grows/testGiB)
		}
		if tc.grows != 0 {
			continue
		}
		if !rig.said("is not grown") || rig.recorded() {
			t.Errorf("%s: said %v, recorded %t", tc.name, rig.logs, rig.recorded())
		}
		said := len(rig.logs)
		rig.now = rig.now.Add(2 * time.Minute)
		rig.look(0)
		if len(rig.logs) != said {
			t.Errorf("%s: said again two minutes on: %v", tc.name, rig.logs[said:])
		}
	}
}

// A grow that ends drops the reading it was decided on: the next is considered only on a tick's
// reading of the volume at its new size, which is also the tick that sets the caps from it.
func TestEachGrowWaitsForATickOfTheNewSize(t *testing.T) {
	rig := newAutoRig(t)
	ticks, n := &fakeFilesTick{}, &fakeNotifier{}
	rig.u.last = rig.now
	rig.look(0)
	if rig.size(t) != 8*testGiB {
		t.Fatalf("the disk is %d bytes", rig.size(t))
	}
	tick := func() {
		rig.now = rig.now.Add(5 * time.Second)
		rig.cfg.tickFiles(context.Background(), ticks, rig.u, true, rig.now, n, rig.logf)
		rig.look(0)
	}
	tick() // the tick the grow owes is started; its report is not in
	tick()
	if ticks.starts != 1 || rig.size(t) != 8*testGiB {
		t.Fatalf("starts %d, disk %d: a second grow on the first one's reading", ticks.starts, rig.size(t))
	}
	ticks.finish(guestagent.FilesTickReport{Room: 3 * testGiB, Free: 5 * testGiB})
	tick()
	if rig.size(t) != 12*testGiB {
		t.Errorf("the disk is %d bytes once the tick reported, want 12 GiB", rig.size(t))
	}
	// A report with no free count in it (a guest that does not read one) is no reading.
	tick()
	ticks.finish(guestagent.FilesTickReport{Room: 3 * testGiB})
	tick()
	tick()
	if rig.u.room != nil || rig.size(t) != 12*testGiB {
		t.Errorf("a report with no free count was taken as a reading (%+v); the disk is %d bytes", rig.u.room, rig.size(t))
	}
}

// A grow that could not finish stays the resize in flight, which resumes by itself, and the
// looks start nothing beside it.
func TestAGrowOfItsOwnThatStopsShortIsResumedNotRepeated(t *testing.T) {
	rig := newAutoRig(t)
	rig.guest.err = errors.New("pvresize: device busy")
	rig.look(0)
	if !rig.recorded() || rig.size(t) != 8*testGiB {
		t.Fatalf("recorded %t, disk %d", rig.recorded(), rig.size(t))
	}
	rig.now = rig.now.Add(2 * time.Minute)
	rig.look(0)
	if rig.size(t) != 8*testGiB || len(rig.guest.calls) != 1 {
		t.Errorf("a second grow beside the first: disk %d, guest asked %v", rig.size(t), rig.guest.calls)
	}
	rig.guest.err = nil
	if !rig.cfg.resumeResize(context.Background(), rig.guest, rig.logf) || rig.recorded() {
		t.Error("the grow did not resume to its end")
	}
}

// The grow is an act: it holds the lane while it runs, so nothing that restarts the guest or
// installs into it runs beside it.
func TestTheVolumesOwnGrowIsAnAct(t *testing.T) {
	rig := newAutoRig(t)
	rig.cfg.acts = newActLane()
	reached, release := make(chan struct{}), make(chan struct{})
	show := rig.rz.show
	rig.rz.show = func(ctx context.Context, size int64) error {
		close(reached)
		<-release
		return show(ctx, size)
	}
	rig.look(0)
	select {
	case <-reached:
	case <-time.After(5 * time.Second):
		t.Fatal("no grow was started")
	}
	if kind := rig.cfg.acts.kind(); kind != api.DirectiveStorageResize {
		t.Errorf("the lane holds %q while the volume grows", kind)
	}
	if _, ok := rig.cfg.acts.claim(api.DirectiveAppInstall); ok {
		t.Error("an install took the lane beside the grow")
	}
	close(release)
	for deadline := time.Now().Add(5 * time.Second); rig.cfg.acts.inFlight(); {
		if time.Now().After(deadline) {
			t.Fatal("the grow never left the lane")
		}
		time.Sleep(time.Millisecond)
	}
	if rig.size(t) != 8*testGiB || rig.recorded() {
		t.Errorf("disk %d, recorded %t", rig.size(t), rig.recorded())
	}
}

// A tick that was already running when a grow ended may have read the volume at the size it had:
// its report is no reading, and the tick the grow owes gives the next.
func TestATickThatRanThroughAGrowIsNoReading(t *testing.T) {
	rig := newAutoRig(t)
	ticks, n := &fakeFilesTick{}, &fakeNotifier{}
	tick := func() {
		rig.now = rig.now.Add(5 * time.Second)
		rig.cfg.tickFiles(context.Background(), ticks, rig.u, true, rig.now, n, rig.logf)
	}
	tick() // a tick in its turn, running
	rig.look(0)
	tick()
	ticks.finish(guestagent.FilesTickReport{Room: 3 * testGiB, Free: 5 * testGiB})
	tick()
	if rig.u.room != nil {
		t.Fatal("the report of a tick that ran through the grow was taken as a reading")
	}
	tick()
	ticks.finish(guestagent.FilesTickReport{Room: 7 * testGiB, Free: 9 * testGiB})
	tick()
	if rig.u.room == nil || rig.u.room.Room != 7*testGiB {
		t.Errorf("the owed tick's report was not taken: %+v", rig.u.room)
	}
}
