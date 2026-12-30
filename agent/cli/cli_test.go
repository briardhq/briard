package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"os/user"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"time"

	"briard.io/agent/apps"
	"briard.io/agent/install"
	"briard.io/agent/quadlet"
	"briard.io/internal/testsock"
	"briard.io/shared/api"
)

// fakeAgent stands in for the host agent's admin door: accept one connection, decode the
// directive, reply with a canned outcome. Returns the socket path and the directives it saw.
func fakeAgent(t *testing.T, reply api.DirectiveOutcome) (string, func() []api.Directive) {
	t.Helper()
	sock := filepath.Join(testsock.Dir(t), "admin.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { ln.Close() })
	seen := make(chan api.Directive, 8)
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			var d api.Directive
			if err := json.NewDecoder(conn).Decode(&d); err == nil {
				seen <- d
				o := reply
				o.ID = d.ID
				_ = json.NewEncoder(conn).Encode(o)
			}
			conn.Close()
		}
	}()
	return sock, func() []api.Directive {
		close(seen)
		var out []api.Directive
		for d := range seen {
			out = append(out, d)
		}
		return out
	}
}

// TestDirectiveRoundTrip: the CLI submits what it was asked to and prints what came back.
func TestDirectiveRoundTrip(t *testing.T) {
	sock, seen := fakeAgent(t, api.DirectiveOutcome{State: api.OutcomeDone, Detail: "acked"})
	var out, errOut bytes.Buffer
	code := Main(context.Background(), []string{"directive", "-sock", sock, "log", "marker"}, &out, &errOut)
	if code != 0 {
		t.Fatalf("exit = %d (stderr %q), want 0", code, errOut.String())
	}
	if got := out.String(); !strings.Contains(got, "done") || !strings.Contains(got, "acked") {
		t.Fatalf("stdout = %q, want the outcome state and detail", got)
	}
	ds := seen()
	if len(ds) != 1 || ds[0].Kind != "log" || ds[0].Payload != "marker" {
		t.Fatalf("agent saw %+v, want one log/marker directive", ds)
	}
}

// TestDirectiveExitsNonZeroWhenRefused makes the CLI automatable: a node that refused or
// reverted an op must be distinguishable from one that applied it without parsing prose. A tool
// that always exits 0 cannot be scripted against, and this is the seam the UI will drive.
func TestDirectiveExitsNonZeroWhenRefused(t *testing.T) {
	for _, state := range []string{api.OutcomeFailed, api.OutcomeRolledBack} {
		t.Run(state, func(t *testing.T) {
			sock, _ := fakeAgent(t, api.DirectiveOutcome{State: state, Detail: "nope"})
			var out, errOut bytes.Buffer
			if code := Main(context.Background(), []string{"directive", "-sock", sock, "upgrade", "x"}, &out, &errOut); code != 1 {
				t.Fatalf("exit = %d, want 1 for a %s outcome", code, state)
			}
			if !strings.Contains(out.String(), state) {
				t.Fatalf("stdout = %q, want it to name the %s state", out.String(), state)
			}
		})
	}
}

// TestDirectiveUnreachableAgent: the failure an operator actually hits first. The message has to
// name the path and the two real causes, or the next step is a guess.
func TestDirectiveUnreachableAgent(t *testing.T) {
	sock := filepath.Join(testsock.Dir(t), "absent.sock")
	var out, errOut bytes.Buffer
	if code := Main(context.Background(), []string{"directive", "-sock", sock, "noop"}, &out, &errOut); code != 1 {
		t.Fatalf("exit = %d, want 1", code)
	}
	msg := errOut.String()
	for _, want := range []string{sock, "briard-agent", privHint} {
		if !strings.Contains(msg, want) {
			t.Fatalf("stderr = %q, want it to mention %q", msg, want)
		}
	}
}

// TestUsageErrors: usage problems exit 2, distinct from an op the node refused (1). Conflating
// them would make "I typed it wrong" and "the node rolled back" the same event to a script.
func TestUsageErrors(t *testing.T) {
	sock, _ := fakeAgent(t, api.DirectiveOutcome{State: api.OutcomeDone})
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"unknown command", []string{"frobnicate"}},
		{"no kind", []string{"directive", "-sock", sock}},
		{"too many args", []string{"directive", "-sock", sock, "log", "a", "b"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out, errOut bytes.Buffer
			if code := Main(context.Background(), tc.args, &out, &errOut); code != 2 {
				t.Fatalf("exit = %d, want 2", code)
			}
		})
	}
}

// TestHelpSucceeds: `briard help` is a success, not a usage error, and names the socket so an
// operator can find the door without reading the source.
func TestHelpSucceeds(t *testing.T) {
	var out, errOut bytes.Buffer
	if code := Main(context.Background(), []string{"help"}, &out, &errOut); code != 0 {
		t.Fatalf("exit = %d, want 0", code)
	}
	if !strings.Contains(out.String(), defaultSock) {
		t.Fatalf("help = %q, want it to name %s", out.String(), defaultSock)
	}
}

// TestSockDefaultFollowsEnv: ADMIN_SOCK moves both halves of the door together — the agent reads
// it in ConfigFromEnv, the CLI here. Without this a non-default deployment would have a listener
// nobody could find.
func TestSockDefaultFollowsEnv(t *testing.T) {
	if got := sockDefault(); got != defaultSock {
		t.Fatalf("sockDefault() = %q, want %q", got, defaultSock)
	}
	t.Setenv("ADMIN_SOCK", "/tmp/elsewhere.sock")
	if got := sockDefault(); got != "/tmp/elsewhere.sock" {
		t.Fatalf("sockDefault() = %q, want the env override", got)
	}
}

// `briard handover` sends the right mode and does not claim who took over: the node
// cannot see that (drbd-reactorctl evict says "not me", never "you"), so a CLI that named a
// successor would be inventing the one fact the operator ran the command for.
func TestHandoverModes(t *testing.T) {
	for _, c := range []struct {
		name    string
		args    []string
		payload string
	}{
		{"plain", []string{"handover"}, ""},
		{"keep-masked, for a node about to reboot", []string{"handover", "-keep-masked"}, "keep-masked"},
		{"unmask, the deliberate release", []string{"handover", "-unmask"}, "unmask"},
	} {
		t.Run(c.name, func(t *testing.T) {
			sock, seen := fakeAgent(t, api.DirectiveOutcome{State: api.OutcomeDone})
			var out, errOut bytes.Buffer
			code := Main(context.Background(), append(c.args, "-sock", sock), &out, &errOut)
			if code != 0 {
				t.Fatalf("exit = %d (stderr %q), want 0", code, errOut.String())
			}
			ds := seen()
			if len(ds) != 1 || ds[0].Kind != api.DirectiveHandover || ds[0].Payload != c.payload {
				t.Fatalf("agent saw %+v, want one handover with payload %q", ds, c.payload)
			}
		})
	}
}

func TestHandoverUsageErrors(t *testing.T) {
	for _, args := range [][]string{
		{"handover", "-keep-masked", "-unmask"}, // opposites
		{"handover", "node2"},                   // it evicts THIS node; naming another is a misunderstanding
	} {
		var out, errOut bytes.Buffer
		if code := Main(context.Background(), args, &out, &errOut); code != 2 {
			t.Errorf("%v exited %d, want 2 (usage)", args, code)
		}
	}
}

// A refused handover exits non-zero, like every other verb -- the property that makes the CLI
// scriptable, which the rigs' host.succeed calls depend on (install-macvtap, install-bridge).
func TestHandoverExitsNonZeroWhenRefused(t *testing.T) {
	sock, _ := fakeAgent(t, api.DirectiveOutcome{State: api.OutcomeFailed, Detail: "no peer"})
	var out, errOut bytes.Buffer
	if code := Main(context.Background(), []string{"handover", "-sock", sock}, &out, &errOut); code != 1 {
		t.Fatalf("exit = %d, want 1", code)
	}
	if !strings.Contains(errOut.String(), "no peer") {
		t.Errorf("stderr = %q, want the reason", errOut.String())
	}
}

// `briard rescue` without -yes must not reach the agent. It is the only destructive verb Main
// dispatches (everything else it runs is reversible or health-gated; `uninstall` is main()'s), so
// the guard is asserted on the wire, not on the exit code: a version that printed the warning and
// submitted anyway would still exit non-zero on a refusing fake and look correct.
func TestRescueWithoutConfirmationSubmitsNothing(t *testing.T) {
	sock, seen := fakeAgent(t, api.DirectiveOutcome{State: api.OutcomeDone})
	var out, errOut bytes.Buffer
	code := Main(context.Background(), []string{"rescue", "-sock", sock}, &out, &errOut)
	if code != 2 {
		t.Errorf("exit = %d, want 2 (usage refusal)", code)
	}
	if ds := seen(); len(ds) != 0 {
		t.Fatalf("agent saw %+v -- an unconfirmed rescue reached the node", ds)
	}
	// The refusal must answer the operator's real question -- am I about to lose my data? Without
	// that sentence the guard is still there but the reason to trust it is not.
	if !strings.Contains(errOut.String(), "DATA IS NOT TOUCHED") {
		t.Errorf("refusal did not say the data survives; got:\n%s", errOut.String())
	}
}

// With -yes it submits exactly one rescue directive, and carries no payload -- the node rescues
// itself from its own disk, so there is nothing for a caller to name (or to get wrong).
func TestRescueConfirmedSubmitsOneDirective(t *testing.T) {
	sock, seen := fakeAgent(t, api.DirectiveOutcome{State: api.OutcomeDone})
	var out, errOut bytes.Buffer
	code := Main(context.Background(), []string{"rescue", "-yes", "-sock", sock}, &out, &errOut)
	if code != 0 {
		t.Fatalf("exit = %d (stderr %q), want 0", code, errOut.String())
	}
	ds := seen()
	if len(ds) != 1 || ds[0].Kind != api.DirectiveRescue || ds[0].Payload != "" {
		t.Fatalf("agent saw %+v, want exactly one rescue with no payload", ds)
	}
}

// A refused rescue exits non-zero, so a script driving this can tell a rebuilt node from one that
// declined -- the CLI-wide contract, and it matters most on the verb whose failure means the node
// is still broken.
func TestRescueRefusedExitsNonZero(t *testing.T) {
	sock, _ := fakeAgent(t, api.DirectiveOutcome{State: api.OutcomeFailed, Detail: "not an overlay"})
	var out, errOut bytes.Buffer
	if code := Main(context.Background(), []string{"rescue", "-yes", "-sock", sock}, &out, &errOut); code != 1 {
		t.Errorf("exit = %d, want 1", code)
	}
	if !strings.Contains(errOut.String(), "not an overlay") {
		t.Errorf("the node's reason was not surfaced; got %q", errOut.String())
	}
}

// TestNoArgsIsHelp: `briard` alone prints the help and succeeds. It must never start the
// privileged host agent, a bare word away from the CLI and the invocation a curious user is most
// likely to try first; the daemon is `briard run`, and nothing reaches this path expecting a
// process to stay up.
func TestNoArgsIsHelp(t *testing.T) {
	var bare, explicit, errOut bytes.Buffer
	if code := Main(context.Background(), nil, &bare, &errOut); code != 0 {
		t.Fatalf("exit = %d, want 0 — no arguments is the help, not a usage error", code)
	}
	if errOut.Len() != 0 {
		t.Errorf("stderr = %q, want the help on stdout (it was asked for, not complained about)", errOut.String())
	}
	if code := Main(context.Background(), []string{"help"}, &explicit, &errOut); code != 0 {
		t.Fatalf("`help` exit = %d, want 0", code)
	}
	if bare.String() != explicit.String() {
		t.Errorf("`briard` and `briard help` printed different things; they are the same request")
	}
}

// TestEveryCommandIsDocumented pins the user-visible surface to a list written here, not read
// from `commands`. Dispatch and the help are one table, so they cannot disagree, but they can be
// wrong together: a test that iterated the table would pass while a verb quietly vanished
// (CONTRIBUTING, "tests declare their own values"). Deleting the `logs` row from `commands` reds
// this test; a version that walked `commands` at both ends would stay green through it.
func TestEveryCommandIsDocumented(t *testing.T) {
	want := map[string]string{
		"alerts":    groupEveryday,
		"logs":      groupEveryday,
		"doctor":    groupEveryday,
		"report":    groupEveryday,
		"app":       groupEveryday,
		"handover":  groupUnlisted, // needs a second machine: the flock, not yet a product
		"open":      groupEveryday,
		"backup":    groupRepair, // restore from the nightly backup -- the one verb of a data repair
		"config":    groupRepair,
		"storage":   groupRepair, // the data volume grown or shrunk, while the apps run
		"rescue":    groupRepair,
		"update":    groupRepair,
		"stop":      groupRepair, // the node down for a while, and back
		"start":     groupRepair,
		"uninstall": groupRepair,
		"version":   groupRepair,
		"directive": groupUnlisted,
		"run":       groupUnlisted, // the daemon; the units type it
	}
	var listing bytes.Buffer
	usage(&listing)

	got := map[string]string{}
	for _, c := range commands {
		got[c.name] = c.group
	}
	for name, group := range want {
		if got[name] == "" {
			t.Errorf("`briard %s` is gone from the CLI; if that is deliberate, this test says so first", name)
			continue
		}
		if got[name] != group {
			t.Errorf("`briard %s` moved to the %q tier (was %q) — that is a product decision, not a refactor", name, got[name], group)
		}
	}
	for name := range got {
		if want[name] == "" {
			t.Errorf("`briard %s` was added without a line here; a new verb is a decision about the household's surface", name)
		}
	}
	for _, c := range commands {
		if c.synopsis == "" || c.group == "" {
			t.Errorf("command %q has no synopsis or no group, so it cannot appear in the help", c.name)
		}
		// A row of the listing is two spaces, the verb, then its args or the synopsis column.
		listed := regexp.MustCompile(`(?m)^  ` + c.name + ` `).MatchString(listing.String())
		if c.group == groupUnlisted && listed {
			t.Errorf("command %q is unlisted but the help lists it", c.name)
		}
		if c.group != groupUnlisted && !listed {
			t.Errorf("command %q dispatches but the help never names it", c.name)
		}
		// `run` and `uninstall` are the rows main() intercepts before the CLI is reached; everything
		// else must be reachable from Main, or the help is describing a word that does nothing.
		if c.run == nil && c.name != "run" && c.name != "uninstall" {
			t.Errorf("command %q is documented but dispatches nowhere", c.name)
		}
		if c.run == nil {
			continue
		}
		var out, errOut bytes.Buffer
		if code := Main(context.Background(), []string{c.name, "--nonsense-flag"}, &out, &errOut); code == 0 {
			t.Errorf("`briard %s --nonsense-flag` exited 0; the verb is not parsing its own arguments", c.name)
		}
		if strings.Contains(errOut.String(), "unknown command") {
			t.Errorf("`briard %s` is documented but Main does not dispatch it", c.name)
		}
	}
}

// TestHelpForACommandPrintsItsOwnOptions: `help <cmd>` must show the flags the verb actually
// parses, by running the verb's own flag set; this asserts the delegation works, since a
// hand-written option list is the drift it guards against.
func TestHelpForACommandPrintsItsOwnOptions(t *testing.T) {
	var out, errOut bytes.Buffer
	if code := Main(context.Background(), []string{"help", "rescue"}, &out, &errOut); code != 0 {
		t.Fatalf("exit = %d, want 0", code)
	}
	for _, want := range []string{"rescue", "-yes", "-sock"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("`briard help rescue` never mentioned %q:\n%s", want, out.String())
		}
	}
	if code := Main(context.Background(), []string{"help", "frobnicate"}, &out, &errOut); code != 2 {
		t.Errorf("`briard help frobnicate` exit = %d, want 2", code)
	}
}

// TestAppInstallPrintsWhereToReachIt: the CLI relays the agent's address line verbatim and never
// re-derives the URL -- the agent owns the manifest's port and the node's published name, so
// there is exactly one place the address can be wrong. With an agent that sends no address line
// (empty Detail): print the outcome, skip the line, never print a bare "reach it at".
func TestAppInstallPrintsWhereToReachIt(t *testing.T) {
	for _, tc := range []struct {
		name, detail, want, absent string
	}{
		{"with a published name", "reach it at http://briard-picked-hornet.local:8123/",
			"reach it at http://briard-picked-hornet.local:8123/", ""},
		{"no published name", "it answers on port 8123", "it answers on port 8123", "://"},
		{"agent said nothing", "", "installed and healthy", "reach it at"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sock, _ := fakeAgent(t, api.DirectiveOutcome{State: api.OutcomeDone, Detail: tc.detail})
			var out, errOut bytes.Buffer
			if code := Main(context.Background(), []string{"app", "install", "-sock", sock, "home-assistant"}, &out, &errOut); code != 0 {
				t.Fatalf("exit = %d, want 0 (stderr: %q)", code, errOut.String())
			}
			if !strings.Contains(out.String(), tc.want) {
				t.Fatalf("stdout = %q, want it to mention %q", out.String(), tc.want)
			}
			if tc.absent != "" && strings.Contains(out.String(), tc.absent) {
				t.Fatalf("stdout = %q, must NOT contain %q", out.String(), tc.absent)
			}
		})
	}
}

// Several names are one directive, in the order typed -- the agent installs them as one act --
// and each app's own line comes back under the headline.
func TestAppInstallOfSeveralIsOneAct(t *testing.T) {
	sock, seen := fakeAgent(t, api.DirectiveOutcome{State: api.OutcomeDone,
		Detail: "files: reach it at http://briard-files.local/\nhome-assistant: reach it at http://briard-home-assistant.local/"})
	var out, errOut bytes.Buffer
	if code := Main(context.Background(), []string{"app", "install", "-sock", sock, "files", "home-assistant"}, &out, &errOut); code != 0 {
		t.Fatalf("exit = %d, want 0 (stderr: %q)", code, errOut.String())
	}
	ds := seen()
	if len(ds) != 1 || ds[0].Kind != api.DirectiveAppInstall || ds[0].Payload != "files home-assistant" {
		t.Fatalf("submitted %+v, want one install of both, in order", ds)
	}
	for _, want := range []string{"files, home-assistant installed and healthy", "  files: reach it at http://briard-files.local/", "  home-assistant: reach it at"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("stdout = %q, want %q", out.String(), want)
		}
	}
}

func TestAccountLang(t *testing.T) {
	for in, want := range map[string]string{"el_GR.UTF-8": "el", "C.UTF-8": "en", "": "en", "de": "de", "POSIX": "en"} {
		t.Setenv("LANG", in)
		if got := accountLang(); got != want {
			t.Errorf("LANG=%q -> %q, want %q", in, got, want)
		}
	}
	// The person behind sudo, then USER, then Windows' USERNAME; the name is the account's own.
	me, err := user.Current()
	if err != nil {
		t.Skip(err)
	}
	t.Setenv("SUDO_USER", me.Username)
	t.Setenv("USER", "root")
	if accountUser() != me.Username || accountName() != me.Name {
		t.Errorf("under sudo: user %q name %q, want %q %q", accountUser(), accountName(), me.Username, me.Name)
	}
	t.Setenv("SUDO_USER", "")
	t.Setenv("USER", "")
	t.Setenv("USERNAME", "Kostas")
	if accountUser() != "Kostas" {
		t.Errorf("with only USERNAME: user %q", accountUser())
	}
	t.Setenv("USERNAME", "no-such-account-here")
	if accountName() != "" {
		t.Errorf("an account the system does not know has the name %q", accountName())
	}
}

// `briard update -vm` is the vm chain's human trigger: it submits the local
// update-vm directive with the target, and reports the upgrade's outcome -- a refusal
// (rolled back, node serving) distinguished from a breakage.
func TestUpdateGuestSubmitsTheTarget(t *testing.T) {
	sock, seen := fakeAgent(t, api.DirectiveOutcome{State: api.OutcomeDone, Detail: "now running vm.20260910.n"})
	var out, errOut bytes.Buffer
	if code := Main(context.Background(), []string{"update", "-vm", "-sock", sock, "-to", "stable"}, &out, &errOut); code != 0 {
		t.Fatalf("exit = %d (stderr %q), want 0", code, errOut.String())
	}
	ds := seen()
	if len(ds) != 1 || ds[0].Kind != install.DirectiveUpdateVM || ds[0].Payload != "stable" {
		t.Fatalf("agent saw %+v, want one update-vm for stable", ds)
	}
	if !strings.Contains(out.String(), "now running vm.20260910.n") {
		t.Errorf("stdout = %q", out.String())
	}
	for _, c := range []struct{ state, detail, want string }{
		{api.OutcomeRolledBack, "reboot needs a handover", "unchanged and serving"},
		{api.OutcomeFailed, "older than the vm release requires", "briard update -vm:"},
	} {
		sock, _ := fakeAgent(t, api.DirectiveOutcome{State: c.state, Detail: c.detail})
		var out, errOut bytes.Buffer
		if code := Main(context.Background(), []string{"update", "-vm", "-sock", sock}, &out, &errOut); code != 1 {
			t.Errorf("%s exited %d, want 1", c.state, code)
		}
		if !strings.Contains(errOut.String(), c.want) || !strings.Contains(errOut.String(), c.detail) {
			t.Errorf("%s stderr = %q, want %q and the detail", c.state, errOut.String(), c.want)
		}
	}
	// There is no `os upgrade` verb: the primitive is `directive upgrade-system`.
	var out2, errOut2 bytes.Buffer
	if code := Main(context.Background(), []string{"os", "upgrade", "/nix/store/x"}, &out2, &errOut2); code == 0 {
		t.Error("`briard os upgrade` still exists")
	}
}

// The default is `stable`, and the old verbs are gone -- both asserted here, not read off the flag
// declaration. The default is the only thing between an admin typing three words and a release
// nothing has promoted; `latest` exists to be proven by a canary that names it on purpose. The
// alpha ships no aliases (it is reinstall-only), so the positional words `host`, `guest`, `self`,
// `vm` must fail loudly rather than quietly keep working: a rename nobody can observe did not
// happen. The chain is the flag, and a positional word is refused whatever it spells.
func TestUpdateDefaultsToStableAndTheOldVerbsAreGone(t *testing.T) {
	sock, seen := fakeAgent(t, api.DirectiveOutcome{State: api.OutcomeDone, Detail: "already running vm.20260910.n"})
	var out, errOut bytes.Buffer
	if code := Main(context.Background(), []string{"update", "-vm", "-sock", sock}, &out, &errOut); code != 0 {
		t.Fatalf("exit = %d (stderr %q), want 0", code, errOut.String())
	}
	if ds := seen(); len(ds) != 1 || ds[0].Payload != install.TargetStable {
		t.Fatalf("agent saw %+v, want one update-vm for %q", ds, install.TargetStable)
	}
	for _, verb := range []string{"host", "guest", "self", "vm"} {
		var out, errOut bytes.Buffer
		if code := Main(context.Background(), []string{"update", verb, "-sock", sock}, &out, &errOut); code != 2 {
			t.Errorf("`briard update %s` exited %d, want 2 -- the retired verb still works", verb, code)
		}
		if !strings.Contains(errOut.String(), "unexpected argument") {
			t.Errorf("`briard update %s` stderr = %q, want it to refuse the positional word", verb, errOut.String())
		}
	}
}

// TestAppUndoNamesThePointExactly: `undo` takes the point as history printed it, never an index
// into that listing. An index is stale the moment anything takes a member, and members are taken
// on every app start, so "undo 3" would act on a different point than the one the operator read:
// what the CLI sends must be what the operator saw.
func TestAppUndoNamesThePointExactly(t *testing.T) {
	const point = "/var/lib/briard/data/.snapshots/home-assistant-upgrade-20260920T101500Z"
	sock, sent := fakeAgent(t, api.DirectiveOutcome{State: api.OutcomeDone, Detail: `restored "x", data only`})
	var out, errb bytes.Buffer
	if code := runApp(context.Background(), []string{"undo", "-sock", sock, point}, &out, &errb); code != 0 {
		t.Fatalf("exit = %d, want 0 (stderr: %s)", code, errb.String())
	}
	ds := sent()
	if len(ds) != 1 {
		t.Fatalf("sent %d directives, want 1: %+v", len(ds), ds)
	}
	if ds[0].Kind != api.DirectiveAppRestore {
		t.Errorf("kind = %q, want %q", ds[0].Kind, api.DirectiveAppRestore)
	}
	if ds[0].Payload != point {
		t.Errorf("payload = %q, want the point verbatim %q", ds[0].Payload, point)
	}
}

// TestAppHistoryRendersTheMachinesAnswer: the listing is the machine's, and the CLI renders it --
// it does not re-derive titles or times, so there is one place either can be wrong.
func TestAppHistoryRendersTheMachinesAnswer(t *testing.T) {
	entries := []quadlet.SnapshotEntry{{
		Member: "/var/lib/briard/data/.snapshots/home-assistant-app-update-before-20260920T101500Z",
		Meta: quadlet.SnapshotMeta{
			App: "home-assistant", Trigger: quadlet.TriggerAppUpdateBefore,
			TakenAt: time.Date(2026, 9, 20, 10, 15, 0, 0, time.UTC),
			Event:   &quadlet.Event{At: time.Date(2026, 9, 20, 10, 15, 0, 0, time.UTC), Reasons: []quadlet.Reason{{Kind: quadlet.ReasonAppUpdate, What: "Updated to 2026.7.1"}}},
		},
	}}
	body, _ := json.Marshal(entries)
	sock, _ := fakeAgent(t, api.DirectiveOutcome{State: api.OutcomeDone, Detail: string(body)})
	var out, errb bytes.Buffer
	if code := runApp(context.Background(), []string{"history", "-sock", sock, "home-assistant"}, &out, &errb); code != 0 {
		t.Fatalf("exit = %d, want 0 (stderr: %s)", code, errb.String())
	}
	got := out.String()
	if !strings.Contains(got, "Updated to 2026.7.1") {
		t.Errorf("the event the machine recorded is not shown:\n%s", got)
	}
	if !strings.Contains(got, entries[0].Member) {
		t.Errorf("the point is not printed, so it cannot be copied into undo:\n%s", got)
	}
}

// TestAppHistoryTellsTheTwoKindsOfPointApart: a point taken while the app was running is
// one the app has to recover from on the way back up, and the household chooses before that
// happens. A clean point says nothing extra — a note on every line is a note nobody reads.
func TestAppHistoryTellsTheTwoKindsOfPointApart(t *testing.T) {
	at := time.Date(2026, 9, 20, 10, 15, 0, 0, time.UTC)
	entries := []quadlet.SnapshotEntry{
		{Member: "/var/lib/briard/data/.snapshots/home-assistant-app-update-before-20260920T101500Z",
			Meta: quadlet.SnapshotMeta{TakenAt: at, Consistency: quadlet.Quiesced, Event: &quadlet.Event{At: at, Reasons: []quadlet.Reason{{Kind: quadlet.ReasonChanged, What: "clean point"}}}}},
		{Member: "/var/lib/briard/data/.snapshots/home-assistant-start-20260921T101500Z",
			Meta: quadlet.SnapshotMeta{TakenAt: at, Consistency: quadlet.Crash, Event: &quadlet.Event{At: at, Reasons: []quadlet.Reason{{Kind: quadlet.ReasonChanged, What: "nightly point"}}}}},
		{Member: "/var/lib/briard/data/.snapshots/home-assistant-start-20260922T101500Z",
			Meta: quadlet.SnapshotMeta{TakenAt: at, Event: &quadlet.Event{At: at, Reasons: []quadlet.Reason{{Kind: quadlet.ReasonChanged, What: "older briard's point"}}}}},
	}
	body, _ := json.Marshal(entries)
	sock, _ := fakeAgent(t, api.DirectiveOutcome{State: api.OutcomeDone, Detail: string(body)})
	var out, errb bytes.Buffer
	if code := runApp(context.Background(), []string{"history", "-sock", sock, "home-assistant"}, &out, &errb); code != 0 {
		t.Fatalf("exit = %d, want 0 (stderr: %s)", code, errb.String())
	}
	for _, line := range strings.Split(out.String(), "\n") {
		marked := strings.Contains(line, "(taken") || strings.Contains(line, "unverified")
		switch {
		case strings.Contains(line, "clean point") && marked:
			t.Errorf("a quiesced point carries a note it does not need:\n%s", line)
		case strings.Contains(line, "nightly point") && !strings.Contains(line, "while the app was running"):
			t.Errorf("a crash-consistent point reads like a clean one:\n%s", line)
		case strings.Contains(line, "older briard's point") && !strings.Contains(line, "unverified"):
			t.Errorf("a point with no recorded class reads like a clean one:\n%s", line)
		}
	}
}

// TestAppHistoryOnAnAppWithNoPoints: an app installed a minute ago has no history yet, and
// that is an answer rather than an error -- the difference an operator acts on.
func TestAppHistoryOnAnAppWithNoPoints(t *testing.T) {
	sock, _ := fakeAgent(t, api.DirectiveOutcome{State: api.OutcomeDone, Detail: "[]"})
	var out, errb bytes.Buffer
	if code := runApp(context.Background(), []string{"history", "-sock", sock, "home-assistant"}, &out, &errb); code != 0 {
		t.Fatalf("exit = %d, want 0 -- no history is not a failure (stderr: %s)", code, errb.String())
	}
	if !strings.Contains(out.String(), "no history yet") {
		t.Errorf("output does not say the app has no history yet:\n%s", out.String())
	}
}

// TestAppHistoryShowsEventsNotSamples: a sample that anchors nothing is not a row. The
// history is what happened, and the ring's plain samples are how it is kept, not what it says.
func TestAppHistoryShowsEventsNotSamples(t *testing.T) {
	at := time.Date(2026, 9, 20, 10, 15, 0, 0, time.UTC)
	entries := []quadlet.SnapshotEntry{
		{Member: "/var/lib/briard/data/.snapshots/home-assistant-start-20260920T101500Z",
			Meta: quadlet.SnapshotMeta{TakenAt: at, Consistency: quadlet.Quiesced,
				Event: &quadlet.Event{At: at.Add(time.Hour), Reasons: []quadlet.Reason{{Kind: quadlet.ReasonChanged, What: "Changed automations"}}}}},
		{Member: "/var/lib/briard/data/.snapshots/home-assistant-start-20260920T111500Z",
			Meta: quadlet.SnapshotMeta{TakenAt: at.Add(time.Hour), Consistency: quadlet.Quiesced}},
	}
	body, _ := json.Marshal(entries)
	sock, _ := fakeAgent(t, api.DirectiveOutcome{State: api.OutcomeDone, Detail: string(body)})
	var out, errb bytes.Buffer
	if code := runApp(context.Background(), []string{"history", "-sock", sock, "home-assistant"}, &out, &errb); code != 0 {
		t.Fatalf("exit = %d (stderr: %s)", code, errb.String())
	}
	got := out.String()
	if !strings.Contains(got, "Changed automations") {
		t.Errorf("the event is missing:\n%s", got)
	}
	if strings.Contains(got, entries[1].Member) {
		t.Errorf("the baseline sample is listed as a row:\n%s", got)
	}
}

// TestAppHistoryMarksAnAppThatDidNotStart: the page's red caption is a `!` line here, and its
// banner a line naming the last healthy state, while the app is unhealthy.
func TestAppHistoryMarksAnAppThatDidNotStart(t *testing.T) {
	at := time.Date(2026, 9, 20, 10, 15, 0, 0, time.UTC)
	point := "/var/lib/briard/data/.snapshots/home-assistant-app-update-before-20260920T101500Z"
	entries := []quadlet.SnapshotEntry{
		{Member: point, Meta: quadlet.SnapshotMeta{App: "home-assistant", TakenAt: at, Consistency: quadlet.Quiesced,
			Event: &quadlet.Event{At: at, Reasons: []quadlet.Reason{{Kind: quadlet.ReasonUnhealthy}}}}},
		{Member: "/var/lib/briard/data/.snapshots/home-assistant-start-20260920T101600Z",
			Meta: quadlet.SnapshotMeta{TakenAt: at.Add(time.Minute), Health: apps.Unhealthy}},
	}
	body, _ := json.Marshal(entries)
	sock, _ := fakeAgent(t, api.DirectiveOutcome{State: api.OutcomeDone, Detail: string(body)})
	var out, errb bytes.Buffer
	if code := runApp(context.Background(), []string{"history", "-sock", sock, "home-assistant"}, &out, &errb); code != 0 {
		t.Fatalf("exit = %d (stderr: %s)", code, errb.String())
	}
	if !strings.Contains(out.String(), "  ! home-assistant failed to start cleanly after this change.\n") || !strings.Contains(out.String(), "is not working; its last healthy state is "+point) {
		t.Errorf("the listing does not mark the app that did not start:\n%s", out.String())
	}
}

// `briard storage resize` hands the node the amount as typed, sign and all, and says whether it
// was confirmed. The amount is not a flag: -yes may stand on either side of it, and an amount
// with a minus reaches the node rather than the flag parser, so the node is what answers it.
func TestStorageResizeSubmitsTheAmountAndTheConfirmation(t *testing.T) {
	for _, c := range []struct {
		args    []string
		amount  string
		confirm bool
		exit    int
	}{
		{[]string{"storage", "resize", "+16G", "-yes"}, "+16G", true, 0},
		{[]string{"storage", "resize", "-yes", "+16G"}, "+16G", true, 0},
		{[]string{"storage", "resize", "-4G", "-yes"}, "-4G", true, 0},
		// Unconfirmed, the node is still asked: it answers with what it would do, from the sizes
		// only it can read, and the exit says nothing was done.
		{[]string{"storage", "resize", "+16G"}, "+16G", false, 2},
	} {
		sock, seen := fakeAgent(t, api.DirectiveOutcome{State: api.OutcomeDone, Detail: "what the node said"})
		var out, errOut bytes.Buffer
		code := Main(context.Background(), append(c.args, "-sock", sock), &out, &errOut)
		if code != c.exit {
			t.Errorf("%v: exit = %d (stderr %q), want %d", c.args, code, errOut.String(), c.exit)
		}
		ds := seen()
		if len(ds) != 1 || ds[0].Kind != api.DirectiveStorageResize {
			t.Fatalf("%v: agent saw %+v, want one storage-resize", c.args, ds)
		}
		var s api.StorageResize
		if err := json.Unmarshal([]byte(ds[0].Payload), &s); err != nil || s.Amount != c.amount || s.Confirm != c.confirm {
			t.Errorf("%v: payload %q (%v), want amount %q confirm %v", c.args, ds[0].Payload, err, c.amount, c.confirm)
		}
		if !strings.Contains(out.String()+errOut.String(), "what the node said") {
			t.Errorf("%v: the node's answer was not printed:\n%s%s", c.args, out.String(), errOut.String())
		}
		if !c.confirm && !strings.Contains(errOut.String(), "-yes") {
			t.Errorf("%v: an unconfirmed resize did not say how to confirm it:\n%s", c.args, errOut.String())
		}
	}
}

// The cancel is its own directive, with nothing to confirm and nothing to name.
func TestStorageResizeCancelSubmitsTheCancel(t *testing.T) {
	sock, seen := fakeAgent(t, api.DirectiveOutcome{State: api.OutcomeDone, Detail: "cancelled"})
	var out, errOut bytes.Buffer
	if code := Main(context.Background(), []string{"storage", "resize", "cancel", "-sock", sock}, &out, &errOut); code != 0 {
		t.Fatalf("exit = %d (stderr %q), want 0", code, errOut.String())
	}
	ds := seen()
	if len(ds) != 1 || ds[0].Kind != api.DirectiveStorageResizeCancel || ds[0].Payload != "" {
		t.Fatalf("agent saw %+v, want exactly one storage-resize-cancel with no payload", ds)
	}
}

// What is not a resize reaches no node, and a node's refusal is the exit and the words.
func TestStorageResizeUsageAndRefusal(t *testing.T) {
	for _, args := range [][]string{
		{"storage"},
		{"storage", "resize"},
		{"storage", "grow", "+1G"},
		{"storage", "resize", "16G", "-yes"},           // no sign: not an amount
		{"storage", "resize", "+1G", "+2G", "-yes"},    // two amounts
		{"storage", "resize", "+1G", "cancel"},         // an amount and a cancel
		{"storage", "resize", "+1G", "-yes", "-force"}, // a flag there is not
	} {
		sock, seen := fakeAgent(t, api.DirectiveOutcome{State: api.OutcomeDone})
		var out, errOut bytes.Buffer
		if code := Main(context.Background(), append(args, "-sock", sock), &out, &errOut); code != 2 {
			t.Errorf("%v: exit = %d, want 2", args, code)
		}
		if ds := seen(); len(ds) != 0 {
			t.Errorf("%v: agent saw %+v", args, ds)
		}
	}
	sock, _ := fakeAgent(t, api.DirectiveOutcome{State: api.OutcomeFailed, Detail: "not enough free space"})
	var out, errOut bytes.Buffer
	if code := Main(context.Background(), []string{"storage", "resize", "+1G", "-yes", "-sock", sock}, &out, &errOut); code != 1 {
		t.Errorf("a refused resize: exit = %d, want 1", code)
	}
	if !strings.Contains(errOut.String(), "not enough free space") {
		t.Errorf("the node's reason was not surfaced; got %q", errOut.String())
	}
}
