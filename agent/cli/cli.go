// Package cli is `briard` — the operator front (V3.16a).
//
// It is a MODE of the agent binary, not a second one. The binary was already a multitool
// (--guest, --deadman, --report-card, --fetch-install), and the decisive argument against a
// separate CLI is self-update: V3.4b built a single-binary story, so a second binary would need
// its own signing, staging and update path PLUS a version-lockstep story with the agent — and a
// CLI speaking api.Directive to a differently-versioned agent is a bug class that one binary
// makes structurally impossible.
//
// Named `briard` rather than `briardctl`: install.sh never puts the binary on $PATH, so the
// operator-facing name is a free symlink independent of the on-disk name. The -ctl precedents
// (systemctl/kubectl/machinectl) front SYSTEM DAEMONS; the product-CLI convention is the bare
// name — docker, podman, nix, gh, and most closely tailscaled/tailscale, which is our exact
// shape: a daemon plus a CLI, for a managed service with an agent on user hardware.
//
// Every verb here is an INJECTOR (V3.16b): it submits an api.Directive to the running agent over
// its admin socket and prints the terminal outcome. The agent does the work, through the same
// path the cloud's directives take.
package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"

	"briard.io/shared/api"
)

// defaultSock mirrors ConfigFromEnv's ADMIN_SOCK default (agent/host/config.go). The literal is
// written twice rather than shared, because the alternative — a const in shared/api — would put
// a deployment path in the closed wire-contract package. Keep the two in step; a mismatch
// surfaces as "is the agent running?", which is why that error names the path it tried.
const defaultSock = "/run/briard/admin.sock"

// Main runs one CLI invocation and returns the process exit code: 0 when the directive reached a
// clean terminal state, 1 when the node refused or reverted it, 2 for a usage error.
//
// The refused/reverted case exits NON-ZERO on purpose. `briard` is the seam a script (and later
// the UI) drives, so an op that rolled back must be distinguishable from one that worked without
// parsing prose — an admin tool that always exits 0 is one nobody can automate against.
func Main(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		usage(stderr)
		return 2
	}
	switch args[0] {
	case "help", "-h", "--help":
		usage(stdout)
		return 0
	case "directive":
		return runDirective(ctx, args[1:], stdout, stderr)
	case "service":
		return runService(ctx, args[1:], stdout, stderr)
	default:
		fmt.Fprintf(stderr, "briard: unknown command %q\n\n", args[0])
		usage(stderr)
		return 2
	}
}

func usage(w io.Writer) {
	fmt.Fprint(w, `briard — administer the node this command runs on.

Usage:
  briard service install <name>       install a catalogued service on this node
  briard directive <kind> [payload]   submit a directive to the local agent
  briard help                         show this message

Every command talks to the running briard-agent over its admin socket
(`+defaultSock+`, override with -sock or $ADMIN_SOCK) and needs root.

`)
}

// runDirective is the primitive the higher-level verbs are sugar over: hand the agent a raw
// directive and report what it did. It is deliberately the first verb built — it exercises the
// whole door with kinds that already exist (noop, log), so the local path is proven before any
// new directive kind widens the shared/api allowlist.
func runDirective(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("briard directive", flag.ContinueOnError)
	fs.SetOutput(stderr)
	sock := fs.String("sock", sockDefault(), "the agent's admin socket")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() < 1 || fs.NArg() > 2 {
		fmt.Fprint(stderr, "briard directive: want <kind> [payload]\n")
		return 2
	}
	d := api.Directive{Kind: fs.Arg(0)}
	if fs.NArg() == 2 {
		d.Payload = fs.Arg(1)
	}
	o, err := submit(ctx, *sock, d)
	if err != nil {
		fmt.Fprintf(stderr, "briard: %v\n", err)
		return 1
	}
	if o.Detail != "" {
		fmt.Fprintf(stdout, "%s: %s\n", o.State, o.Detail)
	} else {
		fmt.Fprintf(stdout, "%s\n", o.State)
	}
	if o.State != api.OutcomeDone {
		return 1
	}
	return 0
}

// runService is the first verb that is SUGAR over `directive` rather than a separate mechanism —
// which is the shape every later verb should copy. `briard service install ha` is exactly
// `briard directive service-install ha`, so there is one path through the agent and the CLI adds
// only a name a human would guess.
//
// It blocks until the node reaches a terminal state, because an install is a maintenance
// operation on a live promoted resource: returning early would leave an operator guessing whether
// the thing they just did is still happening.
func runService(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) < 1 || args[0] != "install" {
		fmt.Fprint(stderr, "briard service: want `install <name>`\n")
		return 2
	}
	fs := flag.NewFlagSet("briard service install", flag.ContinueOnError)
	fs.SetOutput(stderr)
	sock := fs.String("sock", sockDefault(), "the agent's admin socket")
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	if fs.NArg() != 1 {
		fmt.Fprint(stderr, "briard service install: want exactly one service name\n")
		return 2
	}
	name := fs.Arg(0)
	fmt.Fprintf(stdout, "installing %s (this takes a few minutes; the node stays up)\n", name)
	o, err := submit(ctx, *sock, api.Directive{Kind: api.DirectiveServiceInstall, Payload: name})
	if err != nil {
		fmt.Fprintf(stderr, "briard: %v\n", err)
		return 1
	}
	switch o.State {
	case api.OutcomeDone:
		fmt.Fprintf(stdout, "%s installed and serving\n", name)
		return 0
	case api.OutcomeRolledBack:
		// The distinction an operator most needs: the node is back as it was, so this is a failed
		// install rather than a broken node.
		fmt.Fprintf(stderr, "%s did not come up; the node was reverted and is unchanged: %s\n", name, o.Detail)
		return 1
	default:
		fmt.Fprintf(stderr, "%s install failed: %s\n", name, o.Detail)
		return 1
	}
}

func sockDefault() string {
	if s := os.Getenv("ADMIN_SOCK"); s != "" {
		return s
	}
	return defaultSock
}

// submit sends one directive and blocks for its outcome.
//
// There is no client-side deadline by design: a payload or OS upgrade legitimately runs for
// minutes (the agent bounds it at 10 and 15 respectively), and a CLI that timed out first would
// report failure for an op still in flight — then invite the operator to "retry" a node that is
// mid-upgrade. Waiting is the honest behaviour; Ctrl-C is the operator's own escape.
func submit(ctx context.Context, sock string, d api.Directive) (api.DirectiveOutcome, error) {
	var zero api.DirectiveOutcome
	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, "unix", sock)
	if err != nil {
		// The two things actually wrong when this fails, named so the operator doesn't have to
		// guess: the agent isn't up, or this isn't root.
		return zero, fmt.Errorf("cannot reach the agent at %s (is briard-agent running, and are you root?): %w", sock, err)
	}
	defer conn.Close()
	if err := json.NewEncoder(conn).Encode(d); err != nil {
		return zero, fmt.Errorf("submitting the directive: %w", err)
	}
	var o api.DirectiveOutcome
	if err := json.NewDecoder(conn).Decode(&o); err != nil {
		if errors.Is(err, io.EOF) {
			return zero, errors.New("the agent closed the connection without reporting an outcome")
		}
		return zero, fmt.Errorf("reading the outcome: %w", err)
	}
	return o, nil
}
