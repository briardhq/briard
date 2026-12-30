package host

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"briard.io/shared/api"
	"briard.io/shared/atomicfile"
	"briard.io/shared/notify"
)

// AlertStorePath is the node's alert store: the one record of every alert this host has raised,
// node-local like the mesh cache beside it. `briard alerts` reads it; nothing reads a log for an
// alert. It lives on the host because the host is the side that is up when the guest is not,
// and it is pushed to the guest only as a copy to display.
var AlertStorePath = filepath.Join(stateDir, "alerts.json")

// alertStoreCap bounds the history. Alerts are rare (a handful a month on a healthy node), so
// this is many months; the trim never drops a key's latest alert, because that is the record of
// whether the key is open.
const alertStoreCap = 200

// alertStore is where every host-side alert goes, and the only place that knows whether a key is
// open. It is a notify.Notifier so every emitter keeps its one call, and it sits in front of
// delivery: the record is written first, then the alert is handed on, because delivery can be
// absent (no endpoint configured) or fail and the record must never depend on it.
//
// Emitters assert; the store transitions. An emitter says what it sees every time it looks (open
// while the condition holds, resolved when it does not) and keeps no memory; the store compares
// each assertion with the key's latest record and writes only a change. That survives a restart:
// the emitter starts blank, and the store, which did not restart, knows whether it is news. A
// condition that cleared while the agent was down gets its resolved on the first reading; one
// that persisted gets nothing, not a second push.
type alertStore struct {
	path  string
	inner notify.Notifier // delivery, after the record; nil on a node with nobody to push to
	logf  func(string, ...any)
	// failures records the alerts that say something failed, so that they can be reported; nil
	// records none.
	failures *failureRecorder

	mu     sync.Mutex
	recs   []notify.Record
	loaded bool
	// gen counts the records this process has added: what the guest's copy is compared by.
	gen int
	now func() time.Time
}

func newAlertStore(path string, inner notify.Notifier, logf func(string, ...any)) *alertStore {
	return &alertStore{path: path, inner: inner, logf: logf, now: time.Now}
}

// Notify applies the transition rule, records the alert if it is a change, and only then
// delivers it. A dropped assertion is not an error: it is the common case on every tick.
//
//   - an Open is dropped when the key is already open with the same title; a different title is
//     the condition changing state within open (reduced redundancy -> no second copy) and is
//     recorded and pushed;
//   - a Resolved is dropped when the key is not open, so "resolve at every act that could end a
//     condition" costs nothing and needs no bookkeeping at the call site;
//   - an Event is always recorded.
func (s *alertStore) Notify(ctx context.Context, a notify.Alert) error {
	s.mu.Lock()
	s.load()
	last, has := s.latestLocked(a.Key)
	switch a.Kind {
	case notify.Open:
		if has && last.Kind == notify.Open && last.Title == a.Title {
			s.mu.Unlock()
			return nil
		}
	case notify.Resolved:
		if !has || last.Kind != notify.Open {
			s.mu.Unlock()
			return nil
		}
	}
	rec := notify.Record{Alert: a, At: s.now()}
	if s.failures != nil && reportable(a) {
		rec.Report = s.failures.record(a, slices.Clone(s.recs))
	}
	s.recs = append(s.recs, rec)
	s.gen++
	s.trimLocked()
	werr := s.writeLocked()
	s.mu.Unlock()
	// A log line for the person reading the journal next to everything else the agent said;
	// the record above is where the alert is kept.
	s.logf("alert %s %s: %s — %s", a.Kind, a.Key, a.Title, a.Body)
	if werr != nil {
		// The record is kept in memory (so this process still dedups) and delivery goes ahead:
		// a full disk is exactly when the disk alert must still reach somebody.
		s.logf("alerts: could not write %s: %v", s.path, werr)
	}
	if s.inner == nil {
		return nil
	}
	return s.inner.Notify(ctx, a)
}

// dismiss marks the record of key written at `at` as seen (notify.Record.Dismissed) and reports
// whether the store holds one. The household's act, not a transition: nothing is delivered and
// a condition stays open. The generation moves, so the page's copy is pushed again.
func (s *alertStore) dismiss(key string, at time.Time) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.load()
	for i := len(s.recs) - 1; i >= 0; i-- {
		r := &s.recs[i]
		if r.Key != key || !r.At.Equal(at) {
			continue
		}
		if r.Dismissed {
			return true, nil
		}
		r.Dismissed = true
		s.gen++
		return true, s.writeLocked()
	}
	return false, nil
}

// latest is the key's most recent record -- what an emitter's "prior state" is, when one needs
// to ask (most never do: they assert and let Notify decide).
func (s *alertStore) latest(key string) (notify.Record, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.load()
	return s.latestLocked(key)
}

func (s *alertStore) latestLocked(key string) (notify.Record, bool) {
	for i := len(s.recs) - 1; i >= 0; i-- {
		if s.recs[i].Key == key {
			return s.recs[i], true
		}
	}
	return notify.Record{}, false
}

// load reads the file once per process. An absent file is the shipped state (nothing has ever
// happened); an unreadable one is reported and treated the same, which can only cost a
// duplicate push, never a lost record -- the next write replaces it.
func (s *alertStore) load() {
	if s.loaded {
		return
	}
	s.loaded = true
	recs, err := ReadAlerts(s.path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		s.logf("alerts: could not read %s (%v); starting from an empty record", s.path, err)
	}
	s.recs = recs
}

// trimLocked keeps the last alertStoreCap records, plus any older record that is still its
// key's latest -- the open/closed state of a key is never trimmed away.
func (s *alertStore) trimLocked() {
	if len(s.recs) <= alertStoreCap {
		return
	}
	cut := len(s.recs) - alertStoreCap
	seen := map[string]bool{}
	for i := len(s.recs) - 1; i >= cut; i-- {
		seen[s.recs[i].Key] = true
	}
	kept := s.recs[:0:0]
	for i, r := range s.recs[:cut] {
		if seen[r.Key] {
			continue
		}
		// The latest of a key that has no record after the cut: keep it, and only it.
		latest := true
		for _, later := range s.recs[i+1 : cut] {
			if later.Key == r.Key {
				latest = false
				break
			}
		}
		if latest {
			kept = append(kept, r)
		}
	}
	s.recs = append(kept, s.recs[cut:]...)
}

func (s *alertStore) writeLocked() error {
	b, err := json.MarshalIndent(s.recs, "", " ")
	if err != nil {
		return err
	}
	return atomicfile.Write(s.path, b, 0o644, 0o755)
}

// ReadAlerts is the store as a reader sees it, oldest first. The caller tells an absent file
// (os.ErrNotExist: nothing has ever happened here) from one it could not read.
func ReadAlerts(path string) ([]notify.Record, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var recs []notify.Record
	if err := json.Unmarshal(b, &recs); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return recs, nil
}

// snapshot is the store as it stands, and its generation: a reader that keeps the generation it
// last saw knows, by comparing, whether anything was recorded since.
func (s *alertStore) snapshot() ([]notify.Record, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.load()
	return slices.Clone(s.recs), s.gen
}

// alertsGuest is the slice of the guest binding the page's copy needs. *guestagent.Client
// satisfies it.
type alertsGuest interface {
	DashboardAlerts(ctx context.Context, recs []notify.Record) error
	SupportsDashboardAlerts() bool
}

// pushAlerts hands the guest a copy of the store when the store recorded something since the
// copy it last took. *pushed is that generation, -1 at the start of every connection, because
// the guest is disposable and a fresh one knows nothing until told. A failed push is retried on
// the next cycle; the copy is only ever for display.
func pushAlerts(ctx context.Context, r any, n notify.Notifier, pushed *int, logf func(string, ...any)) {
	s, ok := n.(*alertStore)
	g, gok := r.(alertsGuest)
	if !ok || !gok || !g.SupportsDashboardAlerts() {
		return
	}
	recs, gen := s.snapshot()
	if gen == *pushed {
		return
	}
	if recs == nil {
		recs = []notify.Record{} // "nothing has happened", not "never told"
	}
	pctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := g.DashboardAlerts(pctx, recs); err != nil {
		logf("alerts: dashboard copy: %v", err)
		return
	}
	*pushed = gen
}

// applyAlertDismiss is the household's Dismiss: one record leaves what needs attention. On the
// loop like status: one write to the store and no act; it holds nothing and waits on nothing.
func applyAlertDismiss(d api.Directive, n notify.Notifier) api.DirectiveOutcome {
	fail := func(detail string) api.DirectiveOutcome {
		return api.DirectiveOutcome{ID: d.ID, State: api.OutcomeFailed, Detail: detail}
	}
	var p api.AlertDismiss
	if err := json.Unmarshal([]byte(d.Payload), &p); err != nil || p.Key == "" {
		return fail("alert-dismiss needs a key and the time of the alert")
	}
	s, ok := n.(*alertStore)
	if !ok {
		return fail("this machine keeps no alert store")
	}
	found, err := s.dismiss(p.Key, p.At)
	switch {
	case err != nil:
		return fail(fmt.Sprintf("dismiss %s: %v", p.Key, err))
	case !found:
		return fail("no alert " + p.Key + " at " + p.At.Format(time.RFC3339))
	}
	return api.DirectiveOutcome{ID: d.ID, State: api.OutcomeDone}
}
