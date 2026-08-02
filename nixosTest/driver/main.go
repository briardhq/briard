// Command driver is the M5.3b nixosTest host driver -- NOT the product agent.
// It boots the real guest disk via QEMU and drives DRBD bring-up over the
// virtio-serial channel, exercising the SAME platform + guestagent code the agent
// uses (only the config source differs: env here, cloud enrollment in prod). The
// nixosTest testScript sets the env and prepares the (writable) disks.
//
// It launches the guest, brings up a single-node resource, waits for the reactor
// to promote it, prints CONVERGED, then holds the guest alive until signalled.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"briard.io/agent/drbd"
	"briard.io/agent/guest"
	"briard.io/agent/guestagent"
	"briard.io/agent/platform"
	"briard.io/shared/model"
)

// vipHealth is where the payload answers on the harness L2 (guest-image bakes the VIP).
const vipHealth = "http://192.168.1.100:8080/healthz"

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func atoi(s string, def int) int {
	if n, err := strconv.Atoi(s); err == nil {
		return n
	}
	return def
}

func main() {
	log.SetFlags(0)
	// Guest lifetime: killed when the testScript stops us (SIGTERM/SIGINT).
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	sock := env("CONTROL_SOCK", "/run/briard-ctl.sock")
	guest, err := platform.Launch(ctx, platform.QEMUSpec{
		Binary:      env("QEMU", "qemu-system-x86_64"),
		Accel:       env("ACCEL", "kvm:tcg"),
		MemoryMB:    atoi(os.Getenv("MEMORY_MB"), 2048),
		Cores:       atoi(os.Getenv("CORES"), 2),
		DiskImage:   os.Getenv("GUEST_DISK"), // writable overlay, prepared by the testScript
		DataDisk:    os.Getenv("DATA_DISK"),  // raw backing for the DRBD volume -> guest /dev/vdb
		ControlSock: sock,
		ServiceTap:  os.Getenv("SERVICE_TAP"), // host tap -> guest eth1 (the VIP NIC)
		// SERVICE_MAC pins the guest NIC's MAC. Empty is fine on bridge (qemu's default MAC is
		// unique enough single-node), but macvtap REQUIRES it: the wrapper pins the macvtap device
		// to this MAC so it matches qemu's mac=, else inbound frames to the device's (random) MAC
		// never reach the guest. The real agent derives it (deriveMAC); a driver-based test sets it.
		ServiceMAC: os.Getenv("SERVICE_MAC"),
		// Net substrate (V3.6d): "" (bridge) opens SERVICE_TAP by name; "macvtap" attaches it as a
		// macvtap chardev via the NET_WRAP_BIN fd-passing wrapper (§5). Every driver-based test now
		// sets macvtap (the V3.6d migration is finished); the passthrough stays so a bridge spike
		// can still be run by unsetting NET_MODE, for as long as the fallback is supported.
		NetMode:    os.Getenv("NET_MODE"),
		NetWrapBin: os.Getenv("NET_WRAP_BIN"),
		SerialLog:  os.Getenv("GUEST_SERIAL"), // capture guest console for debugging (empty = discard)
		// V3.17c2: arm the boot selector for this launch only (SMBIOS type-11 -> grub).
		BootStaging: os.Getenv("BOOT_STAGING") != "",
		QMPSock:     os.Getenv("QMP_SOCK"), // empty = no monitor, as for every other test
	})
	if err != nil {
		log.Fatalf("launch: %v", err)
	}
	defer guest.Stop()

	spec := guestagent.BringUpSpec{
		Resource: drbd.Resource{
			Name: "r0", Device: "/dev/drbd0",
			// Single node: majority-of-1 is quorate, so the reactor promotes.
			Peers: []drbd.Peer{{Name: env("NODE", "guest"), NodeID: 0, Address: "127.0.0.1:7789", Disk: "/dev/vdb"}},
		},
		FreshInit: true, // the test always starts from a blank data disk
		// The ordered unit: data mount -> payload container -> VIP claim. NO_PAYLOAD drops the
		// middle member, which is the SHIPPED shape (V3.15: the payload slot is optional, and
		// naming a unit that does not exist fails the whole chain and takes the VIP with it).
		// It mirrors what the host agent derives from whether a service is installed, and it is
		// what lets a test that has no interest in a workload boot the artifact a stranger
		// installs rather than a fixture variant of it (V3.17e).
		Promoter: promoterUnits(os.Getenv("NO_PAYLOAD") == ""),
	}

	// One persistent control connection for the whole guest session -- bring-up AND the
	// managed upgrade -- matching the product host agent (agent/host dials once and reuses
	// it for upgrades). The guest agent serves a single connection then exits on its EOF;
	// the old pattern (BringUpGuest closes its conn, then the upgrade dials a fresh one)
	// forced the agent to exit + restart and raced that under nested KVM, hanging the
	// upgrade's reactor.pause (B.20 -- a test-harness artifact, not a product bug).
	conn, err := net.Dial("unix", sock)
	if err != nil {
		log.Fatalf("control dial: %v", err)
	}
	defer conn.Close()
	g := guestagent.NewClient(conn)

	// V3.17c2: the boot-selector harness. Deliberately BEFORE bring-up and returning early
	// -- this proves one mechanism (which generation a launch comes up on) and nothing else,
	// so it runs with no DRBD, no payload and no upgrade orchestration anywhere near it.
	// Each invocation is one boot; the testScript stops the unit and starts another.
	if os.Getenv("BOOT_SELECT") != "" {
		runBootSelect(ctx, g, os.Getenv("STAGE_BOOT"))
		// V3.17c2-ii: this launch owns the guest's whole lifecycle, so it ends the guest
		// itself -- an ACPI power-off over QMP -- instead of being killed and taking QEMU
		// down with it. The deferred Stop is a power cut, and this sequence power-cuts a
		// guest that has just rewritten its own bootloader, which is what made the test
		// flaky before a monitor existed. Shutting down as ordinary work rather than from a
		// signal handler also keeps the shutdown out of systemd's stop job for this unit.
		// Ask the guest OS itself, over the channel we already hold, and confirm by watching
		// the VM disappear. NOT the ACPI button: under this NESTED harness an L2 guest never
		// acts on it, though the identical disk, qemu build and command power off in ~2 s on
		// real qemu (B.51). Either way the guest must stop CLEANLY here -- the alternative is
		// killing QEMU moments after the guest rewrote its own bootloader, which made the
		// next boot hang about half the time.
		down, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		if err := g.PowerOff(down); err != nil {
			log.Printf("poweroff request failed: %v", err)
		}
		if err := guest.WaitStopped(down, 25*time.Second); err != nil {
			// Expected NESTED, and only nested: an L2 guest under a nixosTest L1 never
			// completes a shutdown by any trigger, while the identical disk and qemu build
			// power off in ~2 s on real qemu (B.51). Falling through to the deferred Stop
			// power-cuts it -- acceptable here only because the wait above has left the
			// guest idle with its writes flushed, which is what stops this test flaking.
			log.Printf("guest did not stop cleanly, falling back to the power cut: %v", err)
			return
		}
		fmt.Println("CLEAN_SHUTDOWN")
		return
	}

	bringup, cancel := context.WithTimeout(ctx, 5*time.Minute)
	if err := g.BringUp(bringup, spec); err != nil {
		log.Fatalf("bring-up: %v", err)
	}
	if err := g.WaitPrimary(bringup, spec.Resource.Name, guestagent.DefaultPollInterval); err != nil {
		log.Fatalf("bring-up wait-primary: %v", err)
	}
	cancel()
	fmt.Println("CONVERGED") // the testScript waits for this marker

	// B.28/B.30: the maintenance-mode contract. After promotion, drive the full pause →
	// poke → resume lifecycle on the BARE reactor.pause hook (no upgrade/snapshot/btrfs
	// race). It still prints REACTOR_PAUSE_MS first -- the isolated reactor-pause-deadlock
	// gate greps only that (contract #1); the contract test asserts the later markers.
	if os.Getenv("PAUSE_ONLY") != "" {
		runMaintenanceContract(ctx, g)
		<-ctx.Done() // hold the guest alive so the testScript's host-side checks can reach the VIP
		return
	}

	// M3.3: if handed a broken target generation, drive a managed upgrade and expect the
	// health-gate to trip and auto-roll-back {code + data} (DESIGN §7.4) -- same connection.
	if broken := os.Getenv("BROKEN_SYSTEM"); broken != "" {
		// STAGE_FROM is shared with the staging path below: set it and the broken generation
		// is FETCHED rather than expected on the disk (V3.17e). Unset, the old baked-target
		// behaviour stands, so a caller that has not migrated is not silently broken.
		runBrokenUpgrade(ctx, g, broken, guestagent.StageSource{
			URL: os.Getenv("STAGE_FROM"),
			Key: os.Getenv("STAGE_FROM_KEY"),
		})
	}

	// V3.17b: if handed a target the guest does NOT hold, pull it in over a binary cache
	// and switch to it -- the delivery half §8.5 always assumed and never had.
	if target := os.Getenv("STAGE_SYSTEM"); target != "" {
		runStage(ctx, g, target, guestagent.StageSource{
			URL: os.Getenv("STAGE_FROM"),
			Key: os.Getenv("STAGE_FROM_KEY"),
		})
	}

	<-ctx.Done() // hold the guest alive until signalled
}

// runBootSelect reports which generation this launch actually booted, and -- when handed a
// closure -- makes that closure bootable first (os.stageboot: a `staging` profile + a
// bootloader reinstall from the running system, with the default left alone).
//
// Two markers, because the two facts are independent: BOOTED names the generation that came
// up, and STAGED_BOOT says the staging profile is now armable. The testScript reads BOOTED
// from three separate launches of this same code -- one to stage, one with the selector, one
// without -- and it is the comparison ACROSS launches that carries the proof.
func runBootSelect(ctx context.Context, g *guestagent.Client, stage string) {
	call, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()

	sys, err := g.SystemPath(call)
	if err != nil {
		log.Fatalf("SystemPath: %v", err)
	}
	fmt.Printf("BOOTED system=%s\n", sys)

	if stage == "" {
		return
	}
	if stage == sys {
		log.Fatalf("asked to stage %s, which is already booted -- selecting it would prove nothing", stage)
	}
	if err := g.StageBoot(call, stage); err != nil {
		log.Fatalf("stageboot %s: %v", stage, err)
	}
	// Cheap guard on the obvious way to get this wrong: staging must touch the `staging`
	// profile, never the system one, and must not activate. Either mistake moves
	// /run/current-system here. (That the DEFAULT BOOT ENTRY also stayed put is not
	// observable from inside a running guest -- the launch without the selector is what
	// proves it, and that is the testScript's job.)
	if after, err := g.SystemPath(call); err != nil || after != sys {
		log.Fatalf("post-stageboot SystemPath = %q, err=%v; want the unchanged %s", after, err, sys)
	}
	fmt.Printf("STAGED_BOOT system=%s\n", stage)
}

// runStage exercises V3.17(b) against a real guest: a closure that is NOT on the guest's
// disk is fetched from a binary cache and switched to.
//
// The precondition is the whole point, so it is PROVEN rather than assumed, using a guard
// that already exists: os.components resolves paths INSIDE a closure, so it cannot answer at
// all for one that is absent -- and unlike os.switch it changes nothing while asking. Read-before
// = must fail (the guest really lacks it -> the fetch is real), read-after = must succeed (the
// bytes really landed). Without that first failing read this test would pass just as well
// against a disk that had the closure baked all along -- which is exactly the state V3.17
// exists to end.
func runStage(ctx context.Context, g *guestagent.Client, target string, src guestagent.StageSource) {
	call := bounded(ctx)
	cur, err := g.SystemPath(ctx)
	if err != nil {
		log.Fatalf("SystemPath: %v", err)
	}
	if cur == target {
		log.Fatalf("already running %s -- staging it would prove nothing", target)
	}
	// Precondition: the guest does not have it. os.components is the "is it staged?" oracle --
	// it resolves paths INSIDE the closure, so it cannot answer at all for one that is absent,
	// and unlike os.switch or os.stageboot it changes nothing while asking. A SUCCESS here means
	// the closure was already on the disk and this test proves nothing. (It was os.pin until
	// B.53 removed that verb; the property being leaned on is the same one.)
	if err := call(30*time.Second, func(c context.Context) error { _, e := g.Components(c, target); return e }); err == nil {
		log.Fatalf("os.components read %s BEFORE staging -- the closure was already on the disk, so this test proves nothing", target)
	}
	// The fetch. Generous bound: this is the one call that goes to the network.
	if err := call(10*time.Minute, func(c context.Context) error { return g.Stage(c, target, src) }); err != nil {
		log.Fatalf("stage %s from %q: %v", target, src.URL, err)
	}
	// It landed: the same read that could not answer now can.
	if err := call(30*time.Second, func(c context.Context) error { _, e := g.Components(c, target); return e }); err != nil {
		log.Fatalf("os.components still cannot read %s after staging -- the closure did not land: %v", target, err)
	}
	fmt.Println("STAGED")

	// V3.17c1: decide HOW to activate before activating, against a REAL toplevel. The unit
	// tests cover the policy; what only a live guest can prove is that the four boot
	// components are actually readable where we think they are (`readlink` on
	// kernel/initrd/kernel-modules/systemd, `cat` on kernel-params) on both the booted
	// system and a staged closure. The target here differs from the booted generation by one
	// userland file, so the honest answer is `switch` -- if this ever says `reboot`, either
	// the fixture stopped being a userland-only delta or the component reads are lying, and
	// both would make every routine update cost a boot.
	var booted, want guestagent.SystemComponents
	if err := call(30*time.Second, func(c context.Context) (err error) { booted, err = g.Components(c, ""); return }); err != nil {
		log.Fatalf("read booted components: %v", err)
	}
	if err := call(30*time.Second, func(c context.Context) (err error) { want, err = g.Components(c, target); return }); err != nil {
		log.Fatalf("read target components: %v", err)
	}
	if booted.Kernel == "" || booted.KernelParams == "" {
		log.Fatalf("booted components came back empty (%+v) -- the reads are not seeing a real toplevel", booted)
	}
	method, reasons := guest.ActivationFor(booted, want)
	if method != guest.ActivateSwitch {
		log.Fatalf("activation = %s %v for a userland-only delta; want switch", method, reasons)
	}
	fmt.Printf("ACTIVATION method=%s\n", method)

	// And it is usable: activate it and prove the guest now runs it.
	if err := call(5*time.Minute, func(c context.Context) error { return g.Switch(c, target) }); err != nil {
		log.Fatalf("switch to staged %s: %v", target, err)
	}
	var sys string
	if err := call(30*time.Second, func(c context.Context) (err error) { sys, err = g.SystemPath(c); return }); err != nil || sys != target {
		log.Fatalf("post-switch SystemPath = %q, err=%v; want %s", sys, err, target)
	}
	fmt.Printf("STAGED_SYSTEM system=%s\n", sys)
}

// bounded returns a helper that runs one guest call under its own deadline, derived from
// ctx. Every control-channel call wants a bound of its own -- a hung guest must surface as a
// failed step, not a hung driver -- and the bound differs per call (a read is seconds, a
// fetch is minutes). It was a closure inside runStage until the staged broken upgrade needed
// the same thing (V3.17e).
func bounded(ctx context.Context) func(time.Duration, func(context.Context) error) error {
	return func(d time.Duration, f func(context.Context) error) error {
		c, cancel := context.WithTimeout(ctx, d)
		defer cancel()
		return f(c)
	}
}

// runBrokenUpgrade exercises guest.Manager.Upgrade against a deliberately-broken
// target generation, with promoter-coordinated quiesce (M3.4). A correct run trips
// the health-gate and rolls back, surfacing as an error here — that is success,
// printed as ROLLED_BACK for the testScript.
//
// V3.17(e): the broken generation is no longer BAKED onto the disk — it is fetched, from the
// same in-test cache os-stage uses. That is the whole point of the change (a baked target
// meant every nested test carried a second full OS closure in its image), but it also puts
// the test one silent regression away from being vacuous: if the closure were still baked,
// the fetch would be a no-op and nothing would notice. So the absence is PROVEN first, with
// the same read os-stage uses — os.components resolves paths inside a closure, so it cannot
// answer for one that is not there, and unlike os.switch it changes nothing while asking.
func runBrokenUpgrade(ctx context.Context, g *guestagent.Client, target string, src guestagent.StageSource) {
	call := bounded(ctx)
	if src.URL != "" {
		if err := call(30*time.Second, func(c context.Context) error {
			_, e := g.Components(c, target)
			return e
		}); err == nil {
			log.Fatalf("guest ALREADY holds %s before staging — the broken generation is still "+
				"baked into the disk, so this run would prove nothing", target)
		}
		log.Printf("guest does not hold %s (as required); staging it from %s", target, src.URL)
		if err := call(10*time.Minute, func(c context.Context) error { return g.Stage(c, target, src) }); err != nil {
			log.Fatalf("stage %s: %v", target, err)
		}
		fmt.Printf("STAGED_BROKEN system=%s\n", target)
	}

	mgr := guest.NewManager(g, guest.Config{
		HealthURL:      vipHealth,
		ReactorSnippet: "briard", // pause/resume the promoter around the swap (M3.4)
		Logf:           log.Printf,
	})
	spec := model.ServiceSpec{Name: "briard-payload", DataDir: "/var/lib/briard/dummy"}

	up, cancel := context.WithTimeout(ctx, 120*time.Second) // bound the whole upgrade + health-gate wait
	defer cancel()
	ref, err := mgr.Upgrade(up, spec, target)
	if err != nil {
		if ref.System == "" {
			// Failed before the snapshot (e.g. enter-maintenance) -- NOT a real rollback;
			// nothing was switched/restored, so this must not read as success.
			log.Printf("UPGRADE FAILED before the rollback point: %v", err)
			fmt.Println("UPGRADE_FAILED_EARLY")
			return
		}
		// Expected: the broken payload never becomes ready, the gate trips, rollback runs.
		log.Printf("upgrade rolled back (expected): %v", err)
		fmt.Printf("ROLLED_BACK system=%s\n", ref.System)
		return
	}
	fmt.Println("UPGRADE_UNEXPECTED_SUCCESS") // a broken upgrade should never pass the gate
}

// payloadUnit is the payload's promoter-managed systemd unit inside the guest (the
// oci-container service). Matches the Promoter target in the bring-up spec.
const payloadUnit = "podman-briard-payload.service"

// promoterUnits is the ordered promoter chain, with or without a payload. It mirrors
// nixosTest/lib.nix's promoterSnippet and the host agent's promoterUnits: the front door is
// not a member either way -- it rides briard-vip (wantedBy + partOf), so it tracks the
// primary regardless.
func promoterUnits(payload bool) []string {
	units := []string{"briard-data.service"}
	if payload {
		units = append(units, payloadUnit)
	}
	return append(units, "briard-vip.service")
}

// vipState is the payload's persisted tick counter, read over the VIP -- the same
// durable state the failover tests use. Continuity across a payload restart proves the
// DRBD data mount was never torn down (a fresh mount would reload from tick 0).
const vipState = "http://192.168.1.100:8080/state"

// runMaintenanceContract exercises the maintenance-mode CONTRACT (B.30): the properties the
// "stop drbd-reactor == maintenance mode" idiom silently rides on, which nothing enforced
// until B.28 was caught only incidentally through a flaky upgrade. The reactor-pause-deadlock
// nixosTest already guards #1 (pause completes promptly -- no promote-vs-stop deadlock). This
// drives the rest as one lifecycle on the same PAUSE_ONLY hook, printing a marker per point:
//
//	#2 non-destructive     -- after pause the node is still DRBD Primary+quorate, and the
//	                          payload is the SAME running process (pause is not a restart).
//	#3 paused promoter inert-- a deliberate payload stop draws NO reaction (no demote / no
//	                          failover); DRBD staying Primary is the no-demote proxy. The
//	                          restart then recovers with the tick counter continuous, proving
//	                          /var/lib/briard was never unmounted.
//	#4 clean resume        -- resume re-ADOPTS: still Primary, and the payload's active-since
//	                          is unchanged from the restart (adopted, not bounced).
//
// Any violation is fatal (the marker never prints -> the testScript times out and fails,
// with the "CONTRACT VIOLATED" reason in the journal). Ends with MAINTENANCE_CONTRACT_OK.
func runMaintenanceContract(ctx context.Context, g *guestagent.Client) {
	call := func(d time.Duration, f func(context.Context) error) error {
		c, cancel := context.WithTimeout(ctx, d)
		defer cancel()
		return f(c)
	}
	// requirePrimary reads DRBD ground truth and fatals unless the node is Primary+quorate --
	// the no-demote / no-failover invariant that must hold at every step of a maintenance pause.
	requirePrimary := func(when string) {
		var qs model.QuorumState
		if err := call(30*time.Second, func(c context.Context) (err error) { qs, err = g.Status(c, "r0"); return }); err != nil {
			log.Fatalf("status (%s): %v", when, err)
		}
		if !qs.Primary || !qs.Quorate {
			log.Fatalf("CONTRACT VIOLATED (%s): node not Primary+quorate: %+v", when, qs)
		}
	}
	since := func(when string) uint64 {
		var us uint64
		if err := call(30*time.Second, func(c context.Context) (err error) { us, err = g.PayloadActiveSince(c, payloadUnit); return }); err != nil {
			log.Fatalf("payload active-since (%s): %v", when, err)
		}
		return us
	}
	active := func(when string) bool {
		var a bool
		if err := call(30*time.Second, func(c context.Context) (err error) { a, err = g.PayloadActive(c, payloadUnit); return }); err != nil {
			log.Fatalf("payload active (%s): %v", when, err)
		}
		return a
	}
	// waitActive is active() with a bounded wait -- only correct for the baseline, where the
	// payload is still coming up. Every later check reads once on purpose: at "after-pause" a
	// wait would mask a bounce, at "after-stop" it would mask a promoter reaction.
	waitActive := func(when string, timeout time.Duration) bool {
		deadline := time.Now().Add(timeout)
		for {
			if active(when) {
				return true
			}
			if time.Now().After(deadline) {
				return false
			}
			sleep(ctx, 1*time.Second)
		}
	}

	// Baseline: promoter running, payload serving. Confirm the payload is genuinely up and
	// answering at the VIP (so the contract isn't vacuous and the tick counter is non-zero),
	// and capture its active-since identity so a later bounce is detectable.
	//
	// The payload needs WAITING for, not one read: CONVERGED means DRBD went Primary, which is
	// the HEAD of the promoter's ordered unit -- mount → payload container → VIP all follow, and
	// under nested KVM that's seconds. A bare read passed only because a busy guest usually lags
	// the Primary observation behind the container start; on a fast guest it lost the race and
	// failed the precondition 19ms after CONVERGED (nightly 2026-07-27). Bounded, so a payload
	// that never comes up still fails the precondition instead of hanging.
	requirePrimary("baseline")
	if !waitActive("baseline", 90*time.Second) {
		log.Fatal("CONTRACT PRECOND: payload not active at baseline")
	}
	if err := waitHealthz(ctx, 90*time.Second); err != nil {
		log.Fatalf("CONTRACT PRECOND: payload not serving at baseline: %v", err)
	}
	born := since("baseline")

	// #1 pause completes promptly. Time the BARE reactor.pause; REACTOR_PAUSE_MS is what the
	// isolated deadlock gate asserts on (<10s vs the ~90s TimeoutStopSec deadlock, B.28).
	start := time.Now()
	perr := call(130*time.Second, func(c context.Context) error { return g.ReactorPause(c, "briard") })
	fmt.Printf("REACTOR_PAUSE_MS=%d err=%v\n", time.Since(start).Milliseconds(), perr)
	if perr != nil {
		log.Fatalf("reactor.pause: %v", perr)
	}

	// #2 non-destructive: the promoter is down but its promotions stand -- Primary+quorate,
	// and the payload is the SAME process (active-since unchanged: a pause is not a restart).
	requirePrimary("after-pause")
	if got := since("after-pause"); got != born {
		log.Fatalf("CONTRACT VIOLATED (#2): pause bounced the payload (active-since %d -> %d)", born, got)
	}
	if !active("after-pause") {
		log.Fatal("CONTRACT VIOLATED (#2): payload not active after pause")
	}
	// Wait for the counter to climb clear of a fresh-start value before capturing it, so the
	// post-restart continuity check below has real margin: the dummy only ticks ~1/s after a
	// 3s slow start, so a bare read here can still be 0 -- against which a mount-loss reload-
	// to-0 would be indistinguishable. 10 sits well above the handful of ticks a reloaded-from-
	// zero payload could reach during the stop+restart window.
	preTicks, err := waitTicks(ctx, 10, 30*time.Second)
	if err != nil {
		log.Fatalf("baseline ticks: %v", err)
	}
	fmt.Printf("CONTRACT_PAUSE_NONDESTRUCTIVE ticks=%d\n", preTicks)

	// #3 the paused promoter is inert: stop the payload deliberately, then give a (buggy)
	// promoter a settle window to wrongly react. The guarantee: it does NOT -- no demote,
	// no unmount, no failover. DRBD staying Primary+quorate is the no-demote proxy.
	if err := call(30*time.Second, func(c context.Context) error { return g.PayloadStop(c, payloadUnit) }); err != nil {
		log.Fatalf("payload stop: %v", err)
	}
	sleep(ctx, 8*time.Second) // long enough for a promoter reaction to manifest, if any
	if active("after-stop") {
		log.Fatal("CONTRACT PRECOND: payload still active after a deliberate stop")
	}
	requirePrimary("after-stop-while-paused") // the core guarantee: the stop drew no failover
	fmt.Println("CONTRACT_PAUSED_PROMOTER_INERT")

	// Restart the payload and prove the mount survived: /healthz recovers and the tick
	// counter is continuous with the pre-stop value (a torn-down mount would reload tick 0).
	if err := call(30*time.Second, func(c context.Context) error { return g.PayloadStart(c, payloadUnit) }); err != nil {
		log.Fatalf("payload start: %v", err)
	}
	if err := waitHealthz(ctx, 60*time.Second); err != nil {
		log.Fatalf("payload did not recover after restart: %v", err)
	}
	sleep(ctx, 2*time.Second) // let at least one post-ready tick land before comparing
	postTicks, err := httpTicks(ctx)
	if err != nil {
		log.Fatalf("read post-restart ticks: %v", err)
	}
	if postTicks < preTicks {
		log.Fatalf("CONTRACT VIOLATED (#3): data mount lost -- ticks reset %d -> %d (expected >= %d)", preTicks, postTicks, preTicks)
	}
	reborn := since("after-restart")
	fmt.Printf("CONTRACT_PAYLOAD_RESTARTED ticks=%d\n", postTicks)

	// #4 clean resume: bring the promoter back. It must re-ADOPT the already-Primary,
	// already-running payload -- still Primary (no demote) and active-since unchanged from
	// the restart (no bounce). A resume that demotes+repromotes would fail both.
	if err := call(30*time.Second, func(c context.Context) error { return g.ReactorResume(c, "briard") }); err != nil {
		log.Fatalf("reactor.resume: %v", err)
	}
	sleep(ctx, 8*time.Second)
	requirePrimary("after-resume")
	if got := since("after-resume"); got != reborn {
		log.Fatalf("CONTRACT VIOLATED (#4): resume bounced the payload (active-since %d -> %d)", reborn, got)
	}
	if !active("after-resume") {
		log.Fatal("CONTRACT VIOLATED (#4): payload not active after resume")
	}
	fmt.Println("CONTRACT_RESUME_CLEAN")
	fmt.Println("MAINTENANCE_CONTRACT_OK")
}

// waitTicks polls the payload's tick counter over the VIP until it reaches at least min,
// giving the mount-survival check (post-restart >= pre-stop) a meaningful margin.
func waitTicks(ctx context.Context, min int64, timeout time.Duration) (int64, error) {
	deadline := time.Now().Add(timeout)
	for {
		n, err := httpTicks(ctx)
		if err == nil && n >= min {
			return n, nil
		}
		if time.Now().After(deadline) {
			if err != nil {
				return 0, err
			}
			return n, fmt.Errorf("ticks reached only %d (< %d) within %s", n, min, timeout)
		}
		sleep(ctx, 1*time.Second)
	}
}

// httpTicks reads the payload's persisted tick counter over the VIP.
func httpTicks(ctx context.Context) (int64, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, vipState, nil)
	if err != nil {
		return 0, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("GET %s: %s", vipState, resp.Status)
	}
	var s struct {
		Ticks int64 `json:"ticks"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&s); err != nil {
		return 0, err
	}
	return s.Ticks, nil
}

// waitHealthz polls the VIP /healthz until it answers 200 or the deadline passes.
func waitHealthz(ctx context.Context, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, vipHealth, nil)
		if err != nil {
			return err
		}
		resp, err := http.DefaultClient.Do(req)
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return nil
			}
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("healthz not 200 within %s", timeout)
		}
		sleep(ctx, 1*time.Second)
	}
}

// sleep pauses for d, returning early if ctx is cancelled (the guest is being torn down).
func sleep(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}
