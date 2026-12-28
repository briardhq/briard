package host

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func testRoots(t *testing.T) installRoots {
	d := t.TempDir()
	return installRoots{prefix: filepath.Join(d, "opt"), state: filepath.Join(d, "var"), run: filepath.Join(d, "run"),
		unitDir: filepath.Join(d, "units"), cliLink: filepath.Join(d, "bin", "briard")}
}

// A reinstall over a node keeps what the household changed with `briard config set`: a backup
// turned off stays off rather than coming back on in the default folder, and a static address
// stays rather than going back to DHCP. The environment still wins over the old file, and nothing
// else in it is carried: a setting the old install's environment gave is gone unless this one
// gives it again.
func TestReinstallKeepsWhatConfigSetChanged(t *testing.T) {
	t.Setenv("SUDO_USER", "")
	r := testRoots(t)
	if err := os.MkdirAll(r.prefix, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(r.prefix, "config.env")
	reinstall := func(old string) string {
		t.Helper()
		if err := os.WriteFile(path, []byte(old), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := r.writeConfig(context.Background(), r.bundleLines("/w"), quiet); err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	got := reinstall("GUEST_IMAGE=/old\nCPU=qemu64\n VIP_ADDR = 192.168.1.50/24\nBACKUP_DIR=\n")
	for _, want := range []string{"\nVIP_ADDR=192.168.1.50/24\n", "\nBACKUP_DIR=\n", "\nGUEST_IMAGE=" + filepath.Join(r.prefix, "guest-image", "nixos.qcow2") + "\n"} {
		if !strings.Contains(got, want) {
			t.Errorf("config.env lacks %q:\n%s", want, got)
		}
	}
	for _, not := range []string{"CPU=", "GUEST_IMAGE=/old"} {
		if strings.Contains(got, "\n"+not) {
			t.Errorf("config.env carries %q over:\n%s", not, got)
		}
	}
	if n := strings.Count(got, "\nBACKUP_DIR="); n != 1 {
		t.Errorf("config.env has %d BACKUP_DIR lines:\n%s", n, got)
	}
	// A disk `briard storage move` put elsewhere stays where it is: a reinstall naming the folder
	// it lays disks in would start the node on a disk that is not there. One not moved is where
	// this install lays it.
	got = reinstall("DATA_DISK=/mnt/big/Briard/data.img\nSTATE_DISK=" + r.stateDisk() + "\n")
	for _, want := range []string{"\nDATA_DISK=/mnt/big/Briard/data.img\n", "\nSTATE_DISK=" + r.stateDisk() + "\n"} {
		if !strings.Contains(got, want) {
			t.Errorf("config.env lacks %q:\n%s", want, got)
		}
	}
	for _, k := range []string{"DATA_DISK", "STATE_DISK"} {
		if n := strings.Count(got, "\n"+k+"="); n != 1 {
			t.Errorf("config.env has %d %s lines:\n%s", n, k, got)
		}
	}

	t.Setenv("BRIARD_VIP_ADDR", "10.0.0.9/24")
	t.Setenv("BRIARD_BACKUP_DIR", "/mnt/nas")
	got = reinstall("VIP_ADDR=192.168.1.50/24\nBACKUP_DIR=\n")
	for _, want := range []string{"\nVIP_ADDR=10.0.0.9/24\n", "\nBACKUP_DIR=/mnt/nas\n"} {
		if !strings.Contains(got, want) {
			t.Errorf("the environment did not win: config.env lacks %q:\n%s", want, got)
		}
	}
	for _, k := range []string{"VIP_ADDR", "BACKUP_DIR"} {
		if n := strings.Count(got, "\n"+k+"="); n != 1 {
			t.Errorf("config.env has %d %s lines:\n%s", n, k, got)
		}
	}
}

// The closing ends on the agent's refusal, in its words, whatever else the journal holds.
func TestInstallWaitReadsTheRefusal(t *testing.T) {
	j := []byte("starting\nnetwork: refused: the guest was handed this host's own address\nprimary=true healthy=true\n")
	if got := refusedLine(j); got != "the guest was handed this host's own address" {
		t.Errorf("refusedLine = %q", got)
	}
	if got := refusedLine([]byte("primary=true healthy=true\n")); got != "" {
		t.Errorf("refusedLine on a healthy journal = %q", got)
	}
}

// The install makes the disks on a first install only: no config.env and no identity in the
// state directory. An install over a node -- config.env there, or only the identity an
// uninstall kept the data of -- makes none, so a disk it finds missing is the start's refusal,
// never a blank one. A fill that fails is the install's failure, and undo takes back what it made.
func TestFillEarlyOnlyOnAFirstInstall(t *testing.T) {
	t.Setenv("BRIARD_DATA_SIZE", "1G")
	notFirst := map[string]func(r installRoots) error{
		"config.env there": func(r installRoots) error {
			return os.WriteFile(filepath.Join(r.prefix, "config.env"), nil, 0o600)
		},
		"an identity kept": func(r installRoots) error {
			return os.WriteFile(filepath.Join(r.state, nodeIDName), []byte("n1\n"), 0o600)
		},
	}
	for name, mark := range notFirst {
		r := testRoots(t)
		for _, d := range []string{r.prefix, r.state} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		if err := mark(r); err != nil {
			t.Fatal(err)
		}
		if e := r.fillEarly(t.Logf); e != nil {
			e.undo()
			t.Errorf("%s: the install started a fill", name)
		}
		for _, p := range []string{r.dataDisk(), r.stateDisk()} {
			if _, err := os.Lstat(p); err == nil {
				t.Errorf("%s: %s was made", name, p)
			}
		}
	}

	r := testRoots(t)
	if err := os.MkdirAll(r.state, 0o755); err != nil {
		t.Fatal(err)
	}
	e := r.fillEarly(t.Logf)
	if e == nil {
		t.Fatal("a first install made no disks")
	}
	if err := e.wait(); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{r.dataDisk(), r.stateDisk()} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("a first install did not make %s: %v", p, err)
		}
	}
	e.undo()
	for _, p := range []string{r.dataDisk(), r.stateDisk()} {
		if _, err := os.Lstat(p); err == nil {
			t.Errorf("undo left %s", p)
		}
	}

	// An install that fails once config.env is written keeps them: run again, it is an install over
	// a node, and makes none.
	r = testRoots(t)
	if err := os.MkdirAll(r.state, 0o755); err != nil {
		t.Fatal(err)
	}
	e = r.fillEarly(t.Logf)
	if err := r.writeConfig(context.Background(), "", t.Logf); err != nil {
		t.Fatal(err)
	}
	e.undo()
	for _, p := range []string{r.dataDisk(), r.stateDisk()} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("undo took %s from under the config.env that names it: %v", p, err)
		}
	}
	if again := r.fillEarly(t.Logf); again != nil {
		t.Error("the install run again started a fill")
	}

	// A fill that fails is the install's failure: a size nobody can read refuses.
	t.Setenv("BRIARD_DATA_SIZE", "4.5 gigs")
	r = testRoots(t)
	if err := os.MkdirAll(r.state, 0o755); err != nil {
		t.Fatal(err)
	}
	e = r.fillEarly(t.Logf)
	if err := e.wait(); err == nil {
		t.Error("a fill that failed did not fail the install")
	}
	e.undo()
}
