package host

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"briard.io/agent/drbd"
	"briard.io/agent/guestagent"
	"briard.io/shared/api"
	"briard.io/shared/notify"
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
	b   *backupScheduler
	a   *autoResizer
	n   *fakeNotifier
	now time.Time
}

// last is the newest alert the looks fired about key.
func (rig *autoRig) last(key string) (notify.Alert, bool) {
	for i := len(rig.n.alerts) - 1; i >= 0; i-- {
		if rig.n.alerts[i].Key == key {
			return rig.n.alerts[i], true
		}
	}
	return notify.Alert{}, false
}

func newAutoRig(t *testing.T) *autoRig {
	t.Helper()
	rig := newResizeRig(t)
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	return &autoRig{
		resizeRig: rig,
		g:         autoGuest{rig.guest, &fakeFree{}},
		u:         &filesTickScheduler{room: &guestagent.FilesTickReport{Room: 3 * testGiB, Free: count(5 * testGiB)}, roomAt: now},
		b:         &backupScheduler{loc: time.UTC},
		a:         &autoResizer{},
		n:         &fakeNotifier{},
		now:       now,
	}
}

func count(n int64) *int64 { return &n }

// look gives the loop's look a filesystem with this much room for a writer.
func (rig *autoRig) look(room int64) {
	rig.g.free = room + 2*testGiB
	rig.cfg.autoResize(context.Background(), rig.g, rig.u, rig.b, rig.a, true, rig.now, rig.n, rig.logf)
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
		rig.cfg.autoResize(context.Background(), rig.g, rig.u, rig.b, rig.a, tc.serving, rig.now, rig.n, rig.logf)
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
		if al, ok := rig.last("storage-cannot-grow"); !ok || al.Kind != notify.Open || al.Severity != notify.Warning || rig.recorded() {
			t.Errorf("%s: the condition is %+v, recorded %t", tc.name, al, rig.recorded())
		}
		// It is asked again a minute on, not on every cycle.
		fired := len(rig.n.alerts)
		rig.now = rig.now.Add(30 * time.Second)
		rig.look(0)
		if len(rig.n.alerts) != fired || rig.g.asked != 1 {
			t.Errorf("%s: looked at again 30 s on: %v", tc.name, rig.n.alerts[fired:])
		}
	}
}

// ★ What the node did by itself is in the alert record: an event for each resize, with the sizes
// and what the computer has left, and nothing where nothing was done.
func TestEachResizeOfItsOwnIsAnEvent(t *testing.T) {
	rig := newAutoRig(t)
	rig.cfg.Node = "anchor-a"
	rig.look(3 * testGiB)
	if _, ok := rig.last("storage-resized"); ok {
		t.Fatalf("an event with nothing resized: %+v", rig.n.alerts)
	}
	rig.rz.free = func(string) int64 { return 100 * testGiB }
	rig.look(0)
	al, ok := rig.last("storage-resized")
	if !ok || al.Kind != notify.Event || al.Severity != notify.Info || !strings.Contains(al.Title, "grew") {
		t.Fatalf("the grow\x27s event is %+v", al)
	}
	for _, part := range []string{"anchor-a", gb(4 * testGiB), gb(8 * testGiB), "100.00 GB free"} {
		if !strings.Contains(al.Body, part) {
			t.Errorf("the grow\x27s event does not say %q: %s", part, al.Body)
		}
	}

	rig = newAutoRig(t)
	rig.night(t, 60)
	rig.look(12 * testGiB)
	al, ok = rig.last("storage-resized")
	if !ok || al.Kind != notify.Event || !strings.Contains(al.Title, "shrank") ||
		!strings.Contains(al.Body, gb(60*testGiB)) || !strings.Contains(al.Body, gb(58*testGiB)) {
		t.Errorf("the shrink\x27s event is %+v", al)
	}

	// A resize that did not end says nothing: it is not done.
	rig = newAutoRig(t)
	rig.guest.err = errors.New("pvresize: device busy")
	rig.look(0)
	if _, ok := rig.last("storage-resized"); ok {
		t.Errorf("an event for a grow that stopped short: %+v", rig.n.alerts)
	}
}

// ★ A volume short of room on a computer that cannot give it more is a condition, open until
// either changes: the computer has room for a grow again, or the volume has room without one.
func TestAVolumeThatCannotGrowIsAConditionUntilEitherChanges(t *testing.T) {
	open := func(rig *autoRig) *autoRig {
		rig.rz.free = func(string) int64 { return 10 * testGiB }
		rig.look(testGiB)
		al, ok := rig.last("storage-cannot-grow")
		if !ok || al.Kind != notify.Open || !strings.Contains(al.Body, gb(testGiB)) || !strings.Contains(al.Body, gb(10*testGiB)) {
			t.Fatalf("the condition is %+v", al)
		}
		rig.now = rig.now.Add(2 * time.Minute)
		rig.u.roomAt = rig.now
		return rig
	}

	rig := open(newAutoRig(t))
	rig.rz.free = func(string) int64 { return 20 * testGiB }
	rig.look(testGiB)
	if al, _ := rig.last("storage-cannot-grow"); al.Kind != notify.Resolved || rig.size(t) != 6*testGiB {
		t.Errorf("room on the computer again: the condition is %+v, the disk %d bytes", al, rig.size(t))
	}

	rig = open(newAutoRig(t))
	rig.look(3 * testGiB)
	if al, _ := rig.last("storage-cannot-grow"); al.Kind != notify.Resolved || rig.size(t) != 4*testGiB {
		t.Errorf("room in the volume again: the condition is %+v, the disk %d bytes", al, rig.size(t))
	}

	// Still short and still no room: still open, and said again for the record to weigh.
	rig = open(newAutoRig(t))
	rig.look(testGiB / 2)
	if al, _ := rig.last("storage-cannot-grow"); al.Kind != notify.Open {
		t.Errorf("nothing changed: the condition is %+v", al)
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
		tickCycle(context.Background(), rig.cfg, ticks, rig.u, true, rig.now, n, rig.logf)
		rig.look(0)
	}
	tick() // the tick the grow owes is started; its report is not in
	tick()
	if ticks.starts != 1 || rig.size(t) != 8*testGiB {
		t.Fatalf("starts %d, disk %d: a second grow on the first one's reading", ticks.starts, rig.size(t))
	}
	ticks.finish(guestagent.FilesTickReport{Room: 3 * testGiB, Free: count(5 * testGiB)})
	tick()
	if rig.size(t) != 12*testGiB {
		t.Errorf("the disk is %d bytes once the tick reported, want 12 GiB", rig.size(t))
	}
	// A full volume's report is a reading like any other: nothing free is a count.
	tick()
	ticks.finish(guestagent.FilesTickReport{Room: -2 * testGiB, Free: count(0)})
	tick()
	if rig.u.room == nil || rig.u.room.Room != -2*testGiB || rig.size(t) != 16*testGiB {
		t.Fatalf("the report of a volume with nothing free was not taken and acted on: %+v, disk %d", rig.u.room, rig.size(t))
	}
	// A report with no free count in it (a guest that does not read one) is no reading.
	tick()
	ticks.finish(guestagent.FilesTickReport{Room: 3 * testGiB})
	tick()
	tick()
	if rig.u.room != nil || rig.size(t) != 16*testGiB {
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
	if got := rig.events(); len(got) != 0 {
		t.Errorf("a grow that stopped short is already an event: %+v", got)
	}
	rig.guest.err = nil
	if !rig.cfg.resumeResize(context.Background(), rig.guest, rig.n, rig.logf) || rig.recorded() {
		t.Error("the grow did not resume to its end")
	}
	if got := rig.events(); len(got) != 1 || !strings.Contains(got[0].Body, "grew it from "+gb(4*testGiB)+" to "+gb(8*testGiB)) {
		t.Errorf("the resumed grow ended in %+v, want its one event", got)
	}
}

// events is every event the rig's node wrote about a resize of its own.
func (rig *autoRig) events() []notify.Alert {
	var out []notify.Alert
	for _, al := range rig.n.alerts {
		if al.Key == "storage-resized" {
			out = append(out, al)
		}
	}
	return out
}

// ★ A resize the node began by itself and a restart interrupted ends in the event it would have
// ended in: the record says whose it is, and is read back from its file. A command's resize
// has its answer and no event, and neither has a shrink that was taken back.
func TestAResizeOfItsOwnThatARestartInterruptsEndsInItsEvent(t *testing.T) {
	for _, tc := range []struct {
		name string
		rec  resizeRecord
		want string // what the one event says, or "" for none
	}{
		{"its own grow", resizeRecord{Kind: "grow", From: 4 * testGiB, To: 8 * testGiB, Own: true}, "grew it from " + gb(4*testGiB) + " to " + gb(8*testGiB)},
		{"a command's grow", resizeRecord{Kind: "grow", From: 4 * testGiB, To: 8 * testGiB}, ""},
		{"its own shrink", resizeRecord{Kind: "shrink", From: 4 * testGiB, To: 3 * testGiB, State: shrinkCommitted, Own: true}, "shrank it from " + gb(4*testGiB) + " to " + gb(3*testGiB)},
		{"a command's shrink", resizeRecord{Kind: "shrink", From: 4 * testGiB, To: 3 * testGiB, State: shrinkCommitted}, ""},
		{"its own shrink, taken back", resizeRecord{Kind: "shrink", From: 4 * testGiB, To: 3 * testGiB, State: shrinkCancelled, Own: true}, ""},
	} {
		rig := newAutoRig(t)
		if tc.rec.Kind == "shrink" {
			rig.guest.setFilesystem(3*testGiB - fakeLayers)
		}
		if err := rig.rz.write(tc.rec); err != nil {
			t.Fatal(err)
		}
		rig.restart(t)
		rig.cfg.cutBackHalfGrownDisk(rig.logf)()
		if !rig.cfg.resumeResize(context.Background(), rig.guest, rig.n, rig.logf) || rig.recorded() {
			t.Fatalf("%s: the resume did not run to its end", tc.name)
		}
		got := rig.events()
		switch {
		case tc.want == "" && len(got) != 0:
			t.Errorf("%s: resumed, it wrote %+v, want no event", tc.name, got)
		case tc.want != "" && (len(got) != 1 || !strings.Contains(got[0].Body, tc.want)):
			t.Errorf("%s: resumed, it wrote %+v, want one event saying %q", tc.name, got, tc.want)
		}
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
		tickCycle(context.Background(), rig.cfg, ticks, rig.u, true, rig.now, n, rig.logf)
	}
	tick() // a tick in its turn, running
	rig.look(0)
	tick()
	ticks.finish(guestagent.FilesTickReport{Room: 3 * testGiB, Free: count(5 * testGiB)})
	tick()
	if rig.u.room != nil {
		t.Fatal("the report of a tick that ran through the grow was taken as a reading")
	}
	tick()
	ticks.finish(guestagent.FilesTickReport{Room: 7 * testGiB, Free: count(9 * testGiB)})
	tick()
	if rig.u.room == nil || rig.u.room.Room != 7*testGiB {
		t.Errorf("the owed tick's report was not taken: %+v", rig.u.room)
	}
}

// night makes the rig a volume of this many GiB at ten past two, tonight's backup behind it.
func (rig *autoRig) night(t *testing.T, diskGiB int64) {
	t.Helper()
	if err := os.Truncate(rig.disk, diskGiB*testGiB); err != nil {
		t.Fatal(err)
	}
	rig.cfg.DataSize = "4G"
	rig.now = time.Date(2026, 12, 7, 2, 10, 0, 0, time.UTC)
	rig.u.roomAt = rig.now
	rig.b.done = "2026-12-07"
}

// ★ At night a volume with room to spare gives a quarter of it back, in whole GiB: what is past
// the room a grow leaves, once that is more than 4 GiB. Both lines rise with a large tier's.
func TestTheVolumeShrinksAtNightByAQuarterOfItsSpareRoom(t *testing.T) {
	for _, tc := range []struct {
		name    string
		target  int64
		room    int64
		shrinks int64
	}{
		{"where a grow leaves it", 0, 4 * testGiB, 0},
		{"4 GiB past it", 0, 8 * testGiB, 0},
		{"just past that", 0, 8*testGiB + 1, 1 * testGiB},
		{"8 GiB past it", 0, 12 * testGiB, 2 * testGiB},
		{"9 GiB past it", 0, 13 * testGiB, 3 * testGiB},
		{"35 GiB past it", 0, 39 * testGiB, 9 * testGiB},
		{"a large tier, 4 GiB past its own", 5 * testGiB, 12 * testGiB, 0},
		{"a large tier, 12 GiB past its own", 5 * testGiB, 20 * testGiB, 3 * testGiB},
	} {
		rig := newAutoRig(t)
		rig.night(t, 60)
		rig.u.room.Target = tc.target
		rig.look(tc.room)
		if got := 60*testGiB - rig.size(t); got != tc.shrinks {
			t.Errorf("%s: the volume shrank by %d bytes, want %d GiB", tc.name, got, tc.shrinks/testGiB)
		}
		if rig.recorded() {
			t.Errorf("%s: a record outlived the look", tc.name)
		}
	}
}

// The shrink is the night's: in the backup's hour, once tonight's backup is behind the node, in
// the household's own zone, and once.
func TestTheVolumeShrinksOnlyInTheBackupsHourAndAfterIt(t *testing.T) {
	at := func(h, m int) time.Time { return time.Date(2026, 12, 7, h, m, 0, 0, time.UTC) }
	for _, tc := range []struct {
		name    string
		arrange func(rig *autoRig)
		shrinks bool
	}{
		{"ten past two, the backup over", func(*autoRig) {}, true},
		{"a minute before two", func(rig *autoRig) { rig.now = at(1, 59) }, false},
		{"three o'clock", func(rig *autoRig) { rig.now = at(3, 0) }, false},
		{"noon", func(rig *autoRig) { rig.now = at(12, 0) }, false},
		{"tonight's backup not begun", func(rig *autoRig) { rig.b.done = "2026-12-06" }, false},
		{"tonight's backup running", func(rig *autoRig) { rig.b.waiting = rig.now.Add(-time.Minute) }, false},
		{"another zone's two o'clock", func(rig *autoRig) {
			rig.b.loc = time.FixedZone("east", 2*3600)
			rig.now = at(0, 10)
		}, true},
		{"this zone's two o'clock, another's clock", func(rig *autoRig) { rig.b.loc = time.FixedZone("east", 2*3600) }, false},
		{"no backup scheduler", func(rig *autoRig) { rig.b = nil }, false},
		{"a guest that cannot shrink", func(rig *autoRig) { rig.guest.noShrink = true }, false},
	} {
		rig := newAutoRig(t)
		rig.night(t, 60)
		tc.arrange(rig)
		rig.u.roomAt = rig.now
		rig.look(12 * testGiB)
		if got := rig.size(t) != 60*testGiB; got != tc.shrinks {
			t.Errorf("%s: shrank %t, want %t", tc.name, got, tc.shrinks)
		}
	}

	// Once a night: the looks that follow leave it, and the next night takes its own part.
	rig := newAutoRig(t)
	rig.night(t, 60)
	rig.look(12 * testGiB)
	rig.now = rig.now.Add(10 * time.Minute)
	rig.u.roomAt = rig.now
	rig.look(12 * testGiB)
	if rig.size(t) != 58*testGiB {
		t.Fatalf("the disk is %d bytes after two looks in one night, want 58 GiB", rig.size(t))
	}
	rig.now, rig.b.done = rig.now.Add(24*time.Hour), "2026-12-08"
	rig.u.roomAt = rig.now
	rig.look(12 * testGiB)
	if rig.size(t) != 56*testGiB {
		t.Errorf("the disk is %d bytes the night after, want 56 GiB", rig.size(t))
	}
}

// The shrink never takes a volume under the size one is made at, and makes no step smaller than
// a GiB to get there.
func TestTheVolumesOwnShrinkStopsAtTheSizeAVolumeIsMadeAt(t *testing.T) {
	for _, tc := range []struct {
		name     string
		disk     int64 // bytes
		dataSize string
		want     int64
		said     string
	}{
		{"a step that would pass it", 5 * testGiB, "4G", 4 * testGiB, ""},
		{"under a GiB above it", 4*testGiB + testGiB/2, "4G", 4*testGiB + testGiB/2, ""},
		{"at it", 4 * testGiB, "4G", 4 * testGiB, ""},
		{"made larger", 20 * testGiB, "16G", 16 * testGiB, ""},
		{"a size that cannot be read", 20 * testGiB, "plenty", 20 * testGiB, "cannot be told"},
	} {
		rig := newAutoRig(t)
		rig.night(t, 4)
		if err := os.Truncate(rig.disk, tc.disk); err != nil {
			t.Fatal(err)
		}
		rig.cfg.DataSize = tc.dataSize
		rig.look(24 * testGiB) // 20 GiB past where a grow leaves it: a step of 5
		if got := rig.size(t); got != tc.want {
			t.Errorf("%s: the disk is %d bytes, want %d", tc.name, got, tc.want)
		}
		if tc.said != "" && !rig.said(tc.said) {
			t.Errorf("%s: said %v", tc.name, rig.logs)
		}
	}
}

// The command's own safeguard holds for the node's shrink: one the guest's read refuses is not
// made, nothing is recorded, and the night is not tried again.
func TestTheVolumesOwnShrinkKeepsTheCommandsSafeguard(t *testing.T) {
	rig := newAutoRig(t)
	rig.night(t, 60)
	rig.guest.used = 59 * testGiB // the guest's own read: nearly full, whatever the look made of it
	rig.look(12 * testGiB)
	if rig.size(t) != 60*testGiB || rig.recorded() || !rig.said("is not made") {
		t.Fatalf("disk %d, recorded %t, said %v", rig.size(t), rig.recorded(), rig.logs)
	}
	steps := len(rig.guest.asked())
	rig.guest.used = 0
	rig.now = rig.now.Add(5 * time.Minute)
	rig.u.roomAt = rig.now
	rig.look(12 * testGiB)
	if rig.size(t) != 60*testGiB || len(rig.guest.asked()) != steps {
		t.Errorf("the refused night was tried again: disk %d, guest asked %v", rig.size(t), rig.guest.asked())
	}
}

// A grow is never waited on for the night, and a night's shrink is never made of a volume short
// of room: at ten past two a volume under its line grows.
func TestAVolumeShortOfRoomGrowsAtNightToo(t *testing.T) {
	rig := newAutoRig(t)
	rig.night(t, 60)
	rig.look(testGiB + testGiB/2)
	if rig.size(t) != 62*testGiB {
		t.Errorf("the disk is %d bytes, want 62 GiB", rig.size(t))
	}
}
