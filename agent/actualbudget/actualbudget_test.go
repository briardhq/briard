package actualbudget

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"briard.io/shared/manifest"
)

func budget() manifest.Manifest {
	return manifest.Manifest{Name: Name, Containers: []manifest.Container{{Name: Container, Primary: true, Port: 5006, HealthPath: "/health"}}}
}

// fake records every command and every write, and models `mv`, because the rename is a property
// under test: a caller that forgot it would leave the settings at the .new path.
type fake struct {
	files map[string]string
	runs  []string
}

func (f *fake) Run(_ context.Context, name string, args ...string) ([]byte, error) {
	f.runs = append(f.runs, strings.Join(append([]string{name}, args...), " "))
	if name == "mv" && len(args) == 3 && args[0] == "-f" {
		if v, ok := f.files[args[1]]; ok {
			delete(f.files, args[1])
			f.files[args[2]] = v
		}
	}
	return nil, nil
}

func (f *fake) WriteFile(path string, data []byte) error {
	if f.files == nil {
		f.files = map[string]string{}
	}
	f.files[path] = string(data)
	return nil
}

// Prepare writes the settings at their final path: the header sign-in and no other, trusted from
// the one address it is given and nothing wider, and the data where the entry mounts it.
func TestPrepareTrustsTheOneAddressForTheHeaderAlone(t *testing.T) {
	f := &fake{}
	if err := Prepare(context.Background(), f, budget(), "10.89.7.1"); err != nil {
		t.Fatal(err)
	}
	raw, ok := f.files[ConfigPath]
	if !ok || len(f.files) != 1 {
		t.Fatalf("the settings are not (only) at %s: %v", ConfigPath, f.files)
	}
	var conf struct {
		LoginMethod         string   `json:"loginMethod"`
		AllowedLoginMethods []string `json:"allowedLoginMethods"`
		TrustedAuthProxies  []string `json:"trustedAuthProxies"`
		DataDir             string   `json:"dataDir"`
	}
	if err := json.Unmarshal([]byte(raw), &conf); err != nil {
		t.Fatalf("the settings are not JSON: %v\n%s", err, raw)
	}
	if conf.LoginMethod != "header" || strings.Join(conf.AllowedLoginMethods, ",") != "header" ||
		strings.Join(conf.TrustedAuthProxies, ",") != "10.89.7.1/32" || conf.DataDir != DataMount {
		t.Errorf("the settings are not the header's alone, from the one address: %s", raw)
	}
	if v := Volumes(budget(), budget().Containers[0]); len(v) != 1 || v[0] != ConfigPath+":"+ConfigMount+":ro" {
		t.Errorf("the settings are not bound read-only where Actual reads them: %v", v)
	}
}

// With no address for the reverse proxy there is nothing to trust: refused, so the app is not
// started with a header nobody may send. Another app is not Actual.
func TestPrepareRefusesWithNoAddressAndIgnoresOtherApps(t *testing.T) {
	if err := Prepare(context.Background(), &fake{}, budget(), ""); err == nil {
		t.Fatal("prepared with no address to trust")
	}
	f := &fake{}
	other := manifest.Manifest{Name: "mealie", Containers: []manifest.Container{{Name: "app", Primary: true}}}
	if err := Prepare(context.Background(), f, other, "10.89.7.1"); err != nil || len(f.runs) != 0 {
		t.Fatalf("another app was prepared as Actual: %v %v", err, f.runs)
	}
	if v := Volumes(other, other.Containers[0]); v != nil {
		t.Errorf("another app is given Actual's settings: %v", v)
	}
}

// actual is a fake Actual sync server: its password (its hash, in the real one), its sessions,
// whether the header row is listed, and every request and command it saw.
type actual struct {
	mu        sync.Mutex
	password  string
	header    bool
	sessions  map[string]bool
	calls     []string
	commands  []string
	stdin     []string
	down      bool
	execFails bool
}

func (s *actual) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, r.Method+" "+r.URL.Path)
	if s.down {
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	var body map[string]string
	_ = json.NewDecoder(r.Body).Decode(&body)
	send := func(code int, v any) {
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(v)
	}
	switch r.Method + " " + r.URL.Path {
	case "GET /account/needs-bootstrap":
		send(200, map[string]any{"status": "ok", "data": map[string]any{"bootstrapped": s.password != ""}})
	case "POST /account/bootstrap":
		if s.password != "" || body["password"] == "" {
			send(400, map[string]string{"status": "error", "reason": "already-bootstrapped"})
			return
		}
		s.password = body["password"]
		send(200, map[string]any{"status": "ok", "data": map[string]string{"token": "boot"}})
	case "GET /account/login-methods":
		methods := []map[string]any{{"method": "password", "active": 1, "displayName": "Password"}}
		if s.header {
			methods = []map[string]any{{"method": "password", "active": 0}, {"method": "header", "active": 1}}
		}
		send(200, map[string]any{"status": "ok", "methods": methods})
	case "GET /account/validate":
		if !s.sessions[r.Header.Get("X-Actual-Token")] {
			send(401, map[string]string{"status": "error", "reason": "unauthorized"})
			return
		}
		send(200, map[string]any{"status": "ok", "data": map[string]any{"validated": true}})
	case "POST /account/login":
		if body["loginMethod"] != "header" {
			send(400, map[string]string{"status": "error", "reason": "invalid-login-method"})
			return
		}
		if r.Header.Get(PasswordHeader) != s.password {
			send(400, map[string]string{"status": "error", "reason": "invalid-password"})
			return
		}
		tok := "s" + string(rune('a'+len(s.sessions)))
		s.sessions[tok] = true
		send(200, map[string]any{"status": "ok", "data": map[string]string{"token": tok}})
	default:
		http.NotFound(w, r)
	}
}

// in runs a command "in the container": the header row's script lists the header; the reset
// script sets the password from stdin, as Actual's prompt reads it, and drops every session.
func (s *actual) in(_ context.Context, stdin string, args ...string) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	script := args[len(args)-1]
	s.stdin = append(s.stdin, stdin)
	if s.execFails {
		return []byte("Error: no such container"), errors.New("exit status 125")
	}
	switch script {
	case headerRowScript:
		s.commands = append(s.commands, "header-row")
		s.header = true
	case resetScript:
		s.commands = append(s.commands, "reset")
		pw := strings.Split(stdin, "\r")
		if len(pw) != 3 || pw[0] != pw[1] || pw[2] != "" {
			return []byte("Passwords do not match"), errors.New("exit status 1")
		}
		s.password = pw[0]
		s.sessions = map[string]bool{}
	default:
		s.commands = append(s.commands, "unknown")
	}
	return nil, nil
}

func (s *actual) took(t *testing.T) (calls, commands []string) {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	calls, commands = s.calls, s.commands
	s.calls, s.commands = nil, nil
	return calls, commands
}

func setup(t *testing.T, s *actual) Accounts {
	t.Helper()
	if s.sessions == nil {
		s.sessions = map[string]bool{}
	}
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	return Accounts{Base: srv.URL, In: s.in, Key: filepath.Join(dir, "data", ".server-password"), Session: filepath.Join(dir, "run", "session")}
}

func kept(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("nothing kept at %s: %v", path, err)
	}
	return string(raw)
}

// A fresh Actual is given a password made here and kept first, the header listed as its one way
// in, and a session taken by header; the next check makes nothing: no sign-in, no command.
func TestReadyBootstrapsAFreshActualThenCostsNothing(t *testing.T) {
	s := &actual{}
	a := setup(t, s)
	if err := a.Ready(context.Background()); err != nil {
		t.Fatal(err)
	}
	pw := kept(t, a.Key)
	if len(pw) != 64 || s.password != pw {
		t.Fatalf("Actual was not given the kept password: kept %q, Actual has %q", pw, s.password)
	}
	if fi, _ := os.Stat(a.Key); runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600 { // no Unix modes on Windows
		t.Errorf("the password is readable by others: %v", fi.Mode())
	}
	if !s.header {
		t.Error("the header sign-in is not listed")
	}
	if !s.sessions[kept(t, a.Session)] {
		t.Error("the session kept is not one of Actual's")
	}
	_, cmds := s.took(t)
	if strings.Join(cmds, ",") != "header-row" {
		t.Errorf("commands at the first check: %v", cmds)
	}
	if err := a.Ready(context.Background()); err != nil {
		t.Fatal(err)
	}
	calls, cmds := s.took(t)
	if strings.Join(calls, ",") != "GET /account/needs-bootstrap,GET /account/login-methods,GET /account/validate" || len(cmds) != 0 {
		t.Errorf("a check of a ready Actual did more than look: %v %v", calls, cmds)
	}
	if len(s.sessions) != 1 {
		t.Errorf("checks left %d sessions behind", len(s.sessions))
	}
}

// A password changed inside Actual is set back to the kept one with Actual's own reset, given it
// twice as its prompt reads it, and a session is taken by it again.
func TestReadySetsAChangedPasswordBack(t *testing.T) {
	s := &actual{}
	a := setup(t, s)
	if err := a.Ready(context.Background()); err != nil {
		t.Fatal(err)
	}
	pw := kept(t, a.Key)
	s.mu.Lock()
	s.password, s.sessions = "changed in Actual", map[string]bool{}
	s.mu.Unlock()
	s.took(t)
	if err := a.Ready(context.Background()); err != nil {
		t.Fatal(err)
	}
	_, cmds := s.took(t)
	if strings.Join(cmds, ",") != "reset" || s.password != pw {
		t.Fatalf("the password was not set back: %v, Actual has %q", cmds, s.password)
	}
	if got := s.stdin[len(s.stdin)-1]; got != pw+"\r"+pw+"\r" {
		t.Errorf("the reset was given %q", got)
	}
	if !s.sessions[kept(t, a.Session)] || kept(t, a.Key) != pw {
		t.Error("no session by the kept password after the reset, or the password moved")
	}
}

// A session gone (an undo took it back) is a sign-in by header with the same password, never a
// reset.
func TestReadySignsInAgainWhenTheSessionIsGone(t *testing.T) {
	s := &actual{}
	a := setup(t, s)
	if err := a.Ready(context.Background()); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	s.sessions = map[string]bool{}
	s.mu.Unlock()
	s.took(t)
	if err := a.Ready(context.Background()); err != nil {
		t.Fatal(err)
	}
	calls, cmds := s.took(t)
	if len(cmds) != 0 || calls[len(calls)-1] != "POST /account/login" {
		t.Errorf("a lost session was not a sign-in alone: %v %v", calls, cmds)
	}
}

// An Actual that has a password the kept file does not hold (the file deleted) is given a new one
// kept first, by its reset, never its bootstrap, which it refuses.
func TestReadyResetsAnActualWithNoKeptPassword(t *testing.T) {
	s := &actual{password: "nobody knows", header: true}
	a := setup(t, s)
	if err := a.Ready(context.Background()); err != nil {
		t.Fatal(err)
	}
	calls, cmds := s.took(t)
	if strings.Join(cmds, ",") != "reset" || s.password != kept(t, a.Key) {
		t.Fatalf("Actual was not given the new kept password: %v %v", calls, cmds)
	}
	for _, c := range calls {
		if c == "POST /account/bootstrap" {
			t.Error("a bootstrapped Actual was bootstrapped again")
		}
	}
}

// An Actual not answering yet is starting, said as such, and nothing is made or kept: a password
// is made only once there is an Actual to give it.
func TestReadyWaitsForActual(t *testing.T) {
	s := &actual{down: true}
	a := setup(t, s)
	if err := a.Ready(context.Background()); !errors.Is(err, ErrStarting) {
		t.Fatalf("an Actual not answering is not starting: %v", err)
	}
	if _, err := os.Stat(a.Key); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a password was made with no Actual to give it: %v", err)
	}
}

// A command that cannot run in the container is an error, with what it printed, and the check
// goes no further; the kept password stays for the next check to give again.
func TestReadyFailsWhenTheContainerRefuses(t *testing.T) {
	s := &actual{execFails: true}
	a := setup(t, s)
	err := a.Ready(context.Background())
	if err == nil || !strings.Contains(err.Error(), "no such container") {
		t.Fatalf("a command that failed was not said: %v", err)
	}
	pw := kept(t, a.Key)
	s.mu.Lock()
	s.execFails = false
	s.mu.Unlock()
	if err := a.Ready(context.Background()); err != nil || s.password != pw {
		t.Fatalf("the next check did not finish with the kept password: %v, Actual has %q", err, s.password)
	}
}
