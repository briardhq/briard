package host

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"briard.io/shared/model"
)

// lines joins with this OS's line ending, as the writer does.
func lines(ls ...string) string {
	eol := "\n"
	if runtime.GOOS == "windows" {
		eol = "\r\n"
	}
	return strings.Join(ls, eol) + eol
}

// Only our lines are ever replaced, wherever they are and whatever became of them; every other byte
// is the file's owner's.
func TestWithHostsLinesTouchesOnlyOurs(t *testing.T) {
	const a, b = "10.0.0.5 briard.local " + hostsMark, "10.0.0.5 briard-files.local " + hostsMark
	for _, c := range []struct {
		name, was string
		put       []string
		want      string
	}{
		{"an empty file", "", []string{a}, lines(a)},
		{"at the end", lines("127.0.0.1 localhost"), []string{a, b}, lines("127.0.0.1 localhost", a, b)},
		{"after a last line with no ending", "127.0.0.1 localhost", []string{a}, lines("127.0.0.1 localhost", a)},
		{"where ours were", lines("1.1.1.1 x", "10.0.0.9 briard.local "+hostsMark, "2.2.2.2 y"), []string{a}, lines("1.1.1.1 x", a, "2.2.2.2 y")},
		{"ours split up, one commented out", lines("# 10.0.0.5 briard.local "+hostsMark, "1.1.1.1 x", b), []string{a, b}, lines(a, b, "1.1.1.1 x")},
		{"a person's own line for the name stays", lines("10.0.0.7 briard.local"), []string{a}, lines("10.0.0.7 briard.local", a)},
		{"taken out", lines("1.1.1.1 x", a, b, "2.2.2.2 y"), nil, lines("1.1.1.1 x", "2.2.2.2 y")},
		{"nothing of ours to take out", "1.1.1.1 x", nil, "1.1.1.1 x"},
		{"other line endings are kept", "1.1.1.1 x\r\n2.2.2.2 y\n", []string{a}, "1.1.1.1 x\r\n2.2.2.2 y\n" + lines(a)},
	} {
		got := string(withHostsLines([]byte(c.was), c.put))
		if got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
		if again := string(withHostsLines([]byte(got), c.put)); again != got {
			t.Errorf("%s: a second write changed it: %q", c.name, again)
		}
	}
}

// Written at once on what this node changes, looked at only every hostsEvery for what anything else
// did, and left alone by a node that holds no address.
func TestHostsFileTick(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hosts")
	if err := os.WriteFile(path, []byte("127.0.0.1 localhost\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	read := func() string { b, _ := os.ReadFile(path); return string(b) }
	h := &hostsFile{path: path}
	cfg := Config{FlockName: "brave-elf"}
	now := time.Now()
	held := vipAnswer{cidr: "192.168.1.50/24"}

	h.tick(cfg, vipAnswer{}, now, t.Logf)
	h.tick(cfg, vipAnswer{cidr: held.cidr, err: errors.New("channel down")}, now, t.Logf)
	h.tick(Config{}, held, now, t.Logf)
	if strings.Contains(read(), hostsMark) {
		t.Fatalf("a node with no address or no name wrote %q", read())
	}

	h.tick(cfg, held, now, t.Logf)
	for _, n := range []string{"briard.local", "briard-brave-elf.local"} {
		if !strings.Contains(read(), "192.168.1.50 "+n+" "+hostsMark) {
			t.Fatalf("%s is not in %q", n, read())
		}
	}

	// An app, then a moved address: each at once.
	cfg.Apps = []model.AppSpec{{Name: "files"}}
	h.tick(cfg, held, now, t.Logf)
	if s := read(); !strings.Contains(s, " briard-files.local ") || !strings.Contains(s, " briard-brave-elf-files.local ") || strings.Contains(s, "briard.casa") {
		t.Fatalf("with an app: %q", s)
	}
	h.tick(cfg, vipAnswer{cidr: "192.168.1.77/24"}, now, t.Logf)
	if s := read(); strings.Contains(s, "192.168.1.50") || strings.Count(s, "192.168.1.77 ") != 4 {
		t.Fatalf("after a move: %q", s)
	}
	held.cidr = "192.168.1.77/24"
	ours := read()

	// Something else's change waits for the next look, and an address lost changes nothing.
	if err := os.WriteFile(path, []byte("127.0.0.1 localhost\n9.9.9.9 mine\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	h.tick(cfg, held, now.Add(hostsEvery-time.Second), t.Logf)
	h.tick(cfg, vipAnswer{}, now.Add(hostsEvery), t.Logf)
	if strings.Contains(read(), hostsMark) {
		t.Fatalf("put back before the next look: %q", read())
	}
	h.tick(cfg, held, now.Add(hostsEvery), t.Logf)
	if s := read(); !strings.Contains(s, "9.9.9.9 mine") || strings.Count(s, hostsMark) != strings.Count(ours, hostsMark) {
		t.Fatalf("put back as %q", s)
	}
}

// A file that cannot be written is said once and kept for the doctor, and a later look that
// succeeds clears it. A link is followed: what is replaced is the file, never the link.
func TestHostsFileRefusedThenWritten(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "hosts")
	if err := os.WriteFile(path, []byte("1\x00.\x00"), 0o644); err != nil { // UTF-16
		t.Fatal(err)
	}
	logged := 0
	logf := func(string, ...any) { logged++ }
	h := &hostsFile{path: path}
	cfg, held, now := Config{FlockName: "brave-elf"}, vipAnswer{cidr: "192.168.1.50/24"}, time.Now()
	h.tick(cfg, held, now, logf)
	h.tick(cfg, held, now.Add(hostsEvery), logf)
	if h.failure() == nil || logged != 1 {
		t.Fatalf("failure = %v, logged %d times, want one line", h.failure(), logged)
	}

	target := filepath.Join(dir, "target")
	if err := os.WriteFile(target, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Skipf("no links here: %v", err)
	}
	h.tick(cfg, held, now.Add(2*hostsEvery), logf)
	if h.failure() != nil {
		t.Fatalf("still failing: %v", h.failure())
	}
	if l, err := os.Readlink(path); err != nil || l != target {
		t.Fatalf("the link was replaced (%q, %v)", l, err)
	}
	fi, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	// Windows has no mode to keep: every writable file reads 0666 there.
	if runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600 {
		t.Fatalf("the file's mode changed: %v", fi.Mode())
	}
}
