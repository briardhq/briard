package cli

import (
	"bufio"
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"briard.io/agent/host"
	"briard.io/shared/api"
)

// `briard report`: the failure records this machine keeps (agent/host/failure.go), read, and sent to
// us one at a time when the person at the terminal says yes to it. It reads the files and does the
// sending itself, so it works with the agent down, which is when an install or an update has failed.

// reportInput is where the answer to "send this?" is typed; a test types it.
var reportInput io.Reader = os.Stdin

func runReport(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	const usage = "usage: briard report                (the reports waiting on this machine)\n" +
		"       briard report show [<id>]    (print one, the newest unless named)\n" +
		"       briard report send [<id>]    (print one, then ask before it is sent)\n" +
		"       briard report create         (make one of the machine as it is now)\n"
	fs := flag.NewFlagSet("briard report", flag.ContinueOnError)
	fs.SetOutput(stderr)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	verb, id := fs.Arg(0), fs.Arg(1)
	if known := verb == "" || verb == "show" || verb == "send" || verb == "create"; !known ||
		fs.NArg() > 2 || (verb == "create" && id != "") {
		fmt.Fprint(stderr, usage)
		return 2
	}
	if verb == "create" {
		fmt.Fprintln(stdout, "reading this machine's logs ...")
		f, err := host.CreateReport(ctx)
		if err != nil {
			fmt.Fprintf(stderr, "briard: the report could not be made (%s): %v\n", privHint, err)
			return 1
		}
		fmt.Fprintf(stdout, "report %s is made, and nothing was sent.\nread it: briard report show %s\nsend it: briard report send %s\n", f.ID, f.ID, f.ID)
		return 0
	}
	fails, err := host.ReadFailures(host.FailuresDir)
	if err != nil {
		fmt.Fprintf(stderr, "briard: the reports could not be read (%s): %v\n", privHint, err)
		return 1
	}
	if verb == "" {
		listReports(stdout, fails)
		return 0
	}
	var f *host.Failure
	for i := range fails {
		if id == "" || fails[i].ID == id {
			f = &fails[i] // oldest first, so with no id the newest stays
		}
	}
	if f == nil {
		if id != "" {
			fmt.Fprintf(stderr, "briard: this machine keeps no report %q; `briard report` lists them\n", id)
		} else {
			fmt.Fprintln(stderr, "briard: no reports on this machine; `briard report create` makes one")
		}
		return 1
	}
	fmt.Fprintln(stdout, f.Text)
	if verb == "show" {
		return 0
	}
	if f.Sent != "" {
		fmt.Fprintf(stdout, "\nalready sent, reference %s\n", f.Sent)
		return 0
	}
	in := bufio.NewReader(reportInput)
	ask := func(q string) string {
		fmt.Fprint(stdout, q)
		line, _ := in.ReadString('\n')
		return strings.TrimSpace(line)
	}
	if a := strings.ToLower(ask("\nSend the text above to Briard's developers? [y/N] ")); a != "y" && a != "yes" {
		fmt.Fprintln(stdout, "\nnothing was sent.")
		return 1
	}
	contact := ask("An email address for the answer, if you want one: ")
	ref, err := host.SendFailure(ctx, host.FailuresDir, host.ConfigFromEnv().CasaURL, f.ID, f.Hash(), contact)
	if err != nil {
		fmt.Fprintf(stderr, "briard: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "sent, reference %s\n", ref)
	return 0
}

func listReports(stdout io.Writer, fails []host.Failure) {
	if len(fails) == 0 {
		fmt.Fprintln(stdout, "no reports on this machine. `briard report create` makes one of it as it is now.")
		return
	}
	for i := len(fails) - 1; i >= 0; i-- {
		f, sent := fails[i], "not sent"
		if f.Sent != "" {
			sent = "sent, reference " + f.Sent
		}
		title := f.Title
		if f.Step != "" {
			title += " (" + f.Step + ")"
		}
		fmt.Fprintf(stdout, "%s  %s  %s  %s\n", f.ID, f.At.Local().Format("2006-01-02 15:04"), title, sent)
	}
	fmt.Fprintf(stdout, "\n`briard report show <id>` prints one, and `briard report send <id>` asks before it sends it.\nKept %d days; none is sent by itself.\n",
		int(api.ReportKeptFor/(24*time.Hour)))
}
