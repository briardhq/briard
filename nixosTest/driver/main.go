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
	"fmt"
	"log"
	"net"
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
		ServiceTap:  os.Getenv("SERVICE_TAP"),  // host tap -> guest eth1 (the VIP NIC)
		SerialLog:   os.Getenv("GUEST_SERIAL"), // capture guest console for debugging (empty = discard)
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
		// The full ordered unit: data mount -> payload container -> VIP claim.
		Promoter: []string{"briard-data.service", "podman-briard-payload.service", "briard-vip.service"},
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

	bringup, cancel := context.WithTimeout(ctx, 5*time.Minute)
	if err := g.BringUp(bringup, spec); err != nil {
		log.Fatalf("bring-up: %v", err)
	}
	if err := g.WaitPrimary(bringup, spec.Resource.Name, guestagent.DefaultPollInterval); err != nil {
		log.Fatalf("bring-up wait-primary: %v", err)
	}
	cancel()
	fmt.Println("CONVERGED") // the testScript waits for this marker

	// B.28: isolate the promote-vs-stop systemd deadlock. After promotion, time a BARE
	// reactor.pause (systemctl stop drbd-reactor) -- no upgrade, no snapshot, no btrfs race.
	// On the buggy config the reactor fires a shutdown-promote that deadlocks against its own
	// stop (drbd-services@r0.target Before=drbd-reactor.service) -> ~90s SIGKILL; fixed -> ms.
	// Deterministic (the deadlock was 16/16); prints REACTOR_PAUSE_MS for the testScript.
	if os.Getenv("PAUSE_ONLY") != "" {
		pctx, pcancel := context.WithTimeout(ctx, 130*time.Second)
		start := time.Now()
		err := g.ReactorPause(pctx, "briard")
		ms := time.Since(start).Milliseconds()
		pcancel()
		fmt.Printf("REACTOR_PAUSE_MS=%d err=%v\n", ms, err)
		rctx, rcancel := context.WithTimeout(context.Background(), 30*time.Second)
		_ = g.ReactorResume(rctx, "briard") // leave the node sane (best-effort)
		rcancel()
		return
	}

	// M3.3: if handed a broken target generation, drive a managed upgrade and expect the
	// health-gate to trip and auto-roll-back {code + data} (DESIGN §7.4) -- same connection.
	if broken := os.Getenv("BROKEN_SYSTEM"); broken != "" {
		runBrokenUpgrade(ctx, g, broken)
	}

	// V2.0c: if handed a target generation, stage the code identity a peer's upgrade would
	// have replicated, then drive the host-side converge (os.switch to the pin) and prove
	// the node ends up running it and serving -- the converge-and-serve half of §7.7.
	if target := os.Getenv("CONVERGE_SYSTEM"); target != "" {
		runConverge(ctx, g, target)
	}

	<-ctx.Done() // hold the guest alive until signalled
}

// runConverge exercises the V2.0c host-driven converge-and-serve path against a real
// guest. It stages the code identity an upgraded peer would have replicated (SystemPin),
// reads it back through the exact verb the host's observe loop uses (os.reqsystem), then
// drives Manager.Converge -- the whole-OS switch the host owns (Principle 8). Success =
// the guest now runs the pinned closure (proven by a post-switch os.system read, so a
// no-op can't satisfy it) AND still serves at the VIP; printed CONVERGED_SYSTEM.
func runConverge(ctx context.Context, g *guestagent.Client, target string) {
	call := func(d time.Duration, f func(context.Context) error) error {
		c, cancel := context.WithTimeout(ctx, d)
		defer cancel()
		return f(c)
	}
	// Stage the pin as an upgraded peer would (replicated .code-system); SystemPin verifies
	// the closure is present, so the converge is a select, not a build on a failover path.
	if err := call(30*time.Second, func(c context.Context) error { return g.SystemPin(c, target) }); err != nil {
		log.Fatalf("stage data pin %s: %v", target, err)
	}
	// Read it back through the host's os.reqsystem verb -- ground truth for "what code the
	// data demands".
	var req, cur string
	if err := call(30*time.Second, func(c context.Context) (err error) { req, err = g.RequiredSystem(c); return }); err != nil || req != target {
		log.Fatalf("RequiredSystem = %q, err=%v; want %s", req, err, target)
	}
	// Confirm the node is genuinely cross-version first, so a passing test can't be a no-op.
	if err := call(30*time.Second, func(c context.Context) (err error) { cur, err = g.SystemPath(c); return }); err != nil {
		log.Fatalf("SystemPath: %v", err)
	}
	if cur == req {
		log.Fatalf("already on the pinned system %s -- converge would be a no-op", req)
	}

	mgr := guest.NewManager(g, guest.Config{
		HealthURL:      vipHealth,
		ReactorSnippet: "briard", // pause/resume the promoter around the switch (M3.4)
		Logf:           log.Printf,
	})
	spec := model.ServiceSpec{Name: "briard-payload", DataDir: "/var/lib/briard/dummy"}
	cctx, cancel := context.WithTimeout(ctx, 120*time.Second)
	defer cancel()
	if err := mgr.Converge(cctx, spec, req); err != nil {
		log.Fatalf("converge to %s: %v", req, err)
	}
	// Prove the switch actually happened (not a no-op): the guest now runs the pin.
	var sys string
	if err := call(30*time.Second, func(c context.Context) (err error) { sys, err = g.SystemPath(c); return }); err != nil || sys != target {
		log.Fatalf("post-converge SystemPath = %q, err=%v; want %s", sys, err, target)
	}
	fmt.Printf("CONVERGED_SYSTEM system=%s\n", sys)
}

// runBrokenUpgrade exercises guest.Manager.Upgrade against a deliberately-broken
// target generation, with promoter-coordinated quiesce (M3.4). A correct run trips
// the health-gate and rolls back, surfacing as an error here — that is success,
// printed as ROLLED_BACK for the testScript.
func runBrokenUpgrade(ctx context.Context, g *guestagent.Client, target string) {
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
