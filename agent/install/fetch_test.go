package install

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"

	"briard.io/agent/selfupdate"
)

func pubPEM(t *testing.T, pub ed25519.PublicKey) []byte {
	t.Helper()
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})
}

func sha(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// The release every fixture publishes, and where the tree puts its pieces: the manifest is
// served from the `latest` pointer (what a fetch names), the artifacts only from the versioned
// directory (what the manifest names) -- the split the fetcher has to honour. The briard chain
// carries the platform level, so the fixture does too.
const testVersion = "v3.20260905.abc1234"

func pointerPath(name string) string {
	return ChainBriard + "/" + TargetLatest + "/" + PlatformHost + "/" + name
}
func releasePath(name string) string {
	return ChainBriard + "/" + testVersion + "/" + PlatformHost + "/" + name
}

// channel is a fake signed release channel: a keyring holding one signer, a set of served
// bodies keyed by their path under the channel root, and an httptest server. Tests mutate the
// bodies (tamper an artifact, resign a different manifest, drop a file) before serving.
type channel struct {
	t       *testing.T
	priv    ed25519.PrivateKey
	kr      *selfupdate.Keyring
	bodies  map[string][]byte
	missing map[string]bool
}

// newChannel builds a channel whose signed manifest lists arts (as the briard chain at
// testVersion), serving bytesByName for each artifact under the versioned directory and the
// signed manifest under both the versioned directory and the `latest` pointer -- the shape the
// channel has once `publish-release.sh publish` and `latest` have run.
func newChannel(t *testing.T, arts []Entry, bytesByName map[string][]byte) *channel {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return newChannelSignedBy(t, priv, arts, bytesByName)
}

// otherPlatform is a platform this host is not: the crossed-wire tests serve this host's genuine
// manifest under it, and expect the refusal.
var otherPlatform = func() string {
	if PlatformHost == "windows-amd64" {
		return "linux-amd64"
	}
	return "windows-amd64"
}()

// newChannelSignedBy is newChannel with the signing key given.
func newChannelSignedBy(t *testing.T, priv ed25519.PrivateKey, arts []Entry, bytesByName map[string][]byte) *channel {
	t.Helper()
	kr, err := selfupdate.NewKeyring(pubPEM(t, priv.Public().(ed25519.PublicKey)))
	if err != nil {
		t.Fatal(err)
	}
	mb, err := json.Marshal(Manifest{Chain: ChainBriard, Platform: PlatformHost, Version: testVersion, Artifacts: arts})
	if err != nil {
		t.Fatal(err)
	}
	sig := ed25519.Sign(priv, mb)
	bodies := map[string][]byte{
		pointerPath(ManifestName):             mb,
		pointerPath(ManifestName + sigSuffix): sig,
		releasePath(ManifestName):             mb,
		releasePath(ManifestName + sigSuffix): sig,
	}
	for name, b := range bytesByName {
		bodies[releasePath(name)] = b
	}
	return &channel{t: t, priv: priv, kr: kr, bodies: bodies, missing: map[string]bool{}}
}

func (c *channel) serve() string {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(r.URL.Path, "/")
		if c.missing[name] {
			http.NotFound(w, r)
			return
		}
		b, ok := c.bodies[name]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Write(b)
	}))
	c.t.Cleanup(srv.Close)
	return srv.URL
}

func (c *channel) fetcher() *Fetcher {
	return &Fetcher{BaseURL: c.serve(), Chain: ChainBriard, Platform: PlatformHost, Keyring: c.kr}
}

// fetchLatest is what an install does: name a pointer (here `latest`), get whatever release it
// points at.
func (c *channel) fetchLatest(dest string) error {
	return c.fetcher().FetchVerified(context.Background(), TargetLatest, dest)
}

// goodChannel is the happy-path fixture: three artifacts (agent binary, a large-ish guest
// image stand-in, a qemu tarball) with a correct signed manifest.
func goodChannel(t *testing.T) *channel {
	agent := []byte("the briard-agent static binary")
	guest := bytes.Repeat([]byte("guest-image-chunk;"), 4096) // ~72 KiB, streams through LimitReader/hash
	qemu := []byte("qemu-bundle.tar contents")
	bytesByName := map[string][]byte{
		artifactAgent:     agent,
		"nixos.qcow2":     guest,
		"qemu-bundle.tar": qemu,
	}
	arts := []Entry{
		{Name: artifactAgent, SHA256: sha(agent), Size: int64(len(agent)), Mode: 0o755},
		{Name: "nixos.qcow2", SHA256: sha(guest), Size: int64(len(guest))},
		{Name: "qemu-bundle.tar", SHA256: sha(qemu), Size: int64(len(qemu))},
	}
	return newChannel(t, arts, bytesByName)
}

// stagedFresh returns a dest path under a fresh temp dir; the parent exists (FetchVerified
// stages a sibling temp dir there), dest itself does not.
func stagedFresh(t *testing.T) string {
	return filepath.Join(t.TempDir(), "staging")
}

// assertRefused checks that a negative path both returned the wanted error and left nothing
// behind: dest absent and no orphaned .briard-stage- temp dir (the all-or-nothing property).
func assertRefused(t *testing.T, dest string, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("got error %v, want %v", err, want)
	}
	if _, statErr := os.Stat(dest); !os.IsNotExist(statErr) {
		t.Errorf("refused fetch left a staging dir at %s (want none)", dest)
	}
	parent := filepath.Dir(dest)
	ents, _ := os.ReadDir(parent)
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), ".briard-stage-") {
			t.Errorf("refused fetch left an orphan temp dir %s", e.Name())
		}
	}
}

func TestFetchVerifiedStagesTheSignedSet(t *testing.T) {
	c := goodChannel(t)
	dest := stagedFresh(t)
	if err := c.fetchLatest(dest); err != nil {
		t.Fatalf("good channel: %v", err)
	}
	// Every artifact landed with the exact bytes and the declared mode.
	for name, want := range map[string]string{
		artifactAgent:     "the briard-agent static binary",
		"qemu-bundle.tar": "qemu-bundle.tar contents",
	} {
		got, err := os.ReadFile(filepath.Join(dest, name))
		if err != nil {
			t.Fatalf("read staged %s: %v", name, err)
		}
		if string(got) != want {
			t.Errorf("staged %s = %q, want %q", name, got, want)
		}
	}
	fi, err := os.Stat(filepath.Join(dest, artifactAgent))
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && fi.Mode().Perm() != 0o755 { // no Unix modes on Windows
		t.Errorf("agent mode = %o, want 0755", fi.Mode().Perm())
	}
	if _, err := os.Stat(filepath.Join(dest, "nixos.qcow2")); err != nil {
		t.Errorf("guest image not staged: %v", err)
	}
	// The verified manifest travels with the set -- the exact bytes that verified, so an
	// installed node can keep it beside the binaries and know which release it is on.
	kept, err := os.ReadFile(filepath.Join(dest, ManifestName))
	if err != nil {
		t.Fatalf("manifest not kept beside the artifacts: %v", err)
	}
	if !bytes.Equal(kept, c.bodies[pointerPath(ManifestName)]) {
		t.Error("the kept manifest is not the bytes that verified")
	}
}

// The load-bearing negatives (each able to fail): each one
// must refuse and leave the staging dest pristine.

func TestFetchVerifiedRefusesTamperedArtifact(t *testing.T) {
	c := goodChannel(t)
	// Serve different bytes for the guest image than the (correctly signed) manifest pins.
	c.bodies[releasePath("nixos.qcow2")] = append(c.bodies[releasePath("nixos.qcow2")], []byte("EVIL PAYLOAD")...)
	dest := stagedFresh(t)
	assertRefused(t, dest, c.fetchLatest(dest), ErrArtifactMismatch)
}

func TestFetchVerifiedRefusesTamperedManifest(t *testing.T) {
	c := goodChannel(t)
	// The manifest bytes were signed; now serve a different manifest body under the same name,
	// so the (still-served) signature no longer verifies it.
	c.bodies[pointerPath(ManifestName)] = append(c.bodies[pointerPath(ManifestName)], ' ')
	dest := stagedFresh(t)
	assertRefused(t, dest, c.fetchLatest(dest), selfupdate.ErrBadSignature)
}

func TestFetchVerifiedRefusesUnsignedManifest(t *testing.T) {
	c := goodChannel(t)
	c.bodies[pointerPath(ManifestName+sigSuffix)] = nil // empty signature
	dest := stagedFresh(t)
	assertRefused(t, dest, c.fetchLatest(dest), selfupdate.ErrUnsigned)
}

func TestFetchVerifiedFailsClosedWithoutKeyring(t *testing.T) {
	c := goodChannel(t)
	dest := stagedFresh(t)
	f := &Fetcher{BaseURL: c.serve(), Chain: ChainBriard, Platform: PlatformHost, Keyring: nil} // no ring wired
	assertRefused(t, dest, f.FetchVerified(context.Background(), TargetLatest, dest), ErrNoKeyring)

	// An empty (but non-nil) ring is equally fail-closed.
	empty, err := selfupdate.NewKeyring()
	if err != nil {
		t.Fatal(err)
	}
	dest2 := stagedFresh(t)
	f2 := &Fetcher{BaseURL: c.serve(), Chain: ChainBriard, Platform: PlatformHost, Keyring: empty}
	assertRefused(t, dest2, f2.FetchVerified(context.Background(), TargetLatest, dest2), ErrNoKeyring)
}

// A genuine, correctly signed manifest for the other chain is refused: the signature proves the
// bytes are ours, the chain field proves they are the wrong release line, and a fetch that
// accepted them would install a briard bundle where the VM image was expected (or compare a
// vm version against a briard one and silently no-op, which is the failure the update verb exists
// to refuse).
func TestFetchVerifiedRefusesWrongChain(t *testing.T) {
	c := goodChannel(t)
	// Serve the briard chain's (signed, chain:"briard") manifest where the vm chain's would be.
	for _, n := range []string{ManifestName, ManifestName + sigSuffix} {
		c.bodies[ChainVM+"/"+TargetLatest+"/"+PlatformVM+"/"+n] = c.bodies[pointerPath(n)]
	}
	dest := stagedFresh(t)
	f := &Fetcher{BaseURL: c.serve(), Chain: ChainVM, Platform: PlatformVM, Keyring: c.kr}
	assertRefused(t, dest, f.FetchVerified(context.Background(), TargetLatest, dest), ErrWrongChain)
}

// The target is a URL path element chosen by whoever runs the installer; it must not be able
// to climb the tree. Refused before any request is made, and nothing is staged.
func TestFetchVerifiedRefusesUnsafeTarget(t *testing.T) {
	c := goodChannel(t)
	for _, target := range []string{"", "..", "../host", "a/b", ".hidden", "v3?x=1"} {
		dest := stagedFresh(t)
		err := c.fetcher().FetchVerified(context.Background(), target, dest)
		if err == nil {
			t.Errorf("target %q was accepted", target)
		}
		if _, statErr := os.Stat(dest); !os.IsNotExist(statErr) {
			t.Errorf("target %q left a staging dir", target)
		}
	}
}

func TestFetchVerifiedRefusesWrongSize(t *testing.T) {
	// A manifest whose Size disagrees with the served (and correctly-hashed) bytes: the size
	// guard trips before/at the hash check, so a length-lie is refused.
	agent := []byte("agent bytes")
	arts := []Entry{{Name: "briard-agent", SHA256: sha(agent), Size: int64(len(agent)) + 5}}
	c := newChannel(t, arts, map[string][]byte{"briard-agent": agent})
	dest := stagedFresh(t)
	assertRefused(t, dest, c.fetchLatest(dest), ErrArtifactMismatch)
}

func TestFetchVerifiedRefusesMissingArtifact(t *testing.T) {
	c := goodChannel(t)
	c.missing[releasePath("qemu-bundle.tar")] = true // 404 the third artifact
	dest := stagedFresh(t)
	err := c.fetchLatest(dest)
	if err == nil {
		t.Fatal("a 404 artifact should abort the fetch")
	}
	if _, statErr := os.Stat(dest); !os.IsNotExist(statErr) {
		t.Errorf("a missing artifact left a staging dir at %s", dest)
	}
}

func TestFetchVerifiedRefusesEmptyManifest(t *testing.T) {
	c := newChannel(t, nil, nil) // signs an empty artifact list
	dest := stagedFresh(t)
	assertRefused(t, dest, c.fetchLatest(dest), ErrManifest)
}

func TestFetchVerifiedRefusesUnsafeArtifactName(t *testing.T) {
	// Even a validly-signed manifest must not be able to write outside the staging dir.
	body := []byte("x")
	arts := []Entry{{Name: "../escape", SHA256: sha(body), Size: int64(len(body))}}
	c := newChannel(t, arts, map[string][]byte{"../escape": body})
	dest := stagedFresh(t)
	assertRefused(t, dest, c.fetchLatest(dest), ErrArtifactMismatch)
}

func TestFetchVerifiedRefusesPreexistingDest(t *testing.T) {
	c := goodChannel(t)
	dest := stagedFresh(t)
	if err := os.Mkdir(dest, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := c.fetchLatest(dest); err == nil {
		t.Fatal("FetchVerified into a pre-existing dest should error (never merge into it)")
	}
}

// ---- compressed artifacts (.zst) --------------------------------------------------------
//
// The big two ship compressed and are expanded here, after the signed-hash check. These tests pin
// both halves: the expansion happens at all, and only downstream of verification (a tampered .zst
// is refused without ever reaching the decoder).

// zstdOf compresses b the way the release pipeline does.
func zstdOf(t *testing.T, b []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	w, err := zstd.NewWriter(&buf)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(b); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// compressedChannel serves the guest image + qemu bundle as .zst, the shape the release
// publishes, with `briard-agent` left plain (the bootstrap fetches it with curl, before any
// agent exists to decompress).
func compressedChannel(t *testing.T) (*channel, []byte) {
	t.Helper()
	agent := []byte("the briard-agent static binary")
	guest := bytes.Repeat([]byte("guest-image-chunk;"), 4096)
	qemu := []byte("qemu-bundle.tar contents")
	guestZ, qemuZ := zstdOf(t, guest), zstdOf(t, qemu)
	bytesByName := map[string][]byte{
		"briard-agent":        agent,
		"nixos.qcow2.zst":     guestZ,
		"qemu-bundle.tar.zst": qemuZ,
	}
	arts := []Entry{
		{Name: "briard-agent", SHA256: sha(agent), Size: int64(len(agent)), Mode: 0o755},
		{Name: "nixos.qcow2.zst", SHA256: sha(guestZ), Size: int64(len(guestZ))},
		{Name: "qemu-bundle.tar.zst", SHA256: sha(qemuZ), Size: int64(len(qemuZ))},
	}
	return newChannel(t, arts, bytesByName), guest
}

func TestFetchVerifiedExpandsCompressedArtifacts(t *testing.T) {
	c, guest := compressedChannel(t)
	dest := stagedFresh(t)
	if err := c.fetchLatest(dest); err != nil {
		t.Fatalf("compressed channel: %v", err)
	}
	// The staging dir holds the uncompressed names the install reads (nixos.qcow2,
	// qemu-bundle.tar).
	got, err := os.ReadFile(filepath.Join(dest, "nixos.qcow2"))
	if err != nil {
		t.Fatalf("guest image not expanded: %v", err)
	}
	if !bytes.Equal(got, guest) {
		t.Errorf("expanded guest image is %d bytes, want %d", len(got), len(guest))
	}
	qb, err := os.ReadFile(filepath.Join(dest, "qemu-bundle.tar"))
	if err != nil {
		t.Fatalf("qemu bundle not expanded: %v", err)
	}
	if string(qb) != "qemu-bundle.tar contents" {
		t.Errorf("expanded qemu bundle = %q", qb)
	}
	// The compressed copies are gone: leaving them would double the staging footprint on a disk
	// the report card has already sized.
	for _, n := range []string{"nixos.qcow2.zst", "qemu-bundle.tar.zst"} {
		if _, err := os.Stat(filepath.Join(dest, n)); !os.IsNotExist(err) {
			t.Errorf("%s survived expansion (want removed)", n)
		}
	}
}

// The ordering assertion: corrupt the compressed bytes and the fetch must die on the hash, with
// nothing expanded and nothing committed. If expansion ever moved upstream of verification this
// is the test that fails.
func TestFetchVerifiedRefusesTamperedCompressedArtifact(t *testing.T) {
	c, _ := compressedChannel(t)
	z := c.bodies[releasePath("nixos.qcow2.zst")]
	tampered := append([]byte(nil), z...)
	tampered[len(tampered)/2] ^= 0xff
	c.bodies[releasePath("nixos.qcow2.zst")] = tampered
	dest := stagedFresh(t)
	assertRefused(t, dest, c.fetchLatest(dest), ErrArtifactMismatch)
}

// A .zst whose hash matches but whose payload is not a zstd stream: a mis-built release, not an
// attack. It must fail loudly rather than commit a staging dir holding a corrupt guest image.
func TestFetchVerifiedRefusesUndecodableCompressedArtifact(t *testing.T) {
	junk := []byte("this is not a zstd stream at all")
	agent := []byte("the briard-agent static binary")
	c := newChannel(t, []Entry{
		{Name: "briard-agent", SHA256: sha(agent), Size: int64(len(agent)), Mode: 0o755},
		{Name: "nixos.qcow2.zst", SHA256: sha(junk), Size: int64(len(junk))},
	}, map[string][]byte{"briard-agent": agent, "nixos.qcow2.zst": junk})
	dest := stagedFresh(t)
	err := c.fetchLatest(dest)
	if err == nil {
		t.Fatal("undecodable .zst was accepted")
	}
	if _, statErr := os.Stat(dest); !os.IsNotExist(statErr) {
		t.Errorf("undecodable .zst still produced a staging dir at %s", dest)
	}
}

// ---- the writer/reader round trip -------------------------------------------------------
//
// WriteManifest exists so the bytes the release publishes are described by the same code that
// reads them. This runs the real writer over a staging dir, signs and serves its output, and runs
// the real FetchVerified against it, so a format change that breaks the contract fails here rather
// than at a stranger's first install.

func TestManifestRoundTripsThroughFetchVerified(t *testing.T) {
	stage := t.TempDir()
	agent := []byte("the briard-agent static binary")
	guest := bytes.Repeat([]byte("guest-image-chunk;"), 4096)
	write := func(name string, b []byte, mode os.FileMode) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(stage, name), b, mode); err != nil {
			t.Fatal(err)
		}
		// WriteFile respects umask, so force the mode we are asserting on.
		if err := os.Chmod(filepath.Join(stage, name), mode); err != nil {
			t.Fatal(err)
		}
	}
	write("briard-agent", agent, 0o755)
	write("nixos.qcow2.zst", zstdOf(t, guest), 0o644)

	if err := WriteManifest(stage, ChainBriard, PlatformHost, testVersion, "", "", "", ""); err != nil {
		t.Fatalf("WriteManifest: %v", err)
	}
	mb, err := os.ReadFile(filepath.Join(stage, ManifestName))
	if err != nil {
		t.Fatal(err)
	}
	var man Manifest
	if err := json.Unmarshal(mb, &man); err != nil {
		t.Fatalf("the manifest we just wrote does not parse: %v", err)
	}
	if man.Chain != ChainBriard || man.Platform != PlatformHost || man.Version != testVersion {
		t.Errorf("chain/platform/version = %q/%q/%q, want %q/%q/%q", man.Chain, man.Platform, man.Version, ChainBriard, PlatformHost, testVersion)
	}
	if len(man.Artifacts) != 2 {
		t.Fatalf("manifest lists %d artifacts, want 2: %+v", len(man.Artifacts), man.Artifacts)
	}
	// The mode round-trips as a number the reader applies, and is omitted at the 0644 default.
	// Not on Windows, which has no Unix modes to read off the tree.
	for _, a := range man.Artifacts {
		if runtime.GOOS == "windows" {
			break
		}
		if a.Name == "briard-agent" && a.Mode != 0o755 {
			t.Errorf("agent mode = %o, want 0755", a.Mode)
		}
		if a.Name == "nixos.qcow2.zst" && a.Mode != 0 {
			t.Errorf("0644 artifact emitted a mode (%o); want omitted", a.Mode)
		}
	}
	// Running the writer again over its own output must not list the manifest as an artifact
	// of itself -- the one file a release directory holds that the manifest cannot name.
	if err := WriteManifest(stage, ChainBriard, PlatformHost, testVersion, "", "", "", ""); err != nil {
		t.Fatalf("WriteManifest (second pass): %v", err)
	}
	mb2, _ := os.ReadFile(filepath.Join(stage, ManifestName))
	if !bytes.Equal(mb, mb2) {
		t.Error("re-describing the same directory produced different manifest bytes")
	}

	// Now serve exactly those bytes and let the real fetcher consume them.
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	kr, err := selfupdate.NewKeyring(pubPEM(t, pub))
	if err != nil {
		t.Fatal(err)
	}
	bodies := map[string][]byte{
		pointerPath(ManifestName):             mb,
		pointerPath(ManifestName + sigSuffix): ed25519.Sign(priv, mb),
	}
	for _, a := range man.Artifacts {
		b, err := os.ReadFile(filepath.Join(stage, a.Name))
		if err != nil {
			t.Fatal(err)
		}
		bodies[releasePath(a.Name)] = b
	}
	c := &channel{t: t, priv: priv, kr: kr, bodies: bodies, missing: map[string]bool{}}
	dest := stagedFresh(t)
	if err := (&Fetcher{BaseURL: c.serve(), Chain: ChainBriard, Platform: PlatformHost, Keyring: kr}).FetchVerified(context.Background(), TargetLatest, dest); err != nil {
		t.Fatalf("a manifest written by WriteManifest was refused by FetchVerified: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(dest, "nixos.qcow2"))
	if err != nil {
		t.Fatalf("guest image not expanded: %v", err)
	}
	if !bytes.Equal(got, guest) {
		t.Error("round-tripped guest image differs from the staged one")
	}
	fi, err := os.Stat(filepath.Join(dest, "briard-agent"))
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && fi.Mode().Perm() != 0o755 { // no Unix modes on Windows
		t.Errorf("round-tripped agent mode = %o, want 0755", fi.Mode().Perm())
	}
}

// The writer refuses to describe a directory as a release whose id spells a pointer, or whose
// chain/version cannot stand as a path element: the tree would have no way to tell such a
// directory from the pointer it collides with.
func TestWriteManifestRefusesUnusableIds(t *testing.T) {
	stage := t.TempDir()
	if err := os.WriteFile(filepath.Join(stage, "briard-agent"), []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, tc := range [][2]string{
		{ChainBriard, TargetStable}, {ChainBriard, TargetLatest}, {ChainBriard, TargetDev}, {ChainBriard, ""}, {ChainBriard, "../v3"},
		{"", testVersion}, {"briard/extra", testVersion}, {".briard", testVersion},
	} {
		if err := WriteManifest(stage, tc[0], "", tc[1], "", "", "", ""); err == nil {
			t.Errorf("WriteManifest(chain=%q, version=%q) was accepted", tc[0], tc[1])
		}
	}
	if _, err := os.Stat(filepath.Join(stage, ManifestName)); !os.IsNotExist(err) {
		t.Error("a refused WriteManifest still wrote a manifest")
	}
}

// Artifacts resolve against the manifest's own `version`, never against the path the manifest
// was fetched from. A pointer path serves a manifest and nothing else (bar the bootstrap
// agent), so this is what lets `stable/` be a 1 KB copy rather than a second 380 MB image --
// and it is an anti-substitution property: a signed manifest says where its own bytes live.
func TestFetchVerifiedResolvesArtifactsAgainstTheManifestVersion(t *testing.T) {
	c, guest := compressedChannel(t)
	// The channel as published: artifacts only under the versioned directory. (The pointer
	// serves the manifest, which is how the fixture is built.)
	dest := stagedFresh(t)
	if err := c.fetchLatest(dest); err != nil {
		t.Fatalf("a channel with artifacts under <chain>/<version>/ was not fetchable: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(dest, "nixos.qcow2"))
	if err != nil {
		t.Fatalf("guest image not staged from the versioned directory: %v", err)
	}
	if !bytes.Equal(got, guest) {
		t.Error("image fetched from the versioned directory differs")
	}

	// The failable control: move every artifact to sit beside the pointer's manifest and away
	// from the versioned directory. A fetcher that resolved against the fetched path would now
	// succeed; the real one must fail, because the manifest says the bytes live elsewhere.
	moved := map[string][]byte{}
	for name, b := range c.bodies {
		if rest, ok := strings.CutPrefix(name, ChainBriard+"/"+testVersion+"/"+PlatformHost+"/"); ok {
			moved[pointerPath(rest)] = b
		} else {
			moved[name] = b
		}
	}
	c.bodies = moved
	if err := c.fetchLatest(stagedFresh(t)); err == nil {
		t.Error("artifacts served beside the pointer were accepted; resolution is not actually by manifest version")
	}
}

// An exact version id is a target like any other: <chain>/<id>/ serves its own manifest.
func TestFetchVerifiedAcceptsAnExactVersionTarget(t *testing.T) {
	c := goodChannel(t)
	dest := stagedFresh(t)
	if err := c.fetcher().FetchVerified(context.Background(), testVersion, dest); err != nil {
		t.Fatalf("exact version target: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dest, artifactAgent)); err != nil {
		t.Errorf("agent not staged from the exact-version target: %v", err)
	}
}

// The platform is the second half of the crossed-wire check: this host's manifest (genuine,
// signed, chain "briard") served under another platform's arm is refused, because the bundle it
// names cannot run there and a host that installed it would find out at the next guest launch.
func TestFetchVerifiedRefusesWrongPlatform(t *testing.T) {
	c := goodChannel(t)
	for _, n := range []string{ManifestName, ManifestName + sigSuffix} {
		c.bodies[ChainBriard+"/"+TargetLatest+"/"+otherPlatform+"/"+n] = c.bodies[pointerPath(n)]
	}
	dest := stagedFresh(t)
	f := &Fetcher{BaseURL: c.serve(), Chain: ChainBriard, Platform: otherPlatform, Keyring: c.kr}
	assertRefused(t, dest, f.FetchVerified(context.Background(), TargetLatest, dest), ErrWrongChain)
	// And a fetch naming no platform at all is refused before any request: every chain has the
	// level, so an empty one is a caller's bug, never a flat directory to look in.
	dest2 := stagedFresh(t)
	f2 := &Fetcher{BaseURL: c.serve(), Chain: ChainBriard, Keyring: c.kr}
	if err := f2.FetchVerified(context.Background(), TargetLatest, dest2); err == nil || !strings.Contains(err.Error(), "bad platform") {
		t.Errorf("a platform-less fetch: got %v, want a bad-platform refusal", err)
	}
}

// The vm chain's platform is the CPU alone: vm/<target>/<cpu>/ for the manifest and
// vm/<version>/<cpu>/ for the image, the same shape as the briard chain one level down.
func TestFetchVerifiedHandlesTheVMChain(t *testing.T) {
	c := goodChannel(t)
	img := []byte("guest image bytes")
	gv := "vm.20260905.abc1234"
	mb, err := json.Marshal(Manifest{Chain: ChainVM, Platform: PlatformVM, Version: gv, Artifacts: []Entry{
		{Name: "nixos.qcow2", SHA256: sha(img), Size: int64(len(img))},
	}})
	if err != nil {
		t.Fatal(err)
	}
	c.bodies[ChainVM+"/"+TargetStable+"/"+PlatformVM+"/"+ManifestName] = mb
	c.bodies[ChainVM+"/"+TargetStable+"/"+PlatformVM+"/"+ManifestName+sigSuffix] = ed25519.Sign(c.priv, mb)
	c.bodies[ChainVM+"/"+gv+"/"+PlatformVM+"/nixos.qcow2"] = img
	dest := stagedFresh(t)
	f := &Fetcher{BaseURL: c.serve(), Chain: ChainVM, Platform: PlatformVM, Keyring: c.kr}
	if err := f.FetchVerified(context.Background(), TargetStable, dest); err != nil {
		t.Fatalf("guest chain: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(dest, "nixos.qcow2"))
	if err != nil || !bytes.Equal(got, img) {
		t.Fatalf("VM image not staged from vm/%s/%s/: %v", gv, PlatformVM, err)
	}
}

// The skip-what-is-verified rule: a release whose vm pair is the image already installed fetches
// the briard chain alone, and dest carries no vm set -- the install keeps the image it has. Any
// other installed image, or none, fetches the pair.
func TestFetchReleaseSkipsTheInstalledImage(t *testing.T) {
	gv := "vm.20260905.abc1234"
	img := []byte("guest image bytes")
	agent := []byte("the briard-agent static binary")
	c := newChannel(t, nil, nil)
	sign := func(at string, m Manifest) {
		mb, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		c.bodies[at+"/"+ManifestName] = mb
		c.bodies[at+"/"+ManifestName+sigSuffix] = ed25519.Sign(c.priv, mb)
	}
	sign(ChainBriard+"/"+TargetStable+"/"+PlatformHost, Manifest{Chain: ChainBriard, Platform: PlatformHost, Version: testVersion, VM: gv,
		Artifacts: []Entry{{Name: artifactAgent, SHA256: sha(agent), Size: int64(len(agent)), Mode: 0o755}}})
	c.bodies[releasePath(artifactAgent)] = agent
	sign(ChainVM+"/"+gv+"/"+PlatformVM, Manifest{Chain: ChainVM, Platform: PlatformVM, Version: gv,
		Artifacts: []Entry{{Name: "nixos.qcow2", SHA256: sha(img), Size: int64(len(img))}}})
	c.bodies[ChainVM+"/"+gv+"/"+PlatformVM+"/nixos.qcow2"] = img
	base := c.serve()
	for _, tc := range []struct {
		have      string
		wantImage bool
	}{{"", true}, {"vm.20260801.0000000", true}, {gv, false}} {
		dest := stagedFresh(t)
		if err := FetchRelease(context.Background(), base, TargetStable, c.kr, dest, tc.have, t.Logf); err != nil {
			t.Fatalf("installed %q: %v", tc.have, err)
		}
		if _, err := os.Stat(filepath.Join(dest, ChainBriard, artifactAgent)); err != nil {
			t.Errorf("installed %q: the briard chain was not staged: %v", tc.have, err)
		}
		_, err := os.Stat(filepath.Join(dest, ChainVM, "nixos.qcow2"))
		if got := err == nil; got != tc.wantImage {
			t.Errorf("installed %q: image staged=%v, want %v", tc.have, got, tc.wantImage)
		}
	}
}

// verifyDir lays out what the update launcher hands --verify-agent: the target's manifest and
// signature as served, and the downloaded agent.
func verifyDir(t *testing.T, c *channel, agent []byte) string {
	t.Helper()
	dir := t.TempDir()
	for name, b := range map[string][]byte{
		ManifestName:             c.bodies[pointerPath(ManifestName)],
		ManifestName + sigSuffix: c.bodies[pointerPath(ManifestName+sigSuffix)],
		artifactAgent:            agent,
	} {
		if b == nil {
			continue
		}
		if err := os.WriteFile(filepath.Join(dir, name), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// The launcher's check passes the agent the signed manifest names, and nothing else: whoever can
// write to the channel but holds no key cannot get an agent past it.
func TestVerifyAgent(t *testing.T) {
	good := []byte("the briard-agent static binary")
	if err := VerifyAgent(goodChannel(t).kr, verifyDir(t, goodChannel(t), good)); err == nil {
		t.Fatal("a manifest signed by a key not in the ring verified") // two channels, two keys
	}
	c := goodChannel(t)
	if err := VerifyAgent(c.kr, verifyDir(t, c, good)); err != nil {
		t.Fatalf("the signed agent was refused: %v", err)
	}
	other, err := json.Marshal(Manifest{Chain: ChainBriard, Platform: otherPlatform, Version: testVersion,
		Artifacts: []Entry{{Name: artifactAgent, SHA256: sha(good), Size: int64(len(good))}}})
	if err != nil {
		t.Fatal(err)
	}
	noAgent, err := json.Marshal(Manifest{Chain: ChainBriard, Platform: PlatformHost, Version: testVersion,
		Artifacts: []Entry{{Name: "briard-net-wrap", SHA256: sha(good), Size: int64(len(good))}}})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		agent []byte
		edit  func(c *channel)
		want  error
	}{
		{"an agent the manifest does not name", []byte("the briard-agent static binarY"), nil, ErrArtifactMismatch},
		{"an agent longer than the one it names", append(append([]byte{}, good...), '!'), nil, ErrArtifactMismatch},
		{"no agent at all", nil, nil, nil},
		{"no signature", good, func(c *channel) { delete(c.bodies, pointerPath(ManifestName+sigSuffix)) }, nil},
		{"a tampered manifest", good, func(c *channel) {
			c.bodies[pointerPath(ManifestName)] = bytes.Replace(c.bodies[pointerPath(ManifestName)], []byte(testVersion), []byte("v3.20260905.fffffff"), 1)
		}, selfupdate.ErrBadSignature},
		{"another platform's signed manifest", good, func(c *channel) {
			c.bodies[pointerPath(ManifestName)], c.bodies[pointerPath(ManifestName+sigSuffix)] = other, ed25519.Sign(c.priv, other)
		}, ErrWrongChain},
		{"a signed manifest that ships no agent", good, func(c *channel) {
			c.bodies[pointerPath(ManifestName)], c.bodies[pointerPath(ManifestName+sigSuffix)] = noAgent, ed25519.Sign(c.priv, noAgent)
		}, ErrManifest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := goodChannel(t)
			if tc.edit != nil {
				tc.edit(c)
			}
			err := VerifyAgent(c.kr, verifyDir(t, c, tc.agent))
			if err == nil {
				t.Fatal("verified")
			}
			if tc.want != nil && !errors.Is(err, tc.want) {
				t.Errorf("err = %v, want %v", err, tc.want)
			}
		})
	}
}

// flaky serves c's bodies through a line that fails: each request takes the next step, and the
// steps over, everything is served. "cut" sends half of what was asked for and drops the
// connection, "drop" closes it with no answer, "whole" answers with the entire file whatever the
// range (a server that has none) and "wrong" with other bytes of the same length. It returns the
// root and the ranges asked for the artifact, one per request ("" for none).
func (c *channel) flaky(artifact string, steps ...string) (string, func() []string) {
	c.t.Helper()
	var mu sync.Mutex
	var ranges []string
	hangUp := func(w http.ResponseWriter) {
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			c.t.Error(err)
			return
		}
		conn.Close()
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, ok := c.bodies[strings.TrimPrefix(r.URL.Path, "/")]
		if !ok {
			http.NotFound(w, r)
			return
		}
		if filepath.Base(r.URL.Path) != artifact {
			w.Write(b)
			return
		}
		mu.Lock()
		ranges = append(ranges, r.Header.Get("Range"))
		n := len(ranges)
		mu.Unlock()
		step := ""
		if n <= len(steps) {
			step = steps[n-1]
		} else if len(steps) > 0 && steps[len(steps)-1] == "drop forever" {
			step = "drop"
		}
		switch step {
		case "cut":
			from := 0
			fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-", &from)
			rest := b[from:]
			w.Header().Set("Content-Length", strconv.Itoa(len(rest)))
			if from > 0 {
				w.WriteHeader(http.StatusPartialContent)
			}
			w.Write(rest[:len(rest)/2])
			w.(http.Flusher).Flush()
			hangUp(w)
		case "drop", "drop forever":
			hangUp(w)
		case "whole":
			w.Write(b)
		case "wrong":
			w.Write(bytes.Repeat([]byte("x"), len(b)))
		case "unavailable":
			http.Error(w, "no", http.StatusServiceUnavailable)
		default:
			http.ServeContent(w, r, artifact, time.Time{}, bytes.NewReader(b))
		}
	}))
	c.t.Cleanup(srv.Close)
	return srv.URL, func() []string { mu.Lock(); defer mu.Unlock(); return slices.Clone(ranges) }
}

// A fetch with Patience outlives a lost network: the file goes on from the byte it reached, and
// only the network's failures are tried again.
func TestFetchOutlivesALostConnection(t *testing.T) {
	agent := bytes.Repeat([]byte("0123456789abcdef"), 4096) // 65536 bytes
	c := newChannel(t, []Entry{{Name: "briard-agent", SHA256: sha(agent), Size: int64(len(agent)), Mode: 0o755}},
		map[string][]byte{"briard-agent": agent})
	for _, tc := range []struct {
		name     string
		artifact string
		steps    []string
		patience time.Duration
		ranges   []string // what was asked of the artifact; nil = not checked
		fails    func(error) bool
	}{
		{"cut short, refused for a while, then answered", "briard-agent", []string{"cut", "drop", "drop", "cut"}, 3 * time.Second,
			[]string{"", "bytes=32768-", "bytes=32768-", "bytes=32768-", "bytes=49152-"}, nil},
		{"a server without ranges", "briard-agent", []string{"cut", "whole"}, 3 * time.Second, []string{"", "bytes=32768-"}, nil},
		{"the manifest", ManifestName, []string{"drop", "cut"}, 3 * time.Second, []string{"", "", ""}, nil},
		{"never back", "briard-agent", []string{"cut", "drop forever"}, 300 * time.Millisecond, nil, Unreachable},
		{"wrong bytes", "briard-agent", []string{"wrong"}, 3 * time.Second, []string{""},
			func(err error) bool { return errors.Is(err, ErrArtifactMismatch) }},
		{"an error status", "briard-agent", []string{"unavailable"}, 3 * time.Second, []string{""},
			func(err error) bool { return !Unreachable(err) && strings.Contains(err.Error(), "503") }},
		{"no Patience", "briard-agent", []string{"cut"}, 0, []string{""}, Unreachable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			url, ranges := c.flaky(tc.artifact, tc.steps...)
			waits := 0
			f := &Fetcher{BaseURL: url, Chain: ChainBriard, Platform: PlatformHost, Keyring: c.kr, Patience: tc.patience,
				Logf: func(format string, a ...any) {
					if strings.Contains(format, "waiting for the network") {
						waits++
					}
				}}
			dest := stagedFresh(t)
			err := f.FetchVerified(context.Background(), TargetLatest, dest)
			if tc.ranges != nil && !slices.Equal(ranges(), tc.ranges) {
				t.Errorf("asked for ranges %q, want %q", ranges(), tc.ranges)
			}
			if tc.fails != nil {
				if err == nil || !tc.fails(err) {
					t.Fatalf("err = %v", err)
				}
				if _, serr := os.Stat(dest); serr == nil {
					t.Error("a failed fetch left a staging dir")
				}
				if tc.ranges == nil && len(ranges()) < 5 {
					t.Errorf("gave up after %d tries", len(ranges()))
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got, err := os.ReadFile(filepath.Join(dest, "briard-agent")); err != nil || !bytes.Equal(got, agent) {
				t.Errorf("the file is not the release's (%d bytes, %v)", len(got), err)
			}
			if waits != len(ranges())-1 {
				t.Errorf("%d waits said for %d tries", waits, len(ranges()))
			}
		})
	}
}

// A cancelled fetch stops waiting at once: Ctrl-C ends an install that has lost the network.
func TestACancelledFetchDoesNotWait(t *testing.T) {
	c := newChannel(t, []Entry{{Name: "briard-agent", SHA256: sha(nil)}}, map[string][]byte{"briard-agent": nil})
	url, _ := c.flaky(ManifestName, "drop forever")
	ctx, cancel := context.WithCancel(context.Background())
	f := &Fetcher{BaseURL: url, Chain: ChainBriard, Platform: PlatformHost, Keyring: c.kr, Patience: time.Hour,
		Logf: func(string, ...any) { cancel() }}
	done := make(chan error, 1)
	go func() { _, _, err := f.Manifest(ctx, TargetLatest); done <- err }()
	select {
	case err := <-done:
		if err == nil {
			t.Error("a cancelled fetch returned a manifest")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("still waiting after the cancel")
	}
}

// A download that gives up says what inspected its connection, when something did: by the
// certificate's authority, or by HTTP/1.1 under an authority the channel does use.
func TestUnreachableSaysWhatInspects(t *testing.T) {
	agent := bytes.Repeat([]byte("0123456789abcdef"), 4096)
	c := newChannel(t, []Entry{{Name: "briard-agent", SHA256: sha(agent), Size: int64(len(agent)), Mode: 0o755}},
		map[string][]byte{"briard-agent": agent})
	const plain = "could not reach get.briard.io. Check this computer's internet connection, then run the installer again"
	for _, tc := range []struct {
		name, host, issuer string
		http2, whole       bool
		want               string // NotReached's, or "" for a fetch that works
	}{
		{"an unknown authority", "get.briard.io", "Avast Software", true, false,
			`could not finish the download from get.briard.io: the connection was secured by a certificate from "Avast Software", as security software that inspects web traffic does. Please pause its web scanning, then run the installer again`},
		{"HTTP/1.1 under a known one", "get.briard.io", "Google Trust Services", false, false,
			"could not finish the download from get.briard.io: something inspects this computer's web traffic, as security software does. Please pause its web scanning, then run the installer again"},
		{"nothing in between", "get.briard.io", "Google Trust Services", true, false, plain},
		{"another channel", "mirror.example", "Avast Software", false, false, strings.Replace(plain, "get.briard.io", "mirror.example", 1)},
		{"an unknown authority, and the download works", "get.briard.io", "Avast Software", false, true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &Fetcher{BaseURL: "https://" + tc.host, Chain: ChainBriard, Platform: PlatformHost, Keyring: c.kr,
				Client: c.secured(tc.host, tc.issuer, tc.http2, tc.whole), Patience: 200 * time.Millisecond}
			var logged strings.Builder
			f.Logf = func(format string, a ...any) { fmt.Fprintf(&logged, format+"\n", a...) }
			err := f.FetchVerified(context.Background(), TargetLatest, stagedFresh(t))
			if tc.want == "" {
				if err != nil || strings.Contains(logged.String(), PauseScanning) {
					t.Fatalf("err %v, logged %q", err, logged.String())
				}
				return
			}
			if !Unreachable(err) {
				t.Fatalf("err = %v, want an Unreachable one", err)
			}
			if got := NotReached(err, f.BaseURL, "the installer").Error(); got != tc.want {
				t.Errorf("a person is told\n%s\nwant\n%s", got, tc.want)
			}
			if hinted := !strings.HasPrefix(tc.want, "could not reach"); strings.Contains(err.Error(), PauseScanning) != hinted {
				t.Errorf("the log's words are %q", err)
			}
		})
	}
}

// secured serves the channel over TLS as host, under an authority named issuer, and returns a client
// that reaches it there. Unless whole, every body of the agent is cut half way.
func (c *channel) secured(host, issuer string, http2, whole bool) *http.Client {
	c.t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		c.t.Fatal(err)
	}
	mint := func(tmpl, parent *x509.Certificate) *x509.Certificate {
		tmpl.NotBefore, tmpl.NotAfter = time.Now().Add(-time.Hour), time.Now().Add(time.Hour)
		der, err := x509.CreateCertificate(rand.Reader, tmpl, parent, pub, priv)
		if err != nil {
			c.t.Fatal(err)
		}
		cert, err := x509.ParseCertificate(der)
		if err != nil {
			c.t.Fatal(err)
		}
		return cert
	}
	root := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{Organization: []string{issuer}, CommonName: "CA"},
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	root = mint(root, root)
	leaf := mint(&x509.Certificate{SerialNumber: big.NewInt(2), DNSNames: []string{host}}, root)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, ok := c.bodies[strings.TrimPrefix(r.URL.Path, "/")]
		if !ok {
			http.NotFound(w, r)
			return
		}
		if whole || filepath.Base(r.URL.Path) != "briard-agent" {
			w.Write(b)
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(b)))
		w.Write(b[:len(b)/2])
		w.(http.Flusher).Flush()
		panic(http.ErrAbortHandler)
	}))
	srv.EnableHTTP2 = http2
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{leaf.Raw}, PrivateKey: priv}}}
	srv.StartTLS()
	c.t.Cleanup(srv.Close)
	roots := x509.NewCertPool()
	roots.AddCert(root)
	return &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots}, ForceAttemptHTTP2: true,
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
		}}}
}
