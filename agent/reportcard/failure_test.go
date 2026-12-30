package reportcard

import (
	"strings"
	"testing"
	"unicode/utf8"

	"briard.io/shared/api"
)

// testRedactor knows a made-up machine, so a test reads the same on any.
func testRedactor() Redactor {
	var r Redactor
	r.Name("ELENI-PC", "pc")
	r.Name("eleni", "account")
	r.Name("brave-elf", "home")
	r.Name("briard-node-427b40", "node")
	return r
}

// Each row is a thing a report must not carry, in a line a node really writes, and what is left.
// The last ones are what must stay: without them a report says nothing.
func TestCleanTakesOutWhatNamesTheHome(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{`2026-12-30T17:07:21+02:00 eleni-pc briard-agent[7]: up`, `2026-12-30T17:07:21+02:00 [pc] briard-agent[7]: up`},
		{`could not write C:\Users\Eleni\Documents\Briard Backup`, `could not write C:\Users\[account]\Documents\Briard Backup`},
		{`could not write C:\Users\nikos.k\x: nikos.k is not allowed`, `could not write C:\Users\[account]\x: [account] is not allowed`},
		{`backup folder /home/maria/briard-backup`, `backup folder /home/[account]/briard-backup`},
		{`mdns answering for briard-brave-elf.local, brave-elf.briard.casa`, `mdns answering for briard-[home].local, [home].briard.casa`},
		{`status node=briard-node-427b40 role=anchor`, `status node=[node] role=anchor`},
		{`INSTALL_USER_SID=S-1-5-21-1004336348-1177238915-682003330-1001`, `INSTALL_USER_SID=[sid]`},
		{`casa: claimed x.briard.casa for eleni.p+home@example.gr -- a link`, `casa: claimed x.briard.casa for [email] -- a link`},
		{`the uplink is d8:3a:dd:12:34:56`, `the uplink is d8:3a:dd:xx:xx:xx`},
		{`PhysicalAddress D8-3A-DD-12-34-56`, `PhysicalAddress D8-3A-DD-xx:xx:xx`},
		{`fe80::da3a:ddff:fe12:3456 on eth2`, `fe80::da3a:ddff:fexx:xxxx on eth2`},
		{`open http://192.168.1.5/?code=0a1b2c3d now`, `open http://192.168.1.5/?code=[left out] now`},
		{`GET http://eleni:hunter2@192.168.1.9/x`, `GET http://[login]@192.168.1.9/x`},
		{`lstat /var/lib/briard/files/navidrome/music/Our Wedding.mp3: input/output error`, `lstat /var/lib/briard/files/navidrome/[file]: input/output error`},
		{`lstat /run/briard/backup/files/files/tax 2026.pdf: gone`, `lstat /run/briard/backup/files/files/[file]: gone`},
		{`csum failed root 5 (path: files/x/Our Wedding (1).mp3)`, `csum failed root 5 (path: [file])`},
		{`run-briard-files\x2dview-Audiobookshelf-books.mount: Deactivated`, `run-briard-files\x2dview-[file] Deactivated`},
		{`the VM did not start; console: [ 12.500000] briard-home-assistant-app[91]: light.bedroom_eleni is on | [ 13.1] systemd[1]: Failed`,
			`the VM did not start; console: [briard-home-assistant-app's own log] | [ 13.1] systemd[1]: Failed`},

		{`Main process exited, code=exited, status=1/FAILURE`, `Main process exited, code=exited, status=1/FAILURE`},
		{`getty@tty1.service and drbd-services@r0.target`, `getty@tty1.service and drbd-services@r0.target`},
		{`ghcr.io/x/y@sha256:0a7163e7211c1ce4f8c617642dae6a26`, `ghcr.io/x/y@sha256:0a7163e7211c1ce4f8c617642dae6a26`},
		{`192.168.1.5 does not answer on 192.168.1.0/24`, `192.168.1.5 does not answer on 192.168.1.0/24`},
		{`took /var/lib/briard/data/.snapshots/navidrome-clock-20261230T165711Z`, `took /var/lib/briard/data/.snapshots/navidrome-clock-20261230T165711Z`},
		{`helenism and brave-elfin are other words`, `helenism and brave-elfin are other words`},
	} {
		got := testRedactor().Clean(tc.in)
		if got != tc.want {
			t.Errorf("Clean(%q)\n got %q\nwant %q", tc.in, got, tc.want)
		}
		if again := testRedactor().Clean(got); again != got {
			t.Errorf("Clean is not settled: %q became %q", got, again)
		}
	}
}

// A name every other machine has says nothing about this one, and replacing it would take words out
// of the report that matter.
func TestCommonNamesStay(t *testing.T) {
	r := Redactor{}
	for _, v := range []string{"ubuntu", "root", "Administrator", "x", "", "  "} {
		r.Name(v, "account")
	}
	const in = "system: Ubuntu 24.04, root, Administrator, x"
	if got := r.Clean(in); got != in {
		t.Errorf("Clean = %q, want it untouched", got)
	}
}

func TestNamesInAnyScriptAreWholeWords(t *testing.T) {
	r := Redactor{}
	r.Name("Ελένη", "account")
	if got, want := r.Clean("η ΕΛΈΝΗ, Ελένης"), "η [account], Ελένης"; got != want {
		t.Errorf("Clean = %q, want %q", got, want)
	}
}

const console = "guest | [    1.234567] btrfs: device fsid ok\n" +
	"guest | \x1b[0;32m[  OK  ]\x1b[0m Started briard-files-pod.service\n" +
	"guest | \n" +
	"guest | [   20.000001] systemd[1]: Starting briard-mealie-app.service...\n" +
	"guest | [   21.000001] briard-mealie-app[77]: Grandma's soup was saved\n" +
	"guest | [   21.500001] briard-mealie-app[77]:\n" +
	"guest | under a line of its own, Grandma\n" +
	"guest | a second line of the same message, about Grandma\n" +
	"guest |          Starting Name Service Cache Daemon\n" +
	"guest | [   22.000001] python3[78]: Grandma again\n" +
	"guest | [   23.000001] briard-guest-agent[9]: converge: done\n"

// What an app writes on the console stays home, its broken-off lines with it; what the system and
// our own programs write is the report.
func TestAnAppsOwnLogStaysHome(t *testing.T) {
	got := FailureText(nil, []Section{{"console", console, 10_000}}, Redactor{})
	if strings.Contains(got, "Grandma") {
		t.Errorf("an app's own words are in the report:\n%s", got)
	}
	for _, want := range []string{"btrfs: device fsid ok", "[  OK  ] Started briard-files-pod", "Starting briard-mealie-app", "Name Service Cache", "converge: done"} {
		if !strings.Contains(got, want) {
			t.Errorf("the report lost %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "\x1b") {
		t.Error("terminal codes are in the report")
	}
}

// A quiet node writes its status every few seconds; the report keeps the ends of a run, so the lines
// before it are still in reach of the section's bound.
func TestStatusRunsAreShortened(t *testing.T) {
	var in strings.Builder
	in.WriteString("host  | the update began\n")
	for i := range 500 {
		in.WriteString("host  | status node=n healthy=true n=" + strings.Repeat("i", i%7) + "\n")
	}
	in.WriteString("host  | status node=n healthy=false LAST\nhost  | it failed\n")
	got := FailureText(nil, []Section{{"agent", in.String(), 100_000}}, Redactor{})
	if n := strings.Count(got, "status node="); n != 2 {
		t.Errorf("%d status lines kept, want the first and the last", n)
	}
	for _, want := range []string{"the update began", "LAST", "it failed"} {
		if !strings.Contains(got, want) {
			t.Errorf("the report lost %q", want)
		}
	}
}

// The text never passes the wire's bound, keeps a log's end, and is cut between lines and between
// characters.
func TestFailureTextIsBounded(t *testing.T) {
	long := strings.Repeat("γραμμή με λίγα λόγια\n", 20_000) + "the end\n"
	got := FailureText([]Field{{"what", "it broke"}, {"empty", ""}}, []Section{{"log", long, 50_000}}, Redactor{})
	if len(got) > 51_000 || !strings.HasSuffix(got, "the end\n") || !strings.Contains(got, "(earlier lines left out)\nγραμμή") {
		t.Errorf("a section's bound: %d bytes, starting %.120q", len(got), got)
	}
	if !strings.HasPrefix(got, "what:     it broke\n\n----") {
		t.Errorf("header = %.60q", got)
	}
	for n := range 4 {
		got = FailureText([]Field{{"what", strings.Repeat("x", n)}}, []Section{{"log", long, 1 << 20}}, Redactor{})
		if len(got) > api.ReportTextMax || !utf8.ValidString(got) {
			t.Errorf("the whole: %d bytes, valid %v", len(got), utf8.ValidString(got))
		}
	}
}

func TestMachineFieldsNameTheSystem(t *testing.T) {
	got := FailureText(MachineFields(t.TempDir()), nil, Redactor{})
	for _, want := range []string{"system:", "memory:", "disk:"} {
		if !strings.Contains(got, want) {
			t.Errorf("no %s line in %q", want, got)
		}
	}
}
