package host

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"briard.io/agent/nic"
	"briard.io/shared/notify"
)

// bootRead is a stubbed Kernel-Boot read: cold says whether a cold boot is logged, and asked
// counts the queries, which a marked record must never make.
type bootRead struct {
	cold  bool
	err   error
	asked int
	since time.Time
	up    time.Duration
}

func (b *bootRead) read(t time.Time, up time.Duration) (bool, error) {
	b.asked++
	b.since, b.up = t, up
	return b.cold, b.err
}

func TestRestartGate(t *testing.T) {
	built, up := time.Date(2026, 10, 25, 9, 0, 0, 0, time.UTC), 3*time.Hour
	off := nic.Offload{GUID: "{g}", Keyword: "*IPChecksumOffloadIPv4", Value: "3"}
	setup := func(t *testing.T) (Config, string) {
		dir := t.TempDir()
		return Config{AssignmentCache: filepath.Join(dir, "assignment.json")}, filepath.Join(dir, bridgeRecord)
	}
	gate := func(cfg Config, b *bootRead) (bool, *fakeNotifier) {
		n := &fakeNotifier{}
		return cfg.restartGate(context.Background(), b.read, n, func(string, ...any) {}), n
	}

	// An install that tried the guest and saw it run asks for nothing, whatever a record there says.
	t.Run("the guest runs already", func(t *testing.T) {
		cfg, path := setup(t)
		if err := noRestartOwed(path); err != nil {
			t.Fatal(err)
		}
		if b := (&bootRead{}); func() bool { refused, _ := gate(cfg, b); return refused }() || b.asked != 0 {
			t.Error("no record: a restart is asked for")
		}
		if err := keepBuiltBridge(path, off, built, up, false); err != nil {
			t.Fatal(err)
		}
		if err := noRestartOwed(path); err != nil {
			t.Fatal(err)
		}
		if b := (&bootRead{}); func() bool { refused, _ := gate(cfg, b); return refused }() || b.asked != 0 {
			t.Error("an earlier install's record: a restart is asked for")
		}
		if rec, _, _ := readBridgeRecord(path); rec.Offload != off {
			t.Errorf("the card's own settings are gone from the record: %+v", rec)
		}
	})

	// A first install asks at every start until a cold boot, then marks the record and asks nothing.
	t.Run("first install", func(t *testing.T) {
		cfg, path := setup(t)
		if err := keepBuiltBridge(path, off, built, up, false); err != nil {
			t.Fatal(err)
		}
		b := &bootRead{}
		refused, n := gate(cfg, b)
		if !refused || b.asked != 1 || !b.since.Equal(built) || b.up != up {
			t.Fatalf("before the restart: refused=%v asked=%d since=%v up=%v, want refused, one query since the build", refused, b.asked, b.since, b.up)
		}
		if len(n.alerts) != 1 || n.alerts[0].Key != restartAlertKey || n.alerts[0].Kind != notify.Open {
			t.Fatalf("before the restart: alerts %+v, want the restart alert open", n.alerts)
		}
		b.cold = true
		if refused, n = gate(cfg, b); refused || b.asked != 2 {
			t.Fatalf("after the restart: refused=%v asked=%d, want a start after one more query", refused, b.asked)
		}
		if len(n.alerts) != 1 || n.alerts[0].Kind != notify.Resolved {
			t.Fatalf("after the restart: alerts %+v, want the restart alert resolved", n.alerts)
		}
		rec, _, _ := readBridgeRecord(path)
		if !rec.Restarted || rec.Offload != off {
			t.Fatalf("record %+v, want marked with the offload kept", rec)
		}
		// A Windows service restart afterwards: no query at all.
		if refused, _ = gate(cfg, b); refused || b.asked != 2 {
			t.Fatalf("a later start: refused=%v asked=%d, want a start with no query", refused, b.asked)
		}
	})

	// A reinstall over a running node: the install's build finds its record marked and keeps it.
	t.Run("reinstall over a running node", func(t *testing.T) {
		cfg, path := setup(t)
		if err := writeBridgeRecord(path, bridgeRec{Offload: off, Built: built, Restarted: true}); err != nil {
			t.Fatal(err)
		}
		// The bridge is already ours, so BuildBridge changes nothing and reports a zero offload.
		if err := keepBuiltBridge(path, nic.Offload{}, built.Add(time.Hour), up, true); err != nil {
			t.Fatal(err)
		}
		b := &bootRead{}
		if refused, _ := gate(cfg, b); refused || b.asked != 0 {
			t.Fatalf("refused=%v asked=%d, want a start with no query", refused, b.asked)
		}
		if rec, _, _ := readBridgeRecord(path); rec.Offload != off || !rec.Built.Equal(built) {
			t.Fatalf("record %+v, want the first build's offload and time kept", rec)
		}
	})

	// A re-run after a build that failed part-way: the first build turned the offload off, so the
	// re-run reads back "0"; the record keeps the user's own value for uninstall to put back.
	// Another adapter's record is that adapter's, and replaces it.
	t.Run("re-run after a failed build", func(t *testing.T) {
		_, path := setup(t)
		if err := keepBuiltBridge(path, off, built, up, false); err != nil {
			t.Fatal(err)
		}
		readBack := off
		readBack.Value = "0"
		if err := keepBuiltBridge(path, readBack, built.Add(time.Minute), up, false); err != nil {
			t.Fatal(err)
		}
		if rec, _, _ := readBridgeRecord(path); rec.Offload != off || !rec.Built.Equal(built.Add(time.Minute)) {
			t.Fatalf("record %+v, want the first read's offload %+v kept and the re-run's time", rec, off)
		}
		other := nic.Offload{GUID: "{h}", Keyword: off.Keyword, Value: "1"}
		if err := keepBuiltBridge(path, other, built.Add(time.Hour), up, false); err != nil {
			t.Fatal(err)
		}
		if rec, _, _ := readBridgeRecord(path); rec.Offload != other {
			t.Fatalf("record %+v, want the other adapter's %+v", rec, other)
		}
	})

	// A build that failed before there was a bridge, a restart, then the re-run: the restart carried
	// no bridge, so the one the re-run builds owes its own.
	t.Run("a restart between a failed build and its re-run", func(t *testing.T) {
		cfg, path := setup(t)
		if err := keepBuiltBridge(path, off, built, up, false); err != nil {
			t.Fatal(err)
		}
		if refused, _ := gate(cfg, &bootRead{cold: true}); refused {
			t.Fatal("refused after a restart")
		}
		again := built.Add(time.Hour)
		if err := keepBuiltBridge(path, off, again, up, false); err != nil {
			t.Fatal(err)
		}
		b := &bootRead{}
		if refused, _ := gate(cfg, b); !refused || !b.since.Equal(again) {
			t.Fatalf("refused=%v since=%v, want refused until a restart after the re-run", refused, b.since)
		}
	})

	// An uninstall then an install: the record went with the bridge, so the new bridge owes its own
	// restart; the earlier cold boots predate its build and do not count.
	t.Run("uninstall then install", func(t *testing.T) {
		cfg, path := setup(t)
		if err := writeBridgeRecord(path, bridgeRec{Offload: off, Built: built, Restarted: true}); err != nil {
			t.Fatal(err)
		}
		os.Remove(path) // removeNetwork's
		again := built.Add(24 * time.Hour)
		if err := keepBuiltBridge(path, off, again, up, false); err != nil {
			t.Fatal(err)
		}
		b := &bootRead{}
		if refused, _ := gate(cfg, b); !refused || b.asked != 1 || !b.since.Equal(again) {
			t.Fatalf("refused=%v asked=%d since=%v, want refused after one query since the new build", refused, b.asked, b.since)
		}
	})

	// A read that fails proceeds, unmarked, so the next start asks again; and a record no install
	// built (a member swap's first record, or no record at all) asks nothing.
	t.Run("could not tell, and nothing to count", func(t *testing.T) {
		cfg, path := setup(t)
		b := &bootRead{}
		if refused, _ := gate(cfg, b); refused || b.asked != 0 {
			t.Fatalf("no record: refused=%v asked=%d, want a start with no query", refused, b.asked)
		}
		if err := writeBridgeRecord(path, bridgeRec{Offload: off}); err != nil {
			t.Fatal(err)
		}
		if refused, _ := gate(cfg, b); refused || b.asked != 0 {
			t.Fatalf("a record no build wrote: refused=%v asked=%d, want a start with no query", refused, b.asked)
		}
		if err := keepBuiltBridge(path, off, built, up, true); err != nil {
			t.Fatal(err)
		}
		if rec, _, _ := readBridgeRecord(path); !rec.Built.IsZero() {
			t.Fatalf("record %+v: an existing record keeps its count", rec)
		}
		os.Remove(path)
		if err := keepBuiltBridge(path, off, built, up, false); err != nil {
			t.Fatal(err)
		}
		b.err = errors.New("reading when Windows started: the interrupt time reads zero")
		refused, n := gate(cfg, b)
		if refused || b.asked != 1 || len(n.alerts) != 0 {
			t.Fatalf("a failed read: refused=%v asked=%d alerts=%+v, want a start, no alert", refused, b.asked, n.alerts)
		}
		if rec, _, _ := readBridgeRecord(path); rec.Restarted {
			t.Fatal("a failed read marked the record")
		}
	})
}
