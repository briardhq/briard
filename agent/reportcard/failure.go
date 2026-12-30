package reportcard

import (
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"briard.io/shared/api"
)

// The text of a failure report (api.Report): what a person is shown, and what is sent if they press
// Send. One plain text, made here for the agent, the installer and Briard Setup alike: a header, then
// the logs that say what happened.
//
// It is redacted as it is made, not as it is sent, so the text shown is the text that goes. What
// must never be in it: an app's data, the name of a household's file, a secret, an email address, and
// any name or id of the home. Addresses on the home network stay, since most failures are the
// network's and those say nothing outside it.

// Field is one line of the header; an empty value prints nothing.
type Field struct{ Name, Value string }

// Section is one log under its own heading. Only its last Max bytes are kept: a log's end is what
// says why.
type Section struct {
	Name, Text string
	Max        int
}

// MachineFields are the header lines every report carries about the machine itself. dir is where the
// install lives, whose free space is the one that matters.
func MachineFields(dir string) []Field {
	fs := []Field{{"system", OSName()}}
	if mb := MemTotalMB(); mb > 0 {
		fs = append(fs, Field{"memory", fmt.Sprintf("%s, %s free", gbOf(mb), gbOf(MemAvailableMB()))})
	}
	if mb := DiskFreeMB(dir); mb > 0 {
		fs = append(fs, Field{"disk", gbOf(mb) + " free"})
	}
	return fs
}

// FailureText is the whole text, redacted, within api.ReportTextMax.
func FailureText(head []Field, secs []Section, red Redactor) string {
	var b strings.Builder
	for _, f := range head {
		if v := strings.TrimSpace(f.Value); v != "" {
			fmt.Fprintf(&b, "%-9s %s\n", f.Name+":", v)
		}
	}
	for _, s := range secs {
		text := tail(speaking(s.Text), s.Max)
		if text == "" {
			text = "(nothing)\n"
		}
		fmt.Fprintf(&b, "\n---- %s ----\n%s", s.Name, text)
	}
	out := red.Clean(b.String())
	if len(out) > api.ReportTextMax {
		out = out[:api.ReportTextMax]
		for !utf8.ValidString(out[max(0, len(out)-utf8.UTFMax):]) {
			out = out[:len(out)-1]
		}
	}
	return out
}

// tail keeps the last n bytes of text, from the start of a line, saying when it cut.
func tail(text string, n int) string {
	if len(text) <= n {
		return text
	}
	text = text[len(text)-n:]
	if _, rest, ok := strings.Cut(text, "\n"); ok {
		text = rest
	}
	return "(earlier lines left out)\n" + text
}

// terminal matches a terminal's control sequences, which the VM's console carries around its
// coloured lines.
var terminal = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]`)

// consoleLine is a line of the VM's console written by a program: the seconds since boot, who, its
// pid, and what it said. The prefix is `briard logs`'s own.
var consoleLine = regexp.MustCompile(`^(?:guest \| )?\[ *\d+\.\d+\] ([^\s\[\]:]+)\[\d+\]:(?: |$)`)

// consoleStatus is a line of the console that belongs to no program: the kernel's, and what the
// system says about its own units as it starts and stops.
var consoleStatus = regexp.MustCompile(`^(?:guest \| )?(?:\[ *\d+\.\d+\] |\[[^\]]{4,8}\] |\s+(?:Starting|Stopping|Mounting|Unmounting|Activating|Deactivating|Expecting) )`)

// ours are the programs in the VM whose own words may go in a report. Everything else that speaks
// there is an app, and what an app logs is the household's: the names of its files, its devices and
// its people.
var ours = regexp.MustCompile(`^(?:systemd|systemd-[\w-]+|podman|dhcpcd|drbd[\w-]*|lvm|mount|umount|userborn|nsncd|network-addresses-[\w-]+|make-initrd-ng|briard-(?:guest-agent|bin-exec|deadman|stage|apps|state-scratch|vip[\w-]*|[\w-]+-pod|[\w-]+-image))$`)

// statusLine is the agent's lines about the node, written by the clock and nearly always the
// same: a run of them says nothing its first and last do not.
var statusLine = regexp.MustCompile(`\b(?:status node=|files tier: cap=)`)

// maxLine is where a line is cut: podman writes an image's every label on one.
const maxLine = 1000

// speaking is a log's text without what a report has no use for or no right to: terminal codes and
// control characters, blank lines, the middle of a run of status lines, and what the apps said on
// the VM's console.
func speaking(text string) string {
	var b strings.Builder
	var held string // the newest status line of a run, not written yet
	inRun, drop := false, false
	put := func(l string) { b.WriteString(l); b.WriteByte('\n') }
	for line := range strings.Lines(terminal.ReplaceAllString(text, "")) {
		line = strings.TrimRightFunc(strings.Map(func(r rune) rune {
			if r == '\t' || unicode.IsPrint(r) {
				return r
			}
			return -1
		}, strings.ToValidUTF8(line, "?")), unicode.IsSpace)
		if strings.TrimSpace(strings.TrimPrefix(line, "guest |")) == "" {
			continue
		}
		if len(line) > maxLine {
			line = strings.ToValidUTF8(line[:maxLine], "") + " ..."
		}
		// A line the console broke off its first one carries no name, so it goes the way that one did.
		if m := consoleLine.FindStringSubmatch(line); m != nil {
			drop = !ours.MatchString(m[1])
		} else if consoleStatus.MatchString(line) || !strings.HasPrefix(line, "guest | ") {
			drop = false
		}
		if drop {
			continue
		}
		if statusLine.MatchString(line) {
			if inRun {
				held = line
				continue
			}
			inRun = true
		} else {
			if held != "" {
				put(held)
			}
			inRun, held = false, ""
		}
		put(line)
	}
	if held != "" {
		put(held)
	}
	return b.String()
}

// Redactor takes what names this machine, its people and its home out of a text.
type Redactor struct{ names []named }

type named struct{ value, as string }

// Name adds a value this machine knows about itself, replaced by [as] wherever it stands as a word.
// A value too short or too common to name anybody is left alone: a PC called "ubuntu" would take the
// system's own name out of the report, and says nothing about whose it is.
func (r *Redactor) Name(value, as string) {
	value = strings.TrimSpace(value)
	if utf8.RuneCountInString(value) < 2 || slices.Contains(commonNames, strings.ToLower(value)) {
		return
	}
	for _, n := range r.names {
		if strings.EqualFold(n.value, value) {
			return
		}
	}
	r.names = append(r.names, named{value, as})
}

var commonNames = []string{"root", "admin", "administrator", "system", "user", "guest", "public", "default", "home", "host",
	"localhost", "briard", "linux", "windows", "ubuntu", "debian", "fedora", "arch", "nixos", "desktop", "laptop", "server", "pc", "vm", "agent"}

// NewRedactor knows this machine's name and the accounts on it. The caller adds what only it knows
// (the home's name and ids) with Name.
func NewRedactor() Redactor {
	var r Redactor
	host, _ := os.Hostname()
	r.Name(host, "pc")
	if short, _, ok := strings.Cut(host, "."); ok {
		r.Name(short, "pc")
	}
	for _, v := range []string{"SUDO_USER", "USER", "LOGNAME", "USERNAME"} {
		r.Name(os.Getenv(v), "account")
	}
	r.Name(os.Getenv("COMPUTERNAME"), "pc")
	for _, a := range localAccounts() {
		r.Name(a, "account")
	}
	return r
}

// The forms that name somebody whatever machine this is.
var (
	accountHome = regexp.MustCompile(`(?i)(?:[a-z]:|\\\?)?(?:\\+|/)Users(?:\\+|/)([^\\/:*?"'<>|\r\n]+)(?:\\|/)|/home/([^\s/:"'|]+)`)
	patterns    = []struct {
		re *regexp.Regexp
		as string
	}{
		{regexp.MustCompile(`S-1-(?:5-21|12-1)(?:-\d+)+`), "[sid]"},
		{regexp.MustCompile(`://[^\s/@:]+:[^\s/@]+@`), "://[login]@"},
		{regexp.MustCompile(`(?i)\b(token|password|secret)=[^\s&"']+`), "$1=[left out]"},
		{regexp.MustCompile(`\?code=\w+`), "?code=[left out]"}, // the dashboard's one-time link
		// The half of a hardware address that is one device's own; the maker's half stays.
		{regexp.MustCompile(`(?i)\b((?:[0-9a-f]{2}[:-]){3})(?:[0-9a-f]{2}[:-]){2}[0-9a-f]{2}\b`), "${1}xx:xx:xx"},
		{regexp.MustCompile(`(?i)ff:fe[0-9a-f]{2}:[0-9a-f]{1,4}`), "ff:fexx:xxxx"},
		// A household's file, wherever an error quotes one: past the app's own folder on the data
		// volume, on the Files page's view of it, and in btrfs's own complaint about a bad one.
		{regexp.MustCompile(`((?:/var/lib/briard|/run/briard/backup)/(?:data|files|cache|unversioned)/(?:\.snapshots/)?\w[\w.-]*/)[^"':|\n]+`), "${1}[file]"},
		{regexp.MustCompile(`(/run/briard/files-view/)[^"':|\n]+`), "${1}[file]"},
		{regexp.MustCompile(`(run-briard-files\\x2dview-)\S+`), "${1}[file]"},
		{regexp.MustCompile(`\(path: [^\n]*\)`), "(path: [file])"},
	}
	// consoleQuote is a line of the VM's console quoted inside another, as an alert quotes the last
	// ones, separated by bars.
	consoleQuote = regexp.MustCompile(`\[ *\d+\.\d+\] ([^\s\[\]:]+)\[\d+\]: [^|\n]*`)
	email        = regexp.MustCompile(`(?i)[\w.+-]+@(?:[\w-]+\.)+([a-z]{2,})\b`)
	units        = strings.Fields(".service .socket .target .mount .timer .device .slice .scope .path")
)

// Clean is text without any of them. Running it on its own output changes nothing.
func (r Redactor) Clean(text string) string {
	for _, p := range patterns {
		text = p.re.ReplaceAllString(text, p.as)
	}
	text = consoleQuote.ReplaceAllStringFunc(text, func(m string) string {
		who := consoleQuote.FindStringSubmatch(m)[1]
		if ours.MatchString(who) {
			return m
		}
		return "[" + who + "'s own log] "
	})
	text = email.ReplaceAllStringFunc(text, func(m string) string {
		if slices.Contains(units, strings.ToLower(m[strings.LastIndexByte(m, '.'):])) {
			return m // getty@tty1.service
		}
		return "[email]"
	})
	// An account a path gives away is a name wherever else it stands.
	names := Redactor{names: slices.Clone(r.names)}
	for _, m := range accountHome.FindAllStringSubmatch(text, -1) {
		names.Name(m[1]+m[2], "account")
	}
	// The longest first, so that a name inside another does not leave the rest of it behind.
	slices.SortStableFunc(names.names, func(a, b named) int { return len(b.value) - len(a.value) })
	for _, n := range names.names {
		text = replaceWord(text, n.value, "["+n.as+"]")
	}
	return text
}

// replaceWord replaces value wherever it stands as a word, whatever its case. Letters and digits of
// any script bound a word, which regexp's \b does not know.
func replaceWord(text, value, with string) string {
	word := func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }
	var b strings.Builder
	last := 0
	for _, at := range regexp.MustCompile(`(?i)`+regexp.QuoteMeta(value)).FindAllStringIndex(text, -1) {
		before, _ := utf8.DecodeLastRuneInString(text[:at[0]])
		after, _ := utf8.DecodeRuneInString(text[at[1]:])
		if at[0] > 0 && word(before) || at[1] < len(text) && word(after) {
			continue
		}
		b.WriteString(text[last:at[0]])
		b.WriteString(with)
		last = at[1]
	}
	b.WriteString(text[last:])
	return b.String()
}
