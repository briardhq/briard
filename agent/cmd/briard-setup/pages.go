package main

import (
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// The window's words, apart from the Windows calls that show them (window_windows.go): the page it
// opens on, before anything is asked of Windows or done to it; one page while the install runs -- a moving bar under the step it is on, since nothing the install runs
// reports how far along it is -- and the page it ends on, chosen by its exit code.

// page is one state of the setup window.
type page struct {
	instruction string // the bold line
	content     string
	details     string // behind "Show details"; none when empty
	failed      bool   // the error icon rather than Briard's own
	first       bool   // Install / Cancel, before anything runs
	restart     bool   // Restart now / Later, rather than Close
	report      bool   // Send and Copy beside Close: a failure with its report
	links       bool   // content holds links (<a href>)
	running     bool   // the moving bar, and the one button disabled
}

// detailLines is how much of the install's output a failed page keeps behind "Show details".
const detailLines = 15

// welcome is what the person is about to install, and under which licenses: Briard's own, and the
// driver's, whose terms are that installing it accepts them. Two sentences apart, since Briard is
// open source and no "I accept" is asked for it.
var welcome = page{
	instruction: "Install Briard",
	content: "Briard is open source, under the <a href=\"" + linkLicense + "\">Apache 2.0 license</a>.\n\n" +
		"It uses WinpkFilter, a network driver by NT Kernel. By installing, you accept <a href=\"" + linkDriver + "\">its license</a>.\n\n" +
		"Your network connection will drop for a few seconds during the install.",
	first: true, links: true,
}

var installing = page{instruction: "Installing Briard", content: "Getting ready ...", running: true}

// step is what the window shows of one line of the install's output while it runs: the stage of
// the install the line belongs to, in words anyone can read. The line itself is written for the
// log, and stays there. Empty for a line that names no stage -- a blank one, a log detail, a line
// added later -- which changes nothing, so the window never shows a log line.
func step(line string) string {
	l := strings.ToLower(said(line))
	for _, s := range stages {
		for _, p := range s.from {
			if strings.HasPrefix(l, p) {
				return s.show
			}
		}
	}
	return ""
}

// stages are the install's stages in the order it runs them, each with the beginnings of the
// lines install.ps1, the agent and this program write in it. The first stage a line begins one of
// wins.
var stages = []struct {
	show string
	from []string
}{
	{"Getting ready ...", []string{"unpacking the install", "fetching the current stable release",
		"release ", "bootstrapping the installer agent"}},
	{"Turning on a Windows feature Briard needs ...", []string{"turning on the windows hypervisor platform",
		"the windows hypervisor platform is on"}},
	{"Checking this computer can run Briard ...", []string{"checking host readiness"}},
	{"Getting Briard's files (this can take a few minutes) ...", []string{"fetching + verifying",
		"verified ", "briard/", "vm/"}},
	{"Installing Briard ...", []string{"briard is stopping", "keeping the vm image", "no vm image",
		"nightly backups", "restricting ", "letting users", "registering the briard-agent", "registering the briard-warden",
		"updating the briard-agent", "updating the briard-warden",
		"laying the warden", "installing the agent's update script", "installing the notification-area icon",
		"adding ", "allowing the vm", "note: could not"}},
	{"Connecting Briard to your network (the connection drops for a moment) ...",
		[]string{"installing the winpkfilter", "the winpkfilter", "registering the briard-ndis", "updating the briard-ndis",
			"building the network bridge", "the bridge is built"}},
	{"Trying Briard's virtual machine ...", []string{"trying the virtual machine", "the virtual machine runs", "note: this computer's"}},
	{"Finishing ...", []string{"removing the staging", "flushing the installed files", "installed"}},
}

// said is one line of the install's output as a sentence, without what says who wrote it --
// install.ps1's "briard: ", or the agent's log stamp and its "install: ".
func said(line string) string {
	l := strings.TrimSpace(line)
	if len(l) > len(logStamp) {
		if _, err := time.Parse(logStamp, l[:len(logStamp)]); err == nil {
			l = l[len(logStamp):]
		}
	}
	l = strings.TrimSpace(l)
	for _, who := range []string{"briard:", "install:"} {
		l = strings.TrimPrefix(l, who)
	}
	return sentence(l)
}

// helpLink is where a user asks for help: the project's discussions.
const helpLink = "https://github.com/briardhq/briard/discussions"

// logStamp is the agent's log line stamp, Go's log.LstdFlags.
const logStamp = "2006/01/02 15:04:05"

// ending is the page the install ends on, from its exit code and the last lines it wrote: 3010
// is installed with the restart owed, 0 installed and starting, anything else a failure, said in
// the install's own last words. This is the page of a failure with no report to send; failure is
// the one with.
func ending(code int, tail []string, logPath string) page {
	switch code {
	case 3010:
		return page{
			instruction: "Briard is installed",
			content: "Windows must restart once to finish setting up Briard. " +
				"After the restart, log on: Briard finishes starting and opens in your browser.\n\n" +
				"To restart later, choose Restart, not Shut down.",
			restart: true,
		}
	case 0:
		return page{instruction: "Briard is installed", content: "Briard is starting, and opens in your browser once it is ready."}
	}
	if len(tail) > detailLines {
		tail = tail[len(tail)-detailLines:]
	}
	return page{
		instruction: notFinished,
		content: stopped(code, tail) + "\n\nEverything the install did is in " + logPath + ". To ask for help, open " +
			helpLink + " and include that file.",
		details: strings.Join(tail, "\n"),
		failed:  true,
	}
}

const notFinished = "The install did not finish"

// stopped is why the install failed, in a sentence.
func stopped(code int, tail []string) string {
	if why := reason(tail); why != "" {
		return why
	}
	return fmt.Sprintf("The install stopped (exit code %d).", code)
}

// The links a page may hold, by what they open (window_windows.go).
const (
	linkReport  = "report"  // the report's file
	linkHelp    = "help"    // helpLink
	linkLicense = "license" // Briard's
	linkDriver  = "driver"  // the driver's
)

// The licenses, as the public repository shows them.
const (
	licenseURL = "https://github.com/briardhq/briard/blob/main/LICENSE"
	driverURL  = "https://github.com/briardhq/briard/blob/main/third-party/WinpkFilter-EULA.txt"
)

// failure is the page of a failed install: why, and its report to send, copy or leave. note is what
// became of a press, "" before one: a send that did not arrive, a copy made.
func failure(why, note, details string) page {
	content := plain(why) + "\n\nSend a report of this to Briard's developers, so that they can fix it? It holds what the install " +
		"logged, without your name or this computer's. <a href=\"" + linkReport + "\">Read the report</a>"
	if note != "" {
		content += "\n\n" + note
	}
	return page{instruction: notFinished, content: content, details: details, failed: true, report: true, links: true}
}

// notSent is the note of a send that did not arrive.
func notSent(err error) string {
	return "It was not sent: " + period(plain(err.Error())) + " You can copy it, and ask in the <a href=\"" + linkHelp + "\">discussions</a>."
}

// sent is the page after the report arrived.
func sent(why, reference string) page {
	return page{
		instruction: "The report was sent",
		content: "Its reference is " + plain(reference) + ". Name it if you ask about this in the <a href=\"" + linkHelp +
			"\">discussions</a>.\n\nThe install did not finish: " + plain(why),
		links: true,
	}
}

// plain keeps a text that came from elsewhere from being read as a link on a page that has some.
func plain(s string) string { return strings.NewReplacer("<", "(", ">", ")").Replace(s) }

// saidAbove is how install.ps1 names an error the agent has already said.
const saidAbove = "(the agent said why above)"

// reason is why the install stopped: its last ERROR line's message -- install.ps1's Die and this
// program's own -- or else its last line of install.ps1's, which is how a refusal that is not an
// error (another install running) ends. install.ps1 ends after a failure of the agent's with an
// ERROR of its own that only points at the agent's (saidAbove), so that one is the reason only when
// there is no other. An ERROR counts at the start of its line alone: PowerShell repeats a thrown
// message, cut short, inside the lines it adds after it.
func reason(tail []string) string {
	last := ""
	for i := len(tail) - 1; i >= 0; i-- {
		if msg, ok := strings.CutPrefix(strings.TrimSpace(tail[i]), "briard: ERROR: "); ok {
			if !strings.Contains(msg, saidAbove) {
				return period(sentence(msg))
			}
			last = period(sentence(msg))
		}
	}
	if last != "" {
		return last
	}
	for i := len(tail) - 1; i >= 0; i-- {
		if l := strings.TrimSpace(tail[i]); strings.HasPrefix(l, "briard: ") {
			return period(said(l))
		}
	}
	return ""
}

// sentence is s trimmed, with its first letter a capital.
func sentence(s string) string {
	s = strings.TrimSpace(s)
	r, n := utf8.DecodeRuneInString(s)
	if n == 0 {
		return ""
	}
	return string(unicode.ToUpper(r)) + s[n:]
}

func period(s string) string {
	if s == "" || strings.HasSuffix(s, ".") {
		return s
	}
	return s + "."
}
