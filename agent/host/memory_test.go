package host

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"briard.io/agent/platform"
	"briard.io/shared/model"
	"briard.io/shared/telemetry"
)

// The host's floor is a share of its RAM and never under the minimum, and the most a launch
// reserves slots for is the RAM less the floor.
func TestTheHostsFloorAndTheGuestsCeiling(t *testing.T) {
	for _, c := range []struct{ host, floor, ceiling int }{
		{0, 512, 0},       // unreadable: no growth, not a guess
		{512, 512, 0},     // nothing above the floor
		{2048, 512, 1536}, // the minimum
		{4096, 614, 3482}, // a 4 GB host, the report card's floor: 15%
		{16384, 2457, 13927},
	} {
		if got := hostMemoryFloorMB(c.host); got != c.floor {
			t.Errorf("hostMemoryFloorMB(%d) = %d, want %d", c.host, got, c.floor)
		}
		if got := guestMemoryCeilingMB(c.host); got != c.ceiling {
			t.Errorf("guestMemoryCeilingMB(%d) = %d, want %d", c.host, got, c.ceiling)
		}
	}
}

// Whether the guest may grow is the host's reading at that moment: it must keep its floor after
// the step. The same 16 GB machine gives when it is idle and does not when its owner is using it,
// and a reading that could not be taken gives nothing.
func TestTheHostsReadingDecidesWhatItSpares(t *testing.T) {
	for _, c := range []struct {
		name          string
		h             hostMemory
		spares, short bool
	}{
		{"a desktop at rest", hostMemory{16384, 12000}, true, false},
		{"the same desktop, in use", hostMemory{16384, 2900}, false, false}, // 2900 - 512 < 2457
		{"...and short itself", hostMemory{16384, 2000}, false, true},
		{"a laptop in a drawer", hostMemory{3900, 3500}, true, false}, // floor 585
		{"exactly the floor after the step", hostMemory{4096, 614 + 512}, true, false},
		{"one MB less", hostMemory{4096, 614 + 511}, false, false},
		{"unread", hostMemory{}, false, false},
		{"available unread", hostMemory{16384, 0}, false, false},
	} {
		if got := c.h.spares(512); got != c.spares {
			t.Errorf("%s: spares = %t, want %t", c.name, got, c.spares)
		}
		if got := c.h.short(); got != c.short {
			t.Errorf("%s: short = %t, want %t", c.name, got, c.short)
		}
	}
}

// idle is a host with memory to give.
var idle = hostMemory{TotalMB: 8192, AvailableMB: 6000}

// fakeVM is a running guest's memory as QMP would report it.
type fakeVM struct {
	mb, adds int
	sizeErr  error
	addErr   error
}

func (v *fakeVM) size(context.Context) (int, error) { return v.mb, v.sizeErr }
func (v *fakeVM) add(context.Context) error {
	if v.addErr != nil {
		return v.addErr
	}
	v.adds++
	v.mb += platform.MemoryStepMB
	return nil
}

// Growth starts from what the VM says it has -- not from the configured size -- so a guest that
// grew before an agent restart keeps growing from where it is.
func TestGrowGuestMemoryGrowsFromTheVMsOwnSize(t *testing.T) {
	vm := &fakeVM{mb: 1536}
	for _, want := range []int{1792, 2048} {
		got, err := growGuestMemory(context.Background(), idle, vm.size, vm.add)
		if err != nil || got != want {
			t.Fatalf("grow = %d, %v; want %d", got, err, want)
		}
	}
	if vm.adds != 2 {
		t.Errorf("adds = %d, want 2", vm.adds)
	}
}

// Every launch boots at the configured size, however far the last one grew: a relaunch is when
// memory goes back to the host.
func TestEveryLaunchBootsAtTheConfiguredSize(t *testing.T) {
	cfg := Config{MemoryMB: 1024}
	vm := &fakeVM{mb: 1024}
	if _, err := growGuestMemory(context.Background(), idle, vm.size, vm.add); err != nil {
		t.Fatal(err)
	}
	if got := cfg.guestSpec().MemoryMB; got != 1024 {
		t.Errorf("the next launch boots at %d MB, want the configured 1024", got)
	}
}

func TestGrowGuestMemoryFailures(t *testing.T) {
	// Refused by QEMU: the error says so, and the size reported is the one the guest still has.
	vm := &fakeVM{mb: 1024, addErr: errors.New("no slot")}
	if got, err := growGuestMemory(context.Background(), idle, vm.size, vm.add); err == nil || got != 1024 {
		t.Errorf("refused add = %d, %v; want 1024 and an error", got, err)
	}
	// A size QEMU would not tell: nothing is added blind.
	vm = &fakeVM{mb: 1024, sizeErr: errors.New("qmp down")}
	if _, err := growGuestMemory(context.Background(), idle, vm.size, vm.add); err == nil || vm.adds != 0 {
		t.Errorf("err = %v, adds = %d; want an error and no add", err, vm.adds)
	}
	// A host that would not keep its floor: nothing is asked of QEMU at all.
	vm = &fakeVM{mb: 1536}
	if _, err := growGuestMemory(context.Background(), hostMemory{3584, 700}, vm.size, vm.add); !errors.Is(err, errNoHostMemory) || vm.adds != 0 {
		t.Errorf("err = %v, adds = %d; want errNoHostMemory and no add (700 less a step is under the floor of 537)", err, vm.adds)
	}
	// ...nor of one whose memory could not be read.
	if _, err := growGuestMemory(context.Background(), hostMemory{}, vm.size, vm.add); !errors.Is(err, errNoHostMemory) || vm.adds != 0 {
		t.Errorf("an unread host: err = %v, adds = %d; want errNoHostMemory and no add", err, vm.adds)
	}
}

// memSample builds one cycle's reading of a 1 GB guest.
func memSample(availMB int, psi float64) *telemetry.NodeResources {
	return &telemetry.NodeResources{MemTotalKB: 1000 << 10, MemAvailableKB: int64(availMB) << 10, MemPSISome60: psi}
}

// feed runs the grower over one reading every 5 s (the loop's cycle) for d, and returns the
// offsets at which it said grow.
func feed(m *memoryGrower, t0 time.Time, d time.Duration, s *telemetry.NodeResources) []time.Duration {
	var fired []time.Duration
	for at := time.Duration(0); at <= d; at += 5 * time.Second {
		if m.decide(t0.Add(at), s) > 0 {
			fired = append(fired, at)
		}
	}
	return fired
}

func TestMemoryGrowerDecides(t *testing.T) {
	t0 := time.Unix(1_800_000_000, 0)
	for _, c := range []struct {
		name  string
		s     *telemetry.NodeResources
		d     time.Duration
		fired []time.Duration
	}{
		// A 1000 MB guest: 15 % is 150 MB, so the 256 MB floor is the threshold.
		{"healthy: plenty available, no pressure", memSample(600, 0), 20 * time.Minute, nil},
		{"page cache is not demand: available stays high however full", memSample(900, 0), 20 * time.Minute, nil},
		{"just above the floor never grows", memSample(257, 0), 20 * time.Minute, nil},
		// The level is answered on the reading that shows it, and at every reading while it lasts:
		// each is taken on the guest after its last step.
		{"under the floor: grow on that reading, and on each one it stays under",
			memSample(200, 0), 10 * time.Second, []time.Duration{0, 5 * time.Second, 10 * time.Second}},
		// Pressure's window is shorter than the cooldown, so the cooldown is what paces it.
		{"sustained pressure grows at most once per cooldown",
			memSample(600, 50), 12 * time.Minute, []time.Duration{time.Minute, 6 * time.Minute, 11 * time.Minute}},
		{"pressure for a minute grows even with memory available", memSample(600, 12), 2 * time.Minute, []time.Duration{time.Minute}},
		{"pressure at the threshold is not above it", memSample(600, 10), 5 * time.Minute, nil},
		{"an unread reading never grows", &telemetry.NodeResources{}, 20 * time.Minute, nil},
		{"no reading never grows", nil, 20 * time.Minute, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := feed(&memoryGrower{}, t0, c.d, c.s)
			if fmt.Sprint(got) != fmt.Sprint(c.fired) {
				t.Errorf("fired at %v, want %v", got, c.fired)
			}
		})
	}
}

// The level does not wait for the pressure rule's pace: a guest that grew for pressure a moment
// ago and then runs short is grown on the reading that shows it.
func TestTheLevelIsNotPaced(t *testing.T) {
	t0 := time.Unix(1_800_000_000, 0)
	m := &memoryGrower{}
	if got := feed(m, t0, time.Minute, memSample(600, 50)); fmt.Sprint(got) != fmt.Sprint([]time.Duration{time.Minute}) {
		t.Fatalf("pressure fired at %v, want once at a minute", got)
	}
	if m.decide(t0.Add(time.Minute+5*time.Second), memSample(200, 0)) == 0 {
		t.Error("a guest under its floor waited for the cooldown")
	}
}

// A host with nothing to give is not asked again at every reading: both rules hold back for
// memRefusedFor, then ask again, since what a host has free changes with what its owner does.
func TestARefusalHoldsGrowthBackForAMinute(t *testing.T) {
	t0 := time.Unix(1_800_000_000, 0)
	m := &memoryGrower{}
	if m.decide(t0, memSample(200, 0)) == 0 {
		t.Fatal("a guest under its floor did not ask")
	}
	m.refused(t0)
	if got := feed(m, t0.Add(5*time.Second), memRefusedFor-10*time.Second, memSample(200, 50)); got != nil {
		t.Errorf("asked again %v after a refusal, inside %s", got, memRefusedFor)
	}
	if m.decide(t0.Add(memRefusedFor), memSample(200, 0)) == 0 {
		t.Errorf("did not ask again %s after the refusal", memRefusedFor)
	}
}

// Pressure must hold continuously: one quiet sample, or one unread one, restarts its clock.
func TestPressureNeedsAnUnbrokenWindow(t *testing.T) {
	t0 := time.Unix(1_800_000_000, 0)
	for _, gap := range []*telemetry.NodeResources{memSample(600, 0), {}} {
		m := &memoryGrower{}
		if feed(m, t0, 50*time.Second, memSample(600, 50)) != nil {
			t.Fatal("grew inside the window")
		}
		m.decide(t0.Add(52*time.Second), gap)
		if got := feed(m, t0.Add(55*time.Second), 50*time.Second, memSample(600, 50)); got != nil {
			t.Errorf("after a %+v sample the window did not restart: fired at %v", gap, got)
		}
	}
}

func withApps(mb int, mins ...int) Config {
	cfg := Config{MemoryMB: mb}
	for i, m := range mins {
		cfg.Apps = append(cfg.Apps, model.AppSpec{Name: fmt.Sprintf("s%d", i), MinMemoryMB: m})
	}
	return cfg
}

// Every launch boots at the configured size, whatever is installed; what the installed apps are
// expected to hold (plus the system's share) is what the guest is grown to before they start,
// in whole DIMMs, and what its size is measured against after.
func TestALaunchBootsAtOneSizeAndIsGrownToItsApps(t *testing.T) {
	for _, c := range []struct {
		cfg                 Config
		expected, held, add int
	}{
		{withApps(768), 768, 768, 0},              // nothing installed: the boot size
		{withApps(768, 32, 51), 768, 768, 0},      // a broker and Files fit in it: 384 + 83
		{withApps(768, 512), 896, 1024, 1},        // Home Assistant: 384 + 512, one DIMM
		{withApps(768, 512, 128), 1024, 1024, 1},  // ...and Audiobookshelf beside it, exactly
		{withApps(768, 512, 220), 1116, 1280, 2},  // ...or Mealie: a second DIMM
		{withApps(2048, 512, 400), 2048, 2048, 0}, // a configured size above them stands
		{withApps(768, 0, 0), 768, 768, 0},        // apps that declare nothing count for nothing
	} {
		if got := c.cfg.guestSpec().MemoryMB; got != c.cfg.MemoryMB {
			t.Errorf("%+v: guestSpec boots at %d, want the configured %d", c.cfg.Apps, got, c.cfg.MemoryMB)
		}
		if got := c.cfg.expectedMemoryMB(); got != c.expected {
			t.Errorf("%+v: expectedMemoryMB = %d, want %d", c.cfg.Apps, got, c.expected)
		}
		vm := &fakeVM{mb: c.cfg.MemoryMB}
		c.cfg.plugAppMemory(context.Background(), idle, vm.size, vm.add, t.Logf)
		if vm.mb != c.held || vm.adds != c.add {
			t.Errorf("%+v: the guest holds %d MB after %d DIMMs before its apps start, want %d after %d", c.cfg.Apps, vm.mb, vm.adds, c.held, c.add)
		}
	}
}

// A host that cannot spare all its apps are expected to hold gives the guest what it can, and
// says so: a launch has nobody to refuse, so the apps start at what there is. One that spares
// nothing adds nothing, and one that could not be read is not guessed at.
func TestALaunchTakesWhatTheHostSpares(t *testing.T) {
	cfg := withApps(768, 512, 512, 512) // 384 + 1536 = 1920: five DIMMs past 768
	for _, c := range []struct {
		name string
		host hostMemory
		held int
		said string
	}{
		{"a host with room", idle, 2048, "holds 2048 MB for its apps before they start"},
		// 4096 MB, floor 614: 1300 available spares two DIMMs (1300 - 512 >= 614) and not a third.
		{"a host with room for two", hostMemory{4096, 1300}, 1280, "starts its apps at 1280 MB of the 1920 MB they are expected to hold: this machine has no more to give"},
		{"a host under its floor", hostMemory{4096, 500}, 768, "starts its apps at 768 MB of the 1920 MB"},
		{"a host that could not be read", hostMemory{}, 768, "starts its apps at 768 MB of the 1920 MB"},
	} {
		vm := &fakeVM{mb: 768}
		var said []string
		cfg.plugAppMemory(context.Background(), c.host, vm.size, vm.add, func(f string, a ...any) { said = append(said, fmt.Sprintf(f, a...)) })
		if vm.mb != c.held {
			t.Errorf("%s: the guest holds %d MB, want %d", c.name, vm.mb, c.held)
		}
		if len(said) != 1 || !strings.Contains(said[0], c.said) {
			t.Errorf("%s: said %q, want one line with %q", c.name, said, c.said)
		}
	}
	// A DIMM that could not be plugged stops there, with what was reached.
	vm := &fakeVM{mb: 768, addErr: errors.New("qmp: no slot")}
	var said string
	cfg.plugAppMemory(context.Background(), idle, vm.size, vm.add, func(f string, a ...any) { said = fmt.Sprintf(f, a...) })
	if vm.mb != 768 || !strings.Contains(said, "starts its apps at 768 MB") || !strings.Contains(said, "no slot") {
		t.Errorf("a failed plug: the guest holds %d MB, said %q", vm.mb, said)
	}
}

// An install counts the app it installs once: an upgrade replaces its own old minimum rather
// than adding to it.
func TestMemoryNeededCountsTheInstalledAppOnce(t *testing.T) {
	cfg := withApps(1024, 512, 32) // s0, s1
	if got := cfg.memoryNeeded("s0", 700); got != 384+32+700 {
		t.Errorf("upgrading s0 to a 700 MB minimum needs %d, want %d", got, 384+32+700)
	}
	if got := cfg.memoryNeeded("new", 256); got != 384+512+32+256 {
		t.Errorf("adding a third needs %d, want %d", got, 384+512+32+256)
	}
}

func TestGrowGuestMemoryTo(t *testing.T) {
	// Short by more than one step: grown step by step until it holds the target.
	vm := &fakeVM{mb: 1024}
	if err := growGuestMemoryTo(context.Background(), 1900, idle, vm.size, vm.add); err != nil || vm.mb != 2048 || vm.adds != 4 {
		t.Errorf("err = %v, size = %d, adds = %d; want 2048 after 4 adds", err, vm.mb, vm.adds)
	}
	// Already there: nothing is added.
	vm = &fakeVM{mb: 2048}
	if err := growGuestMemoryTo(context.Background(), 1900, idle, vm.size, vm.add); err != nil || vm.adds != 0 {
		t.Errorf("err = %v, adds = %d; want nothing added", err, vm.adds)
	}
	// A target the host cannot give in full is refused up front -- not half-reached.
	vm = &fakeVM{mb: 1024}
	if err := growGuestMemoryTo(context.Background(), 3000, hostMemory{4096, 2000}, vm.size, vm.add); !errors.Is(err, errNoHostMemory) || vm.adds != 0 {
		t.Errorf("err = %v, adds = %d; want errNoHostMemory with nothing added (eight steps of an available 2000 leave less than the floor)", err, vm.adds)
	}
	// ...unless the guest already holds it (it booted there, above what the host could grow it to).
	vm = &fakeVM{mb: 3072}
	if err := growGuestMemoryTo(context.Background(), 3000, hostMemory{4096, 600}, vm.size, vm.add); err != nil {
		t.Errorf("a guest already holding the target was refused: %v", err)
	}
}

// Growth is fine until it is unusual: open at 2.5x the boot size, critical at the ceiling, and
// resolved below the threshold. The assertions are what the store dedups, so a steady state
// repeats the same alert and a change (growing -> out of memory -> back) is a new one.
func TestMemoryAlertAssertsTheSize(t *testing.T) {
	say := func(size int, ceiling bool) string {
		al := memoryAlert("n1", size, 1024, hostMemory{8192, 700}, ceiling)
		return string(al.Kind) + " " + al.Title
	}
	for _, size := range []int{1536, 2048} {
		if got := say(size, false); got != "resolved Briard: the VM's memory is back to normal" {
			t.Errorf("%d MB of a 1024 MB boot: %q; ordinary growth is the resolved state", size, got)
		}
	}
	if got := say(2560, false); got != "open Briard: memory growing unusually" {
		t.Errorf("2.5x the boot size: %q, want the unusual-growth alert", got)
	}
	if got := say(3072, false); got != "open Briard: memory growing unusually" {
		t.Errorf("more of the same: %q, want the same assertion (the store drops the repeat)", got)
	}
	if got := say(6144, true); got != "open Briard: out of memory to give" {
		t.Errorf("the ceiling: %q, want the out-of-memory alert (a change of title: pushed)", got)
	}
	// A relaunch hands the memory back; the first growth after it is back under the threshold.
	if got := say(1536, false); got != "resolved Briard: the VM's memory is back to normal" {
		t.Errorf("growth after a relaunch: %q, want resolved", got)
	}
	// A small host reaches its ceiling before 2.5x: that is the alert, and it names the ceiling.
	if got := say(2048, true); got != "open Briard: out of memory to give" {
		t.Errorf("the ceiling below 2.5x: %q, want the out-of-memory alert", got)
	}
}

// fakeMemVM is the VM's memory as the shrink and the zone choice read it. A removal asked of it
// goes at once unless a test says what the guest does instead.
type fakeMemVM struct {
	mem      platform.Memory
	memErr   error
	reads    int
	asked    []string
	onRemove func(d *platform.DIMM) // nil: the DIMM leaves
}

func (v *fakeMemVM) Memory(context.Context) (platform.Memory, error) {
	v.reads++
	return v.mem, v.memErr
}

func (v *fakeMemVM) AddMemory(_ context.Context, movable bool) error {
	v.mem.DIMMs = append(v.mem.DIMMs, platform.DIMM{ID: fmt.Sprintf("d%d", len(v.mem.DIMMs)), MB: platform.MemoryStepMB, Movable: movable})
	return nil
}

func (v *fakeMemVM) RemoveMemory(_ context.Context, id string) error {
	v.asked = append(v.asked, id)
	for i := range v.mem.DIMMs {
		if v.mem.DIMMs[i].ID != id {
			continue
		}
		if v.onRemove != nil {
			v.onRemove(&v.mem.DIMMs[i])
		} else {
			v.mem.DIMMs = append(v.mem.DIMMs[:i], v.mem.DIMMs[i+1:]...)
		}
		return nil
	}
	return fmt.Errorf("no DIMM %s", id)
}

func dimms(base int, zones string) platform.Memory {
	m := platform.Memory{BaseMB: base}
	for i, z := range zones {
		m.DIMMs = append(m.DIMMs, platform.DIMM{ID: fmt.Sprintf("d%d", i), MB: platform.MemoryStepMB, Movable: z == 'm'})
	}
	return m
}

// fakeOnliner is the guest as the zone choice and the zram count ask it.
type fakeOnliner struct {
	old     bool
	err     error
	zones   []bool
	swaps   []int   // every device count the host stated
	keeps   []int64 // ...and what it said must be left, in KB
	swapErr error
}

func (o *fakeOnliner) SupportsMemoryOnline() bool { return !o.old }
func (o *fakeOnliner) MemoryOnline(_ context.Context, movable bool) error {
	if o.err == nil {
		o.zones = append(o.zones, movable)
	}
	return o.err
}
func (o *fakeOnliner) SupportsMemorySwap() bool { return !o.old }
func (o *fakeOnliner) MemorySwap(_ context.Context, devices, deviceMB int, keepKB int64) error {
	o.swaps, o.keeps = append(o.swaps, devices), append(o.keeps, keepKB)
	return o.swapErr
}

// DIMMs are movable until one more would take the movable memory past three times the kernel's;
// that one is the kernel's and makes room for three after it. The guest is told each DIMM's zone
// before it is plugged, the ratio holds after every step, and growth never stops for it.
func TestEachDIMMsZoneKeepsTheRatioWithoutEndingGrowth(t *testing.T) {
	vm, g := &fakeMemVM{mem: dimms(1024, "")}, &fakeOnliner{}
	add := addGuestMemory(vm, g, t.Logf)
	want := "mmmmmmmmmmmmkmmmkmmm"
	for i := range want {
		if err := add(context.Background()); err != nil {
			t.Fatal(err)
		}
		kernel, movable := zoneMB(vm.mem)
		if movable > movablePerKernel*kernel {
			t.Fatalf("after DIMM %d: %d MB movable over %d MB of kernel memory", i, movable, kernel)
		}
		if d := vm.mem.DIMMs[i]; d.Movable != (want[i] == 'm') || g.zones[i] != d.Movable {
			t.Fatalf("DIMM %d: plugged movable=%v, the guest told movable=%v, want %c", i, d.Movable, g.zones[i], want[i])
		}
	}
	// DIMMs the guest onlined for its kernel count as the kernel's: two of them make room for
	// eighteen movable ones, not twelve.
	if m := dimms(1024, "kk"+strings.Repeat("m", 17)); !nextDIMMMovable(m) {
		t.Error("seventeen movable DIMMs over 1.5 GB of kernel memory leave room for an eighteenth")
	}
	if m := dimms(1024, "kk"+strings.Repeat("m", 18)); nextDIMMMovable(m) {
		t.Error("a nineteenth would pass the ratio")
	}
}

// A guest that takes no zone from the host gets every DIMM for its kernel, plugged as that and
// without the VM being read; and a zone that could not be named plugs nothing.
func TestAGuestThatTakesNoZoneGetsKernelDIMMs(t *testing.T) {
	for _, g := range []memoryOnliner{nil, &fakeOnliner{old: true}} {
		vm := &fakeMemVM{mem: dimms(1024, "")}
		if err := addGuestMemory(vm, g, t.Logf)(context.Background()); err != nil {
			t.Fatal(err)
		}
		if len(vm.mem.DIMMs) != 1 || vm.mem.DIMMs[0].Movable || vm.reads != 0 {
			t.Errorf("guest %v: DIMMs %+v after %d reads, want one kernel DIMM and no read", g, vm.mem.DIMMs, vm.reads)
		}
	}
	vm := &fakeMemVM{mem: dimms(1024, "")}
	if err := addGuestMemory(vm, &fakeOnliner{err: errors.New("channel down")}, t.Logf)(context.Background()); err == nil || len(vm.mem.DIMMs) != 0 {
		t.Errorf("err = %v with %d DIMMs plugged; a zone that was not named must plug nothing", err, len(vm.mem.DIMMs))
	}
	vm = &fakeMemVM{memErr: errors.New("no monitor")}
	if err := addGuestMemory(vm, &fakeOnliner{}, t.Logf)(context.Background()); err == nil || len(vm.mem.DIMMs) != 0 {
		t.Errorf("err = %v with %d DIMMs plugged; DIMMs that could not be read must plug nothing", err, len(vm.mem.DIMMs))
	}
}

// shrinkRun feeds the shrinker a sample a minute, taken from the guest as it then is: every DIMM
// that has left takes its size out of both numbers. It returns the minute each DIMM was asked at.
func shrinkRun(s *memoryShrinker, vm *fakeMemVM, minutes int, sample func(minute int) (availMB, totalMB int, psi float64), logf func(string, ...any)) map[string]int {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	t0 := time.Unix(1_700_000_000, 0)
	at, start := map[string]int{}, len(vm.mem.DIMMs)
	for minute := 0; minute <= minutes; minute++ {
		avail, total, psi := sample(minute)
		left := platform.MemoryStepMB * (start - len(vm.mem.DIMMs))
		r := &telemetry.NodeResources{MemAvailableKB: int64(avail-left) << 10, MemTotalKB: int64(total-left) << 10, MemPSISome60: psi}
		n := len(vm.asked)
		s.shrink(context.Background(), t0.Add(time.Duration(minute)*time.Minute), r, vm, nil, memShrinkWindow(), logf)
		if len(vm.asked) > n {
			at[vm.asked[n]] = minute
		}
	}
	return at
}

func steady(availMB, totalMB int) func(int) (int, int, float64) {
	return func(int) (int, int, float64) { return availMB, totalMB, 0 }
}

// A drop that frees three DIMMs gives back three at the window's end, newest first, a sample
// apart: each DIMM had its own clock, and a removal restarts none of them.
func TestADropThatFreesThreeDIMMsGivesBackThreeAtTheWindowsEnd(t *testing.T) {
	vm := &fakeMemVM{mem: dimms(1024, "mmm")}
	at := shrinkRun(&memoryShrinker{}, vm, 40, steady(2200, 2500), nil)
	if at["d2"] != 30 || at["d1"] != 31 || at["d0"] != 32 || len(vm.asked) != 3 {
		t.Errorf("asked %v at %v, want d2, d1, d0 at minutes 30, 31, 32", vm.asked, at)
	}
}

// A break in one DIMM's condition restarts its clock and not a newer DIMM's, whose condition is
// the weaker one and went on holding.
func TestABreakRestartsOnlyTheClocksOfTheDIMMsItBroke(t *testing.T) {
	vm := &fakeMemVM{mem: dimms(1024, "mm")}
	at := shrinkRun(&memoryShrinker{}, vm, 45, func(minute int) (int, int, float64) {
		if minute == 10 {
			return 900, 1500, 0 // room for one DIMM to go, not for two
		}
		return 1400, 1500, 0
	}, nil)
	if at["d1"] != 30 || at["d0"] != 41 {
		t.Errorf("asked at %v, want d1 at minute 30 and d0 at 41, thirty minutes after its break", at)
	}
}

// Without room for one step to go, the VM is not even read; and room that comes back is counted
// from when it came back.
func TestNoRoomAsksNothingAndReadsNothing(t *testing.T) {
	vm := &fakeMemVM{mem: dimms(1024, "m")}
	if at := shrinkRun(&memoryShrinker{}, vm, 90, steady(700, 1280), nil); len(at) != 0 || vm.reads != 0 {
		t.Errorf("asked %v after %d reads of the VM, want neither: 444 MB would be left, under twice the floor", at, vm.reads)
	}
	s := &memoryShrinker{}
	at := shrinkRun(s, vm, 70, func(minute int) (int, int, float64) {
		if minute == 29 {
			return 700, 1280, 0
		}
		return 900, 1280, 0
	}, nil)
	if at["d0"] != 60 {
		t.Errorf("asked at %v, want minute 60: thirty minutes after the room came back at 30", at)
	}
	// A sample that was not read says nothing, and restarts the clocks the same way.
	vm, s = &fakeMemVM{mem: dimms(1024, "m")}, &memoryShrinker{}
	shrinkRun(s, vm, 29, steady(900, 1280), nil)
	s.shrink(context.Background(), time.Unix(1_700_000_000, 0).Add(29*time.Minute+30*time.Second), &telemetry.NodeResources{}, vm, nil, memShrinkWindow(), t.Logf)
	if len(s.roomSince) != 0 || !s.quietSince.IsZero() {
		t.Errorf("an unread sample left clocks running: %v, %v", s.roomSince, s.quietSince)
	}
}

// Pressure has one clock for every DIMM: room held all along, and the DIMM goes thirty minutes
// after the guest went quiet.
func TestPressureMustBeQuietForTheWindowToo(t *testing.T) {
	vm := &fakeMemVM{mem: dimms(1024, "m")}
	at := shrinkRun(&memoryShrinker{}, vm, 60, func(minute int) (int, int, float64) {
		if minute < 20 {
			return 1300, 1500, memQuietPct + 1
		}
		return 1300, 1500, memQuietPct
	}, nil)
	if at["d0"] != 50 {
		t.Errorf("asked at %v, want minute 50", at)
	}
}

// A DIMM the guest refused is passed over for good, and a DIMM onlined for the kernel is not taken
// from under movable memory: with a refused movable DIMM above it, it has no clock until the
// ratio would hold without it, which is once the newest movable DIMM has gone. The movable DIMMs
// older than it do not wait for its clock.
func TestAKernelDIMMIsNotTakenFromUnderMovableMemory(t *testing.T) {
	vm := &fakeMemVM{mem: dimms(1024, "mmmmmmmmmmmmkm")}
	vm.mem.DIMMs[13].Refused = true
	at := shrinkRun(&memoryShrinker{}, vm, 65, steady(4500, 4608), nil)
	if got, want := fmt.Sprint(vm.asked), "[d11 d10 d9 d8 d7 d6 d5 d4 d3 d2 d1 d0 d12]"; got != want || at["d11"] != 30 || at["d0"] != 41 || at["d12"] != 61 {
		t.Errorf("asked %s at %v, want %s: d11 to d0 at minutes 30 to 41, and d12 at 61", got, at, want)
	}
	// Whatever its clock says, it is not asked while a newer movable DIMM is still to go.
	vm = &fakeMemVM{mem: dimms(1024, "km")}
	t0 := time.Unix(1_700_000_000, 0)
	s := &memoryShrinker{roomSince: map[string]time.Time{"d0": t0.Add(-time.Hour)}, quietSince: t0.Add(-time.Hour)}
	s.shrink(context.Background(), t0, &telemetry.NodeResources{MemAvailableKB: 1900 << 10, MemTotalKB: 2000 << 10}, vm, nil, memShrinkWindow(), t.Logf)
	if len(vm.asked) != 0 {
		t.Errorf("asked %v: the kernel's DIMM went before the movable one above it", vm.asked)
	}
}

// While a DIMM is leaving nothing else is asked and the VM is read whatever the sample says; a
// removal still going a minute later restarts the clocks; and a refusal is said once, by name.
func TestOneRemovalAtATimeAndARefusalIsSaidOnce(t *testing.T) {
	vm := &fakeMemVM{mem: dimms(1024, "mm")}
	vm.onRemove = func(d *platform.DIMM) { d.Leaving = true }
	at := shrinkRun(&memoryShrinker{}, vm, 31, steady(1900, 2000), nil)
	if at["d1"] != 30 || len(vm.asked) != 1 {
		t.Fatalf("asked %v at %v, want d1 alone at minute 30", vm.asked, at)
	}
	// Minute 31 found it leaving: nothing asked. It goes; d0's clock starts over from minute 32.
	s := &memoryShrinker{}
	vm = &fakeMemVM{mem: dimms(1024, "mm")}
	vm.onRemove = func(d *platform.DIMM) { d.Leaving = true }
	leftAt := 0
	at = shrinkRun(s, vm, 70, func(minute int) (int, int, float64) {
		if minute == 32 && len(vm.mem.DIMMs) == 2 {
			vm.mem.DIMMs, vm.mem.FreedMB, leftAt = vm.mem.DIMMs[:1], 512, minute
			vm.onRemove = nil
		}
		if len(vm.mem.DIMMs) == 1 && minute > leftAt {
			vm.mem.FreedMB = 0
		}
		return 1400, 1500, 0
	}, nil)
	if at["d1"] != 30 || at["d0"] != 62 {
		t.Errorf("asked at %v, want d1 at minute 30 and d0 at 62, thirty minutes after d1 was gone", at)
	}

	var said []string
	vm = &fakeMemVM{mem: dimms(1024, "k")}
	vm.onRemove = func(d *platform.DIMM) { d.Refused = true }
	shrinkRun(&memoryShrinker{}, vm, 90, steady(1300, 1500), func(f string, a ...any) { said = append(said, fmt.Sprintf(f, a...)) })
	refusals := 0
	for _, line := range said {
		if strings.Contains(line, "refused to give d0 back") {
			refusals++
		}
	}
	if len(vm.asked) != 1 || refusals != 1 {
		t.Errorf("asked %v and said it was refused %d times in %q, want one of each", vm.asked, refusals, said)
	}
}

// A removal waits longer than anything growth waits for, so the two cannot alternate inside one
// piece of work, and a removal counts as slow only after a sample has had the chance to see it
// gone. The VM test shortens the window, so these constants are compared here and nowhere else.
func TestTheShrinkWindowOutlastsGrowthsWindows(t *testing.T) {
	if memShrinkFor < 2*(memPressureFor+memGrowCooldown) {
		t.Errorf("the shrink window is %s, under twice growth's %s pressure window and %s cooldown", memShrinkFor, memPressureFor, memGrowCooldown)
	}
	if memLeaveFor < resourcesEvery {
		t.Errorf("a removal is called slow after %s, before the next sample at %s could find it gone", memLeaveFor, resourcesEvery)
	}
	if memShrinkForOverride != 0 || memShrinkWindow() != memShrinkFor {
		t.Errorf("the window is %s with nothing set, want the constant %s", memShrinkWindow(), memShrinkFor)
	}
}

// A host under its own floor is given back at once what the guest has room for: no window. The
// room is still the whole of the safety, so a guest without it is asked for nothing, and neither
// is one under pressure.
func TestAShortHostIsGivenBackAtOnceWhatTheGuestHasRoomFor(t *testing.T) {
	t0 := time.Unix(1_700_000_000, 0)
	// A 2 GB guest, two movable DIMMs: room for one to go needs its 256 MB and twice the floor of 262.
	roomy := &telemetry.NodeResources{MemAvailableKB: 1100 << 10, MemTotalKB: 2000 << 10}
	tight := &telemetry.NodeResources{MemAvailableKB: 700 << 10, MemTotalKB: 2000 << 10}
	pressed := &telemetry.NodeResources{MemAvailableKB: 1100 << 10, MemTotalKB: 2000 << 10, MemPSISome60: 8}

	vm, s := &fakeMemVM{mem: dimms(1024, "mm")}, &memoryShrinker{}
	s.shrink(context.Background(), t0, roomy, vm, nil, 0, t.Logf)
	if fmt.Sprint(vm.asked) != "[d1]" {
		t.Errorf("asked %v on the first sample with room, want the newest DIMM", vm.asked)
	}
	// ...and with the window the same sample asks nothing.
	vm, s = &fakeMemVM{mem: dimms(1024, "mm")}, &memoryShrinker{}
	s.shrink(context.Background(), t0, roomy, vm, nil, memShrinkWindow(), t.Logf)
	if len(vm.asked) != 0 {
		t.Errorf("asked %v on the first sample, inside the window", vm.asked)
	}
	for name, r := range map[string]*telemetry.NodeResources{"no room": tight, "pressure": pressed} {
		vm, s = &fakeMemVM{mem: dimms(1024, "mm")}, &memoryShrinker{}
		for i := range 3 {
			s.shrink(context.Background(), t0.Add(time.Duration(i)*time.Minute), r, vm, nil, 0, t.Logf)
		}
		if len(vm.asked) != 0 {
			t.Errorf("%s: asked %v of a guest that cannot spare it, short host or not", name, vm.asked)
		}
	}
}

// A reading under the floor adds one DIMM, and one under half the floor adds two: a guest that
// far down has less time than one step buys it. Pressure adds one.
func TestAReadingFarUnderTheFloorAddsTwoDIMMs(t *testing.T) {
	t0 := time.Unix(1_800_000_000, 0)
	for _, c := range []struct {
		availMB, want int
	}{{600, 0}, {256, 0}, {255, 1}, {128, 1}, {127, 2}, {10, 2}} {
		if got := (&memoryGrower{}).decide(t0, memSample(c.availMB, 0)); got != c.want {
			t.Errorf("%d MB available of a 1 GB guest: %d steps, want %d", c.availMB, got, c.want)
		}
	}
	m := &memoryGrower{}
	m.decide(t0, memSample(600, 50))
	if got := m.decide(t0.Add(time.Minute), memSample(600, 50)); got != 1 {
		t.Errorf("pressure for a minute: %d steps, want 1", got)
	}
}

// The guest holds one more zram device for every two DIMMs, up to what its kernel takes.
func TestOneZramDeviceForEveryTwoDIMMs(t *testing.T) {
	for dimms, want := range map[int]int{0: 0, 1: 0, 2: 1, 3: 1, 4: 2, 45: 22, 46: 23, 47: 23, 200: 23} {
		if got := swapDevicesFor(dimms); got != want {
			t.Errorf("%d DIMMs: %d devices, want %d", dimms, got, want)
		}
	}
	// Each step states the number for the DIMMs the guest then holds: the second of a pair adds
	// the device. A device that could not be added does not undo the DIMM.
	vm, g := &fakeMemVM{mem: dimms(1024, "")}, &fakeOnliner{}
	add := addGuestMemory(vm, g, t.Logf)
	for range 5 {
		if err := add(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if fmt.Sprint(g.swaps) != "[0 1 1 2 2]" || fmt.Sprint(g.keeps) != "[0 0 0 0 0]" {
		t.Errorf("stated %v (keep %v), want [0 1 1 2 2] and no figure: growth never drops a device", g.swaps, g.keeps)
	}
	vm, g = &fakeMemVM{mem: dimms(1024, "m")}, &fakeOnliner{swapErr: errors.New("mkswap: no")}
	said := 0
	logf := func(f string, a ...any) {
		if strings.Contains(f, "zram did not follow") {
			said++
		}
	}
	if err := addGuestMemory(vm, g, logf)(context.Background()); err != nil || len(vm.mem.DIMMs) != 2 || said != 1 {
		t.Errorf("err %v, %d DIMMs, said %d times; want the DIMM in and the device's failure said", err, len(vm.mem.DIMMs), said)
	}
	// A guest without the verb is not asked.
	vm, g = &fakeMemVM{mem: dimms(1024, "m")}, &fakeOnliner{}
	old := &oldSwapGuest{g}
	if err := addGuestMemory(vm, old, t.Logf)(context.Background()); err != nil || len(g.swaps) != 0 {
		t.Errorf("err %v, stated %v to a guest without the verb", err, g.swaps)
	}
}

// oldSwapGuest takes a DIMM's zone from the host and knows nothing of zram devices.
type oldSwapGuest struct{ *fakeOnliner }

func (oldSwapGuest) SupportsMemorySwap() bool { return false }

// A release that breaks a pair of DIMMs takes the pair's zram device first, telling the guest what
// must be left: the DIMM's own size and twice the floor of the guest without it. One that leaves a
// pair whole asks nothing of zram. A device the guest keeps keeps its DIMM, and that is said once.
func TestAReleaseThatBreaksAPairDropsItsZramDeviceFirst(t *testing.T) {
	t0 := time.Unix(1_700_000_000, 0)
	roomy := &telemetry.NodeResources{MemAvailableKB: 1500 << 10, MemTotalKB: 2000 << 10}
	keep := int64(256<<10) + memShrinkRoom*growthFloorKB((2000-256)<<10)

	// Three DIMMs: the third leaves the pair below it whole; the second breaks it.
	vm, g, s := &fakeMemVM{mem: dimms(1024, "mmm")}, &fakeOnliner{}, &memoryShrinker{}
	s.shrink(context.Background(), t0, roomy, vm, g, 0, t.Logf)
	if fmt.Sprint(vm.asked) != "[d2]" || len(g.swaps) != 0 {
		t.Fatalf("asked %v, stated %v; want d2 gone and nothing asked of zram", vm.asked, g.swaps)
	}
	s.shrink(context.Background(), t0.Add(time.Minute), roomy, vm, g, 0, t.Logf)
	if fmt.Sprint(vm.asked) != "[d2 d1]" || fmt.Sprint(g.swaps) != "[0]" || g.keeps[0] != keep {
		t.Errorf("asked %v, stated %v keeping %v KB; want d1 gone after zram was told 0 devices, keeping %d KB", vm.asked, g.swaps, g.keeps, keep)
	}

	// The guest keeps the device (no room for what it holds): the DIMM stays, said once, and is
	// asked for again at each sample until the device goes.
	vm, g, s = &fakeMemVM{mem: dimms(1024, "mm")}, &fakeOnliner{swapErr: errors.New("no room for what the zram device holds")}, &memoryShrinker{}
	said := 0
	logf := func(f string, a ...any) {
		if strings.Contains(f, "stays for now") {
			said++
		}
	}
	for i := range 3 {
		s.shrink(context.Background(), t0.Add(time.Duration(i)*time.Minute), roomy, vm, g, 0, logf)
	}
	if len(vm.asked) != 0 || len(g.swaps) != 3 || said != 1 {
		t.Errorf("asked %v, zram told %d times, said %d times; want no DIMM asked for, zram told at each sample, said once", vm.asked, len(g.swaps), said)
	}
	g.swapErr = nil
	s.shrink(context.Background(), t0.Add(3*time.Minute), roomy, vm, g, 0, logf)
	if fmt.Sprint(vm.asked) != "[d1]" {
		t.Errorf("asked %v once the device went, want d1", vm.asked)
	}

	// A guest without the verb gives its DIMMs back as before.
	vm, g, s = &fakeMemVM{mem: dimms(1024, "mm")}, &fakeOnliner{}, &memoryShrinker{}
	s.shrink(context.Background(), t0, roomy, vm, &oldSwapGuest{g}, 0, t.Logf)
	if fmt.Sprint(vm.asked) != "[d1]" || len(g.swaps) != 0 {
		t.Errorf("asked %v, stated %v; want d1 gone and zram not asked", vm.asked, g.swaps)
	}
}

// relief is one resources reading as memoryReliever.decide takes it: the guest's available
// memory of 1153 MB (its floor 256), and what the three apps hold.
func relief(availMB int, held ...int) *telemetry.NodeResources {
	r := &telemetry.NodeResources{MemTotalKB: 1153 << 10, MemAvailableKB: int64(availMB) << 10}
	for i, h := range held {
		r.Payloads = append(r.Payloads, telemetry.AppResources{Name: fmt.Sprintf("s%d", i), RSSKB: int64(h) << 10})
	}
	return r
}

// The three apps of the reliever's tests: peaks of 2048, 400 and none declared.
var reliefSpecs = []model.AppSpec{{Name: "s0", PeakMemoryMB: 2048}, {Name: "s1", PeakMemoryMB: 400}, {Name: "s2"}}

var (
	hostOut   = hostMemory{8192, 900}  // under its floor of 1228
	hostTight = hostMemory{8192, 1300} // over its floor, and not by a DIMM
	hostFine  = hostMemory{8192, 6000}
	hasDIMM   = func() bool { return true }
	noDIMM    = func() bool { return false }
)

// With the machine out of memory the app furthest over its peak, in MB, is restarted, and an
// app within its peak is never chosen, whatever its size: every combination of who is out
// (the guest under its floor on a host that cannot spare a step; the host under its own floor
// with nothing on its way back) and who is over.
func TestTheAppFurthestOverItsPeakIsRestartedWhenTheMachineIsOut(t *testing.T) {
	t0 := time.Date(2026, 10, 7, 12, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		name      string
		host      hostMemory
		r         *telemetry.NodeResources
		giving    bool
		removable func() bool
		want      string
	}{
		{"the guest short, the host with nothing to give: the one over its peak", hostTight, relief(100, 1500, 520, 3000), false, noDIMM, "s1"},
		{"...the same with the host under its floor", hostOut, relief(100, 1500, 520, 3000), false, noDIMM, "s1"},
		{"furthest over in MB, not by ratio: 300 over 2048 beats 200 over 400", hostTight, relief(100, 2348, 600, 0), false, noDIMM, "s0"},
		{"nobody over its peak: nobody, however large", hostTight, relief(100, 2048, 400, 3000), false, noDIMM, ""},
		{"an app with no declared memory is never chosen", hostTight, relief(100, 100, 100, 9000), false, noDIMM, ""},
		{"an app that could not be read is not chosen", hostTight, relief(100, 0, 0, 0), false, noDIMM, ""},
		{"the guest short on a host with memory to give grows instead", hostFine, relief(100, 1500, 520), false, hasDIMM, ""},
		{"the host out, the guest with room and a DIMM, nothing coming back: the one over", hostOut, relief(700, 1500, 520), false, hasDIMM, "s1"},
		{"...but not while a DIMM is on its way back", hostOut, relief(700, 1500, 520), true, hasDIMM, ""},
		{"...nor from a guest with no DIMM to give: the memory would not reach the host", hostOut, relief(700, 1500, 520), false, noDIMM, ""},
		{"...nor when what the app holds would not let a DIMM go: 300 + 420 - 256 is under twice the floor", hostOut, relief(300, 1500, 420), false, hasDIMM, ""},
		{"...and it is when it would: 300 + 480 - 256", hostOut, relief(300, 1500, 480), false, hasDIMM, "s1"},
		{"a host over its floor asks nothing of a guest with room", hostTight, relief(700, 1500, 520), false, hasDIMM, ""},
		{"an unread host restarts nothing", hostMemory{}, relief(100, 1500, 520), false, hasDIMM, ""},
		{"a host whose available memory is unread restarts nothing", hostMemory{8192, 0}, relief(100, 1500, 520), false, hasDIMM, ""},
		{"an unread guest restarts nothing", hostOut, &telemetry.NodeResources{}, false, hasDIMM, ""},
	} {
		m := &memoryReliever{}
		if app, _, _ := m.decide(t0, c.host, c.r, c.giving, c.removable, reliefSpecs); app != "" {
			t.Errorf("%s: %q was chosen at the first reading", c.name, app)
		}
		app, held, peak := m.decide(t0.Add(time.Minute), c.host, c.r, c.giving, c.removable, reliefSpecs)
		if app != c.want {
			t.Errorf("%s: chose %q at the second reading, want %q", c.name, app, c.want)
		}
		if app == "s1" && c.r.Payloads[1].RSSKB == 520<<10 && (held != 520 || peak != 400) {
			t.Errorf("%s: s1 reported at %d MB with a peak of %d, want 520 and 400", c.name, held, peak)
		}
	}
	// What an app has in swap is its own too: 300 MB held and 150 parked is over a peak of 400.
	m := &memoryReliever{}
	r := relief(100, 0, 300)
	r.Payloads[1].SwapKB = 150 << 10
	m.decide(t0, hostTight, r, false, noDIMM, reliefSpecs)
	if app, held, _ := m.decide(t0.Add(time.Minute), hostTight, r, false, noDIMM, reliefSpecs); app != "s1" || held != 450 {
		t.Errorf("swap not counted: chose %q at %d MB, want s1 at 450", app, held)
	}
}

// One reading with the machine out restarts nothing: a host pushed under its floor is often back
// over it by the next. The readings have to be in a row, and after a restart nothing more is
// restarted for memRelieveEvery, however the readings go.
func TestARestartNeedsTwoReadingsInARowAndIsPaced(t *testing.T) {
	t0 := time.Date(2026, 10, 7, 12, 0, 0, 0, time.UTC)
	out, fine := relief(100, 0, 520), relief(700, 0, 520)
	at := func(min int) time.Time { return t0.Add(time.Duration(min) * time.Minute) }
	m := &memoryReliever{}
	step := func(min int, host hostMemory, r *telemetry.NodeResources) string {
		app, _, _ := m.decide(at(min), host, r, false, noDIMM, reliefSpecs)
		return app
	}
	if got := step(0, hostTight, out); got != "" {
		t.Fatalf("restarted %q at the first reading", got)
	}
	if got := step(1, hostFine, fine); got != "" {
		t.Fatalf("restarted %q with the machine fine", got)
	}
	if got := step(2, hostTight, out); got != "" {
		t.Fatalf("restarted %q at a first reading after a break: the two were not in a row", got)
	}
	if got := step(3, hostTight, out); got != "s1" {
		t.Fatalf("at the second reading in a row chose %q, want s1", got)
	}
	for min := 4; min < 3+int(memRelieveEvery/time.Minute); min++ {
		if got := step(min, hostTight, out); got != "" {
			t.Fatalf("restarted %q %d minutes after the last restart", got, min-3)
		}
	}
	if got := step(3+int(memRelieveEvery/time.Minute), hostTight, out); got != "s1" {
		t.Errorf("with the machine still out after the pace, chose %q, want s1 again", got)
	}
}

// fakeRestarter is the guest as restartForMemory drives it.
type fakeRestarter struct {
	calls   []string
	stopErr error
}

func (f *fakeRestarter) AppStop(_ context.Context, unit string) error {
	f.calls = append(f.calls, "stop "+unit)
	return f.stopErr
}
func (f *fakeRestarter) AppStart(_ context.Context, unit string) error {
	f.calls = append(f.calls, "start "+unit)
	return nil
}

// The restart is the app's serving unit stopped and then started, and it is counted for the
// household's notice. An app that fails to stop is started all the same, and one the node does
// not know is left alone.
func TestRestartForMemoryStopsAndStartsTheAppsUnit(t *testing.T) {
	cfg := Config{Apps: []model.AppSpec{{Name: "audiobookshelf", Unit: "briard-audiobookshelf-abs.service"}}}
	for _, stopErr := range []error{nil, errors.New("timed out")} {
		g, am := &fakeRestarter{stopErr: stopErr}, &appMemoryAlerter{}
		cfg.restartForMemory(context.Background(), g, am, "audiobookshelf", 520, 400, hostOut, t.Logf)
		if want := []string{"stop briard-audiobookshelf-abs.service", "start briard-audiobookshelf-abs.service"}; !slices.Equal(g.calls, want) {
			t.Errorf("stop error %v: calls %v, want %v", stopErr, g.calls, want)
		}
		if len(am.restarts["audiobookshelf"]) != 1 {
			t.Errorf("stop error %v: the restart was not counted: %v", stopErr, am.restarts)
		}
	}
	g, am := &fakeRestarter{}, &appMemoryAlerter{}
	cfg.restartForMemory(context.Background(), g, am, "unknown", 520, 400, hostOut, t.Logf)
	if len(g.calls) != 0 || len(am.restarts) != 0 {
		t.Errorf("an app the node does not hold: calls %v, counted %v", g.calls, am.restarts)
	}
}

// The shrinker says what a sample left on its way back to the host, which is what stops an app
// being restarted for memory the guest is already returning: true when a DIMM was asked for, is
// still leaving, or the VM could not be read; false only when the sample found nothing to give.
func TestTheShrinkerSaysWhetherAnythingIsOnItsWayBack(t *testing.T) {
	t0 := time.Unix(1_700_000_000, 0)
	roomy := &telemetry.NodeResources{MemAvailableKB: 1100 << 10, MemTotalKB: 2000 << 10}
	tight := &telemetry.NodeResources{MemAvailableKB: 700 << 10, MemTotalKB: 2000 << 10}
	pressed := &telemetry.NodeResources{MemAvailableKB: 1100 << 10, MemTotalKB: 2000 << 10, MemPSISome60: 8}
	for _, c := range []struct {
		name string
		r    *telemetry.NodeResources
		vm   *fakeMemVM
		want bool
	}{
		{"room, and the DIMM asked for", roomy, &fakeMemVM{mem: dimms(1024, "mm")}, true},
		{"no room", tight, &fakeMemVM{mem: dimms(1024, "mm")}, false},
		{"room but under pressure: nothing asked", pressed, &fakeMemVM{mem: dimms(1024, "mm")}, false},
		{"room and no DIMM at all", roomy, &fakeMemVM{mem: dimms(1024, "")}, false},
		{"a VM that could not be read", roomy, &fakeMemVM{memErr: errors.New("qmp down")}, true},
		{"an unread guest", &telemetry.NodeResources{}, &fakeMemVM{mem: dimms(1024, "mm")}, false},
	} {
		s := &memoryShrinker{giving: !c.want}
		s.shrink(context.Background(), t0, c.r, c.vm, nil, 0, t.Logf)
		if s.giving != c.want {
			t.Errorf("%s: giving = %t, want %t", c.name, s.giving, c.want)
		}
	}
	// A DIMM still leaving at the next sample is still on its way.
	vm, s := &fakeMemVM{mem: dimms(1024, "mm"), onRemove: func(d *platform.DIMM) { d.Leaving = true }}, &memoryShrinker{}
	s.shrink(context.Background(), t0, roomy, vm, nil, 0, t.Logf)
	s.giving = false
	s.shrink(context.Background(), t0.Add(30*time.Second), roomy, vm, nil, 0, t.Logf)
	if !s.giving {
		t.Error("a DIMM still leaving was not counted as on its way back")
	}
}

// A guest that stays short is refused again every minute, so one refused within the last two
// is still out of memory and one not refused for longer is no longer asking: what keeps the
// notice that the machine has no memory to give from closing on the guest's size alone.
func TestARefusalIsRecentForTwoOfItsOwnIntervals(t *testing.T) {
	t0 := time.Date(2026, 10, 7, 12, 0, 0, 0, time.UTC)
	m := &memoryGrower{}
	if m.refusedLately(t0) {
		t.Error("never refused, yet refused lately")
	}
	m.refused(t0)
	for _, c := range []struct {
		after time.Duration
		want  bool
	}{{0, true}, {memRefusedFor, true}, {2*memRefusedFor - time.Second, true}, {2 * memRefusedFor, false}, {time.Hour, false}} {
		if got := m.refusedLately(t0.Add(c.after)); got != c.want {
			t.Errorf("%s after a refusal: refusedLately = %t, want %t", c.after, got, c.want)
		}
	}
}
