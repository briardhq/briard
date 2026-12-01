package host

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"time"

	"briard.io/agent/platform"
	"briard.io/agent/reportcard"
	"briard.io/shared/model"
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
// about as long as the burst lasts. Every launch boots at the same size (Config.MemoryMB) whatever
// the last one held, which returns the DIMMs a running guest could not give back and keeps a rare
// leak from being carried into every boot after it, and is grown before its apps start to what
// they are expected to hold (plugAppMemory): as DIMMs, so a figure declared too high goes back
// like any other memory the guest has no use for. The cost: a guest that genuinely needs more
// grows again, a DIMM at each reading that finds it short.

// The host's floor is what the guest's growth leaves the machine it runs on: a share of its RAM,
// and never less than hostFloorMinMB. A share, because the machine may be anything from a laptop
// in a drawer, whose own system needs a few hundred MB, to the desktop somebody works at; what
// tells them apart is not a setting but the reading: growth is allowed by what the host has
// available now (hostMemory), so a machine whose owner is using its memory gives the guest less.
const (
	hostFloorShare = 0.15
	hostFloorMinMB = 512
)

// hostMemoryFloorMB is the floor of a host with totalMB of RAM.
func hostMemoryFloorMB(totalMB int) int {
	return max(hostFloorMinMB, int(float64(totalMB)*hostFloorShare))
}

// hostMemory is the host's memory as its OS reports it this moment (reportcard.MemTotalMB and
// MemAvailableMB); a zero is a reading that could not be taken.
type hostMemory struct{ TotalMB, AvailableMB int }

func readHostMemory() hostMemory {
	return hostMemory{TotalMB: reportcard.MemTotalMB(), AvailableMB: reportcard.MemAvailableMB()}
}

// spares reports whether the host would keep its floor after giving mb more to the guest. A
// reading that could not be taken spares nothing: the guest stays at its size rather than grow
// on a guess.
func (h hostMemory) spares(mb int) bool {
	return h.TotalMB > 0 && h.AvailableMB > 0 && h.AvailableMB-mb >= hostMemoryFloorMB(h.TotalMB)
}

// short reports whether the host is under its floor now: the guest then gives back at once what
// it has room for (memoryShrinker). An unread host is not short.
func (h hostMemory) short() bool {
	return h.TotalMB > 0 && h.AvailableMB > 0 && h.AvailableMB < hostMemoryFloorMB(h.TotalMB)
}

var errNoHostMemory = errors.New("the host has no memory to give the guest")

// guestMemoryCeilingMB is the most the guest could ever hold on a host with hostMB of RAM, the
// host's floor left out: what a launch reserves DIMM slots for. 0 when the host's RAM cannot be
// read, which leaves the guest at the size it boots at rather than guessing. Whether the guest may
// grow at a given moment is the host's reading (hostMemory.spares), not this.
func guestMemoryCeilingMB(hostMB int) int {
	if c := hostMB - hostMemoryFloorMB(hostMB); hostMB > 0 && c > 0 {
		return c
	}
	return 0
}

// growGuestMemory adds one step to the running guest and returns its new size. The current size
// is the VM's own answer (size), not something the agent remembers: an agent restarted while the
// guest kept running has nothing to remember it with. When the host would not keep its floor
// after the step it adds nothing and returns errNoHostMemory.
func growGuestMemory(ctx context.Context, host hostMemory, size func(context.Context) (int, error), add func(context.Context) error) (int, error) {
	cur, err := size(ctx)
	if err != nil {
		return 0, fmt.Errorf("read the guest's memory size: %w", err)
	}
	if !host.spares(platform.MemoryStepMB) || cur+platform.MemoryStepMB > guestMemoryCeilingMB(host.TotalMB) {
		return cur, errNoHostMemory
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

// memoryNeeded is what the guest is expected to hold with its apps running -- the system's share
// plus what every installed app typically holds, with `except` left out and extraMB added (an
// install replacing or adding one app). Growth covers whatever an app needs beyond that; this
// covers what it needs before growth can react.
func (cfg Config) memoryNeeded(except string, extraMB int) int {
	n := guestSystemMB + extraMB
	for _, s := range cfg.Apps {
		if s.Name != except {
			n += s.MinMemoryMB
		}
	}
	return n
}

// expectedMemoryMB is the size a launch leaves the guest at once its apps' memory is plugged:
// the boot size, or more when the installed apps' figures say so. What the guest is measured
// against when it is said to have grown unusually (memoryAlert).
func (cfg Config) expectedMemoryMB() int { return max(cfg.MemoryMB, cfg.memoryNeeded("", 0)) }

// plugAppMemory grows a guest just launched, from the size it booted at to what its installed
// apps are expected to hold, before they start. As DIMMs and not as boot memory, because the
// figures are forecasts: what an app does not come to use is given back after the release's
// window like any other memory the guest has room for, and on a host that commits memory when it
// is given, only what is used stays committed past it. A host that cannot spare all of it gives
// what it can and the apps start regardless: a launch, unlike an install, has nobody to refuse,
// and a guest that then runs short says so by the path growth already has.
func (cfg Config) plugAppMemory(ctx context.Context, host hostMemory, size func(context.Context) (int, error), add func(context.Context) error, logf func(string, ...any)) {
	need := cfg.memoryNeeded("", 0)
	if need <= cfg.MemoryMB {
		return
	}
	switch got, err := growGuestMemoryToward(ctx, need, host, size, add); {
	case errors.Is(err, errNoHostMemory):
		logf("memory: the guest starts its apps at %d MB of the %d MB they are expected to hold: this machine has no more to give (%d MB free of %d, its floor %d)",
			got, need, host.AvailableMB, host.TotalMB, hostMemoryFloorMB(host.TotalMB))
	case err != nil:
		logf("memory: the guest starts its apps at %d MB of the %d MB they are expected to hold: %v", got, need, err)
	default:
		logf("memory: the guest holds %d MB for its apps before they start (%d MB expected)", got, need)
	}
}

// growGuestMemoryToward grows the running guest one step at a time until it holds at least
// needMB or the host has no more to give, and returns the size it reached: growGuestMemoryTo
// without the refusal up front, for a caller that takes what there is. host is one reading, each
// step counted against it.
func growGuestMemoryToward(ctx context.Context, needMB int, host hostMemory, size func(context.Context) (int, error), add func(context.Context) error) (int, error) {
	cur, err := size(ctx)
	if err != nil {
		return 0, fmt.Errorf("read the guest's memory size: %w", err)
	}
	for cur < needMB {
		if cur, err = growGuestMemory(ctx, host, size, add); err != nil {
			return cur, err
		}
		host.AvailableMB -= platform.MemoryStepMB
	}
	return cur, nil
}

// growGuestMemoryTo grows the running guest one step at a time until it holds at least needMB.
// A target the host cannot give in full is refused up front (errNoHostMemory) rather than
// half-reached; host is one reading, and each step is counted against it, since a DIMM the guest
// has not used yet is not yet missing from the host's own reading.
func growGuestMemoryTo(ctx context.Context, needMB int, host hostMemory, size func(context.Context) (int, error), add func(context.Context) error) error {
	cur, err := size(ctx)
	if err != nil {
		return fmt.Errorf("read the guest's memory size: %w", err)
	}
	if cur >= needMB {
		return nil // it already holds it (it booted there)
	}
	steps := (needMB - cur + platform.MemoryStepMB - 1) / platform.MemoryStepMB
	if !host.spares(steps*platform.MemoryStepMB) || cur+steps*platform.MemoryStepMB > guestMemoryCeilingMB(host.TotalMB) {
		return errNoHostMemory
	}
	for range steps {
		if _, err := growGuestMemory(ctx, host, size, add); err != nil {
			return err
		}
		host.AvailableMB -= platform.MemoryStepMB
	}
	return nil
}

// movablePerKernel is how much movable memory the guest may hold for each unit of its kernel's.
//
// The guest can give back only memory its kernel keeps nothing of its own in, the movable zone,
// and the kernel needs memory of its own in proportion to all it manages (the page map, page
// tables, its caches), which cannot live there. So DIMMs are onlined movable until the movable
// memory would pass this many times the kernel's; the DIMM that would pass it is onlined for the
// kernel, and makes room for this many times its own size after it. Growth therefore has no end
// but what the host has to give, and what a guest grown past the ratio cannot return is the kernel's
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
	MemorySwap(ctx context.Context, devices, deviceMB int, keepKB int64) error
	SupportsMemorySwap() bool
}

// The guest's zram follows its DIMMs: one more zram device for every two DIMMs it holds, each the
// size of one DIMM, so what zram may hold stays at half the guest's memory or just under, as it
// is at boot, and is never without bound however far the guest once grew. The kernel takes
// maxSwapDevices of them beside the boot device; DIMMs past that add none.
const (
	maxSwapDevices = 23
	swapDeviceMB   = platform.MemoryStepMB
)

// swapDevicesFor is how many zram devices, beside its boot one, a guest holding dimms DIMMs has.
func swapDevicesFor(dimms int) int { return min(maxSwapDevices, dimms/2) }

// memoryAdding makes naming a DIMM's zone and plugging the DIMM one step. The tick grows the guest
// and so does an install, off the loop, and the zone one of them named must not be the zone the
// other's DIMM lands in.
var memoryAdding sync.Mutex

// addGuestMemory is growth's one step, as growGuestMemory takes it: choose the DIMM's zone from
// what the VM holds, have the guest online its next DIMM there, plug it, and tell the guest how
// many zram devices go with the DIMMs it now holds. A guest that takes no zone from the host (none
// to ask, or one without the verb) onlines every DIMM for its kernel, and the DIMM is plugged as
// that. A zone that could not be named plugs nothing: a DIMM believed movable that the kernel
// took for itself is a removal refused, but one believed the kernel's that is movable is movable
// memory the ratio never counted. A zram device that could not be added is said and no more: the
// DIMM is in, and the next step states the number again.
func addGuestMemory(vm memoryVM, g memoryOnliner, logf func(string, ...any)) func(context.Context) error {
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
		if err := vm.AddMemory(ctx, movable); err != nil {
			return err
		}
		if g.SupportsMemorySwap() {
			if err := g.MemorySwap(ctx, swapDevicesFor(len(m.DIMMs)+1), swapDeviceMB, 0); err != nil {
				logf("memory: the guest's zram did not follow its %d DIMMs: %v", len(m.DIMMs)+1, err)
			}
		}
		return nil
	}
}

// When the guest grows. Two conditions:
//
//   - Level: MemAvailable below max(memLowFloorMB, memLowShare of MemTotal), on one reading. The
//     guest is read at every cycle (memory.read, one file), because this is the condition that
//     warns: a guest whose apps want more than it has drops its file cache first, which stalls
//     nothing, and when there is none left it stops altogether, the host's channel with it,
//     until its kernel kills something. Between the floor and that there are seconds, so a
//     reading under the floor is answered at once. A dip of a second is answered too; that costs
//     one DIMM, which the guest gives back (memoryShrinker).
//   - Pressure: memory PSI "some" (avg60) above memPressurePct for memPressureFor -- what the
//     level cannot see: a working set that does not fit, swapping in and out of zram while
//     MemAvailable looks fine. Read once a minute with the rest of the resources, and paced by
//     memGrowCooldown, since its window is short and a step takes a while to show in an average.
//
// A step restarts the pressure window, so each later decision is measured on the guest after its
// last step. Page cache never triggers either: it counts as available and stalls nothing. A host
// with nothing to give is not asked again for memRefusedFor, by either rule.
const (
	memLowFloorMB   = 256
	memLowShare     = 0.15
	memPressurePct  = 10.0
	memPressureFor  = time.Minute
	memGrowCooldown = 5 * time.Minute
	memRefusedFor   = time.Minute
	// resourcesEvery paces the resources sample on a node where the grower is its only reader:
	// the pressure window is a minute, so a minute is the finest it can tell apart.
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
	pressureSince time.Time // zero: the condition does not hold right now
	lastGrow      time.Time
	refusedAt     time.Time // when the host last had nothing to give
}

// decide reports how many steps the guest should grow by now, given this cycle's reading: the
// level as read this cycle, the pressure as last sampled. None, one, or two when the reading is
// under half the floor: a guest that far down has less time than one step buys it. An unread
// guest (no MemTotal) says nothing, so it clears the clock rather than extending it: a condition
// must hold across readings that were actually taken.
func (m *memoryGrower) decide(now time.Time, r *telemetry.NodeResources) int {
	if r == nil || r.MemTotalKB == 0 {
		m.pressureSince = time.Time{}
		return 0
	}
	floor := growthFloorKB(r.MemTotalKB)
	low := r.MemAvailableKB < floor
	pressure := heldFor(&m.pressureSince, now, r.MemPSISome60 > memPressurePct)
	if !m.refusedAt.IsZero() && now.Sub(m.refusedAt) < memRefusedFor {
		return 0
	}
	paced := !m.lastGrow.IsZero() && now.Sub(m.lastGrow) < memGrowCooldown
	if !low && (pressure < memPressureFor || paced) {
		return 0
	}
	m.lastGrow = now
	m.pressureSince = time.Time{}
	if r.MemAvailableKB < floor/2 {
		return 2
	}
	return 1
}

// refused records that the host had nothing to give at now, which holds both rules back for
// memRefusedFor: a guest under its floor would otherwise ask, and be told so, at every cycle.
func (m *memoryGrower) refused(now time.Time) { m.refusedAt = now }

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
	swapKept   bool      // the last ask stopped at a zram device the guest would not drop: said once
	// giving is what the last sample left on its way back to the host, or could not rule out: a
	// DIMM asked for or still leaving, or a VM that could not be read. False only when the sample
	// positively found nothing to give (memoryReliever asks).
	giving bool
}

// restart clears the room clocks: the guest was just grown, so no DIMM has room to go.
func (s *memoryShrinker) restart() { s.roomSince = nil }

// shrink is one sample's worth of taking memory back: it settles what the last removal became,
// keeps each DIMM's clock, and asks for at most one DIMM whose conditions have held for window
// (taking first, through sw, the zram device a pair of DIMMs carries when this one breaks the pair):
// memShrinkWindow, or no time at all when the host is under its own floor (hostMemory.short), since
// memory the guest is not using is then what the host is missing. The VM is read only when the sample has
// room for a step to go or a removal is unsettled, so a guest with nothing to spare costs nothing.
func (s *memoryShrinker) shrink(ctx context.Context, now time.Time, r *telemetry.NodeResources, vm memoryVM, sw memoryOnliner, window time.Duration, logf func(string, ...any)) {
	s.giving = false
	if r == nil || r.MemTotalKB == 0 {
		s.roomSince, s.quietSince = nil, time.Time{}
		return
	}
	room := func(goneMB int) bool {
		gone := int64(goneMB) << 10
		return r.MemAvailableKB-gone >= memShrinkRoom*growthFloorKB(r.MemTotalKB-gone)
	}
	quietNow := r.MemPSISome60 <= memQuietPct
	quiet := heldFor(&s.quietSince, now, quietNow)
	if !room(platform.MemoryStepMB) && s.asked == "" {
		s.roomSince = nil
		return
	}
	s.giving = true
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
		has := room(gone)
		held := heldFor(&t, now, has)
		if !t.IsZero() {
			since[d.ID] = t
		}
		// has and quietNow, said outright: with no window to wait, a clock at zero is also what a
		// condition that does not hold reads as.
		if ask == "" && has && quietNow && held >= window && quiet >= window && (d.Movable || !movableAhead) {
			ask = d.ID
		}
		movableAhead = movableAhead || d.Movable
	}
	s.roomSince = since
	if ask == "" {
		s.giving = false
		return
	}
	// A release that breaks a pair of DIMMs takes the pair's zram device first (swapDevicesFor).
	// The guest drops it only with room for what it holds beside the room the DIMM needs, and a
	// device that stays keeps its DIMM: the clocks run on, and the next sample asks again.
	if n := len(m.DIMMs); sw != nil && sw.SupportsMemorySwap() && swapDevicesFor(n-1) < swapDevicesFor(n) {
		var goneKB int64
		for _, d := range m.DIMMs {
			if d.ID == ask {
				goneKB = int64(d.MB) << 10
			}
		}
		keepKB := goneKB + memShrinkRoom*growthFloorKB(r.MemTotalKB-goneKB)
		if err := sw.MemorySwap(ctx, swapDevicesFor(n-1), swapDeviceMB, keepKB); err != nil {
			if !s.swapKept {
				logf("memory: %s stays for now: the guest kept the zram device that goes with it (%v)", ask, err)
			}
			s.swapKept = true
			return
		}
		s.swapKept = false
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

// When an app is restarted for memory. The kernel's killer knows only sizes and takes the
// largest process; what an app is expected to hold is the catalog's to say (its peak), so the
// agent can do better than the kernel while there is still time: restart the app that is furthest
// over what it is expected to hold, and leave alone every app that is within it, whatever its
// size. Only when the machine has run out:
//
//   - the guest is under its growth floor and the host cannot spare it a step, or
//   - the host is under its own floor, nothing is on its way back from the guest
//     (memoryShrinker.giving), and what the app holds would, given up, leave the guest room
//     for a DIMM it holds to go: a restart that returns nothing to the host is not made;
//
// and only once that has held at memRelieveSamples resources readings in a row, a minute apart:
// a host pushed under its floor trims its other programs and is often back over it within the
// minute, and a restart costs the household whatever the app was doing. Then one app, and
// nothing more for memRelieveEvery, which is the time the freed memory takes to show: the app
// starting again, the guest's next reading, a DIMM going back.
//
// Furthest over in MB, not as a ratio: the memory is what is missing. With no app over its peak
// nobody is chosen; the household hears that the machine has no memory to give (memoryAlert),
// and the kernel's killer is what is left. Every reading has to have been taken: an unread host
// or guest restarts nothing.
const (
	memRelieveSamples = 2
	memRelieveEvery   = 5 * time.Minute
)

// memoryReliever holds that decision's count and pace across resources readings. Zero value ready.
type memoryReliever struct {
	samples int       // readings in a row at which the machine had run out
	last    time.Time // when an app was last restarted
}

// decide takes one resources reading and names the app to restart now, with what it holds and
// its peak, or "". giving is the shrinker's word on this reading; removable is asked, at most
// once and only when the answer decides, whether the guest holds a DIMM it could give back.
func (m *memoryReliever) decide(now time.Time, host hostMemory, r *telemetry.NodeResources, giving bool, removable func() bool, specs []model.AppSpec) (app string, heldMB, peakMB int) {
	if host.TotalMB <= 0 || host.AvailableMB <= 0 || r == nil || r.MemTotalKB == 0 {
		m.samples = 0
		return "", 0, 0
	}
	guestOut := r.MemAvailableKB < growthFloorKB(r.MemTotalKB) && !host.spares(platform.MemoryStepMB)
	hostOut := host.short() && !giving
	if !guestOut && !hostOut {
		m.samples = 0
		return "", 0, 0
	}
	if m.samples++; m.samples < memRelieveSamples || (!m.last.IsZero() && now.Sub(m.last) < memRelieveEvery) {
		return "", 0, 0
	}
	peaks := make(map[string]int, len(specs))
	for _, s := range specs {
		peaks[s.Name] = s.PeakMemoryMB
	}
	over := 0
	for _, p := range r.Payloads {
		peak, held := peaks[p.Name], int((p.RSSKB+p.SwapKB)>>10)
		if peak > 0 && p.RSSKB > 0 && held-peak > over {
			app, heldMB, peakMB, over = p.Name, held, peak, held-peak
		}
	}
	if app == "" {
		return "", 0, 0
	}
	// For the host's sake alone, only a restart that lets a DIMM go: what the app holds, given
	// up, has to leave the guest the room a removal needs (memoryShrinker's own condition), and
	// there has to be a DIMM to remove. Otherwise the memory stays in the guest and the host
	// has gained nothing for what the household lost.
	if !guestOut {
		step := int64(platform.MemoryStepMB) << 10
		if r.MemAvailableKB+int64(heldMB)<<10-step < memShrinkRoom*growthFloorKB(r.MemTotalKB-step) || !removable() {
			return "", 0, 0
		}
	}
	m.samples, m.last = 0, now
	return app, heldMB, peakMB
}

// memoryAlertFactor is how far past the size its apps are expected to hold (expectedMemoryMB)
// the guest grows before the household hears
// about it. Growth itself is routine and silent -- a DIMM per window is the mechanism working --
// but two and a half times that size is not an app settling in: it is a leak, or an app
// that outgrew what it declares.
const memoryAlertFactor = 2.5

// memoryAlert is what the guest's size says about it, asserted after each growth decision (short
// when the guest needed a step and the host had none to give): unusual at memoryAlertFactor,
// critical when the host has none, fine below the threshold -- which the guest brings about by
// giving memory back, or a relaunch does (the observe loop asserts memoryReturned when it next
// reads the VM's size, on the clock reader's cadence). The alert store makes one alert per
// change: growing, then out, then back.
func memoryAlert(node string, sizeMB, expectedMB int, host hostMemory, short bool) notify.Alert {
	threshold := int(float64(expectedMB) * memoryAlertFactor)
	if !short && sizeMB < threshold {
		return memoryReturned(node)
	}
	if short {
		return notify.Alert{Key: "memory", Kind: notify.Open, Severity: notify.Critical, Title: "Briard: out of memory to give",
			Body: fmt.Sprintf("the VM on machine %s holds %d MB and needs more, and this machine has none to give it: its other programs have claimed all but %d MB, "+
				"and %d MB are kept for the machine itself. Its apps will start failing or being restarted for lack of memory. "+
				"Closing other programs on this machine gives the VM room; if this comes back with nothing else running, "+
				"one of its apps needs more memory than this machine has.",
				node, sizeMB, host.AvailableMB, hostMemoryFloorMB(host.TotalMB))}
	}
	return notify.Alert{Key: "memory", Kind: notify.Open, Severity: notify.Warning, Title: "Briard: memory growing unusually",
		Body: fmt.Sprintf("the VM on machine %s has grown to %d MB, %.1f times the %d MB its apps are expected to hold. "+
			"An app is probably leaking, or needs more than it declares. The VM can keep growing while this machine has memory free; "+
			"it gives the memory back once it no longer needs it, and restarting it returns it at once.", node, sizeMB, float64(sizeMB)/float64(expectedMB), expectedMB)}
}

// memoryReturned resolves the memory alert: the guest is back at a size that is not unusual.
func memoryReturned(node string) notify.Alert {
	return notify.Alert{Key: "memory", Kind: notify.Resolved, Title: "Briard: the VM's memory is back to normal",
		Body: fmt.Sprintf("the VM on machine %s is back at an ordinary size.", node)}
}

// memoryReader is the guest as the level rule reads it at every cycle (guestagent.Client): its
// memory this moment, by a verb an older guest may not answer.
type memoryReader interface {
	MemoryRead(ctx context.Context) (totalKB, availableKB int64, err error)
	SupportsMemoryRead() bool
}

// appRestarter is the guest as restarting an app needs it (guestagent.Client).
type appRestarter interface {
	AppStop(ctx context.Context, unit string) error
	AppStart(ctx context.Context, unit string) error
}

// restartForMemory restarts app, which memoryReliever chose, and has the household told: the
// app's serving unit stopped and started, off the loop as an act of the agent's own, since a
// stop takes as long as the app takes to put down what it holds. The restart is counted with the
// kernel's kills for the app (appMemoryAlerter), so one that keeps happening is said to.
func (cfg Config) restartForMemory(ctx context.Context, r any, am *appMemoryAlerter, app string, heldMB, peakMB int, host hostMemory, logf func(string, ...any)) {
	g, ok := r.(appRestarter)
	unit := ""
	for _, s := range cfg.Apps {
		if s.Name == app {
			unit = s.Unit
		}
	}
	if !ok || unit == "" {
		logf("memory: %s holds %d MB, %d over its peak, with this machine out of memory, and cannot be restarted from here", app, heldMB, heldMB-peakMB)
		return
	}
	logf("memory: restarting %s: this machine is out of memory (%d MB free of %d, its floor %d) and %s holds %d MB, %d over its peak of %d",
		app, host.AvailableMB, host.TotalMB, hostMemoryFloorMB(host.TotalMB), app, heldMB, heldMB-peakMB, peakMB)
	if cfg.acts.runInternal("app-restart", func() {
		actx, cancel := cfg.beat.budget(context.WithoutCancel(ctx), 3*time.Minute)
		defer cancel()
		if err := g.AppStop(actx, unit); err != nil {
			logf("memory: stop %s: %v (starting it regardless)", app, err)
		}
		if err := g.AppStart(actx, unit); err != nil {
			logf("memory: start %s after its restart for memory: %v", app, err)
			return
		}
		logf("memory: restarted %s", app)
	}) {
		am.restarted(app, time.Now())
	} else {
		logf("memory: %s is not restarted now: another act is in progress on this machine", app)
	}
}

// refusedLately reports whether the host had nothing to give the guest within the last two
// refusals' worth of time: a guest that stays short asks again every memRefusedFor, so one that
// has not been refused for twice that is no longer asking. While it holds, the guest is out of
// memory whatever its size, and the notice that says so stands.
func (m *memoryGrower) refusedLately(now time.Time) bool {
	return !m.refusedAt.IsZero() && now.Sub(m.refusedAt) < 2*memRefusedFor
}
