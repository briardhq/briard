package install

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"

	"briard.io/agent/selfupdate"
)

// unixModes is false on Windows, which keeps no exec bit or Unix mode to assert.
const unixModes = runtime.GOOS != "windows"

func man(chain, platform, version string) Manifest {
	return Manifest{Chain: chain, Platform: platform, Version: version, Artifacts: []Entry{{Name: "briard-agent"}}}
}

// The comparison rules of the update verb, one row each, including the ones that must refuse.
func TestDecide(t *testing.T) {
	host := func(v string) *Manifest { m := man(ChainBriard, PlatformHost, v); return &m }
	hostFloor := func(v, floor string) *Manifest {
		m := man(ChainBriard, PlatformHost, v)
		m.MinUpgradeFrom = floor
		return &m
	}
	old, cur, next := "v3.20260901.aaaaaaa", "v3.20260905.bbbbbbb", "v3.20260910.ccccccc"
	sameDay := "v3.20260905.ddddddd"
	stable := host(cur)
	for _, tc := range []struct {
		name    string
		target  string
		want    Manifest
		have    *Manifest
		stable  *Manifest
		install bool
		err     error
	}{
		{"stable newer date installs", TargetStable, *host(next), host(cur), nil, true, nil},
		{"stable same date is a no-op (no same-date rule)", TargetStable, *host(sameDay), host(cur), nil, false, nil},
		{"stable older date is a no-op (pins survive the timer)", TargetStable, *host(old), host(cur), nil, false, nil},
		{"stable with no installed manifest installs", TargetStable, *host(cur), nil, nil, true, nil},
		{"latest equal id is a no-op", TargetLatest, *host(cur), host(cur), nil, false, nil},
		{"latest different id installs, hash included", TargetLatest, *host(sameDay), host(cur), nil, true, nil},
		// dev is a pointer like latest, not an exact id: it is never floored against stable and
		// never compared with its own name -- both of which an exact id gets.
		{"dev different id installs, no floor, no stable needed", TargetDev, *host(old), host(cur), nil, true, nil},
		{"dev equal id is a no-op", TargetDev, *host(cur), host(cur), nil, false, nil},
		{"exact newer than stable installs", next, *host(next), host(cur), stable, true, nil},
		{"exact equal to installed is a no-op", cur, *host(cur), host(cur), stable, false, nil},
		{"exact older than installed but at stable's date installs (downgrade to the floor)", sameDay, *host(sameDay), host(next), stable, true, nil},
		{"exact below stable is refused", old, *host(old), host(cur), stable, false, ErrBelowFloor},
		{"exact with no stable to floor against is refused", next, *host(next), host(cur), nil, false, ErrBelowFloor},
		{"exact whose manifest names another version is refused", next, *host(cur), host(old), stable, false, ErrManifest},
		{"a crossed chain is refused, not compared", TargetStable, *host(next), func() *Manifest { m := man(ChainVM, PlatformVM, "vm.20260901.x"); return &m }(), nil, false, ErrWrongChain},
		{"a non-numeric date field is refused", TargetStable, *host("v3.dirty"), host(cur), nil, false, ErrManifest},
		// The upgrade floor is a fact about (installed, offered), not the target word, so all three
		// targets are floored: the release cannot complete the upgrade whichever word asked for it.
		// A fresh install has no past to be too old for.
		{"the floor refuses an older installed release on stable", TargetStable, *hostFloor(next, cur), host(old), nil, false, ErrTooOldToUpgrade},
		{"the floor refuses on latest too -- no target crosses it", TargetLatest, *hostFloor(next, cur), host(old), nil, false, ErrTooOldToUpgrade},
		{"the floor refuses an exact pin too", next, *hostFloor(next, cur), host(old), stable, false, ErrTooOldToUpgrade},
		{"at the floor's own date is allowed (dates, not ids -- the accepted blind spot)", TargetStable, *hostFloor(next, cur), host(sameDay), nil, true, nil},
		{"above the floor is allowed", TargetStable, *hostFloor(next, old), host(cur), nil, true, nil},
		{"a fresh install is never floored", TargetStable, *hostFloor(next, cur), nil, nil, true, nil},
		{"no floor declared is the normal state", TargetStable, *host(next), host(old), nil, true, nil},
		{"a floor with no date field is a malformed manifest, not a refusal", TargetStable, *hostFloor(next, "v3.dirty"), host(old), nil, false, ErrManifest},
		// The two forms of the date field: a commit's YYMMDDHH sits above every older YYYYMMDD, so
		// an agent on the old form takes the first new id as newer, a second release the same day
		// orders after the first, and a floor or stable on the old form never blocks the new one.
		{"a YYMMDDHH stable installs over a YYYYMMDD of the same day", TargetStable, *host("v3.26090514.eeeeeee"), host("v3.20260905.bbbbbbb"), nil, true, nil},
		{"a later hour of the same day installs", TargetStable, *host("v3.26090515.fffffff"), host("v3.26090514.eeeeeee"), nil, true, nil},
		{"the same hour is a no-op, as the same date was", TargetStable, *host("v3.26090514.fffffff"), host("v3.26090514.eeeeeee"), nil, false, nil},
		{"a YYYYMMDD stable is behind a YYMMDDHH install", TargetStable, *host("v3.20991231.bbbbbbb"), host("v3.26090514.eeeeeee"), nil, false, nil},
		{"a YYYYMMDD floor passes a YYMMDDHH install", TargetStable, *hostFloor("v3.26090515.fffffff", cur), host("v3.26090514.eeeeeee"), nil, true, nil},
		{"a YYMMDDHH floor refuses a YYYYMMDD install", TargetStable, *hostFloor("v3.26090515.fffffff", "v3.26090514.eeeeeee"), host("v3.20260905.bbbbbbb"), nil, false, ErrTooOldToUpgrade},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, err := Decide(tc.target, tc.want, tc.have, tc.stable)
			if tc.err != nil {
				if !errors.Is(err, tc.err) {
					t.Fatalf("err = %v, want %v", err, tc.err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if d.Install != tc.install {
				t.Errorf("install = %v (%s), want %v", d.Install, d.Reason, tc.install)
			}
			if d.Reason == "" {
				t.Error("a decision must say why")
			}
		})
	}
}

// fakeAgent stands in for the agent's OS service the updater stops and starts and for the qemu
// smoke test: it records every call, and fails where a test tells it to.
type fakeAgent struct {
	stops    []time.Duration // the patience of each stop, in order
	starts   int
	startErr []error // the result of each start, in order; nil past the end
	stopErr  error
	smoked   []string
	smokeErr error
	// selfTests is each self-test's candidate and keyring, in order; selfTestErr fails them.
	selfTests   [][2]string
	selfTestErr error
	onStop      func(n int) // called after the n-th stop (1-based), to change what the stop left behind
}

func (f *fakeAgent) wire(u *Update) {
	u.Stop = func(_ context.Context, p time.Duration) error {
		f.stops = append(f.stops, p)
		if f.onStop != nil {
			f.onStop(len(f.stops))
		}
		return f.stopErr
	}
	u.Start = func(context.Context) error {
		i := f.starts
		f.starts++
		if i < len(f.startErr) {
			return f.startErr[i]
		}
		return nil
	}
	u.Smoke = func(_ context.Context, tree string) error { f.smoked = append(f.smoked, tree); return f.smokeErr }
	// The self-test is VerifyAgent against the keyring file it is handed, which is what the
	// candidate's --verify-agent runs: so a dir laid out wrongly, or a keyring without the
	// release's signer, fails here as it would there.
	u.SelfTest = func(_ context.Context, path, dir, keyring string) error {
		f.selfTests = append(f.selfTests, [2]string{path, keyring})
		if f.selfTestErr != nil {
			return f.selfTestErr
		}
		if filepath.Join(dir, artifactAgent) != path {
			return fmt.Errorf("the candidate %s is not the agent in %s", path, dir)
		}
		b, err := os.ReadFile(keyring)
		if err != nil {
			return err
		}
		kr, err := selfupdate.NewKeyring(b)
		if err != nil {
			return err
		}
		return VerifyAgent(kr, dir)
	}
}

// updateFixture is a channel plus a layout to stage into: a fresh Base (same fs as the
// candidate) and RunDir, with the installed manifest optionally seeded and a committed agent
// in place, as an install leaves it.
func updateFixture(t *testing.T, c *channel, installed []byte) (*Update, selfupdate.Layout, *fakeAgent) {
	t.Helper()
	base := t.TempDir()
	l := selfupdate.New(base, filepath.Join(t.TempDir(), "run"))
	if installed != nil {
		if err := os.WriteFile(l.ManifestPath(), installed, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(l.AgentPath(), []byte("the committed agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	ring := filepath.Join(t.TempDir(), "keyring.pem")
	if err := os.WriteFile(ring, pubPEM(t, c.priv.Public().(ed25519.PublicKey)), 0o644); err != nil {
		t.Fatal(err)
	}
	u, f := &Update{Fetcher: c.fetcher(), Layout: l, Keyring: ring}, &fakeAgent{}
	f.wire(u)
	return u, l, f
}

// assertNothingStaged: a refused run staged nothing, swapped nothing and left the committed
// agent where it was.
func assertNothingStaged(t *testing.T, l selfupdate.Layout) {
	t.Helper()
	if l.NextStaged() || l.Interrupted() {
		t.Error("a refused update staged or swapped something — refuse-and-stay violated")
	}
	if b, _ := os.ReadFile(l.AgentPath()); string(b) != "the committed agent" {
		t.Errorf("a refused update replaced the committed agent with %q", b)
	}
	if _, err := os.Stat(l.NextManifestPath()); !os.IsNotExist(err) {
		t.Error("a refused update left a candidate manifest")
	}
	ents, _ := os.ReadDir(l.Base)
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), ".update-") {
			t.Errorf("orphan temp dir %s", e.Name())
		}
	}
}

// committed reports whether the run left the candidate agent committed: in place under its name,
// nothing staged or displaced beside it.
func committed(t *testing.T, l selfupdate.Layout) bool {
	t.Helper()
	b, _ := os.ReadFile(l.AgentPath())
	ents, _ := os.ReadDir(l.Base)
	for _, e := range ents {
		if strings.HasSuffix(e.Name(), ".next") || strings.HasSuffix(e.Name(), ".prev") {
			t.Errorf("%s survived the run", e.Name())
		}
	}
	return string(b) == "the briard-agent static binary"
}

// The happy path: a node with no installed manifest asks for `latest`; the agent artifact is
// fetched from the versioned directory, verified and staged beside its manifest; the agent is
// stopped with the full patience, the candidate swapped in and started, and the swap committed.
func TestUpdateSwapsStartsAndCommits(t *testing.T) {
	c := goodChannel(t)
	u, l, f := updateFixture(t, c, nil)
	line, err := u.Run(context.Background(), TargetLatest)
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	if line != "updated to "+testVersion+" (agent)" {
		t.Errorf("result line = %q", line)
	}
	if !committed(t, l) {
		t.Fatal("the candidate is not the committed agent")
	}
	if fi, _ := os.Stat(l.AgentPath()); unixModes && fi.Mode().Perm() != 0o755 {
		t.Errorf("agent mode = %o, want 0755", fi.Mode().Perm())
	}
	if m, err := os.ReadFile(l.ManifestPath()); err != nil || !bytes.Equal(m, c.bodies[pointerPath(ManifestName)]) {
		t.Errorf("the committed manifest is not the verified bytes (%v)", err)
	}
	if len(f.stops) != 1 || f.stops[0] != StopPatience || f.starts != 1 {
		t.Errorf("stops %v, starts %d; want one patient stop and one start", f.stops, f.starts)
	}
	if len(f.smoked) != 0 {
		t.Error("smoke-tested a qemu the release did not ship")
	}
	// Artifacts the verb does not know (a guest image here, a plain tarball) are left alone.
	for _, n := range []string{"nixos.qcow2", "qemu-bundle.tar"} {
		if _, err := os.Stat(filepath.Join(l.Base, n)); !os.IsNotExist(err) {
			t.Errorf("%s was fetched by the agent-only verb", n)
		}
	}
	assertNoOrphans(t, l)
}

// The run's last step is the image, asked of the agent once that agent is current: after an
// update (the new agent already started), and after a run with nothing to install, both with the
// run's own target word. Its line joins the run's, and its failure is the run's, with the agent's
// part of the line kept so the verdict says what did happen.
func TestUpdateTakesTheImageOnceTheAgentIsCurrent(t *testing.T) {
	c := goodChannel(t)
	u, _, f := updateFixture(t, c, nil)
	var asked []string
	startsAtAsk := -1
	u.Guest = func(_ context.Context, target string) (string, error) {
		asked, startsAtAsk = append(asked, target), f.starts
		return "now running vm.x", nil
	}
	line, err := u.Run(context.Background(), TargetLatest)
	if err != nil || line != "updated to "+testVersion+" (agent); vm: now running vm.x" {
		t.Fatalf("update = %q, %v", line, err)
	}
	if startsAtAsk != 1 {
		t.Errorf("the image was asked for with the agent started %d times, want after its start", startsAtAsk)
	}
	line, err = u.Run(context.Background(), TargetLatest)
	if err != nil || !strings.Contains(line, "already at "+testVersion) || !strings.HasSuffix(line, "; vm: now running vm.x") {
		t.Fatalf("second run = %q, %v", line, err)
	}
	if len(asked) != 2 || asked[0] != TargetLatest || asked[1] != TargetLatest {
		t.Errorf("asked %v, want latest twice", asked)
	}

	u.Guest = func(context.Context, string) (string, error) { return "", errors.New("vm.x did not start; reverted") }
	_, err = u.Run(context.Background(), TargetLatest)
	if err == nil || !strings.Contains(err.Error(), "already at "+testVersion) || !strings.Contains(err.Error(), "; vm: vm.x did not start") {
		t.Errorf("a failed image = %v, want the run failing with both parts", err)
	}
}

// What the step asks for: a pointer is its own pair on the vm chain, an exact release id names
// its pair in its manifest, and a release that names none, or a run with no Guest, asks nothing.
func TestTheImageStepAsksForTheReleasesPair(t *testing.T) {
	var asked string
	u := &Update{Guest: func(_ context.Context, target string) (string, error) { asked = target; return "ok", nil }}
	for _, tc := range []struct{ target, vm, want string }{
		{TargetStable, "vm.26111720.97790f1", TargetStable},
		{TargetDev, "", TargetDev},
		{"v5.26111809.b3cba06", "vm.26111809.79a6a1b", "vm.26111809.79a6a1b"},
		{"v5.26111809.b3cba06", "", ""},
	} {
		asked = ""
		line, err := u.thenGuest(context.Background(), tc.target, Manifest{VM: tc.vm}, "agent")
		if err != nil || asked != tc.want || (tc.want == "" && line != "agent") {
			t.Errorf("%s (vm %q): asked %q, line %q, err %v; want %q", tc.target, tc.vm, asked, line, err, tc.want)
		}
	}
	u.Guest = nil
	if line, _ := u.thenGuest(context.Background(), TargetStable, Manifest{}, "agent"); line != "agent" {
		t.Errorf("no Guest: line %q", line)
	}
}

// A candidate that does not start is reverted whole: the committed release goes back, the old
// agent is started, and the reason waits for it to escalate.
func TestUpdateRevertsACandidateThatDoesNotStart(t *testing.T) {
	c := bundleChannel(t, "new qemu")
	u, l, f := updateFixture(t, c, nil)
	os.MkdirAll(l.QEMUTree("v3.20260101.0000000"), 0o755)
	os.Symlink("qemu-v3.20260101.0000000", l.QEMUPath())
	os.WriteFile(l.ManifestPath(), []byte("the committed manifest"), 0o644)
	f.startErr = []error{errors.New("start briard-agent.service: exit status 1: panic: boom")}
	_, err := u.Run(context.Background(), TargetLatest)
	if err == nil || !strings.Contains(err.Error(), "did not start on this host and was reverted") || !strings.Contains(err.Error(), "panic: boom") {
		t.Fatalf("err = %v", err)
	}
	if b, _ := os.ReadFile(l.AgentPath()); string(b) != "the committed agent" {
		t.Errorf("agent after the revert = %q", b)
	}
	if b, _ := os.ReadFile(l.ManifestPath()); string(b) != "the committed manifest" {
		t.Errorf("manifest after the revert = %q", b)
	}
	if tree, _ := l.CommittedQEMUTree(); tree != l.QEMUTree("v3.20260101.0000000") {
		t.Errorf("qemu after the revert -> %s", tree)
	}
	if l.Interrupted() || l.NextStaged() {
		t.Error("the revert left a .prev or a .next")
	}
	if rel, reason, ok := l.TakeFailure(); !ok || rel != testVersion || !strings.Contains(reason, "panic: boom") {
		t.Errorf("failure left for the agent = %q, %q, %v", rel, reason, ok)
	}
	if len(f.stops) != 2 || f.stops[0] != StopPatience || f.stops[1] != 0 || f.starts != 2 {
		t.Errorf("stops %v, starts %d; want the patient stop, the candidate's stop, two starts", f.stops, f.starts)
	}
}

// A staged qemu that does not run here refuses the release before anything stops: nothing is
// swapped, the staged set is gone, and the agent was never touched.
func TestUpdateRefusesAQEMUThatFailsItsSmokeTest(t *testing.T) {
	c := bundleChannel(t, "bad qemu")
	u, l, f := updateFixture(t, c, nil)
	f.smokeErr = errors.New("qemu smoke test: -version: exit status 1")
	_, err := u.Run(context.Background(), TargetLatest)
	if err == nil || !strings.Contains(err.Error(), "refused on this host: qemu smoke test") {
		t.Fatalf("err = %v", err)
	}
	if len(f.smoked) != 1 || f.smoked[0] != l.QEMUTree(testVersion) {
		t.Errorf("smoke-tested %v, want the staged tree", f.smoked)
	}
	assertNothingStaged(t, l)
	assertBundleNotStaged(t, l)
	if len(f.stops) != 0 || f.starts != 0 {
		t.Errorf("a refused release stopped (%v) or started (%d) the agent", f.stops, f.starts)
	}
}

// keyringChannel serves a release signed by priv that carries keyring as its keyring.pem.
func keyringChannel(t *testing.T, priv ed25519.PrivateKey, keyring []byte) *channel {
	t.Helper()
	agent := []byte("the briard-agent static binary")
	return newChannelSignedBy(t, priv, []Entry{
		{Name: artifactAgent, SHA256: sha(agent), Size: int64(len(agent)), Mode: 0o755},
		{Name: artifactKeyring, SHA256: sha(keyring), Size: int64(len(keyring))},
	}, map[string][]byte{artifactAgent: agent, artifactKeyring: keyring})
}

// signer is a fresh release key.
func signer(t *testing.T) ed25519.PrivateKey {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return priv
}

// twoKeys is a keyring of two public keys, the shape a rotation ships: the key that signs the
// release carrying it and the one that signs the next.
func twoKeys(t *testing.T, priv ed25519.PrivateKey) []byte {
	t.Helper()
	return append(pubPEM(t, priv.Public().(ed25519.PublicKey)), pubPEM(t, signer(t).Public().(ed25519.PublicKey))...)
}

// A rotation reaches a node by the update alone: the release's keyring replaces the node's before
// the agent that reads it starts, and the file it replaced is the one the run was told about.
func TestUpdateLaysTheReleasesKeyring(t *testing.T) {
	priv := signer(t)
	want := twoKeys(t, priv)
	u, _, f := updateFixture(t, keyringChannel(t, priv, want), nil)
	u.Keyring = filepath.Join(t.TempDir(), "keyring.pem")
	if err := os.WriteFile(u.Keyring, []byte("the installer's"), 0o644); err != nil {
		t.Fatal(err)
	}
	start := u.Start
	u.Start = func(ctx context.Context) error {
		if got, _ := os.ReadFile(u.Keyring); !bytes.Equal(got, want) {
			t.Error("the agent started on the old keyring")
		}
		return start(ctx)
	}
	if _, err := u.Run(context.Background(), TargetLatest); err != nil {
		t.Fatalf("update: %v", err)
	}
	if f.starts != 1 {
		t.Fatalf("starts = %d", f.starts)
	}
	if fi, _ := os.Stat(u.Keyring); unixModes && fi.Mode().Perm() != 0o644 {
		t.Errorf("keyring mode = %o, want 0644", fi.Mode().Perm())
	}
}

// A revert concerns the release's code: the keys were vouched for by one the node trusts, and the
// release that comes next is signed by whichever of them the channel has moved to.
func TestUpdateKeepsTheKeyringThroughARevert(t *testing.T) {
	priv := signer(t)
	want := twoKeys(t, priv)
	u, l, f := updateFixture(t, keyringChannel(t, priv, want), nil)
	u.Keyring = filepath.Join(t.TempDir(), "keyring.pem")
	f.startErr = []error{errors.New("no READY")}
	if _, err := u.Run(context.Background(), TargetLatest); err == nil {
		t.Fatal("a candidate that did not start reported success")
	}
	if committed(t, l) {
		t.Fatal("the failed candidate stayed committed")
	}
	if got, _ := os.ReadFile(u.Keyring); !bytes.Equal(got, want) {
		t.Error("the revert took the keyring back")
	}
}

// The refusals keep the node's keyring: a release refused on this host moved nothing, and a keyring
// with no key in it would refuse every release after it, the one that fixes it included.
func TestUpdateRefusalsLeaveTheKeyring(t *testing.T) {
	const installed = "the installer's"
	for _, tc := range []struct {
		name    string
		keyring []byte
	}{
		{"a keyring with no key in it", []byte("no PEM here\n")},
		{"a keyring of something else", []byte("-----BEGIN NOT A KEY-----\nAAAA\n-----END NOT A KEY-----\n")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u, l, f := updateFixture(t, keyringChannel(t, signer(t), tc.keyring), nil)
			u.Keyring = filepath.Join(t.TempDir(), "keyring.pem")
			if err := os.WriteFile(u.Keyring, []byte(installed), 0o644); err != nil {
				t.Fatal(err)
			}
			if _, err := u.Run(context.Background(), TargetLatest); !errors.Is(err, ErrManifest) {
				t.Fatalf("err = %v, want %v", err, ErrManifest)
			}
			if got, _ := os.ReadFile(u.Keyring); string(got) != installed {
				t.Errorf("the keyring became %q", got)
			}
			assertNothingStaged(t, l)
			if len(f.stops) != 0 {
				t.Error("a refused keyring stopped the agent")
			}
		})
	}
}

// A run that died between its swap and its verdict is reverted by the next run, before that run
// decides anything: here the reverted release is the target, so the run then has nothing to do.
func TestUpdateRevertsAnInterruptedRun(t *testing.T) {
	c := goodChannel(t)
	u, l, f := updateFixture(t, c, []byte("the candidate's manifest"))
	os.Rename(l.AgentPath(), l.PrevPath())
	os.WriteFile(l.AgentPath(), []byte("a candidate never committed"), 0o755)
	os.WriteFile(l.ManifestPath()+".prev", c.bodies[pointerPath(ManifestName)], 0o644)
	line, err := u.Run(context.Background(), TargetLatest)
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	if !strings.Contains(line, "already at "+testVersion) {
		t.Errorf("result line = %q (the revert did not restore the committed manifest)", line)
	}
	if b, _ := os.ReadFile(l.AgentPath()); string(b) != "the committed agent" {
		t.Errorf("agent after the reconcile = %q", b)
	}
	if l.Interrupted() {
		t.Error("still Interrupted after the reconcile")
	}
	if len(f.stops) != 1 || f.stops[0] != StopPatience || f.starts != 1 {
		t.Errorf("stops %v, starts %d; want one patient stop and one start", f.stops, f.starts)
	}
}

// A stop that fails swaps nothing: the staged set goes and the agent is started again, in case
// the stop got as far as stopping it.
func TestUpdateSwapsNothingWhenTheStopFails(t *testing.T) {
	c := goodChannel(t)
	u, l, f := updateFixture(t, c, nil)
	f.stopErr = errors.New("ask briard-agent.service to stop: exit status 1")
	if _, err := u.Run(context.Background(), TargetLatest); err == nil {
		t.Fatal("a failed stop was not an error")
	}
	assertNothingStaged(t, l)
	if f.starts != 1 {
		t.Errorf("starts = %d, want the agent started again", f.starts)
	}
}

func assertNoOrphans(t *testing.T, l selfupdate.Layout) {
	t.Helper()
	ents, _ := os.ReadDir(l.Base)
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), ".update-") || strings.HasSuffix(e.Name(), ".tmp") {
			t.Errorf("orphan %s left in the base dir", e.Name())
		}
	}
}

// An installed manifest equal to the target is a no-op: nothing staged, nothing stopped, and the
// line says so — `briard update` on an up-to-date node must not bounce the agent.
func TestUpdateIsANoOpAtTheTarget(t *testing.T) {
	c := goodChannel(t)
	u, l, _ := updateFixture(t, c, c.bodies[pointerPath(ManifestName)])
	line, err := u.Run(context.Background(), TargetLatest)
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	if !strings.Contains(line, "already at "+testVersion) {
		t.Errorf("result line = %q", line)
	}
	assertNothingStaged(t, l)
}

// The stable path orders on the date: an installed release newer than stable (a pin) is left
// alone, an older one is moved forward.
func TestUpdateStableOrdersOnTheDate(t *testing.T) {
	c := goodChannel(t)
	// Serve the same signed manifest under `stable`.
	for _, n := range []string{ManifestName, ManifestName + sigSuffix} {
		c.bodies[ChainBriard+"/"+TargetStable+"/"+PlatformHost+"/"+n] = c.bodies[pointerPath(n)]
	}
	pinned, _ := json.Marshal(man(ChainBriard, PlatformHost, "v3.20260930.fffffff"))
	u, l, _ := updateFixture(t, c, pinned)
	line, err := u.Run(context.Background(), TargetStable)
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	if !strings.Contains(line, "nothing to do") {
		t.Errorf("a node ahead of stable was moved: %q", line)
	}
	assertNothingStaged(t, l)

	older, _ := json.Marshal(man(ChainBriard, PlatformHost, "v3.20260101.0000000"))
	u2, l2, _ := updateFixture(t, c, older)
	if _, err := u2.Run(context.Background(), TargetStable); err != nil {
		t.Fatalf("update: %v", err)
	}
	if !committed(t, l2) {
		t.Error("a node behind stable was not moved forward")
	}
}

// An exact pin below stable is refused loudly, with nothing staged — the floor.
func TestUpdateRefusesAPinBelowStable(t *testing.T) {
	c := goodChannel(t)
	// stable = the fixture's release; publish an older exact version beside it.
	for _, n := range []string{ManifestName, ManifestName + sigSuffix} {
		c.bodies[ChainBriard+"/"+TargetStable+"/"+PlatformHost+"/"+n] = c.bodies[pointerPath(n)]
	}
	oldV := "v3.20250101.0ld0ld0"
	agent := []byte("an old agent")
	mb, _ := json.Marshal(Manifest{Chain: ChainBriard, Platform: PlatformHost, Version: oldV,
		Artifacts: []Entry{{Name: artifactAgent, SHA256: sha(agent), Size: int64(len(agent)), Mode: 0o755}}})
	c.bodies[ChainBriard+"/"+oldV+"/"+PlatformHost+"/"+ManifestName] = mb
	c.bodies[ChainBriard+"/"+oldV+"/"+PlatformHost+"/"+ManifestName+sigSuffix] = ed25519.Sign(c.priv, mb)
	c.bodies[ChainBriard+"/"+oldV+"/"+PlatformHost+"/"+artifactAgent] = agent
	u, l, _ := updateFixture(t, c, c.bodies[pointerPath(ManifestName)])
	_, err := u.Run(context.Background(), oldV)
	if !errors.Is(err, ErrBelowFloor) {
		t.Fatalf("err = %v, want ErrBelowFloor", err)
	}
	assertNothingStaged(t, l)

	// The failable control: with stable moved to the old version, the same pin is accepted.
	c.bodies[ChainBriard+"/"+TargetStable+"/"+PlatformHost+"/"+ManifestName] = mb
	c.bodies[ChainBriard+"/"+TargetStable+"/"+PlatformHost+"/"+ManifestName+sigSuffix] = ed25519.Sign(c.priv, mb)
	if _, err := u.Run(context.Background(), oldV); err != nil {
		t.Fatalf("a pin at the moved floor was refused: %v", err)
	}
	if b, _ := os.ReadFile(l.AgentPath()); string(b) != "an old agent" || l.Interrupted() {
		t.Error("downgrade to the floor did not commit")
	}
}

// A tampered agent artifact is refused after the manifest verified: nothing staged, nothing
// swapped.
func TestUpdateRefusesATamperedAgent(t *testing.T) {
	c := goodChannel(t)
	c.bodies[releasePath(artifactAgent)] = []byte("not the signed bytes")
	u, l, _ := updateFixture(t, c, nil)
	_, err := u.Run(context.Background(), TargetLatest)
	if !errors.Is(err, ErrArtifactMismatch) {
		t.Fatalf("err = %v, want ErrArtifactMismatch", err)
	}
	assertNothingStaged(t, l)
}

// An id the channel does not carry fails the run loudly (a 404 is not a no-op).
func TestUpdateRefusesAnUnknownPin(t *testing.T) {
	c := goodChannel(t)
	u, l, _ := updateFixture(t, c, nil)
	if _, err := u.Run(context.Background(), "v3.99010100.nothere"); err == nil {
		t.Fatal("an unknown pin was accepted")
	}
	assertNothingStaged(t, l)
}

// bundleChannel is a release of the briard bundle without its guest bundle: an agent, a net-wrap,
// tether, and a real (tiny) qemu-bundle.tar.zst whose tree holds bin/qemu-system-x86_64 and PROVENANCE.
func bundleChannel(t *testing.T, provenance string) *channel {
	t.Helper()
	agent := []byte("the briard-agent static binary")
	wrap := []byte("#!/bin/sh\nexec \"$@\"\n")
	tether := []byte("the tether static binary")
	ndis := []byte("the ndis program")
	qemu := tarZst(t, map[string]string{"bin/qemu-system-x86_64": "#!/bin/sh\necho QEMU\n", "PROVENANCE": provenance})
	arts := []Entry{
		{Name: artifactAgent, SHA256: sha(agent), Size: int64(len(agent)), Mode: 0o755},
		{Name: artifactNetWrap, SHA256: sha(wrap), Size: int64(len(wrap)), Mode: 0o755},
		{Name: artifactTether, SHA256: sha(tether), Size: int64(len(tether)), Mode: 0o755},
		{Name: artifactNdis, SHA256: sha(ndis), Size: int64(len(ndis))},
		{Name: artifactQEMU, SHA256: sha(qemu), Size: int64(len(qemu))},
	}
	return newChannel(t, arts, map[string][]byte{artifactAgent: agent, artifactNdis: ndis, artifactNetWrap: wrap, artifactTether: tether, artifactQEMU: qemu})
}

// tarZst builds a `tar -C bundle .`-shaped archive (./bin/..., the way publish-release.sh lays
// it) and compresses it the way the channel ships it.
func tarZst(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var tb bytes.Buffer
	tw := tar.NewWriter(&tb)
	tw.WriteHeader(&tar.Header{Name: "./", Typeflag: tar.TypeDir, Mode: 0o755})
	tw.WriteHeader(&tar.Header{Name: "./bin/", Typeflag: tar.TypeDir, Mode: 0o755})
	for _, name := range []string{"bin/qemu-system-x86_64", "PROVENANCE"} {
		body := files[name]
		mode := int64(0o644)
		if strings.HasPrefix(name, "bin/") {
			mode = 0o755
		}
		if err := tw.WriteHeader(&tar.Header{Name: "./" + name, Mode: mode, Size: int64(len(body))}); err != nil {
			t.Fatal(err)
		}
		tw.Write([]byte(body))
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	var zb bytes.Buffer
	zw, err := zstd.NewWriter(&zb)
	if err != nil {
		t.Fatal(err)
	}
	zw.Write(tb.Bytes())
	zw.Close()
	return zb.Bytes()
}

// assertBundleNotStaged: none of net-wrap, ndis, tether and qemu was staged or swapped in. Every fixture that
// calls it starts with none committed, so any name existing is this run's doing.
func assertBundleNotStaged(t *testing.T, l selfupdate.Layout) {
	t.Helper()
	for _, p := range []string{l.NextQEMUPath(), l.QEMUPath(), l.NextNetWrapPath(), l.NetWrapPath(), l.NextTetherPath(), l.TetherPath(), l.NextNdisPath(), l.NdisPath()} {
		if _, err := os.Lstat(p); !os.IsNotExist(err) {
			t.Errorf("%s exists", filepath.Base(p))
		}
	}
}

// The whole bundle: with no installed manifest every artifact is fetched; the
// net-wrap is swapped in beside the agent, the qemu tarball is verified, expanded and extracted
// into qemu-<version>/ and the qemu link moves to it (relative), the manifest rides along, and the
// result line names what moved.
func TestUpdateSwapsTheWholeBundle(t *testing.T) {
	c := bundleChannel(t, "prefix=/opt/briard/qemu")
	u, l, _ := updateFixture(t, c, nil)
	line, err := u.Run(context.Background(), TargetLatest)
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	if !strings.Contains(line, "updated to "+testVersion+" (agent, net-wrap, ndis, tether, qemu)") {
		t.Errorf("result line = %q", line)
	}
	if b, err := os.ReadFile(l.TetherPath()); err != nil || string(b) != "the tether static binary" {
		t.Errorf("tether = %q, %v", b, err)
	}
	if b, err := os.ReadFile(l.NdisPath()); err != nil || string(b) != "the ndis program" {
		t.Errorf("ndis = %q, %v", b, err)
	}
	if b, err := os.ReadFile(l.NetWrapPath()); err != nil || !strings.HasPrefix(string(b), "#!/bin/sh") {
		t.Errorf("net-wrap = %q, %v", b, err)
	}
	if fi, _ := os.Stat(l.NetWrapPath()); fi == nil || (unixModes && fi.Mode().Perm() != 0o755) {
		t.Errorf("net-wrap is not 0755: %v", fi)
	}
	tree, ok := l.CommittedQEMUTree()
	if !ok || tree != l.QEMUTree(testVersion) {
		t.Fatalf("qemu -> %q, %v; want %s", tree, ok, l.QEMUTree(testVersion))
	}
	if target, _ := os.Readlink(l.QEMUPath()); target != "qemu-"+testVersion {
		t.Errorf("qemu target = %q, want the relative qemu-%s", target, testVersion)
	}
	if b, err := os.ReadFile(filepath.Join(tree, "PROVENANCE")); err != nil || string(b) != "prefix=/opt/briard/qemu" {
		t.Errorf("extracted PROVENANCE = %q, %v", b, err)
	}
	if fi, err := os.Stat(filepath.Join(tree, "bin", "qemu-system-x86_64")); err != nil || (unixModes && fi.Mode().Perm()&0o111 == 0) {
		t.Errorf("extracted qemu binary: %v, %v", fi, err)
	}
	if fi, _ := os.Stat(tree); unixModes && fi.Mode().Perm() != 0o755 {
		t.Errorf("tree mode = %o, want 0755", fi.Mode().Perm())
	}
	if !committed(t, l) {
		t.Error("agent not committed")
	}
	// The tarball itself does not linger anywhere under Base.
	for _, n := range []string{artifactQEMU, strings.TrimSuffix(artifactQEMU, ".zst")} {
		if _, err := os.Stat(filepath.Join(l.Base, n)); !os.IsNotExist(err) {
			t.Errorf("%s left under Base", n)
		}
	}
	assertNoOrphans(t, l)
}

// Download only what changed: an installed manifest pinning net-wrap, tether and qemu at the
// same hashes as the target means none is fetched -- proven by making them 404, which the run
// must never notice -- and none is staged; the agent alone moves.
func TestUpdateFetchesOnlyWhatChanged(t *testing.T) {
	c := bundleChannel(t, "same")
	var target Manifest
	json.Unmarshal(c.bodies[pointerPath(ManifestName)], &target)
	installed := target
	installed.Version = "v3.20260101.0000000"
	ib, _ := json.Marshal(installed)
	c.missing[releasePath(artifactNetWrap)] = true
	c.missing[releasePath(artifactTether)] = true
	c.missing[releasePath(artifactNdis)] = true
	c.missing[releasePath(artifactQEMU)] = true
	u, l, _ := updateFixture(t, c, ib)
	line, err := u.Run(context.Background(), TargetLatest)
	if err != nil {
		t.Fatalf("an unchanged net-wrap/tether/qemu was fetched (or worse): %v", err)
	}
	if !strings.Contains(line, "updated to "+testVersion+" (agent)") {
		t.Errorf("result line = %q", line)
	}
	if !committed(t, l) {
		t.Error("agent not committed")
	}
	assertBundleNotStaged(t, l)
	if _, err := os.Stat(l.QEMUTree(testVersion)); !os.IsNotExist(err) {
		t.Error("a qemu tree was extracted for an unchanged qemu")
	}
}

// A stale bundle candidate -- qemu.next and net-wrap.next left by a run that never swapped
// -- is dropped before a release that does not change them is staged; otherwise the swap
// would pair this agent with that qemu, a combination nothing tested.
func TestUpdateDropsAStaleBundleCandidate(t *testing.T) {
	c := bundleChannel(t, "same")
	var target Manifest
	json.Unmarshal(c.bodies[pointerPath(ManifestName)], &target)
	installed := target
	installed.Version = "v3.20260101.0000000"
	ib, _ := json.Marshal(installed)
	u, l, _ := updateFixture(t, c, ib)
	stale := l.QEMUTree("v3.20260201.5ta1e00")
	os.MkdirAll(stale, 0o755)
	if err := l.StageNextQEMU(stale); err != nil {
		t.Fatal(err)
	}
	if err := l.StageNextNetWrap(strings.NewReader("stale")); err != nil {
		t.Fatal(err)
	}
	if _, err := u.Run(context.Background(), TargetLatest); err != nil {
		t.Fatalf("update: %v", err)
	}
	assertBundleNotStaged(t, l)
	if _, err := os.Stat(stale); err != nil {
		t.Error("the stale TREE was removed by the verb; pruning belongs to the agent at launch")
	}
}

// A tree already extracted for this version (a reverted run's) is reused without a fetch, and
// a qemu link already committed at this version stages nothing for qemu.
func TestUpdateReusesAnExtractedQEMUTree(t *testing.T) {
	c := bundleChannel(t, "fresh")
	c.missing[releasePath(artifactQEMU)] = true // a fetch would fail loudly
	u, l, _ := updateFixture(t, c, nil)
	tree := l.QEMUTree(testVersion)
	os.MkdirAll(tree, 0o755)
	os.WriteFile(filepath.Join(tree, "PROVENANCE"), []byte("from the reverted run"), 0o644)
	line, err := u.Run(context.Background(), TargetLatest)
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	if !strings.Contains(line, "(agent, net-wrap, ndis, tether, qemu)") {
		t.Errorf("result line = %q", line)
	}
	if got, _ := l.CommittedQEMUTree(); got != tree {
		t.Errorf("qemu -> %q, want the reused %s", got, tree)
	}
	if b, _ := os.ReadFile(filepath.Join(tree, "PROVENANCE")); string(b) != "from the reverted run" {
		t.Error("the existing tree was replaced rather than reused")
	}

	// Committed at this version already (a node whose manifest was lost): qemu is left alone.
	u2, l2, _ := updateFixture(t, c, nil)
	os.MkdirAll(l2.QEMUTree(testVersion), 0o755)
	os.Symlink("qemu-"+testVersion, l2.QEMUPath())
	line, err = u2.Run(context.Background(), TargetLatest)
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	if got, _ := l2.CommittedQEMUTree(); !strings.Contains(line, "(agent, net-wrap, ndis, tether)") || got != l2.QEMUTree(testVersion) {
		t.Errorf("a committed qemu was re-staged: %q", line)
	}
}

// Refuse-and-stay covers the bundle: a tampered qemu tarball (fetched after the agent) leaves
// no agent.next, no net-wrap.next, no qemu.next, no tree and nothing swapped. And a tarball that
// verifies but will not unpack is refused the same way.
func TestUpdateRefusesATamperedOrBrokenBundle(t *testing.T) {
	c := bundleChannel(t, "x")
	c.bodies[releasePath(artifactQEMU)] = []byte("not the signed bytes")
	u, l, _ := updateFixture(t, c, nil)
	if _, err := u.Run(context.Background(), TargetLatest); !errors.Is(err, ErrArtifactMismatch) {
		t.Fatalf("err = %v, want ErrArtifactMismatch", err)
	}
	assertNothingStaged(t, l)
	assertBundleNotStaged(t, l)
	if _, err := os.Stat(l.QEMUTree(testVersion)); !os.IsNotExist(err) {
		t.Error("a tree was extracted from a tampered tarball")
	}

	// Signed but not a tarball: refused at unpack, nothing staged.
	junk := []byte("this is not a tar")
	var zb bytes.Buffer
	zw, _ := zstd.NewWriter(&zb)
	zw.Write(junk)
	zw.Close()
	c2 := bundleChannel(t, "y")
	var m Manifest
	json.Unmarshal(c2.bodies[pointerPath(ManifestName)], &m)
	for i := range m.Artifacts {
		if m.Artifacts[i].Name == artifactQEMU {
			m.Artifacts[i].SHA256, m.Artifacts[i].Size = sha(zb.Bytes()), int64(zb.Len())
		}
	}
	mb, _ := json.Marshal(m)
	for _, p := range []string{pointerPath(ManifestName), releasePath(ManifestName)} {
		c2.bodies[p] = mb
		c2.bodies[p+sigSuffix] = ed25519.Sign(c2.priv, mb)
	}
	c2.bodies[releasePath(artifactQEMU)] = zb.Bytes()
	u2, l2, _ := updateFixture(t, c2, nil)
	_, err := u2.Run(context.Background(), TargetLatest)
	if err == nil || !strings.Contains(err.Error(), "unpack") {
		t.Fatalf("err = %v, want an unpack refusal", err)
	}
	assertNothingStaged(t, l2)
	assertBundleNotStaged(t, l2)
	if _, err := os.Stat(l2.QEMUTree(testVersion)); !os.IsNotExist(err) {
		t.Error("a tree appeared from a tarball that would not unpack")
	}
}

// min_briard: the vm chain's one-directional compatibility promise, ordered on the
// date like everything else; a briard id with no date cannot satisfy any requirement.
func TestBriardSatisfies(t *testing.T) {
	for _, tc := range []struct {
		minHost, host string
		ok            bool
	}{
		{"", "v3.20260906.a", true},
		{"v3.20260906.a", "v3.20260906.b", true},
		{"v3.20260906.a", "v3.20260907.b", true},
		{"v3.20260907.a", "v3.20260906.b", false},
		{"v3.20260906.a", "dev", false},
		{"v3.20260906.a", "", false},
	} {
		err := BriardSatisfies(tc.minHost, tc.host)
		if (err == nil) != tc.ok {
			t.Errorf("BriardSatisfies(%q, %q) = %v, want ok=%v", tc.minHost, tc.host, err, tc.ok)
		}
		if err != nil && !errors.Is(err, ErrBriardTooOld) {
			t.Errorf("BriardSatisfies(%q, %q) = %v, want ErrBriardTooOld", tc.minHost, tc.host, err)
		}
	}
}

// The vm manifest names its closure and min_briard, round-tripped through the one writer and
// reader; the briard chain refuses them.
func TestWriteManifestCarriesTheGuestFacts(t *testing.T) {
	stage := t.TempDir()
	os.WriteFile(filepath.Join(stage, "nixos.qcow2.zst"), []byte("img"), 0o644)
	if err := WriteManifest(stage, ChainVM, PlatformVM, "vm.20260906.abc1234", "/nix/store/abc-nixos-system", "v3.20260906.abc1234", "", ""); err != nil {
		t.Fatal(err)
	}
	var m Manifest
	b, _ := os.ReadFile(filepath.Join(stage, ManifestName))
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	if m.System != "/nix/store/abc-nixos-system" || m.MinBriard != "v3.20260906.abc1234" {
		t.Errorf("system/min_briard = %q/%q", m.System, m.MinBriard)
	}
	for _, bad := range [][]string{
		{ChainBriard, "/nix/store/x", ""}, // a briard manifest naming a closure
		{ChainVM, "/tmp/not-store", ""},   // not a store path
		{ChainVM, "", "not a segment/"},   // an unusable min_briard
	} {
		if err := WriteManifest(stage, bad[0], armOf(bad[0]), "vm.20260906.abc1234", bad[1], bad[2], "", ""); err == nil {
			t.Errorf("WriteManifest(%v) accepted", bad)
		}
	}
	// Omitted when empty, so a briard manifest's bytes are unchanged by the fields' existence.
	if err := WriteManifest(stage, ChainVM, PlatformVM, "vm.20260906.abc1234", "", "", "", ""); err != nil {
		t.Fatal(err)
	}
	b, _ = os.ReadFile(filepath.Join(stage, ManifestName))
	if bytes.Contains(b, []byte("system")) || bytes.Contains(b, []byte("min_briard")) {
		t.Errorf("empty guest facts were emitted: %s", b)
	}
}

// The pairing fields: a briard manifest names its vm release, a vm manifest its
// inputs hash, and neither is accepted on the other chain -- a vm manifest naming a vm release, or
// a briard manifest carrying an inputs hash, would be a lie the reader has no way to catch.
func TestWriteManifestPairingFields(t *testing.T) {
	stage := t.TempDir()
	if err := os.WriteFile(filepath.Join(stage, "briard-agent"), []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	inputs := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	if err := WriteManifest(stage, ChainBriard, PlatformHost, "v3.20260907.abc1234", "", "", "vm.20260901.def5678", ""); err != nil {
		t.Fatalf("host manifest naming its guest refused: %v", err)
	}
	m, err := ReadManifest(filepath.Join(stage, ManifestName))
	if err != nil || m.VM != "vm.20260901.def5678" || m.Inputs != "" {
		t.Fatalf("host manifest read back as %+v (%v)", m, err)
	}
	if err := WriteManifest(stage, ChainVM, PlatformVM, "vm.20260901.def5678", "/nix/store/abc-sys", "v3.20260907.abc1234", "", inputs); err != nil {
		t.Fatalf("guest manifest carrying its inputs refused: %v", err)
	}
	if m, err = ReadManifest(filepath.Join(stage, ManifestName)); err != nil || m.Inputs != inputs || m.VM != "" {
		t.Fatalf("guest manifest read back as %+v (%v)", m, err)
	}
	for _, bad := range [][]string{
		{ChainVM, "vm.20260901.def5678", ""}, // a vm manifest naming a vm release
		{ChainBriard, "", inputs},            // a briard manifest carrying inputs
		{ChainBriard, "stable", ""},          // a pointer word as the pair
		{ChainVM, "", "not-a-hash"},          // inputs that are not a sha256
	} {
		if err := WriteManifest(stage, bad[0], armOf(bad[0]), "v3.20260907.abc1234", "", "", bad[1], bad[2]); err == nil {
			t.Errorf("WriteManifest(%v) accepted", bad)
		}
	}
}

// install.sh is an ordinary artifact of the briard chain's linux arm, hashed and mode-recorded like
// every other file in the directory. Tautological-looking (WriteManifest walks the directory),
// which is why it is pinned: the excluded set is a hand-written map, and "tidying" the installer
// out would break the one property the unsigned root copy has. `verify` asserts the root equals
// these bytes, so with no hash here nothing at all ties what a stranger curls to a release we
// signed.
func TestWriteManifestCarriesTheInstaller(t *testing.T) {
	stage := t.TempDir()
	os.WriteFile(filepath.Join(stage, "briard-agent"), []byte("agent"), 0o755)
	os.WriteFile(filepath.Join(stage, "install.sh"), []byte("#!/bin/sh\necho hi\n"), 0o755)
	if err := WriteManifest(stage, ChainBriard, PlatformHost, "v3.20260920.abc1234", "", "", "vm.20260920.def5678", ""); err != nil {
		t.Fatal(err)
	}
	var m Manifest
	b, _ := os.ReadFile(filepath.Join(stage, ManifestName))
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	var got *Entry
	for i := range m.Artifacts {
		if m.Artifacts[i].Name == "install.sh" {
			got = &m.Artifacts[i]
		}
	}
	if got == nil {
		t.Fatalf("install.sh is not in the host manifest, so the root copy is pinned by nothing: %+v", m.Artifacts)
	}
	// The mode matters as much as the hash: a 0644 installer is one a node cannot run, and the
	// manifest records a mode only when it is not the default, so an omitted one is a real bug.
	if runtime.GOOS != "windows" && got.Mode != 0o755 { // no Unix modes on Windows
		t.Errorf("install.sh mode = %#o, want 0755 (the manifest records the executable bit)", got.Mode)
	}
	if got.SHA256 == "" || got.Size == 0 {
		t.Errorf("install.sh entry carries no hash or size: %+v", got)
	}
}

// The kind is a string the journal and a human both read, so its value is pinned, not only its
// identifier. Every Go call site names the constant, so a changed value compiles, passes every
// table above, and breaks exactly two things this suite cannot see: `briard directive <kind>`
// typed by hand at a node, and the fleet tests that wait on `directive update-vm …` lines by text.
// Those waits fail by timeout, so without this a one-character slip costs a fleet run of tens of
// minutes to find.
func TestUpdateVMDirectiveKindIsWhatTheJournalSays(t *testing.T) {
	if DirectiveUpdateVM != "update-vm" {
		t.Fatalf("DirectiveUpdateVM = %q — the fleet tests wait on `directive update-vm` by text", DirectiveUpdateVM)
	}
}

// The floor is a fact about the tree, so the binary that writes a manifest answers it: no flag,
// nothing for a publish to remember. Briard chain only: the VM image is replaced whole and has no
// past of its own to be too old for.
//
// ⚠️ The test sets the floor itself rather than reading the tree's value: a wiring assertion
// against a value that never varies could not fail, and the failure it catches is the silent one:
// a manifest published with no floor on a release that declared one (it refuses nothing and is
// indistinguishable from a release that declared nothing).
func TestWriteManifestCarriesTheTreesFloor(t *testing.T) {
	was := MinUpgradeFrom
	t.Cleanup(func() { MinUpgradeFrom = was })
	MinUpgradeFrom = "v3.20260920.abc1234"

	read := func(t *testing.T, chain, platform, version, system, minHost string) Manifest {
		t.Helper()
		stage := t.TempDir()
		os.WriteFile(filepath.Join(stage, "artifact"), []byte("x"), 0o644)
		if err := WriteManifest(stage, chain, platform, version, system, minHost, "", ""); err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(filepath.Join(stage, "manifest.json"))
		if err != nil {
			t.Fatal(err)
		}
		var m Manifest
		if err := json.Unmarshal(b, &m); err != nil {
			t.Fatal(err)
		}
		if chain == ChainBriard && !strings.Contains(string(b), `"min_upgrade_from"`) {
			t.Errorf("the host manifest JSON carries no min_upgrade_from key: %s", b)
		}
		if chain == ChainVM && strings.Contains(string(b), `"min_upgrade_from"`) {
			t.Errorf("the guest manifest JSON carries a min_upgrade_from key: %s", b)
		}
		return m
	}

	if got := read(t, ChainBriard, PlatformHost, "v3.20260921.bbb2222", "", "").MinUpgradeFrom; got != MinUpgradeFrom {
		t.Errorf("host min_upgrade_from = %q, want the tree's %q", got, MinUpgradeFrom)
	}
	if got := read(t, ChainVM, PlatformVM, "vm.20260921.bbb2222", "/nix/store/x-nixos-system", "").MinUpgradeFrom; got != "" {
		t.Errorf("guest min_upgrade_from = %q, want empty — the guest chain declares no floor", got)
	}
}

// The refusal is a product surface, not just an error value: a node that cannot be upgraded further
// has exactly one remedy under the alpha's reinstall-only policy, and the refusal is where its
// owner learns it, so the words are asserted, not just the sentinel. Both ids appear because "too
// old" is meaningless without the pair: what is installed, and what it would have to be.
func TestUpgradeFloorRefusalNamesTheRemedyAndBothIds(t *testing.T) {
	want := man(ChainBriard, PlatformHost, "v3.20260921.bbb2222")
	want.MinUpgradeFrom = "v3.20260920.aaa1111"
	have := man(ChainBriard, PlatformHost, "v3.20260910.ccc3333")
	_, err := Decide(TargetStable, want, &have, nil)
	if !errors.Is(err, ErrTooOldToUpgrade) {
		t.Fatalf("err = %v, want ErrTooOldToUpgrade", err)
	}
	for _, s := range []string{"reinstall", have.Version, want.Version, want.MinUpgradeFrom} {
		if !strings.Contains(err.Error(), s) {
			t.Errorf("the refusal does not say %q: %v", s, err)
		}
	}
}

// The no-op line is a product surface. A bare `briard update` resolves `stable`, so the stable
// branch is the one an up-to-date node meets, and it must print the shared "already at <id>":
// host-agent rigs assert that wording, and an hour of VM suite is a slow way to catch a string.
// The distinction is worth keeping, not flattening: equal means nothing is owed and reads "already
// at X" (what agent/cli/cli.go's help row promises the verb prints); genuinely past stable is a
// pin, and saying so is the point.
func TestStableNoOpSaysAlreadyAtWhenTheInstalledReleaseIsTheTarget(t *testing.T) {
	at := man(ChainBriard, PlatformHost, "v3.20260906.aaaaaaa")
	d, err := Decide(TargetStable, at, &at, nil)
	if err != nil || d.Install {
		t.Fatalf("Decide = %+v, %v; want a no-op", d, err)
	}
	if !strings.Contains(d.Reason, "already at "+at.Version) {
		t.Errorf("an up-to-date node reads %q, want `already at %s`", d.Reason, at.Version)
	}
	// A node past stable is a pin, and keeps the line that says so.
	pinned := man(ChainBriard, PlatformHost, "v3.20260910.ccccccc")
	d, err = Decide(TargetStable, at, &pinned, nil)
	if err != nil || d.Install {
		t.Fatalf("Decide = %+v, %v; want a no-op", d, err)
	}
	if !strings.Contains(d.Reason, "past stable") {
		t.Errorf("a pinned node reads %q, want it to name the pin", d.Reason)
	}
}

// The floor this tree actually declares, pinned as a literal so raising or clearing it is a
// deliberate edit with a failing test beside it, never a drift: the value decides whether every
// installed node below it is told to reinstall, the loudest thing this product says to an owner.
//
// Why this value: from this release the scripts the guest's units run (the VIP's, the promotion
// hold's) are written by the pushed guest agent and no longer baked into the image's tool
// profile. An older agent on the newer image would start units naming scripts the image no
// longer has, at promotion; an older image under the newer agent has no bash in its profile and
// is refused. No release before it can be carried across that, so the floor turns the attempt
// into one refusal naming the remedy, the node still serving its old release. Comparison is on
// the date: every release from 26111720 on can upgrade among themselves; everything older,
// including the dev release of the hour before, must reinstall.
func TestTheTreeDeclaresTheFloorItMeansTo(t *testing.T) {
	const want = "v3.26111720.5c45882"
	if MinUpgradeFrom != want {
		t.Fatalf("MinUpgradeFrom = %q, want %q -- if this was deliberate, change the test and say why in the commit", MinUpgradeFrom, want)
	}
	// And it does what it says: a node on the last release with baked scripts is refused, one
	// from that hour on is not.
	me := man(ChainBriard, PlatformHost, "v3.26111800.aaaaaaa")
	me.MinUpgradeFrom = MinUpgradeFrom
	old := man(ChainBriard, PlatformHost, "v3.26111719.1e54ab7")
	if _, err := Decide(TargetStable, me, &old, nil); !errors.Is(err, ErrTooOldToUpgrade) {
		t.Errorf("the release before the scripts moved is not refused: %v", err)
	}
	ok := man(ChainBriard, PlatformHost, "v3.26111720.5c45882")
	if _, err := Decide(TargetStable, me, &ok, nil); err != nil {
		t.Errorf("a release at the floor's own date was refused: %v", err)
	}
}

// armOf is the platform a chain's manifests carry, so a refusal test fails on the fault it
// names rather than on a missing platform.
func armOf(chain string) string {
	if chain == ChainVM {
		return PlatformVM
	}
	return PlatformHost
}

// A node the user stopped is not updated: the run ends on the deferral (an answer, so nothing
// alerts) having stopped, started and staged nothing, so the guest is not brought back. A running
// or crashed node (Stopped false) updates, and so does one whose state could not be read: the
// update may be its fix.
func TestUpdateDefersOnAStoppedNode(t *testing.T) {
	for _, c := range []struct {
		name    string
		stopped bool
		err     error
		defers  bool
	}{
		{"stopped", true, nil, true},
		{"running or crashed", false, nil, false},
		{"unreadable", false, errors.New("the service manager did not answer"), false},
	} {
		t.Run(c.name, func(t *testing.T) {
			ch := goodChannel(t)
			u, l, f := updateFixture(t, ch, nil)
			u.Stopped = func(context.Context) (bool, error) { return c.stopped, c.err }
			line, err := u.Run(context.Background(), TargetLatest)
			if err != nil {
				t.Fatalf("update: %v", err)
			}
			if !c.defers {
				if !committed(t, l) || f.starts != 1 {
					t.Fatalf("line %q, starts %d: want the update made", line, f.starts)
				}
				return
			}
			if line != Deferred {
				t.Errorf("result line = %q, want %q", line, Deferred)
			}
			if len(f.stops) != 0 || f.starts != 0 {
				t.Errorf("stops %v, starts %d on a stopped node; want none", f.stops, f.starts)
			}
			assertNothingStaged(t, l)
		})
	}
}

// holdAgent stands in for a candidate the service manager started again under the revert: the
// agent's name held, so the rename that puts the committed agent back fails (a non-empty
// directory refuses it the way a running program does on Windows). release frees it.
func holdAgent(t *testing.T, l selfupdate.Layout) (release func()) {
	t.Helper()
	if err := os.Remove(l.AgentPath()); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(l.AgentPath(), "running"), 0o755); err != nil {
		t.Fatal(err)
	}
	return func() { os.RemoveAll(l.AgentPath()) }
}

// A revert that misses once is retried, not left for the next night. The candidate does not
// start; as its stop ends, something restarts it and holds the agent's name. The revert's first
// pass misses, the run stops the agent again (which frees it) and the second pass puts the
// committed agent back and starts it.
func TestUpdateRetriesARevertThatMissed(t *testing.T) {
	c := goodChannel(t)
	u, l, f := updateFixture(t, c, nil)
	f.startErr = []error{errors.New("start briard-agent.service: exit status 1")}
	var release func()
	f.onStop = func(n int) {
		switch n {
		case 2: // the candidate's stop, after which the recovery restarts it
			release = holdAgent(t, l)
		case 3: // the revert's own second stop
			release()
		}
	}
	_, err := u.Run(context.Background(), TargetLatest)
	if err == nil || !strings.Contains(err.Error(), "did not start on this host and was reverted") {
		t.Fatalf("err = %v, want the revert", err)
	}
	if b, _ := os.ReadFile(l.AgentPath()); string(b) != "the committed agent" {
		t.Errorf("agent after the retried revert = %q", b)
	}
	if l.Interrupted() {
		t.Error("the agent's .prev survived the retried revert")
	}
	if len(f.stops) != 3 || f.starts != 2 {
		t.Errorf("stops %v, starts %d; want the patient stop, the candidate's, one retry's, and two starts", f.stops, f.starts)
	}
}

// The retry is bounded: a name that stays held ends the run as a failed revert after
// revertTries passes, with the .prev still on disk for the next run to finish.
func TestUpdateGivesUpOnARevertThatKeepsMissing(t *testing.T) {
	c := goodChannel(t)
	u, l, f := updateFixture(t, c, nil)
	f.startErr = []error{errors.New("start briard-agent.service: exit status 1")}
	f.onStop = func(n int) {
		if n == 2 {
			holdAgent(t, l)
		}
	}
	_, err := u.Run(context.Background(), TargetLatest)
	if err == nil || !strings.Contains(err.Error(), "the revert failed") {
		t.Fatalf("err = %v, want a failed revert", err)
	}
	if want := 2 + revertTries - 1; len(f.stops) != want {
		t.Errorf("stops %d, want %d: the two of the run and one per retry", len(f.stops), want)
	}
	if !l.Interrupted() {
		t.Error("a revert that gave up left no .prev: the next run could not finish it")
	}
}

// The candidate runs the launcher's check on its own release before anything stops, with the
// keyring the node will hold: the committed agent is what every later update asks.
func TestUpdateSelfTestsTheCandidate(t *testing.T) {
	u, l, f := updateFixture(t, goodChannel(t), nil)
	if _, err := u.Run(context.Background(), TargetLatest); err != nil {
		t.Fatalf("update: %v", err)
	}
	if len(f.selfTests) != 1 || filepath.Base(f.selfTests[0][0]) != artifactAgent || f.selfTests[0][1] != u.Keyring {
		t.Fatalf("self-tests = %v, want one of the candidate against %s", f.selfTests, u.Keyring)
	}
	if !committed(t, l) {
		t.Fatal("the candidate is not the committed agent")
	}
}

// A candidate whose check fails would refuse every release after it: it is refused itself, with
// nothing stopped and the node's keyring untouched.
func TestUpdateRefusesACandidateThatCannotVerifyItself(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T) (*Update, selfupdate.Layout, *fakeAgent)
	}{
		{"its check fails", func(t *testing.T) (*Update, selfupdate.Layout, *fakeAgent) {
			u, l, f := updateFixture(t, goodChannel(t), nil)
			f.selfTestErr = errors.New("exit status 2: no internal helper named")
			return u, l, f
		}},
		{"its keyring lacks the key that signed it", func(t *testing.T) (*Update, selfupdate.Layout, *fakeAgent) {
			return updateFixture(t, keyringChannel(t, signer(t), twoKeys(t, signer(t))), nil)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u, l, f := tc.setup(t)
			ring, _ := os.ReadFile(u.Keyring)
			_, err := u.Run(context.Background(), TargetLatest)
			if err == nil || !strings.Contains(err.Error(), "cannot verify its own release") {
				t.Fatalf("err = %v, want the self-test's refusal", err)
			}
			if len(f.selfTests) != 1 {
				t.Errorf("self-tests = %d, want 1", len(f.selfTests))
			}
			assertNothingStaged(t, l)
			if len(f.stops) != 0 {
				t.Error("a refused candidate stopped the agent")
			}
			if got, _ := os.ReadFile(u.Keyring); !bytes.Equal(got, ring) {
				t.Error("a refused candidate replaced the keyring")
			}
		})
	}
}
