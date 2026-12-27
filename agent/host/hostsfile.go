package host

// The household's names, on the machine Briard runs on. Every other device finds `briard.local`
// and each app's name over mDNS; this machine is told them in its own hosts file, so opening the
// dashboard here never depends on how this machine resolves names. A private network's DNS
// (Tailscale's, on Windows) takes every name for itself, `.local` included, and Windows then asks
// mDNS for none of them. The hosts file is read before either.
//
// Unconditional: a private network can be set up any day after the install, and a file that is
// always right needs no check of the resolver to decide on. Every line of ours carries hostsMark,
// and a write replaces those lines and nothing else, so the rest of the file stays its owner's.
//
// Written on what this node changes (an address, an app), and looked at every hostsEvery for what
// something else did to it. Not every cycle: people edit this file by hand, some programs rewrite
// it whole, and on Windows every change makes the DNS client read it again.

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"briard.io/shared/atomicfile"
	"briard.io/shared/routes"
)

// hostsMark ends every line of ours: it says whose the line is, to a person and to the next write.
const hostsMark = "# written by Briard"

// hostsEvery is how often the file is looked at for a change this node did not make.
const hostsEvery = 5 * time.Minute

// hostsFile keeps our lines in the hosts file. Machinery like beat; nil-safe. Ticked by the
// observe loop only; err is behind the mutex because the doctor reads it off the loop.
type hostsFile struct {
	path string
	want string    // our lines as last written
	next time.Time // when to look at the file again

	mu  sync.Mutex
	err error // why the last write failed; nil when the file holds our lines
}

// localNames is every `.local` name this node answers for itself and its apps, the dashboard's
// first. The casa names are public DNS's; an unnamed flock answers to none.
func (cfg Config) localNames() []string {
	own := routes.FlockHostName(cfg.FlockName)
	if own == "" {
		return nil
	}
	names := []string{routes.BareFlockHostName, own}
	for _, s := range cfg.Apps {
		for _, n := range routes.HostNames(cfg.FlockName, s.Name) {
			if strings.HasSuffix(n, ".local") {
				names = append(names, n)
			}
		}
	}
	return names
}

// tick writes our lines when what they say changed, and when hostsEvery has passed puts back what
// something else changed. An address this node does not hold (not serving, a read that failed)
// changes nothing: the last one is still the best this machine knows. A write that fails is logged
// once, kept for the doctor, and tried again at the next look.
func (h *hostsFile) tick(cfg Config, vip vipAnswer, now time.Time, logf func(string, ...any)) {
	if h == nil {
		return
	}
	addr, names := wantVIPRoute(vip.cidr, vip.err), cfg.localNames()
	if addr == "" || len(names) == 0 {
		return
	}
	lines := make([]string, 0, len(names))
	for _, n := range names {
		lines = append(lines, addr+" "+n+" "+hostsMark)
	}
	want := strings.Join(lines, "\n")
	ours := want != h.want
	if !ours && now.Before(h.next) {
		return
	}
	h.want, h.next = want, now.Add(hostsEvery)
	changed, err := putHostsLines(h.path, lines)
	last := h.failure()
	h.mu.Lock()
	h.err = err
	h.mu.Unlock()
	switch {
	case err != nil:
		if last == nil || last.Error() != err.Error() {
			logf("hosts: could not write this node's names: %v -- this machine opens them only if its own resolver finds them", err)
		}
	case changed && ours:
		logf("hosts: %d names at %s written to %s", len(names), addr, h.path)
	case changed:
		logf("hosts: something else changed this node's names in %s; put back", h.path)
	}
}

// failure is why the last write failed, nil when it did not.
func (h *hostsFile) failure() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.err
}

// putHostsLines makes lines the only lines of ours in the hosts file, none when lines is empty, and
// reports whether that took a write. The file is read just before, and a link is followed, so what
// is replaced is the file and never the link to it.
func putHostsLines(path string, lines []string) (bool, error) {
	if p, err := filepath.EvalSymlinks(path); err == nil {
		path = p
	}
	was, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}
	if bytes.IndexByte(was, 0) >= 0 {
		return false, fmt.Errorf("%s is not plain text", path) // saved as UTF-16, which no resolver reads
	}
	is := withHostsLines(was, lines)
	if bytes.Equal(was, is) {
		return false, nil
	}
	mode := os.FileMode(0o644)
	if fi, err := os.Stat(path); err == nil {
		mode = fi.Mode().Perm()
	}
	// More than once: on Windows a program reading the file, an antivirus among them, refuses the
	// rename over it for that moment.
	for range 5 {
		if err = atomicfile.Write(path, is, mode, 0o755); err == nil {
			return true, nil
		}
		time.Sleep(20 * time.Millisecond)
	}
	return false, err
}

// withHostsLines is the file with lines in place of ours: where ours were, or at its end.
func withHostsLines(was []byte, lines []string) []byte {
	eol := "\n"
	if runtime.GOOS == "windows" {
		eol = "\r\n"
	}
	var before, after strings.Builder
	out := &before
	for _, l := range strings.SplitAfter(string(was), "\n") {
		if strings.HasSuffix(strings.TrimSpace(l), hostsMark) {
			out = &after
			continue
		}
		out.WriteString(l)
	}
	if len(lines) > 0 && before.Len() > 0 && !strings.HasSuffix(before.String(), "\n") {
		before.WriteString(eol)
	}
	for _, l := range lines {
		before.WriteString(l + eol)
	}
	return []byte(before.String() + after.String())
}
