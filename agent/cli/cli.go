// Package cli is `briard` — the operator front.
//
// It is a mode of the agent binary, not a second one. The binary is a multitool anyway (the
// daemon, install/uninstall, internal flags such as --report-card and --fetch-install), and
// self-update is a single-binary story: a second binary would need its own signing, staging and
// update path plus a version-lockstep story with the agent, and a CLI speaking api.Directive to a
// differently-versioned agent is a bug class that one binary makes structurally impossible.
//
// Named `briard` rather than `briardctl`: the install puts nothing under its prefix on $PATH, so
// the operator-facing name is a symlink (/usr/local/bin/briard) independent of the on-disk name.
// The -ctl precedents (systemctl/kubectl/machinectl) front system daemons; the product-CLI
// convention is the bare name — docker, podman, nix, gh, and most closely tailscaled/tailscale,
// our exact shape: a daemon plus a CLI, for a managed service with an agent on user hardware.
//
// Most verbs here are injectors: they submit an api.Directive to the running agent over its admin
// socket and print the terminal outcome, and the agent does the work through the same path the
// cloud's directives take. The exceptions are deliberate, not gaps: `alerts`, `logs`, `report`,
// `version`, the machine's half of `doctor`, bare `update`, `start`, and `stop` with the agent not answering
// act on or read the node directly, touching no socket, because the situation they exist for is
// the agent being down — an injector would answer "cannot reach the agent" precisely when the
// operator most needs an answer. See logs.go.
package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"time"

	"briard.io/agent/host"
	"briard.io/agent/quadlet"
	"briard.io/shared/api"
	"briard.io/shared/dashboard"
)

// A command is one row of the CLI's single source of truth: `commands` is both the dispatch table
// and the help text, because a help listing and a dispatch table kept as two hand-maintained
// lists drift apart with no test able to notice. TestEveryCommandIsDocumented checks this table
// against its own independently declared list of verbs (so adding or removing one fails it until
// the test says so too), and checks that every listed row appears in the help and dispatches.
type command struct {
	name     string // the word the user types
	args     string // argument synopsis, shown after the name
	synopsis string // the one line in `briard help`
	group    string // which heading it appears under
	detail   string // extra prose for `briard help <name>`; may be empty
	// run dispatches the verb. nil means the binary's main() intercepts it before the CLI is
	// reached — true only of `run`, whose daemon modes cannot live in this package.
	run func(ctx context.Context, args []string, stdout, stderr io.Writer) int
	// probe is the argument list that makes this verb print its own flag defaults. `help <name>`
	// uses it so the option list can never drift from the flags the verb actually parses.
	probe []string
}

const (
	groupEveryday = "Everyday"
	groupRepair   = "Repair and maintenance"
	// groupUnlisted is a verb the listing leaves out: it works, and `briard help <name>` explains it
	// to whoever was told its name, but nobody running Briard for themselves types it -- the daemon,
	// the raw directive, and the hand-over that needs a second machine.
	groupUnlisted = "unlisted"
)

// The order here is the order in the help. Everyday first, because the first screen should answer
// "what do I do" rather than show the reader everything we can do.
var commands = []command{
	{
		name: "alerts", group: groupEveryday,
		synopsis: "what is wrong right now, and what this machine has warned about",
		detail: "Reads this machine's own alert record directly, so it answers even when the agent is\n" +
			"down: what is open now first, then the history. A free install talks to no server of\n" +
			"ours, so nothing is pushed to you — this is how you ask. Run it when something looks off.",
		run: runAlerts, probe: []string{"-h"},
	},
	{
		name: "logs", group: groupEveryday,
		synopsis: "what this machine has logged (-follow to stream)",
		detail: "Reads both surfaces together: the agent's own log and the serial console of the\n" +
			"system briard runs your apps in, which is the only view into its boot and kernel. A bug\n" +
			"report wants both.",
		run: runLogs, probe: []string{"-h"},
	},
	{
		name: "doctor", group: groupEveryday,
		synopsis: "check this machine now, and say what is wrong",
		detail: "Where `alerts` and `logs` say what happened, this says what IS: the network, the data\n" +
			"disk, the system your apps run in, whether this machine serves your home, its address,\n" +
			"name, space, certificate and clock. Paste its output into an email when asking for help.\n" +
			"It exits 1 when something failed. The machine's own checks work with the agent down;\n" +
			"the agent's are waited on for 30 seconds.",
		run: runDoctor, probe: []string{"-h"},
	},
	{
		name: "report", args: "[show [<id>] | send [<id>] | create]", group: groupEveryday,
		synopsis: "read the report of something that failed, and send it to us if you choose",
		detail: "When an install or an update fails, or the VM your apps run in stops answering, this\n" +
			"machine writes a report of it: what failed, and what it logged. Your account's name, this\n" +
			"machine's and your home's are taken out. The last ten are kept, for 14 days, here.\n" +
			"None is ever sent by itself.\n\n" +
			"With no arguments: the reports there are. show prints one, the newest unless you name one.\n" +
			"send prints it and asks before it is sent. create makes one of the machine as it is now,\n" +
			"for when it does not work and nothing says it failed. Works with the agent down.",
		run: runReport, probe: []string{"-h"},
	},
	{
		name: "app", args: "install|uninstall|history|undo", group: groupEveryday,
		synopsis: "install, update or uninstall an app, look at its history, or undo changes",
		detail: "install <name> -- the name is an entry in the signed catalog. It downloads the image,\n" +
			"puts its data on the replicated volume, and starts it behind a health gate that reverts the\n" +
			"machine if it does not come up. It blocks until the machine reaches a terminal state.\n" +
			"Run on an installed app, it updates it to the catalog's version the same way, and the update\n" +
			"is a row in its history. Apps never update by themselves; `briard doctor` lists the updates\n" +
			"on offer. Run on an app uninstalled less than 30 days ago, it brings it back as it was then,\n" +
			"at the version it ran; a newer one in the catalog is then an update on offer.\n\n" +
			"uninstall [-now] <name> -- stop the app and remove it. Its data is kept for 30 days, and the\n" +
			"nightly backup keeps copying it meanwhile; everything else of it goes at once (its history,\n" +
			"its cache, its own backups). With -now nothing is kept; run on an app already uninstalled,\n" +
			"-now deletes the data kept.\n\n" +
			"history <name> -- what happened to this app, oldest first: updates, undos, the changes\n" +
			"Briard noticed, and quiet days. Under each row is the point that undoes it.\n\n" +
			"undo <point> -- undo that row and everything after it, naming the point exactly as history\n" +
			"printed it. The app is stopped for it and started again afterwards. The undo is itself a row\n" +
			"in the history, so it can be undone too. If the point needs an image this machine no longer\n" +
			"has and cannot fetch, nothing is changed and it says so.",
		run: runApp, probe: []string{"install", "-h"},
	},
	{
		name: "handover", group: groupUnlisted,
		synopsis: "hand this machine's work to the other machine (a planned failover)",
		detail: "For when you are about to take this machine away: the other machine picks the work up,\n" +
			"rather than your home discovering the loss on its own.",
		run: runHandover, probe: []string{"-h"},
	},
	{
		name: "open", group: groupEveryday,
		synopsis: "print a one-time link that opens this home's Briard dashboard, trusted",
		detail: "The link is the Briard dashboard's only door: the browser that opens it becomes a trusted\n" +
			"device, and the code in it works once, for ten minutes. Run it again for a fresh link --\n" +
			"that is also how a browser that lost its session gets back in. Home Assistant's first\n" +
			"user is named after the account this runs under (-name, -user, -lang override).",
		run: runDashboard, probe: []string{"-h"},
	},
	{
		name: "backup", args: "[restore [-at <backup>] <app>]", group: groupRepair,
		synopsis: "back up now, or put an app back from a backup",
		detail: "With no arguments: back up now -- the newest history point of every app into the backup\n" +
			"folder, as the 02:00 run does -- and wait for it to finish (a first one copies everything).\n" +
			"It does not replace that night's run.\n\n" +
			"restore <app> -- put that app's data back to the newest backup in the backup folder, or to\n" +
			"the one -at names (a snapshot id as the Backup page lists them, or as `restic snapshots`\n" +
			"prints them; backups from an earlier install of this folder work too).\n" +
			"An app this machine does not have is installed at that backup's version. The backup is\n" +
			"read into the app's history first, then restored like any point of it: the app stops,\n" +
			"starts again afterwards, and the restore is a row in its history that `briard app undo`\n" +
			"can undo. If the backup needs an image this machine no longer has and cannot fetch,\n" +
			"nothing is changed and it says so.",
		run: runBackup, probe: []string{"-h"},
	},
	{
		name: "config", args: "set vip <address>[/prefix]|dhcp", group: groupRepair,
		synopsis: "change a setting of this machine's briard, and apply it",
		detail: "One setting today: vip, the address your home reaches Briard at. Give a free address on\n" +
			"this machine's network, outside your router's DHCP range (the prefix defaults to the\n" +
			"network's), or `dhcp` to let the router assign one. It is checked the way the installer\n" +
			"checks it, recorded where the installer recorded it, and applied by restarting the VM\n" +
			"your apps run in -- they are away for about a minute. A machine paired with another\n" +
			"refuses: the address belongs to both.",
		run: runConfig, probe: []string{"-h"},
	},
	{
		name: "storage", args: "resize +<n>G -yes | resize -<n>G -yes | resize cancel | move <folder> -yes | move cancel", group: groupRepair,
		synopsis: "give your apps' data more of this machine's disk, take some back, or move it to another drive",
		detail: "resize +<n>G -- grow the data volume, the one disk every app keeps its data on, by that\n" +
			"many GiB, while the apps run. The room comes off this machine's own disk and is taken at\n" +
			"once, so there must be that much free beside the 2 GB the machine keeps for itself.\n" +
			"Without -yes it only says what it would do. Where the disk has to be written to be\n" +
			"reserved (Windows) a large grow takes minutes, and nothing else that changes the machine\n" +
			"runs beside it; it carries on by itself after a restart.\n\n" +
			"resize -<n>G -- shrink the data volume by that many GiB, while the apps run, and give the\n" +
			"room back to this machine. What is stored in the part that goes is moved first, which\n" +
			"takes as long as there is to move, and nothing else that changes the machine runs beside\n" +
			"it. Twice what goes must be free in the volume, and it is not shrunk under 1 GiB. Without\n" +
			"-yes it only says what it would do; it carries on by itself after a restart.\n\n" +
			"resize cancel -- end a grow while its disk is still being reserved, or a shrink while what\n" +
			"is stored is still being moved: the volume stays the size it had. Past that a resize is\n" +
			"seconds from done and is not cancelled.\n\n" +
			"A machine paired with another refuses a resize: their volume is one size on both.\n\n" +
			"move <folder> -- move briard's disks to that folder, on another drive of this machine,\n" +
			"while the apps run: each is copied, then switched to in a pause of a moment, and the old\n" +
			"file deleted. A folder holding files of its own gets a Briard folder inside it. A network\n" +
			"share is refused. Without -yes it only says what it would do. A restart ends a move;\n" +
			"running it again moves what is left.\n\n" +
			"move cancel -- end a move while its copy runs: the disk stays where it is.",
		run: runStorage, probe: []string{"resize", "-h"},
	},
	{
		name: "version", group: groupRepair,
		synopsis: "which briard this is, and which VM it runs your apps in",
		detail: "Works with the agent down. `briard doctor` prints the same two lines at the top of its\n" +
			"report, so a pasted diagnosis already says which version it is about.",
		run: runVersion, probe: []string{"-h"},
	},
	{
		name: "rescue", group: groupRepair,
		synopsis: "rebuild briard on this machine from its image (-yes to confirm)",
		detail: "Destructive to briard's own system disk, never to the replicated data volume. It asks for\n" +
			"-yes because there is no undo for the rebuild itself.",
		run: runRescue, probe: []string{"-h"},
	},
	{
		name: "update", args: "[-vm | -catalog]", group: groupRepair,
		synopsis: "update briard's own software, or with -vm the VM it runs apps in, from the release channel now",
		detail: "Both resolve `stable` (-to takes latest, dev or an exact id). Bare, it updates every briard\n" +
			"binary this machine runs, inside the VM as well as out: it starts the same update unit the\n" +
			"nightly timer and the cloud use and prints how it ended: already at the target, updated\n" +
			"(the agent is stopped once it finishes what it is doing, swapped, started and kept only if it\n" +
			"starts), or refused and why; it works even when the agent is down. Then, on a machine that\n" +
			"updates its own OS (no peers, no orchestrator), it takes the VM image that release pairs\n" +
			"with, and says so on the same line. -vm moves only the VM: it asks the agent to move the OS\n" +
			"to the release's closure, health-gated, and reports the outcome. -catalog moves nothing: it\n" +
			"reads the catalog's list of apps now rather than at its daily read, and says what it lists.",
		run: runUpdate, probe: []string{"-h"},
	},
	{
		name: "stop", group: groupRepair,
		synopsis: "bring briard and its VM down until `briard start` or the next boot",
		detail: "For while you do something to this machine that briard should not be running for. What\n" +
			"briard is doing is aborted and named, the VM your apps run in powers off cleanly, and the\n" +
			"agent stops. While it is down nothing alerts -- the alerts come from the agent -- and the\n" +
			"nightly update waits for `briard start`. Restarting the machine brings briard back too.\n" +
			"With the agent not answering, it stops briard's systemd or Windows service and its VM itself.",
		run: runStop, probe: []string{"-h"},
	},
	{
		name: "start", group: groupRepair,
		synopsis: "bring briard back after `briard stop`",
		detail: "Starts the agent, which starts the VM your apps run in. It returns once the agent has\n" +
			"started; `briard doctor` says when your apps serve again.",
		run: runStart, probe: []string{"-h"},
	},
	{
		name: "uninstall", args: "-yes [-delete-data]", group: groupRepair,
		synopsis: "remove briard from this machine, keeping your data unless told otherwise",
		detail: "Stops briard as `briard stop` does -- what it is doing aborted, the VM your apps run in\n" +
			"powered off cleanly -- and removes its systemd or Windows services, network\n" +
			"devices, /opt/briard (C:\\ProgramData\\briard on Windows) and this command. /var/lib/briard\n" +
			"(state under that folder on Windows) -- the data volume and this machine's identity -- is\n" +
			"KEPT, with the config.env that says where its disks are, so installing again picks up\n" +
			"where it left off.\n\n" +
			"-delete-data deletes it as well, which cannot be undone. Without -yes it only says what it\n" +
			"would do. Needs root; on Windows it asks for an administrator's rights through UAC, and\n" +
			"a restart finishes it.",
		// run: nil -- main() intercepts this word like `run`: it undoes what the host agent built,
		// from the host agent's own config, which this package does not link.
	},
	{
		name: "directive", args: "<kind> [payload]", group: groupUnlisted,
		synopsis: "submit a directive to the local agent",
		detail: "The primitive every other verb is sugar over. Useful when a support answer names\n" +
			"a directive kind that has no verb of its own.",
		run: runDirective, probe: []string{"-h"},
	},
	{
		name: "run", group: groupUnlisted,
		synopsis: "run the agent itself — systemd does this for you",
		detail: "The daemon: the host agent. (The in-VM agent is its own binary, briard-guest-agent,\n" +
			"started by units inside the VM image.) You should not need to type it: the installer\n" +
			"writes the unit that does.",
		// run: nil — main() intercepts this word before the CLI sees it (the daemon modes cannot
		// live in this package). It is in the table so it is documented; the test knows.
	},
}

// Main runs one CLI invocation and returns the process exit code: 0 when the directive reached a
// clean terminal state, 1 when the node refused or reverted it, 2 for a usage error.
//
// The refused/reverted case exits non-zero on purpose: `briard` is the seam a script (and later
// the UI) drives, so an op that rolled back must be distinguishable from one that worked without
// parsing prose — an admin tool that always exits 0 is one nobody can automate against. No
// arguments prints the help and succeeds, the ordinary CLI contract; the daemon is `run`, which
// the units name and main() intercepts.
func Main(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		usage(stdout)
		return 0
	}
	switch args[0] {
	case "help", "-h", "--help":
		return runHelp(ctx, args[1:], stdout, stderr)
	case "debug":
		// Undocumented, and intercepted here rather than added to `commands`, the help's single
		// source of truth: every row there needs a synopsis and is explained by `briard help
		// <name>`, even an unlisted one, and debug is meant to have no help at all
		// (TestDebugVerbIsUndocumented). `help` is intercepted too, since it reads the table
		// rather than being a row of it. See debug.go for what it opens and why hiding it is a
		// policy rather than a boundary.
		return runDebug(ctx, args[1:], stdout, stderr)
	}
	for _, c := range commands {
		if c.name != args[0] || c.run == nil {
			continue
		}
		return c.run(ctx, args[1:], stdout, stderr)
	}
	fmt.Fprintf(stderr, "briard: unknown command %q\n\n", args[0])
	usage(stderr)
	return 2
}

// runHelp is `briard help [command]`. With no argument it is the whole listing; with one it is
// that command's own prose followed by the command's own flag defaults — printed by the command,
// not restated here, so the two cannot disagree.
func runHelp(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		usage(stdout)
		return 0
	}
	for _, c := range commands {
		if c.name != args[0] {
			continue
		}
		fmt.Fprintf(stdout, "briard %s\n\n%s\n", strings.TrimSpace(c.name+" "+c.args), c.synopsis)
		if c.detail != "" {
			fmt.Fprintf(stdout, "\n%s\n", c.detail)
		}
		if c.run != nil {
			// The verb prints its own options. It returns 2 (flag.ErrHelp is a usage error to the
			// verb), which is right for `briard rescue -h` and wrong for `briard help rescue` —
			// so the exit code is ours, and both writers are stdout because this output was asked
			// for rather than complained about.
			fmt.Fprintln(stdout, "\nOptions:")
			c.run(ctx, c.probe, stdout, stdout)
		}
		return 0
	}
	fmt.Fprintf(stderr, "briard help: unknown command %q\n\n", args[0])
	usage(stderr)
	return 2
}

func usage(w io.Writer) {
	fmt.Fprint(w, "briard — administer the machine this command runs on.\n\nUsage: briard <command> [options]\n")
	for _, g := range []string{groupEveryday, groupRepair} {
		fmt.Fprintf(w, "\n%s\n", g)
		for _, c := range commands {
			if c.group == g {
				fmt.Fprintf(w, "  %-28s %s\n", strings.TrimSpace(c.name+" "+c.args), c.synopsis)
			}
		}
	}
	fmt.Fprint(w, `
  help [command]               this message, or one command's options

`+"`alerts`"+` reads this machine's alert record, `+"`logs`"+` its logs, `+"`version`"+` its records, and `+"`update`"+` starts
briard's updater; all four work even when the agent is down, and so do `+"`start`"+`, `+"`stop`"+` and the
machine's own half of `+"`doctor`"+`. The rest talk to the running briard-agent over its admin socket
(`+defaultSock+`, override with -sock or $ADMIN_SOCK). On Linux all of them need root.

This machine does not notify anyone on its own unless it was configured to: `+"`briard alerts`"+`
is how you ask it what is wrong. Run it when something looks off, or on a schedule.

`)
}

// runDirective is `briard directive <kind> [payload]`: submit one directive and report what it
// did. It is the primitive every other injector is sugar over, and it exercises the whole door
// with kinds that need no verb of their own (noop, log).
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

// runApp is sugar over `directive` rather than a separate mechanism — the shape every verb copies.
// `briard app install ha` is exactly `briard directive app-install ha`, so there is one path
// through the agent and the CLI adds only a name a human would guess. It blocks until the node
// reaches a terminal state, because an install is a maintenance operation on a live promoted
// resource: returning early would leave an operator guessing whether the thing they just did is
// still happening.
func runApp(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) >= 1 && (args[0] == "history" || args[0] == "undo") {
		return runAppHistory(ctx, args, stdout, stderr)
	}
	if len(args) >= 1 && args[0] == "uninstall" {
		return runAppUninstall(ctx, args[1:], stdout, stderr)
	}
	if len(args) < 1 || args[0] != "install" {
		fmt.Fprint(stderr, "briard app: want `install <name>`, `uninstall <name>`, `history <name>` or `undo <point>`\n")
		return 2
	}
	fs := flag.NewFlagSet("briard app install", flag.ContinueOnError)
	fs.SetOutput(stderr)
	sock := fs.String("sock", sockDefault(), "the agent's admin socket")
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	if fs.NArg() < 1 {
		fmt.Fprint(stderr, "briard app install: want one or more app names\n")
		return 2
	}
	if fs.NArg() > 1 {
		return installSeveral(ctx, *sock, fs.Args(), stdout, stderr)
	}
	name := fs.Arg(0)
	// An installed app the catalog offers an update for is updated by this same act: say so,
	// and to which version.
	verb, to := "installing", ""
	if v := offeredVersion(ctx, *sock, name); v != "" {
		verb, to = "updating", " to "+v
	}
	fmt.Fprintf(stdout, "%s %s%s (this takes a few minutes; the machine stays up)\n", verb, name, to)
	o, err := submit(ctx, *sock, api.Directive{Kind: api.DirectiveAppInstall, Payload: name})
	if err != nil {
		fmt.Fprintf(stderr, "briard: %v\n", err)
		return 1
	}
	switch o.State {
	case api.OutcomeDone:
		// Where to reach it follows, because it is the operator's next action. The agent composes
		// it (it owns the manifest's port and the node's published name) and hands back the whole
		// phrase; the CLI does not re-derive it, so there is one place the address can be wrong.
		if to != "" {
			fmt.Fprintf(stdout, "%s updated%s and healthy; `briard app history %s` can undo it\n", name, to, name)
			return 0
		}
		fmt.Fprintf(stdout, "%s installed and healthy\n", name)
		if o.Detail != "" {
			fmt.Fprintf(stdout, "  %s\n", o.Detail)
		}
		return 0
	case api.OutcomeRolledBack:
		// The distinction an operator most needs: the machine is back as it was, so this is a
		// failed install rather than a broken machine.
		fmt.Fprintf(stderr, "%s did not come up; the machine was reverted and is unchanged: %s\n", name, o.Detail)
		return 1
	default:
		fmt.Fprintf(stderr, "%s install failed: %s\n", name, o.Detail)
		return 1
	}
}

// runAppUninstall is `briard app uninstall [-now] <name>`: sugar over `directive app-uninstall`.
func runAppUninstall(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("briard app uninstall", flag.ContinueOnError)
	fs.SetOutput(stderr)
	sock := fs.String("sock", sockDefault(), "the agent's admin socket")
	now := fs.Bool("now", false, "keep nothing: delete the app's data now (or, if it is uninstalled already, the data kept)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 1 {
		fmt.Fprint(stderr, "briard app uninstall: want one app name\n")
		return 2
	}
	payload := fs.Arg(0)
	if *now {
		payload += " now"
	}
	o, err := submit(ctx, *sock, api.Directive{Kind: api.DirectiveAppUninstall, Payload: payload})
	if err != nil {
		fmt.Fprintf(stderr, "briard: %v\n", err)
		return 1
	}
	if o.State != api.OutcomeDone {
		fmt.Fprintf(stderr, "%s was not uninstalled: %s\n", fs.Arg(0), o.Detail)
		return 1
	}
	fmt.Fprintf(stdout, "%s\n", o.Detail)
	return 0
}

// installSeveral installs several apps as one act, in the order named: the agent does them one
// after another and stops at the first that does not come up, saying which were installed.
func installSeveral(ctx context.Context, sock string, names []string, stdout, stderr io.Writer) int {
	list := strings.Join(names, ", ")
	fmt.Fprintf(stdout, "installing %s, in that order (this takes a few minutes; the machine stays up)\n", list)
	o, err := submit(ctx, sock, api.Directive{Kind: api.DirectiveAppInstall, Payload: strings.Join(names, " ")})
	if err != nil {
		fmt.Fprintf(stderr, "briard: %v\n", err)
		return 1
	}
	if o.State != api.OutcomeDone {
		fmt.Fprintf(stderr, "install failed: %s\n", o.Detail)
		return 1
	}
	fmt.Fprintf(stdout, "%s installed and healthy\n", list)
	for _, l := range strings.Split(o.Detail, "\n") {
		if l != "" {
			fmt.Fprintf(stdout, "  %s\n", l)
		}
	}
	return 0
}

// offeredVersion is the version the catalog offers as an update for an installed app, from the
// agent's status answer; "" when it offers none, or when the agent could not say -- the install
// itself then reports what happened.
func offeredVersion(ctx context.Context, sock, name string) string {
	o, err := host.Submit(ctx, sock, api.Directive{Kind: api.DirectiveStatus})
	if err != nil || o.State != api.OutcomeDone {
		return ""
	}
	var st host.LocalStatus
	if json.Unmarshal([]byte(o.Detail), &st) != nil {
		return ""
	}
	for _, u := range st.Updates {
		if u.Name == name {
			return u.Version
		}
	}
	return ""
}

// runRescue restarts this node's guest on its verified, read-only image.
//
// It requires -yes, as `uninstall` does and no other verb. The rest are reversible or health-gated
// -- an OS upgrade rolls back, an app install reverts, a handover can be handed back -- or name
// their loss in their own flag (`app uninstall -now`); this one stops the household's apps on a
// node whose fault nobody has diagnosed, and empties the guest's scratch. A confirmation flag is
// the cheapest possible guard against the one invocation nobody meant to type, and costs an
// operator who did mean it four characters. It does not prompt interactively: the situations this
// verb exists for include a node driven over SSH from a script, and a prompt that sometimes
// appears is worse than a flag that always must — it makes the safe path the one that varies by
// terminal.
func runRescue(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("briard rescue", flag.ContinueOnError)
	fs.SetOutput(stderr)
	sock := fs.String("sock", sockDefault(), "the agent's admin socket")
	yes := fs.Bool("yes", false, "confirm: discard this machine's briard system disk and rebuild it")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 0 {
		fmt.Fprint(stderr, "briard rescue: takes no arguments\n")
		return 2
	}
	if !*yes {
		// Say what survives as well as what goes. An operator reaching for this is usually unsure
		// whether they are about to lose their data, and the answer -- no -- is the thing that
		// decides whether they run it.
		fmt.Fprint(stderr, `briard rescue: this discards briard's own system disk and rebuilds it
from the signed image it was installed from. The machine comes back with a
factory code half and downloads its apps again, which needs working network.

Your DATA IS NOT TOUCHED: the replicated volume, this machine's identity and the
app versions it is pinned to all survive. What is lost is anything written to
briard's own system disk since install.

Read `+"`briard logs`"+` first. Re-run with -yes when you have.
`)
		return 2
	}
	fmt.Fprint(stdout, "rebuilding briard from its backing image (the data disk is not touched)\n")
	o, err := submit(ctx, *sock, api.Directive{Kind: api.DirectiveRescue})
	if err != nil {
		fmt.Fprintf(stderr, "briard: %v\n", err)
		return 1
	}
	if o.State != api.OutcomeDone {
		fmt.Fprintf(stderr, "rescue failed: %s\n", o.Detail)
		return 1
	}
	fmt.Fprint(stdout, "rebuilt and re-converged\n")
	return 0
}

// runHandover is `briard handover` — give this node's work to a peer, on purpose, while it is
// perfectly healthy. Sugar over `directive handover`.
//
// A human wants this because failover is the claim this product is bought for, and the one claim
// otherwise only tested on the day it matters. Running it deliberately — after pairing a second
// anchor, swapping hardware, moving the machine to a different switch — turns "it should work"
// into "it worked, on Tuesday, and here is the log". It is also cheaper than the upgrade it
// borrows from: no reboot, so it never opens the window where a degraded pair is one power cut
// from trouble.
//
// One step, no orchestration, deliberately: sequencing a pair of these (hand over, verify, hand
// back) belongs to whatever can see every node (the cloud, or a lab script driving both). This
// verb evicts the node it runs on and says what happened, which is exactly what a node can know:
// `drbd-reactorctl evict` says "not me", never "you". Run it on the peer to come back.
func runHandover(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("briard handover", flag.ContinueOnError)
	fs.SetOutput(stderr)
	sock := fs.String("sock", sockDefault(), "the agent's admin socket")
	keepMasked := fs.Bool("keep-masked", false, "stay ineligible afterwards (release with -unmask); for a machine about to reboot")
	unmask := fs.Bool("unmask", false, "release a -keep-masked machine; hands nothing over")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 0 {
		fmt.Fprint(stderr, "briard handover: takes no arguments\n")
		return 2
	}
	if *keepMasked && *unmask {
		fmt.Fprint(stderr, "briard handover: -keep-masked and -unmask are opposites\n")
		return 2
	}
	mode := ""
	switch {
	case *unmask:
		mode = "unmask"
	case *keepMasked:
		mode = "keep-masked"
	}
	if *unmask {
		fmt.Fprint(stdout, "releasing this machine to hold the resource again\n")
	} else {
		fmt.Fprint(stdout, "handing this machine's work to the other machine (the address moves with it; connections drop)\n")
	}
	o, err := submit(ctx, *sock, api.Directive{Kind: api.DirectiveHandover, Payload: mode})
	if err != nil {
		fmt.Fprintf(stderr, "briard: %v\n", err)
		return 1
	}
	if o.State != api.OutcomeDone {
		fmt.Fprintf(stderr, "handover failed: %s\n", o.Detail)
		return 1
	}
	if *unmask {
		fmt.Fprint(stdout, "released\n")
		return 0
	}
	// Deliberately not "n2 is now serving": this machine cannot see who took over, and a CLI that
	// claimed it would be inventing the one fact the operator came for.
	fmt.Fprint(stdout, "handed over — check which machine took it (`drbdadm role r0` on each)\n")
	return 0
}

// runBackup is `briard backup`: with no arguments the nightly run, now, answered once it has ended;
// `restore [-at <backup>] <app>` the backup named, or the newest, as one directive -- the machine
// reads the backup into the app's history and restores it, and answers once it has.
func runBackup(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		return runBackupNow(ctx, stdout, stderr)
	}
	if args[0] != "restore" {
		fmt.Fprint(stderr, "usage: briard backup [restore [-at <backup>] <app>]\n")
		return 2
	}
	fs := flag.NewFlagSet("briard backup restore", flag.ContinueOnError)
	fs.SetOutput(stderr)
	sock := fs.String("sock", sockDefault(), "the agent's admin socket")
	at := fs.String("at", "latest", "the backup: a snapshot id, or latest")
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	if fs.NArg() != 1 {
		fmt.Fprint(stderr, "briard backup restore: want exactly one app name\n")
		return 2
	}
	payload, err := json.Marshal(api.BackupRestore{App: fs.Arg(0), Snapshot: *at})
	if err != nil {
		fmt.Fprintf(stderr, "briard: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "restoring %s from backup %s\n", fs.Arg(0), *at)
	fmt.Fprint(stdout, "  it goes back to how it was then; what it has now is kept in its history, so you can go back to it\n")
	fmt.Fprint(stdout, "  the app stops for it and starts again afterwards\n")
	o, err := submit(ctx, *sock, api.Directive{Kind: api.DirectiveBackupRestore, Payload: string(payload)})
	if err != nil {
		fmt.Fprintf(stderr, "briard: %v\n", err)
		return 1
	}
	if o.State != api.OutcomeDone {
		fmt.Fprintf(stderr, "briard backup restore: %s\n", o.Detail)
		return 1
	}
	fmt.Fprintf(stdout, "%s\n", o.Detail)
	return 0
}

// runConfig is `briard config set <key> <value>`. The agent judges the value; this only carries it.
func runConfig(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("briard config", flag.ContinueOnError)
	fs.SetOutput(stderr)
	sock := fs.String("sock", sockDefault(), "the agent's admin socket")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 3 || fs.Arg(0) != "set" {
		fmt.Fprint(stderr, "usage: briard config set vip <address>[/prefix]|dhcp\n"+
			"       briard config set backup-dir <folder>|\"\"     (\"\" turns the nightly backup off)\n")
		return 2
	}
	payload, err := json.Marshal(api.ConfigSetting{Key: fs.Arg(1), Value: fs.Arg(2)})
	if err != nil {
		fmt.Fprintf(stderr, "briard: %v\n", err)
		return 1
	}
	if fs.Arg(1) == "vip" {
		fmt.Fprintf(stdout, "setting %s to %s (the VM restarts to apply it)\n", fs.Arg(1), fs.Arg(2))
	}
	o, err := submit(ctx, *sock, api.Directive{Kind: api.DirectiveConfigSet, Payload: string(payload)})
	if err != nil {
		fmt.Fprintf(stderr, "briard: %v\n", err)
		return 1
	}
	if o.State != api.OutcomeDone {
		fmt.Fprintf(stderr, "not changed: %s\n", o.Detail)
		return 1
	}
	fmt.Fprintln(stdout, o.Detail)
	return 0
}

// runStorage is `briard storage`: what is done to the disks briard keeps on this machine. Two
// operations: resize, on the data volume, in either direction, and move, of the disks to another
// folder (runStorageMove).
//
// The amount is taken out of the arguments before the flags are read: it carries its sign, and a
// flag parser reads a leading minus as a flag's name. No flag begins with a digit, so the two
// cannot be confused, and -yes may stand before the amount or after it.
func runStorage(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	const usage = "usage: briard storage resize +<n>G -yes     (grow the data volume by n GiB)\n" +
		"       briard storage resize -<n>G -yes     (shrink it by n GiB)\n" +
		"       briard storage resize cancel         (end a resize that can still be taken back)\n" +
		"       briard storage move <folder> -yes    (move the disks to that folder)\n" +
		"       briard storage move cancel           (end a move while its copy runs)\n"
	if len(args) > 0 && args[0] == "move" {
		return runStorageMove(ctx, args[1:], usage, stdout, stderr)
	}
	if len(args) == 0 || args[0] != "resize" {
		fmt.Fprint(stderr, usage)
		return 2
	}
	var operands, flags []string
	for _, a := range args[1:] {
		signed := len(a) >= 2 && (a[0] == '+' || a[0] == '-') && a[1] >= '0' && a[1] <= '9'
		if signed || a == "cancel" {
			operands = append(operands, a)
		} else {
			flags = append(flags, a)
		}
	}
	fs := flag.NewFlagSet("briard storage resize", flag.ContinueOnError)
	fs.SetOutput(stderr)
	sock := fs.String("sock", sockDefault(), "the agent's admin socket")
	yes := fs.Bool("yes", false, "confirm: resize the data volume")
	if err := fs.Parse(flags); err != nil {
		return 2
	}
	if fs.NArg() != 0 || len(operands) != 1 {
		fmt.Fprint(stderr, usage)
		return 2
	}
	if operands[0] == "cancel" {
		o, err := submit(ctx, *sock, api.Directive{Kind: api.DirectiveStorageResizeCancel})
		if err != nil {
			fmt.Fprintf(stderr, "briard: %v\n", err)
			return 1
		}
		if o.State != api.OutcomeDone {
			fmt.Fprintf(stderr, "not cancelled: %s\n", o.Detail)
			return 1
		}
		fmt.Fprintln(stdout, o.Detail)
		return 0
	}
	payload, err := json.Marshal(api.StorageResize{Amount: operands[0], Confirm: *yes})
	if err != nil {
		fmt.Fprintf(stderr, "briard: %v\n", err)
		return 1
	}
	if *yes && operands[0][0] == '-' {
		fmt.Fprint(stdout, "shrinking the data volume (`briard storage resize cancel` ends it while what is stored is being moved)\n")
	} else if *yes {
		fmt.Fprint(stdout, "resizing the data volume (`briard storage resize cancel` ends it while its disk is being reserved)\n")
	}
	o, err := submit(ctx, *sock, api.Directive{Kind: api.DirectiveStorageResize, Payload: string(payload)})
	if err != nil {
		fmt.Fprintf(stderr, "briard: %v\n", err)
		return 1
	}
	if o.State != api.OutcomeDone {
		fmt.Fprintf(stderr, "not resized: %s\n", o.Detail)
		return 1
	}
	if !*yes {
		// The node's own account of what it would do, from the sizes it read: nothing here knows
		// how large the volume is. Exit 2, as every unconfirmed verb, so a script cannot take the
		// description for the act.
		fmt.Fprintf(stderr, "briard storage resize: %s.\nRe-run with -yes to do it.\n", o.Detail)
		return 2
	}
	fmt.Fprintln(stdout, o.Detail)
	return 0
}

// runStorageMove is `briard storage move <folder> -yes` and `briard storage move cancel`. The
// folder is made absolute here: the agent runs elsewhere, and a relative path would be read
// against its working directory, not the caller's.
func runStorageMove(ctx context.Context, args []string, usage string, stdout, stderr io.Writer) int {
	var operands, flags []string
	for _, a := range args {
		if strings.HasPrefix(a, "-") {
			flags = append(flags, a)
		} else {
			operands = append(operands, a)
		}
	}
	fs := flag.NewFlagSet("briard storage move", flag.ContinueOnError)
	fs.SetOutput(stderr)
	sock := fs.String("sock", sockDefault(), "the agent's admin socket")
	yes := fs.Bool("yes", false, "confirm: move the disks")
	if err := fs.Parse(flags); err != nil {
		return 2
	}
	if fs.NArg() != 0 || len(operands) != 1 {
		fmt.Fprint(stderr, usage)
		return 2
	}
	if operands[0] == "cancel" {
		o, err := submit(ctx, *sock, api.Directive{Kind: api.DirectiveStorageMoveCancel})
		if err != nil {
			fmt.Fprintf(stderr, "briard: %v\n", err)
			return 1
		}
		if o.State != api.OutcomeDone {
			fmt.Fprintf(stderr, "not cancelled: %s\n", o.Detail)
			return 1
		}
		fmt.Fprintln(stdout, o.Detail)
		return 0
	}
	folder, err := filepath.Abs(operands[0])
	if err != nil {
		fmt.Fprintf(stderr, "briard: %v\n", err)
		return 1
	}
	payload, err := json.Marshal(api.StorageMove{Folder: folder, Confirm: *yes})
	if err != nil {
		fmt.Fprintf(stderr, "briard: %v\n", err)
		return 1
	}
	if *yes {
		fmt.Fprint(stdout, "moving the disks (`briard storage move cancel` ends it while a disk is being copied)\n")
	}
	o, err := submit(ctx, *sock, api.Directive{Kind: api.DirectiveStorageMove, Payload: string(payload)})
	if err != nil {
		fmt.Fprintf(stderr, "briard: %v\n", err)
		return 1
	}
	if o.State != api.OutcomeDone {
		fmt.Fprintf(stderr, "not moved: %s\n", o.Detail)
		return 1
	}
	if !*yes && strings.HasPrefix(o.Detail, "this would") {
		fmt.Fprintf(stderr, "briard storage move: %s.\nRe-run with -yes to do it.\n", o.Detail)
		return 2
	}
	fmt.Fprintln(stdout, o.Detail)
	return 0
}

func sockDefault() string {
	if s := os.Getenv("ADMIN_SOCK"); s != "" {
		return s
	}
	return defaultSock
}

// submit sends one directive and blocks for its outcome, with no client-side deadline by design:
// an app install or OS upgrade legitimately runs for minutes (the agent bounds each at 15 by
// default, an install of a large image longer), and a CLI that timed out first would report
// failure for an op still in flight, then invite the operator to "retry" a node that is
// mid-upgrade. Waiting is the honest behaviour; Ctrl-C is the operator's own escape. A caller
// whose verb changes nothing (doctor) puts a deadline on ctx, and that is honoured.
func submit(ctx context.Context, sock string, d api.Directive) (api.DirectiveOutcome, error) {
	o, err := host.Submit(ctx, sock, d)
	if errors.Is(err, host.ErrNoAgent) {
		// The two things actually wrong when this fails, named so the operator doesn't have to
		// guess: the agent isn't up, or this isn't root.
		return o, fmt.Errorf("cannot reach the agent at %s (is briard-agent running? %s): %w", sock, privHint, err)
	}
	return o, err
}

// runBackupNow is `briard backup` with no arguments: the nightly run, now, and its answer once it
// has ended -- what it added, that there was nothing to back up, or why it did not.
func runBackupNow(ctx context.Context, stdout, stderr io.Writer) int {
	fmt.Fprint(stdout, "backing up now: the newest history point of every app, into the backup folder\n")
	fmt.Fprint(stdout, "  a first backup copies everything and can take a while\n")
	o, err := submit(ctx, sockDefault(), api.Directive{Kind: api.DirectiveBackupNow})
	if err != nil {
		fmt.Fprintf(stderr, "briard: %v\n", err)
		return 1
	}
	if o.State != api.OutcomeDone {
		fmt.Fprintf(stderr, "briard backup: %s\n", o.Detail)
		return 1
	}
	fmt.Fprintf(stdout, "%s\n", o.Detail)
	return 0
}

// runStop is `briard stop`, and runStart `briard start` (Config.Stop and host.Start in agent/host;
// the uninstall brings the node down through the same Config.Stop).
func runStop(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("briard stop", flag.ContinueOnError)
	fs.SetOutput(stderr)
	sock := fs.String("sock", sockDefault(), "the agent's admin socket")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 0 {
		fmt.Fprint(stderr, "briard stop: takes no arguments\n")
		return 2
	}
	cfg := host.ConfigFromEnv()
	cfg.AdminSock = *sock
	if err := cfg.Stop(ctx, sayTo(stdout)); err != nil {
		if errors.Is(err, os.ErrPermission) {
			err = fmt.Errorf("%w (%s)", err, privHint)
		}
		fmt.Fprintf(stderr, "briard stop: %v\n", err)
		return 1
	}
	fmt.Fprintln(stdout, "briard is stopped: `briard start` brings it back, and so does the next boot")
	return 0
}

func runStart(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("briard start", flag.ContinueOnError)
	fs.SetOutput(stderr)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 0 {
		fmt.Fprint(stderr, "briard start: takes no arguments\n")
		return 2
	}
	if err := host.Start(ctx, sayTo(stdout)); err != nil {
		if errors.Is(err, os.ErrPermission) {
			err = fmt.Errorf("%w (%s)", err, privHint)
		}
		fmt.Fprintf(stderr, "briard start: %v\n", err)
		return 1
	}
	return 0
}

// sayTo is a verb's progress lines on w, one per call.
func sayTo(w io.Writer) func(string, ...any) {
	return func(format string, a ...any) { fmt.Fprintf(w, format+"\n", a...) }
}

// runDashboard is `briard open`: it asks the agent for a one-time link to the dashboard (the verb
// a user types is `open`, and *dashboard* stays the engineering name of the guest unit and the
// directive). The account details ride along because this is where the OS account is visible:
// the agent runs as a systemd or Windows service with no SUDO_USER, and the guest knows nothing
// about the host's users at all.
func runDashboard(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("briard open", flag.ContinueOnError)
	fs.SetOutput(stderr)
	sock := fs.String("sock", sockDefault(), "the agent's admin socket")
	// Your Briard profile is written from these at the first open, and every app's account is made
	// from it; later opens ignore them.
	name := fs.String("name", accountName(), "your display name (counts at the first open only)")
	user := fs.String("user", accountUser(), "your username in every app (counts at the first open only)")
	lang := fs.String("lang", accountLang(), "your language, two letters (counts at the first open only)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 0 {
		fmt.Fprint(stderr, "briard open: takes no arguments\n")
		return 2
	}
	payload, err := json.Marshal(map[string]string{"name": *name, "username": *user, "language": *lang})
	if err != nil {
		fmt.Fprintf(stderr, "briard: %v\n", err)
		return 1
	}
	o, err := submit(ctx, *sock, api.Directive{Kind: api.DirectiveDashboard, Payload: string(payload)})
	if err != nil {
		fmt.Fprintf(stderr, "briard: %v\n", err)
		return 1
	}
	if o.State != api.OutcomeDone {
		fmt.Fprintf(stderr, "briard: %s: %s\n", o.State, o.Detail)
		return 1
	}
	// What the browser is about to show, before the link to it. The Linux install's closing
	// (`briard-agent install -wait`) prints this verb's output as the last thing an install says,
	// and a household running the verb a month later gets the same answer.
	if line := installedLine(installedApps(appCacheDir)); line != "" {
		fmt.Fprintf(stdout, "%s.\n\n", line)
	}
	// One address per line: the household's own name first when it is usable, the `.local`
	// alias under it (the same code, good on whichever is opened first).
	fmt.Fprintf(stdout, "open this in a browser within %s (it works once):\n\n", dashboard.TTL)
	for _, line := range strings.Split(o.Detail, "\n") {
		fmt.Fprintf(stdout, "  %s\n", line)
	}
	fmt.Fprint(stdout, "\n")
	return 0
}

// The OS account the CLI runs under, the seed of the user's record: the invoking user through sudo
// rather than root (USERNAME on Windows, where an elevated prompt is still the person), the
// account's own display name, and the two-letter language from LANG (en when it says nothing
// usable). The dashboard normalises them and fills what is missing.
func accountUser() string {
	for _, k := range []string{"SUDO_USER", "USER", "USERNAME"} {
		if u := os.Getenv(k); u != "" {
			return u
		}
	}
	return ""
}

// accountName is the account's display name -- the passwd entry's name field on Linux, the full
// name on Windows -- or empty when it has none.
func accountName() string {
	u, err := user.Lookup(accountUser())
	if err != nil {
		return ""
	}
	return u.Name
}

func accountLang() string {
	l := os.Getenv("LANG")
	if i := strings.IndexAny(l, "_."); i > 0 {
		l = l[:i]
	}
	if len(l) != 2 {
		return "en"
	}
	return strings.ToLower(l)
}

// runAppHistory is `briard app history <name>` and `briard app undo <point>`: two verbs and not
// one interactive picker, deliberately. An index into a list ("undo 3") is stale the moment
// anything takes a member, and members are taken on every app start, so the second command would
// act on a different point than the one the operator read. Naming the point exactly as history
// printed it is copy-and-paste, and it cannot drift.
func runAppHistory(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	verb := args[0]
	fs := flag.NewFlagSet("briard app "+verb, flag.ContinueOnError)
	fs.SetOutput(stderr)
	sock := fs.String("sock", sockDefault(), "the agent's admin socket")
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	if fs.NArg() != 1 {
		fmt.Fprintf(stderr, "briard app %s: want exactly one %s\n", verb,
			map[string]string{"history": "app name", "undo": "point"}[verb])
		return 2
	}
	if verb == "undo" {
		return runAppUndo(ctx, *sock, fs.Arg(0), stdout, stderr)
	}
	o, err := submit(ctx, *sock, api.Directive{Kind: api.DirectiveAppMembers, Payload: fs.Arg(0)})
	if err != nil {
		fmt.Fprintf(stderr, "briard: %v\n", err)
		return 1
	}
	if o.State != api.OutcomeDone {
		fmt.Fprintf(stderr, "briard app history: %s\n", o.Detail)
		return 1
	}
	var members []quadlet.SnapshotEntry
	if err := json.Unmarshal([]byte(o.Detail), &members); err != nil {
		fmt.Fprintf(stderr, "briard app history: the machine's answer did not parse: %v\n", err)
		return 1
	}
	rows := quadlet.History(members, time.Local)
	if len(rows) == 0 {
		// An answer, not a failure: an app installed a minute ago has no history yet.
		fmt.Fprintf(stdout, "%s has no history yet\n", fs.Arg(0))
		return 0
	}
	// Newest last, the order a terminal reads: the most recent row ends up next to the prompt,
	// where the operator is looking. The row shows the event's time; the point under it is what
	// undoing it puts back.
	//
	// A row whose app did not start cleanly carries the page's red caption as a `!` line.
	for i := len(rows) - 1; i >= 0; i-- {
		r := rows[i]
		fmt.Fprintf(stdout, "%s  %s%s\n", r.At.Local().Format("2006-01-02 15:04"), r.What, consistencyNote(r.Point.Meta.Consistency))
		if r.Caption != "" {
			fmt.Fprintf(stdout, "  ! %s\n", r.Caption)
		}
		fmt.Fprintf(stdout, "    %s\n", r.Point.Member)
	}
	if p, ok := quadlet.Unhealthy(members); ok {
		// The page's banner, as a line next to the prompt.
		fmt.Fprintf(stdout, "\n%s is not working; its last healthy state is %s\n", fs.Arg(0), p.Member)
	}
	fmt.Fprintf(stdout, "\nundo a row, and everything after it, with: briard app undo <point>\n")
	return 0
}

// consistencyNote is how the listing keeps the two kinds of point apart. A point taken while the
// app was running is one the app has to recover from on the way back up, which the household is
// entitled to know before choosing it. The words are quadlet.Consistency.Note's, shared with the
// dashboard's history page so a household hears one description of the fact rather than two;
// this adds only the shape of a terminal line.
func consistencyNote(c quadlet.Consistency) string {
	if note := c.Note(); note != "" {
		return "  (" + note + ")"
	}
	return ""
}

// runAppUndo puts one point back. It says the exact moment it goes back to, which differs from the
// row's own time for a detected change, and what that costs.
func runAppUndo(ctx context.Context, sock, member string, stdout, stderr io.Writer) int {
	if at, ok := quadlet.SnapshotMemberTime(member); ok {
		fmt.Fprintf(stdout, "undoing back to %s\n", at.Local().Format("2006-01-02 15:04:05"))
	}
	fmt.Fprint(stdout, "  what it has now is kept in its history, so you can go back to it\n")
	fmt.Fprint(stdout, "  the app stops for it and starts again afterwards\n")
	o, err := submit(ctx, sock, api.Directive{Kind: api.DirectiveAppRestore, Payload: member})
	if err != nil {
		fmt.Fprintf(stderr, "briard: %v\n", err)
		return 1
	}
	if o.State != api.OutcomeDone {
		// The machine says whether anything changed; the CLI must not guess, because "nothing was
		// changed" and "the app is stopped" are the two different things an operator acts on
		// differently.
		fmt.Fprintf(stderr, "briard app undo: %s\n", o.Detail)
		return 1
	}
	fmt.Fprintf(stdout, "%s\n", o.Detail)
	return 0
}
