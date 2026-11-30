package host

import (
	"context"
	"fmt"
	"slices"
	"time"

	"briard.io/agent/reportcard"
	"briard.io/shared/api"
	"briard.io/shared/model"
	"briard.io/shared/notify"
	"briard.io/shared/telemetry"
)

// redundancy is what this node's replica set currently is, in three states because "a peer is
// gone" and "the only other copy of the household's data is gone" are different facts the peer
// count cannot tell apart: on an anchor+anchor+witness flock both read as connected 1-of-2, and
// only one of them means the house is down to a single disk.
type redundancy int

const (
	redundancyFull    redundancy = iota // every expected peer connected
	redundancyReduced                   // a peer is gone; a usable copy of the data remains, or we cannot tell
	redundancyAlone                     // no connected peer carries a usable copy: one disk left
)

// redundancyAlerter says what the replica set is, every reading, from the DRBD/quorum state the
// observe loop already reads; the alert store turns that into the edge-triggered alert the owner
// sees: open when a data node loses redundancy (still quorate and serving, but a peer connection
// dropped, so "one more failure would cause an outage"), resolved when all replicas reconnect.
// Not built on a witness (its view is redundant with the data nodes') nor on a node with no
// peers (no redundancy to lose); observe is nil-safe for both.
//
// Primed by convergence or by time, one way: a flock converging at startup reads reduced until
// its peers connect, over however many readings the loop's tick makes, so the grace is a
// duration, never a count of readings. Until the first full reading, or redundancyConvergeFor
// after the first reading of any kind, a reading may resolve but never open; after that every
// reading is asserted and the store decides whether it is news.
type redundancyAlerter struct {
	n     notify.Notifier
	node  string
	peers int // expected connected peers (mesh size - 1)
	logf  func(string, ...any)
	start time.Time // the first reading; zero until there is one
	armed bool      // false until a full reading, or redundancyConvergeFor after start
}

// redundancyConvergeFor bounds the startup grace: a peer still absent this long after the
// first reading is a lost peer, not one still booting. The nodes of a household coming back
// from a power cut boot their guests independently, so it is minutes, not one DRBD connect.
const redundancyConvergeFor = 5 * time.Minute

func newRedundancyAlerter(n notify.Notifier, node string, peers int, logf func(string, ...any)) *redundancyAlerter {
	return &redundancyAlerter{n: n, node: node, peers: peers, logf: logf}
}

// classify reads the replica set the way the household experiences it. The peer count decides
// whether anything is missing; the peer list decides whether what is missing was the second
// copy. model.Cluster carries both from one sample, hence a Cluster rather than the QuorumState
// summary that rides the cloud wire.
//
// An unknown is not an alarm (the reconnect check's rule for boot ids): a reading with no peer
// detail falls back to the weaker claim rather than announce a lost second copy it cannot see,
// so redundancyAlone requires positive evidence: peers we can read, none of which can take over.
func (a *redundancyAlerter) classify(cl model.Cluster) redundancy {
	switch {
	case cl.Connected >= a.peers:
		return redundancyFull
	case cl.PeerCanTakeOver():
		return redundancyReduced
	case len(cl.Peers) > 0:
		return redundancyAlone
	default:
		return redundancyReduced // no peer detail: say only what the count supports
	}
}

// observe classifies the current cluster and asserts it. Not quorate (an outage or the
// minority side of a partition) it says nothing: a single node can't tell a minority partition
// from a true outage; that's the controller's fleet view.
//
// Every change between the three states is a change of title under one key, so the store
// records and pushes each. The reduced -> alone edge is the one this exists for: a household
// whose peer anchor drops out while a witness keeps it quorate has lost its second copy, which
// must not read as more of what was already reported.
func (a *redundancyAlerter) observe(ctx context.Context, cl model.Cluster, now time.Time) {
	if a == nil || a.peers <= 0 {
		return
	}
	if !cl.Quorate {
		return // outage / minority: not this alert
	}
	cur := a.classify(cl)
	if !a.armed {
		if a.start.IsZero() {
			a.start = now
		}
		a.armed = cur == redundancyFull || now.Sub(a.start) >= redundancyConvergeFor
		if !a.armed {
			return // may not open yet: the flock may still be converging
		}
	}
	a.fire(ctx, a.alertFor(cur, cl))
}

// alertFor is what the owner is actually told, and each body claims only what was read. So the
// reduced body's reassurance is added only when a peer that could take over was actually seen;
// with an empty peer list the honest statement is the count alone. "Another machine still holds
// a copy" on no evidence is the lost-second-copy failure pointed the other way.
func (a *redundancyAlerter) alertFor(cur redundancy, cl model.Cluster) notify.Alert {
	switch cur {
	case redundancyFull:
		return notify.Alert{
			Key:   "redundancy",
			Kind:  notify.Resolved,
			Title: "Briard: redundancy restored",
			Body:  fmt.Sprintf("machine %s reconnected all replicas (%d/%d connected).", a.node, cl.Connected, a.peers),
		}
	case redundancyAlone:
		return notify.Alert{
			Key:      "redundancy",
			Kind:     notify.Open,
			Severity: notify.Critical,
			Title:    "Briard: no second copy",
			Body: fmt.Sprintf("machine %s is the only machine left holding your data (%d/%d peers connected, "+
				"none of them with a usable copy). It is still serving, but until a peer comes back "+
				"there is no second copy of your files and nothing to fail over to.",
				a.node, cl.Connected, a.peers),
		}
	default:
		reassurance := ""
		if cl.PeerCanTakeOver() {
			reassurance = " Another machine still holds a full copy of your data."
		}
		return notify.Alert{
			Key:      "redundancy",
			Kind:     notify.Open,
			Severity: notify.Warning,
			Title:    "Briard: reduced redundancy",
			Body: fmt.Sprintf("machine %s lost a replica connection (%d/%d connected) — still serving, "+
				"but one more failure would cause an outage.%s", a.node, cl.Connected, a.peers, reassurance),
		}
	}
}

func (a *redundancyAlerter) fire(ctx context.Context, al notify.Alert) {
	fireAlert(ctx, a.n, a.logf, al)
}

// clockAlerter warns when the host's clock has not been synchronised with a time server for
// clockUnsyncedFor, and says so again when it is. A wrong clock turns a valid cert into a
// refusal and misdates every alert and backup; an RTC-less board boots with whatever time it
// last saved. We only report: keeping time is the OS's job, and a host whose NTP is on keeps it.
// On Windows the reading is whether "Set the time automatically" is on, not whether a sync
// happened (reportcard.NTPSynced). It reads the host's clock, not the guest's: the guest takes
// the host's time at every boot, then keeps its own with timesyncd over the same network, so a
// network that starves one starves both, and the host is the one we can read without a verb.
// The grace is the priming: a Linux host that just booted reads "no" until its first sync, so
// only an hour of continuous "no" opens the alert. An unknown is not an alarm: an answer that
// could not be read neither starts nor clears the hour.
type clockAlerter struct {
	read     func(context.Context) string // reportcard.NTPSynced in production
	unsynced time.Time                    // start of the current run of "no"; zero otherwise
	next     time.Time                    // when to read again: on Linux, timedatectl wakes timedated over D-Bus
}

const (
	clockUnsyncedFor = time.Hour
	clockReadEvery   = 5 * time.Minute
)

func (c *clockAlerter) observe(ctx context.Context, n notify.Notifier, node string, now time.Time, logf func(string, ...any)) {
	if now.Before(c.next) {
		return
	}
	c.next = now.Add(clockReadEvery)
	switch c.read(ctx) {
	case "no":
		if c.unsynced.IsZero() {
			c.unsynced = now
		}
		if now.Sub(c.unsynced) >= clockUnsyncedFor {
			fireAlert(ctx, n, logf, notify.Alert{
				Key:      "clock",
				Kind:     notify.Open,
				Severity: notify.Warning,
				Title:    "Briard: clock not synchronised",
				Body: fmt.Sprintf("machine %s has not synchronised its clock with a time server for over an hour. "+
					"Certificates, alerts and backups are dated by this clock; check that the machine can "+
					"reach the internet, and if synchronisation is off, %s.", node, reportcard.ClockRemedy),
			})
		}
	case "yes":
		c.unsynced = time.Time{}
		fireAlert(ctx, n, logf, notify.Alert{
			Key:   "clock",
			Kind:  notify.Resolved,
			Title: "Briard: clock synchronised",
			Body:  fmt.Sprintf("machine %s is synchronised with a time server again.", node),
		})
	}
}

// appAlerter tells the owner when an installed app has stopped working on the node that runs it,
// and again when it works. Nothing else does: an app is not a promoter-chain member, so a crashed
// one demotes nothing, and the reverse proxy answers for the node, so the node reads healthy
// while the app behind it is down.
//
// Down is "stopped" or "running and unhealthy", one condition under one title, because a
// crash-loop moves between the two every few seconds and the store records a change of title as
// news. Only "running and healthy" resolves. Starting and empty say nothing (an unknown is not an
// alarm): an app booting is not down, and empty is "not asked" (a Secondary, a channel hiccup, an
// app that told us nothing). The grace is the debounce, held across those readings: a crash-loop
// reads stopped, starting, stopped, never healthy, so its run of "down" is never broken and it
// opens. It opens only on a down reading, so an app that blipped once and is now starting through
// a long migration does not. The deliberate stops (an install's quiesce, a restore) are shorter
// than the grace. A node that no longer holds the volume resolves what it opened: the apps run on
// whichever node does, and that node asserts its own.
type appAlerter struct {
	down map[string]time.Time // per app: start of the current run of "down"
}

const appDownFor = 10 * time.Minute

// observe takes the cycle's report. known is false when the cluster read failed, which says
// nothing about who holds the volume; serving is whether this node does.
func (a *appAlerter) observe(ctx context.Context, n notify.Notifier, node string, svcs []api.AppStatus, known, serving bool, now time.Time, logf func(string, ...any)) {
	if a.down == nil {
		a.down = map[string]time.Time{}
	}
	// An app no longer reported was uninstalled (its alert closed with it): installed again, it
	// starts a count of its own.
	for name := range a.down {
		if !slices.ContainsFunc(svcs, func(s api.AppStatus) bool { return s.Name == name }) {
			delete(a.down, name)
		}
	}
	for _, s := range svcs {
		key := "app:" + s.Name
		switch {
		case known && !serving:
			delete(a.down, s.Name)
			fireAlert(ctx, n, logf, notify.Alert{
				Key:   key,
				Kind:  notify.Resolved,
				Title: "Briard: " + s.Name + " handed over",
				Body:  fmt.Sprintf("machine %s no longer runs %s; the machine holding your data does, and says so if it is not working.", node, s.Name),
			})
		case s.State == api.StateRunning && s.Health == api.StateHealthy:
			delete(a.down, s.Name)
			fireAlert(ctx, n, logf, notify.Alert{
				Key:   key,
				Kind:  notify.Resolved,
				Title: "Briard: " + s.Name + " is working again",
				Body:  fmt.Sprintf("%s is running and answering on machine %s.", s.Name, node),
			})
		case s.State == api.StateStopped || s.Health == api.StateUnhealthy:
			since, ok := a.down[s.Name]
			if !ok {
				a.down[s.Name], since = now, now
			}
			if now.Sub(since) < appDownFor {
				continue
			}
			// No "Briard keeps restarting it": a crashed unit is, but one converge declined to
			// prepare was never started, and a running one that does not answer is left alone.
			what := "has not been running"
			if s.State == api.StateRunning {
				what = "has been running without answering"
			}
			fireAlert(ctx, n, logf, notify.Alert{
				Key:      key,
				Kind:     notify.Open,
				Severity: notify.Critical,
				Title:    "Briard: " + s.Name + " is not working",
				Body: fmt.Sprintf("%s %s on machine %s for over %d minutes. The rest of the machine is unaffected.",
					s.Name, what, node, int(appDownFor/time.Minute)),
			})
		}
	}
}

// appMemoryFor is how long after the kernel's killer took a process of an app the household is
// still told so, and how long the notice then stays before it closes. A day: an app killed once
// an evening is one notice that stays open, not one each evening that closed in between.
const appMemoryFor = 24 * time.Hour

// appMemoryOften is how many kills within appMemoryFor stop being a fluke: the notice then takes
// its second title, which the store records and pushes as a change, so an app killed again and
// again is told once more and asks again of a household that dismissed the first.
const appMemoryOften = 3

// appMemoryAlerter tells the household that an app was stopped for memory: a process of it
// killed by the kernel, or the app restarted by the agent because the machine had run out
// (memoryReliever). Nothing else does: the kill is the kernel's, for the app's own limit or
// because the guest ran out, and either the unit restarts within seconds or a child dies and the
// app carries on, so what the household sees is an app that fails now and then for no stated
// reason.
//
// The kills are the guest's reading (telemetry.AppResources.OOMKills, the times of the newest
// records systemd wrote for the app's unit), the restarts the agent's own (restarted), kept in
// memory, and the decision is here: the condition is open while one of either is within
// appMemoryFor, says how many are, and closes on records all older than that. A reading with
// none is "no record, or not read", and an unknown neither opens nor closes on its own word: the
// condition then closes once the store has held it open for appMemoryFor, which is what closes
// one whose record the journal, or an agent since restarted, no longer has.
type appMemoryAlerter struct {
	logged   map[string]int64   // per app: the newest kill already in the agent's log
	restarts map[string][]int64 // per app: when the agent restarted it for memory, unix seconds
}

func appMemoryKey(app string) string { return "app-memory:" + app }

func appMemoryOftenTitle(app string) string {
	return "Briard: " + app + " keeps running short of memory"
}

// restarted records that the agent restarted app for memory at the given time; the next reading
// counts it with the kernel's kills.
func (a *appMemoryAlerter) restarted(app string, at time.Time) {
	if a.restarts == nil {
		a.restarts = map[string][]int64{}
	}
	a.restarts[app] = append(a.restarts[app], at.Unix())
}

// observe takes one resources reading, on the node that took it.
func (a *appMemoryAlerter) observe(ctx context.Context, n notify.Notifier, node string, apps []telemetry.AppResources, now time.Time, logf func(string, ...any)) {
	if a.logged == nil {
		a.logged = map[string]int64{}
	}
	st, _ := n.(*alertStore) // nil for a notifier that is no store (a test's): no record to ask
	for _, p := range apps {
		key := appMemoryKey(p.Name)
		var newest, newestKill int64
		recent := 0
		for _, k := range p.OOMKills {
			newestKill = max(newestKill, k)
			if now.Sub(time.Unix(k, 0)) < appMemoryFor {
				recent++
			}
		}
		newest = newestKill
		// The agent's own restarts, those of the last day: older ones are dropped here.
		kept := a.restarts[p.Name][:0]
		for _, k := range a.restarts[p.Name] {
			if now.Sub(time.Unix(k, 0)) < appMemoryFor {
				kept = append(kept, k)
				recent++
				newest = max(newest, k)
			}
		}
		if len(kept) > 0 {
			a.restarts[p.Name] = kept
		} else {
			delete(a.restarts, p.Name)
		}
		if recent > 0 {
			at := time.Unix(newest, 0).Local()
			times := fmt.Sprintf("%d times", recent)
			switch {
			case recent == 1:
				times = "once"
			case recent >= telemetry.OOMKillsKept:
				times = fmt.Sprintf("%d times or more", recent)
			}
			// Each kill in the log, where the figures are tuned from; the store keeps one notice.
			// A restart of the agent's own is logged where it is made.
			if newestKill != 0 && a.logged[p.Name] != newestKill {
				a.logged[p.Name] = newestKill
				logf("memory: a process of %s was killed for memory at %s (%s in the last day); the app held %d MB at this reading",
					p.Name, time.Unix(newestKill, 0).Local().Format("Mon 2 Jan 15:04:05"), times, p.RSSKB>>10)
			}
			title := "Briard: " + p.Name + " ran short of memory"
			if recent >= appMemoryOften {
				title = appMemoryOftenTitle(p.Name)
			} else if st != nil {
				// Once it has said "keeps", it says so until it closes: the count falling as the
				// first kills pass out of the day is not news.
				if last, has := st.latest(key); has && last.Kind == notify.Open && last.Title == appMemoryOftenTitle(p.Name) {
					title = last.Title
				}
			}
			body := fmt.Sprintf("machine %s stopped a part of %s for lack of memory %s in the last day, last on %s. %s starts again by "+
				"itself if it stopped, and what it was doing at that moment may be lost. This notice closes after a day without it happening.",
				node, p.Name, times, at.Format("Mon 2 Jan 15:04"), p.Name)
			if newest != newestKill {
				body = fmt.Sprintf("machine %s stopped %s or a part of it for lack of memory %s in the last day, last on %s. That time the machine had "+
					"run out of memory and %s was holding more than it is expected to, so Briard restarted it to get the memory back. What it was "+
					"doing at that moment may be lost. This notice closes after a day without it happening.",
					node, p.Name, times, at.Format("Mon 2 Jan 15:04"), p.Name)
			}
			fireAlert(ctx, n, logf, notify.Alert{
				Key:      key,
				Kind:     notify.Open,
				Severity: notify.Warning,
				Title:    title,
				Body:     body,
			})
			continue
		}
		if newest == 0 {
			if st == nil {
				continue
			}
			if last, has := st.latest(key); !has || last.Kind != notify.Open || now.Sub(last.At) < appMemoryFor {
				continue
			}
		}
		fireAlert(ctx, n, logf, notify.Alert{
			Key:   key,
			Kind:  notify.Resolved,
			Title: "Briard: " + p.Name + " has had the memory it needs for a day",
			Body:  fmt.Sprintf("nothing of %s was stopped for lack of memory on machine %s in the last day.", p.Name, node),
		})
	}
}

// appOverPeakFor is how long an app holds more than its peak before the household is told. The
// peak is the app's heaviest ordinary work, and ordinary work ends: a scan, a sync, a backup.
// What stays over it for this long is either work the entry did not foresee or a leak.
const appOverPeakFor = 30 * time.Minute

// appPeakAlerter tells the household that an app has held more memory than its entry expects
// for appOverPeakFor. Nothing is done to the app: one over its peak in a guest with room takes
// nothing from anyone, and what it takes when there is no room is another decision.
//
// What an app holds is the anon memory of its unit and what the unit has in swap, the reading the
// guest takes for every app (telemetry.AppResources); its peak is the entry's, declared or
// derived (model.AppSpec.PeakMemoryMB). The condition opens when every reading for appOverPeakFor
// was over the peak and closes at the first one that is not. An app that could not be read (it
// is not running) says nothing either way and starts the count again; one whose entry declares
// no memory has no peak to pass.
type appPeakAlerter struct {
	overSince map[string]time.Time
}

func appOverPeakKey(app string) string { return "app-over-peak:" + app }

// observe takes one resources reading, on the node that took it.
func (a *appPeakAlerter) observe(ctx context.Context, n notify.Notifier, node string, specs []model.AppSpec, apps []telemetry.AppResources, now time.Time, logf func(string, ...any)) {
	if a.overSince == nil {
		a.overSince = map[string]time.Time{}
	}
	peaks := make(map[string]int, len(specs))
	for _, s := range specs {
		peaks[s.Name] = s.PeakMemoryMB
	}
	for _, p := range apps {
		peak := peaks[p.Name]
		if peak == 0 {
			continue
		}
		since := a.overSince[p.Name]
		if p.RSSKB == 0 {
			delete(a.overSince, p.Name)
			continue
		}
		held := int((p.RSSKB + p.SwapKB) >> 10)
		over := heldFor(&since, now, held > peak)
		if held <= peak {
			if _, was := a.overSince[p.Name]; was {
				logf("memory: %s is back within its peak of %d MB, at %d MB", p.Name, peak, held)
			}
			delete(a.overSince, p.Name)
			fireAlert(ctx, n, logf, notify.Alert{
				Key:   appOverPeakKey(p.Name),
				Kind:  notify.Resolved,
				Title: "Briard: " + p.Name + " is back to its usual memory",
				Body:  fmt.Sprintf("%s on machine %s holds %d MB, within the %d MB its heaviest ordinary work is expected to take.", p.Name, node, held, peak),
			})
			continue
		}
		// Each time an app goes over, in the log, where the figures are tuned from.
		if _, was := a.overSince[p.Name]; !was {
			logf("memory: %s holds %d MB, over its peak of %d MB", p.Name, held, peak)
		}
		a.overSince[p.Name] = since
		if over < appOverPeakFor {
			continue
		}
		fireAlert(ctx, n, logf, notify.Alert{
			Key:      appOverPeakKey(p.Name),
			Kind:     notify.Open,
			Severity: notify.Warning,
			Title:    "Briard: " + p.Name + " is holding more memory than expected",
			Body: fmt.Sprintf("%s on machine %s has held more than %d MB for %d minutes, and holds %d MB now. %d MB is what its heaviest ordinary work "+
				"is expected to take. It keeps running, and the VM grows to make room while this machine has memory to give. If nothing unusual is "+
				"being done in %s, it is probably leaking, and restarting it returns the memory. This notice closes when it is back under.",
				p.Name, node, peak, int(appOverPeakFor/time.Minute), held, peak, p.Name),
		})
	}
}

// fireAlert is how every alert on the host side leaves: through the notifier, in production the
// alert store in front of delivery (alertStore). The store writes the record first and only then
// pushes, so the record never depends on delivery: the free tier delivers nothing, and its
// record is the whole of the alerting. Emitters call this with what they see, every time they
// look; the store decides whether it is a change. The log line is for a person reading the
// journal, not where an alert is kept. A nil notifier is a supported case in tests; Run always
// builds the store, a witness's included.
func fireAlert(ctx context.Context, n notify.Notifier, logf func(string, ...any), al notify.Alert) {
	if n == nil {
		return
	}
	nctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := n.Notify(nctx, al); err != nil {
		logf("alert delivery failed (%s %s): %v", al.Key, al.Kind, err)
	}
}
