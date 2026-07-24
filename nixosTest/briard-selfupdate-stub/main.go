// Command briard-selfupdate-stub is a TEST-ONLY stand-in agent for the V3.4b
// self-update pivot proof (nixosTest/agent-selfupdate.nix). It is not shipped with the
// product — it exists only so the frozen commit/revert mechanism can be exercised
// hermetically, without a full nested-VM guest bring-up.
//
// It stands in for the one piece of *agent* code in the update loop: the trialed binary
// deciding whether to signal systemd readiness (DESIGN §8.8). Mode comes from argv so a
// candidate on disk is a tiny `exec .../briard-selfupdate-stub <mode> [id]` script the
// frozen briard-exec wrapper runs:
//
//	ready [id]  send READY=1 (from THIS pid, so NotifyAccess=main accepts it, exactly as
//	            the real agent does on healthy convergence) then block → systemd considers
//	            the unit started → ExecStartPost/briard-commit runs → agent.next committed
//	    crash   exit 1 immediately → start fails → ExecStartPost never runs → revert
//	    hang    block WITHOUT sending READY → TimeoutStartSec trips → start fails → revert
//
// It deliberately reuses the real briard.io/shared/sdnotify so the test also proves that
// package works against a live $NOTIFY_SOCKET (the unit tests only use a fake socket).
package main

import (
	"fmt"
	"os"
	"time"

	"briard.io/shared/sdnotify"
)

func main() {
	mode := "ready"
	if len(os.Args) > 1 {
		mode = os.Args[1]
	}
	id := ""
	if len(os.Args) > 2 {
		id = os.Args[2]
	}
	// Announce on stderr → the journal, so the test can prove the trial binary actually
	// ran (a non-vacuous revert proof) before the mechanism reverts it.
	fmt.Fprintf(os.Stderr, "briard-selfupdate-stub mode=%s id=%s\n", mode, id)

	switch mode {
	case "crash":
		os.Exit(1)
	case "hang":
		block() // never READY: TimeoutStartSec must catch the up-but-unhealthy hang
	default: // "ready"
		if err := sdnotify.Ready(); err != nil {
			fmt.Fprintf(os.Stderr, "briard-selfupdate-stub: sd_notify READY failed: %v\n", err)
			os.Exit(2)
		}
		block()
	}
}

// block sleeps forever — the healthy agent stays up; systemd's Restart=always never fires
// in steady state. (A bare select{} would panic as an all-goroutines-asleep deadlock.)
func block() {
	for {
		time.Sleep(time.Hour)
	}
}
