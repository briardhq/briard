package host

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"time"

	"briard.io/agent/guestagent"
	"briard.io/agent/platform"
	"briard.io/shared/atomicfile"
)

// tether (briard.io/tether) serves a Zigbee stick plugged into this machine over the network, and
// is how one reaches Home Assistant in the VM. It is a program of its own, with its own release
// and its own system service: the agent restarts itself at every update, and a radio served from
// inside it would drop each time. A release of briard carries tether's binary beside the agent;
// the agent has it install itself and writes its config, and is otherwise not in its way.

// tetherInstall is where tether lives on this host, and the two things asked of it.
type tetherInstall struct {
	shipped   string // the binary this release carries, moved by the self-update's swap
	note      string // which one the agent installed last
	installed string // where tether's own install puts the binary its OS service runs
	config    string // the file tether reads

	verb    func(ctx context.Context, verb string) error // `briard-tether <verb>`, of the shipped one
	restart func(ctx context.Context, logf func(string, ...any)) error
}

// tetherInstalling is the note while an install is under way. An install cut short leaves it, and
// the next start runs the install again, which tether makes safe to repeat.
const tetherInstalling = "installing"

// tetherBound bounds one run. On Windows tether's install may fetch the driver of the adapter it
// finds from Windows Update, which takes about a minute.
const tetherBound = 5 * time.Minute

// tetherAt is the tether of the briard installed under prefix, whose release files are in base.
func tetherAt(prefix, base string) tetherInstall {
	t := tetherInstall{
		shipped:   filepath.Join(base, tetherExe),
		note:      filepath.Join(base, "tether.installed"),
		installed: tetherInstalledPath(prefix),
		config:    tetherConfigPath(),
	}
	t.verb = func(ctx context.Context, verb string) error { return run(ctx, t.shipped, verb) }
	t.restart = func(ctx context.Context, logf func(string, ...any)) error {
		if err := platform.StopService(ctx, tetherUnit, 0, logf); err != nil {
			return err
		}
		return platform.StartService(ctx, tetherUnit)
	}
	return t
}

// startTether brings the tether on this machine to the one this release carries, at every start of
// the agent and beside its loop. Its failure is a line in the log and the next start's to retry:
// the household's apps do not wait on a radio.
func (cfg Config) startTether(ctx context.Context, logf func(string, ...any)) {
	keys := cfg.tetherKeys()
	if keys == nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, tetherBound)
	defer cancel()
	if err := tetherAt(prefixDir, cfg.layout().Base).converge(ctx, keys, logf); err != nil && ctx.Err() != context.Canceled {
		logf("tether: %v; the next start of the agent tries again", err)
	}
}

// tetherKeys is what the agent decides in tether's config: tether serves this host's VM and nobody
// else. nil means this host has no network of ours for tether to serve on.
//
// The advert carries the host's address on the system subnet, the address Home Assistant then
// keeps: it is drawn once and stays, where the host's address on the LAN is a lease, and under
// macvtap one the VM cannot reach. It names this one machine rather than the flock on purpose, as
// the stick is in this one machine.
//
// Where the VM is behind a link of its own, serving on that link alone is the whole restriction. On
// a bridge the LAN arrives by the same interface, so the system subnet is also all that is let in.
//
// Under briard-ndis the VM comes to this host's own node IP and to nothing else, so listening there alone
// is the restriction. No interface is named: the address is on Windows' loopback, and the advert is for
// the household's cards, where the VM hears it.
func (cfg Config) tetherKeys() map[string]any {
	if cfg.net != nil && cfg.net.Ndis {
		if cfg.hostNodeIP() == "" {
			return nil
		}
		return map[string]any{"interface": nil, "allow": nil, "advertise_address": cfg.hostNodeIP(),
			"listen": net.JoinHostPort(cfg.hostNodeIP(), guestagent.TetherPort)}
	}
	keys := map[string]any{"interface": cfg.WitnessTap, "allow": nil, "advertise_address": cfg.hostNodeIP()}
	if cfg.net != nil && cfg.net.Bridge {
		subnet, err := netip.ParsePrefix(cfg.SystemCIDR)
		if err != nil {
			return nil
		}
		keys["interface"], keys["allow"] = cfg.net.Parent, []string{subnet.Masked().String()}
	}
	if keys["interface"] == "" || keys["advertise_address"] == "" {
		return nil
	}
	return keys
}

// converge installs the shipped tether when it is not the one installed last, and restarts the
// installed one when its config changed. Nearly every start finds neither and does nothing: a
// restart costs Home Assistant its radio for some seconds.
//
// The note is what tells the agent's own tether from the household's. One that is there with no
// note was installed by somebody else, and stays theirs, config included. One that is noted and no
// longer there was removed by somebody, and stays removed until briard is installed again (forget).
func (t tetherInstall) converge(ctx context.Context, keys map[string]any, logf func(string, ...any)) error {
	b, err := os.ReadFile(t.shipped)
	if errors.Is(err, fs.ErrNotExist) {
		return nil // laid down from a directory that carried none
	} else if err != nil {
		return err
	}
	sum := sha256.Sum256(b)
	ours := hex.EncodeToString(sum[:])
	n, err := os.ReadFile(t.note)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	note := strings.TrimSpace(string(n))
	there, err := t.there()
	if err != nil {
		return err
	}
	switch {
	case note == "" && there:
		logf("tether: %s was not installed by briard; leaving it and its config alone", t.installed)
		return nil
	case note != "" && note != tetherInstalling && !there:
		logf("tether: it was removed from this machine; installing briard again brings it back")
		return nil
	}
	if note == ours {
		changed, err := t.writeConfig(keys)
		if err != nil || !changed {
			return err
		}
		logf("tether: its config changed; restarting it")
		return t.restart(ctx, logf)
	}
	if err := atomicfile.Write(t.note, []byte(tetherInstalling+"\n"), 0o644, 0o755); err != nil {
		return err
	}
	changed, err := t.writeConfig(keys)
	if err != nil {
		return err
	}
	logf("tether: installing the one this release carries")
	if err := t.verb(ctx, "install"); err != nil {
		return err
	}
	// The install leaves a tether that already runs these bytes alone, so one that was there may
	// still be on the config it started with.
	if there && (changed || note == tetherInstalling) {
		if err := t.restart(ctx, logf); err != nil {
			return err
		}
	}
	return atomicfile.Write(t.note, []byte(ours+"\n"), 0o644, 0o755)
}

// there reports whether a tether is installed on this machine, whoever installed it. An error is
// neither answer: "gone" and "could not tell" must not read alike.
func (t tetherInstall) there() (bool, error) {
	_, err := os.Lstat(t.installed)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

// writeConfig puts the agent's keys in tether's config file and reports whether any was not there
// already. Every other key stays, because two of them are answers only a person has: which of two
// sticks (device), and what a stick tether does not know is (radio). A file that says what it
// should is left as somebody wrote it. A nil key is one taken out. A file that is no JSON object is
// one tether refuses to start on, and is replaced.
func (t tetherInstall) writeConfig(keys map[string]any) (bool, error) {
	old, err := os.ReadFile(t.config)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}
	all := map[string]any{}
	if json.Unmarshal(old, &all) != nil || all == nil {
		all = map[string]any{}
	}
	changed := false
	for k, v := range keys {
		have, ok := all[k]
		if v == nil {
			delete(all, k)
			changed = changed || ok
			continue
		}
		a, _ := json.Marshal(have)
		b, _ := json.Marshal(v)
		changed = changed || string(a) != string(b)
		all[k] = v
	}
	if !changed {
		return false, nil
	}
	b, err := json.MarshalIndent(all, "", "  ")
	if err != nil {
		return false, err
	}
	return true, atomicfile.Write(t.config, append(b, '\n'), 0o644, 0o755)
}

// forget is the install's part: a briard installed again over a tether somebody removed brings
// tether back, so the note of the removed one goes.
func (t tetherInstall) forget() error {
	if there, err := t.there(); err != nil || there {
		return err
	}
	if err := os.Remove(t.note); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// remove is the uninstall's part: the tether briard installed goes, with its config. One briard has
// no note of installing is the household's.
func (t tetherInstall) remove(ctx context.Context, logf func(string, ...any)) error {
	if _, err := os.Lstat(t.note); errors.Is(err, fs.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	if err := t.verb(ctx, "uninstall"); err != nil {
		return fmt.Errorf("removing tether: %w", err)
	}
	if err := os.Remove(t.config); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	os.Remove(filepath.Dir(t.config)) // only when nothing else is in it
	if err := os.Remove(t.note); err != nil {
		return err
	}
	logf("removed tether and its config")
	return nil
}
