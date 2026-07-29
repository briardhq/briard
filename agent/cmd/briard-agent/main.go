// Command agent is the host-side Briard daemon (privileged), and -- with --guest --
// the in-guest control agent that serves the host over the virtio-serial channel.
//
// The host half orchestrates the guest and reports status; drbd-reactor inside the
// guest drives failover. See docs/DESIGN.md §8.7.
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
	"strings"
	"syscall"

	"briard.io/agent/cli"
	"briard.io/agent/guestagent"
	"briard.io/agent/reportcard"
)

func main() {
	// V3.16a: `briard` — the operator CLI, a MODE of this binary rather than a second one.
	// A bare first argument (no leading '-') is a subcommand; the daemon modes keep their flags,
	// so install.sh, the systemd unit and every existing test are untouched by this door opening.
	if len(os.Args) > 1 && !strings.HasPrefix(os.Args[1], "-") {
		os.Exit(cli.Main(context.Background(), os.Args[1:], os.Stdout, os.Stderr))
	}

	guest := flag.Bool("guest", false, "run as the in-guest control agent (serve the host channel)")
	deadman := flag.Bool("deadman", false, "run as the in-guest host-agent deadman (V3.4d)")
	reportCard := flag.Bool("report-card", false, "inspect the host for briard readiness and exit (V3.6a install gate; exit 0 = admit, 1 = refused)")
	fetchInstall := flag.String("fetch-install", "", "fetch+verify the signed artifact set into <dir> and exit (V3.6a install; env BRIARD_CHANNEL_URL + BRIARD_KEYRING)")
	flag.Parse()

	// V3.6a: the machine report card -- the free-local installer's first gate (DESIGN §8.4.1).
	// Pure host inspection (no host subsystems), so it runs on any build; refuses the unfit with
	// the fix named before anything is installed.
	if *reportCard {
		if !reportcard.Run(os.Stdout, os.Getenv("NET_MODE") == "macvtap") {
			os.Exit(1)
		}
		return
	}

	// SIGTERM/SIGINT cancels the context: the guest agent's serve loop returns and
	// the host agent stops its guest -- so `systemctl stop` is a clean shutdown.
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	// V3.6a: the installer's signed-artifact fetch (assertion e) -- verify the qemu bundle +
	// guest image against the release keyring before install.sh uses them. Host-only (it pulls
	// in net/http); runFetchInstall is stubbed out of a `-tags guest` build.
	if *fetchInstall != "" {
		if err := runFetchInstall(ctx, *fetchInstall); err != nil {
			log.Fatalf("fetch-install: %v", err)
		}
		return
	}

	if *deadman {
		// The host-agent deadman runs as its OWN guest service (briard-deadman), decoupled from
		// the per-connection guest agent (which crash-loops while the host is down) — DESIGN §8.7.
		if err := guestagent.RunDeadman(ctx); err != nil {
			log.Fatalf("deadman: %v", err)
		}
		return
	}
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
	// ServeStamped bumps the deadman's contact stamp on each request; the deadman itself runs in
	// its own process (briard-deadman → RunDeadman), decoupled from this connection lifecycle.
	return guestagent.ServeStamped(ctx, conn, guestagent.NewOSExecutor())
}
