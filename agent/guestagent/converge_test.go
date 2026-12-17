package guestagent

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strings"
	"testing"
	"time"

	"briard.io/agent/hass"
	"briard.io/agent/quadlet"
	"briard.io/shared/routes"
)

// A manifest the fixture catalog could have signed. Digest-pinned, which is what makes an
// exists-or-pull warm safe (converge.go argues why).
const dummyManifest = `{"name":"dummy","version":"1","network":"host","containers":[{"name":"app",` +
	`"image":"localhost/briard-dummy@sha256:1111111111111111111111111111111111111111111111111111111111111111",` +
	`"mounts":[{"tier":"data","dir":"app","path":"/data"}],"primary":true,"port":8080,"healthPath":"/healthz"}]}`

const otherManifest = `{"name":"other","version":"1","network":"host","containers":[{"name":"app",` +
	`"image":"localhost/briard-other@sha256:2222222222222222222222222222222222222222222222222222222222222222",` +
	`"primary":true,"port":9090,"healthPath":"/healthz"}]}`

// mosquitto where it matters here: the manifest port is 9883, the management API the broker binds
// to the guest's loopback -- which is exactly why the reverse proxy must not route to it.
const mosquittoManifest = `{"name":"mosquitto","version":"2.1.2","containers":[{"name":"broker",` +
	`"image":"docker.io/library/eclipse-mosquitto@sha256:3333333333333333333333333333333333333333333333333333333333333333",` +
	`"mounts":[{"tier":"data","dir":"broker","path":"/mosquitto/data"}],"primary":true,"port":9883,"healthPath":"/api/v1/listeners"}]}`

// convergeExec is a fakeExec taught the two directory listings converge reads and the podman
// image store it asks about. Everything else falls through to fakeExec's defaults.
type convergeExec struct {
	fakeExec
	apps        []string // what <manifestDir> holds; nil = the directory does not exist
	quadlet     []string // what <quadletDir> holds
	haveImage   bool     // whether `podman image exists <ref>` succeeds
	failExtract bool     // whether the per-app extraction out of the image fails
	failStart   map[string]bool
	// podNetwork models `podman network inspect`: the subnet the briard network carries, or "" for
	// a network that does not exist (inspect fails, which is how the real one reports absence).
	podNetwork string
}

func (c *convergeExec) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	c.fakeExec.runs = append(c.fakeExec.runs, append([]string{name}, args...))
	switch {
	case name == "mv" && len(args) == 3 && args[0] == "-T" && strings.HasPrefix(args[1], manifestDir+"/"):
		body, ok := c.fakeExec.files[args[1]]
		if !ok {
			return []byte("mv: cannot stat"), errors.New("exit status 1")
		}
		delete(c.fakeExec.files, args[1])
		c.fakeExec.files[args[2]] = body
		return nil, nil
	case name == "rm" && len(args) == 2 && args[0] == "-f" && strings.HasPrefix(args[1], manifestDir+"/"):
		delete(c.fakeExec.files, args[1])
		return nil, nil
	case name == "btrfs" && len(args) > 0 && args[0] == "qgroup":
		return c.fakeExec.qgroup(args[1:])
	case name == "podman" && len(args) >= 2 && args[0] == "network" && args[1] == "inspect":
		if c.podNetwork == "" {
			return nil, errors.New("exit status 125") // no such network
		}
		return []byte(c.podNetwork + "\n"), nil
	case name == "podman" && len(args) >= 4 && args[0] == "network" && args[1] == "create":
		c.podNetwork = args[3]
		return nil, nil
	case name == "podman" && len(args) == 3 && args[0] == "image" && args[1] == "exists":
		if c.haveImage {
			return nil, nil
		}
		return nil, errors.New("exit status 125")
	case name == "systemctl" && len(args) == 2 && (args[0] == "start" || args[0] == "restart") && c.failStart[args[1]]:
		return []byte("Job failed"), errors.New("exit status 1")
	case name == "podman" && len(args) == 3 && args[0] == "cp":
		// Preparation extracts a script out of the image; converge skips an app whose extraction
		// fails or comes back empty. failExtract models an image whose layout moved, which must
		// cost one app, not the node.
		if c.failExtract {
			return []byte("Error: no such file or directory"), errors.New("exit status 125")
		}
		c.fakeExec.WriteFile(args[2], []byte("#!/bin/sh\nexec true\n"))
		return nil, nil
	}
	return nil, nil
}

// ListDir answers the two listings converge reads from the test's own lists, and any other from
// fakeExec. The manifest directory holds the apps named plus whatever staging put in it, so a test
// that stages sees its own files the way the real directory would show them.
func (c *convergeExec) ListDir(dir string) ([]string, error) {
	var names []string
	switch dir {
	case manifestDir:
		if c.apps == nil {
			return nil, &fs.PathError{Op: "open", Path: dir, Err: fs.ErrNotExist}
		}
		names = slices.Clone(c.apps)
		for f := range c.fakeExec.files {
			if n, ok := strings.CutPrefix(f, manifestDir+"/"); ok && !slices.Contains(names, n) {
				names = append(names, n)
			}
		}
	case quadletDir:
		names = slices.Clone(c.quadlet)
	default:
		return c.fakeExec.ListDir(dir)
	}
	names = slices.DeleteFunc(names, func(n string) bool { return strings.HasPrefix(n, ".") })
	slices.Sort(names)
	return names, nil
}

// ran reports whether the fake saw this exact command line.
func (c *convergeExec) ran(argv ...string) bool {
	for _, r := range c.fakeExec.runs {
		if len(r) == len(argv) {
			same := true
			for i := range r {
				if r[i] != argv[i] {
					same = false
					break
				}
			}
			if same {
				return true
			}
		}
	}
	return false
}

func dummyNode(t *testing.T) *convergeExec {
	t.Helper()
	x := &convergeExec{apps: []string{"dummy.json"}, haveImage: true}
	x.fakeExec.files = map[string]string{manifestDir + "/dummy.json": dummyManifest}
	return x
}

// TestConvergeRendersFromTheVolume is converge's whole point: a node that was never
// told about an app -- never rendered, never cached, never chained -- still runs it, because
// the volume said so. Without it a survivor promotes and serves nothing.
func TestConvergeRendersFromTheVolume(t *testing.T) {
	x := dummyNode(t)
	if _, err := Converge(context.Background(), x, ""); err != nil {
		t.Fatalf("Converge: %v", err)
	}
	for _, f := range []string{"briard-dummy.pod", "briard-dummy-app.container", "briard-dummy-app.image"} {
		if _, ok := x.fakeExec.files[quadletDir+"/"+f]; !ok {
			t.Fatalf("converge did not write %s; wrote %v", f, keys(x.fakeExec.files))
		}
	}
	if !x.ran("systemctl", "daemon-reload") {
		t.Fatal("converge did not reload systemd, so quadlet never generated the units")
	}
	// The pod and its members both: starting the pod does not start them.
	if !x.ran("systemctl", "start", "briard-dummy-pod.service") ||
		!x.ran("systemctl", "start", "briard-dummy-app.service") {
		t.Fatalf("converge did not start the app units; ran %v", x.fakeExec.runs)
	}
}

// TestConvergeToNothingIsNotAnError: the shipped zero-app node has no manifest directory at
// all. It must promote, not refuse -- refusing would take the VIP down on every node nobody has
// given a workload to, which is every node at install time.
func TestConvergeToNothingIsNotAnError(t *testing.T) {
	x := &convergeExec{} // apps nil => `ls` fails => no such directory
	if _, err := Converge(context.Background(), x, ""); err != nil {
		t.Fatalf("a zero-app node must converge successfully to nothing, got: %v", err)
	}
	if x.ran("systemctl", "daemon-reload") == false && len(x.fakeExec.files) > 1 {
		t.Fatal("nothing installed, yet converge wrote app units")
	}
}

// TestConvergeRefusesAnUnusableManifest is the deliberate other side: an absent directory means
// nothing is installed (a state we ship), but a present manifest that will not parse means this
// node cannot honour what the volume says it runs. Promoting anyway silently loses the household
// an app -- the failure converge exists to end -- so converge fails, and the promotion with it.
func TestConvergeRefusesAnUnusableManifest(t *testing.T) {
	x := &convergeExec{apps: []string{"dummy.json"}, haveImage: true}
	x.fakeExec.files = map[string]string{manifestDir + "/dummy.json": "{not json"}
	_, err := Converge(context.Background(), x, "")
	if err == nil {
		t.Fatal("converge accepted a manifest that does not parse — the node would promote and serve nothing")
	}
	if !strings.Contains(err.Error(), "does not parse") {
		t.Fatalf("unhelpful error for a corrupt manifest: %v", err)
	}
}

// TestConvergeDoesNotPullAPresentImage is the running-never-needs-network doctrine on the
// failover path. Starting an .image unit is a registry pull (measured with podman's own
// generator), so a resident image must not have its unit started.
func TestConvergeDoesNotPullAPresentImage(t *testing.T) {
	x := dummyNode(t)
	if _, err := Converge(context.Background(), x, ""); err != nil {
		t.Fatalf("Converge: %v", err)
	}
	if x.ran("systemctl", "start", "briard-dummy-app-image.service") || x.ran("systemctl", "restart", "briard-dummy-app-image.service") {
		t.Fatal("converge started the .image unit for an image already in local storage — that is a registry pull on the promotion path")
	}
}

// TestConvergePullsAMissingImage is the other half: skip-always passes the test above,
// pull-always passes this one, only exists-or-pull passes both. Reaching this branch means the
// design was not upheld (install warms, prewarm warms every standby) -- but a short wait beats a
// node that will not come up, and the manifest's digest pins the bytes so a pull returns exactly
// those or fails.
func TestConvergePullsAMissingImage(t *testing.T) {
	x := dummyNode(t)
	x.haveImage = false
	if _, err := Converge(context.Background(), x, ""); err != nil {
		t.Fatalf("Converge: %v", err)
	}
	// Restart: the oneshot unit that pulled once stays active, and a start of it runs nothing.
	// Only a real systemd shows that; app-install.nix removes an image under an active unit.
	if !x.ran("systemctl", "restart", "briard-dummy-app-image.service") {
		t.Fatalf("converge did not fetch an absent image; ran %v", x.fakeExec.runs)
	}
}

// TestConvergeFailsWhenAnAbsentImageCannotBeFetched: the bound on the branch above. If the pull
// cannot happen (no WAN), converge must fail rather than start a partial chain -- which takes the
// VIP down and surfaces honestly, instead of promoting a node that cannot serve.
func TestConvergeFailsWhenAnAbsentImageCannotBeFetched(t *testing.T) {
	x := dummyNode(t)
	x.haveImage = false
	x.failStart = map[string]bool{"briard-dummy-app-image.service": true}
	if _, err := Converge(context.Background(), x, ""); err == nil {
		t.Fatal("converge promoted with an image it could neither find nor fetch")
	}
	if x.ran("systemctl", "start", "briard-dummy-app.service") {
		t.Fatal("converge started the container after the image fetch failed — a partial chain")
	}
}

// TestAAppThatWillNotStartDoesNotFailConverge is the failure rule: converge's
// own failure demotes, an app's failure alerts and promotes. A code fault is deterministic, so
// the peer running the identical closure hits it identically and the failover only flaps; and one
// broken app must not take the other N-1 down with it.
func TestAAppThatWillNotStartDoesNotFailConverge(t *testing.T) {
	x := &convergeExec{apps: []string{"dummy.json", "other.json"}, haveImage: true}
	x.fakeExec.files = map[string]string{
		manifestDir + "/dummy.json": dummyManifest,
		manifestDir + "/other.json": otherManifest,
	}
	x.failStart = map[string]bool{"briard-dummy-app.service": true}
	if _, err := Converge(context.Background(), x, ""); err != nil {
		t.Fatalf("a crashing app demoted the node: %v", err)
	}
	// ...and the other app still ran: without this "N-1" half the test passes an implementation
	// that gives up at the first failure.
	if !x.ran("systemctl", "start", "briard-other-app.service") {
		t.Fatalf("one broken app stopped the others from starting; ran %v", x.fakeExec.runs)
	}
}

// TestConvergeRemovesOrphanUnits: converge is the whole truth about what this node runs, not an
// addition to it. An app uninstalled elsewhere, or renamed, leaves unit source behind, and an
// orphan .container is a unit a later converge could start against data that no longer exists.
func TestConvergeRemovesOrphanUnits(t *testing.T) {
	x := dummyNode(t)
	x.quadlet = []string{"briard-gone-app.container", "briard-gone.pod", "user-thing.container"}
	if _, err := Converge(context.Background(), x, ""); err != nil {
		t.Fatalf("Converge: %v", err)
	}
	for _, orphan := range []string{"briard-gone-app.container", "briard-gone.pod"} {
		if !x.ran("rm", "-f", quadletDir+"/"+orphan) {
			t.Fatalf("converge left the orphan %s behind; ran %v", orphan, x.fakeExec.runs)
		}
	}
	// A quadlet file someone else put there is theirs. Owning the whole directory would make
	// installing an app a way to delete a user's own unit.
	if x.ran("rm", "-f", quadletDir+"/user-thing.container") {
		t.Fatal("converge deleted a unit it did not render and does not own")
	}
}

// TestConvergeStopStopsWhatItStarted, in reverse. The app units are not chain members, so
// drbd-reactor stops nothing on demote -- without this the containers keep running on a volume
// that is about to be unmounted.
func TestConvergeStopStopsWhatItStarted(t *testing.T) {
	x := dummyNode(t)
	if _, err := Converge(context.Background(), x, ""); err != nil {
		t.Fatalf("Converge: %v", err)
	}
	before := len(x.fakeExec.runs)
	if err := ConvergeStop(context.Background(), x); err != nil {
		t.Fatalf("ConvergeStop: %v", err)
	}
	var stopped []string
	for _, r := range x.fakeExec.runs[before:] {
		if len(r) == 3 && r[0] == "systemctl" && r[1] == "stop" {
			stopped = append(stopped, r[2])
		}
	}
	want := []string{"briard-dummy-app.service", "briard-dummy-pod.service"}
	if fmt.Sprint(stopped) != fmt.Sprint(want) {
		t.Fatalf("stopped %v, want %v — containers must go before their pod, as the promoter unwound", stopped, want)
	}
}

// TestConvergeStopOnANodeThatNeverConverged is the demote path on a node that never promoted, or
// that already stopped. It must be a silent success: a failed ExecStop leaves briard-apps
// active, which blocks the unmount queued behind it.
func TestConvergeStopOnANodeThatNeverConverged(t *testing.T) {
	x := &convergeExec{}
	if err := ConvergeStop(context.Background(), x); err != nil {
		t.Fatalf("stopping a node that never converged must be a no-op, got: %v", err)
	}
}

// A converge, and a converge's stop, wait for one in flight in another process: the promotion's
// converge (briard-apps) and an install's (the agent) each render the volume as they found it at
// their start, so interleaved, the one that read it first stops what the other just started as
// no longer rendered. The lock held here stands in for the other process.
func TestConvergeWaitsForOneInFlight(t *testing.T) {
	for name, run := range map[string]func(Executor) error{
		"converge":      func(x Executor) error { _, err := Converge(context.Background(), x, ""); return err },
		"converge stop": func(x Executor) error { return ConvergeStop(context.Background(), x) },
	} {
		t.Run(name, func(t *testing.T) {
			unlock, err := lockFile(convergeLock)
			if err != nil {
				t.Fatal(err)
			}
			x := &convergeExec{}
			done := make(chan error, 1)
			go func() { done <- run(x) }()
			select {
			case err := <-done:
				unlock()
				t.Fatalf("%s ran while another held the lock (err %v)", name, err)
			case <-time.After(200 * time.Millisecond):
			}
			unlock()
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(5 * time.Second):
				t.Fatalf("%s did not run once the lock was released", name)
			}
		})
	}
}

func keys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// dummyManifestV2 is the same app at a new version: same name, therefore the same unit names,
// and a different image digest. This is the real upgrade shape (home-assistant 2026.8 -> 2026.9),
// and the one a start alone cannot deliver.
const dummyManifestV2 = `{"name":"dummy","version":"2","network":"host","containers":[{"name":"app",` +
	`"image":"localhost/briard-dummy@sha256:3333333333333333333333333333333333333333333333333333333333333333",` +
	`"mounts":[{"tier":"data","dir":"app","path":"/data"}],"primary":true,"port":8080,"healthPath":"/healthz"}]}`

// TestConvergeBouncesAAppWhoseRenderingChanged is the upgrade case. systemd does not restart
// an already-active unit on daemon-reload, so a converge that only ever starts would leave the
// old container serving while every file on disk described the new one — green, and wrong.
func TestConvergeBouncesAAppWhoseRenderingChanged(t *testing.T) {
	x := dummyNode(t)
	if _, err := Converge(context.Background(), x, ""); err != nil {
		t.Fatalf("first Converge: %v", err)
	}
	// The upgrade: a new manifest lands on the volume and the node re-converges in place.
	x.fakeExec.files[manifestDir+"/dummy.json"] = dummyManifestV2
	x.quadlet = []string{"briard-dummy.pod", "briard-dummy-app.container", "briard-dummy-app.image"}
	before := len(x.fakeExec.runs)
	if _, err := Converge(context.Background(), x, ""); err != nil {
		t.Fatalf("re-Converge: %v", err)
	}
	var stopped []string
	for _, r := range x.fakeExec.runs[before:] {
		if len(r) == 3 && r[0] == "systemctl" && r[1] == "stop" {
			stopped = append(stopped, r[2])
		}
	}
	// The container before the pod: stopping the pod first makes podman kill its members out
	// from under their units, so each lands in `failed` rather than stopping cleanly.
	want := []string{"briard-dummy-app.service", "briard-dummy-pod.service"}
	if fmt.Sprint(stopped) != fmt.Sprint(want) {
		t.Fatalf("an upgraded app was not bounced: stopped %v, want %v", stopped, want)
	}
}

// TestConvergeBouncesEvenWhenTheUnitsWereWrittenForIt: the install path is another writer. It
// renders the new units through app.render before asking the node to converge, so against disk
// every upgrade is a no-op: nothing is bounced, `systemctl start` on an active unit does nothing,
// the old container keeps serving while the volume and the report name the new version, and the
// install's health gate passes on it -- a broken version installs "healthy". So converge compares
// against what it started, not what is on disk, and this test writes the new bytes to disk
// first, exactly as the install path does.
func TestConvergeBouncesEvenWhenTheUnitsWereWrittenForIt(t *testing.T) {
	x := dummyNode(t)
	if _, err := Converge(context.Background(), x, ""); err != nil {
		t.Fatalf("first Converge: %v", err)
	}
	// The install: the new manifest lands on the volume and the new units are rendered to /run by
	// the host, before converge is asked to make the node match.
	x.fakeExec.files[manifestDir+"/dummy.json"] = dummyManifestV2
	x.quadlet = []string{"briard-dummy.pod", "briard-dummy-app.container", "briard-dummy-app.image"}
	svcs, err := renderVolume(context.Background(), x, "")
	if err != nil {
		t.Fatalf("render the upgrade: %v", err)
	}
	for name, body := range merged(svcs).Files {
		x.fakeExec.files[quadletDir+"/"+name] = body
	}
	before := len(x.fakeExec.runs)
	if _, err := Converge(context.Background(), x, ""); err != nil {
		t.Fatalf("re-Converge: %v", err)
	}
	var stopped []string
	for _, r := range x.fakeExec.runs[before:] {
		if len(r) == 3 && r[0] == "systemctl" && r[1] == "stop" {
			stopped = append(stopped, r[2])
		}
	}
	want := []string{"briard-dummy-app.service", "briard-dummy-pod.service"}
	if fmt.Sprint(stopped) != fmt.Sprint(want) {
		t.Fatalf("an upgrade whose units were pre-rendered was not bounced: stopped %v, want %v", stopped, want)
	}
}

// TestConvergeLeavesAnUnchangedAppAlone is the half that keeps the one above honest: bouncing
// unconditionally would also pass it. Converge runs on every promotion and every install, so an
// app nobody touched must not be taken down because a different one was upgraded.
func TestConvergeLeavesAnUnchangedAppAlone(t *testing.T) {
	x := &convergeExec{apps: []string{"dummy.json", "other.json"}, haveImage: true}
	x.fakeExec.files = map[string]string{
		manifestDir + "/dummy.json": dummyManifest,
		manifestDir + "/other.json": otherManifest,
	}
	if _, err := Converge(context.Background(), x, ""); err != nil {
		t.Fatalf("first Converge: %v", err)
	}
	x.fakeExec.files[manifestDir+"/dummy.json"] = dummyManifestV2 // only `dummy` is upgraded
	x.quadlet = []string{
		"briard-dummy.pod", "briard-dummy-app.container", "briard-dummy-app.image",
		"briard-other.pod", "briard-other-app.container", "briard-other-app.image",
	}
	before := len(x.fakeExec.runs)
	if _, err := Converge(context.Background(), x, ""); err != nil {
		t.Fatalf("re-Converge: %v", err)
	}
	for _, r := range x.fakeExec.runs[before:] {
		if len(r) == 3 && r[0] == "systemctl" && r[1] == "stop" && strings.HasPrefix(r[2], "briard-other") {
			t.Fatalf("upgrading `dummy` took `other` down: stopped %s", r[2])
		}
	}
}

// TestConvergeVerbsAreAdvertised: the host gates the whole install on the handshake
// (SupportsAppConverge), so a verb the dispatch switch handles but the capability list omits is
// invisible — an install would refuse a guest that could in fact do the work. The handshake is
// essential: Supports returns true before one (caps nil), so an un-handshaken client passes
// whatever the capability list says.
func TestConvergeVerbsAreAdvertised(t *testing.T) {
	g := dial(t, dummyNode(t))
	if _, err := g.Handshake(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !g.SupportsAppConverge() {
		t.Fatal("app.converge is handled but not advertised — every install would refuse this guest")
	}
	for _, v := range []string{verbAppStage, verbAppCommit, verbAppDiscard, verbAppPending} {
		if !g.Supports(v) {
			t.Fatalf("%s is handled but not advertised", v)
		}
	}
}

// A Home Assistant manifest as the catalog signs one. Same shape as the dummy's; the name is
// what makes it different, which is the point of the assertions below.
const hassManifest = `{"name":"home-assistant","version":"2026.7.1","network":"host","containers":[{"name":"app",` +
	`"image":"ghcr.io/home-assistant/home-assistant@sha256:3333333333333333333333333333333333333333333333333333333333333333",` +
	`"mounts":[{"tier":"data","dir":"app","path":"/config"}],"primary":true,"port":8123,"healthPath":"/manifest.json"}]}`

func hassNode(t *testing.T) *convergeExec {
	t.Helper()
	x := &convergeExec{apps: []string{"home-assistant.json"}, haveImage: true}
	x.fakeExec.files = map[string]string{manifestDir + "/home-assistant.json": hassManifest}
	return x
}

// TestConvergePreparesTheControlChannel: Home Assistant's control channel is materialised in
// converge, the only path every node takes — the Primary that ran the install, a survivor
// promoting into an app it was never told about, every guest reboot (/run is tmpfs). Install-time
// only would leave that survivor mounting missing files, and podman creates a missing bind source
// as a directory; one shadowed over HA's run script is an app that can never start.
func TestConvergePreparesTheControlChannel(t *testing.T) {
	x := hassNode(t)
	if _, err := Converge(context.Background(), x, ""); err != nil {
		t.Fatalf("Converge: %v", err)
	}
	if _, ok := x.fakeExec.files[hass.TokenPath+".new"]; !ok {
		t.Fatalf("converge minted no token; wrote %v", keys(x.fakeExec.files))
	}
	// Before the container starts, or the bind resolves to nothing.
	prepared, started := -1, -1
	for i, r := range x.fakeExec.runs {
		if prepared < 0 && len(r) > 1 && r[0] == "podman" && r[1] == "cp" {
			prepared = i
		}
		if started < 0 && len(r) == 3 && r[0] == "systemctl" && r[1] == "start" && r[2] == "briard-home-assistant-app.service" {
			started = i
		}
	}
	if prepared < 0 {
		t.Fatalf("converge did not extract Home Assistant's own run script; ran %v", x.fakeExec.runs)
	}
	if started < 0 || prepared > started {
		t.Fatalf("the control channel was prepared after the container started (prepare=%d start=%d)", prepared, started)
	}
}

// TestConvergeLeavesOtherAppsAlone: the knowledge is keyed on the catalog name, so an app
// the product knows nothing about converges with no Home Assistant preparation at all.
func TestConvergeLeavesOtherAppsAlone(t *testing.T) {
	x := dummyNode(t)
	if _, err := Converge(context.Background(), x, ""); err != nil {
		t.Fatalf("Converge: %v", err)
	}
	for _, r := range x.fakeExec.runs {
		if len(r) > 1 && r[0] == "podman" && r[1] == "create" {
			t.Fatalf("an app that is not home-assistant staged an extraction container: %v", r)
		}
	}
	if _, ok := x.fakeExec.files[hass.TokenPath+".new"]; ok {
		t.Fatal("an app that is not home-assistant got a Home Assistant token")
	}
}

// TestPreparationFailureCostsOneAppNotTheNode: preparation is the one converge step whose inputs
// are the app's (its image's own layout), so an app whose upstream packaging moved must not take
// the other N-1 down with it. Converge succeeds, the node promotes, the healthy app runs, and the
// broken one is named rather than started. Not starting it is also what makes it safe: the
// rendered unit names bind sources Prepare writes, and podman creates a missing source as a
// root-owned directory — a container that can never start and a path a later Prepare cannot fix.
func TestPreparationFailureCostsOneAppNotTheNode(t *testing.T) {
	x := &convergeExec{
		apps:        []string{"dummy.json", "home-assistant.json"},
		haveImage:   true,
		failExtract: true,
	}
	x.fakeExec.files = map[string]string{
		manifestDir + "/dummy.json":          dummyManifest,
		manifestDir + "/home-assistant.json": hassManifest,
	}
	skipped, err := Converge(context.Background(), x, "")
	if err != nil {
		t.Fatalf("one app's preparation failure took the whole converge down: %v", err)
	}
	if len(skipped) != 1 || skipped[0] != "home-assistant" {
		t.Fatalf("skipped = %v, want [home-assistant]", skipped)
	}
	// The healthy app ran...
	if !x.ran("systemctl", "start", "briard-dummy-app.service") {
		t.Fatalf("the healthy app was not started; ran %v", x.fakeExec.runs)
	}
	// ...and the broken one was not started at all.
	for _, u := range []string{"briard-home-assistant-pod.service", "briard-home-assistant-app.service"} {
		if x.ran("systemctl", "start", u) {
			t.Fatalf("%s was started with no control channel prepared for it", u)
		}
	}
	// Its bytes must not be recorded as running, or the next converge treats them as current and
	// never retries.
	started := x.fakeExec.files[startedFile]
	if strings.Contains(started, "briard-home-assistant") {
		t.Fatalf("an app that was never started was recorded as started:\n%s", started)
	}
	if !strings.Contains(started, "briard-dummy") {
		t.Fatalf("the app that DID start was not recorded:\n%s", started)
	}
}

// TestPreparationFailureLeavesTheOldContainerServing: on an upgrade whose new image cannot be
// prepared, the running container is the old version and it is still serving. Stopping it would
// turn a failed upgrade into an outage, so the skip covers the stop as well as the start — the
// install path is told through the return value and reverts.
func TestPreparationFailureLeavesTheOldContainerServing(t *testing.T) {
	x := &convergeExec{apps: []string{"home-assistant.json"}, haveImage: true, failExtract: true}
	x.fakeExec.files = map[string]string{manifestDir + "/home-assistant.json": hassManifest}
	if _, err := Converge(context.Background(), x, ""); err != nil {
		t.Fatalf("Converge: %v", err)
	}
	for _, r := range x.fakeExec.runs {
		if len(r) == 3 && r[0] == "systemctl" && r[1] == "stop" {
			t.Fatalf("the old container was stopped for an upgrade that could not be prepared: %v", r)
		}
	}
}

// The reverse proxy's routing table is converge's output too: the same pass that renders the
// units writes where each app can be reached and under what name. Without it, a
// runtime-installed app is reachable only on its own port -- the reverse proxy keeps serving the
// landing page over a running household.
func TestConvergeWritesTheRoutingTable(t *testing.T) {
	x := dummyNode(t)
	x.fakeExec.files[mdnsEnvPath] = "FLOCK_NAME=brave-elf\n"
	if _, err := Converge(context.Background(), x, ""); err != nil {
		t.Fatalf("Converge: %v", err)
	}
	raw, ok := x.fakeExec.files[routes.Path]
	if !ok {
		t.Fatalf("converge wrote no routing table; wrote %v", keys(x.fakeExec.files))
	}
	tbl, err := routes.Parse([]byte(raw))
	if err != nil {
		t.Fatalf("the table converge wrote does not parse: %v", err)
	}
	if len(tbl.Apps) != 1 {
		t.Fatalf("table = %+v, want the one installed app", tbl.Apps)
	}
	s := tbl.Apps[0]
	// The address comes from the renderer, which is the only thing that knows how the pod was
	// wired -- host networking here, which is why it is the guest's own loopback.
	if s.Name != "dummy" || s.Address != "127.0.0.1" || s.Health != "http://:8080/healthz" {
		t.Errorf("entry = %+v, want the rendered address and a host-less health endpoint", s)
	}
	if len(s.Hosts) != 3 || s.Hosts[0] != "briard-brave-elf-dummy.local" || s.Hosts[1] != "briard-dummy.local" || s.Hosts[2] != "dummy.brave-elf.briard.casa" {
		t.Errorf("hosts = %v, want the flock-scoped mDNS label first, the bare alias and the casa name beside it", s.Hosts)
	}
	// One file: the reverse proxy's mDNS responder reads these same names out of this same table,
	// so there is no flattened second copy anyone can read while it is stale.
	if _, ok := x.fakeExec.files["/run/briard/routes.hosts"]; ok {
		t.Error("converge wrote a second hosts file; the publisher reads the table itself")
	}
	// And the reverse proxy has a route to it: an ordinary app is fronted by default.
	if r, ok := s.Route(routes.ListenName); !ok || r.To != "http://:8080" {
		t.Errorf("route = %+v %v, want a host-less target on the reverse proxy's shared listener", r, ok)
	}
}

// A node whose flock has no minted name publishes nothing rather than a guess -- the rule
// the reverse proxy already follows for the flock's own name. The app is still installed and still
// routed in the table; it simply has no name yet, and the reverse proxy says exactly that.
func TestConvergeRoutesWithoutANameWhenTheFlockHasNone(t *testing.T) {
	x := dummyNode(t) // no mdns.env at all
	if _, err := Converge(context.Background(), x, ""); err != nil {
		t.Fatalf("Converge: %v", err)
	}
	tbl, err := routes.Parse([]byte(x.fakeExec.files[routes.Path]))
	if err != nil {
		t.Fatal(err)
	}
	if len(tbl.Apps) != 1 || len(tbl.Apps[0].Hosts) != 0 {
		t.Fatalf("table = %+v, want the app present and unnamed", tbl.Apps)
	}
	// Still fronted, though: the flock having no name is not a statement about exposure.
	if _, ok := tbl.Apps[0].Route(routes.ListenName); !ok {
		t.Error("an unnamed app lost its route; only the NAME is missing")
	}
}

// An uninstall must take the route with it. Converge is the whole truth for the table exactly as
// it is for the units: a stale route is a name that resolves to an app the node no longer runs.
func TestConvergeToNothingEmptiesTheRoutingTable(t *testing.T) {
	x := &convergeExec{} // nothing installed
	x.fakeExec.files = map[string]string{
		routes.Path: `{"apps":[{"name":"dummy","hosts":["briard-brave-elf-dummy.local"],"address":"127.0.0.1","routes":[{"listen":"name","to":"http://:8080"}]}]}`,
	}
	if _, err := Converge(context.Background(), x, ""); err != nil {
		t.Fatalf("Converge: %v", err)
	}
	tbl, err := routes.Parse([]byte(x.fakeExec.files[routes.Path]))
	if err != nil {
		t.Fatal(err)
	}
	if len(tbl.Apps) != 0 {
		t.Fatalf("table = %+v, want it emptied with the apps", tbl.Apps)
	}
	// The mDNS responder reads the same table, so an emptied table IS the withdrawal -- there is no
	// second file that could still be listing a name nothing serves.
	if _, ok := x.fakeExec.files["/run/briard/routes.hosts"]; ok {
		t.Error("converge wrote a second hosts file")
	}
}

// The by-name health probe resolves through the same table the reverse proxy routes on, which is
// the whole reason the install gate and the steady-state probe can be trusted to be asking about
// one address. It resolves for an app with no route too: not-fronted is a statement about the
// reverse proxy, never about whether the node may look. An unresolvable app is an error, never
// an unhealthy verdict -- see the verb.
func TestAppHealthURLResolvesThroughTheTable(t *testing.T) {
	x := &convergeExec{}
	x.fakeExec.files = map[string]string{
		routes.Path: `{"apps":[` +
			`{"name":"dummy","address":"127.0.0.1","health":"http://:8080/healthz",` +
			`"routes":[{"listen":"name","to":"http://:8080"}]},` +
			`{"name":"mosquitto","hosts":["briard-brave-elf-mosquitto.local"],` +
			`"address":"127.0.0.1","health":"http://:9883/api/v1/listeners"},` +
			`{"name":"nameless","address":"127.0.0.1"}]}`,
	}
	got, err := appHealthURL(x, "dummy")
	if err != nil || got != "http://127.0.0.1:8080/healthz" {
		t.Fatalf("appHealthURL(dummy) = %q, %v; want the rendered endpoint", got, err)
	}
	// The broker has no route and is probed anyway, at the address the reverse proxy is never given.
	got, err = appHealthURL(x, "mosquitto")
	if err != nil || got != "http://127.0.0.1:9883/api/v1/listeners" {
		t.Fatalf("appHealthURL(mosquitto) = %q, %v; an app with no route must still be probed", got, err)
	}
	if _, err := appHealthURL(x, "nope"); err == nil {
		t.Error("an app absent from the table resolved; the gate must retry, not fail it")
	}
	if _, err := appHealthURL(x, "nameless"); err == nil {
		t.Error("an app with no health endpoint resolved; there is nothing to GET")
	}
}

// A flock rename moves the app names with it, in the table the mDNS responder also reads -- and
// it must not re-derive the table from the volume to do it: a rename can arrive on a Secondary,
// where the volume is not mounted, and re-rendering there would write an empty table over a good
// one and take every route down because a name changed.
func TestRenameRoutesRewritesNamesOnly(t *testing.T) {
	x := &convergeExec{} // apps nil: `ls` fails, exactly like an unmounted volume
	x.fakeExec.files = map[string]string{
		routes.Path: `{"apps":[{"name":"dummy","hosts":["briard-brave-elf-dummy.local"],` +
			`"address":"127.0.0.1","health":"http://:8080/healthz",` +
			`"routes":[{"listen":"name","to":"http://:8080"}]}]}`,
	}
	renameRoutes(x, "picked-hornet")
	tbl, err := routes.Parse([]byte(x.fakeExec.files[routes.Path]))
	if err != nil {
		t.Fatal(err)
	}
	if len(tbl.Apps) != 1 {
		t.Fatalf("table = %+v, want the app kept through the rename", tbl.Apps)
	}
	if got := tbl.Apps[0].Hosts; len(got) != 3 || got[0] != "briard-picked-hornet-dummy.local" || got[1] != "briard-dummy.local" || got[2] != "dummy.picked-hornet.briard.casa" {
		t.Errorf("hosts = %v, want the new flock name in both flock-scoped forms and the alias between", got)
	}
	if tbl.Apps[0].Address != "127.0.0.1" {
		t.Errorf("address = %q, want it untouched: a rename changes names and nothing else", tbl.Apps[0].Address)
	}
	// The route survives untouched too: a rename changes names and nothing else.
	if r, ok := tbl.Apps[0].Route(routes.ListenName); !ok || r.To != "http://:8080" {
		t.Errorf("route = %+v %v, want it untouched by the rename", r, ok)
	}
}

// mosquitto is in the table with a name and an address and no route. The address is real and
// is what the health floor probes, but the reverse proxy must not forward LAN traffic to it: it
// is the broker's management API, bound to the guest's loopback on purpose, and the reverse proxy
// runs inside that guest. Fronting it would undo a deliberate bind through a mechanism that
// never mentions it.
func TestConvergeDoesNotFrontTheBroker(t *testing.T) {
	x := &convergeExec{apps: []string{"dummy.json", "mosquitto.json"}, haveImage: true}
	x.fakeExec.files = map[string]string{
		manifestDir + "/dummy.json":     dummyManifest,
		manifestDir + "/mosquitto.json": mosquittoManifest,
		mdnsEnvPath:                     "FLOCK_NAME=brave-elf\n",
		// The broker is private (its manifest says nothing, and silence means private), so this
		// node needs the pool net.configure hands down or it cannot render one at all.
		podSubnetPath: "10.12.7\n",
	}
	if _, err := Converge(context.Background(), x, ""); err != nil {
		t.Fatalf("Converge: %v", err)
	}
	tbl, err := routes.Parse([]byte(x.fakeExec.files[routes.Path]))
	if err != nil {
		t.Fatal(err)
	}
	mq, ok := tbl.Get("mosquitto")
	if !ok {
		t.Fatalf("the broker is not in the table at all: %+v", tbl.Apps)
	}
	if _, ok := mq.Route(routes.ListenName); ok {
		t.Error("the broker has a route; its management API would be republished on the LAN")
	}
	// It keeps its name and its address: the name resolves to the VIP where MQTT is listening, and
	// the address is what the health floor GETs from inside the guest. No route is one of the
	// three, never all of them.
	if len(mq.Hosts) != 3 || mq.Hosts[0] != "briard-brave-elf-mosquitto.local" || mq.Hosts[1] != "briard-mosquitto.local" || mq.Hosts[2] != "mosquitto.brave-elf.briard.casa" {
		t.Errorf("broker hosts = %v, want it named", mq.Hosts)
	}
	if mq.Address == "" || mq.Health == "" {
		t.Errorf("broker = %+v, want an address to probe even though the reverse proxy may not use it", mq)
	}
	if _, err := appHealthURL(x, "mosquitto"); err != nil {
		t.Errorf("the broker cannot be health-probed (%v); having no route must not decide that", err)
	}
	// And it announces itself, the one app the household's other devices go looking for rather
	// than type a name at; the record must carry MQTT's port, not the management port the reverse
	// proxy is kept away from.
	if len(mq.Announce) != 1 {
		t.Fatalf("the broker announces %+v, want exactly one record", mq.Announce)
	}
	if mq.Announce[0].Type != "_mqtt._tcp" || mq.Announce[0].Port != 1883 {
		t.Errorf("the broker is announced as %+v; a device browsing for a broker would miss it or dial the management API", mq.Announce[0])
	}
	if mq.Announce[0].Name != "briard-brave-elf-mosquitto" {
		t.Errorf("the announcement's label %q is not the name it is pointed at (%v)", mq.Announce[0].Name, mq.Hosts)
	}
	// And an ordinary app is unaffected: the default is the reverse proxy.
	d, _ := tbl.Get("dummy")
	if _, ok := d.Route(routes.ListenName); !ok {
		t.Error("an ordinary app came out with no route")
	}
	if len(d.Announce) != 0 {
		t.Errorf("an ordinary app announced %+v; only the broker does", d.Announce)
	}
}

// privateNode is a node with a pod pool and one private app on the volume.
func privateNode(t *testing.T) *convergeExec {
	t.Helper()
	x := &convergeExec{apps: []string{"mosquitto.json"}, haveImage: true}
	x.fakeExec.files = map[string]string{
		manifestDir + "/mosquitto.json": mosquittoManifest,
		podSubnetPath:                   "10.12.7\n",
	}
	return x
}

// A running app keeps its address whatever is installed or removed around it, which is the whole
// reason allocation is a ledger rather than a function of the name. A pure hash cannot have that
// property: on a collision the loser is probed to the next slot, and uninstalling the winner then
// frees the loser's own hash and moves it, bouncing an app for a reason unrelated to it.
func TestAnAddressSurvivesOtherAppsComingAndGoing(t *testing.T) {
	x := privateNode(t)
	if _, err := Converge(context.Background(), x, ""); err != nil {
		t.Fatalf("Converge: %v", err)
	}
	first := addressOf(t, x, "mosquitto")
	if !strings.HasPrefix(first, "10.12.7.") {
		t.Fatalf("address %q is outside the node's pod pool", first)
	}

	// A second private app arrives, then leaves. The broker must not move for either.
	x.apps = []string{"mosquitto.json", "other.json"}
	x.fakeExec.files[manifestDir+"/other.json"] = strings.Replace(otherManifest, `"network":"host",`, "", 1)
	if _, err := Converge(context.Background(), x, ""); err != nil {
		t.Fatalf("Converge with a second app: %v", err)
	}
	if got := addressOf(t, x, "mosquitto"); got != first {
		t.Errorf("the broker moved to %q when another app was installed (was %q)", got, first)
	}
	second := addressOf(t, x, "other")
	if second == first {
		t.Fatalf("two apps were given the same address %q", first)
	}

	x.apps = []string{"mosquitto.json"}
	delete(x.fakeExec.files, manifestDir+"/other.json")
	if _, err := Converge(context.Background(), x, ""); err != nil {
		t.Fatalf("Converge after the uninstall: %v", err)
	}
	if got := addressOf(t, x, "mosquitto"); got != first {
		t.Errorf("the broker moved to %q when ANOTHER app was uninstalled (was %q)", got, first)
	}
}

// A reboot reallocates, and that is safe rather than merely tolerated: the table lives in /run and
// dies with the guest while nothing is running, so no address change can bounce anything. The
// tmpfs lifetime is the correctness argument.
func TestARebootReallocatesFromNothing(t *testing.T) {
	x := privateNode(t)
	if _, err := Converge(context.Background(), x, ""); err != nil {
		t.Fatalf("Converge: %v", err)
	}
	before := addressOf(t, x, "mosquitto")
	delete(x.fakeExec.files, routes.Path) // /run is gone; the guest rebooted
	if _, err := Converge(context.Background(), x, ""); err != nil {
		t.Fatalf("Converge after the reboot: %v", err)
	}
	if got := addressOf(t, x, "mosquitto"); got == "" || !strings.HasPrefix(got, "10.12.7.") {
		t.Errorf("address after a reboot = %q, want one from the pool", got)
	}
	_ = before // it MAY differ; what matters is that converge succeeds and allocates from the pool
}

// A private app on a node with no pool is an error, never a quiet fallback. Handing it the
// guest's namespace would be host networking under another name -- granting by accident exactly
// the capability the manifest field exists to make deliberate.
func TestAPrivateAppRefusesWithoutAPool(t *testing.T) {
	x := &convergeExec{apps: []string{"mosquitto.json"}, haveImage: true}
	x.fakeExec.files = map[string]string{manifestDir + "/mosquitto.json": mosquittoManifest}
	_, err := Converge(context.Background(), x, "")
	if err == nil {
		t.Fatal("a private app rendered on a node with no pod pool")
	}
	if !strings.Contains(err.Error(), "pod pool") {
		t.Errorf("unhelpful error: %v", err)
	}
}

// addressOf reads one app's address out of the table converge wrote.
func addressOf(t *testing.T, x *convergeExec, name string) string {
	t.Helper()
	tbl, err := routes.Parse([]byte(x.fakeExec.files[routes.Path]))
	if err != nil {
		t.Fatalf("the routing table does not parse: %v", err)
	}
	s, ok := tbl.Get(name)
	if !ok {
		t.Fatalf("%s is not in the table: %+v", name, tbl.Apps)
	}
	return s.Address
}

// The pod network is created once, by the node, before anything joins it -- and a node running
// only host-networked apps creates none at all, so the shipped all-host case carries no pod
// network.
func TestThePodNetworkIsCreatedOnlyWhenSomethingWantsOne(t *testing.T) {
	hostOnly := dummyNode(t)
	hostOnly.fakeExec.files[podSubnetPath] = "10.12.7\n"
	if _, err := Converge(context.Background(), hostOnly, ""); err != nil {
		t.Fatalf("Converge: %v", err)
	}
	if hostOnly.ran("podman", "network", "create", "--subnet", "10.12.7.0/24", "briard") {
		t.Error("a node with only host-networked apps created a pod network")
	}

	x := privateNode(t)
	if _, err := Converge(context.Background(), x, ""); err != nil {
		t.Fatalf("Converge: %v", err)
	}
	if !x.ran("podman", "network", "create", "--subnet", "10.12.7.0/24", "briard") {
		t.Fatalf("the pod network was never created; runs: %v", x.fakeExec.runs)
	}
	// Idempotent: a second converge adopts the network it already made rather than making another.
	before := len(x.fakeExec.runs)
	if _, err := Converge(context.Background(), x, ""); err != nil {
		t.Fatalf("second Converge: %v", err)
	}
	creates := 0
	for _, r := range x.fakeExec.runs[before:] {
		if len(r) > 2 && r[0] == "podman" && r[1] == "network" && r[2] == "create" {
			creates++
		}
	}
	if creates != 0 {
		t.Errorf("a re-converge created the network again (%d times)", creates)
	}
}

// A network on the wrong subnet fails the converge rather than being adopted: the addresses this
// node allocates come from the pool it was handed, so a network carrying another range would place
// every pod outside its own address -- reachable by nothing, with the routing table and the health
// probe both pointing where the app is not.
func TestAPodNetworkOnTheWrongSubnetIsRefused(t *testing.T) {
	x := privateNode(t)
	x.podNetwork = "10.12.42.0/24" // drawn before, or by something else
	_, err := Converge(context.Background(), x, "")
	if err == nil {
		t.Fatal("converge adopted a pod network on a different subnet")
	}
	if !strings.Contains(err.Error(), "10.12.42.0/24") || !strings.Contains(err.Error(), "10.12.7.0/24") {
		t.Errorf("the error does not name both ranges: %v", err)
	}
}

// TestConvergeStopsWhatItNoLongerRenders: pods outlive their containers, so that a
// crashed container is restarted -- which means an app that is forgotten (a first install that
// failed) or uninstalled leaves its pod running unless converge stops it. A stale pod holds its
// address and ports, and a reinstall would join it. Containers before their pod; what is still
// rendered is left alone.
func TestConvergeStopsWhatItNoLongerRenders(t *testing.T) {
	x := dummyNode(t)
	x.fakeExec.files[unitsFile] = "briard-gone-pod.service\nbriard-gone-app.service\nbriard-dummy-pod.service\nbriard-dummy-app.service\n"
	if _, err := Converge(context.Background(), x, ""); err != nil {
		t.Fatalf("Converge: %v", err)
	}
	var stopped []string
	for _, r := range x.fakeExec.runs {
		if len(r) == 3 && r[0] == "systemctl" && r[1] == "stop" {
			stopped = append(stopped, r[2])
		}
	}
	want := []string{"briard-gone-app.service", "briard-gone-pod.service"}
	// The dummy may be bounced after, as a changed app always is; what is under test is that
	// the unrendered app goes, first, containers before its pod.
	if len(stopped) < 2 || fmt.Sprint(stopped[:2]) != fmt.Sprint(want) {
		t.Fatalf("stopped %v, want %v -- the forgotten app's container, then its pod, before anything else", stopped, want)
	}
}

// A dummy whose second container is started by the first connection to its port.
const onConnectManifest = `{"name":"dummy","version":"1","network":"host","containers":[{"name":"app",` +
	`"image":"localhost/briard-dummy@sha256:1111111111111111111111111111111111111111111111111111111111111111",` +
	`"mounts":[{"tier":"data","dir":"app","path":"/data"}],"primary":true,"port":8080,"healthPath":"/healthz"},` +
	`{"name":"door","image":"localhost/briard-door@sha256:2222222222222222222222222222222222222222222222222222222222222222",` +
	`"start":"on-connect","port":5599}]}`

// TestConvergeStartsASocketInItsContainersPlace: converge writes a container's socket and proxy
// where systemd reads them, starts the socket and never the container, and stops the socket
// first, which takes the container with it. When the app no longer has them, it removes what its
// own record names there, and nothing else: that directory holds the guest's own units too.
func TestConvergeStartsASocketInItsContainersPlace(t *testing.T) {
	x := dummyNode(t)
	x.fakeExec.files[manifestDir+"/dummy.json"] = onConnectManifest
	if _, err := Converge(context.Background(), x, ""); err != nil {
		t.Fatalf("Converge: %v", err)
	}
	system := []string{"briard-dummy-door.proxy.service", "briard-dummy-door.proxy.socket"}
	for _, f := range system {
		if _, ok := x.fakeExec.files[quadlet.SystemDir+"/"+f]; !ok {
			t.Fatalf("converge did not write %s; wrote %v", f, keys(x.fakeExec.files))
		}
	}
	if got, want := x.fakeExec.files[systemFilesFile], strings.Join(system, "\n")+"\n"; got != want {
		t.Fatalf("the record says %q, want %q", got, want)
	}
	if !x.ran("systemctl", "start", "briard-dummy-door.proxy.socket") {
		t.Fatalf("converge did not start the socket; ran %v", x.fakeExec.runs)
	}
	for _, u := range []string{"briard-dummy-door.service", "briard-dummy-door.proxy.service"} {
		if x.ran("systemctl", "start", u) {
			t.Fatalf("converge started %s, which the first connection starts", u)
		}
	}

	before := len(x.fakeExec.runs)
	if err := ConvergeStop(context.Background(), x); err != nil {
		t.Fatalf("ConvergeStop: %v", err)
	}
	var stopped []string
	for _, r := range x.fakeExec.runs[before:] {
		if len(r) == 3 && r[0] == "systemctl" && r[1] == "stop" {
			stopped = append(stopped, r[2])
		}
	}
	if want := []string{"briard-dummy-door.proxy.socket", "briard-dummy-app.service", "briard-dummy-pod.service"}; !slices.Equal(stopped, want) {
		t.Fatalf("stopped %v, want %v", stopped, want)
	}

	x.fakeExec.files[manifestDir+"/dummy.json"] = dummyManifest
	x.fakeExec.files[quadlet.SystemDir+"/briard-apps.service"] = "the chain's"
	if _, err := Converge(context.Background(), x, ""); err != nil {
		t.Fatalf("Converge: %v", err)
	}
	for _, f := range system {
		if !x.ran("rm", "-f", quadlet.SystemDir+"/"+f) {
			t.Fatalf("converge left %s behind; ran %v", f, x.fakeExec.runs)
		}
	}
	for _, r := range x.fakeExec.runs {
		if r[0] == "rm" && strings.HasPrefix(r[len(r)-1], quadlet.SystemDir+"/briard-apps") {
			t.Fatalf("converge removed a unit of the guest's own: %v", r)
		}
	}
	if got := x.fakeExec.files[systemFilesFile]; got != "\n" {
		t.Fatalf("the record still says %q", got)
	}
}
