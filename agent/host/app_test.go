package host

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"briard.io/agent/apps"
	"briard.io/agent/drbd"
	"briard.io/agent/guestagent"
	"briard.io/agent/guestfirmware"
	"briard.io/agent/hass"
	"briard.io/agent/mosquitto"
	"briard.io/agent/quadlet"
	"briard.io/shared/api"
	"briard.io/shared/dashboard"
	"briard.io/shared/manifest"
	"briard.io/shared/model"
	"briard.io/shared/notify"
)

// fakeInstaller records the order of everything the install does — the install's correctness is
// an ordering property, so order is what the tests assert.
type fakeInstaller struct {
	warmedRefs []string     // refs handed to AppWarm, in order
	hold       func() error // blocks inside the budget (see beat_test.go)
	steps      []string
	primary    bool
	chainDown  bool // the node holds the disk with its promoter chain down: taking over
	active     bool
	healthy    bool
	// prior is the volume's recorded manifests, keyed by app name — absent = fresh install.
	// A map rather than one string because that is the shape the volume has: a fake holding
	// another app's manifest must not satisfy a read for this one.
	prior map[string]string
	// installedEr is what a read of the recorded manifest answers instead, when set.
	installedEr error
	// staged and rollbacks are the volume's staged installs (agent/guestagent/staging.go): the
	// manifest nothing has accepted yet, and the member that undoes its data.
	staged       map[string]string
	rollbacks    map[string]string
	commitEr     error
	oldGuest     bool     // does not advertise app.installed -- an install must refuse it outright
	noMember     bool     // advertises everything but data.member: a guest older than the ring
	noSweep      bool     // advertises data.restore but not data.replace: cannot sweep a member
	noQuiesce    bool     // advertises the ring but not the quiesced take: the nightly falls back
	held         bool     // the app held still across a quiesced take
	quiesceEr    error    // the quiesced take failed outright
	swept        []string // the relative paths each Restore was asked to remove from the member
	free         int64    // what storage.free reports as free (0 does not mean plenty; tests set it)
	freeErr      error    // storage.free failing: the gate logs and the install proceeds unmeasured
	staleRemoved []string // unit files a render was told to remove: the collateral surface
	manifests    []string
	healthURL    string
	healthOf     string
	healthEr     error // AppHealthOf fails with this, before any verdict (a dead channel)
	renderEr     error
	provEr       error
	convergeEr   error
	// convergeSkips are the apps converge reports it could not prepare, having started the
	// rest. An install whose own app is named there must fail: the node is still serving the
	// prior version.
	convergeSkips []string
	discardEr     error
	warmEr        error
	restoreEr     error
	members       []quadlet.SnapshotEntry // the ring data.members answers with
	membersEr     error
	nightEr       error    // a night of the backup that cannot be read into the ring
	ensureEr      error    // an image that cannot be fetched: the restore must refuse before stopping
	sidecars      []string // the member metadata handed to Snapshot, in order
	snapEr        error    // the rollback-point snapshot failing: the upgrade stops the app before taking it, so the undo must restart it
	// readiness is the S1 differential sample, queued: the first call answers with the first
	// element, the next with the second. Two calls per gated install (baseline, then settled),
	// so a two-element queue is one whole verdict.
	readiness   [][]hass.Entry
	readinessEr error
	// the probe half: what the app is holding, and the two ways it can be broken.
	stored       string
	notServing   bool
	loseState    bool
	readinessHit int
	// the nudge half: a guest whose volume has no Home Assistant to tell, and one whose
	// Home Assistant would not take the event.
	noHass  bool
	nudgeEr error
}

func (f *fakeInstaller) HassReadiness(_ context.Context, port int) ([]hass.Entry, error) {
	f.steps = append(f.steps, fmt.Sprintf("readiness:%s:%d", hass.Name, port))
	f.readinessHit++
	if f.readinessEr != nil {
		return nil, f.readinessEr
	}
	if f.readinessHit <= len(f.readiness) {
		return f.readiness[f.readinessHit-1], nil
	}
	return nil, nil
}

// The probe half. The default is an app that holds what it is given, so the one broker upgrade
// in this file (TestUpgradeOfAnUnknownAppIsFloorOnly) passes its probe; a test can make the
// broker lose its state by setting loseState.
func (f *fakeInstaller) MosquittoProbe(_ context.Context, token string) (mosquitto.Sample, error) {
	if token != "" {
		f.stored = token
	}
	if f.loseState {
		f.stored = ""
	}
	return mosquitto.Sample{Serving: !f.notServing, Token: f.stored}, nil
}

// The push direction. `told` is what a guest with Home Assistant on its volume answers;
// the default here is a node that has one, so the install path's call is visible in `steps`.
func (f *fakeInstaller) HassNudge(context.Context) (bool, error) {
	f.steps = append(f.steps, "nudge")
	if f.nudgeEr != nil {
		return false, f.nudgeEr
	}
	return !f.noHass, nil
}

func (f *fakeInstaller) Status(context.Context, string) (model.QuorumState, error) {
	f.steps = append(f.steps, "status")
	return model.QuorumState{Primary: f.primary, Quorate: true, ChainDown: f.chainDown}, nil
}

func (f *fakeInstaller) AppRender(_ context.Context, _ map[string]string, stale []string) error {
	if f.hold != nil {
		if err := f.hold(); err != nil {
			return err
		}
	}
	f.steps = append(f.steps, "render")
	f.staleRemoved = append(f.staleRemoved, stale...)
	return f.renderEr
}
func (f *fakeInstaller) AppProvision(_ context.Context, name, _ string, _ []string, manifest string) error {
	f.steps = append(f.steps, "provision:"+name) // the NAME decides which identity file is written
	f.manifests = append(f.manifests, manifest)  // records what identity the volume ends up holding
	return f.provEr
}

// AppInstalled answers for the app it is asked about: another app's manifest cannot stand in
// for this one's.
func (f *fakeInstaller) AppInstalled(_ context.Context, name string) (string, error) {
	f.steps = append(f.steps, "installed?:"+name)
	if f.installedEr != nil {
		return "", f.installedEr
	}
	return f.prior[name], nil
}
func (f *fakeInstaller) SupportsAppInstalled() bool { return !f.oldGuest }
func (f *fakeInstaller) AppList(context.Context) ([]string, error) {
	names := make([]string, 0, len(f.prior))
	for n := range f.prior {
		names = append(names, n)
	}
	sort.Strings(names)
	return names, nil
}
func (f *fakeInstaller) SupportsAppList() bool { return !f.oldGuest }
func (f *fakeInstaller) RemoveImage(_ context.Context, ref string) (bool, error) {
	f.steps = append(f.steps, "rmi:"+ref)
	return false, nil
}
func (f *fakeInstaller) SupportsImageRemove() bool    { return !f.oldGuest }
func (f *fakeInstaller) SupportsSnapshotMember() bool { return !f.oldGuest && !f.noMember }
func (f *fakeInstaller) AppStop(_ context.Context, unit string) error {
	f.steps = append(f.steps, "stop:"+unit)
	return nil
}
func (f *fakeInstaller) Snapshot(_ context.Context, _, dest, sidecar string) error {
	f.steps = append(f.steps, "snapshot:"+dest)
	f.sidecars = append(f.sidecars, sidecar) // what the picker reads back
	return f.snapEr
}
func (f *fakeInstaller) Restore(_ context.Context, _, src string, sweep []string) error {
	f.steps = append(f.steps, "restore:"+src)
	f.swept = append(f.swept, sweep...)
	return f.restoreEr
}

// RestoreWithoutSweep records itself differently on purpose: "the old verb was used" is the fact
// the revert's fallback case is about, and a step that read the same as the swept one would make
// that case unable to fail.
func (f *fakeInstaller) RestoreWithoutSweep(_ context.Context, _, src string) error {
	f.steps = append(f.steps, "restore-unswept:"+src)
	return f.restoreEr
}
func (f *fakeInstaller) SupportsRestoreSweep() bool { return !f.oldGuest && !f.noSweep }

// The quiesced take. `held` is what the fake app reports, and the sidecar is
// recorded with the class the guest would have written — upgraded only when it held, which is the
// property the host's side of this must not be able to fake.
func (f *fakeInstaller) QuiescedSnapshot(_ context.Context, app, _, dest, sidecar string) (bool, string, error) {
	f.steps = append(f.steps, "quiesced-snapshot:"+dest)
	if f.quiesceEr != nil {
		return false, "", f.quiesceEr
	}
	if f.held {
		var meta quadlet.SnapshotMeta
		if err := json.Unmarshal([]byte(sidecar), &meta); err == nil {
			meta.Consistency = quadlet.Quiesced
			up, _ := json.Marshal(meta)
			sidecar = string(up)
		}
	}
	f.sidecars = append(f.sidecars, sidecar)
	if f.held {
		return true, "", nil
	}
	return false, app + " did not hold still", nil
}
func (f *fakeInstaller) SupportsQuiescedSnapshot() bool { return !f.oldGuest && !f.noQuiesce }
func (f *fakeInstaller) ReactorActive(context.Context) (bool, error) {
	f.steps = append(f.steps, "active?")
	return f.active, nil
}

// AppConverge is what an install does instead of rewriting the promoter chain: the volume
// is written first, and this tells the node to re-read it.
func (f *fakeInstaller) AppConverge(_ context.Context, live string) ([]string, error) {
	if live != "" {
		f.steps = append(f.steps, "converge:"+live)
	} else {
		f.steps = append(f.steps, "converge")
	}
	return f.convergeSkips, f.convergeEr
}
func (f *fakeInstaller) SupportsAppConverge() bool { return !f.oldGuest }
func (f *fakeInstaller) AppStage(_ context.Context, name, _ string, _ []string, manifest, rollback string) error {
	f.steps = append(f.steps, "stage:"+name)
	f.manifests = append(f.manifests, manifest)
	if f.provEr != nil {
		return f.provEr
	}
	if f.staged == nil {
		f.staged, f.rollbacks = map[string]string{}, map[string]string{}
	}
	f.staged[name], f.rollbacks[name] = manifest, rollback
	return nil
}
func (f *fakeInstaller) AppCommit(_ context.Context, name string) error {
	f.steps = append(f.steps, "commit:"+name)
	if f.commitEr != nil {
		return f.commitEr
	}
	if f.prior == nil {
		f.prior = map[string]string{}
	}
	f.prior[name] = f.staged[name]
	delete(f.staged, name)
	delete(f.rollbacks, name)
	return nil
}
func (f *fakeInstaller) AppDiscard(_ context.Context, name string) error {
	f.steps = append(f.steps, "discard:"+name)
	if f.discardEr != nil {
		return f.discardEr
	}
	delete(f.staged, name)
	delete(f.rollbacks, name)
	return nil
}
func (f *fakeInstaller) AppPending(context.Context) ([]guestagent.PendingInstall, error) {
	f.steps = append(f.steps, "pending?")
	var out []guestagent.PendingInstall
	for n, m := range f.staged {
		out = append(out, guestagent.PendingInstall{Name: n, Staged: m, Accepted: f.prior[n], Rollback: f.rollbacks[n]})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}
func (f *fakeInstaller) AppStart(_ context.Context, unit string) error {
	f.steps = append(f.steps, "warm:"+unit)
	return f.warmEr
}

// AppWarm records the ref alongside the unit, because the whole point of the verb is that the
// two are checked and acted on separately -- a fake that dropped the ref could not tell an
// ensure-present apart from an unconditional start.
func (f *fakeInstaller) AppWarm(_ context.Context, unit, ref string) error {
	f.steps = append(f.steps, "warm:"+unit)
	f.warmedRefs = append(f.warmedRefs, ref)
	return f.warmEr
}
func (f *fakeInstaller) AppHealth(_ context.Context, url string) (bool, error) {
	f.steps = append(f.steps, "health")
	f.healthURL = url // the gate must probe the app, not the reverse proxy
	if !f.healthy {
		return false, errors.New("not ready")
	}
	return true, nil
}

// AppHealthOf is the by-name probe the install gate uses: the guest resolves the
// address from its routing table, so what the host is asserted to have asked for is an app,
// never a URL it assembled.
func (f *fakeInstaller) AppHealthOf(_ context.Context, app string) (apps.Health, error) {
	f.steps = append(f.steps, "health")
	f.healthOf = app
	if f.healthEr != nil {
		return apps.HealthUnknown, f.healthEr
	}
	if !f.healthy {
		return apps.HealthUnknown, errors.New("not ready")
	}
	return apps.Healthy, nil
}

// The app-install path has no opinion about names. "" -- this node publishes none -- is the
// honest answer here; a fixture name could be mistaken for an assertion that one was published.
func (f *fakeInstaller) MDNSPublished(context.Context) (string, error)  { return "", nil }
func (f *fakeInstaller) MDNSOther(context.Context) (string, error)      { return "", nil }
func (f *fakeInstaller) IPv6(context.Context, string) ([]string, error) { return nil, nil }

// catalogFor stands up a signed catalog of these apps -- a list naming each one's version and
// the version files beside it -- and returns a Config wired to it.
func catalogFor(t *testing.T, ms ...manifest.Manifest) Config {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	var idx manifest.Index
	for _, m := range ms {
		body, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		_, id, err := manifest.Parse(body)
		if err != nil {
			t.Fatal(err)
		}
		// A file naming no version of its own is named by its shown version and identity.
		v := m.Version
		if v == "" {
			v = m.Shown() + "." + string(id)[len("sha256:"):][:7]
		}
		idx.Apps = append(idx.Apps, manifest.App{Name: m.Name, Available: true, Version: v, Identity: id,
			Title: m.Name, Functionality: "an app under test", Description: "A test app.", Homepage: "https://example.org"})
		mux.HandleFunc("/catalog/"+m.Name+"/"+v+".json", func(w http.ResponseWriter, _ *http.Request) { w.Write(body) })
	}
	list, err := json.Marshal(idx)
	if err != nil {
		t.Fatal(err)
	}
	sig := ed25519.Sign(priv, list)
	mux.HandleFunc("/catalog/latest.json", func(w http.ResponseWriter, _ *http.Request) { w.Write(list) })
	mux.HandleFunc("/catalog/latest.json.sig", func(w http.ResponseWriter, _ *http.Request) { w.Write(sig) })
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return Config{
		CatalogURL:    srv.URL + "/catalog/latest.json",
		UpdateKeyring: pemKey(t, pub),
		Resource:      drbd.Resource{Name: "r0", Device: "/dev/drbd0", Peers: []drbd.Peer{{Name: "n1", Address: "127.0.0.1:7789", Disk: drbd.DataDevice}}},
		Promoter:      promoterUnits(),
		HealthURL:     "http://192.168.1.100/healthz",
		AppCache:      "", // off: these tests assert orchestration, not persistence
		clock:         func() time.Time { return fixedNow },
	}
}

// fixedNow pins the moment a ring member is named for. A member's name carries its timestamp,
// so without a pinned clock a test can only assert the shape of the name it was
// handed — which is not an assertion about the name the product chose.
var fixedNow = time.Date(2026, 9, 22, 10, 30, 0, 0, time.UTC)

// wantMember is the member the product must name, derived the way the product derives it.
// Restating the path as a literal is what a rename makes vacuous: a literal asserts that
// somebody typed the same string twice, never that the caller and the renderer agree.
func wantMember(app string, tr quadlet.Trigger) string {
	return quadlet.SnapshotMember(app, tr, fixedNow)
}

// pemKey encodes a public key the way the release keyring expects it (PKIX "PUBLIC KEY").
func pemKey(t *testing.T, pub ed25519.PublicKey) []byte {
	t.Helper()
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})
}

func testManifest() manifest.Manifest {
	return manifest.Manifest{
		Name: "home-assistant", Version: "2026.7.1",
		Containers: []manifest.Container{{
			Name: "ha", Image: "ghcr.io/x/ha@sha256:" + strings.Repeat("a", 64),
			Mounts: []manifest.Mount{{Tier: manifest.TierData, Dir: "ha", Path: "/config"}}, Primary: true, Port: 8123, HealthPath: "/manifest.json",
		}},
	}
}

func installApp(cfg Config, f *fakeInstaller) api.DirectiveOutcome {
	d := api.Directive{ID: "d1", Kind: api.DirectiveAppInstall, Payload: "home-assistant"}
	return cfg.applyAppInstall(context.Background(), f, d, nil, func(string, ...any) {})
}

// TestInstallOrdersTheSteps is the core contract: no maintenance bracket. An install writes the
// volume and then tells the node to re-read it, so nothing may reach the volume until the units
// and the image exist, and converge must come after the manifest it is meant to find.
func TestInstallOrdersTheSteps(t *testing.T) {
	f := &fakeInstaller{primary: true, active: true, healthy: true}
	cfg := catalogFor(t, testManifest())
	if o := installApp(cfg, f); o.State != api.OutcomeDone {
		t.Fatalf("outcome = %+v, want done", o)
	}
	// A fresh install: read the (empty) installed manifest, render+warm (also the prewarm every
	// node does), stage, converge it live, gate, commit. No snapshot: nothing is installed yet to
	// roll back to. No pause/quiesce/rewrite: the chain is static, and stopping running containers
	// is converge's job on the apps whose rendering actually changed.
	want := []string{
		"active?", "installed?:home-assistant", "render", "warm:briard-home-assistant-ha-image.service", "status", "stage:home-assistant",
		"converge:home-assistant", "health", "commit:home-assistant", "nudge",
	}
	if strings.Join(f.steps, ",") != strings.Join(want, ",") {
		t.Fatalf("steps = %v\nwant   %v", f.steps, want)
	}
	// The gate probes the app's own endpoint (manifest port + healthPath, in-guest), never the
	// reverse proxy at the VIP, which does not reflect a runtime-installed app.
	if f.healthOf != "home-assistant" {
		t.Fatalf("health probe asked about %q, want the installed app by name", f.healthOf)
	}
	// The chain is not touched: the steps above hold no rewrite of it, and the installed app is
	// not a member of it, which is what makes an app crash unable to demote the node. (cfg is a
	// copy here, so reading cfg.Promoter back could never show a change.)
}

// TestAFailedNudgeDoesNotFailTheInstall. The app is already installed and serving when the nudge
// runs, and a Home Assistant that would not take the event picks the change up at its next start.
// Failing the install would revert a working app because a courtesy call did not connect.
func TestAFailedNudgeDoesNotFailTheInstall(t *testing.T) {
	f := &fakeInstaller{primary: true, active: true, healthy: true, nudgeEr: errors.New("connection refused")}
	if o := installApp(catalogFor(t, testManifest()), f); o.State != api.OutcomeDone {
		t.Fatalf("outcome = %+v, want done — a refused nudge reverted a healthy install", o)
	}
}

// TestTheNudgeIsFiredAfterTheGates, and on every install. After, because an app that failed its
// gate is reverted and there is nothing to tell Home Assistant about. Every install, whatever the
// app: the caller holds no table of which app implies what, the signal carries nothing, and the
// guest answers "nobody to tell" for a node with no Home Assistant on its volume (noHass here).
func TestTheNudgeIsFiredAfterTheGates(t *testing.T) {
	cfg := catalogFor(t, testManifest())
	f := &fakeInstaller{primary: true, active: true, healthy: false}
	// A short budget rather than the 5-minute health gate, the way the revert tests below bound
	// theirs: what is under test is which steps ran, not how long the gate waits.
	o := func() api.DirectiveOutcome {
		d := api.Directive{ID: "d1", Kind: api.DirectiveAppInstall, Payload: "home-assistant"}
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		defer cancel()
		return cfg.applyAppInstall(ctx, f, d, nil, func(string, ...any) {})
	}()
	if o.State != api.OutcomeRolledBack {
		t.Fatalf("outcome = %+v, want rolled-back", o)
	}
	if slices.Contains(f.steps, "nudge") {
		t.Fatalf("an install that failed its health gate still nudged Home Assistant: %v", f.steps)
	}
	f = &fakeInstaller{primary: true, active: true, healthy: true, noHass: true}
	if o := installApp(catalogFor(t, testManifest()), f); o.State != api.OutcomeDone {
		t.Fatalf("outcome = %+v, want done", o)
	}
	if !slices.Contains(f.steps, "nudge") {
		t.Fatalf("a node with no Home Assistant was not asked; the caller is deciding what only the volume knows: %v", f.steps)
	}
}

// TestInstallWarmsBeforeTouchingTheVolume is the offline case. No unit pulls an image on its
// own (the .image units carry no [Install] section and the containers run Pull=never), so the
// install ensures its images itself, where a human is watching and the CLI can report it. An
// unreachable image must abort before the volume is written: a node whose install failed for
// want of a network must be exactly as it was, not left with the volume naming an app whose image
// nobody has (under converge-at-promotion every future promotion, on every node, renders from
// the volume).
func TestInstallWarmsBeforeTouchingTheVolume(t *testing.T) {
	f := &fakeInstaller{primary: true, active: true, healthy: true, warmEr: errors.New("no route to host")}
	o := installApp(catalogFor(t, testManifest()), f)
	if o.State != api.OutcomeFailed || !strings.Contains(o.Detail, "warm image") {
		t.Fatalf("outcome = %+v, want a failure naming the image warm", o)
	}
	joined := strings.Join(f.steps, ",")
	for _, forbidden := range []string{"converge", "provision", "stage:"} {
		if strings.Contains(joined, forbidden) {
			t.Fatalf("a failed warm still ran %q — the node was changed by a failed install: %v", forbidden, f.steps)
		}
	}
}

// TestInstallRefusesWhenTheBracketIsOpen is the interim guard, refusing before writing anything:
// a refusal must leave the node exactly as it was. An install does not pause the promoter itself,
// but the guard stands deliberately: a paused promoter means an OS upgrade is in flight, and a
// second operation on that node is the overlap it serialises. Dropping it because an install
// takes no bracket would quietly widen concurrency.
func TestInstallRefusesWhenTheBracketIsOpen(t *testing.T) {
	f := &fakeInstaller{primary: true, active: false, healthy: true}
	o := installApp(catalogFor(t, testManifest()), f)
	if o.State != api.OutcomeFailed || !strings.Contains(o.Detail, "already paused") {
		t.Fatalf("outcome = %+v, want a failure naming the open bracket", o)
	}
	for _, s := range f.steps {
		if s == "render" || strings.HasPrefix(s, "provision") || strings.HasPrefix(s, "stage:") || strings.HasPrefix(s, "converge") {
			t.Fatalf("refusal still touched the node: %v", f.steps)
		}
	}
}

// TestInstallRevertsOnAFailedHealthGate: an app that does not come up must leave the node as it
// was — the stage discarded, the volume re-read. "Failed install" and "broken node" must not be
// the same event, which is why the outcome is rolled-back rather than failed.
func TestInstallRevertsOnAFailedHealthGate(t *testing.T) {
	cfg := catalogFor(t, testManifest())
	cfg.HealthURL = "http://192.168.1.100/healthz"
	f := &fakeInstaller{primary: true, active: true, healthy: false}
	// A short budget rather than a cancelled context: the fetch must still succeed, then the gate
	// gives up and the revert still runs, on its own detached deadline, since the one it inherited
	// is exactly what just expired.
	o := func() api.DirectiveOutcome {
		d := api.Directive{ID: "d1", Kind: api.DirectiveAppInstall, Payload: "home-assistant"}
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		defer cancel()
		return cfg.applyAppInstall(ctx, f, d, nil, func(string, ...any) {})
	}()
	if o.State != api.OutcomeRolledBack {
		t.Fatalf("outcome = %+v, want rolled-back", o)
	}
	// The revert converges a second time, which puts the node back (there is no chain to rewrite):
	// the stage is discarded first and the volume then re-read. It never commits.
	joined := strings.Join(f.steps, ",")
	if n := strings.Count(joined, "converge"); n != 2 {
		t.Fatalf("converged %d times, want 2 (install then revert): %v", n, f.steps)
	}
	if strings.Contains(joined, "commit:") {
		t.Fatalf("a failed install was committed: %v", f.steps)
	}
	// The discard reaches the volume before the re-converge, not after it. Reversed, the re-converge
	// would hold the app back as still pending and nothing would start it.
	if fi, ci := strings.Index(joined, "discard:"), strings.LastIndex(joined, "converge"); fi < 0 || fi > ci {
		t.Fatalf("the stage was not discarded before the re-converge: %v", f.steps)
	}
}

// priorManifest is the same app at an earlier version — a real upgrade target (same name ⇒
// same unit names + DataRoot, different bytes so priorApp treats it as a rollback point) — as
// the volume records it before an upgrade: keyed by app name. The raw bytes come back too,
// because the assertions compare against exactly what the rollback must re-record.
func priorManifest(t *testing.T) (map[string]string, string) {
	t.Helper()
	m := testManifest()
	m.Version = "2026.6.0"
	body, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return map[string]string{m.Name: string(body)}, string(body)
}

// TestUpgradeRollsBackDataAndManifest is the (i) contract at the orchestration layer: a broken
// upgrade must put back the prior app's data and identity, not merely take the new one out of
// the chain. The path snapshots before the switch and, on a tripped gate, restores the subvolume
// and re-records the prior manifest: the app-level twin of the {code+data} OS rollback.
// app-install-broken.nix proves the real btrfs/quadlet/reverse-proxy mechanics; this asserts the
// host drives them in the right order.
func TestUpgradeRollsBackDataAndManifest(t *testing.T) {
	prior, priorRaw := priorManifest(t)
	cfg := catalogFor(t, testManifest())
	f := &fakeInstaller{primary: true, active: true, healthy: false, prior: prior}
	o := func() api.DirectiveOutcome {
		d := api.Directive{ID: "d1", Kind: api.DirectiveAppInstall, Payload: "home-assistant"}
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		defer cancel()
		return cfg.applyAppInstall(ctx, f, d, nil, func(string, ...any) {})
	}()
	if o.State != api.OutcomeRolledBack {
		t.Fatalf("outcome = %+v, want rolled-back", o)
	}
	joined := strings.Join(f.steps, ",")
	snap := "snapshot:" + wantMember("home-assistant", quadlet.TriggerAppUpdateBefore)
	// The rollback point is taken before the volume is written (stage) and before the switch.
	si, pi := strings.Index(joined, snap), strings.Index(joined, "stage:")
	if si < 0 || pi < 0 || si > pi {
		t.Fatalf("snapshot must precede the stage: %v", f.steps)
	}
	// The data is rolled back from that exact snapshot.
	if !strings.Contains(joined, "restore:"+wantMember("home-assistant", quadlet.TriggerAppUpdateBefore)) {
		t.Fatalf("a failed upgrade did not restore the data subvolume: %v", f.steps)
	}
	// The volume ends up holding the prior manifest and nothing staged — the identity was never
	// moved off it, and the undo read its rollback point from the volume, not from memory.
	if f.prior["home-assistant"] != priorRaw || len(f.staged) != 0 {
		t.Fatalf("volume after the revert: accepted %q, staged %v", f.prior["home-assistant"], f.staged)
	}
	// Converged twice: forward (onto the new manifest) and again on the revert (onto the prior
	// one, re-recorded above). No pause/resume pair, because there is no bracket to hold.
	if n := strings.Count(joined, "converge"); n != 2 {
		t.Fatalf("converged %d times, want 2 (install then revert): %v", n, f.steps)
	}
	// Never the pod, only its container: stopping the pod makes podman kill its members out from
	// under their units, each landing in `failed` rather than stopping cleanly, and the container
	// is what holds the data bind the restore needs released.
	if strings.Contains(joined, "stop:briard-home-assistant-pod.service") {
		t.Fatalf("quiesce stopped the POD — that unmounts the shared volume: %v", f.steps)
	}
	if !strings.Contains(joined, "stop:briard-home-assistant-ha.service") {
		t.Fatalf("quiesce never stopped the container, so the data bind was never released: %v", f.steps)
	}
}

// TestUpgradeDoesNotConvergeIfDataCannotRestore: if the data rollback itself fails, the revert
// must not put the prior app back, which would run on the poisoned data. It stops and reports
// both failures, and simply does not converge: the one app stays down for a human, while the node
// keeps serving everything else and keeps its ability to fail over.
func TestUpgradeDoesNotConvergeIfDataCannotRestore(t *testing.T) {
	cfg := catalogFor(t, testManifest())
	f := &fakeInstaller{primary: true, active: true, healthy: false, prior: mustPrior(t), restoreEr: errors.New("btrfs: cannot delete subvolume")}
	o := func() api.DirectiveOutcome {
		d := api.Directive{ID: "d1", Kind: api.DirectiveAppInstall, Payload: "home-assistant"}
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		defer cancel()
		return cfg.applyAppInstall(ctx, f, d, nil, func(string, ...any) {})
	}()
	if o.State != api.OutcomeFailed || !strings.Contains(o.Detail, "restore the data subvolume") {
		t.Fatalf("outcome = %+v, want a failure naming the data restore", o)
	}
	// Only the forward converge ran; the revert deliberately did not converge back.
	if n := strings.Count(strings.Join(f.steps, ","), "converge"); n != 1 {
		t.Fatalf("converged %d times, want 1 — the revert must NOT restart the app onto un-restored data: %v", n, f.steps)
	}
}

// TestAFailedFreshInstallLeavesNothingOnTheVolume: under converge the volume is the truth, so a
// manifest nobody removed is an app every future promotion, on every node in the flock, renders
// and tries to start. A failed fresh install must remove the identity, not merely stop the units.
func TestAFailedFreshInstallLeavesNothingOnTheVolume(t *testing.T) {
	cfg := catalogFor(t, testManifest())
	f := &fakeInstaller{primary: true, active: true, healthy: false} // no prior => a fresh install
	o := func() api.DirectiveOutcome {
		d := api.Directive{ID: "d1", Kind: api.DirectiveAppInstall, Payload: "home-assistant"}
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		defer cancel()
		return cfg.applyAppInstall(ctx, f, d, nil, func(string, ...any) {})
	}()
	if o.State != api.OutcomeRolledBack {
		t.Fatalf("outcome = %+v, want rolled-back", o)
	}
	if _, ok := f.prior["home-assistant"]; ok || len(f.staged) != 0 {
		t.Fatalf("the failed app is still recorded on the volume: accepted %v, staged %v", f.prior, f.staged)
	}
}

// TestInstallOnSecondaryRendersButDoesNotProvision: the volume is mounted only on the Primary, so
// a secondary takes its units and stops. It must not write the volume: the primary owns that.
func TestInstallOnSecondaryRendersButDoesNotProvision(t *testing.T) {
	f := &fakeInstaller{primary: false, active: true, healthy: true}
	o := installApp(catalogFor(t, testManifest()), f)
	if o.State != api.OutcomeDone {
		t.Fatalf("outcome = %+v, want done (units rendered)", o)
	}
	joined := strings.Join(f.steps, ",")
	if !strings.Contains(joined, "render") {
		t.Fatalf("secondary did not render its units: %v", f.steps)
	}
	for _, forbidden := range []string{"provision", "stage:", "pause", "adjust"} {
		if strings.Contains(joined, forbidden) {
			t.Fatalf("secondary ran %q: %v", forbidden, f.steps)
		}
	}
}

// TestInstallRefusesWhileTakingOver: a node that holds the disk with its chain down is neither a
// standby nor serving. Answering "units rendered (not serving)" there would tell the admin it was
// done while nothing was provisioned anywhere, so the install fails, visibly, before it touches the
// volume.
func TestInstallRefusesWhileTakingOver(t *testing.T) {
	f := &fakeInstaller{primary: true, chainDown: true, active: true, healthy: true}
	o := installApp(catalogFor(t, testManifest()), f)
	if o.State != api.OutcomeFailed || !strings.Contains(o.Detail, "not serving it yet") {
		t.Fatalf("outcome = %+v, want a refusal naming the takeover", o)
	}
	for _, forbidden := range []string{"provision", "stage:", "pause", "adjust"} {
		if strings.Contains(strings.Join(f.steps, ","), forbidden) {
			t.Fatalf("a node taking over ran %q: %v", forbidden, f.steps)
		}
	}
}

// TestInstallRefusesAnUnsignedCatalog: the manifest's trust root is the release keyring, and a
// node with none must refuse rather than install unverified content.
func TestInstallRefusesAnUnsignedCatalog(t *testing.T) {
	cfg := catalogFor(t, testManifest())
	cfg.UpdateKeyring = nil
	f := &fakeInstaller{primary: true, active: true, healthy: true}
	if o := installApp(cfg, f); o.State != api.OutcomeFailed {
		t.Fatalf("outcome = %+v, want a refusal with no keyring", o)
	}
	if len(f.steps) != 0 {
		t.Fatalf("touched the node despite refusing: %v", f.steps)
	}
}

func TestInstallRefusesNoName(t *testing.T) {
	f := &fakeInstaller{primary: true, active: true}
	d := api.Directive{ID: "d1", Kind: api.DirectiveAppInstall}
	if o := catalogFor(t, testManifest()).applyAppInstall(context.Background(), f, d, nil, func(string, ...any) {}); o.State != api.OutcomeFailed {
		t.Fatalf("outcome = %+v, want failed", o)
	}
}

func prewarm(cfg Config, f *fakeInstaller) api.DirectiveOutcome {
	d := api.Directive{ID: "p1", Kind: api.DirectiveAppPrewarm, Payload: "home-assistant"}
	return cfg.applyAppPrewarm(context.Background(), f, d, func(string, ...any) {})
}

// Prewarm is the warm-standby half alone. The exact step list is asserted because touching
// nothing else (no stage or provision, which write the volume; no converge; no health gate) is
// what makes it safe to fan out to every anchor, the serving one included. An extra step here is
// a directive that can disturb a serving home.
func TestPrewarmRendersAndWarmsAndNothingElse(t *testing.T) {
	f := &fakeInstaller{primary: true, active: true, healthy: true}
	if o := prewarm(catalogFor(t, testManifest()), f); o.State != api.OutcomeDone {
		t.Fatalf("outcome = %+v, want done", o)
	}
	want := []string{"render", "warm:briard-home-assistant-ha-image.service"}
	if strings.Join(f.steps, ",") != strings.Join(want, ",") {
		t.Fatalf("steps = %v\nwant   %v", f.steps, want)
	}
	if strings.Contains(strings.Join(f.steps, ","), "converge") {
		t.Errorf("prewarm converged the node — it must change nothing this node is serving: %v", f.steps)
	}
	if len(f.manifests) != 0 {
		t.Errorf("prewarm wrote a manifest to the volume: %v", f.manifests)
	}
}

// Role-independence is the safety property, and this is its guard. A node's role can change
// while a directive sits queued (drbd-reactor promotes on quorum events, nobody's decision to
// schedule). Were a prewarm "an install on a node that happens to be Secondary", a promotion in
// that window would silently turn a download into stage + converge + health gate, on a node
// mid-failover. If these two step lists ever diverge, that race is open.
func TestPrewarmIsIdenticalOnAPrimaryAndASecondary(t *testing.T) {
	var steps [2]string
	for i, primary := range []bool{true, false} {
		f := &fakeInstaller{primary: primary, active: true, healthy: true}
		if o := prewarm(catalogFor(t, testManifest()), f); o.State != api.OutcomeDone {
			t.Fatalf("primary=%v: outcome = %+v, want done", primary, o)
		}
		steps[i] = strings.Join(f.steps, ",")
	}
	if steps[0] != steps[1] {
		t.Errorf("prewarm differs by role:\n primary   %s\n secondary %s", steps[0], steps[1])
	}
}

// A prewarm that cannot pull must fail, not report done. The cloud gates the install on these
// outcomes, so a peer that quietly reported success while holding no image would let the whole
// two-phase sequence certify a home that cannot fail over — the exact thing it exists to prevent.
func TestPrewarmFailsWhenTheImageCannotBeWarmed(t *testing.T) {
	f := &fakeInstaller{primary: false, active: true, warmEr: errors.New("no route to host")}
	o := prewarm(catalogFor(t, testManifest()), f)
	if o.State != api.OutcomeFailed || !strings.Contains(o.Detail, "warm image") {
		t.Fatalf("outcome = %+v, want failed naming the warm", o)
	}
}

// cacheApp must never damage the manifest it already holds. A bare WriteFile truncates the
// target first, so a crash inside the write leaves half a manifest -- which installedApps reads
// as "this app is not installed", silently, on a node whose replicated manifest still names
// what it is meant to be running. A directory on the temp path forces the failure after the
// caller has committed to the write. Deliberately two-sided: a bare WriteFile returns nil and
// overwrites, so it fails the first check, not merely the second.
func TestCacheAppFailureKeepsThePriorManifest(t *testing.T) {
	dir := t.TempDir()
	cfg := Config{AppCache: dir}
	path := cfg.manifestPath("home-assistant")
	prior := []byte(`{"name":"home-assistant"}`)
	if err := cfg.cacheApp("home-assistant", prior); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path + ".tmp"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("temp file lingered after a good write: %v", err)
	}
	if err := os.Mkdir(path+".tmp", 0o755); err != nil { // the staging path is now unusable
		t.Fatal(err)
	}
	if err := cfg.cacheApp("home-assistant", []byte(`{"name":"home-assistant","v":2}`)); err == nil {
		t.Fatal("cacheApp onto a blocked temp path returned nil, want an error")
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("prior manifest unreadable after a failed cache write: %v", err)
	}
	if string(got) != string(prior) {
		t.Errorf("failed cache write damaged the manifest: got %q, want the prior %q", got, prior)
	}
}

// An app installed at runtime must land in the live config immediately, not at the next agent
// restart. Without it the gap is invisible in the log: everything the loop derives from cfg.Apps
// (the status report's apps, each app's footprint) leaves the new app out until a restart.
func TestAdoptInstalledAppRefreshesLiveConfig(t *testing.T) {
	dir := t.TempDir()
	raw := []byte(`{"name":"home-assistant","version":"2026.7.1","containers":[` +
		`{"name":"app","image":"ghcr.io/home-assistant/home-assistant@sha256:` +
		`f73512ba4fe06bb4d57636fe3578d0820cdec46f81e8f837ab59e451662ff3cb",` +
		`"mounts":[{"tier":"data","dir":"app","path":"/config"}],"primary":true,"port":8123,"healthPath":"/manifest.json"}]}`)
	if err := os.WriteFile(filepath.Join(dir, "home-assistant.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	logf := func(string, ...any) {}
	done := api.DirectiveOutcome{State: api.OutcomeDone}
	install := api.Directive{Kind: api.DirectiveAppInstall}

	t.Run("adopts on a completed install", func(t *testing.T) {
		cfg := Config{AppCache: dir, Promoter: promoterUnits()}
		cfg.adoptInstalledApps(install, done, logf)
		if len(cfg.Apps) != 1 {
			t.Fatalf("Apps = %+v, want the one installed app", cfg.Apps)
		}
		if cfg.Apps[0].Name != "home-assistant" {
			t.Fatalf("Apps[0].Name = %q, want the installed app", cfg.Apps[0].Name)
		}
		if got := cfg.Apps[0].ServingUnit(); got != "briard-home-assistant-app.service" {
			t.Errorf("ServingUnit() = %q, want the rendered container unit", got)
		}
		if len(cfg.AppRendered.Units) == 0 {
			t.Errorf("rendered units not adopted: %v", cfg.AppRendered.Units)
		}
		// The chain is not adopted: it is static. An install that moved it would be the
		// node-was-told model converge exists to remove, which lets a survivor promote onto
		// whatever it happened to have rendered.
		if !slices.Equal(cfg.Promoter, promoterUnits()) {
			t.Errorf("an install moved the promoter chain to %v — it must stay static", cfg.Promoter)
		}
	})
	// After any install the view is what the cache holds. Only an install's commit writes the
	// cache, so a failed or rolled-back one reads back exactly what was installed before it, and
	// an act that failed on a later app has committed the earlier ones, which must be adopted like
	// any other.
	t.Run("a failed install adopts what the cache holds", func(t *testing.T) {
		for _, o := range []api.DirectiveOutcome{{State: api.OutcomeRolledBack}, {State: api.OutcomeFailed, Detail: "installed files; home-assistant: did not start"}} {
			cfg := Config{AppCache: dir}
			cfg.adoptInstalledApps(install, o, logf)
			if len(cfg.Apps) != 1 || cfg.Apps[0].Name != "home-assistant" {
				t.Errorf("after a %s install Apps = %+v, want what the cache holds", o.State, cfg.Apps)
			}
		}
	})
	// The failable half: another kind of act never rewrites the app view.
	t.Run("ignores other kinds", func(t *testing.T) {
		cfg := Config{AppCache: dir}
		cfg.adoptInstalledApps(api.Directive{Kind: api.DirectiveUpgradeSystem}, done, logf)
		if len(cfg.Apps) != 0 {
			t.Errorf("live config changed on another kind: %+v", cfg.Apps)
		}
	})
	// A cache that cannot be read is not evidence of an uninstall: keep what we had.
	t.Run("unreadable cache leaves the previous view", func(t *testing.T) {
		cfg := Config{AppCache: filepath.Join(dir, "absent"),
			Apps: []model.AppSpec{{Name: "already-installed"}}}
		cfg.adoptInstalledApps(install, done, logf)
		if len(cfg.Apps) != 1 || cfg.Apps[0].Name != "already-installed" {
			t.Errorf("Apps was cleared by an unreadable cache: %+v", cfg.Apps)
		}
	})
}

// TestInstallSaysWhereToReachIt: a successful install hands back the address. The node holds both
// halves (the manifest's port, the name its guest publishes) and the operator neither; a stranger
// left to guess lands on the reverse proxy's "nothing is routed here" page and reads a working
// install as a broken one.
func TestInstallSaysWhereToReachIt(t *testing.T) {
	cfg := catalogFor(t, testManifest())
	cfg.FlockName = "picked-hornet"
	o := installApp(cfg, &fakeInstaller{primary: true, active: true, healthy: true})
	if o.State != api.OutcomeDone {
		t.Fatalf("outcome = %+v, want done", o)
	}
	// The app's own name, on the reverse proxy's :80: no port, since a port would be the address
	// of an app reached around the reverse proxy rather than through it.
	if want := "reach it at http://briard-home-assistant.local/"; o.Detail != want {
		t.Fatalf("Detail = %q, want %q", o.Detail, want)
	}
}

// Several apps are one act, installed in the order named, each through the whole path; the act
// says where to reach each. The first that does not come up ends it, naming what was installed
// before it -- and nothing after it is tried.
func TestOneActInstallsSeveralAppsInOrder(t *testing.T) {
	second := testManifest()
	second.Name = "files"
	cfg := catalogFor(t, testManifest(), second)
	cfg.FlockName = "picked-hornet"
	f := &fakeInstaller{primary: true, active: true, healthy: true}
	o := cfg.applyAppInstall(context.Background(), f, api.Directive{ID: "d1", Kind: api.DirectiveAppInstall, Payload: "files home-assistant files"}, nil, func(string, ...any) {})
	if o.State != api.OutcomeDone {
		t.Fatalf("outcome = %+v, want done", o)
	}
	var stages []string
	for _, s := range f.steps {
		if strings.HasPrefix(s, "stage:") {
			stages = append(stages, s)
		}
	}
	if !slices.Equal(stages, []string{"stage:files", "stage:home-assistant"}) {
		t.Fatalf("staged %v, want files then home-assistant, each once", stages)
	}
	if want := "files: reach it at http://briard-files.local/\nhome-assistant: reach it at http://briard-home-assistant.local/"; o.Detail != want {
		t.Fatalf("Detail = %q, want %q", o.Detail, want)
	}

	// The second fails: the act fails naming the first as installed, and a third is never tried.
	third := testManifest()
	third.Name = "mosquitto"
	cfg = catalogFor(t, second, third)
	f = &fakeInstaller{primary: true, active: true, healthy: true}
	o = cfg.applyAppInstall(context.Background(), f, api.Directive{ID: "d2", Kind: api.DirectiveAppInstall, Payload: "files home-assistant mosquitto"}, nil, func(string, ...any) {})
	if o.State == api.OutcomeDone || !strings.HasPrefix(o.Detail, "installed files; home-assistant: ") {
		t.Fatalf("outcome = %+v, want a failure naming files as installed and home-assistant as the one that failed", o)
	}
	for _, s := range f.steps {
		if s == "stage:mosquitto" {
			t.Fatal("an app after the failed one was installed")
		}
	}
}

// ...and with no published name there is no URL to promise. A witness, or a node whose FLOCK_NAME
// is unset, publishes nothing over mDNS, so the port is the most that can be said truthfully;
// an invented host is the plausible-but-wrong address this test rules out. Asserted both ways:
// the port must be named, the URL must not appear.
func TestInstallWithoutAPublishedNameNamesOnlyThePort(t *testing.T) {
	cfg := catalogFor(t, testManifest()) // FlockName left zero on purpose
	o := installApp(cfg, &fakeInstaller{primary: true, active: true, healthy: true})
	if o.State != api.OutcomeDone {
		t.Fatalf("outcome = %+v, want done", o)
	}
	if want := "it answers on port 8123"; o.Detail != want {
		t.Fatalf("Detail = %q, want %q", o.Detail, want)
	}
	if strings.Contains(o.Detail, "://") {
		t.Fatalf("promised a URL on a node that publishes no name: %q", o.Detail)
	}
}

// manifestJSON is a minimal valid manifest for `name`, used to populate the cache directory
// directly. Written by hand rather than through the install path on purpose: these tests are about
// what the node does with a set of cached manifests, not how one came to be there.
func manifestJSON(name, digest string) []byte {
	return []byte(`{"name":"` + name + `","version":"1","containers":[` +
		`{"name":"app","image":"ghcr.io/x/` + name + `@sha256:` + digest + `",` +
		`"mounts":[{"tier":"data","dir":"app","path":"/data"}],"primary":true,"port":8123,"healthPath":"/healthz"}]}`)
}

const (
	digestA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	digestB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

// The plural cut itself: a node holding two apps must read a spec for each from the cache and
// carry both renderings so a guest reboot can be replayed. (The promoter chain is static and
// names no app, whatever the test's name says.) Order is by app name and nothing more, asserted
// because a set read back in a different order on every boot is one nobody can reason about, not
// because alphabetical is meaningful.
func TestInstalledAppsAssemblesTheChainFromAll(t *testing.T) {
	dir := t.TempDir()
	// Written b-then-a so a pass cannot come from the write order.
	for _, s := range []struct{ name, digest string }{{"mosquitto", digestB}, {"home-assistant", digestA}} {
		if err := os.WriteFile(filepath.Join(dir, s.name+".json"), manifestJSON(s.name, s.digest), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cfg := Config{AppCache: dir}
	specs, rendered, ok := cfg.installedApps(func(string, ...any) {})
	if !ok {
		t.Fatal("installedApps reported nothing installed, want two apps")
	}
	if len(specs) != 2 {
		t.Fatalf("specs = %+v, want two", specs)
	}
	if specs[0].Name != "home-assistant" || specs[1].Name != "mosquitto" {
		t.Errorf("order = %q,%q, want home-assistant,mosquitto (by name, deterministic)", specs[0].Name, specs[1].Name)
	}
	// Each spec keeps its own paths.
	for _, s := range specs {
		if want := "/var/lib/briard/data/" + s.Name; s.DataDir != want {
			t.Errorf("%s DataDir = %q, want %q", s.Name, s.DataDir, want)
		}
		if want := "briard-" + s.Name + "-app.service"; s.ServingUnit() != want {
			t.Errorf("%s ServingUnit = %q, want %q", s.Name, s.ServingUnit(), want)
		}
	}
	// And the union carries both renderings, which is what bring-up writes back after a guest
	// reboot empties /run (BringUpSpec.AppUnits). One app's files surviving is not enough.
	for _, name := range []string{"home-assistant", "mosquitto"} {
		found := false
		for file := range rendered.Files {
			if strings.Contains(file, name) {
				found = true
			}
		}
		if !found {
			t.Errorf("rendered union has no files for %s: %v", name, slices.Sorted(maps.Keys(rendered.Files)))
		}
	}
}

// One bad file must cost exactly one app. The cache is read at bring-up, so failing the whole
// read on an unparseable file would leave a healthy app out of bring-up because an
// unrelated one was corrupt -- and a node that comes back serving nothing is the outcome this
// path exists to prevent.
func TestInstalledAppsSkipsOnlyTheBadFile(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "home-assistant.json"), manifestJSON("home-assistant", digestA), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "mosquitto.json"), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := Config{AppCache: dir}
	specs, rendered, ok := cfg.installedApps(func(string, ...any) {})
	if !ok || len(specs) != 1 || specs[0].Name != "home-assistant" {
		t.Fatalf("specs = %+v (ok=%v), want just home-assistant", specs, ok)
	}
	for file := range rendered.Files {
		if strings.Contains(file, "mosquitto") {
			t.Errorf("rendered %q from a manifest that does not parse", file)
		}
	}
}

// A second app is allowed, and must not disturb the first. Every seam names an app
// (NodeStatus.Apps' per-app manifest identity, the volume's .apps/<name>.json, telemetry's per-app
// Payloads), so a node running two describes two. What matters is not that it succeeds but that
// the first app survives: the install must ask the volume about its own app, and must not remove
// the other's rendered units as a renamed prior's orphans.
func TestInstallAcceptsASecondAppAndLeavesTheFirstAlone(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "mosquitto.json"), manifestJSON("mosquitto", digestB), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := catalogFor(t, testManifest()) // testManifest is home-assistant
	cfg.AppCache = dir
	// The volume holds mosquitto's manifest; home-assistant's install must not read it as its own
	// prior, which would make the second install destructive.
	f := &fakeInstaller{primary: true, active: true, healthy: true,
		prior: map[string]string{"mosquitto": string(manifestJSON("mosquitto", digestB))}}
	o := installApp(cfg, f)
	if o.State != api.OutcomeDone {
		t.Fatalf("outcome = %+v, want done: a node may now run more than one app", o)
	}
	if !slices.Contains(f.steps, "installed?:home-assistant") {
		t.Errorf("steps = %v, want the volume read to NAME home-assistant", f.steps)
	}
	// No stale list: mosquitto's units are not home-assistant's prior, so nothing of its is removed.
	for _, s := range f.staleRemoved {
		if strings.Contains(s, "mosquitto") {
			t.Errorf("installing home-assistant removed mosquitto's unit %q -- the first app was collateral", s)
		}
	}
	// Both apps end up in the cache, so bring-up knows about both.
	specs, _, ok := cfg.installedApps(func(string, ...any) {})
	if !ok || len(specs) != 2 {
		t.Fatalf("cache holds %+v (ok=%v), want both apps", specs, ok)
	}
}

// ...and an app the node-local cache already names installs too. Whether an install is an
// upgrade is the volume's answer (priorApp), and this fake volume holds no prior, so what runs
// here is the fresh-install path with the cache already holding the app.
func TestInstallOfTheSameAppIsAnUpgrade(t *testing.T) {
	up := t.TempDir()
	if err := os.WriteFile(filepath.Join(up, "home-assistant.json"), manifestJSON("home-assistant", digestA), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := catalogFor(t, testManifest())
	cfg.AppCache = up
	if o := installApp(cfg, &fakeInstaller{primary: true, active: true, healthy: true}); o.State != api.OutcomeDone {
		t.Fatalf("outcome = %+v, want done: re-installing the same app is an upgrade", o)
	}
}

// The install path ensures the image is present rather than starting its .image unit blindly.
// Starting one is a `podman image pull`, so an unconditional start cannot install an app whose
// image was staged locally (no registry to pull from), failing as
// `warm image (briard-dummy-app-image.service): ... Job for briard-dummy-app-image.service failed`,
// and needlessly re-fetches one a prewarm already placed. The ref must reach the guest: the check
// is on the ref and the action on the unit, and a call passing only the unit could not tell them
// apart.
func TestInstallEnsuresTheImageRatherThanPullingIt(t *testing.T) {
	f := &fakeInstaller{primary: true, active: true, healthy: true}
	if o := installApp(catalogFor(t, testManifest()), f); o.State != api.OutcomeDone {
		t.Fatalf("outcome = %+v, want done", o)
	}
	if len(f.warmedRefs) == 0 {
		t.Fatal("no image was warmed at all")
	}
	for _, ref := range f.warmedRefs {
		if ref == "" {
			t.Errorf("AppWarm got an empty ref (%v) — the guest cannot check presence without it", f.warmedRefs)
		}
	}
	want := testManifest().Primary().Image
	if f.warmedRefs[0] != want {
		t.Errorf("warmed ref = %q, want the manifest's image %q", f.warmedRefs[0], want)
	}
}

// The wire identity's ground truth: a spec must carry the identity of the manifest it was
// installed from, and that identity must be the hash of the bytes on disk. shared/manifest.Parse
// hashes the exact signed document because re-encoding a parsed struct can reorder or reformat;
// hashing a re-marshalled Manifest would look reasonable, give a stable-looking value, and
// disagree with every identity the catalog ever published. So the expectation is computed from
// the file, never from the struct.
func TestInstalledAppsCarriesTheManifestIdentity(t *testing.T) {
	dir := t.TempDir()
	want := map[string]string{}
	for _, s := range []struct{ name, digest string }{{"home-assistant", digestA}, {"mosquitto", digestB}} {
		// Indented, which is what makes this test bite: a signed catalog file is formatted, and
		// compact fixture bytes that equal json.Marshal's output cannot tell hashing them from
		// hashing a re-marshalling, so the sabotage proving this assertion would pass on them.
		raw := indentJSON(t, manifestJSON(s.name, s.digest))
		if err := os.WriteFile(filepath.Join(dir, s.name+".json"), raw, 0o600); err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(raw)
		want[s.name] = "sha256:" + hex.EncodeToString(sum[:])
	}
	cfg := Config{AppCache: dir}
	specs, _, ok := cfg.installedApps(func(string, ...any) {})
	if !ok || len(specs) != 2 {
		t.Fatalf("specs = %+v (ok=%v), want two", specs, ok)
	}
	for _, s := range specs {
		if s.Manifest != want[s.Name] {
			t.Errorf("%s Manifest = %q, want %q (the hash of the bytes on disk)", s.Name, s.Manifest, want[s.Name])
		}
	}
	// Two different manifests must not share an identity -- a constant would satisfy every
	// assertion above and confirm any rollout against any other.
	if specs[0].Manifest == specs[1].Manifest {
		t.Errorf("both apps report identity %q; a shared identity confirms one rollout with another's evidence", specs[0].Manifest)
	}
}

// What the node puts on the wire for its apps, and the one thing it must leave off. The cloud
// compares NodeStatus.Apps against a catalog hash, so an entry with an empty identity is worse
// than none: dropping it says "this node runs something I cannot name"; publishing it says "the
// app whose identity is nothing", a mismatch a confirmation loop can never resolve. specOf builds
// every spec from signed manifest bytes, so the case is unreachable; asserted anyway, as the
// guard that keeps it so.
func TestAppStatusesReportOnlyAppsItCanName(t *testing.T) {
	cfg := Config{Apps: []model.AppSpec{
		{Name: "home-assistant", Manifest: "sha256:aa"},
		{Name: "nameless"}, // no manifest identity: must never reach the wire
		{Name: "mosquitto", Manifest: "sha256:bb"},
	}}
	got := cfg.appStatuses(context.Background(), fakeStatus{}, false)
	want := []api.AppStatus{
		{Name: "home-assistant", Manifest: "sha256:aa"},
		{Name: "mosquitto", Manifest: "sha256:bb"},
	}
	if !slices.Equal(got, want) {
		t.Errorf("appStatuses() = %+v, want %+v", got, want)
	}
}

// Per-app state, the converge-at-promotion half. The promoter does not watch these units (keeping
// them out of the chain stops a crashed container demoting the node), so nothing else notices one
// has died. The two answers, a running app and a dead one on the same node in the same report,
// are asserted together because each is only meaningful against the other.
func TestAppStatusesReportPerAppState(t *testing.T) {
	cfg := Config{Apps: []model.AppSpec{
		{Name: "home-assistant", Manifest: "sha256:aa", Unit: "briard-home-assistant-ha.service"},
		{Name: "mosquitto", Manifest: "sha256:bb", Unit: "briard-mosquitto-mq.service"},
	}}
	r := fakeStatus{active: map[string]bool{"briard-home-assistant-ha.service": true}}
	got := cfg.appStatuses(context.Background(), r, true)
	want := []api.AppStatus{
		{Name: "home-assistant", Manifest: "sha256:aa", State: api.StateRunning},
		{Name: "mosquitto", Manifest: "sha256:bb", State: api.StateStopped},
	}
	if !slices.Equal(got, want) {
		t.Errorf("appStatuses() = %+v, want %+v", got, want)
	}
}

// A secondary reports no state, and that is not a detail. The apps run on whoever holds the
// volume, so a standby is supposed to run nothing; reporting `stopped` there would make it
// indistinguishable from a primary whose app died, the very confusion this field exists to end.
func TestAppStatusesLeaveStateEmptyOnASecondary(t *testing.T) {
	cfg := Config{Apps: []model.AppSpec{
		{Name: "home-assistant", Manifest: "sha256:aa", Unit: "briard-home-assistant-ha.service"},
	}}
	got := cfg.appStatuses(context.Background(), fakeStatus{}, false)
	if len(got) != 1 || got[0].State != "" {
		t.Errorf("appStatuses() on a secondary = %+v, want the state left empty", got)
	}
}

// "We could not ask" is not "it is down" either, and a read error must cost only the one app
// it happened to. Losing the whole set to a transient verb error is how a real outage hides.
func TestAppStatusesLeaveStateEmptyWhenTheGuestCannotAnswer(t *testing.T) {
	cfg := Config{Apps: []model.AppSpec{
		{Name: "home-assistant", Manifest: "sha256:aa", Unit: "briard-home-assistant-ha.service"},
	}}
	r := fakeStatus{activeErr: errors.New("channel down")}
	got := cfg.appStatuses(context.Background(), r, true)
	if len(got) != 1 {
		t.Fatalf("a failed state read dropped the app entirely: %+v", got)
	}
	if got[0].State != "" {
		t.Errorf("State = %q after a failed read, want empty — an unanswerable question is not a `stopped` answer", got[0].State)
	}
	if got[0].Manifest != "sha256:aa" {
		t.Errorf("the identity was lost with the state: %+v", got[0])
	}
}

// A witness and the shipped zero-app node report nothing here, and they must report it as an
// absent field rather than an empty list: `apps: []` on the wire says "I looked and there are
// none", which is a claim a node with no app cache is in no position to make.
func TestAppStatusesAreAbsentWithNoApps(t *testing.T) {
	if got := (Config{}).appStatuses(context.Background(), fakeStatus{}, true); got != nil {
		t.Errorf("appStatuses() = %+v, want nil so the field is omitted entirely", got)
	}
}

// indentJSON re-formats a manifest fixture the way a published catalog document is: whitespace a
// re-marshalling does not reproduce. Its only job is to make the identity assertion above able to
// fail; see there.
func indentJSON(t *testing.T, raw []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := json.Indent(&buf, raw, "", "  "); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// mustPrior is priorManifest for callers that only need the volume's state, not its bytes.
func mustPrior(t *testing.T) map[string]string {
	t.Helper()
	p, _ := priorManifest(t)
	return p
}

// The install asks the volume about this app, and a manifest belonging to a different one
// must not answer for it. An unnamed read of the volume would make an install of mosquitto see
// home-assistant's manifest as its own prior -- so it would snapshot the wrong rollback point,
// and filesToRemove would then delete home-assistant's rendered units as a renamed prior's
// orphans.
func TestPriorAppReadsOnlyItsOwnApp(t *testing.T) {
	other, _ := priorManifest(t) // home-assistant's manifest, on the volume
	cfg := catalogFor(t, testManifest())
	f := &fakeInstaller{primary: true, active: true, healthy: true, prior: other}
	// Install a different app; the volume holds only home-assistant's manifest.
	prior, subdirs, raw, _ := cfg.priorApp(context.Background(), f, "mosquitto", []byte(`{}`), func(string, ...any) {})
	if prior != nil || subdirs != nil || raw != "" {
		t.Fatalf("prior = %v/%v/%q for mosquitto, want none -- another app's manifest answered for it", prior, subdirs, raw)
	}
	// And the read named the app it was asked about, rather than asking for "the" manifest.
	if !slices.Contains(f.steps, "installed?:mosquitto") {
		t.Errorf("steps = %v, want the volume read to NAME mosquitto", f.steps)
	}
}

// A guest that cannot name an app's identity on the volume must be refused before anything is
// written, not driven into recording this app's manifest over whatever it already runs. Alpha
// is reinstall-only, so "refuse loudly" is the whole answer -- there is no compat path to build.
func TestInstallRefusesAGuestThatCannotNameAApp(t *testing.T) {
	cfg := catalogFor(t, testManifest())
	f := &fakeInstaller{primary: true, active: true, healthy: true, oldGuest: true}
	o := installApp(cfg, f)
	if o.State != api.OutcomeFailed || !strings.Contains(o.Detail, "app.installed") {
		t.Fatalf("outcome = %+v, want a failure naming the missing verb", o)
	}
	if len(f.steps) != 0 {
		t.Fatalf("the refusal still touched the guest: %v", f.steps)
	}
}

// volumeGuest is the slice of the guest adoptVolumeApps reads: what the replicated volume
// says this node runs, keyed by app name.
type volumeGuest struct {
	manifests map[string]string
	listErr   error
	tooOld    bool
}

func (v volumeGuest) AppList(context.Context) ([]string, error) {
	names := make([]string, 0, len(v.manifests))
	for n := range v.manifests {
		names = append(names, n)
	}
	sort.Strings(names)
	return names, v.listErr
}

func (v volumeGuest) AppInstalled(_ context.Context, name string) (string, error) {
	return v.manifests[name], nil
}

func (v volumeGuest) SupportsAppList() bool { return !v.tooOld }

// The converged survivor. A node that promoted into somebody else's install has an empty
// node-local cache (an install writes it only on the Primary that ran it) while
// converge-at-promotion has it running what the volume names. Reading the volume lets it say so;
// without this it serves the app at the VIP while reporting no apps at all, a household degraded
// to nothing in every view.
func TestAdoptVolumeAppsOnANodeThatInstalledNothing(t *testing.T) {
	dir := t.TempDir()
	cfg := &Config{AppCache: dir}
	g := volumeGuest{manifests: map[string]string{
		"home-assistant": string(manifestJSON("home-assistant", digestA)),
		"mosquitto":      string(manifestJSON("mosquitto", digestB)),
	}}
	cfg.adoptVolumeApps(context.Background(), g, func(string, ...any) {})

	if len(cfg.Apps) != 2 {
		t.Fatalf("apps = %+v, want the two the volume names", cfg.Apps)
	}
	if cfg.Apps[0].Name != "home-assistant" || cfg.Apps[1].Name != "mosquitto" {
		t.Errorf("names = %q,%q, want home-assistant,mosquitto", cfg.Apps[0].Name, cfg.Apps[1].Name)
	}
	// The identity is what the cloud confirms a rollout against, so it must be the hash of the
	// volume's own bytes rather than anything re-derived.
	_, want, err := manifest.Parse(manifestJSON("home-assistant", digestA))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Apps[0].Manifest != string(want) {
		t.Errorf("manifest = %q, want the volume's identity %q", cfg.Apps[0].Manifest, want)
	}
	if len(cfg.AppRendered.Units) == 0 {
		t.Error("the rendered units must come with the specs -- a standby replays them after a guest reboot")
	}
	// Cached, so this node's own restart brings up what it is running rather than what it once
	// installed (which here is nothing at all).
	for _, name := range []string{"home-assistant", "mosquitto"} {
		if _, err := os.ReadFile(filepath.Join(dir, name+".json")); err != nil {
			t.Errorf("the volume's manifest for %s was not cached: %v", name, err)
		}
	}
}

// Every failure is soft, because this is a report and not a decision: a guest too old to list, or
// a read that fails, leaves the previous view standing rather than blanking what the node says it
// runs. A stale answer beats an invented one.
func TestAdoptVolumeAppsKeepsTheOldViewOnFailure(t *testing.T) {
	prior := []model.AppSpec{{Name: "home-assistant", Manifest: "sha256:prior"}}
	for _, tc := range []struct {
		name string
		g    volumeGuest
	}{
		{"a guest too old to list", volumeGuest{tooOld: true, manifests: map[string]string{"mosquitto": string(manifestJSON("mosquitto", digestB))}}},
		{"a failed read", volumeGuest{listErr: errors.New("channel down")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &Config{AppCache: t.TempDir(), Apps: prior}
			cfg.adoptVolumeApps(context.Background(), tc.g, func(string, ...any) {})
			if len(cfg.Apps) != 1 || cfg.Apps[0].Manifest != "sha256:prior" {
				t.Fatalf("apps = %+v, want the prior view untouched", cfg.Apps)
			}
		})
	}
}

// A manifest the volume carries but this build cannot parse costs that app and no other: one
// unusable file must not blank a node's whole report.
func TestAdoptVolumeAppsSkipsOnlyTheBadManifest(t *testing.T) {
	cfg := &Config{AppCache: t.TempDir()}
	g := volumeGuest{manifests: map[string]string{
		"home-assistant": string(manifestJSON("home-assistant", digestA)),
		"mosquitto":      `{"name":"mosquitto","containers":[]}`, // no primary container
	}}
	cfg.adoptVolumeApps(context.Background(), g, func(string, ...any) {})
	if len(cfg.Apps) != 1 || cfg.Apps[0].Name != "home-assistant" {
		t.Fatalf("apps = %+v, want only the one that parses", cfg.Apps)
	}
}

// upgradeWith runs an upgrade (a prior manifest is installed) whose floor passes, with the S1
// samples the fake will answer. The settle window is squeezed to nothing: the production minute
// is there to let HA's retry backoff run, and a fake has nothing to wait for.
func upgradeWith(t *testing.T, f *fakeInstaller) api.DirectiveOutcome {
	t.Helper()
	cfg := catalogFor(t, testManifest())
	cfg.readinessSettle = time.Millisecond
	f.prior = mustPrior(t)
	f.primary, f.active, f.healthy = true, true, true
	d := api.Directive{ID: "d1", Kind: api.DirectiveAppInstall, Payload: "home-assistant"}
	return cfg.applyAppInstall(context.Background(), f, d, nil, func(string, ...any) {})
}

func sample(states ...string) []hass.Entry {
	out := make([]hass.Entry, len(states))
	for i, st := range states {
		out[i] = hass.Entry{ID: string(rune('a' + i)), Domain: "d" + string(rune('a'+i)), State: st}
	}
	return out
}

// TestUpgradeRollsBackOnAReadinessRegression is the whole point of the readiness registry: the
// floor passes (the fake reports healthy, as Home Assistant answering /manifest.json with a 200
// does) and the upgrade is reverted anyway, because integrations that were working stopped.
// Without this layer the install reports success and the household quietly loses half its house.
func TestUpgradeRollsBackOnAReadinessRegression(t *testing.T) {
	f := &fakeInstaller{readiness: [][]hass.Entry{
		sample("loaded", "loaded"),
		sample("setup_error", "setup_error"),
	}}
	o := upgradeWith(t, f)
	if o.State != api.OutcomeRolledBack {
		t.Fatalf("outcome = %+v, want rolled-back (the floor passed; the gate above it must not)", o)
	}
	joined := strings.Join(f.steps, ",")
	// The same {code + data} revert a failed floor drives — the verdict changes, the undo does not.
	if !strings.Contains(joined, "restore:"+wantMember("home-assistant", quadlet.TriggerAppUpdateBefore)) {
		t.Fatalf("a tripped readiness gate did not restore the data subvolume: %v", f.steps)
	}
	if n := strings.Count(joined, "converge"); n != 2 {
		t.Fatalf("converged %d times, want 2 (install then revert): %v", n, f.steps)
	}
}

// TestUpgradeCapturesTheBaselineBeforeTheSnapshot: the baseline is the confounder control, so it
// must sample the app as it was, before the rollback point and before anything is written to the
// volume. ⚠️ It must also stay above the `stop` before the snapshot: a stopped app samples as every
// integration having regressed, which would revert every upgrade (the `ri > qi` assertion).
func TestUpgradeCapturesTheBaselineBeforeTheSnapshot(t *testing.T) {
	f := &fakeInstaller{readiness: [][]hass.Entry{sample("loaded"), sample("loaded")}}
	if o := upgradeWith(t, f); o.State != api.OutcomeDone {
		t.Fatalf("outcome = %+v, want done", o)
	}
	joined := strings.Join(f.steps, ",")
	ri := strings.Index(joined, "readiness:")
	qi := strings.Index(joined, "stop:")
	si := strings.Index(joined, "snapshot:")
	pi := strings.Index(joined, "stage:")
	if ri < 0 {
		t.Fatalf("no baseline was captured on an upgrade: %v", f.steps)
	}
	if qi < 0 || ri > qi {
		t.Fatalf("the baseline must precede the stop — a stopped app samples as wholly regressed: %v", f.steps)
	}
	if si < 0 || ri > si {
		t.Fatalf("the baseline must precede the snapshot: %v", f.steps)
	}
	if pi < 0 || ri > pi {
		t.Fatalf("the baseline must precede the stage — the volume is already written by then: %v", f.steps)
	}
	if f.readinessHit != 2 {
		t.Fatalf("sampled %d times, want 2 (baseline, then settled)", f.readinessHit)
	}
}

// TestUpgradeStopsTheAppBeforeSnapshottingIt is the rollback-point rule. `apps-pair.nix` shows
// why: taken live, the point misses the retained message mosquitto had already accepted, so the
// rollback restores an empty broker. A live snapshot is crash-consistent at best, and only Home
// Assistant is measured to survive that. It asserts the container unit by name, never the pod:
// stopping the pod makes podman kill the containers out from under their units, which land in
// `failed` (see quiesce).
func TestUpgradeStopsTheAppBeforeSnapshottingIt(t *testing.T) {
	f := &fakeInstaller{readiness: [][]hass.Entry{sample("loaded"), sample("loaded")}}
	if o := upgradeWith(t, f); o.State != api.OutcomeDone {
		t.Fatalf("outcome = %+v, want done", o)
	}
	joined := strings.Join(f.steps, ",")
	qi := strings.Index(joined, "stop:briard-home-assistant-ha.service")
	si := strings.Index(joined, "snapshot:")
	if qi < 0 {
		t.Fatalf("the upgrade never stopped the prior container before snapshotting it: %v", f.steps)
	}
	if si < 0 || qi > si {
		t.Fatalf("the rollback point was taken on a RUNNING app: %v", f.steps)
	}
	if strings.Contains(joined, "stop:briard-home-assistant-pod.service") {
		t.Fatalf("the pod was stopped — that unmounts the shared volume under every other app: %v", f.steps)
	}
}

// TestUpgradeMemberSaysItIsQuiesced: the stop above is worth nothing to a reader who cannot tell
// it happened, and the sidecar is where they look. The order test catches the mechanism, this
// one the claim; the host writes the class outright, so this one alone would still pass with the
// stop reordered away.
func TestUpgradeMemberSaysItIsQuiesced(t *testing.T) {
	f := &fakeInstaller{readiness: [][]hass.Entry{sample("loaded"), sample("loaded")}}
	if o := upgradeWith(t, f); o.State != api.OutcomeDone {
		t.Fatalf("outcome = %+v, want done", o)
	}
	if len(f.sidecars) != 1 {
		t.Fatalf("the upgrade wrote %d sidecars, want the rollback point's alone: %v", len(f.sidecars), f.sidecars)
	}
	var meta quadlet.SnapshotMeta
	if err := json.Unmarshal([]byte(f.sidecars[0]), &meta); err != nil {
		t.Fatalf("sidecar does not parse: %v", err)
	}
	if meta.Consistency != quadlet.Quiesced {
		t.Errorf("the rollback point says %q, want quiesced", meta.Consistency)
	}
}

// TestFreshInstallStopsNothing: there is no prior app to stop, and a stop of something that
// was never installed would be the install path inventing an outage for a node that had none.
func TestFreshInstallStopsNothing(t *testing.T) {
	cfg := catalogFor(t, testManifest())
	cfg.readinessSettle = time.Millisecond
	f := &fakeInstaller{primary: true, active: true, healthy: true} // no prior => fresh
	if o := installApp(cfg, f); o.State != api.OutcomeDone {
		t.Fatalf("outcome = %+v, want done", o)
	}
	for _, s := range f.steps {
		if strings.HasPrefix(s, "stop:") {
			t.Fatalf("a fresh install stopped %q: %v", s, f.steps)
		}
	}
}

// TestAFailedRollbackPointRestartsTheApp: a failed upgrade snapshot interrupts the app, never
// abandons it. The stop has already happened, so the undo is a re-converge against the volume,
// which still names the prior manifest because the stage has not run. Without this the household
// loses Home Assistant because a btrfs snapshot failed.
func TestAFailedRollbackPointRestartsTheApp(t *testing.T) {
	f := &fakeInstaller{
		readiness: [][]hass.Entry{sample("loaded"), sample("loaded")},
		snapEr:    errors.New("no space left on device"),
	}
	o := upgradeWith(t, f)
	if o.State != api.OutcomeFailed {
		t.Fatalf("outcome = %+v, want failed", o)
	}
	if !strings.Contains(o.Detail, "no space left on device") {
		t.Fatalf("the outcome does not name what failed: %q", o.Detail)
	}
	if !strings.Contains(o.Detail, "restarted") {
		t.Fatalf("the outcome does not tell the household the app came back: %q", o.Detail)
	}
	joined := strings.Join(f.steps, ",")
	qi := strings.Index(joined, "stop:")
	si := strings.Index(joined, "snapshot:")
	ci := strings.Index(joined, "converge")
	if qi < 0 || si < 0 {
		t.Fatalf("the test did not reach the stop and the snapshot: %v", f.steps)
	}
	if ci < 0 || ci < si {
		t.Fatalf("the app was left stopped after the snapshot failed: %v", f.steps)
	}
	if strings.Contains(joined, "provision") || strings.Contains(joined, "stage:") {
		t.Fatalf("the volume was mutated after the rollback point could not be taken: %v", f.steps)
	}
}

// TestFreshInstallHasNoBaseline: a differential gate has nothing to differ against on a first
// install: the app was not running, so there is no "was loaded" to regress from. The floor is
// deliberately the gate there; sampling would also be asking an app that does not exist yet.
func TestFreshInstallHasNoBaseline(t *testing.T) {
	cfg := catalogFor(t, testManifest())
	cfg.readinessSettle = time.Millisecond
	f := &fakeInstaller{primary: true, active: true, healthy: true} // no prior => fresh
	d := api.Directive{ID: "d1", Kind: api.DirectiveAppInstall, Payload: "home-assistant"}
	if o := cfg.applyAppInstall(context.Background(), f, d, nil, func(string, ...any) {}); o.State != api.OutcomeDone {
		t.Fatalf("outcome = %+v, want done", o)
	}
	if f.readinessHit != 0 {
		t.Fatalf("a fresh install sampled readiness %d times, want 0", f.readinessHit)
	}
}

// TestUpgradeKeepsOnAHold: one terminal regression is the ambiguous middle. The upgrade stands —
// reverting a household's app on a single entry that might legitimately have been removed is
// the worse error — and the rollback window plus the user remain the backstop.
func TestUpgradeKeepsOnAHold(t *testing.T) {
	f := &fakeInstaller{readiness: [][]hass.Entry{
		sample("loaded", "loaded"),
		sample("setup_error", "loaded"),
	}}
	if o := upgradeWith(t, f); o.State != api.OutcomeDone {
		t.Fatalf("outcome = %+v, want done — a hold keeps the upgrade", o)
	}
}

// TestUpgradeKeepsWhenReadinessCannotBeSampled: S1 must never revert a working upgrade because
// its own telemetry failed. This is the safe direction and the one that keeps a broken gate from
// becoming a broken update path.
func TestUpgradeKeepsWhenReadinessCannotBeSampled(t *testing.T) {
	f := &fakeInstaller{readinessEr: errors.New("connection refused")}
	if o := upgradeWith(t, f); o.State != api.OutcomeDone {
		t.Fatalf("outcome = %+v, want done — a failed sample is not evidence of a regression", o)
	}
}

// TestUpgradeOfAnUnknownAppIsFloorOnly: an upgrade of an app other than Home Assistant takes no
// config-entry sample and spends no minute settling. The app here is mosquitto, which the
// registry knows (the probe assessor), so this is not the unknown-app default its name claims:
// that default is asserted by TestAssessorIsKeyedOnTheAppName.
func TestUpgradeOfAnUnknownAppIsFloorOnly(t *testing.T) {
	m := testManifest()
	m.Name = "mosquitto"
	cfg := catalogFor(t, m)
	body, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeInstaller{
		primary: true, active: true, healthy: true,
		prior:     map[string]string{"mosquitto": string(body)},
		readiness: [][]hass.Entry{sample("loaded"), sample("setup_error")},
	}
	d := api.Directive{ID: "d1", Kind: api.DirectiveAppInstall, Payload: "mosquitto"}
	if o := cfg.applyAppInstall(context.Background(), f, d, nil, func(string, ...any) {}); o.State != api.OutcomeDone {
		t.Fatalf("outcome = %+v, want done", o)
	}
	if f.readinessHit != 0 {
		t.Fatalf("an app with no assessor sampled readiness %d times, want 0", f.readinessHit)
	}
}

// TestInstallFailsWhenItsOwnAppWasSkipped is the other half of converge's containment. A
// preparation failure is contained there so a promoting node keeps the apps that work, which
// means converge succeeds while declining to start ours. For an install that is the wrong
// answer: the old container still serves, so the health gate would pass on it, and the install
// would report a version nothing is running.
func TestInstallFailsWhenItsOwnAppWasSkipped(t *testing.T) {
	f := &fakeInstaller{convergeSkips: []string{"home-assistant"}}
	o := upgradeWith(t, f)
	if o.State != api.OutcomeRolledBack {
		t.Fatalf("outcome = %+v, want rolled-back — converge did not start our app", o)
	}
	if !strings.Contains(o.Detail, "could not prepare") {
		t.Fatalf("the outcome does not say why: %q", o.Detail)
	}
}

// TestInstallIgnoresAnotherAppBeingSkipped: containment cuts both ways. A different app
// failing to prepare is not this install's problem, and failing here would make one broken
// catalog entry block every other install on the node.
func TestInstallIgnoresAnotherAppBeingSkipped(t *testing.T) {
	f := &fakeInstaller{
		convergeSkips: []string{"mosquitto"},
		readiness:     [][]hass.Entry{sample("loaded"), sample("loaded")},
	}
	if o := upgradeWith(t, f); o.State != api.OutcomeDone {
		t.Fatalf("outcome = %+v, want done — another app's skip is not ours", o)
	}
}

// Per-app health, the by-name half, closes the hole State could not: a container that is up while
// the application inside it does not serve. State says `running`, the node-level Healthy is the
// reverse proxy answering for the node, and without this nothing can see the difference. It is
// asked only of a running app, and an unresolvable one leaves the field empty rather than
// unhealthy: a node mid-converge has no route yet, and a false alarm on a field whose whole value
// is that someone acts on it is worse than silence.
func TestAppStatusesReportPerAppHealth(t *testing.T) {
	cfg := Config{Apps: []model.AppSpec{
		{Name: "serving", Manifest: "sha256:aa", Unit: "briard-serving-app.service"},
		{Name: "wedged", Manifest: "sha256:bb", Unit: "briard-wedged-app.service"},
		{Name: "unrouted", Manifest: "sha256:cc", Unit: "briard-unrouted-app.service"},
		{Name: "stopped", Manifest: "sha256:dd", Unit: "briard-stopped-app.service"},
		{Name: "starting", Manifest: "sha256:ee", Unit: "briard-starting-app.service"},
		{Name: "unknown", Manifest: "sha256:ff", Unit: "briard-unknown-app.service"},
	}}
	r := fakeStatus{
		active: map[string]bool{
			"briard-serving-app.service":  true,
			"briard-wedged-app.service":   true,
			"briard-unrouted-app.service": true,
			"briard-starting-app.service": true,
			"briard-unknown-app.service":  true,
		},
		// "unrouted" is deliberately absent: the guest cannot resolve it.
		svcHealth: map[string]apps.Health{"serving": apps.Healthy, "wedged": apps.Unhealthy, "starting": apps.Starting, "unknown": apps.HealthUnknown, "stopped": apps.Healthy},
	}
	got := cfg.appStatuses(context.Background(), r, true)
	want := []api.AppStatus{
		{Name: "serving", Manifest: "sha256:aa", State: api.StateRunning, Health: api.StateHealthy},
		// The one that matters: up, and not serving.
		{Name: "wedged", Manifest: "sha256:bb", State: api.StateRunning, Health: api.StateUnhealthy},
		{Name: "unrouted", Manifest: "sha256:cc", State: api.StateRunning},
		// Not probed at all: State already says stopped, and "unhealthy" would say it twice.
		{Name: "stopped", Manifest: "sha256:dd", State: api.StateStopped},
		// Starting is reported as such; unknown (our login failed) says nothing, like unrouted.
		{Name: "starting", Manifest: "sha256:ee", State: api.StateRunning, Health: api.StateStarting},
		{Name: "unknown", Manifest: "sha256:ff", State: api.StateRunning},
	}
	if !slices.Equal(got, want) {
		t.Errorf("appStatuses() = %+v, want %+v", got, want)
	}
}

// The free-space gate and the pull record, as the fake sees them.
func (f *fakeInstaller) StorageFree(context.Context) (int64, int64, error) {
	f.steps = append(f.steps, "storage.free")
	return f.free, f.free + 4<<30, f.freeErr
}
func (f *fakeInstaller) SupportsStorageFree() bool { return !f.oldGuest }
func (f *fakeInstaller) StorageGrow(_ context.Context, size int64) error {
	f.steps = append(f.steps, fmt.Sprintf("storage.grow %d", size))
	return nil
}
func (f *fakeInstaller) SupportsStorageGrow() bool { return !f.oldGuest }
func (f *fakeInstaller) AppPulling(_ context.Context, app string, size, installed int64) error {
	f.steps = append(f.steps, fmt.Sprintf("pulling %s %d/%d", app, size, installed))
	return nil
}
func (f *fakeInstaller) AppPulled(_ context.Context, app string) error {
	f.steps = append(f.steps, "pulled "+app)
	return nil
}
func (f *fakeInstaller) SupportsAppPulling() bool { return !f.oldGuest }

// The free-space gate: a manifest says what it will hold, a guest what it has, and a pull that
// could only end in a full disk is refused, with both numbers, before anything is warmed, rendered
// or touched. Enough space installs and
// leaves the pull record for the dashboard's bar, cleared on the way out; a guest that cannot
// measure installs unmeasured; an entry without sizes gets no gate and no bar.
func TestInstallRefusesWhatWouldNotFit(t *testing.T) {
	m := testManifest()
	m.Size, m.InstalledSize = 600e6, 2500e6
	f := &fakeInstaller{primary: true, active: true, healthy: true, free: 2000e6}
	o := installApp(catalogFor(t, m), f)
	if o.State != api.OutcomeFailed || !strings.Contains(o.Detail, "not enough space") || !strings.Contains(o.Detail, "2.33 GB") || !strings.Contains(o.Detail, "1.86 GB") {
		t.Fatalf("outcome = %+v, want a refusal naming what is needed and what is free", o)
	}
	joined := strings.Join(f.steps, ",")
	for _, forbidden := range []string{"warm", "render", "provision", "stage:", "converge", "pulling"} {
		if strings.Contains(joined, forbidden) {
			t.Fatalf("a refused install still ran %q: %v", forbidden, f.steps)
		}
	}
	// The download counts too: it stages its compressed layers on the same disk until the whole
	// pull completes, so 2.5 GB installed + 1 GiB headroom is not enough in 4 GB once the 0.6 GB
	// being downloaded sits beside it.
	f = &fakeInstaller{primary: true, active: true, healthy: true, free: 4000e6}
	if o := installApp(catalogFor(t, m), f); o.State != api.OutcomeFailed || !strings.Contains(o.Detail, "572 MB more while it downloads") {
		t.Fatalf("outcome without room for the download = %+v; want a refusal that names it", o)
	}
	// 2.5 GB installed + 0.6 GB downloading + 1 GiB headroom fits in 4.5 GB: installs, and the
	// bar's record brackets the warm.
	f = &fakeInstaller{primary: true, active: true, healthy: true, free: 4500e6}
	if o := installApp(catalogFor(t, m), f); o.State != api.OutcomeDone {
		t.Fatalf("outcome with room = %+v", o)
	}
	joined = strings.Join(f.steps, ",")
	pulling, warm, pulled := strings.Index(joined, "pulling "+m.Name+" 600000000/2500000000"), strings.Index(joined, "warm"), strings.Index(joined, "pulled "+m.Name)
	if pulling < 0 || warm < 0 || pulled < 0 || !(pulling < warm && warm < pulled) {
		t.Fatalf("the pull record does not bracket the warm: %v", f.steps)
	}
	// ...and goes before the app starts, so the dashboard's bar is not held through the start.
	if conv := strings.Index(joined, "converge"); conv < 0 || pulled > conv {
		t.Fatalf("the pull record outlives the warm into the start: %v", f.steps)
	}
	// Cannot measure: installs, unmeasured.
	f = &fakeInstaller{primary: true, active: true, healthy: true, freeErr: errors.New("df: no such file")}
	if o := installApp(catalogFor(t, m), f); o.State != api.OutcomeDone {
		t.Fatalf("outcome when the store cannot be measured = %+v; want the install to proceed", o)
	}
	// No sizes in the entry: no gate, no record.
	plain := testManifest()
	f = &fakeInstaller{primary: true, active: true, healthy: true, free: 1}
	if o := installApp(catalogFor(t, plain), f); o.State != api.OutcomeDone {
		t.Fatalf("outcome for an unsized entry = %+v; want no gate", o)
	}
	if s := strings.Join(f.steps, ","); strings.Contains(s, "storage.free") || strings.Contains(s, "pulling") {
		t.Fatalf("an unsized entry was measured or recorded: %v", f.steps)
	}
}

// The install's own budget follows the pull's: an unsized entry keeps the fixed 15
// minutes; a sized one gets at least its pull bound plus the health gate, so the operation
// cannot expire before the pull it is waiting on is allowed to finish.
func TestInstallBudgetFollowsThePullBound(t *testing.T) {
	if got := installBudgetFor(testManifest()); got != installBudget {
		t.Errorf("unsized = %s, want %s", got, installBudget)
	}
	small := testManifest()
	small.Size, small.InstalledSize = 9981691, 23163392
	if got := installBudgetFor(small); got != installBudget {
		t.Errorf("a 10 MB entry = %s, want the fixed %s (its bound + gate is shorter)", got, installBudget)
	}
	big := testManifest()
	big.Size, big.InstalledSize = 621628919, 2486168064
	want := quadlet.PullTimeout(big.Size) + healthGate
	if got := installBudgetFor(big); got != want || got <= installBudget {
		t.Errorf("a 622 MB entry = %s, want %s (> %s)", got, want, installBudget)
	}
}

// TestInstallRefusesAGuestThatCannotTakeAMember: the ring is gated on the capability, with a
// refusal of its own: a guest can be current in every other respect and still predate
// data.member, because the host agent self-updates independently of the guest OS. Falling back
// to data.snapshot is the tempting workaround that must never happen: it takes an unlabelled
// member, which the sidecar exists to prevent, and the picker could then offer a household a
// rollback point it cannot identify. ⚠️ A per-path capability refusal is the only instrument: the
// channel carries no version number, because one could refuse only the whole channel, and the
// channel is what fixes a node (the protocol-version note in agent/guestfirmware/firmware.go).
// This path refuses alone.
func TestInstallRefusesAGuestThatCannotTakeAMember(t *testing.T) {
	cfg := catalogFor(t, testManifest())
	f := &fakeInstaller{primary: true, active: true, healthy: true, noMember: true}
	o := installApp(cfg, f)
	if o.State != api.OutcomeFailed {
		t.Fatalf("outcome = %+v, want failed", o)
	}
	if !strings.Contains(o.Detail, "data.member") {
		t.Errorf("the refusal does not name the missing verb: %q", o.Detail)
	}
	for _, s := range f.steps {
		if strings.HasPrefix(s, "snapshot:") || strings.HasPrefix(s, "provision") || strings.HasPrefix(s, "stage:") {
			t.Errorf("the install acted before refusing: %v", f.steps)
		}
	}
}

// The restore's two verbs. members is the ring the fake offers; ensureEr is an image that
// cannot be fetched, which the restore must refuse before it stops anything.
func (f *fakeInstaller) Members(_ context.Context, app string) ([]quadlet.SnapshotEntry, error) {
	f.steps = append(f.steps, "members:"+app)
	return f.members, f.membersEr
}
func (f *fakeInstaller) SupportsMembers() bool { return !f.oldGuest }
func (f *fakeInstaller) EnsureImage(_ context.Context, ref string) error {
	f.steps = append(f.steps, "ensure:"+ref)
	return f.ensureEr
}
func (f *fakeInstaller) SupportsImageEnsure() bool { return !f.oldGuest }

// ringWith is a node running testManifest() whose ring holds one member pinned to `pinned`.
func ringWith(t *testing.T, pinned manifest.Manifest, ensureEr error) (Config, *fakeInstaller, string) {
	t.Helper()
	raw, err := json.Marshal(pinned)
	if err != nil {
		t.Fatal(err)
	}
	member := quadlet.SnapshotMember("home-assistant", quadlet.TriggerAppUpdateBefore, fixedNow.Add(-48*time.Hour))
	cfg := catalogFor(t, testManifest())
	cfg.readinessSettle = time.Millisecond
	f := &fakeInstaller{
		primary: true, active: true, healthy: true,
		prior:    mustPrior(t),
		ensureEr: ensureEr,
		members: []quadlet.SnapshotEntry{{Member: member, Meta: quadlet.SnapshotMeta{
			App: "home-assistant", Trigger: quadlet.TriggerAppUpdateBefore,
			Manifest: string(raw),
		}}},
	}
	return cfg, f, member
}

func restore(cfg Config, f *fakeInstaller, member string) api.DirectiveOutcome {
	d := api.Directive{ID: "d1", Kind: api.DirectiveAppRestore, Payload: member}
	return cfg.applyAppRestore(context.Background(), f, d, func(string, ...any) {})
}

// TestRestoreRefusesBeforeItStopsAnything is the property the whole order exists for. A revert
// runs from a broken state and may commit: the household already lost the thing it is undoing. A
// restore runs from a healthy one, chosen by somebody looking at a list, so a member whose images
// can no longer be fetched (a three-month-old digest the registry has dropped) must leave the app
// running and say so.
func TestRestoreRefusesBeforeItStopsAnything(t *testing.T) {
	cfg, f, member := ringWith(t, testManifest(), errors.New("manifest unknown"))
	o := restore(cfg, f, member)
	if o.State != api.OutcomeFailed {
		t.Fatalf("outcome = %+v, want failed", o)
	}
	if !strings.Contains(o.Detail, "nothing was changed") {
		t.Errorf("the refusal does not say the node is untouched: %q", o.Detail)
	}
	joined := strings.Join(f.steps, ",")
	for _, forbidden := range []string{"stop:", "restore:", "provision", "snapshot:"} {
		if strings.Contains(joined, forbidden) {
			t.Errorf("a restore that could not get its images did %q: %v", forbidden, f.steps)
		}
	}
}

// TestRestoreTakesTheUndoAfterTheStop: the undo is the only way back from a mis-click, so it must
// be a point the household can trust, taken with the app stopped. The images come first
// regardless, as the step that has to run before anything stops, and the data is not touched
// until the undo is on disk.
func TestRestoreTakesTheUndoAfterTheStop(t *testing.T) {
	cfg, f, member := ringWith(t, testManifest(), nil)
	if o := restore(cfg, f, member); o.State != api.OutcomeDone {
		t.Fatalf("outcome = %+v, want done", o)
	}
	joined := strings.Join(f.steps, ",")
	ei := strings.Index(joined, "ensure:")
	si := strings.Index(joined, "stop:")
	ui := strings.Index(joined, "snapshot:"+quadlet.SnapshotMember("home-assistant", quadlet.TriggerAppUndoBefore, fixedNow))
	ri := strings.Index(joined, "restore:")
	if ei < 0 || ui < 0 || si < 0 || ri < 0 {
		t.Fatalf("the restore did not run its whole sequence: %v", f.steps)
	}
	if !(ei < si && si < ui && ui < ri) {
		t.Errorf("order was %v, want ensure -> stop -> undo -> restore", f.steps)
	}
}

// TestRestoreUndoIsQuiesced reads the sidecar rather than the order, because the order is only
// the mechanism: what a picker and a snapshot-integrity check act on is the class the member
// claims. It is the only member the undo takes: the start after it is the guest's.
func TestRestoreUndoIsQuiesced(t *testing.T) {
	cfg, f, member := ringWith(t, testManifest(), nil)
	if o := restore(cfg, f, member); o.State != api.OutcomeDone {
		t.Fatalf("outcome = %+v, want done", o)
	}
	if len(f.sidecars) != 1 {
		t.Fatalf("the restore wrote %d sidecars, want the undo's alone: %v", len(f.sidecars), f.sidecars)
	}
	for _, raw := range f.sidecars {
		var meta quadlet.SnapshotMeta
		if err := json.Unmarshal([]byte(raw), &meta); err != nil {
			t.Fatalf("sidecar does not parse: %v", err)
		}
		if meta.Consistency != quadlet.Quiesced {
			t.Errorf("%s member says %q, want quiesced -- it is taken with the container stopped",
				meta.Trigger, meta.Consistency)
		}
	}
}

// TestRestoreRestartsTheAppWhenTheUndoFails: the stop is above the undo, so the undo's own
// failure is the one that can leave a household with a stopped app and nothing restored. It
// must put the app back and say the data was never touched.
func TestRestoreRestartsTheAppWhenTheUndoFails(t *testing.T) {
	cfg, f, member := ringWith(t, testManifest(), nil)
	f.snapEr = errors.New("no space left on device")
	o := restore(cfg, f, member)
	if o.State != api.OutcomeFailed {
		t.Fatalf("outcome = %+v, want failed", o)
	}
	if !strings.Contains(o.Detail, "nothing was changed") || !strings.Contains(o.Detail, "restarted") {
		t.Errorf("the refusal does not say the data is untouched AND the app is back: %q", o.Detail)
	}
	joined := strings.Join(f.steps, ",")
	if strings.Contains(joined, "restore:") {
		t.Errorf("the data was touched after the undo failed: %v", f.steps)
	}
	si := strings.Index(joined, "stop:")
	ci := strings.Index(joined, "converge")
	if si < 0 || ci < si {
		t.Errorf("the app was not converged back after the stop: %v", f.steps)
	}
}

// TestRestoreSweepsTheBackupMarker: a member taken around a household's own backup
// restore carries the request that started it, and HA's wipe keeps the tar -- so putting that
// member back unswept replays the restore and lands them back where they were trying to leave.
// The host names the markers from the member's own manifest, which is the one that says which
// app and which container this member holds.
func TestRestoreSweepsTheBackupMarker(t *testing.T) {
	cfg, f, member := ringWith(t, testManifest(), nil)
	if o := restore(cfg, f, member); o.State != api.OutcomeDone {
		t.Fatalf("outcome = %+v, want done", o)
	}
	if len(f.swept) == 0 {
		t.Fatalf("the restore swept nothing: %v", f.steps)
	}
	for _, p := range f.swept {
		if !strings.HasSuffix(p, hass.RestoreMarker) {
			t.Errorf("swept %q, want Home Assistant's restore marker", p)
		}
	}
}

// TestRestoreRefusesAGuestThatCannotSweep: the fallback here would put the data back and keep the
// marker, which is the household's restore replaying itself. This path's alternative is leaving
// them exactly as they are, so it refuses -- the revert's is no rollback at all, so it does not.
func TestRestoreRefusesAGuestThatCannotSweep(t *testing.T) {
	cfg, f, member := ringWith(t, testManifest(), nil)
	f.noSweep = true
	o := restore(cfg, f, member)
	if o.State != api.OutcomeFailed {
		t.Fatalf("outcome = %+v, want failed", o)
	}
	joined := strings.Join(f.steps, ",")
	if strings.Contains(joined, "restore:") || strings.Contains(joined, "restore-unswept:") {
		t.Errorf("the data was put back by a guest that cannot sweep: %v", f.steps)
	}
	if !strings.Contains(o.Detail, "nothing was changed") {
		t.Errorf("the refusal does not say the node is untouched: %q", o.Detail)
	}
}

// TestRestorePutsBackTheMembersOwnManifest: {manifest + data} move together, which is what makes
// this the {code+data} rollback reached deliberately rather than through a failed upgrade.
func TestRestorePutsBackTheMembersOwnManifest(t *testing.T) {
	// The node runs 2026.6.0 (priorManifest's); the member is pinned older, so the two differ and
	// the restore has to move the code as well as the data.
	old := testManifest()
	old.Version = "2026.5.0"
	cfg, f, member := ringWith(t, old, nil)
	o := restore(cfg, f, member)
	if o.State != api.OutcomeDone {
		t.Fatalf("outcome = %+v, want done", o)
	}
	if n := len(f.manifests); n == 0 || !strings.Contains(f.manifests[n-1], "2026.5.0") {
		t.Fatalf("the volume does not end up holding the member's manifest: %v", f.manifests)
	}
	if !strings.Contains(o.Detail, "code too") {
		t.Errorf("detail = %q, want it to say the code moved with the data", o.Detail)
	}
}

// TestRestoreRecordsTheMembersManifestNodeLocally: a restore that moved the code moved what this
// node runs, so the node-local cache -- what bring-up rebuilds from, and what the live view and
// the status line are adopted from after the act -- holds the member's manifest, not the
// version the restore undid. Left behind, the node reports the newer identity while it runs the
// older one, and an update the catalog offers is never offered.
func TestRestoreRecordsTheMembersManifestNodeLocally(t *testing.T) {
	old := testManifest()
	old.Version = "2026.5.0"
	cfg, f, member := ringWith(t, old, nil)
	cfg.AppCache = t.TempDir()
	_, running := priorManifest(t)
	if err := cfg.cacheApp("home-assistant", []byte(running)); err != nil {
		t.Fatal(err)
	}
	if o := restore(cfg, f, member); o.State != api.OutcomeDone {
		t.Fatalf("outcome = %+v, want done", o)
	}
	cached, err := os.ReadFile(cfg.manifestPath("home-assistant"))
	if err != nil {
		t.Fatal(err)
	}
	if m, _, err := manifest.Parse(cached); err != nil || m.Version != "2026.5.0" {
		t.Fatalf("the node-local cache holds %s (%v), want the restored member's 2026.5.0", cached, err)
	}
	// And the live view follows the act, as it does an install's.
	cfg.adoptInstalledApps(api.Directive{Kind: api.DirectiveAppRestore}, api.DirectiveOutcome{State: api.OutcomeDone}, func(string, ...any) {})
	if len(cfg.Apps) != 1 || cfg.Apps[0].Version != "2026.5.0" {
		t.Fatalf("after the restore the live view is %+v, want the restored 2026.5.0", cfg.Apps)
	}
}

// TestRestoreRefusesAMemberTheRingNoLongerHas: the picker's list can be stale -- pruning runs on
// every take -- so the member is read back from the ring rather than trusted from the payload.
func TestRestoreRefusesAMemberTheRingNoLongerHas(t *testing.T) {
	cfg, f, _ := ringWith(t, testManifest(), nil)
	gone := quadlet.SnapshotMember("home-assistant", quadlet.TriggerStart, fixedNow.Add(-99*time.Hour))
	o := restore(cfg, f, gone)
	if o.State != api.OutcomeFailed {
		t.Fatalf("outcome = %+v, want failed", o)
	}
	if !strings.Contains(o.Detail, "pruned") {
		t.Errorf("detail = %q, want it to say the member is gone", o.Detail)
	}
}

// sidecarEvents reads the event each sidecar the fake was handed carries, in the order taken.
func sidecarEvents(t *testing.T, f *fakeInstaller) []*quadlet.Event {
	t.Helper()
	var out []*quadlet.Event
	for _, raw := range f.sidecars {
		var meta quadlet.SnapshotMeta
		if err := json.Unmarshal([]byte(raw), &meta); err != nil {
			t.Fatalf("sidecar does not parse: %v", err)
		}
		out = append(out, meta.Event)
	}
	return out
}

// TestUpgradeMemberCarriesTheUpdateEvent: the update is a row in the app's history, and it sits on
// the point that undoes it -- the app-update-before sample, the only member the host
// takes for an update. The start after it is the guest's, and nothing compares the two.
func TestUpgradeMemberCarriesTheUpdateEvent(t *testing.T) {
	f := &fakeInstaller{readiness: [][]hass.Entry{sample("loaded"), sample("loaded")}}
	if o := upgradeWith(t, f); o.State != api.OutcomeDone {
		t.Fatalf("outcome = %+v, want done", o)
	}
	evs := sidecarEvents(t, f)
	if len(evs) != 1 || evs[0] == nil {
		t.Fatalf("want one member carrying the update: %v", f.sidecars)
	}
	// Both versions, the prior's (2026.6.0) and the update's: the title is the move between them.
	if !evs[0].Has(quadlet.ReasonAppUpdate) || evs[0].Reasons[0].What != "Updated from 2026.6.0 to "+testManifest().Version {
		t.Errorf("event = %+v, want the update from 2026.6.0 to %s", evs[0], testManifest().Version)
	}
	if !strings.Contains(strings.Join(f.steps, ","), "snapshot:"+quadlet.SnapshotMember("home-assistant", quadlet.TriggerAppUpdateBefore, fixedNow)) {
		t.Errorf("no app-update-before sample was taken: %v", f.steps)
	}
}

// TestARevertRecordsItselfAsAnUndo: an update that is reverted must not leave "Updated to" as the
// last word. The revert is an undo, so it records one, on a point of the failed version's data
// taken before the rollback.
func TestARevertRecordsItselfAsAnUndo(t *testing.T) {
	f := &fakeInstaller{readiness: [][]hass.Entry{
		sample("loaded", "loaded"),
		sample("setup_error", "setup_error"),
	}}
	if o := upgradeWith(t, f); o.State != api.OutcomeRolledBack {
		t.Fatalf("outcome = %+v, want rolled-back", o)
	}
	evs := sidecarEvents(t, f)
	if len(evs) != 2 {
		t.Fatalf("wrote %d sidecars, want the update and its undo: %v", len(evs), f.sidecars)
	}
	if !evs[1].Has(quadlet.ReasonAppUndo) || evs[1].Reasons[0].What != "The update to "+testManifest().Version+" did not work and was undone" {
		t.Errorf("the revert's point carries %+v, want an undo naming the version that did not work", evs[1])
	}
	joined := strings.Join(f.steps, ",")
	undo := strings.Index(joined, "snapshot:"+quadlet.SnapshotMember("home-assistant", quadlet.TriggerAppUndoBefore, fixedNow))
	rest := strings.Index(joined, "restore:")
	if !(undo >= 0 && undo < rest) {
		t.Errorf("order was %v, want the undo point before the restore", f.steps)
	}
}

// TestRestoreRecordsTheUndoAsAnEvent: putting a point back is itself an event, so it can be undone
// in turn -- the redo.
func TestRestoreRecordsTheUndoAsAnEvent(t *testing.T) {
	cfg, f, member := ringWith(t, testManifest(), nil)
	if o := restore(cfg, f, member); o.State != api.OutcomeDone {
		t.Fatalf("outcome = %+v, want done", o)
	}
	evs := sidecarEvents(t, f)
	if len(evs) != 1 || !evs[0].Has(quadlet.ReasonAppUndo) {
		t.Fatalf("events = %v, want an undo on the one member", evs)
	}
	if !strings.HasPrefix(evs[0].Reasons[0].What, "Undid changes back to ") {
		t.Errorf("the undo reads %q", evs[0].Reasons[0].What)
	}
}

// A restore that moves the code pulls, and a pull is paid for before it starts: the member's image
// was removed when its version was superseded, so a store without room for it refuses -- before
// anything is stopped, fetched or touched -- with the same numbers an install gives.
func TestRestoreThatPullsMakesRoomFirst(t *testing.T) {
	old := testManifest()
	old.Version = "2026.5.0"
	old.Containers[0].Image = "ghcr.io/x/ha@sha256:" + strings.Repeat("5", 64)
	old.Size, old.InstalledSize = 600e6, 2500e6
	cfg, f, member := ringWith(t, old, nil)
	f.free = 1000e6
	o := restore(cfg, f, member)
	if o.State != api.OutcomeFailed || !strings.Contains(o.Detail, "not enough space") || !strings.Contains(o.Detail, "nothing was changed") {
		t.Fatalf("outcome = %+v, want a refusal naming the space and saying nothing changed", o)
	}
	joined := strings.Join(f.steps, ",")
	for _, forbidden := range []string{"ensure:", "stop:", "restore:", "provision", "snapshot:"} {
		if strings.Contains(joined, forbidden) {
			t.Errorf("a restore with no room for its image still did %q: %v", forbidden, f.steps)
		}
	}
	// With room, it goes ahead.
	cfg, f, member = ringWith(t, old, nil)
	f.free = 5000e6
	if o := restore(cfg, f, member); o.State != api.OutcomeDone {
		t.Fatalf("outcome with room = %+v", o)
	}
}

// A data-only undo pulls nothing, so it measures nothing and grows nothing -- even with a store
// that could not hold its image again: the image it needs is the one already running.
func TestDataOnlyRestoreAsksForNoRoom(t *testing.T) {
	_, raw := priorManifest(t)
	same, _, err := manifest.Parse([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	same.Size, same.InstalledSize = 600e6, 2500e6 // sized, so only the image comparison keeps it ungated
	cfg, f, member := ringWith(t, same, nil)
	f.free = 1
	if o := restore(cfg, f, member); o.State != api.OutcomeDone {
		t.Fatalf("a data-only restore = %+v; want done", o)
	}
	if strings.Contains(strings.Join(f.steps, ","), "storage.free") {
		t.Errorf("a data-only restore measured the store as if it pulled: %v", f.steps)
	}
}

// TestARevertedInstallTellsTheOwner: an install or update that rolls back escalates, like every
// other upgrade that does, because its outcome reaches only whoever is watching the directive.
// The kind names which it was -- an update has a prior version, a fresh install does not -- and an
// install that committed tells nobody anything.
func TestARevertedInstallTellsTheOwner(t *testing.T) {
	d := api.Directive{ID: "d1", Kind: api.DirectiveAppInstall, Payload: "home-assistant"}
	logf := func(string, ...any) {}

	// An update the readiness gate reverts.
	fn := &fakeNotifier{}
	cfg := catalogFor(t, testManifest())
	cfg.readinessSettle = time.Millisecond
	f := &fakeInstaller{prior: mustPrior(t), primary: true, active: true, healthy: true,
		readiness: [][]hass.Entry{sample("loaded", "loaded"), sample("setup_error", "setup_error")}}
	if o := cfg.applyAppInstall(context.Background(), f, d, fn, logf); o.State != api.OutcomeRolledBack {
		t.Fatalf("outcome = %+v, want rolled-back", o)
	}
	if len(fn.alerts) != 1 || fn.alerts[0].Key != "upgrade-rolled-back:app-update" || fn.alerts[0].Kind != notify.Event {
		t.Fatalf("a reverted update raised %+v, want one app-update event", fn.alerts)
	}

	// A fresh install the health gate reverts.
	fn = &fakeNotifier{}
	f = &fakeInstaller{primary: true, active: true, healthy: false}
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if o := catalogFor(t, testManifest()).applyAppInstall(ctx, f, d, fn, logf); o.State != api.OutcomeRolledBack {
		t.Fatalf("outcome = %+v, want rolled-back", o)
	}
	if len(fn.alerts) != 1 || fn.alerts[0].Key != "upgrade-rolled-back:app-install" {
		t.Fatalf("a reverted install raised %+v, want one app-install event", fn.alerts)
	}
	if !strings.Contains(fn.alerts[0].Body, "failed and rolled back") {
		t.Errorf("a finished revert says %q, want it to say rolled back", fn.alerts[0].Body)
	}

	// A revert that cannot finish must not reassure the household that it rolled back.
	fn = &fakeNotifier{}
	f = &fakeInstaller{primary: true, active: true, healthy: false, discardEr: errors.New("discard refused")}
	ctx2, cancel2 := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel2()
	if o := catalogFor(t, testManifest()).applyAppInstall(ctx2, f, d, fn, logf); o.State != api.OutcomeFailed {
		t.Fatalf("outcome = %+v, want failed (the revert did not finish)", o)
	}
	if len(fn.alerts) != 1 || strings.Contains(fn.alerts[0].Body, "rolled back") ||
		!strings.Contains(fn.alerts[0].Body, "could not be undone") {
		t.Errorf("an unfinished revert raised %+v, want one alert saying it could not be undone", fn.alerts)
	}

	// A committed install.
	fn = &fakeNotifier{}
	f = &fakeInstaller{primary: true, active: true, healthy: true}
	if o := catalogFor(t, testManifest()).applyAppInstall(context.Background(), f, d, fn, logf); o.State != api.OutcomeDone {
		t.Fatalf("outcome = %+v, want done", o)
	}
	if len(fn.alerts) != 0 {
		t.Fatalf("a committed install raised %+v", fn.alerts)
	}
}

// The backup restore's slice: a night materialised as a from-backup member, pinned to the fake's
// manifest, that the ring then offers; nightEr is a night that cannot be read.
func (f *fakeInstaller) DataBackupRestore(_ context.Context, url, snapshot, app string) (string, error) {
	f.steps = append(f.steps, "backup-restore:"+snapshot+":"+app)
	if f.nightEr != nil {
		return "", f.nightEr
	}
	raw, _ := json.Marshal(testManifest())
	member := quadlet.SnapshotMember(app, quadlet.TriggerFromBackup, fixedNow)
	f.members = append(f.members, quadlet.SnapshotEntry{Member: member, Meta: quadlet.SnapshotMeta{
		App: app, Trigger: quadlet.TriggerFromBackup, TakenAt: fixedNow.Add(-3 * 24 * time.Hour), Manifest: string(raw),
	}})
	return member, nil
}
func (f *fakeInstaller) SupportsBackupRestore() bool { return !f.oldGuest }

func backupRestore(cfg Config, f *fakeInstaller, app, snapshot string) api.DirectiveOutcome {
	raw, _ := json.Marshal(api.BackupRestore{App: app, Snapshot: snapshot})
	d := api.Directive{ID: "d1", Kind: api.DirectiveBackupRestore, Payload: string(raw)}
	return cfg.applyBackupRestore(context.Background(), f, d, func(string, ...any) {})
}

// TestBackupRestoreIsAMemberRestore: the night goes into the ring first, and from there the
// restore is the ordinary one -- images, stop, undo, swap -- with a history row that names the
// backup rather than an undo.
func TestBackupRestoreIsAMemberRestore(t *testing.T) {
	cfg, f, _ := ringWith(t, testManifest(), nil)
	cfg.BackupDir, cfg.SystemHostCIDR = t.TempDir(), "10.7.0.129/32"
	if o := backupRestore(cfg, f, "home-assistant", ""); o.State != api.OutcomeDone {
		t.Fatalf("outcome = %+v, want done", o)
	}
	joined := strings.Join(f.steps, ",")
	bi := strings.Index(joined, "backup-restore:latest:home-assistant")
	ei := strings.Index(joined, "ensure:")
	si := strings.Index(joined, "stop:")
	ri := strings.Index(joined, "restore:"+quadlet.SnapshotMember("home-assistant", quadlet.TriggerFromBackup, fixedNow))
	if bi < 0 || ei < 0 || si < 0 || ri < 0 || !(bi < ei && ei < si && si < ri) {
		t.Fatalf("order was %v, want materialise -> ensure -> stop -> restore of the night's member", f.steps)
	}
	var meta quadlet.SnapshotMeta
	if len(f.sidecars) != 1 || json.Unmarshal([]byte(f.sidecars[0]), &meta) != nil || meta.Event == nil ||
		!strings.Contains(meta.Event.Reasons[0].What, "Restored the backup from") {
		t.Errorf("the undo point's row does not say a backup was restored: %v", f.sidecars)
	}
}

// TestBackupRestoreRefusesBeforeItTouchesAnything: off, an old guest, a night that cannot be
// read, or a payload naming no app -- each leaves the app running and the ring as it was.
func TestBackupRestoreRefusesBeforeItTouchesAnything(t *testing.T) {
	cases := map[string]func(cfg *Config, f *fakeInstaller){
		"the backup is off":     func(cfg *Config, f *fakeInstaller) { cfg.BackupDir = "" },
		"an old guest":          func(cfg *Config, f *fakeInstaller) { f.oldGuest = true },
		"a night unreadable":    func(cfg *Config, f *fakeInstaller) { f.nightEr = errors.New("that night has no home-assistant") },
		"a payload with no app": func(cfg *Config, f *fakeInstaller) {},
	}
	for name, arrange := range cases {
		cfg, f, _ := ringWith(t, testManifest(), nil)
		cfg.BackupDir, cfg.SystemHostCIDR = t.TempDir(), "10.7.0.129/32"
		arrange(&cfg, f)
		app := "home-assistant"
		if name == "a payload with no app" {
			app = ""
		}
		o := backupRestore(cfg, f, app, "abc12345")
		if o.State != api.OutcomeFailed {
			t.Errorf("%s: outcome = %+v, want failed", name, o)
		}
		joined := strings.Join(f.steps, ",")
		for _, forbidden := range []string{"stop:", ",restore:", "provision", "snapshot:"} {
			if strings.Contains(joined, forbidden) {
				t.Errorf("%s: the restore did %q before refusing: %v", name, forbidden, f.steps)
			}
		}
	}
}

// TestRestoreOntoANodeWithoutTheApp is a new machine putting a household's app back from its
// backup: the app is given its place first (the night's manifest, an empty data subvolume), so the
// undo point is a point like any other and the swap has a live copy to replace -- and nothing is
// stopped, since nothing runs.
func TestRestoreOntoANodeWithoutTheApp(t *testing.T) {
	cfg, f, member := ringWith(t, testManifest(), nil)
	f.prior = map[string]string{}
	o := restore(cfg, f, member)
	if o.State != api.OutcomeDone || !strings.Contains(o.Detail, "installed at") {
		t.Fatalf("outcome = %+v, want done and installed", o)
	}
	joined := strings.Join(f.steps, ",")
	if strings.Contains(joined, "stop:") {
		t.Errorf("stopped an app that was not installed: %v", f.steps)
	}
	pi := strings.Index(joined, "provision:home-assistant")
	ui := strings.Index(joined, "snapshot:"+quadlet.SnapshotMember("home-assistant", quadlet.TriggerAppUndoBefore, fixedNow))
	ri := strings.Index(joined, "restore:")
	ci := strings.LastIndex(joined, "converge")
	if pi < 0 || ui < 0 || ri < 0 || ci < 0 {
		t.Fatalf("the restore did not run its whole sequence: %v", f.steps)
	}
	if !(pi < ui && ui < ri && ri < ci) {
		t.Errorf("order was %v, want provision -> undo -> restore -> converge", f.steps)
	}
	if len(f.manifests) != 2 || f.manifests[0] != f.members[0].Meta.Manifest {
		t.Errorf("provisioned %d manifests, the first %.40q; want the night's, twice", len(f.manifests), f.manifests)
	}
}

// TestRestoreDoesNotGuessThatNothingIsInstalled: a read of the recorded manifest that fails says
// nothing about whether the app is there, and "not there" is what lets the restore install over
// whatever data sits in its place. It refuses, and touches nothing.
func TestRestoreDoesNotGuessThatNothingIsInstalled(t *testing.T) {
	cfg, f, member := ringWith(t, testManifest(), nil)
	f.installedEr = errors.New("the guest did not answer")
	o := restore(cfg, f, member)
	if o.State != api.OutcomeFailed || !strings.Contains(o.Detail, "nothing was changed") {
		t.Fatalf("outcome = %+v, want a refusal that changed nothing", o)
	}
	joined := strings.Join(f.steps, ",")
	for _, forbidden := range []string{"stop:", "provision", "snapshot:", "restore:"} {
		if strings.Contains(joined, forbidden) {
			t.Errorf("a restore that could not read the app did %q: %v", forbidden, f.steps)
		}
	}
}

// TestRestoreOntoANodeWithoutTheAppSaysWhatItLeft: once the app has its place, a failure is no
// longer "nothing was changed" -- the app is installed, empty and stopped, and restoring again
// finishes it.
func TestRestoreOntoANodeWithoutTheAppSaysWhatItLeft(t *testing.T) {
	cfg, f, member := ringWith(t, testManifest(), nil)
	f.prior = map[string]string{}
	f.snapEr = errors.New("no space left on device")
	o := restore(cfg, f, member)
	if o.State != api.OutcomeFailed || !strings.Contains(o.Detail, "installed here but empty") || strings.Contains(o.Detail, "nothing was changed") {
		t.Fatalf("outcome = %+v, want a failure that says the app is installed but empty", o)
	}
	if strings.Contains(strings.Join(f.steps, ","), "restore:") {
		t.Errorf("the data was swapped after the undo failed: %v", f.steps)
	}
}

// usageGuest is a guest that measures apps: the answer it gives, and the app it was asked about.
type usageGuest struct {
	old   bool
	usage dashboard.AppUsage
	asked string
}

func (g *usageGuest) Usage(_ context.Context, app string) (dashboard.AppUsage, error) {
	g.asked = app
	return g.usage, nil
}
func (g *usageGuest) SupportsUsage() bool { return !g.old }

// The storage card's read: the app page may ask it, the cloud may not, and the guest's answer is
// relayed whole; a guest too old to measure is told so without being asked.
func TestTheAppPageMayAskWhatAnAppStores(t *testing.T) {
	if !guestMayAsk(api.Directive{Kind: api.DirectiveAppUsage}) || !localOnlyKinds[api.DirectiveAppUsage] {
		t.Fatal("app-usage is not the page's to ask, or the cloud may ask it")
	}
	g := &usageGuest{usage: dashboard.AppUsage{Data: &dashboard.TierUsage{Total: 3e9, Cap: 4e10, Members: 3, Measured: true, Current: 2e9, Uncompressed: 5e9, History: 1e9}, Measuring: true}}
	o := Config{}.applyAppUsage(context.Background(), g, api.Directive{ID: "d", Kind: api.DirectiveAppUsage, Payload: "immich"})
	var got dashboard.AppUsage
	if o.State != api.OutcomeDone || json.Unmarshal([]byte(o.Detail), &got) != nil || g.asked != "immich" {
		t.Fatalf("outcome %+v, asked %q", o, g.asked)
	}
	if !got.Measuring || got.Files != nil || *got.Data != *g.usage.Data {
		t.Errorf("relayed %+v, want %+v", got, g.usage)
	}
	old := &usageGuest{old: true}
	if o := (Config{}).applyAppUsage(context.Background(), old, api.Directive{ID: "d", Payload: "immich"}); o.State != api.OutcomeFailed || old.asked != "" {
		t.Errorf("a guest too old to measure: %+v, asked %q", o, old.asked)
	}
}

// cacheGuest is a guest that can empty an app's cache, the fake installer's steps recording it.
type cacheGuest struct {
	*fakeInstaller
	emptyEr error
}

func (g cacheGuest) EmptyCache(_ context.Context, app string) error {
	g.steps = append(g.steps, "empty-cache:"+app)
	return g.emptyEr
}
func (g cacheGuest) SupportsEmptyCache() bool { return true }

// The storage card's clear stops the app's containers, empties its cache and starts it again by
// converge -- in that order, and the start whether or not the emptying worked, since the app was
// running when the household asked. Refused, with nothing stopped, for an app that keeps no
// cache, one not installed, and a guest that cannot empty one.
func TestClearingTheCacheStopsEmptiesAndStartsTheApp(t *testing.T) {
	withCache := testManifest()
	withCache.Containers[0].Mounts = append(withCache.Containers[0].Mounts, manifest.Mount{Tier: manifest.TierCache, Dir: "c", Path: "/cache"})
	raw, err := json.Marshal(withCache)
	if err != nil {
		t.Fatal(err)
	}
	plain, err := json.Marshal(testManifest())
	if err != nil {
		t.Fatal(err)
	}
	ask := func(g appInstaller) api.DirectiveOutcome {
		return Config{}.applyAppCacheEmpty(context.Background(), g, api.Directive{Kind: api.DirectiveAppCacheEmpty, Payload: "home-assistant"}, t.Logf)
	}

	f := &fakeInstaller{prior: map[string]string{"home-assistant": string(raw)}}
	if o := ask(cacheGuest{fakeInstaller: f}); o.State != api.OutcomeDone {
		t.Fatalf("outcome %+v", o)
	}
	stop := slices.Index(f.steps, "stop:briard-home-assistant-ha.service")
	empty := slices.Index(f.steps, "empty-cache:home-assistant")
	start := slices.Index(f.steps, "converge")
	if stop < 0 || empty < stop || start < empty {
		t.Errorf("steps %v, want stop, empty, converge", f.steps)
	}

	f = &fakeInstaller{prior: map[string]string{"home-assistant": string(raw)}}
	if o := ask(cacheGuest{fakeInstaller: f, emptyEr: errors.New("busy")}); o.State != api.OutcomeFailed || !slices.Contains(f.steps, "converge") {
		t.Errorf("a failed emptying: outcome %+v, steps %v; want failed, and the app started again", o, f.steps)
	}

	for name, g := range map[string]appInstaller{
		"no cache":      cacheGuest{fakeInstaller: &fakeInstaller{prior: map[string]string{"home-assistant": string(plain)}}},
		"not installed": cacheGuest{fakeInstaller: &fakeInstaller{}},
		"old guest":     &fakeInstaller{prior: map[string]string{"home-assistant": string(raw)}},
	} {
		o := ask(g)
		var steps []string
		switch g := g.(type) {
		case cacheGuest:
			steps = g.steps
		case *fakeInstaller:
			steps = g.steps
		}
		if o.State != api.OutcomeFailed || slices.ContainsFunc(steps, func(s string) bool { return strings.HasPrefix(s, "stop:") }) {
			t.Errorf("%s: outcome %+v, steps %v; want refused with nothing stopped", name, o, steps)
		}
	}
}

// TestHealthGateFollowsAReconnect: a guest that stalled long enough for the liveness rule to close
// the channel, and then served again, is asked over the channel Run re-established -- and the
// install holds that one from then on, so the readiness verdict, the commit and a revert ask over
// it too. Asking the dead client again would read as a failed install, then a revert that could
// not reach the guest either.
func TestHealthGateFollowsAReconnect(t *testing.T) {
	dead := &fakeInstaller{healthEr: fmt.Errorf("%w: use of closed network connection", guestfirmware.ErrChannelDown)}
	back := &fakeInstaller{healthy: true}
	cfg := Config{acts: newActLane()}
	cfg.acts.holding(dead)
	go func() {
		time.Sleep(50 * time.Millisecond)
		cfg.acts.holding(back) // Run's reconnect
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var g appInstaller = dead
	if err := cfg.awaitHealthy(ctx, &g, "mealie", t.Logf); err != nil {
		t.Fatalf("the gate failed across a reconnect: %v", err)
	}
	if g != appInstaller(back) {
		t.Error("the install still holds the dead client; the steps after the gate would fail on it")
	}
	if back.healthOf != "mealie" {
		t.Errorf("the re-established channel was never asked (healthOf %q)", back.healthOf)
	}
}

// TestHealthGateWithNoReconnectEndsWithItsContext: a guest that does not come back is not waited
// on past the act's own ctx -- following a reconnect never turns a dead guest into a hung act.
func TestHealthGateWithNoReconnectEndsWithItsContext(t *testing.T) {
	dead := &fakeInstaller{healthEr: fmt.Errorf("%w: use of closed network connection", guestfirmware.ErrChannelDown)}
	cfg := Config{acts: newActLane()}
	cfg.acts.holding(dead)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	var g appInstaller = dead
	start := time.Now()
	if err := cfg.awaitHealthy(ctx, &g, "mealie", t.Logf); err == nil {
		t.Fatal("the gate passed with no channel to ask over")
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("the gate outlived its context by %s", d)
	}
}

func (f *fakeInstaller) MemoryOnline(context.Context, bool) error          { return nil }
func (f *fakeInstaller) SupportsMemoryOnline() bool                        { return !f.oldGuest }
func (f *fakeInstaller) MemorySwap(context.Context, int, int, int64) error { return nil }
func (f *fakeInstaller) SupportsMemorySwap() bool                          { return !f.oldGuest }

// TestAnUpdateUnderTheSameVersionNamesWhatMoved: when the version a person is told stays, the
// update's title, and its undo's, name what moved under it.
func TestAnUpdateUnderTheSameVersionNamesWhatMoved(t *testing.T) {
	withMatter := func(version, hex string) manifest.Manifest {
		m := testManifest()
		m.Version = ""
		m.Containers[0].Version = "2026.12.1"
		m.Containers = append(m.Containers, manifest.Container{Name: "matter", Version: version,
			Image: "ghcr.io/x/matter@sha256:" + strings.Repeat(hex, 64)})
		return m
	}
	prior, err := json.Marshal(withMatter("1.5.5", "b"))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name      string
		readiness [][]hass.Entry
		want      []string
	}{
		{"it takes", [][]hass.Entry{sample("loaded"), sample("loaded")}, []string{"Updated: 2026.12.1 · Matter update"}},
		{"it is undone", [][]hass.Entry{sample("loaded", "loaded"), sample("setup_error", "setup_error")},
			[]string{"Updated: 2026.12.1 · Matter update", "The update to 2026.12.1 · Matter update did not work and was undone"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := catalogFor(t, withMatter("1.5.6", "c"))
			cfg.readinessSettle = time.Millisecond
			f := &fakeInstaller{readiness: tc.readiness, prior: map[string]string{"home-assistant": string(prior)}}
			f.primary, f.active, f.healthy = true, true, true
			cfg.applyAppInstall(context.Background(), f, api.Directive{ID: "d1", Kind: api.DirectiveAppInstall, Payload: "home-assistant"}, nil, func(string, ...any) {})
			var got []string
			for _, ev := range sidecarEvents(t, f) {
				if ev != nil && len(ev.Reasons) > 0 {
					got = append(got, ev.Reasons[0].What)
				}
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("titles %q; want %q", got, tc.want)
			}
		})
	}
}
