package host

import (
	"context"
	"encoding/json"
	"time"

	"briard.io/agent/guestagent"
	"briard.io/agent/guestagent/deadman"
	"briard.io/agent/guestagent/outbox"
	"briard.io/agent/hass"
	"briard.io/shared/notify"
)

// The guest's outbox (agent/guestagent/outbox): what something in the guest has to tell the
// household, spooled there, and delivered from here, the side with the alert store and the
// endpoints. The guest rings when a message arrives; the host takes at the ring and at the start
// of a session, the one time a message may have waited for a host that was away. Nothing asks on
// a timer. A take's messages are acknowledged by the next take, so a reply lost on the way is
// taken again: delivery is at least once.
//
// The guest runs the household's containers, so what it sends is held to what it may say: an
// alert, one-off (an event; a condition it opened would stay open if it died), within a size; the
// deadman's episode, whose words are the host's (hostUnreachableAlert); and the report of a run
// the host started in the guest's background (the backup, the recorder check, the files tick),
// which the host acts on as it decides. An event under the key of a host condition hides that
// condition the way the dashboard's Dismiss does, which the guest may already do; it resolves
// nothing and stops no delivery.

// outboxEvery is the most often a ring is answered at once; a ring sooner is taken at the next
// cycle.
const outboxEvery = time.Second

// outboxMaxPayload is the largest message delivered.
const outboxMaxPayload = 16 << 10

// outboxTaker is the slice of the guest the outbox costs: a take, and the restore a recorder
// check's report may name.
type outboxTaker interface {
	OutboxTake(ctx context.Context, done []string) ([]outbox.Message, error)
	SupportsOutbox() bool
	Rings() <-chan struct{}
	recorderRestorer
}

// outboxCollector is whether a take is owed, what the last one handed over (to acknowledge),
// and when it ran; and the schedulers of the runs whose reports a take hands over.
type outboxCollector struct {
	owed bool
	done []string
	last time.Time

	backup   *backupScheduler
	recorder *dbChecker
	files    *filesTickScheduler
}

// rang answers a ring: a take now, or at the next cycle when one ran within outboxEvery.
func (cfg Config) rang(ctx context.Context, g outboxTaker, c *outboxCollector, now time.Time, n notify.Notifier, logf func(string, ...any)) {
	c.owed = true
	if now.Sub(c.last) >= outboxEvery {
		cfg.takeOutbox(ctx, g, c, now, n, logf)
	}
}

// takeOutbox takes, when a take is owed, and delivers what it hands over. A take that fails
// stays owed; one that handed something over owes the next, which acknowledges it.
func (cfg Config) takeOutbox(ctx context.Context, g outboxTaker, c *outboxCollector, now time.Time, n notify.Notifier, logf func(string, ...any)) {
	if !c.owed {
		return
	}
	if !g.SupportsOutbox() {
		c.owed = false
		return
	}
	c.last = now
	sctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	ms, err := g.OutboxTake(sctx, c.done)
	cancel()
	if err != nil {
		logf("outbox: could not take: %v", err)
		return
	}
	c.done, c.owed = nil, len(ms) > 0
	for _, m := range ms {
		cfg.deliver(ctx, g, c, m, now, n, logf)
		c.done = append(c.done, m.ID)
	}
}

// deliver delivers one message, or logs why not: either way it is handled, and acknowledged.
func (cfg Config) deliver(ctx context.Context, g outboxTaker, c *outboxCollector, m outbox.Message, now time.Time, n notify.Notifier, logf func(string, ...any)) {
	switch m.Kind {
	case outbox.KindAlert:
		if len(m.Payload) > outboxMaxPayload {
			logf("outbox: refused %s: %d bytes", m.ID, len(m.Payload))
			return
		}
		var a notify.Alert
		if err := json.Unmarshal(m.Payload, &a); err != nil {
			logf("outbox: refused %s: %v", m.ID, err)
			return
		}
		if a.Kind != notify.Event || a.Key == "" || a.Title == "" {
			logf("outbox: refused %s: an alert from the guest is an event with a key and a title (kind %q, key %q)", m.ID, a.Kind, a.Key)
			return
		}
		logf("outbox: the guest raised %s: %s", a.Key, a.Title)
		fireAlert(ctx, n, logf, a)
	case outbox.KindDeadmanEpisode:
		var ep deadman.LastEpisode
		if err := json.Unmarshal(m.Payload, &ep); err != nil {
			logf("outbox: refused %s: %v", m.ID, err)
			return
		}
		if ep.Since.IsZero() || ep.Until.Before(ep.Since) {
			logf("outbox: refused %s: an episode runs from a time to one no earlier (%s to %s)", m.ID, ep.Since, ep.Until)
			return
		}
		logf("outbox: the guest's deadman reports this agent unreachable from %s to %s, %d reboot(s)", ep.Since.Format(time.RFC3339), ep.Until.Format(time.RFC3339), ep.Reboots)
		fireAlert(ctx, n, logf, hostUnreachableAlert(cfg.Node, ep))
	case outbox.KindBackupReport:
		var rep guestagent.BackupReport
		if err := json.Unmarshal(m.Payload, &rep); err != nil {
			logf("outbox: refused %s: %v", m.ID, err)
			return
		}
		cfg.backupReported(ctx, c.backup, rep, n, logf)
	case outbox.KindRecorderReport:
		var rep hass.DBReport
		if err := json.Unmarshal(m.Payload, &rep); err != nil {
			logf("outbox: refused %s: %v", m.ID, err)
			return
		}
		cfg.recorderReported(ctx, g, c.recorder, rep, n, logf)
	case outbox.KindFilesTickReport:
		var rep guestagent.FilesTickReport
		if err := json.Unmarshal(m.Payload, &rep); err != nil {
			logf("outbox: refused %s: %v", m.ID, err)
			return
		}
		cfg.filesTickReported(ctx, c.files, rep, now, n, logf)
	default:
		logf("outbox: refused %s: no kind %q", m.ID, m.Kind)
	}
}
