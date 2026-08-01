package host

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"briard.io/agent/guest"
	"briard.io/agent/guestagent"
	"briard.io/agent/platform"
	"briard.io/shared/model"
)

// The reboot half of an OS upgrade (V3.17c2), end to end.
//
// WHY IT IS HERE AND NOT IN guest.Manager. The reboot destroys the control channel a Manager
// is bound to: a Manager cannot outlive the machine it talks to, and only the host can change
// what the VM boots, because the boot selector is a launch property (V3.17c2-i) rather than
// anything written to the disk. host.go already owns launch/adopt/reconnect, so this is where
// the sequence belongs. What it does NOT do is keep a second copy of the upgrade bracket:
// baseline, maintenance, quiesce, health-gate and assess are the Manager's own phases, called
// here in the same order Manager.Upgrade calls them.
//
// THE SHAPE. Stage (done by the caller) -> arm the boot -> quiesce -> stop cleanly -> snapshot
// the OS disk -> relaunch with the selector -> prove the target actually booted -> health-gate
// -> commit or restore.
//
// This used to carry a hard ordering constraint -- the whole-OS pin had to be written before
// the reboot, because the fresh boot's briard-converge refused to let the payload serve while
// the running closure disagreed with it, so pinning afterwards deadlocked the guest against
// its own gate. B.53 removed that pin: a system closure is a property of the node, not of the
// data. The constraint went with it, and so did the rollback leg's matching re-pin. Recorded
// because the disappearance is the interesting part -- the sequence below is shorter than the
// one that was designed, and shorter for a reason worth keeping in view.
//
// WHAT THE ROLLBACK POINT COVERS. The qcow2 snapshot, and deliberately no btrfs data snapshot
// (V3.17c2-iii, decided): an OS upgrade cannot change payload code -- the payload's identity
// is a runtime pin on the replicated volume, re-pointed only by UpgradePayload -- so there is
// no data migration to undo, and reverting the subvolume would delete real user data written
// during the gate window. What an OS upgrade *can* disturb (/var/lib/nixos, /var/lib/containers,
// systemd state) is all on the qcow2, which is exactly what the snapshot holds.

// shutdownGrace bounds each clean-stop attempt. A guest that has not powered off in this long
// is not going to: systemd's own shutdown jobs time out at 90 s, so anything past it is a
// guest that is stuck rather than slow.
const shutdownGrace = 90 * time.Second

// ErrHandoverRequired is the refusal: this node is serving, a peer could take the work, and
// applying the update means a reboot -- which on an HA pair IS a failover (§7). Sequencing a
// failover is not a decision a node makes about itself, so the node-local path declines and
// leaves everything exactly as it found it.
//
// B.54 is what taught us this. The reboot path used to run here regardless, and the health-gate
// then asked a Primary-shaped question -- PayloadActive && probe -- of a node that comes back
// Secondary, because a peer legitimately took over while it was down. On a Secondary the payload
// never runs (drbd-reactor promotes exactly one node), so the gate could not pass and EVERY HA
// reboot upgrade false-rolled-back. The first fix considered was to demote deliberately before
// going down; that is the right operation but the wrong owner. Demote-then-reboot is a handover,
// a handover has to be scheduled against the other nodes (both anchors must not go at once), and
// only the cloud sees the flock -- V3.17(c2-iv) and the open question under V3.17(b2).
//
// So the node's job is to recognise the case and refuse it, which is also why the refusal is a
// clean no-op rather than a partial attempt: nothing has moved when it returns.
var ErrHandoverRequired = errors.New("reboot needs a handover: a peer can take over, so this is a failover to schedule, not a local update")

// osUpgrade is the host's binding to the guest, and the upgrade surface the directive path
// drives: a guest.Manager plus the one operation only the host can perform. Everything the
// Manager already does is promoted unchanged; RebootUpgrade is the addition.
//
// It holds the binding rather than a snapshot of it because a reboot REPLACES all three parts
// at once -- VM, channel and Manager -- and something has to own that swap. Run rebinds it on
// an ordinary reconnect (B.22a); the reboot path rebinds it from the inside.
type osUpgrade struct {
	*guest.Manager // over client, below; swapped whenever the channel is

	cfg      Config
	guestCfg guest.Config
	vm       *platform.Guest
	client   *guestagent.Client
	logf     func(string, ...any)
}

func newOSUpgrade(cfg Config, vm *platform.Guest, client *guestagent.Client, guestCfg guest.Config, logf func(string, ...any)) *osUpgrade {
	u := &osUpgrade{cfg: cfg, guestCfg: guestCfg, vm: vm, logf: logf}
	u.rebind(client)
	return u
}

// rebind points this at a fresh control channel. The Manager is rebuilt rather than mutated
// because it is a thin wrapper over the channel -- there is no state in it worth carrying
// across, which is also why Run has always rebuilt it on reconnect.
func (u *osUpgrade) rebind(client *guestagent.Client) {
	u.client = client
	u.Manager = guest.NewManager(client, u.guestCfg)
}

// channel reports the control channel this is currently bound to, so Run can notice when the
// reboot path has already re-established one and adopt it rather than dial a second. The guest
// agent serves a single connection at a time, so a second dial would not merely be wasteful --
// it would block until the first was dropped.
func (u *osUpgrade) channel() *guestagent.Client { return u.client }

// RebootUpgrade upgrades this node to target by rebooting into it. It reports whether the node
// is on its previous generation (rolledBack) alongside the error, because the two carry
// different news: rolledBack means the node is healthy on its old code, while a bare failure
// means the host could not finish the job and the node needs looking at. Both are false/nil
// only when the node is up and gated on target.
//
// The gate below returns (true, ErrHandoverRequired) without having done anything, which reads
// oddly until you take rolledBack at its word: it says where the NODE is, not what was done to
// it. Untouched and serving on prev is the same answer as reverted to prev for everyone
// downstream, and a caller that needs to tell them apart has errors.Is.
func (u *osUpgrade) RebootUpgrade(ctx context.Context, spec model.ServiceSpec, target string) (rolledBack bool, err error) {
	mgr := u.Manager
	qspec := u.cfg.guestSpec()

	// The gate, before anything moves and before anything is read that could go stale: would
	// going down hand the work to someone else? If it would, decline (ErrHandoverRequired).
	//
	// The predicate is "a peer CAN TAKE OVER" -- connected, diskful, UpToDate (model.PeerState)
	// -- deliberately not "would the flock still be quorate without me". Quorum answers who may
	// write, not who can serve: a 1-anchor + 2-witness flock is quorate without this node and has
	// nobody to hand the workload to, so a quorum-shaped test would wave through exactly the
	// reboot that takes the house offline.
	//
	// A read failure declines too. Not knowing whether a peer would take over is not the same as
	// knowing none would, and the two outcomes are a reboot apart.
	cl, err := u.client.Cluster(ctx, u.cfg.Resource.Name)
	if err != nil {
		return true, fmt.Errorf("read cluster before reboot upgrade: %w", err)
	}
	if cl.PeerCanTakeOver() {
		return true, fmt.Errorf("%w (peers: %s)", ErrHandoverRequired, describePeers(cl))
	}

	// Read the rollback target before anything moves: the closure running right now. Kept as a
	// name rather than re-derived later because between here and the verdict this node is
	// stopped, restored and rebooted, and the host is the only thing that stays continuous
	// across all three.
	prev, err := mgr.SystemPath(ctx)
	if err != nil {
		return false, fmt.Errorf("read current system: %w", err)
	}
	u.logf("reboot-upgrade: %s -> %s", prev, target)

	// Sample readiness while the old code still serves (§7.4).
	rd := mgr.CaptureBaseline(ctx)

	// Hold the promoter for the shutdown. This is not the switch path's reason -- there the
	// hold spans a payload stop -- but the shutdown's: drbd-reactor firing a promote into a
	// system that is tearing down is the B.28 deadlock, and a deadlocked shutdown is a SIGKILL,
	// i.e. the power cut this whole path exists to avoid. There is no matching resume, because
	// the hold is `systemctl stop drbd-reactor` and the boot discharges it: the guest that
	// comes back has a reactor that was never stopped. The bracket does not cross the reboot.
	if e := mgr.EnterMaintenance(ctx); e != nil {
		return false, fmt.Errorf("enter maintenance: %w", e)
	}

	// Arm the boot before quiescing: os.stageboot is inert (the disk still boots what it booted
	// before) and it is the step most likely to fail, so failing it while the payload is still
	// serving costs nothing but a resume.
	if e := mgr.StageBoot(ctx, target); e != nil {
		return false, errors.Join(fmt.Errorf("stage boot %s: %w", target, e), u.resume(ctx, mgr, spec))
	}
	if e := mgr.Stop(ctx, spec); e != nil { // quiesce (the promoter is held, so this is safe)
		return false, errors.Join(fmt.Errorf("quiesce: %w", e), u.resume(ctx, mgr, spec))
	}

	// From here the node is committed to going down. A failure to stop cleanly is NOT resolved
	// by stopping dirtily: the guest has just rewritten its bootloader, and power-cutting it at
	// that moment is what hung the next boot half the time (V3.17c2-i). So a guest that ignores
	// both routes is left running, on its old generation -- degraded but serving, and loud.
	if e := stopCleanly(ctx, u.vm, u.client, u.logf); e != nil {
		if re := u.resume(ctx, mgr, spec); re != nil {
			return false, fmt.Errorf("clean shutdown refused AND could not restore the node: %w",
				errors.Join(e, re))
		}
		return true, fmt.Errorf("clean shutdown refused, node left running %s: %w", prev, e)
	}

	// The rollback point, taken offline on a guest that shut itself down -- so it is a quiesced
	// filesystem rather than a crash-consistent one (snapshot.go).
	if e := qspec.SnapshotCreate(ctx); e != nil {
		// Nothing on the disk has changed that a launch cannot undo: relaunching without the
		// selector comes up on prev, and restore handles the rest.
		return u.restore(ctx, qspec, spec, prev, fmt.Errorf("snapshot: %w", e))
	}

	staged := qspec
	staged.BootStaging = true // the selector: which generation boots, decided outside the disk
	g, client, e := u.cfg.bringUp(ctx, staged, u.logf)
	if e != nil {
		return u.restore(ctx, qspec, spec, prev, fmt.Errorf("boot target: %w", e))
	}
	u.vm = g
	u.rebind(client) // the reboot replaced the channel; Run adopts this one when it notices
	mgr = u.Manager

	// Prove the target is what actually booted. The selector fails SAFE -- a missing or
	// unmatched SMBIOS string makes grub fall through to its default -- so a node that quietly
	// came back on the old generation is a real outcome, and one that would otherwise pass the
	// health-gate with flying colours and be recorded as an upgrade.
	booted, e := mgr.SystemPath(ctx)
	switch {
	case e != nil:
		return u.restore(ctx, qspec, spec, prev, fmt.Errorf("read booted system: %w", e))
	case booted != target:
		return u.restore(ctx, qspec, spec, prev,
			fmt.Errorf("booted %s, not the staged target %s (boot selector did not take)", booted, target))
	}
	u.logf("reboot-upgrade: booted %s, health-gating", target)

	if e := mgr.AwaitReady(ctx, spec); e != nil {
		return u.restore(ctx, qspec, spec, prev, e)
	}
	if e := mgr.Assess(ctx, rd); e != nil { // differential S1 gate above the floor (§7.4)
		return u.restore(ctx, qspec, spec, prev, e)
	}

	// Commit. os.switch points the SYSTEM profile at the target and reinstalls the bootloader
	// from it, which is what makes the next ordinary launch -- one with no selector passed --
	// come up here. Until this runs, the node is one relaunch away from its old generation,
	// which is precisely the property the gate above needed.
	if e := mgr.Switch(ctx, target); e != nil {
		return u.restore(ctx, qspec, spec, prev, fmt.Errorf("commit %s: %w", target, e))
	}
	// Collect the displaced generation, then end the upgrade window -- (c2) phase C's order,
	// and it matters: while the snapshot stands, the blocks a GC frees are still owned by it,
	// so collecting first and dropping second is what actually returns them.
	mgr.CollectStore(ctx)
	// End the upgrade window. The guest is up and staying up, so this goes through QEMU.
	if e := u.vm.SnapshotDropLive(ctx); e != nil {
		// Not worth undoing a healthy upgrade over: the node is running the target and gated.
		// It does leave the disk claiming an upgrade is in flight, so say so.
		u.logf("reboot-upgrade: WARNING committed %s but could not drop the rollback point: %v", target, e)
	}
	u.logf("reboot-upgrade: %s committed", target)
	return false, nil
}

// describePeers renders why the gate decided as it did, so the refusal names the successor
// rather than merely asserting one exists -- the difference between a log line a human can act
// on and one they have to reproduce.
func describePeers(cl model.Cluster) string {
	parts := make([]string, 0, len(cl.Peers))
	for _, p := range cl.Peers {
		why := "cannot take over"
		if p.CanTakeOver() {
			why = "CAN take over"
		}
		parts = append(parts, fmt.Sprintf("%s[%s connected=%v diskful=%v uptodate=%v: %s]",
			p.Name, p.Role, p.Connected, p.Diskful, p.UpToDate, why))
	}
	if len(parts) == 0 {
		return "none"
	}
	return strings.Join(parts, " ")
}

// resume puts the node back the way it was found, for a failure BEFORE the guest went down:
// the payload comes back up and the promoter comes off hold. Nothing else needs undoing --
// os.stageboot is inert (the disk still boots what it booted before) and there is no longer a
// whole-OS pin to restore (B.53).
//
// Every step is attempted and the failures are joined: a partial resume is worth reporting in
// full, because which part failed decides what a human has to do about it.
func (u *osUpgrade) resume(ctx context.Context, mgr *guest.Manager, spec model.ServiceSpec) error {
	var errs []error
	if e := mgr.Start(ctx, spec); e != nil {
		errs = append(errs, fmt.Errorf("restart payload: %w", e))
	}
	if e := mgr.ExitMaintenance(ctx); e != nil {
		errs = append(errs, fmt.Errorf("resume promoter: %w", e))
	}
	return errors.Join(errs...)
}

// restore is the rollback leg: stop the guest, put the OS disk back, and bring it up on the
// generation it came from. It runs on a context detached from the upgrade's own deadline
// (B.9's rule, and the reason Manager.rollback does the same) -- a gate that tripped because
// time ran out must not then find there is no time left to recover.
//
// It reads both facts it needs off reality rather than taking the caller's word, because the
// legs that arrive here do so from different states -- a failed clean shutdown leaves a live
// VM, a failed snapshot leaves a stopped one with no point to restore. Asking the disk whether
// a rollback point exists is exactly what the fixed snapshot tag was for (snapshot.go): the
// same question an agent that died mid-upgrade would have to ask.
//
// Stopping is forced, not clean: the disk is about to be reverted wholesale, so nothing the
// running system might still write is worth waiting for.
func (u *osUpgrade) restore(ctx context.Context, qspec platform.QEMUSpec, spec model.ServiceSpec, prev string, cause error) (bool, error) {
	rb, cancel := context.WithTimeout(context.WithoutCancel(ctx), u.cfg.BringUpBudget+shutdownGrace)
	defer cancel()
	u.logf("reboot-upgrade: rolling back to %s (%v)", prev, cause)

	errs := []error{cause}
	if platform.Running(rb, qspec) {
		if e := u.vm.Stop(); e != nil {
			errs = append(errs, fmt.Errorf("rollback stop: %w", e))
		}
	}
	snapped, e := qspec.SnapshotExists(rb)
	if e != nil {
		return false, fmt.Errorf("rollback FAILED, guest left stopped: %w", errors.Join(append(errs, e)...))
	}
	if snapped {
		// Restore and drop the point in the same offline moment -- both need the image closed,
		// and leaving the tag behind would leave the disk describing an upgrade that is over.
		if e := qspec.SnapshotRestore(rb); e != nil {
			// The node is down with an unrestored disk. Do not relaunch a half-upgraded system
			// on top of it; report the whole truth and stop.
			return false, fmt.Errorf("rollback FAILED, guest left stopped: %w", errors.Join(append(errs, e)...))
		}
		if e := qspec.SnapshotDelete(rb); e != nil {
			errs = append(errs, fmt.Errorf("rollback drop point: %w", e))
		}
	}

	// No selector: that is the whole rollback of the boot decision (nothing was ever armed on
	// the disk to disarm).
	g, client, e := u.cfg.bringUp(rb, qspec, u.logf)
	if e != nil {
		return false, fmt.Errorf("rollback FAILED to boot %s: %w", prev, errors.Join(append(errs, e)...))
	}
	u.vm = g
	u.rebind(client)
	mgr := u.Manager

	// Raise the payload again. Nothing else to reconcile: the restored guest boots prev, and
	// what the data pins -- the payload image, the service manifest -- an OS upgrade never
	// touched. (Before B.53 this leg also had to put a whole-OS pin back, because the pin lives
	// on the replicated volume the snapshot does not cover, so a restored guest would refuse to
	// serve against its own gate until told otherwise.)
	if e := mgr.Start(rb, spec); e != nil {
		errs = append(errs, fmt.Errorf("rollback start: %w", e))
	}
	return true, fmt.Errorf("OS upgrade rolled back to %s: %w", prev, errors.Join(errs...))
}

// stopCleanly takes the guest down without power-cutting it, by two independent routes with
// the agent first (V3.17c2-ii): ask the guest OS in its own terms over the channel we already
// hold, and fall back to the ACPI power button for the case that route cannot cover -- the
// agent itself being what died. Neither route's request means the machine stopped, so both
// end in WaitStopped: the caller's next act is to touch a disk QEMU may still hold open.
func stopCleanly(ctx context.Context, g *platform.Guest, client *guestagent.Client, logf func(string, ...any)) error {
	perr := client.PowerOff(ctx)
	if perr == nil {
		if err := g.WaitStopped(ctx, shutdownGrace); err == nil {
			return nil
		} else {
			perr = err
		}
	}
	logf("reboot-upgrade: guest agent did not stop the machine (%v); trying the power button", perr)
	if err := g.Shutdown(ctx, shutdownGrace); err != nil {
		return errors.Join(perr, err)
	}
	return nil
}
