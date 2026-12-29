package host

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"briard.io/agent/platform"
	"briard.io/agent/reportcard"
	"briard.io/shared/notify"
)

// stateDiskInitial is the state disk's size when the agent makes it: thick, paid for up front, and
// only as big as an empty node needs -- the journal (capped at 128 MB), the boot's scratch (the
// dressed binaries, ~30 MB) and the deadman's backoff, with room to spare. What an app brings is
// charged when it arrives: an install grows the disk first (growStateDisk), so the host pays at the
// operation that needs the space, never underneath a running guest.
const stateDiskInitial = reportcard.StateDiskInitialMB << 20 // the report card's line, so its floor and this agree

// stateDiskStep is what a grow rounds up to: whole GiB, so a node's disk sizes stay readable and
// small installs do not each cost a resize.
const stateDiskStep = 1 << 30

// hostDiskReserve is what a grow leaves free on the host's filesystem. The host's own OS keeps
// writing -- its logs, its updates, the next release staged beside the running one -- and a guest
// disk that took the last of it would move the failure out of the guest and into the machine.
const hostDiskReserve = reportcard.HostDiskReserveMB << 20 // the report card's line, likewise

// errHostDiskFull is a grow the host cannot pay for: the operation that needed it is refused, and
// the running app is untouched.
var errHostDiskFull = errors.New("not enough free space on this computer")

// stateDiskGrowth decides a grow: the size the state disk file must reach for the guest to have
// need bytes free on it, or 0 when it already has them. The range is padded by an eighth before
// rounding because the guest does not get all of it -- ext4 keeps 5 % of a grown range for root
// and a little more for its tables -- and a grow a few MB short would pass here and fail at the
// gate it exists to satisfy. hostFree is 0 when the host's free space cannot be read; the
// allocation itself then refuses a host that cannot back it.
func stateDiskGrowth(guestFree, need, fileSize, hostFree int64) (int64, error) {
	if guestFree >= need {
		return 0, nil
	}
	short := need - guestFree
	grow := (short + short/8 + stateDiskStep - 1) / stateDiskStep * stateDiskStep
	if hostFree > 0 && hostFree < grow+hostDiskReserve {
		return 0, fmt.Errorf("%w: the guest's disk needs %s more and this computer has %s free (keeping %s for itself)",
			errHostDiskFull, gb(grow), gb(hostFree), gb(hostDiskReserve))
	}
	return fileSize + grow, nil
}

// stateGrower is what growStateDisk needs of the guest (guestagent.Client).
type stateGrower interface {
	StorageFree(ctx context.Context) (free, total int64, err error)
	StorageGrow(ctx context.Context, size int64) error
}

// growStateDisk grows this node's state disk until the guest has need bytes free on it: the thick
// file first (the host pays, or refuses with errHostDiskFull), then QEMU is told the new size,
// then the guest grows its filesystem into it -- all while the guest runs. It never shrinks: the
// disk is a cache, and shrinking it would mean recreating it, which nothing does.
func (cfg Config) growStateDisk(ctx context.Context, g stateGrower, resize func(context.Context, int64) error, need int64, logf func(string, ...any)) error {
	free, _, err := g.StorageFree(ctx)
	if err != nil {
		return fmt.Errorf("measure the guest's disk: %w", err)
	}
	fi, err := os.Stat(cfg.stateDisk())
	if err != nil {
		return err
	}
	size, err := stateDiskGrowth(free, need, fi.Size(), int64(reportcard.DiskFreeMB(filepath.Dir(cfg.stateDisk())))<<20)
	if err != nil || size == 0 {
		return err
	}
	if err := platform.ExtendThick(cfg.stateDisk(), size); err != nil {
		return fmt.Errorf("%w: %v", errHostDiskFull, err)
	}
	if err := resize(ctx, size); err != nil {
		return err
	}
	if err := g.StorageGrow(ctx, size); err != nil {
		return err
	}
	logf("state disk: grown from %s to %s (the guest had %s free, needs %s)", gb(fi.Size()), gb(size), gb(free), gb(need))
	return nil
}

// diskWait is how often a start held for a missing disk looks for it again.
var diskWait = 5 * time.Second

// missingDisk is the first of this node's disks that is not where config.env says, or "" when
// every one it names is there. Stat, not Lstat: a name whose file cannot be reached is as missing
// to qemu as no name at all, and answering it is never destructive here -- the only thing a
// missing disk leads to is a wait.
func (cfg Config) missingDisk() string {
	for _, p := range []string{cfg.dataDisk(), cfg.stateDisk()} {
		if p == "" {
			continue
		}
		if _, err := os.Stat(p); err != nil {
			return p
		}
	}
	return ""
}

// awaitDisks holds the start until every disk config.env names is there, answering the door
// with what is missing, and carries on by itself once it appears.
//
// ⚠️ A start of a node that has ever run never makes a disk. The install makes them, on a first
// install only (fillEarly), or the first start that finishes it (finishDisks): the one time they
// are expected not to be there. At any other time a missing disk is a drive that is unplugged, a
// mount point whose filesystem is not mounted (its empty directory still there), a drive letter
// that moved: a blank disk made in its place would be formatted and written by the guest while the
// real one may come back, and two histories of one node have no good way back.
// So the answer is a wait the household can end -- the drive reconnected -- or end for good with
// a fresh node (`briard uninstall -delete-data`, then an install).
func (cfg Config) awaitDisks(ctx context.Context, local <-chan localRequest, logf func(string, ...any)) error {
	missing := cfg.missingDisk()
	if missing == "" {
		return nil
	}
	what := "data disk"
	if missing == cfg.stateDisk() {
		what = "state disk"
	}
	why := fmt.Sprintf("briard cannot find its %s at %s: reconnect the drive it is on and briard carries on by itself, "+
		"or start this node afresh with `briard uninstall -delete-data` and an install", what, missing)
	logf("disks: %s", why)
	found := make(chan struct{})
	wctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		t := time.NewTicker(diskWait)
		defer t.Stop()
		for {
			select {
			case <-wctx.Done():
				return
			case <-t.C:
				if cfg.missingDisk() == "" {
					close(found)
					return
				}
			}
		}
	}()
	if err := cfg.holdDoor(ctx, local, func() string { return why }, found, logf); err != nil {
		return err
	}
	logf("disks: the %s is back at %s", what, missing)
	return nil
}

// finishDisks makes the disks an install named and did not make, as part of finishing it: an
// installer from when the first start made them writes their paths and leaves them to it, and the
// update to stable puts this agent behind that installer's config.env. A disk that is there is
// never touched (AllocateThick).
//
// Only on a node that was never given an identity, which is the install's own test for a node that
// is new (fillEarly), read positively: the record is not there, and nothing in the environment
// names the node. The identity is minted before any guest is launched, so without one there is no
// guest's data for a missing disk to have held. Any other answer, an unreadable record included,
// leaves the missing disk to awaitDisks.
func (cfg Config) finishDisks(ctx context.Context, logf func(string, ...any)) error {
	if cfg.missingDisk() == "" || cfg.stateDir() == "" || cfg.Node != defaultNodeName {
		return nil
	}
	if _, err := os.Lstat(filepath.Join(cfg.stateDir(), nodeIDName)); !errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err := cfg.provisionDisks(ctx, logf); err != nil {
		return fmt.Errorf("making this node's disks: %w", err)
	}
	return nil
}

// provisionDisks makes this node's disks: a first install's (fillEarly, or finishDisks where the
// installer left them to the first start), and nothing else's.
//
// ⚠️ It provisions only what it was told about, and that predicate does real work, not defence:
// an empty path is how a harness says "this node has no such disk", so a path invented here would
// hand qemu a `-drive` for a file nobody made. As everywhere in the install layout, the installer
// decides the layout and writes the paths down.
//
// Both disks are thick, and their directory is marked no-copy-on-write before either is made
// (platform.SetNoCOW): on a btrfs host a reservation does not otherwise cover a later overwrite.
// The guest's OS disk is not here: it is the release's image, attached read-only.
func (cfg Config) provisionDisks(ctx context.Context, logf func(string, ...any)) error {
	for _, p := range []string{cfg.DataDisk, cfg.StateDisk} {
		if p == "" {
			continue
		}
		if err := platform.SetNoCOW(filepath.Dir(p)); err != nil {
			logf("disks: %v; a copy-on-write host filesystem may still run this node out of space underneath its guest", err)
		}
	}
	if cfg.DataDisk != "" {
		size, err := parseSize(cfg.DataSize)
		if err != nil {
			return fmt.Errorf("host: this node's data volume size: %w", err)
		}
		if err := allocateLogged(ctx, "data volume", cfg.DataDisk, size, logf); err != nil {
			return err
		}
	}
	if cfg.StateDisk != "" {
		if err := allocateLogged(ctx, "state disk", cfg.StateDisk, stateDiskInitial, logf); err != nil {
			return err
		}
	}
	return nil
}

// allocateLogged makes one disk, saying so when it is new: where the host cannot reserve without
// writing, the zeros take a minute or more on a slow disk, and a start that is silent through them
// reads as one that hung.
func allocateLogged(ctx context.Context, what, path string, size int64, logf func(string, ...any)) error {
	_, err := os.Lstat(path)
	fresh := errors.Is(err, os.ErrNotExist)
	start := time.Now()
	if fresh {
		logf("disks: making this node's %s, %s at %s", what, gb(size), path)
	}
	if err := platform.AllocateThick(ctx, path, size); err != nil {
		return fmt.Errorf("host: %w", err)
	}
	if fresh {
		logf("disks: the %s is made (%s)", what, time.Since(start).Round(time.Second))
	}
	return nil
}

// parseSize reads the data volume's size: whole GiB, written the way the installer's knob always
// took it ("4G"). Deliberately narrow -- this is one value on one line of one file, and a parser
// that accepted "4.5GiB" would be inventing a vocabulary nobody asked for.
func parseSize(s string) (int64, error) {
	var n int64
	var unit byte
	if _, err := fmt.Sscanf(s, "%d%c", &n, &unit); err != nil || n <= 0 || (unit != 'G' && unit != 'g') {
		return 0, fmt.Errorf("%q is not a whole number of GiB (e.g. 4G)", s)
	}
	return n << 30, nil
}

// diskAlerter tells the household when the host disk holding this node's disks runs short, before
// an operation is refused for it -- otherwise that refusal is the first they hear. Nothing the
// guest writes reaches the host's free space (its OS is read-only, its disks thick), so a full host
// disk does not stop the guest; it stops the next thing that needs room: an app install or upgrade
// (growStateDisk keeps hostDiskReserve) and the next update, which stages beside the running one.
//
// It asserts "low" under hostDiskReserve and "back" only above diskClearMB, a margin so a host
// hovering at the line does not flap; in between it says nothing, and the alert store keeps
// whichever it last said. An unreadable answer (0) changes nothing in either direction.
type diskAlerter struct {
	read func(path string) int // reportcard.DiskFreeMB in production: MB free, 0 if unreadable
	next time.Time
}

const (
	diskReadEvery = time.Minute
	diskClearMB   = reportcard.HostDiskReserveMB + 512
)

// observe reads the filesystem holding disk (the state disk: where the guest's disk grows).
func (a *diskAlerter) observe(ctx context.Context, n notify.Notifier, node, disk string, now time.Time, logf func(string, ...any)) {
	if disk == "" || now.Before(a.next) {
		return
	}
	path := filepath.Dir(disk)
	a.next = now.Add(diskReadEvery)
	free := a.read(path)
	switch {
	case free == 0:
		return
	case free < reportcard.HostDiskReserveMB:
		fireAlert(ctx, n, logf, notify.Alert{
			Key:      "disk",
			Kind:     notify.Open,
			Severity: notify.Warning,
			Title:    "Briard: this computer is running out of disk space",
			Body: fmt.Sprintf("machine %s has %s free on the disk holding its data (%s). Briard keeps about %s free "+
				"for the computer's own system, so installing or updating apps, and the next Briard update, will be "+
				"refused until there is more room. Your apps keep running. Free some space on that disk.",
				node, gb(int64(free)<<20), path, fmt.Sprintf("%d GB", reportcard.HostDiskReserveMB/1024)),
		})
	case free >= diskClearMB:
		fireAlert(ctx, n, logf, notify.Alert{
			Key:   "disk",
			Kind:  notify.Resolved,
			Title: "Briard: disk space is back",

			Body: fmt.Sprintf("machine %s has %s free again; installs and updates can go ahead.", node, gb(int64(free)<<20)),
		})
	}
}

// smartAlerter tells the household when a disk under this node's data says it is failing, or
// records new bad sectors -- the likeliest way a home machine dies, and otherwise the first sign
// is the failure itself. It reads in the background, one read in flight at a time, and the loop
// takes the answer at a later tick: a disk behind a slow bridge can hold smartctl in a command
// timeout no context can cut short, and the loop must keep beating through it.
//
// Failing opens at Critical; growth (more recorded errors than this agent's first read) opens at
// Warning. A steady count opens nothing -- some disks run for years with a few remapped sectors --
// and an agent restarted under an open growth alert says nothing, so the store keeps it. Only a
// disk reading clean (no failing verdict, no errors) resolves: a replaced disk, in practice. An
// unknown is not an alarm: an unreadable disk, or one asleep, changes nothing.
type smartAlerter struct {
	disks func(path string) ([]string, error)                // reportcard.DataDisks in production
	read  func(context.Context, []string) []reportcard.SMART // reportcard.ReadSMART in production
	next  time.Time
	got   chan []reportcard.SMART // non-nil while a read is in flight
	base  map[string]int64        // per disk: the errors it had at this agent's first read of it
}

const smartReadEvery = time.Hour

// observe starts a read of the disks under disk (the data disk) when one is due, and judges one
// when it is done.
func (a *smartAlerter) observe(ctx context.Context, n notify.Notifier, node, disk string, now time.Time, logf func(string, ...any)) {
	if a.got != nil {
		select {
		case ss := <-a.got:
			a.got = nil
			a.judge(ctx, n, node, ss, logf)
		default:
		}
		return
	}
	if now.Before(a.next) {
		return
	}
	a.next = now.Add(smartReadEvery)
	devs, err := a.disks(filepath.Dir(disk))
	if err != nil || len(devs) == 0 {
		return
	}
	got := make(chan []reportcard.SMART, 1)
	a.got = got
	go func() { got <- a.read(ctx, devs) }()
}

func (a *smartAlerter) judge(ctx context.Context, n notify.Notifier, node string, ss []reportcard.SMART, logf func(string, ...any)) {
	if a.base == nil {
		a.base = map[string]int64{}
	}
	for _, s := range ss {
		if !s.Read {
			continue
		}
		base, seen := a.base[s.Device]
		if !seen {
			a.base[s.Device], base = s.Errors, s.Errors
		}
		key := "disk-health:" + filepath.Base(s.Device)
		switch {
		case s.Failing:
			fireAlert(ctx, n, logf, notify.Alert{
				Key:      key,
				Kind:     notify.Open,
				Severity: notify.Critical,
				Title:    "Briard: a disk is failing",
				Body: fmt.Sprintf("disk %s on machine %s reports it is failing (%s). Your data lives on it: replace it soon.",
					s.Device, node, s.Why),
			})
		case s.Errors > base:
			fireAlert(ctx, n, logf, notify.Alert{
				Key:      key,
				Kind:     notify.Open,
				Severity: notify.Warning,
				Title:    "Briard: a disk is recording errors",
				Body: fmt.Sprintf("disk %s on machine %s has recorded %d bad sectors or media errors, up from %d. A disk whose "+
					"count keeps growing is wearing out: plan to replace it.", s.Device, node, s.Errors, base),
			})
		case s.Errors == 0:
			fireAlert(ctx, n, logf, notify.Alert{
				Key:   key,
				Kind:  notify.Resolved,
				Title: "Briard: the disk reports no warnings",
				Body:  fmt.Sprintf("disk %s on machine %s reports no warnings in its health report.", s.Device, node),
			})
		}
	}
}

// diskPaths is where this node's two disks are: config.env's DATA_DISK and STATE_DISK, kept live.
type diskPaths struct{ data, state string }

// dataDisk is the data disk's file as it stands now (Config.disksLive).
func (cfg Config) dataDisk() string {
	if cfg.disksLive != nil {
		return cfg.disksLive.Load().data
	}
	return cfg.DataDisk
}

// stateDisk is the state disk's file as it stands now.
func (cfg Config) stateDisk() string {
	if cfg.disksLive != nil {
		return cfg.disksLive.Load().state
	}
	return cfg.StateDisk
}
