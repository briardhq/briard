package host

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"briard.io/agent/platform"
)

// storeRig serves an empty folder through the store to this process, recording every path given the folder's owner. The owner step is this OS's real one,
// so an OS whose step fails every write fails every store test here.
func storeRig(t *testing.T) (*backupStore, *httptest.Server, map[string]bool) {
	t.Helper()
	var mu sync.Mutex
	owned := map[string]bool{}
	s := &backupStore{dir: t.TempDir(), key: rigKey, own: func(dir, p string) error {
		mu.Lock()
		owned[p] = true
		mu.Unlock()
		return platform.ChownLike(dir, p)
	}}
	return s, serveRig(t, s), owned
}

func rigKey() (string, error) { return "pw", nil }

// serveRig serves the store at a URL that carries its password, as the guest is given it.
func serveRig(t *testing.T, s *backupStore) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	srv.URL = strings.Replace(srv.URL, "http://", "http://"+backupStoreUser+":pw@", 1)
	return srv
}

// restic runs the real client against the store, deliberately not skipped when missing: the dev
// shell carries it, and a test that passes by not running proves nothing.
func restic(t *testing.T, url string, args ...string) string {
	t.Helper()
	bin, err := exec.LookPath("restic")
	if err != nil {
		t.Fatalf("restic is not on PATH (it is in the dev shell): %v", err)
	}
	cmd := exec.Command(bin, append([]string{"--repo", "rest:" + url + "/", "--no-cache", "--quiet"}, args...)...)
	cmd.Env = append(os.Environ(), "RESTIC_PASSWORD=correct horse")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("restic %v: %v\n%s", args, err, out)
	}
	return string(out)
}

// restoredAt is where restic restores a snapshot of src under target: the path below it on Linux,
// and on Windows the drive letter as a directory (C:\x restores to target\C\x).
func restoredAt(target, src string) string {
	vol := filepath.VolumeName(src)
	return filepath.Join(target, strings.TrimSuffix(vol, ":"), src[len(vol):])
}

// jsonString is s as it appears inside restic's JSON: a Windows path's backslashes doubled.
func jsonString(t *testing.T, s string) string {
	t.Helper()
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Trim(string(b), `"`)
}

// TestRealResticRoundTripsThroughTheStore: init, two backups, a full data check, forget + prune
// (deletes), and a restore that matches -- the protocol as restic itself speaks it, v2 listings
// and Range reads included. And every file it left in the folder was given the folder's owner.
func TestRealResticRoundTripsThroughTheStore(t *testing.T) {
	s, srv, owned := storeRig(t)
	src := t.TempDir()
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(src, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("a", strings.Repeat("first ", 100000))
	write("b", "small")

	restic(t, srv.URL, "init")
	restic(t, srv.URL, "backup", "--host", "briard", src)
	write("b", "changed")
	restic(t, srv.URL, "backup", "--host", "briard", src)
	restic(t, srv.URL, "check", "--read-data")
	restic(t, srv.URL, "forget", "--keep-last", "1", "--prune")
	if n := strings.Count(restic(t, srv.URL, "snapshots", "--json"), `"id"`); n != 1 {
		t.Fatalf("%d snapshots after forget --keep-last 1, want 1", n)
	}
	dst := t.TempDir()
	restic(t, srv.URL, "restore", "latest", "--target", dst)
	for name, want := range map[string]string{"a": strings.Repeat("first ", 100000), "b": "changed"} {
		got, err := os.ReadFile(filepath.Join(restoredAt(dst, src), name))
		if err != nil || string(got) != want {
			t.Fatalf("restored %s: %v (%d bytes, want %d)", name, err, len(got), len(want))
		}
	}

	// The exit guarantee: the folder is a standard repository on its own, no briard serving it.
	cmd := exec.Command("restic", "--repo", s.dir, "--no-cache", "--quiet", "check", "--read-data")
	cmd.Env = append(os.Environ(), "RESTIC_PASSWORD=correct horse")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("the folder does not open as a plain restic repository: %v\n%s", err, out)
	}

	// Every object restic left is a file the folder's owner was given, under the name it landed
	// with; so is every directory. Temps are given it before their rename, so the final name is
	// what must be checked: the rename carries the owner, and a temp left behind is a leak.
	var objects int
	err := filepath.WalkDir(s.dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || p == s.dir {
			return err
		}
		if strings.HasPrefix(d.Name(), ".tmp-") {
			t.Errorf("a temp was left behind: %s", p)
		}
		if d.IsDir() && !owned[p] {
			t.Errorf("directory %s was not given the folder's owner", p)
		}
		if !d.IsDir() {
			objects++
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if objects == 0 {
		t.Fatal("restic left nothing in the folder")
	}
	var temps int
	for p := range owned {
		if strings.HasPrefix(filepath.Base(p), ".tmp-") {
			temps++
		}
	}
	if temps < objects {
		t.Errorf("%d files written but only %d given the folder's owner before landing", objects, temps)
	}
}

// TestTheStoreAnswersOnlyTheGuest: any other source is refused before anything is read or written.
func TestTheStoreAnswersOnlyTheGuest(t *testing.T) {
	s, srv, _ := storeRig(t)
	for _, tc := range []struct {
		with string
		key  func() (string, error)
		want int
	}{
		{"", rigKey, http.StatusUnauthorized},
		{"briard:other@", rigKey, http.StatusUnauthorized},
		{"briard:@", func() (string, error) { return "", nil }, http.StatusUnauthorized}, // a store with no password lets nobody in
		{"briard:pw@", func() (string, error) { return "", errors.New("unreadable") }, http.StatusServiceUnavailable},
	} {
		s.key = tc.key
		resp, err := http.Post(strings.Replace(srv.URL, "briard:pw@", tc.with, 1)+"/?create=true", "", nil)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != tc.want {
			t.Fatalf("status %d for %q, want %d", resp.StatusCode, tc.with, tc.want)
		}
	}
	if entries, _ := os.ReadDir(s.dir); len(entries) != 0 {
		t.Fatalf("a stranger's request wrote %v", entries)
	}
}

// TestTheStoreNeverCreatesTheFolder: a missing folder may be an unmounted disk; the store says so
// and writes nothing where it was.
func TestTheStoreNeverCreatesTheFolder(t *testing.T) {
	s, srv, _ := storeRig(t)
	s.dir = filepath.Join(s.dir, "unmounted")
	resp, err := http.Post(srv.URL+"/?create=true", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("status %d for a missing folder, want 503", resp.StatusCode)
	}
	if _, err := os.Stat(s.dir); err == nil {
		t.Fatal("the store created the missing folder")
	}
}

// TestTheStoreRefusesNamesAndOverwrites: a name that is not a hash never becomes a path, and an
// object that exists is never replaced.
func TestTheStoreRefusesNamesAndOverwrites(t *testing.T) {
	_, srv, _ := storeRig(t)
	post := func(path, body string) int {
		resp, err := http.Post(srv.URL+path, "application/octet-stream", bytes.NewBufferString(body))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if c := post("/?create=true", ""); c != http.StatusOK {
		t.Fatalf("create: %d", c)
	}
	for _, p := range []string{"/keys/..%2f..%2fetc", "/keys/ABC", "/keys/" + strings.Repeat("a", 63), "/other/" + strings.Repeat("a", 64)} {
		if c := post(p, "x"); c != http.StatusBadRequest && c != http.StatusNotFound {
			t.Errorf("POST %s: %d, want a refusal", p, c)
		}
	}
	name := "/snapshots/" + strings.Repeat("ab", 32)
	if c := post(name, "one"); c != http.StatusOK {
		t.Fatalf("first write: %d", c)
	}
	if c := post(name, "two"); c != http.StatusForbidden {
		t.Fatalf("overwrite: %d, want 403", c)
	}
	resp, err := http.Get(srv.URL + name)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var got bytes.Buffer
	got.ReadFrom(resp.Body)
	if got.String() != "one" {
		t.Fatalf("object holds %q after a refused overwrite", got.String())
	}
}

// TestTheStoreListsInTheVersionAsked: v2 (what restic asks for) carries each object's size, so
// restic does not HEAD every file; v1 is the bare names.
func TestTheStoreListsInTheVersionAsked(t *testing.T) {
	_, srv, _ := storeRig(t)
	for _, p := range []string{"/?create=true", "/keys/" + strings.Repeat("cd", 32)} {
		resp, err := http.Post(srv.URL+p, "", bytes.NewBufferString("12345"))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
	}
	get := func(accept string) (string, string) {
		req, _ := http.NewRequest(http.MethodGet, srv.URL+"/keys/", nil)
		req.Header.Set("Accept", accept)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var b bytes.Buffer
		b.ReadFrom(resp.Body)
		return resp.Header.Get("Content-Type"), strings.TrimSpace(b.String())
	}
	if ct, body := get(resticV2); ct != resticV2 || body != `[{"name":"`+strings.Repeat("cd", 32)+`","size":5}]` {
		t.Errorf("v2: %s %s", ct, body)
	}
	if ct, body := get(""); ct != "application/vnd.x.restic.rest.v1" || body != `["`+strings.Repeat("cd", 32)+`"]` {
		t.Errorf("v1: %s %s", ct, body)
	}
}

// A repository the store creates carries a README.txt that says what the folder is and how to
// restore it without Briard; a household's own copy is never replaced.
func TestTheStoreLeavesAReadme(t *testing.T) {
	s, srv, owned := storeRig(t)
	resp, err := http.Post(srv.URL+"/?create=true", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	readme := filepath.Join(s.dir, "README.txt")
	b, err := os.ReadFile(readme)
	if err != nil || !strings.Contains(string(b), "restore latest --tag data ") || !strings.Contains(string(b), "restore latest --tag files ") || !strings.Contains(string(b), "recovery key") {
		t.Fatalf("README.txt: %v\n%s", err, b)
	}
	// Written as every object is -- a temp beside it, given the owner, renamed -- so a temp in the
	// folder's own root is what was given the owner before it became the README.
	rootTemp := false
	for p := range owned {
		rootTemp = rootTemp || (filepath.Dir(p) == s.dir && strings.HasPrefix(filepath.Base(p), ".tmp-"))
	}
	if !rootTemp {
		t.Error("the README was not given the folder's owner")
	}
	if err := os.WriteFile(readme, []byte("ours"), 0o644); err != nil {
		t.Fatal(err)
	}
	resp, _ = http.Post(srv.URL+"/?create=true", "", nil)
	resp.Body.Close()
	if b, _ := os.ReadFile(readme); string(b) != "ours" {
		t.Fatal("the household's README was replaced")
	}
}

// Turned off, the store refuses everything and writes nothing.
func TestTheStoreAnswersNothingWhileTheBackupIsOff(t *testing.T) {
	s, srv, _ := storeRig(t)
	dir := s.dir
	s.folder = func() string { return "" }
	resp, err := http.Post(srv.URL+"/?create=true", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	// Said as off, not as a missing folder: the run's report carries this, and "the folder is not
	// there" would send the household looking for a disk.
	if resp.StatusCode != http.StatusServiceUnavailable || !strings.Contains(string(body), "turned off") {
		t.Fatalf("status %d %q while off, want 503 saying it is off", resp.StatusCode, body)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Fatalf("the store wrote %v while off", entries)
	}
}

// A move with the real client: an empty new folder starts a repository under the same key (the
// guest's run does `cat config`, then `init`) while the old keeps its snapshots untouched; a
// folder the household moved the repository into is simply continued.
func TestRealResticMovesByStartingFreshOrContinuing(t *testing.T) {
	// The folder moves under a server that is already answering, so what names it is read
	// and written atomically: the server's goroutines and the test share it.
	var folder atomic.Pointer[string]
	old := t.TempDir()
	folder.Store(&old)
	srv := serveRig(t, &backupStore{folder: func() string { return *folder.Load() }, key: rigKey, own: platform.ChownLike})
	src := t.TempDir()
	if err := os.WriteFile(filepath.Join(src, "a"), []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}
	restic(t, srv.URL, "init")
	restic(t, srv.URL, "backup", "--host", "briard", src)

	fresh := t.TempDir()
	folder.Store(&fresh)
	cmd := exec.Command("restic", "--repo", "rest:"+srv.URL+"/", "--no-cache", "cat", "config")
	cmd.Env = append(os.Environ(), "RESTIC_PASSWORD=correct horse")
	if err := cmd.Run(); err == nil {
		t.Fatal("an empty folder opened as a repository")
	}
	restic(t, srv.URL, "init")
	restic(t, srv.URL, "backup", "--host", "briard", src)
	count := func(dir string) int {
		c := exec.Command("restic", "--repo", dir, "--no-cache", "snapshots", "--json")
		c.Env = append(os.Environ(), "RESTIC_PASSWORD=correct horse")
		out, err := c.Output()
		if err != nil {
			t.Fatalf("%s: %v", dir, err)
		}
		return strings.Count(string(out), `"id"`)
	}
	if count(fresh) != 1 || count(old) != 1 {
		t.Fatalf("fresh %d, old %d snapshots; want 1 and 1", count(fresh), count(old))
	}

	carried := filepath.Join(t.TempDir(), "moved")
	if err := os.CopyFS(carried, os.DirFS(old)); err != nil {
		t.Fatalf("move the repository: %v", err)
	}
	folder.Store(&carried)
	restic(t, srv.URL, "cat", "config")
	restic(t, srv.URL, "backup", "--host", "briard", src)
	if count(carried) != 2 {
		t.Fatalf("the moved repository has %d snapshots, want its 1 plus tonight's", count(carried))
	}
}

// The candidate root, against real restic: a repository served under /candidate/ reads as it does
// at the root, nothing in it can be written or deleted, nothing but restic's paths is answered,
// and nothing at all while no candidate is set.
func TestTheCandidateRootIsReadOnly(t *testing.T) {
	s, srv, _ := storeRig(t)
	src := t.TempDir()
	if err := os.WriteFile(filepath.Join(src, "a"), []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	restic(t, srv.URL, "init")
	restic(t, srv.URL, "backup", src)
	if err := os.WriteFile(filepath.Join(s.dir, "notes.txt"), []byte("mine"), 0o600); err != nil {
		t.Fatal(err)
	}
	repo := s.dir
	var candidate atomic.Pointer[string] // set while the server answers, so read and written atomically
	none := ""
	candidate.Store(&none)
	c := &backupStore{folder: func() string { return "" }, candidate: func() string { return *candidate.Load() }, key: rigKey, own: platform.ChownLike}
	csrv := serveRig(t, c)
	status := func(method, path string) int {
		req, _ := http.NewRequest(method, csrv.URL+path, strings.NewReader("x"))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if got := status("GET", "/candidate/config"); got != http.StatusNotFound {
		t.Errorf("no candidate set: GET config = %d, want 404", got)
	}
	candidate.Store(&repo)
	if out := restic(t, csrv.URL+"/candidate", "--no-lock", "snapshots", "--json"); !strings.Contains(out, jsonString(t, src)) {
		t.Errorf("the candidate's snapshots do not read: %s", out)
	}
	keys, _ := os.ReadDir(filepath.Join(repo, "keys"))
	name := keys[0].Name()
	for _, tc := range []struct {
		method, path string
		want         int
	}{
		{"POST", "/candidate/keys/" + strings.Repeat("a", 64), http.StatusMethodNotAllowed},
		{"DELETE", "/candidate/keys/" + name, http.StatusMethodNotAllowed},
		{"POST", "/candidate/?create=true", http.StatusMethodNotAllowed},
		{"GET", "/candidate/notes.txt", http.StatusNotFound},
		{"GET", "/candidate/keys/" + name, http.StatusOK},
		{"GET", "/config", http.StatusServiceUnavailable}, // the live root, off in this store
	} {
		if got := status(tc.method, tc.path); got != tc.want {
			t.Errorf("%s %s = %d, want %d", tc.method, tc.path, got, tc.want)
		}
	}
	if _, err := os.Stat(filepath.Join(repo, "keys", name)); err != nil {
		t.Errorf("the key is gone: %v", err)
	}
	if entries, _ := os.ReadDir(filepath.Join(repo, "locks")); len(entries) != 0 {
		t.Errorf("reading the candidate left locks: %v", entries)
	}
}
