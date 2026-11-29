package host

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"time"

	"briard.io/agent/platform"
	"briard.io/shared/notify"
	"briard.io/shared/telemetry"
)

// The guest's memory: how far it may grow, growing it, and taking it back.
//
// The guest starts small and grows, one platform.MemoryStepMB at a time, because no size chosen at
// install is right: sized for the worst case it hoards the household's RAM, for the common case it
// is OOM-killed, and the common case cannot be measured before the household has installed
// anything. What it grew by goes back to the host once it has had room to spare for long enough
// (memoryShrinker), a DIMM at a time, so a burst costs the household's machine its memory for
// about as long as the burst lasts. Every launch boots at its boot size (bootMemoryMB) whatever
// the last one held, which returns the DIMMs a running guest could not give back and keeps a rare
// leak from being carried into every boot after it. The cost: a guest that genuinely needs more
// re-grows, one window at a time, in zram meanwhile rather than out of memory.

// hostMemoryReserveMB is what the guest may never grow into: the host's own OS, the agent and
// QEMU's overhead. The report card refuses a host below 4 GB (3584 MB as the OS reports it), so
// the smallest admitted host can still grow its guest to ~1.5 GB.
const hostMemoryReserveMB = 2048

var errMemoryCeiling = errors.New("the guest is at its memory ceiling")

// guestMemoryCeilingMB is how far the guest may grow on a host with hostMB of RAM; 0 when that
// cannot be read, which leaves the guest at the size it boots at rather than guessing.
func guestMemoryCeilingMB(hostMB int) int {
	if c := hostMB - hostMemoryReserveMB; hostMB > 0 && c > 0 {
		return c
	}
	return 0
}

// growGuestMemory adds one step to the running guest and returns its new size. The current size
// is the VM's own answer (size), not something the agent remembers: an agent restarted while the
// guest kept running has nothing to remember it with. At the ceiling it adds nothing and returns
// errMemoryCeiling.
func growGuestMemory(ctx context.Context, hostMB int, size func(context.Context) (int, error), add func(context.Context) error) (int, error) {
	cur, err := size(ctx)
	if err != nil {
		return 0, fmt.Errorf("read the guest's memory size: %w", err)
	}
	if cur+platform.MemoryStepMB > guestMemoryCeilingMB(hostMB) {
		return cur, errMemoryCeiling
	}
	if err := add(ctx); err != nil {
		return cur, fmt.Errorf("grow the guest's memory past %d MB: %w", cur, err)
	}
	return cur + platform.MemoryStepMB, nil
}

// guestSystemMB is the guest's own share, before any app: the OS, the agent, the kernel's
// reservations. Measured, not guessed: a guest with no app boots with ~380 MB of its 964 MB
// MemTotal not available.
const guestSystemMB = 384

// memoryNeeded is what the guest must hold for its apps from their first second -- the
// system's share plus every installed app's declared minimum, with `except` left out and
// extraMB added (an install replacing or adding one app). Growth covers whatever an app
// needs beyond its minimum; this covers what it needs before growth can react.
func (cfg Config) memoryNeeded(except string, extraMB int) int {
	n := guestSystemMB + extraMB
	for _, s := range cfg.Apps {
		if s.Name != except {
			n += s.MinMemoryMB
		}
	}
	return n
}

// bootMemoryMB is the size every launch boots at: the configured size, or more when the installed
// apps' minimums say so.
func (cfg Config) bootMemoryMB() int { return max(cfg.MemoryMB, cfg.memoryNeeded("", 0)) }

// growGuestMemoryTo grows the running guest one step at a time until it holds at least needMB.
// A target above the ceiling is refused up front (errMemoryCeiling) rather than half-reached.
func growGuestMemoryTo(ctx context.Context, needMB, hostMB int, size func(context.Context) (int, error), add func(context.Context) error) error {
	if needMB > guestMemoryCeilingMB(hostMB) {
		if cur, err := size(ctx); err == nil && cur >= needMB {
			return nil // it already holds it (it booted there)
		}
		return errMemoryCeiling
	}
	for {
		cur, err := size(ctx)
		if err != nil {
			return fmt.Errorf("read the guest's memory size: %w", err)
		}
		if cur >= needMB {
			return nil
		}
		if _, err := growGuestMemory(ctx, hostMB, size, add); err != nil {
			return err
		}
	}
}

// movablePerKernel is how much movable memory the guest may hold for each unit of its kernel's.
//
// The guest can give back only memory its kernel keeps nothing of its own in, the movable zone,
// and the kernel needs memory of its own in proportion to all it manages (the page map, page
// tables, its caches), which cannot live there. So DIMMs are onlined movable until the movable
// memory would pass this many times the kernel's; the DIMM that would pass it is onlined for the
// kernel, and makes room for this many times its own size after it. Growth therefore has no end
// but the host's ceiling, and what a guest grown past the ratio cannot return is the kernel's
// share of its peak, about a quarter.
//
// Three is the Linux kernel's guidance ("ratios of up to 3:1 or even 4:1 are fine") and its
// default for the policy that keeps a ratio by itself, auto-movable. That policy is not used: under
// it a DIMM onlined for the kernel makes no room for a later DIMM to be movable, so everything
// past three times the boot memory would be the kernel's. The zone is named per DIMM, here.
const movablePerKernel = 3

// zoneMB is the VM's memory by the zone the guest holds it in: its kernel's, which is what it
// booted with and every DIMM plugged for the kernel, and the movable DIMMs.
func zoneMB(m platform.Memory) (kernel, movable int) {
	kernel = m.BaseMB
	for _, d := range m.DIMMs {
		if d.Movable {
			movable += d.MB
		} else {
			kernel += d.MB
		}
	}
	return kernel, movable
}

// nextDIMMMovable reports whether one more DIMM can be movable with the ratio kept.
func nextDIMMMovable(m platform.Memory) bool {
	kernel, movable := zoneMB(m)
	return movable+platform.MemoryStepMB <= movablePerKernel*kernel
}

// memoryVM is the VM as growing and shrinking it needs (platform.Guest), and memoryOnliner the
// guest (guestagent.Client).
type memoryVM interface {
	Memory(ctx context.Context) (platform.Memory, error)
	AddMemory(ctx context.Context, movable bool) error
	RemoveMemory(ctx context.Context, id string) error
}

type memoryOnliner interface {
	MemoryOnline(ctx context.Context, movable bool) error
	SupportsMemoryOnline() bool
}

// memoryAdding makes naming a DIMM's zone and plugging the DIMM one step. The tick grows the guest
// and so does an install, off the loop, and the zone one of them named must not be the zone the
// other's DIMM lands in.
var memoryAdding sync.Mutex

// addGuestMemory is growth's one step, as growGuestMemory takes it: choose the DIMM's zone from
// what the VM holds, have the guest online its next DIMM there, plug it. A guest that takes no
// zone from the host (none to ask, or one without the verb) onlines every DIMM for its kernel, and
// the DIMM is plugged as that. A zone that could not be named plugs nothing: a DIMM believed
// movable that the kernel took for itself is a removal refused, but one believed the kernel's
// that is movable is movable memory the ratio never counted.
func addGuestMemory(vm memoryVM, g memoryOnliner) func(context.Context) error {
	return func(ctx context.Context) error {
		memoryAdding.Lock()
		defer memoryAdding.Unlock()
		if g == nil || !g.SupportsMemoryOnline() {
			return vm.AddMemory(ctx, false)
		}
		m, err := vm.Memory(ctx)
		if err != nil {
			return fmt.Errorf("read the guest's DIMMs: %w", err)
		}
		movable := nextDIMMMovable(m)
		if err := g.MemoryOnline(ctx, movable); err != nil {
			return fmt.Errorf("name the zone of the guest's next DIMM: %w", err)
		}
		return vm.AddMemory(ctx, movable)
	}
}

// When the guest grows. Two conditions, each a number the resources verb already reports, each
// sustained so a spike is absorbed (by zram, by the kernel) rather than answered:
//
//   - Level: MemAvailable below max(memLowFloorMB, memLowShare of MemTotal) for memLowFor. It
//     already reflects zram -- parking cold memory raises it by the compression saving -- so it
//     falls only once zram stops keeping up: slow growth, a new app settling in.
//   - Pressure: memory PSI "some" (avg60) above memPressurePct for memPressureFor -- what the
//     level cannot see: a working set that does not fit, swapping in and out of zram while
//     MemAvailable looks fine.
//
// A step restarts both windows, so each later decision is measured on the guest after its last
// step; memGrowCooldown bounds how often a step can come at all, which paces the pressure rule
// (its window is shorter). Page cache never triggers either: it counts as available and stalls
// nothing.
const (
	memLowFloorMB   = 256
	memLowShare     = 0.15
	memLowFor       = 5 * time.Minute
	memPressurePct  = 10.0
	memPressureFor  = time.Minute
	memGrowCooldown = 5 * time.Minute
	// resourcesEvery paces the sample on a node where the grower is its only reader: the
	// pressure window is a minute, so a minute is the finest it can tell apart.
	resourcesEvery = time.Minute
)

// growthFloorKB is the level a guest of totalKB grows below.
func growthFloorKB(totalKB int64) int64 {
	return max(int64(memLowFloorMB)<<10, int64(float64(totalKB)*memLowShare))
}

// heldFor is how long a condition has held without a break as of now, on the clock t: started
// when it first holds, cleared when it does not.
func heldFor(t *time.Time, now time.Time, holds bool) time.Duration {
	if !holds {
		*t = time.Time{}
		return 0
	}
	if t.IsZero() {
		*t = now
	}
	return now.Sub(*t)
}

// memoryGrower holds the decision's clocks across observe cycles. Zero value ready.
type memoryGrower struct {
	lowSince, pressureSince time.Time // zero: the condition does not hold right now
	lastGrow                time.Time
}

// decide reports whether the guest should grow by a step now, given this cycle's sample. An
// unread sample (no MemTotal) says nothing, so it clears the clocks rather than extending them:
// a condition must hold across samples that were actually read.
func (m *memoryGrower) decide(now time.Time, r *telemetry.NodeResources) bool {
	if r == nil || r.MemTotalKB == 0 {
		m.lowSince, m.pressureSince = time.Time{}, time.Time{}
		return false
	}
	low := heldFor(&m.lowSince, now, r.MemAvailableKB < growthFloorKB(r.MemTotalKB))
	pressure := heldFor(&m.pressureSince, now, r.MemPSISome60 > memPressurePct)
	if !m.lastGrow.IsZero() && now.Sub(m.lastGrow) < memGrowCooldown {
		return false
	}
	if low < memLowFor && pressure < memPressureFor {
		return false
	}
	m.lastGrow = now
	m.lowSince, m.pressureSince = time.Time{}, time.Time{}
	return true
}

// When the guest gives memory back. A removal is not an attempt: once asked, the guest's kernel
// empties the DIMM by whatever that takes, swap and then the OOM killer, and a guest with nowhere
// to put what the DIMM held is a guest that loses a process, or panics. Growth can only fail safe
// and this cannot, so all of its safety is in when it is asked:
//
//   - Room: a DIMM may go when MemAvailable, less its size and that of every newer DIMM that would
//     go before it, is at least memShrinkRoom times the growth floor of the guest as it would be
//     without them. After a removal the guest holds twice what growth triggers at, the margin a
//     dynamic array keeps by halving at a quarter full, so growing and shrinking do not alternate.
//     Swap is not room.
//   - Quiet: memory PSI "some" (avg60) at or under memQuietPct, half of what growth triggers at.
//   - Both for memShrinkFor, each DIMM on its own clock. A newer DIMM's condition is the weaker
//     one, so the DIMMs whose clocks have run are always the newest: the newest is asked, and the
//     next sample, taken with it gone, asks the next. A drop that frees three DIMMs gives back
//     three at the window's end, a minute apart, and a removal restarts no clock, because the
//     older DIMMs' conditions had already counted it as gone.
//   - One at a time. While a DIMM is leaving nothing else is asked, and a removal still going
//     after memLeaveFor restarts every clock: it takes seconds from a guest at rest.
//
// The newest goes first because that keeps the zones' ratio at every step, every prefix of the
// adds having held it. A DIMM the guest refused is not asked again, which the VM remembers
// (platform.DIMM.Refused). A DIMM onlined for the kernel has a clock only while the movable memory
// that would be left, every newer movable DIMM gone, is within the ratio without it, and is asked
// only when no newer movable DIMM is still to go: taking the kernel's memory from under movable
// memory is the imbalance the ratio exists to prevent. A movable DIMM older than it does not wait
// for it.
const (
	memShrinkRoom = 2
	memQuietPct   = memPressurePct / 2
	memShrinkFor  = 30 * time.Minute
	memLeaveFor   = time.Minute
)

// memShrinkForOverride shortens the window above, and exists only for the VM test that drives a
// removal end to end on a real guest (nixosTest/agent-memory-grow.nix): a test that proves a
// thirty-minute window by waiting it out spends three quarters of its run on one idle wait, and
// becomes the longest test of its tier. With the override the VM test still runs the shipped
// binary against a real guest and asserts the host waited the configured window from the first
// sample with room, proving the clocks are wired to the value.
//
// So the VM test does not prove that the shipped value keeps a removal clear of growth, which is
// what stops the two alternating inside one piece of work.
// TestTheShrinkWindowOutlastsGrowthsWindows compares the constants directly.
//
// Never set in production: a short window hands back memory the guest is about to want again,
// and every removal moves what the DIMM held.
var memShrinkForOverride = func() time.Duration {
	d, err := time.ParseDuration(os.Getenv("BRIARD_MEMORY_SHRINK_WINDOW"))
	if err != nil || d <= 0 {
		return 0 // absent, unparseable or nonsense: the constant stands
	}
	return d
}()

func memShrinkWindow() time.Duration {
	if memShrinkForOverride > 0 {
		return memShrinkForOverride
	}
	return memShrinkFor
}

// memoryShrinker holds the removal's clocks across observe cycles. Zero value ready. The clocks
// are the agent's own: one restarted starts them again, which only waits longer.
type memoryShrinker struct {
	roomSince  map[string]time.Time // per DIMM id: since when its room condition has held
	quietSince time.Time
	asked      string    // the DIMM last asked for, until the VM says what became of it
	askedAt    time.Time // ...and when
}

// restart clears the room clocks: the guest was just grown, so no DIMM has room to go.
func (s *memoryShrinker) restart() { s.roomSince = nil }

// shrink is one sample's worth of taking memory back: it settles what the last removal became,
// keeps each DIMM's clock, and asks for at most one DIMM. The VM is read only when the sample has
// room for a step to go or a removal is unsettled, so a guest with nothing to spare costs nothing.
func (s *memoryShrinker) shrink(ctx context.Context, now time.Time, r *telemetry.NodeResources, vm memoryVM, logf func(string, ...any)) {
	if r == nil || r.MemTotalKB == 0 {
		s.roomSince, s.quietSince = nil, time.Time{}
		return
	}
	room := func(goneMB int) bool {
		gone := int64(goneMB) << 10
		return r.MemAvailableKB-gone >= memShrinkRoom*growthFloorKB(r.MemTotalKB-gone)
	}
	window := memShrinkWindow()
	quiet := heldFor(&s.quietSince, now, r.MemPSISome60 <= memQuietPct)
	if !room(platform.MemoryStepMB) && s.asked == "" {
		s.roomSince = nil
		return
	}
	m, err := vm.Memory(ctx)
	if err != nil {
		s.roomSince = nil
		logf("memory: %v", err)
		return
	}
	if m.FreedMB > 0 {
		logf("memory: the guest gave back %d MB and is at %d MB", m.FreedMB, m.MB())
	}
	for _, d := range m.DIMMs {
		if d.Leaving {
			if now.Sub(s.askedAt) >= memLeaveFor {
				s.roomSince = nil
			}
			return
		}
		if d.ID == s.asked && d.Refused {
			logf("memory: the guest refused to give %s back; it stays until the VM next starts", d.ID)
		}
	}
	s.asked = ""

	kernel, movable := zoneMB(m)
	since := make(map[string]time.Time, len(m.DIMMs))
	ask, gone, movableAhead := "", 0, false
	for i := len(m.DIMMs) - 1; i >= 0; i-- {
		d := m.DIMMs[i]
		switch {
		case d.Refused:
			continue
		case d.Movable:
			movable -= d.MB
		case movable > movablePerKernel*(kernel-d.MB):
			continue
		default:
			kernel -= d.MB
		}
		gone += d.MB
		t := s.roomSince[d.ID]
		held := heldFor(&t, now, room(gone))
		if !t.IsZero() {
			since[d.ID] = t
		}
		if ask == "" && held >= window && quiet >= window && (d.Movable || !movableAhead) {
			ask = d.ID
		}
		movableAhead = movableAhead || d.Movable
	}
	s.roomSince = since
	if ask == "" {
		return
	}
	if err := vm.RemoveMemory(ctx, ask); err != nil {
		logf("memory: %v", err)
		return
	}
	delete(s.roomSince, ask)
	s.asked, s.askedAt = ask, now
	logf("memory: asking the guest for %s back: available %d MB of %d for %s, pressure %.1f%%",
		ask, r.MemAvailableKB>>10, r.MemTotalKB>>10, window, r.MemPSISome60)
}

// memoryAlertFactor is how far past its boot size the guest grows before the household hears
// about it. Growth itself is routine and silent -- a DIMM per window is the mechanism working --
// but two and a half times the boot size is not an app settling in: it is a leak, or an app
// that outgrew what it declares.
const memoryAlertFactor = 2.5

// memoryAlert is what the guest's size says about it, asserted after each growth decision
// (atCeiling when the guest needed a step and the host had none left): unusual at
// memoryAlertFactor, critical at the ceiling, fine below the threshold -- which the guest brings
// about by giving memory back, or a relaunch does (the observe loop asserts memoryReturned when it
// next reads the VM's size, on the clock reader's cadence). The alert store makes one alert per
// change: growing, then out, then back.
func memoryAlert(node string, sizeMB, bootMB, ceilingMB int, atCeiling bool) notify.Alert {
	threshold := int(float64(bootMB) * memoryAlertFactor)
	if !atCeiling && sizeMB < threshold {
		return memoryReturned(node)
	}
	if atCeiling {
		return notify.Alert{Key: "memory", Kind: notify.Open, Severity: notify.Critical, Title: "Briard: out of memory to give",
			Body: fmt.Sprintf("the VM on machine %s has grown to %d MB, the most this host can give it (%d MB of RAM are kept for the host itself), "+
				"and it still needs more. Its apps will start failing or being restarted for lack of memory. "+
				"Restarting the VM returns what it grew; if this comes back, one of its apps needs more memory than this machine has.",
				node, sizeMB, hostMemoryReserveMB)}
	}
	return notify.Alert{Key: "memory", Kind: notify.Open, Severity: notify.Warning, Title: "Briard: memory growing unusually",
		Body: fmt.Sprintf("the VM on machine %s has grown to %d MB, %.1f times the %d MB it started with. "+
			"An app is probably leaking, or needs more than it declares. The VM can keep growing to %d MB; "+
			"restarting it returns the memory.", node, sizeMB, float64(sizeMB)/float64(bootMB), bootMB, ceilingMB)}
}

// memoryReturned resolves the memory alert: the guest is back at a size that is not unusual.
func memoryReturned(node string) notify.Alert {
	return notify.Alert{Key: "memory", Kind: notify.Resolved, Title: "Briard: the VM's memory is back to normal",
		Body: fmt.Sprintf("the VM on machine %s is back at an ordinary size.", node)}
}
