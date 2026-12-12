package host

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"briard.io/agent/guestagent"
	"briard.io/agent/guestagent/deadman"
	"briard.io/agent/guestagent/outbox"
	"briard.io/agent/hass"
	"briard.io/shared/notify"
)

// fakeOutbox is a guest's outbox: msgs until a take acknowledges them; takes records each take's
// acknowledgement; fail fails the takes while set; restored, the restores a report led to.
type fakeOutbox struct {
	msgs     []outbox.Message
	takes    [][]string
	fail     error
	old      bool
	restored []string
}

func (f *fakeOutbox) HassDBRestore(_ context.Context, member string) error {
	f.restored = append(f.restored, member)
	return nil
}

func (f *fakeOutbox) OutboxTake(_ context.Context, done []string) ([]outbox.Message, error) {
	f.takes = append(f.takes, done)
	if f.fail != nil {
		return nil, f.fail
	}
	f.msgs = slices.DeleteFunc(f.msgs, func(m outbox.Message) bool { return slices.Contains(done, m.ID) })
	return slices.Clone(f.msgs), nil
}
func (f *fakeOutbox) SupportsOutbox() bool   { return !f.old }
func (f *fakeOutbox) Rings() <-chan struct{} { return nil }

func message(t *testing.T, id, kind string, payload any) outbox.Message {
	t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	return outbox.Message{ID: id, Kind: kind, Payload: raw}
}

func guestEvent(key, title string) notify.Alert {
	return notify.Alert{Key: key, Kind: notify.Event, Severity: notify.Warning, Title: title, Body: "b"}
}

// The host takes at the start, at a ring, and once more to acknowledge what a take handed over;
// never on a timer, and never twice for one message unless its acknowledgement was lost.
func TestTheOutboxIsTakenWhenOwedAndAcknowledged(t *testing.T) {
	cfg, n := Config{Node: "n1"}, &fakeNotifier{}
	g := &fakeOutbox{msgs: []outbox.Message{message(t, "1.json", outbox.KindAlert, guestEvent("docker-reconcile", "one"))}}
	c := &outboxCollector{owed: true} // the start of a session
	at := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	cfg.takeOutbox(context.Background(), g, c, at, n, t.Logf)
	if len(g.takes) != 1 || len(n.alerts) != 1 || n.alerts[0].Title != "one" {
		t.Fatalf("the start's take: takes %v, alerts %v; want one take delivering one", g.takes, n.alerts)
	}
	cfg.takeOutbox(context.Background(), g, c, at.Add(5*time.Second), n, t.Logf)
	if len(g.takes) != 2 || !slices.Equal(g.takes[1], []string{"1.json"}) {
		t.Fatalf("takes %v: the next cycle does not acknowledge what the first handed over", g.takes)
	}
	if len(n.alerts) != 1 {
		t.Fatalf("alerts %v: an acknowledged message was delivered again", n.alerts)
	}
	for i := range 3 {
		cfg.takeOutbox(context.Background(), g, c, at.Add(time.Duration(10+5*i)*time.Second), n, t.Logf)
	}
	if len(g.takes) != 2 {
		t.Fatalf("takes %d: an empty outbox is asked on a timer", len(g.takes))
	}

	// A ring is taken at once.
	g.msgs = append(g.msgs, message(t, "2.json", outbox.KindAlert, guestEvent("k", "two")))
	ring := at.Add(time.Minute)
	cfg.rang(context.Background(), g, c, ring, n, t.Logf)
	if len(g.takes) != 3 || len(n.alerts) != 2 {
		t.Fatalf("takes %d, alerts %d: a ring was not taken at once", len(g.takes), len(n.alerts))
	}
	// A ring within outboxEvery of a take waits for the next cycle.
	g.msgs = append(g.msgs, message(t, "3.json", outbox.KindAlert, guestEvent("k", "three")))
	cfg.rang(context.Background(), g, c, ring.Add(outboxEvery/2), n, t.Logf)
	if len(g.takes) != 3 {
		t.Fatalf("takes %d: a ring right after a take was taken at once", len(g.takes))
	}
	cfg.takeOutbox(context.Background(), g, c, ring.Add(5*time.Second), n, t.Logf)
	if len(g.takes) != 4 || len(n.alerts) != 3 || n.alerts[2].Title != "three" {
		t.Fatalf("takes %d, alerts %v: the ring held for the cycle was not taken there", len(g.takes), n.alerts)
	}

	// A take that fails stays owed, and keeps what it had to acknowledge.
	g.fail = errors.New("channel down")
	cfg.takeOutbox(context.Background(), g, c, ring.Add(10*time.Second), n, t.Logf)
	g.fail = nil
	cfg.takeOutbox(context.Background(), g, c, ring.Add(15*time.Second), n, t.Logf)
	if len(g.takes) != 6 || !slices.Equal(g.takes[5], []string{"3.json"}) {
		t.Fatalf("takes %v: a failed take was not tried again with its acknowledgement", g.takes)
	}
	if len(n.alerts) != 3 || len(g.msgs) != 0 {
		t.Fatalf("alerts %d, left %v", len(n.alerts), g.msgs)
	}
}

// What the guest may say: an alert that is an event, with a key and a title, within a size.
// Everything else is refused, and acknowledged all the same, so it is not handed over again.
func TestOnlyAnEventFromTheGuestIsDelivered(t *testing.T) {
	cfg, n := Config{Node: "n1"}, &fakeNotifier{}
	open := guestEvent("files-storage-short", "open")
	open.Kind = notify.Open
	resolved := guestEvent("files-storage-short", "resolved")
	resolved.Kind = notify.Resolved
	big := guestEvent("k", "big")
	big.Body = strings.Repeat("x", outboxMaxPayload)
	g := &fakeOutbox{msgs: []outbox.Message{
		message(t, "1.json", outbox.KindAlert, open),
		message(t, "2.json", outbox.KindAlert, resolved),
		message(t, "3.json", outbox.KindAlert, guestEvent("", "no key")),
		message(t, "4.json", outbox.KindAlert, guestEvent("k", "")),
		message(t, "5.json", outbox.KindAlert, big),
		message(t, "6.json", "backup.report", map[string]string{"x": "y"}),
		{ID: "7.json", Kind: outbox.KindAlert, Payload: json.RawMessage(`"not an alert"`)},
		message(t, "8.json", outbox.KindAlert, guestEvent("docker-reconcile", "delivered")),
	}}
	c := &outboxCollector{owed: true}
	at := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	cfg.takeOutbox(context.Background(), g, c, at, n, t.Logf)
	if len(n.alerts) != 1 || n.alerts[0].Title != "delivered" {
		t.Fatalf("delivered %v; want only the event", n.alerts)
	}
	cfg.takeOutbox(context.Background(), g, c, at.Add(5*time.Second), n, t.Logf)
	if len(g.msgs) != 0 {
		t.Fatalf("left %v: a refused message is handed over again", g.msgs)
	}
}

// The guest reports, the host alerts. A stretch the guest spent without the host agent reaches
// the owner as one event in the host's words, saying how long and what the guest did; an
// episode that does not parse, or that ends before it starts, raises nothing.
func TestTheDeadmansEpisodeIsTheHostsAlert(t *testing.T) {
	cfg, n := Config{Node: "n1"}, &fakeNotifier{}
	since := time.Date(2026, 10, 7, 3, 0, 0, 0, time.UTC)
	g := &fakeOutbox{msgs: []outbox.Message{
		message(t, "1.json", outbox.KindDeadmanEpisode, deadman.LastEpisode{Since: since, Until: since.Add(47 * time.Minute), Reboots: 2}),
		message(t, "2.json", outbox.KindDeadmanEpisode, deadman.LastEpisode{Since: since, Until: since.Add(-time.Minute)}),
		message(t, "3.json", outbox.KindDeadmanEpisode, deadman.LastEpisode{Until: since}),
		{ID: "4.json", Kind: outbox.KindDeadmanEpisode, Payload: json.RawMessage(`"not an episode"`)},
	}}
	c := &outboxCollector{owed: true}
	at := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	cfg.takeOutbox(context.Background(), g, c, at, n, t.Logf)
	if len(n.alerts) != 1 {
		t.Fatalf("delivered %+v; want the one good episode", n.alerts)
	}
	al := n.alerts[0]
	if al.Key != "host-unreachable" || al.Kind != notify.Event || al.Severity != notify.Warning {
		t.Errorf("alert = %+v, want the host-unreachable warning event", al)
	}
	for _, want := range []string{"n1", "47m", "restarted itself 2 times"} {
		if !strings.Contains(al.Body, want) {
			t.Errorf("body does not say %q: %q", want, al.Body)
		}
	}
	cfg.takeOutbox(context.Background(), g, c, at.Add(5*time.Second), n, t.Logf)
	if len(g.msgs) != 0 || len(n.alerts) != 1 {
		t.Fatalf("left %v, alerts %d: an episode is told once, a refused one is not handed over again", g.msgs, len(n.alerts))
	}
}

// A guest with no outbox is not asked.
func TestAGuestWithNoOutboxIsNotAsked(t *testing.T) {
	cfg, n, g := Config{Node: "n1"}, &fakeNotifier{}, &fakeOutbox{old: true}
	c := &outboxCollector{owed: true}
	cfg.takeOutbox(context.Background(), g, c, time.Now(), n, t.Logf)
	cfg.rang(context.Background(), g, c, time.Now().Add(time.Minute), n, t.Logf)
	if len(g.takes) != 0 || c.owed {
		t.Fatalf("takes %d, owed %t: an older guest was asked", len(g.takes), c.owed)
	}
}

// A run's report goes to the scheduler that started it: the backup's is the night it started, the
// recorder check's is acted on (its restore asked for), the files tick's ends the wait for it. A
// report the guest spooled for an earlier session is tonight's all the same, and one handed over
// again (its acknowledgement lost) is not recorded twice.
func TestARunsReportReachesItsScheduler(t *testing.T) {
	cfg, _, b := backupRig(t)
	cfg.Node = "n1"
	n := &fakeNotifier{}
	started := tonightAt("02:04")
	b.waiting = started
	u := &filesTickScheduler{waiting: true}
	c := &outboxCollector{owed: true, backup: b, recorder: &dbChecker{loc: time.UTC}, files: u}
	night := message(t, "1.json", outbox.KindBackupReport, guestagent.BackupReport{Snapshot: "abc", Files: 3, Started: started})
	g := &fakeOutbox{msgs: []outbox.Message{
		night,
		message(t, "2.json", outbox.KindRecorderReport, hass.DBReport{Verdict: hass.VerdictCorrupt, Candidate: "/m", CandidateAt: started}),
		message(t, "3.json", outbox.KindFilesTickReport, guestagent.FilesTickReport{At: started}),
		{ID: "4.json", Kind: outbox.KindBackupReport, Payload: json.RawMessage(`"not a report"`)},
	}}
	cfg.takeOutbox(context.Background(), g, c, started.Add(time.Hour), n, t.Logf)
	nights := cfg.readBackupRecord().Nights
	if len(nights) != 1 || !nights[0].At.Equal(started) || nights[0].Snapshot != "abc" || !b.waiting.IsZero() {
		t.Fatalf("nights %+v, waiting %v: the backup's report is not the night it started", nights, b.waiting)
	}
	if !slices.Equal(g.restored, []string{"/m"}) {
		t.Fatalf("restored %v: the recorder check's report was not acted on", g.restored)
	}
	if u.waiting {
		t.Fatal("the files tick's report did not end the wait for it")
	}

	// The same report again, its acknowledgement lost to a host restart (a fresh collector has
	// nothing to acknowledge); and one from a run an earlier session started, with this one awaiting
	// nothing.
	later := started.Add(24 * time.Hour)
	g.msgs = []outbox.Message{night, message(t, "5.json", outbox.KindBackupReport, guestagent.BackupReport{Snapshot: "def", Started: later})}
	c = &outboxCollector{owed: true, backup: b, recorder: c.recorder, files: u}
	cfg.takeOutbox(context.Background(), g, c, later.Add(time.Hour), n, t.Logf)
	nights = cfg.readBackupRecord().Nights
	if len(nights) != 2 || !nights[0].At.Equal(later) || nights[0].Snapshot != "def" {
		t.Fatalf("nights %+v: want the later run once, and the first night not twice", nights)
	}
}
