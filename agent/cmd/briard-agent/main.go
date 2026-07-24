// Command agent is the host-side Briard daemon (privileged), and -- with --guest --
// the in-guest control agent that serves the host over the virtio-serial channel.
//
// The host half orchestrates the guest and reports status; drbd-reactor inside the
// guest drives failover. See docs/DESIGN.md §8.7, docs/V0.md §0, §7.
//
// B.8: the host path lives behind the `!guest` build tag (runHost in main_host.go), so
// `go build -tags guest` produces a guest-only binary that never links the host
// subsystems (platform/QEMU launcher, net/http health probing, the TLS stack they pull
// in) -- the binary the guest VM actually ships. The default (untagged) build keeps both.
package main

import (
	"context"
	"flag"
	"log"
	"os"
	"os/signal"
	"syscall"

	"briard.io/agent/guestagent"
)

func main() {
	guest := flag.Bool("guest", false, "run as the in-guest control agent (serve the host channel)")
	flag.Parse()

	// SIGTERM/SIGINT cancels the context: the guest agent's serve loop returns and
	// the host agent stops its guest -- so `systemctl stop` is a clean shutdown.
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	if *guest {
		if err := runGuest(ctx); err != nil {
			log.Fatalf("guest agent: %v", err)
		}
		return
	}
	// Host path (V1.0): boot the guest, drive bring-up, observe status. runHost is
	// compiled out of a `-tags guest` build (main_guest.go stubs it), so the guest
	// binary doesn't link the host subsystems.
	if err := runHost(ctx); err != nil {
		log.Fatalf("host agent: %v", err)
	}
}

// runGuest opens the virtio-serial port and serves the guestagent dispatch loop.
func runGuest(ctx context.Context) error {
	conn, err := os.OpenFile(guestagent.ControlPortDev, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer conn.Close()
	// ServeDeadman runs the host-agent deadman (V3.4d) alongside the dispatch loop: it reboots
	// the guest if the host agent goes silent past T_deadman (quorum-gated, graceful reboot).
	return guestagent.ServeDeadman(ctx, conn, guestagent.NewOSExecutor())
}
