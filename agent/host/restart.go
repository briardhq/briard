package host

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"briard.io/agent/nic"
	"briard.io/shared/atomicfile"
	"briard.io/shared/notify"
)

// The restart an install owes, counted, never probed. Two kinds of install owe one: a build of the
// bridge, and an install whose guest cannot run yet because Windows' hypervisor starts only with
// Windows (tryVM). The second is recorded as the first is, with no card's settings beside it.
//
// A Windows bridge carries its TAP member only once the bridge object has been through a boot
// (nic.BuildBridge), and which driver gate closes is not readable. A probe (the guest, an ARP
// through the TAP) needs a bound, and the only bound is "a restart has been done", after which
// there is no second act: the right behaviour then is to launch and report whatever a probe would
// have said. So the gate is the count alone: one cold boot after the install built the bridge,
// seen once and saved on the bridge record, never asked again.
//
// The record is born when an install builds the bridge and goes with it at uninstall, so the
// three cases fall out: a first install asks until a cold boot; a reinstall over a
// running node finds the record marked and asks nothing; an uninstall then an install owes the
// restart again, rightly, since that bridge is new. On Linux there is no record and no gate.

// bridgeRecord is the bridge's record, pet state: the only copy of what this machine's NIC was set
// to before briard changed it, and whether the machine has restarted since the bridge was built.
const bridgeRecord = "bridge.json"

// bridgeRec is bridge.json. Built is zero on a record no install-time build wrote (a member swap's
// first record), which owes nothing. Up is how long Windows had been running at Built, zero when
// the record does not say.
type bridgeRec struct {
	nic.Offload
	Built     time.Time     `json:"built"`
	Up        time.Duration `json:"up"`
	Restarted bool          `json:"restarted"`
}

// readBridgeRecord reads the record at path; ok is false when there is none.
func readBridgeRecord(path string) (rec bridgeRec, ok bool, err error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return bridgeRec{}, false, nil
	}
	if err != nil {
		return bridgeRec{}, false, err
	}
	if err := json.Unmarshal(b, &rec); err != nil {
		return bridgeRec{}, false, fmt.Errorf("reading %s: %w", path, err)
	}
	return rec, true, nil
}

func writeBridgeRecord(path string, rec bridgeRec) error {
	b, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	return atomicfile.Write(path, b, 0o600, 0o700)
}

// keepBuiltBridge is the install's half: the record of a bridge build at built, Windows then up
// for up, carrying the offload it changed (zero when it changed none). stood is whether our bridge
// was there, whole, before the build: then this is a reinstall over the same bridge, and its count
// is kept. Otherwise the build owes a restart of its own, whatever a record says: one left by a
// build that failed before there was a bridge may have seen a restart, and that restart carried no
// bridge. An existing record of the same adapter's offload is kept either way: after a build that
// failed part-way, the re-run can read back the values the first one turned off, and only the
// first read saw the user's own.
func keepBuiltBridge(path string, off nic.Offload, built time.Time, up time.Duration, stood bool) error {
	rec, ok, err := readBridgeRecord(path)
	if err != nil {
		return err
	}
	if !ok || !stood {
		rec.Built, rec.Up, rec.Restarted = built, up, false
	}
	if off != (nic.Offload{}) && rec.GUID != off.GUID {
		rec.Offload = off
	}
	return writeBridgeRecord(path, rec)
}

// noRestartOwed is the install's other answer: it tried, and the node runs as Windows stands. A record
// that was there, a bridge's before it among them, asks for nothing from now on.
func noRestartOwed(path string) error {
	rec, ok, err := readBridgeRecord(path)
	if err != nil || !ok || rec.Restarted {
		return err
	}
	rec.Restarted = true
	return writeBridgeRecord(path, rec)
}

// restartOwed answers the gate from the record: owed when the bridge was built and no cold boot has
// been seen since; seen when this read found one, which the caller saves. A record already marked,
// or one no build wrote, asks nothing.
func restartOwed(rec bridgeRec, coldBoot func(since time.Time, up time.Duration) (bool, error)) (owed, seen bool, err error) {
	if rec.Built.IsZero() || rec.Restarted {
		return false, false, nil
	}
	ok, err := coldBoot(rec.Built, rec.Up)
	if err != nil {
		return false, false, err
	}
	return !ok, ok, nil
}

// restartAlertKey is the gate's alert, open while the restart is owed.
const restartAlertKey = "install-restart"

// restartFix is what the gate says, in the log and the alert. "Restart", by name: a Shut down with
// Fast Startup on is a hibernate, and its power-on is no boot of the bridge.
const restartFix = "Windows has not restarted since briard was installed: restart it (Restart, not Shut down) to finish the install"

// restartGate is the first thing a start asks: true means the restart is still owed, said, and the
// start ends here, cleanly: a stopped Windows service and exit 0, because a non-zero exit is the
// Windows service's recovery restarting it every few seconds, forever. The line is the network
// refusal's own, so `install -wait` ends on it with the reason; the tray reads the clean stop
// instead.
//
// ⚠️ A read that fails proceeds. Refusing on "could not tell" is a node that never starts;
// proceeding on it is a node that may not reach the LAN and says so (the no-LAN-presence alert).
func (cfg Config) restartGate(ctx context.Context, coldBoot func(time.Time, time.Duration) (bool, error), n notify.Notifier, logf func(string, ...any)) bool {
	if cfg.stateDir() == "" {
		return false
	}
	path := filepath.Join(cfg.stateDir(), bridgeRecord)
	rec, ok, err := readBridgeRecord(path)
	if err != nil {
		logf("install: could not read the bridge record (%v); starting without confirming the restart", err)
		return false
	}
	if !ok {
		return false
	}
	owed, seen, err := restartOwed(rec, coldBoot)
	switch {
	case err != nil:
		logf("install: could not confirm Windows restarted since the install (%v); starting anyway", err)
	case owed:
		logf("network: refused: %s", restartFix)
		fireAlert(ctx, n, logf, notify.Alert{Key: restartAlertKey, Kind: notify.Open, Severity: notify.Critical,
			Title: "Briard: restart Windows to finish the install", Body: restartFix + "."})
		return true
	case seen:
		logf("install: Windows has restarted since the install")
		rec.Restarted = true
		if err := writeBridgeRecord(path, rec); err != nil {
			logf("install: could not save that the restart was seen (%v); it is asked again at the next start", err)
		}
		fireAlert(ctx, n, logf, notify.Alert{Key: restartAlertKey, Kind: notify.Resolved,
			Title: "Briard: the install is finished", Body: "Windows has restarted since briard was installed."})
	}
	return false
}

// ExitRestartRequired is what `briard-agent install` exits with when the install owes the restart:
// Windows' ERROR_SUCCESS_REBOOT_REQUIRED, the code an installer's caller -- the Store among them --
// reads as "installed; restart to finish".
const ExitRestartRequired = 3010

// InstallOwesRestart is the install's last question, and an update run's first: does the bridge the
// install kept still owe the restart the first start refuses without? The gate's own answer, asked
// of the same record; a read that fails says no, as the gate proceeds on one. Always no on Linux,
// which keeps no such record.
func InstallOwesRestart() bool {
	rec, ok, err := readBridgeRecord(filepath.Join(stateDir, bridgeRecord))
	if err != nil || !ok {
		return false
	}
	owed, _, err := restartOwed(rec, coldBootSince)
	return err == nil && owed
}
