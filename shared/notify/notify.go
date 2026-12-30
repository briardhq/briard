// Package notify is the north-bound alerting seam: the one signal that leaves the home.
//
// The host agent raises every alert through a Notifier -- the degraded-redundancy warning
// ("you've lost your backup node, one failure from an outage") derived from the DRBD/quorum
// state it already reads, and the rest -- and its alert store records each one before pushing
// it out of the household (to ntfy when a topic is configured). Delivery is behind this seam so
// it is swappable: the cloud delivers through the same Notifier (ntfy to the operator, SMTP to
// the household), and the agent code does not change with the channel.
package notify

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// Kind is what an alert does to the state of the thing its Key names. A key is either a
// condition (something with state: its alerts are Open and Resolved) or an event (something that
// happens: its alerts are all Event) -- never both, so a reader that keeps the latest alert per
// key can never mistake an event for the end of a condition.
type Kind string

const (
	Open     Kind = "open"     // starts a condition, or restates it with a different title
	Resolved Kind = "resolved" // ends a condition
	Event    Kind = "event"    // happened; changes no state
)

// Severity is how loud an alert is: on the alert rather than the key, because one key can span
// two (reduced redundancy is a warning; no second copy is critical). A Resolved has none. It
// decides whether an alert asks for the household: Warning and above needs attention (the
// dashboard's tile, the tray's count) until it resolves or is dismissed (Attention); Info is
// history only and interrupts nobody. A warning here is one the household should see, as in any
// alerting system, not a log line's warning that nobody reads.
type Severity string

const (
	Info     Severity = "info"     // nothing to do; said so the household knows it happened; history only
	Warning  Severity = "warning"  // the household should see it: degraded, at risk, or theirs to act on
	Critical Severity = "critical" // not serving, or one step from losing data; act now
)

// Alert is one record about a key: what it did to that key's state, how loud, and the words
// the owner reads. Key is `<name>[:<instance>]` (`redundancy`, `upgrade-rolled-back:os`);
// the name is the row every display, test and support conversation refers to -- titles
// carry node names and get reworded, keys do not.
type Alert struct {
	Key      string   `json:"key"`
	Kind     Kind     `json:"kind"`
	Severity Severity `json:"severity,omitempty"`
	Title    string   `json:"title"`
	Body     string   `json:"body"`
}

// Record is one alert as a node's alert store keeps it: the alert, and when it was written. The
// host writes the store; `briard alerts` and the dashboard's pushed copy read the same shape.
//
// Dismissed is the household's "I have seen this": the record leaves Attention, stays in the
// history, and a condition stays open. It belongs to the record, not the key, so the key's next
// record -- the event again, the condition reopened or changed -- asks again.
//
// Report names the node's failure record of it, for an alert that says something briard was doing
// failed: what the household can read and choose to send us. "" for every other alert.
type Record struct {
	Alert
	At        time.Time `json:"at"`
	Dismissed bool      `json:"dismissed,omitempty"`
	Report    string    `json:"report,omitempty"`
}

// OpenNow is what is wrong right now: the latest record of every key whose latest record is an
// Open, in the order they opened. Derived from the records, never stored beside them.
func OpenNow(recs []Record) []Record {
	latest := map[string]int{}
	for i, r := range recs {
		latest[r.Key] = i
	}
	var open []Record
	for i, r := range recs {
		if latest[r.Key] == i && r.Kind == Open {
			open = append(open, r)
		}
	}
	return open
}

// Attention is what the household is asked to look at: the latest record of every key that is
// an Open or an Event at Warning or above and not dismissed, in the order they were written. An
// Event stays until it is dismissed or its key records again: it has nothing to resolve.
func Attention(recs []Record) []Record {
	latest := map[string]int{}
	for i, r := range recs {
		latest[r.Key] = i
	}
	var out []Record
	for i, r := range recs {
		if latest[r.Key] == i && (r.Kind == Open || r.Kind == Event) &&
			(r.Severity == Warning || r.Severity == Critical) && !r.Dismissed {
			out = append(out, r)
		}
	}
	return out
}

// Notifier delivers an Alert out of the home. Implementations here: Ntfy (zero-setup push),
// SMTP (email), Tee (fan-out) and Nop; the host agent's alert store is one too, recording each
// alert before it pushes. Delivery is best-effort: a failed Notify is logged by the caller,
// never fatal.
type Notifier interface {
	Notify(ctx context.Context, a Alert) error
}

// Tee fans an Alert out to every notifier (the operator's copy plus the home owner's email).
// Best-effort -- it delivers to all channels, then returns the joined errors (nil if all
// succeeded), so one failed channel never suppresses the others. A nil/empty Tee is a no-op.
func Tee(notifiers ...Notifier) Notifier { return teeNotifier(notifiers) }

type teeNotifier []Notifier

func (t teeNotifier) Notify(ctx context.Context, a Alert) error {
	var errs []error
	for _, n := range t {
		if n == nil {
			continue
		}
		if err := n.Notify(ctx, a); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// Nop is a Notifier that delivers nowhere -- the default when no external endpoint is
// configured (the cloud's operator copy without a topic; SMTP without a relay).
func Nop() Notifier { return nopNotifier{} }

type nopNotifier struct{}

func (nopNotifier) Notify(context.Context, Alert) error { return nil }

// Ntfy posts alerts to an ntfy topic URL (e.g. https://ntfy.sh/my-briard-abc123) -- a
// dead-simple pub/sub that a phone app subscribes to, no account. The body is the message; the
// title + priority + tags ride in headers (ntfy's documented HTTP contract). Stdlib only
// (CONTRIBUTING.md: no client framework).
func Ntfy(url string) Notifier {
	return ntfyNotifier{url: url, hc: &http.Client{Timeout: 10 * time.Second}}
}

type ntfyNotifier struct {
	url string
	hc  *http.Client
}

func (n ntfyNotifier) Notify(ctx context.Context, a Alert) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, n.url, strings.NewReader(a.Body))
	if err != nil {
		return err
	}
	req.Header.Set("Title", a.Title)
	// Severity sets loudness; kind sets the glyph. A resolved is quiet by construction: it
	// carries no severity, so it takes the default priority and the check mark.
	switch a.Severity {
	case Critical:
		req.Header.Set("Priority", "urgent")
	case Warning:
		req.Header.Set("Priority", "high")
	default:
		req.Header.Set("Priority", "default")
	}
	switch {
	case a.Kind == Resolved:
		req.Header.Set("Tags", "white_check_mark")
	case a.Severity == Critical:
		req.Header.Set("Tags", "rotating_light")
	case a.Severity == Warning:
		req.Header.Set("Tags", "warning")
	default:
		req.Header.Set("Tags", "information_source")
	}
	resp, err := n.hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("ntfy %s: %s", n.url, resp.Status)
	}
	return nil
}
