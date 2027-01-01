package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"briard.io/agent/reportcard"
	"briard.io/shared/api"
)

func TestSaidIsTheLineAsASentence(t *testing.T) {
	for in, want := range map[string]string{
		"briard: fetching the TAP network driver ...\r": "Fetching the TAP network driver ...",
		"  installing the guest  ":                      "Installing the guest",
		"briard: ":                                      "",
		"2026/10/30 08:54:47 install: verified nixos.qcow2.zst (248982529 bytes)": "Verified nixos.qcow2.zst (248982529 bytes)",
		"2026/10/30 08:54:47 the guest":                                           "The guest",
		"":                                                                        "",
	} {
		if got := said(in); got != want {
			t.Errorf("said(%q) = %q, want %q", in, got, want)
		}
	}
}

// A real install's output, in order (a Windows Home machine's), and the stage the window shows for
// each line: "" keeps the one before.
var realInstall = []struct{ line, stage string }{
	{"briard: unpacking the install ...", "Getting ready ..."},
	{"briard: bootstrapping the installer agent from https://get.briard.io (briard/stable) ...", "Getting ready ..."},
	{"briard: turning on the Windows Hypervisor Platform ...", "Turning on a Windows feature Briard needs ..."},
	{"WARNING: Restart is suppressed because NoRestart is specified.", ""},
	{"briard: checking host readiness ...", "Checking this computer can run Briard ..."},
	{"[PASS  ] admin     running as an administrator", ""},
	{"[WARN  ] hypervisor Windows Hypervisor Platform is off", ""},
	{"           -> the install enables it; it starts at the restart", ""},
	{"[PASS  ] disk      51.2 GB free", ""},
	{"result: this machine can run briard", ""},
	{"briard: fetching + verifying the signed artifact set (briard/stable + vm) ...", files},
	{"2026/11/09 04:39:22 install: briard/stable manifest verified — release v3.26110807.50ad632, 9 artifact(s) to fetch", files},
	{"2026/11/09 04:39:22 install: verified briard-agent.exe (14597816 bytes)", files},
	{"2026/11/09 04:39:23 install: vm/vm.26110807.50ad632 manifest verified — release vm.26110807.50ad632, 1 artifact(s) to fetch", files},
	{"2026/11/09 04:39:33 install: verified nixos.qcow2.zst (249648728 bytes)", files},
	{`briard: nightly backups go to Documents\Briard Backup`, "Installing Briard ..."},
	{`briard: restricting C:\ProgramData\briard to SYSTEM and Administrators`, "Installing Briard ..."},
	{"briard: letting Users run briard-agent.exe", "Installing Briard ..."},
	{"briard: registering the briard-agent service", "Installing Briard ..."},
	{`briard: laying the warden at C:\ProgramData\briard\warden\briard-warden.exe`, "Installing Briard ..."},
	{"briard: registering the briard-warden service", "Installing Briard ..."},
	{"briard: installing the agent's update script and its task", "Installing Briard ..."},
	{"briard: installing the notification-area icon", "Installing Briard ..."},
	{"briard: adding Briard to the Start menu", "Installing Briard ..."},
	{`briard: adding C:\ProgramData\briard\bin to the system PATH`, "Installing Briard ..."},
	{"briard: installing the WinpkFilter network driver (the network drops for a moment)", network},
	{"briard: registering the briard-ndis service", network},
	{"briard: trying the virtual machine", "Trying Briard's virtual machine ..."},
	{"2027/01/01 10:00:00 install: qemu smoke test: QEMU emulator version 11.1.0", ""},
	{"briard: note: this computer's virtualization (VT-x / AMD-V) is off in its firmware settings", "Trying Briard's virtual machine ..."},
	{"briard: removing the staging directory", "Finishing ..."},
	{"briard: flushing the installed files to disk", "Finishing ..."},
	{"briard: installed; Windows must restart before briard can start", "Finishing ..."},
	{"briard: installed. Restart Windows to finish (Restart, not Shut down): Briard starts by itself afterwards.", "Finishing ..."},
	{"briard: when you log on again, Briard opens in your browser once it is ready.", ""},
}

// What a reinstall over a node on briard's bridge says of its network.
var overABridge = []struct{ line, stage string }{
	{"briard: allowing the VM to reach the backup store (TCP 7791, briard-agent.exe only)", "Installing Briard ..."},
	{"briard: building the network bridge over Ethernet (the network drops for a moment)", network},
	{"briard: the bridge is built; Windows must restart before briard can use it", network},
}

const (
	files   = "Getting Briard's files (this can take a few minutes) ..."
	network = "Connecting Briard to your network (the connection drops for a moment) ..."
)

func TestStepIsTheStageInPlainWords(t *testing.T) {
	at := 0 // the stage shown: a real install never goes back one
	for _, c := range realInstall {
		got := step(c.line)
		if got != c.stage {
			t.Errorf("step(%q) = %q, want %q", c.line, got, c.stage)
			continue
		}
		for i, s := range stages {
			if s.show == got {
				if i < at {
					t.Errorf("step(%q) went back to %q", c.line, got)
				}
				at = i
			}
		}
	}
	for _, c := range overABridge {
		if got := step(c.line); got != c.stage {
			t.Errorf("step(%q) = %q, want %q", c.line, got, c.stage)
		}
	}
	for _, l := range []string{"briard: ", "", "2026/11/09 04:39:22 something new", "briard: a line added later"} {
		if got := step(l); got != "" {
			t.Errorf("step(%q) = %q; a line that names no stage changes nothing", l, got)
		}
	}
}

func TestTheFirstPageNamesBothLicenses(t *testing.T) {
	for _, want := range []string{"open source", "<a href=\"license\">", "WinpkFilter", "you accept <a href=\"driver\">", "drop"} {
		if !strings.Contains(welcome.content, want) {
			t.Errorf("the first page lacks %q: %s", want, welcome.content)
		}
	}
	if !welcome.first || !welcome.links || welcome.running {
		t.Errorf("welcome = %+v", welcome)
	}
}

func TestEndingFollowsTheExitCode(t *testing.T) {
	const log = `C:\Temp\briard-setup.log`
	if p := ending(3010, nil, log); !p.restart || p.failed || p.running || !strings.Contains(p.content, "Restart, not Shut down") {
		t.Errorf("3010: %+v; want the restart page", p)
	}
	if p := ending(0, nil, log); p.restart || p.failed || p.instruction != "Briard is installed" {
		t.Errorf("0: %+v; want installed, closing", p)
	}
	for _, c := range []struct {
		name string
		code int
		tail []string
		why  string
	}{
		{"install.ps1's Die, the error record after it", 1, []string{
			"briard: installing the TAP network driver ...",
			"briard: ERROR: the TAP driver did not install (exit 2)",
			"At C:\\briard-setup-1\\install.ps1:73 char:24",
			"+ CategoryInfo          : OperationStopped",
		}, "The TAP driver did not install (exit 2)."},
		{"this program's own", 1, []string{"briard: unpacking the install ...", "briard: ERROR: stable's manifest: connection refused"},
			"Stable's manifest: connection refused."},
		{"the agent's, install.ps1's Die after it", 1, []string{
			"briard: ERROR: could not reach get.briard.io. Check this computer's internet connection, then run the installer again",
			"briard: ERROR: the install did not finish (the agent said why above)",
			// The rest is PowerShell's, as the rig's log has it.
			"At C:\\briard-setup-1\\install.ps1:73 char:28",
			"+ function Die($m) { Unlock; throw \"briard: ERROR: $m\" }",
			"+                            ~~~~~~~~~~~~~~~~~~~~~~~~~",
			"    + CategoryInfo          : OperationStopped: (briard: ERROR: ...said why above):String) [], RuntimeException",
			"    + FullyQualifiedErrorId : briard: ERROR: the install did not finish (the agent said why above)",
		}, "Could not reach get.briard.io. Check this computer's internet connection, then run the installer again."},
		{"the agent stopped with no words", 1, []string{"briard: ERROR: the install did not finish (the agent said why above)"},
			"The install did not finish (the agent said why above)."},
		{"a refusal said, not thrown", 1618, []string{"briard: another Briard install is already running on this computer: let it finish"},
			"Another Briard install is already running on this computer: let it finish."},
		{"nothing said", 5, []string{"   "}, "The install stopped (exit code 5)."},
	} {
		p := ending(c.code, c.tail, log)
		if !p.failed || p.restart || !strings.HasPrefix(p.content, c.why+"\n\n") || !strings.Contains(p.content, log) {
			t.Errorf("%s: content %q; want %q first and the log named", c.name, p.content, c.why)
		}
		if p.details != strings.Join(c.tail, "\n") {
			t.Errorf("%s: details %q; want the tail", c.name, p.details)
		}
	}
	long := make([]string, 40)
	for i := range long {
		long[i] = "briard: line"
	}
	if p := ending(1, long, log); strings.Count(p.details, "\n") != detailLines-1 {
		t.Errorf("details keep %d lines; want %d", strings.Count(p.details, "\n")+1, detailLines)
	}
}

// The failure page: why first, then the question and the link to the text; a press's outcome is
// said on it. Nothing from the install's own words is read as a link.
func TestFailurePage(t *testing.T) {
	p := failure("The <a href=\"x\">driver</a> did not install.", "", "details")
	if !p.failed || !p.report || !p.links || p.details != "details" || p.instruction != "The install did not finish" {
		t.Errorf("failure = %+v", p)
	}
	if strings.Count(p.content, "<a ") != 1 || !strings.Contains(p.content, `<a href="report">`) || !strings.HasPrefix(p.content, "The (a href=") {
		t.Errorf("content = %q; want the report's link alone", p.content)
	}
	if p := failure("Why.", notSent(errors.New("no such host")), ""); !p.report || !strings.Contains(p.content, "It was not sent: no such host. You can copy it") {
		t.Errorf("a send that failed: %+v", p)
	}
	if p := sent("Why.", "K7QX"); p.report || p.failed || !strings.Contains(p.content, "K7QX") || !strings.Contains(p.content, `<a href="help">`) {
		t.Errorf("sent = %+v", p)
	}
}

func TestReportOfAFailedInstall(t *testing.T) {
	var red reportcard.Redactor
	red.Name("ELENI-PC", "pc")
	out := "briard: release v6.26122911.ca7a8c1 and its install.ps1 verified\r\n"
	for i := range 40 {
		out += fmt.Sprintf("briard: line %d on eleni-pc\r\n", i)
	}
	r := newReport("The driver did not install.", "Adding Briard's network adapter ...", out+"briard: ERROR: the driver did not install\r\n", red)
	if r.Kind != "install" || r.Step != "Adding Briard's network adapter" || r.Release != "v6.26122911.ca7a8c1" || r.OS == "" || r.Contact != "" {
		t.Errorf("report = %+v", r)
	}
	if strings.Contains(strings.ToLower(r.Text), "eleni") || !strings.Contains(r.Text, "line 0 on [pc]") || !strings.Contains(r.Text, "The driver did not install.") {
		t.Errorf("text = %s", r.Text)
	}
	g := glance(r.Text)
	if !strings.Contains(g, "v6.26122911.ca7a8c1") || !strings.HasSuffix(g, "ERROR: the driver did not install") || strings.Contains(g, "line 3 ") {
		t.Errorf("glance = %s", g)
	}

	// What is sent is the file at the press: the person's own changes, and never nothing.
	path := filepath.Join(t.TempDir(), "r.txt")
	if _, err := readReport(path); err == nil {
		t.Error("a report whose file is gone would be sent")
	}
	for _, c := range []struct{ file, want string }{{"\ufeffmy words", "my words"}, {" \r\n", ""}, {strings.Repeat("x", api.ReportTextMax+1), ""}} {
		if err := os.WriteFile(path, []byte(c.file), 0o600); err != nil {
			t.Fatal(err)
		}
		if got, err := readReport(path); got != c.want || (err == nil) != (c.want != "") {
			t.Errorf("readReport = %q, %v; want %q", got, err, c.want)
		}
	}
}
