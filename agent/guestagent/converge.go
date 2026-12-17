package guestagent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log"
	"maps"
	"os"
	"slices"
	"sort"
	"strings"

	apps "briard.io/agent/apps"
	"briard.io/agent/files"
	"briard.io/agent/quadlet"
	"briard.io/shared/manifest"
	"briard.io/shared/routes"
)

// Converge-at-promotion: a node that takes over makes itself match the volume. An install renders
// only on the node that ran it, so without this a peer that was Secondary then (or absent, or
// joined later) promotes onto whatever it last rendered — nothing — and serves the zero-app
// landing page while reporting healthy, because the reverse proxy answers its own /healthz: what
// a node was told would decide what the household gets after a failover.
//
// The chicken-and-egg: drbd-reactor promotes with the promoter chain, but the volume is readable
// only after promotion. So the chain is static — the same members on every data node
// (shared/chain.Members) — and `briard-apps` is the member that, once the mount exists, reads the
// manifests, renders, warms and starts them. The app units themselves are not chain members.
//
// The manifests are trusted, the signature not re-checked: identity is the host's, which fetched
// the manifest from the catalog, verified it against the release keyring, and wrote those exact
// bytes to a volume only a Primary can write. What the guest deliberately re-derives is the
// rendering, because the renderer belongs next to the podman it renders for. Parse still
// validates the structure, so a corrupt manifest is refused rather than rendered.
//
// ⚠️ This is the natural home for a code↔data identity gate; whether it gates per app
// or for the whole node is that gate's open question, and nothing here answers it yet.

// unitsFile records the ordered units converge started, so ConvergeStop can stop exactly those.
// /run (tmpfs), re-derived by every converge, therefore immune to the durable-write rule.
// Recording beats re-deriving at stop time: ExecStop does run while the volume is still mounted
// (drbd-reactor unwinds the chain in reverse, so briard-primary-storage goes last), but a stop
// that depends on reading the volume would fail exactly when the volume is what went wrong.
const unitsFile = "/run/briard/apps.units"

// startedFile records what converge last started, one `<unit source> <sha256>` line per file.
//
// ⚠️ Comparing against the files on disk looks right and is wrong: converge is not their only
// writer -- an install renders the new units through app.render before asking the node to
// converge. Disk would already hold the new bytes, nothing would be bounced, and `systemctl start`
// on an already-active unit is a no-op: the old container keeps serving while the volume, the
// node-local cache and the report all name the new version, and the install's health gate passes
// because the old container answers (a deliberately-broken version installed "healthy" in three
// seconds that way). /run is tmpfs, so a guest reboot loses the record and everything counts as
// changed -- which is correct: nothing is running either.
const startedFile = "/run/briard/apps.started"

// unitPrefix namespaces everything the renderer writes into quadletDir. Converge owns the files
// carrying it and no others: a file a user put there is theirs, and must survive.
const unitPrefix = "briard-"

// systemFilesFile records the units converge wrote into systemd's own runtime directory
// (quadlet.Rendered.SystemFiles), one name per line. That directory holds the guest's own units
// too (briard-apps.service, the chain's), so converge removes there only what this record names
// and its rendering no longer does: a file matched by unitPrefix there may be the chain's.
const systemFilesFile = "/run/briard/apps.system"

// convergeLock serialises converges, and a converge with its stop, across processes. The
// promotion's converge runs as briard-apps, a process of its own, while an install or an
// uninstall converges inside the agent; each renders what the volume says at its start, so two
// interleaved converges let the one that read the volume first stop what the other just started
// as no longer rendered. One at a time, whichever runs second reads the volume the first left.
// A variable so a test can move it.
var convergeLock = "/run/briard/converge.lock"

// Converge makes this node run what the replicated volume says it should: render -> write units
// -> reload -> warm images -> start. Idempotent: re-running it against an unchanged volume
// rewrites identical bytes and starts already-active units, which lets an install re-converge in
// place instead of restarting this unit (restarting a chain member would deactivate the
// promoter's target and demote the node).
//
// The failure rule, the whole reason for this split:
//
//   - Converge's own failure — the volume unreadable, a manifest that will not render, units that
//     cannot be written, an image that is absent and cannot be fetched — returns an error. This
//     runs as briard-apps, a promoter chain member after briard-vip, so the failure reaches the
//     promotion hold through the member's OnFailure=, which stops the chain — the VIP with it —
//     and hands the resource on (units.go): loud, through machinery that already exists.
//   - An app's own failure to start is logged and survived. A crashing container must not demote:
//     a code fault is deterministic, so the peer running the identical closure hits it
//     identically and the failover only flaps — and one broken app must not take the other N-1
//     down with it. Recovery is the unit's own Restart= (agent/quadlet); the household hears
//     about it through per-app health, which reports and never gates.
//
// A node with nothing installed converges successfully to nothing: the shipped state, not an
// error.
//
// It returns the apps it could not prepare, having started every other one. Preparation is
// per-app work that can fail for one app and not the rest (agent/hass), and the two callers need
// opposite things from the list: `briard-apps`, a promoter chain member, must promote anyway and
// let the household keep the apps that work; an install must fail, because the app it was told
// to install is the one that did not start. Same code, one report, each caller deciding.
//
// live names the install the caller is running now, "" for none (staging.go): its staged
// manifest is rendered for that app, and every other staged app is left out entirely --
// not rendered, not started, its stale units stopped -- until the host's undo puts its data back.
func Converge(ctx context.Context, x Executor, live string) ([]string, error) {
	unlock, err := lockFile(convergeLock)
	if err != nil {
		return nil, fmt.Errorf("converge: %w", err)
	}
	defer unlock()
	svcs, err := renderVolume(ctx, x, live)
	if err != nil {
		return nil, err
	}
	// The pod network, before any unit is written that names it. Only when something actually
	// wants one: a node with zero apps, or only host-networked ones, creates nothing.
	// podGateway is the network's own address on the guest side, the one the reverse proxy (and
	// everything else on the guest's own network) reaches a pod from.
	podGateway := ""
	if needsPodNetwork(svcs) {
		pool := podPool(x)
		if pool == "" {
			return nil, fmt.Errorf("converge: an app wants a private network and this node has no pod pool")
		}
		if err := ensurePodNetwork(ctx, x, pool); err != nil {
			return nil, err
		}
		podGateway = pool + ".1"
	}
	all := merged(svcs)
	stopUnrendered(ctx, x, all)
	changed, err := writeUnits(ctx, x, all)
	if err != nil {
		return nil, err
	}
	// Warm before starting, not during: the containers are Pull=never, so a non-resident image
	// fails the container rather than fetching it. Absence here means the design was not upheld
	// (install warms, prewarm puts the image on every standby) and a pull is the honest recovery —
	// the manifest's digest pins the bytes, so a fetch returns exactly those or fails. A pull that
	// cannot happen fails converge, which takes the VIP down and says so, rather than promoting
	// into a half-started chain (the running-never-needs-network doctrine, upheld by failing).
	warm := make([]string, 0, len(all.ImageRefs))
	for u := range all.ImageRefs {
		warm = append(warm, u)
	}
	sort.Strings(warm) // the images are independent; the order is for a log a human reads
	for _, u := range warm {
		if err := warmImage(ctx, x, u, all.ImageRefs[u]); err != nil {
			return nil, fmt.Errorf("converge: %w", err)
		}
	}
	// The per-app knowledge the product holds about one catalogued app, materialised on this
	// node: Home Assistant's control channel, mosquitto's config file (agent/apps). Here because
	// converge is the one path every node takes — the installing Primary, the survivor promoting
	// into an app it was never told about, and every guest reboot, /run being tmpfs. After the
	// warm, because it reads the image; before the start, because the containers bind what it
	// writes.
	//
	// A failure here costs one app, not the node: preparation is the one step whose inputs are
	// the app's (its image's own layout), so an app whose upstream packaging moved must not take
	// the other N-1 down, or the promoter chain becomes hostage to whatever a vendor did to a
	// container this month. The app is skipped and named; everything else promotes. Skipping,
	// rather than logging and carrying on to the start, is also what makes it safe: the rendered
	// unit names bind sources Prepare writes, and podman creates a missing source as a root-owned
	// directory, leaving a container that can never start and a path a later Prepare cannot fix
	// (agent/hass). Never starting the unit keeps podman from making that directory at all.
	var skipped []string
	for i := range svcs {
		if err := apps.Prepare(ctx, x, svcs[i].m, podGateway); err != nil {
			log.Printf("converge: %s cannot be prepared (%v); it is NOT being started, the node is serving what it can", svcs[i].name, err)
			svcs[i].skip = true
			skipped = append(skipped, svcs[i].name)
		}
	}
	// Record before starting: a start that fails part-way still leaves units running, and a stop
	// that does not know about them would leave containers on an unmounted volume.
	if err := x.WriteFile(unitsFile, []byte(strings.Join(all.Units, "\n")+"\n")); err != nil {
		return nil, fmt.Errorf("converge: record started units: %w", err)
	}
	// The reverse proxy's routing table, from the same rendering. Before the start for the
	// same reason as the unit record: an app that is coming up must never be running behind a
	// reverse proxy that does not know about it, and the reverse proxy 502s harmlessly for the
	// seconds in between.
	if err := writeRoutes(x, svcs); err != nil {
		return nil, err
	}
	for _, s := range svcs {
		if s.skip {
			// Not started, so not stopped either: on an upgrade whose new image cannot be
			// prepared, the old container is still serving and taking it down would turn a
			// failed upgrade into an outage. The install path is told (see the return), and
			// reverts.
			continue
		}
		// A changed rendering must be made to take effect, and a start alone will not do it:
		// systemd does not restart an already-active unit on daemon-reload, so an upgrade (same
		// app name => same unit names) would leave the old container serving while every file on
		// disk described the new one. Here because converge is the only thing that starts these
		// units. Only apps whose bytes actually changed are bounced: converge runs on every
		// promotion and every install, so restarting unconditionally would take an untouched app
		// down because a different one was upgraded — the "one app must not cost the others"
		// rule, in its quietest form.
		if s.touched(changed) {
			stopApp(ctx, x, s.r)
		}
		for _, u := range s.r.Units {
			if _, err := x.Run(ctx, "systemctl", "start", u); err != nil {
				// Alert, do not demote. See the failure rule above.
				log.Printf("converge: %s did not start (%v); the node is serving what it can", u, err)
			}
		}
	}
	// Files' view, once every app's areas exist and Files is running: an install, an undo and
	// a promotion all end here, so this is where the view catches up with them. A failure costs
	// the view, never the converge.
	if slices.ContainsFunc(svcs, func(s convergedApp) bool { return s.name == files.Name }) {
		if err := refreshFilesView(ctx, x); err != nil {
			log.Printf("converge: %v; Files shows what it can", err)
		}
	}
	// Remember what is now running, so the next converge can tell an upgrade from a promotion. A
	// failure here is not worth aborting a converge that has already started the apps: the cost
	// is a needless bounce next time, not a wrong one. Recorded without the skipped apps: their
	// new bytes are on disk but not running, and a record claiming otherwise would make the next
	// converge treat them as current and never retry them.
	if err := writeStarted(x, started(svcs)); err != nil {
		log.Printf("converge: could not record what was started (%v); the next converge will bounce everything", err)
	}
	if len(svcs) == 0 {
		log.Printf("converge: no apps installed on the volume; nothing to start")
	} else {
		log.Printf("converge: %d unit(s) started from the volume: %s", len(all.Units), strings.Join(all.Units, " "))
	}
	return skipped, nil
}

// started folds the apps converge actually started, for the record the next converge compares
// against. A skipped app is deliberately absent rather than present-and-stale.
func started(svcs []convergedApp) quadlet.Rendered {
	out := quadlet.Rendered{Files: map[string]string{}}
	for _, s := range svcs {
		if s.skip {
			continue
		}
		mergeInto(&out, s.r)
	}
	return out
}

// stopApp quiesces one app so a re-render takes effect: its container units in reverse, then the
// pod. Best-effort — a unit that was not running is not a failure worth aborting for.
//
// Containers before the pod, never the pod alone: `systemctl stop <pod>` makes podman `pod stop`,
// which kills the member containers out from under their systemd units so each lands in `failed`
// rather than stopping cleanly. Stopping them directly is graceful, which releases the data
// subvolume's bind and keeps a failed-unit state out of the journal for an operation nobody asked
// to fail; the pod, with no containers left to kill, then stops cleanly too.
func stopApp(ctx context.Context, x Executor, r quadlet.Rendered) {
	for i := len(r.ContainerUnits) - 1; i >= 0; i-- {
		if _, err := x.Run(ctx, "systemctl", "stop", r.ContainerUnits[i]); err != nil {
			log.Printf("converge: stop %s: %v (continuing)", r.ContainerUnits[i], err)
		}
	}
	for i := len(r.Units) - 1; i >= 0; i-- {
		if strings.HasSuffix(r.Units[i], "-pod.service") {
			if _, err := x.Run(ctx, "systemctl", "stop", r.Units[i]); err != nil {
				log.Printf("converge: stop %s: %v (continuing)", r.Units[i], err)
			}
		}
	}
}

// stopUnrendered stops what the previous converge started and this one no longer renders — an
// app forgotten after its first install failed, or uninstalled — containers before their pod,
// as ConvergeStop does. Before the unit sources go, while systemd still has them. Best-effort,
// like every stop here: a unit already gone is the state this wants.
//
// ⚠️ It exists because the pod does not stop itself: pods are rendered with ExitPolicy=continue so
// a crashed container is restarted, and the price is that stopping the last container does not
// take the pod down with it. A pod left behind holds its address and its published ports, and a
// reinstall of the same app would join the stale pod.
func stopUnrendered(ctx context.Context, x Executor, all quadlet.Rendered) {
	raw, err := x.ReadFile(unitsFile)
	if err != nil {
		return // nothing started since the guest booted, so nothing to stop
	}
	keep := map[string]bool{}
	for _, u := range all.Units {
		keep[u] = true
	}
	prev := nonEmptyLines(raw)
	for i := len(prev) - 1; i >= 0; i-- {
		if keep[prev[i]] {
			continue
		}
		if _, err := x.Run(ctx, "systemctl", "stop", prev[i]); err != nil {
			log.Printf("converge: stop %s, which is no longer rendered: %v (continuing)", prev[i], err)
		}
	}
}

// ConvergeStop stops the app units this node started, newest-dependency first. Run as
// briard-apps' ExecStop, i.e. by drbd-reactor unwinding the chain on demote — the app units are
// not chain members, so nothing else would stop them and the containers would be left running on
// a volume about to be unmounted. Best-effort by design: a unit already gone, or that will not
// stop, must not fail the demote, because a failed ExecStop would leave briard-apps active,
// blocking the unmount behind it — strictly worse than a container that outlives its data.
func ConvergeStop(ctx context.Context, x Executor) error {
	// After any converge in flight, so what it starts is in the record this reads. Best-effort
	// like the rest: a lock that cannot be taken is logged and the stop goes on without it.
	if unlock, err := lockFile(convergeLock); err != nil {
		log.Printf("converge stop: %v (continuing unlocked)", err)
	} else {
		defer unlock()
	}
	// Files' view first: every bind in it holds the volume, which is unmounted after this.
	if err := tearDownFilesView(ctx, x); err != nil {
		log.Printf("converge stop: %v (continuing)", err)
	}
	raw, err := x.ReadFile(unitsFile)
	if err != nil {
		if os.IsNotExist(err) {
			return nil // never converged (or already stopped): nothing to stop
		}
		return fmt.Errorf("converge stop: read started units: %w", err)
	}
	units := nonEmptyLines(raw)
	// Reverse: containers before their pod.
	for i := len(units) - 1; i >= 0; i-- {
		if _, err := x.Run(ctx, "systemctl", "stop", units[i]); err != nil {
			log.Printf("converge stop: %s: %v (continuing)", units[i], err)
		}
	}
	return nil
}

// renderVolume reads every manifest on the volume and renders them as a per-app list, ordered by
// app name, which owes nothing but determinism: no inter-app dependency order is modelled, and
// alphabetical is the cheapest way to be the same on every node.
//
// An absent manifest directory is the shipped zero-app node, not a failure; a present, unusable
// manifest deliberately is one, because this node cannot honour what the volume says it runs, and
// promoting anyway is how a household silently loses an app.
//
// A staged app is the exception to "render what the volume says" (staging.go): the live one
// renders from its `.json.next`, including a fresh install that has no accepted manifest yet,
// and every other one is left out.
func renderVolume(ctx context.Context, x Executor, live string) ([]convergedApp, error) {
	names, err := manifestNames(ctx, x)
	if err != nil {
		return nil, err
	}
	staged, err := stagedNames(ctx, x)
	if err != nil {
		return nil, err
	}
	held := map[string]bool{}
	for _, n := range staged {
		held[n+".json"] = true
	}
	if live != "" && held[live+".json"] && !slices.Contains(names, live+".json") {
		names = append(names, live+".json") // a fresh install: staged, nothing accepted yet
		sort.Strings(names)
	}
	var svcs []convergedApp
	alloc := newAllocator(x)
	for _, n := range names {
		path := manifestDir + "/" + n
		switch {
		case held[n] && n == live+".json":
			path += ".next"
		case held[n]:
			log.Printf("converge: %s has an install that was never accepted; it is NOT being started until the host undoes it", strings.TrimSuffix(n, ".json"))
			continue
		}
		raw, err := x.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("converge: read %s: %w", n, err)
		}
		m, _, err := manifest.Parse(raw)
		if err != nil {
			return nil, fmt.Errorf("converge: %s does not parse: %w", n, err)
		}
		addr, err := alloc.addressFor(m)
		if err != nil {
			return nil, fmt.Errorf("converge: %s: %w", m.Name, err)
		}
		r, err := quadlet.Render(m, addr)
		if err != nil {
			return nil, fmt.Errorf("converge: %s does not render: %w", n, err)
		}
		svcs = append(svcs, convergedApp{name: m.Name, m: m, r: r})
	}
	return svcs, nil
}

// allocator hands each app the address its pod answers on. The whole design is that it is a
// ledger, not a function: a pure hash of the app name would be stable until the day it collides,
// the loser is probed to the next slot, and then uninstalling the winner frees the loser's own
// hash, moves it, and bounces an app for a reason that has nothing to do with it — the shape of
// any collision-resolution scheme without memory.
//
// The ledger is the previous routing table, which already records each app's address on this
// node -- a second file would hold the same fact twice. Keep every address already recorded,
// allocate only for apps that have none, and take the lowest free slot, which needs no hashing
// at all once there is memory to consult.
//
// /run is the correctness argument, not just where the table happens to live: it dies with the
// guest, so a reboot reallocates from nothing while no container is running, and no address
// change can bounce anything. Within a run the ledger holds, and a running app keeps its address
// whatever else is installed or removed around it.
//
// An address that does change must bounce, so nothing here tries to prevent that in general: an
// app moving from host networking to private genuinely changed where it answers, and recreating
// the container is the correct response rather than something to suppress.
type allocator struct {
	pool  string          // the node's pod pool, first three octets; "" = none drawn
	taken map[string]bool // addresses already spoken for this pass
	known map[string]string
}

func newAllocator(x Executor) *allocator {
	a := &allocator{taken: map[string]bool{}, known: map[string]string{}}
	if raw, err := x.ReadFile(podSubnetPath); err == nil {
		a.pool = strings.TrimSpace(string(raw))
	}
	// The ledger. A table that will not parse loses it, and every app reallocates once -- one
	// bounce, no worse. That is the honest cost of not persisting an allocation nobody needs to
	// survive a reboot.
	raw, err := x.ReadFile(routes.Path)
	if err != nil {
		return a
	}
	t, err := routes.Parse(raw)
	if err != nil {
		log.Printf("converge: the previous routing table does not parse (%v); every app is being readdressed", err)
		return a
	}
	for _, s := range t.Apps {
		if s.Address != "" {
			a.known[s.Name] = s.Address
		}
	}
	return a
}

// addressFor answers where this app's pod will be, keeping any address it already has.
func (a *allocator) addressFor(m manifest.Manifest) (string, error) {
	if m.HostNetwork() {
		// The pod IS the guest's namespace, so there is nothing to allocate and nothing that can
		// collide. Recorded as taken by nobody: loopback is not in the pool.
		return "127.0.0.1", nil
	}
	if a.pool == "" {
		return "", fmt.Errorf("wants a private network and this node has no pod pool (net.configure sent none)")
	}
	if prev, ok := a.known[m.Name]; ok && strings.HasPrefix(prev, a.pool+".") && !a.taken[prev] {
		a.taken[prev] = true
		return prev, nil
	}
	// .1 is the network's own gateway on the guest side, so apps start at .2.
	for host := 2; host < 255; host++ {
		addr := fmt.Sprintf("%s.%d", a.pool, host)
		if !a.taken[addr] && !a.inUse(addr) {
			a.taken[addr] = true
			return addr, nil
		}
	}
	return "", fmt.Errorf("the pod pool %s.0/24 is full", a.pool)
}

// inUse reports whether another app already holds this address in the ledger. Checked so that
// a newly-allocated app cannot be handed an address a later app in the same pass is about
// to keep -- the apps are walked in name order, and a new one may sort before an existing one.
func (a *allocator) inUse(addr string) bool {
	for _, held := range a.known {
		if held == addr {
			return true
		}
	}
	return false
}

// convergedApp is one app the volume names, with its rendering. Kept per app rather
// than merged, because the two decisions converge makes are per app: whether this one's
// rendering changed (and so must be bounced), and whether this one failed to start (which must
// not stop the others).
type convergedApp struct {
	name string
	// m is the manifest as the volume gave it, kept beside the rendering because the units are
	// not the only thing derived from it: apps.Prepare is handed the manifest so that the
	// per-app knowledge stays keyed on the app's name and its pinned image, never on a
	// unit filename it would have to parse back out.
	m manifest.Manifest
	r quadlet.Rendered
	// skip marks an app whose per-app preparation failed. Its units are written but never
	// started, which is both the containment and the safety: an unstarted unit cannot make podman
	// create the bind source Prepare did not write.
	skip bool
}

// touched reports whether any of this app's unit source was written differently this pass.
func (s convergedApp) touched(changed map[string]bool) bool {
	for f := range s.r.Files {
		if changed[f] {
			return true
		}
	}
	for f := range s.r.SystemFiles {
		if changed[f] {
			return true
		}
	}
	return false
}

// merged folds every app's rendering into one set — what gets written to the quadlet
// directory, warmed, and recorded as the units to stop on demote. Unit filenames are
// app-prefixed by the renderer (briard-<app>-…), so the Files merge cannot collide.
func merged(svcs []convergedApp) quadlet.Rendered {
	all := quadlet.Rendered{Files: map[string]string{}}
	for _, s := range svcs {
		mergeInto(&all, s.r)
	}
	return all
}

// manifestNames lists the volume's manifest files, sorted.
func manifestNames(ctx context.Context, x Executor) ([]string, error) {
	entries, err := x.ListDir(manifestDir)
	if err != nil {
		// Absent directory = nothing installed = the shipped state. Treating a genuinely broken
		// read the same way is the right trade: the
		// alternative is a node that refuses to promote because a directory it never had is
		// missing.
		return nil, nil
	}
	var names []string
	for _, n := range entries {
		if strings.HasSuffix(n, ".json") {
			names = append(names, n)
		}
	}
	sort.Strings(names)
	return names, nil
}

// writeUnits materialises the rendered set into quadletDir and reloads systemd, removing any
// briard- unit source this converge did not render, and reports which files it actually changed.
//
// The removal makes converge the whole truth rather than an addition to it: an app uninstalled on
// another node, or renamed, leaves orphan unit source behind, and an orphan .container is a unit
// a future converge could start against data that no longer exists. Only files carrying the
// renderer's own prefix are candidates — a quadlet file a user dropped there is theirs.
//
// The changed set tells an upgrade from a promotion, both of which converge runs on: on a
// promotion nothing is running, so a start is enough; on an upgrade the units are already active,
// and systemd does not restart an active unit on daemon-reload. Comparing the bytes tells the
// caller which apps must be bounced and, just as importantly, which must not.
func writeUnits(ctx context.Context, x Executor, r quadlet.Rendered) (map[string]bool, error) {
	if _, err := x.Run(ctx, "mkdir", "-p", quadletDir); err != nil {
		return nil, fmt.Errorf("converge: %s: %w", quadletDir, err)
	}
	entries, err := x.ListDir(quadletDir)
	if err != nil {
		return nil, fmt.Errorf("converge: list %s: %w", quadletDir, err)
	}
	for _, n := range entries {
		if !strings.HasPrefix(n, unitPrefix) {
			continue
		}
		if _, keep := r.Files[n]; keep {
			continue
		}
		if _, err := x.Run(ctx, "rm", "-f", quadletDir+"/"+n); err != nil {
			return nil, fmt.Errorf("converge: remove orphan %s: %w", n, err)
		}
	}
	// The units that are not podman's, in systemd's own directory: an orphan there is one the
	// record names (systemFilesFile), and the record names what is written next before it is.
	var prevSystem []string
	if raw, err := x.ReadFile(systemFilesFile); err == nil {
		prevSystem = nonEmptyLines(raw)
	}
	for _, n := range prevSystem {
		if _, keep := r.SystemFiles[n]; keep {
			continue
		}
		if err := safeUnitName(n); err != nil {
			return nil, err
		}
		if _, err := x.Run(ctx, "rm", "-f", quadlet.SystemDir+"/"+n); err != nil {
			return nil, fmt.Errorf("converge: remove orphan %s: %w", n, err)
		}
	}
	systemNames := slices.Sorted(maps.Keys(r.SystemFiles))
	if len(systemNames) > 0 || len(prevSystem) > 0 {
		if err := x.WriteFile(systemFilesFile, []byte(strings.Join(systemNames, "\n")+"\n")); err != nil {
			return nil, fmt.Errorf("converge: record the units written to %s: %w", quadlet.SystemDir, err)
		}
	}
	started := readStarted(x) // what this node last started, empty after a guest reboot
	changed := map[string]bool{}
	for _, set := range []struct {
		dir   string
		files map[string]string
	}{{quadletDir, r.Files}, {quadlet.SystemDir, r.SystemFiles}} {
		// Deterministic write order, so a part-way failure is reproducible.
		for _, n := range slices.Sorted(maps.Keys(set.files)) {
			if err := safeUnitName(n); err != nil {
				return nil, err
			}
			// Changed against what converge last started, never against what is on disk -- see
			// startedFile. A unit converge has not started with exactly these bytes counts as
			// changed, which after a guest reboot is all of them, correctly: nothing is running.
			if started[n] != sum(set.files[n]) {
				changed[n] = true
			}
			if err := x.WriteFile(set.dir+"/"+n, []byte(set.files[n])); err != nil {
				return nil, fmt.Errorf("converge: write %s: %w", n, err)
			}
		}
	}
	if _, err := x.Run(ctx, "systemctl", "daemon-reload"); err != nil {
		return nil, fmt.Errorf("converge: daemon-reload: %w", err)
	}
	return changed, nil
}

// warmImage ensures one image is present, running its .image unit only when it is missing.
// Shared by the app.warm verb and by converge, so that a converging survivor and an installing
// Primary cannot disagree about what "the image is here" means.
//
// Present => done, without touching the network: starting the unit is a `podman image pull` —
// quadlet generates `Wants=network-online.target` + `ExecStart=podman image pull <ref>` with no
// already-present short-circuit (measured with podman's own generator) — so an unconditional
// start would make every guest reboot depend on reaching a registry, breaking the doctrine that
// running and failover never need network.
//
// Missing => pull, and wait for it; absence is not something to fail on. The image should already
// be here (install warms it, prewarm puts it on every standby, app-install.nix asserts exactly
// that), but a node that was down when the install ran, or joined afterwards, promotes into an
// app it was never told about and legitimately has no image for. Deliberately not conditioned on
// whether some other node could promote instead: two nodes that both lack the image would refuse
// in turn, bounded only by the promotion hold (units.go, holdSecs), with no cloud on the free
// tier to stop them; a node that fetches what it can name beats a cluster-wide negotiation
// nothing arbitrates. Pulling is safe because the ref is digest-pinned (`repo@sha256:…`;
// shared/manifest refuses anything else): a pull returns exactly those bytes or fails, so
// identity survives either outcome. Refuse when you cannot verify what you would get (a tag),
// fetch when the digest pins it.
//
// Restart, never start: the unit is `Type=oneshot` + `RemainAfterExit=yes` (podman's generator
// says so), so once it has pulled it stays active until the guest reboots, and a `start` of an
// active unit succeeds having run nothing. Reaching the restart means the image is gone, so what
// the unit says about it is stale -- an uninstall or a superseded version removed the image under
// it, and the same unit name carries the next version's pull. A start would leave an app
// installed again, or upgraded twice since boot, at Pull=never with no image.
func warmImage(ctx context.Context, x Executor, unit, ref string) error {
	if unit == "" || ref == "" {
		return fmt.Errorf("warm image: need a unit and an image ref")
	}
	if _, err := x.Run(ctx, "podman", "image", "exists", ref); err == nil {
		return nil
	}
	if out, err := x.Run(ctx, "systemctl", "restart", unit); err != nil {
		return fmt.Errorf("warm image (%s): %w: %s", unit, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// mergeInto folds one app's rendering into the set converge writes. Unit filenames are
// app-prefixed by the renderer (briard-<app>-…), so the Files merge cannot collide.
func mergeInto(all *quadlet.Rendered, r quadlet.Rendered) {
	for name, body := range r.Files {
		all.Files[name] = body
	}
	for name, body := range r.SystemFiles {
		if all.SystemFiles == nil {
			all.SystemFiles = map[string]string{}
		}
		all.SystemFiles[name] = body
	}
	all.Units = append(all.Units, r.Units...)
	all.ImageUnits = append(all.ImageUnits, r.ImageUnits...)
	all.ContainerUnits = append(all.ContainerUnits, r.ContainerUnits...)
	for unit, ref := range r.ImageRefs {
		if all.ImageRefs == nil {
			all.ImageRefs = map[string]string{}
		}
		all.ImageRefs[unit] = ref
	}
}

// sum is the fingerprint a unit source is remembered by. sha256 over the exact bytes, because
// what matters is "are these the bytes that are running", not what changed inside them.
func sum(body string) string {
	h := sha256.Sum256([]byte(body))
	return hex.EncodeToString(h[:])
}

// readStarted loads the unit → fingerprint record converge last wrote. An absent or unreadable
// file is an empty record, which makes every unit count as changed: after a guest reboot /run is
// empty and nothing is running, so bouncing everything is exactly right, and on a corrupt read an
// unnecessary restart beats leaving the old container serving new-format data.
func readStarted(x Executor) map[string]string {
	out := map[string]string{}
	raw, err := x.ReadFile(startedFile)
	if err != nil {
		return out
	}
	for _, line := range nonEmptyLines(raw) {
		if name, digest, ok := strings.Cut(line, " "); ok {
			out[name] = digest
		}
	}
	return out
}

// writeStarted records what is now running, so the next converge can tell an upgrade from a
// promotion. Written after the units are started: a record written first would make a failed
// start look, to the next converge, like something already running.
func writeStarted(x Executor, r quadlet.Rendered) error {
	all := maps.Clone(r.Files)
	maps.Copy(all, r.SystemFiles)
	var b strings.Builder
	for _, n := range slices.Sorted(maps.Keys(all)) {
		b.WriteString(n + " " + sum(all[n]) + "\n")
	}
	return x.WriteFile(startedFile, []byte(b.String()))
}

// writeRoutes materialises the reverse proxy's routing table from what this converge rendered —
// the names included, so what the reverse proxy routes and what its mDNS responder answers are one
// list. Converge is the whole truth here for the same reason it is for the units: with no apps it
// writes an empty table rather than no file, because "this node routes nothing" and "nobody has
// told me anything" are different states, and the reverse proxy reading a stale table left over
// from before an uninstall is exactly the failure the file exists to make impossible.
//
// Skipped apps are included, unlike the started-record: the volume says the node serves them, so
// the reverse proxy should say so too — a name that resolves and gives a 502 tells a household its
// app is down, while a name that resolves to nothing tells them they typed it wrong. The per-app
// health probe reads the same table and reports the same truth.
//
// A failure here fails the converge, deliberately the harsher of the two options: a node that
// cannot write its routing table fails its briard-apps member, which ends in the resource handed
// on (see Converge's failure rule), rather than promoting into a reverse proxy serving the
// landing page over a household's running app — the silent-degradation shape
// converge-at-promotion was built to end, one layer up.
func writeRoutes(x Executor, svcs []convergedApp) error {
	t := routesFor(flockName(x), svcs)
	return putRoutes(x, t)
}

// putRoutes writes the table. One file: the reverse proxy reloads it on mtime, for its routes and
// for the names its mDNS responder answers, so writing it is the notification. No `systemctl
// restart`, and nothing can be left stale by a restart that was skipped because the unit happened
// to be inactive. Where the reverse proxy is stopped, the write is simply read at its next start.
func putRoutes(x Executor, t routes.Table) error {
	raw, err := t.Marshal()
	if err != nil {
		return fmt.Errorf("converge: routing table: %w", err)
	}
	if err := x.WriteFile(routes.Path, raw); err != nil {
		return fmt.Errorf("converge: write %s: %w", routes.Path, err)
	}
	return nil
}

// routesFor turns the rendered apps into the table, from three sources none of which could supply
// the others: the manifest's port and health path, the renderer's address, and the node's own
// flock name for the hostnames. Each app gets:
//
//   - a name, whether or not the reverse proxy serves it: the name resolves to the VIP, where a
//     non-HTTP app is listening anyway, and is the anchor any future route hangs off — so
//     `briard-<flock>-mosquitto.local` is worth having even while nothing is fronted under it;
//   - a route only if the product says the reverse proxy may front it (agent/apps.Fronted). No
//     route is how "do not expose this" is said: the reverse proxy is never handed a way to reach
//     the app at all, rather than handed one and trusted not to use it. mosquitto is the live
//     case — its manifest port is the broker's management API, bound inside the pod on purpose;
//   - an announcement only if the product says the household's other devices go looking for it
//     (agent/apps.Announce), and only alongside a name, because that name is what the record
//     points at. mosquitto is again the live case, from the other side: the one app whose clients
//     are appliances that browse rather than people who type.
func routesFor(flock string, svcs []convergedApp) routes.Table {
	t := routes.Table{Apps: make([]routes.App, 0, len(svcs))}
	for _, s := range svcs {
		p := s.m.Primary()
		e := routes.App{
			Name:    s.name,
			Address: s.r.Address,
			// Host-less: the address above is spliced in by whoever dials it, which is the one
			// thing that keeps a table from being able to name another machine.
			Health: fmt.Sprintf("http://:%d%s", p.Port, p.HealthPath),
			Ports:  s.m.Ports,
		}
		if hosts := routes.HostNames(flock, s.name); hosts != nil {
			// The flock-scoped label first (announcements point at Hosts[0]), the bare alias and
			// the casa name beside it: the reverse proxy routes all three, and its mDNS responder
			// answers the `.local` ones.
			e.Hosts = hosts
			// Only alongside a name, because an announcement's SRV target is that name. The
			// registry applies the same rule to itself; the ordering here is what makes it true
			// of the table rather than merely of the caller.
			e.Announce = apps.Announce(s.m, flock)
		}
		if apps.Fronted(s.m) {
			e.Routes = []routes.Route{{
				Listen: routes.ListenName,
				To:     fmt.Sprintf("http://:%d", p.Port),
			}}
			// Gated: the reverse proxy admits the household's dashboard session and signs it in.
			e.Gate, e.GateHeader, e.GateByAddress = apps.Gate(s.m), apps.GateHeader(s.m), apps.GateByAddress(s.m)
			e.Open = apps.Open(s.m)
		}
		t.Apps = append(t.Apps, e)
	}
	return t
}

// flockName reads the flock's visible name out of the file net.mdnsname wrote, or "" if this node
// has none. Read rather than passed in: the host knows the name too (it minted it) and could hand
// it over with the converge, but then a node that promoted on its own — the whole case
// converge-at-promotion exists for — would render its routing table with no name in it. The name
// is guest-local state for exactly the reason the manifests are volume state: it must be readable
// by a node that nobody is talking to.
//
// An unreadable or nameless file yields "", which routes.HostNames turns into an app with no
// hostname — installed and reachable on its port, simply not yet named: the rule the reverse
// proxy already applies to the flock's own name, and the state of a node between install and its
// first name.
func flockName(x Executor) string {
	raw, err := x.ReadFile(mdnsEnvPath)
	if err != nil {
		return ""
	}
	for _, line := range nonEmptyLines(raw) {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), "FLOCK_NAME="); ok {
			return strings.Trim(strings.TrimSpace(v), `"`)
		}
	}
	return ""
}

// renameRoutes re-composes the hostnames in the existing routing table after a flock rename, and
// republishes them. It does not re-derive the table from the volume, the obvious shape and the
// wrong one: a rename can arrive on a Secondary, or on a Primary whose volume read hiccups, and
// re-rendering would then write an empty table over a good one — losing every route because a
// name changed. A rename changes names and nothing else, so it rewrites names and nothing else.
//
// An absent table is not an error: the node has never converged (or runs nothing), and the next
// converge composes the names from the file this rename has already written.
func renameRoutes(x Executor, flock string) {
	raw, err := x.ReadFile(routes.Path)
	if err != nil {
		return
	}
	t, err := routes.Parse(raw)
	if err != nil {
		log.Printf("mdns rename: the routing table does not parse (%v); leaving it for the next converge", err)
		return
	}
	for i := range t.Apps {
		t.Apps[i].Hosts = routes.HostNames(flock, t.Apps[i].Name)
	}
	if err := putRoutes(x, t); err != nil {
		log.Printf("mdns rename: %v; the routing table still carries the old names", err)
	}
}

// appHealthURL resolves where to ask one app whether it is serving, from the routing table this
// node last converged: the same table the reverse proxy routes on, so "is it healthy" and "where
// do requests go" can never be answered about two different addresses — which a caller-supplied
// URL allows by construction. It does not go through the reverse proxy: the probe is a direct GET
// from inside the guest, which is why an app the reverse proxy may not front is still probed here
// every cycle.
//
// An app that is not in the table, or that has no health endpoint, yields an error rather than
// an unhealthy verdict — see the verb for why that distinction is load-bearing.
func appHealthURL(x Executor, name string) (string, error) {
	raw, err := x.ReadFile(routes.Path)
	if err != nil {
		return "", fmt.Errorf("health: no routing table (%w)", err)
	}
	t, err := routes.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("health: %w", err)
	}
	s, ok := t.Get(name)
	if !ok {
		return "", fmt.Errorf("health: %s is not in this node's routing table", name)
	}
	if s.Health == "" {
		return "", fmt.Errorf("health: %s has no health endpoint to probe", name)
	}
	u, err := s.Resolve(s.Health)
	if err != nil {
		return "", fmt.Errorf("health: %w", err)
	}
	return u.String(), nil
}

// appHealth is app health, the one answer to "does this app work": the registry's
// override for a curated app that has one (apps.HealthOverride), otherwise the manifest's
// healthPath answering 200. The status report, the app-update gate and the history all ask here.
//
// An unresolvable app is an error, never a verdict (appHealthURL says why). A manifest
// that cannot be read on the volume leaves the default probe, which needs none.
//
// The whole answer, an override's included, takes at most healthBudget.
func appHealth(ctx context.Context, x Executor, app string) (apps.Health, error) {
	ctx, cancel := context.WithTimeout(ctx, healthBudget)
	defer cancel()
	url, err := appHealthURL(x, app)
	if err != nil {
		return apps.HealthUnknown, err
	}
	if raw, err := x.ReadFile(manifestPath(app)); err == nil {
		if m, _, err := manifest.Parse(raw); err == nil {
			if h, ok := apps.HealthOverride(ctx, x, m, m.Primary().Port); ok {
				return h, nil
			}
		}
	}
	if probeHTTPOK(ctx, url) {
		return apps.Healthy, nil
	}
	return apps.Unhealthy, nil
}

// ensurePodNetwork creates the podman network private pods join, if it is not already there.
//
// It is the node's job, never quadlet's: a `.network` unit would make network creation a
// side-effect of starting a pod -- the same trap `Image=foo.image` sets for pulls, where a unit
// that looks declarative reaches out and does something at the worst moment. Creating it here,
// once per converge and before anything starts, keeps promotion a sequence of steps that either
// work or say why. One network for the node, not one per app: the pool is a /24 and the
// addresses inside it are what separate apps, while a network each would spend a subnet to
// express the same thing.
//
// A network that exists on a different subnet fails the converge rather than being adopted: the
// addresses this node allocates come from the pool it was handed, so a network carrying another
// range would place every pod outside its own address -- reachable by nothing, with the routing
// table and the health probe both pointing where the app is not. That can only happen if the
// pool was redrawn under a live guest, and the honest answer is to refuse and name it.
func ensurePodNetwork(ctx context.Context, x Executor, pool string) error {
	want := pool + ".0/24"
	out, err := x.Run(ctx, "podman", "network", "inspect", quadlet.PodNetwork, "--format", "{{range .Subnets}}{{.Subnet}}{{end}}")
	if err == nil {
		if got := strings.TrimSpace(string(out)); got != want {
			return fmt.Errorf("converge: the %s network is on %s but this node allocates from %s; "+
				"the pod pool changed under a running guest", quadlet.PodNetwork, got, want)
		}
		return nil
	}
	if _, err := x.Run(ctx, "podman", "network", "create", "--subnet", want, quadlet.PodNetwork); err != nil {
		return fmt.Errorf("converge: create the %s network on %s: %w", quadlet.PodNetwork, want, err)
	}
	log.Printf("converge: created the %s pod network on %s", quadlet.PodNetwork, want)
	return nil
}

// needsPodNetwork reports whether any app on this node wants a private pod.
func needsPodNetwork(svcs []convergedApp) bool {
	for _, s := range svcs {
		if !s.m.HostNetwork() {
			return true
		}
	}
	return false
}

// podPool is the range this node allocates private app addresses from, as the first three
// octets, or "" if the host has sent none.
func podPool(x Executor) string {
	raw, err := x.ReadFile(podSubnetPath)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(raw))
}
