package audiobookshelf

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"briard.io/shared/manifest"
)

// fake is an Audiobookshelf as its API shows it: no user until /init, one root after, a
// password, the API keys it took, its sign-in settings and libraries, and every request it got.
type fake struct {
	t                  *testing.T
	root, password     string
	keys               []string
	settings           map[string]any
	libraries, got     []string
	limited            bool
	patched            []map[string]any
	files              map[string]string // briard's files in its data, as the container's shell reads them
	shellDown          bool
	token, lastKeyMade string
}

func newFake(t *testing.T) (*fake, Accounts) {
	f := &fake{t: t, settings: map[string]any{methods: []any{"local"}, "authOpenIDAutoLaunch": false}, files: map[string]string{}, token: "an-access-token"}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	n := 0
	return f, Accounts{Base: srv.URL, In: f.shell, Words: func() (string, error) { n++; return fmt.Sprintf("three kept words %d", n), nil }}
}

// shell is the two commands briard runs in the container: read a file that may not be there,
// and write one from stdin.
func (f *fake) shell(_ context.Context, stdin string, args ...string) ([]byte, error) {
	if f.shellDown {
		return nil, errors.New("the container is not running")
	}
	path := args[len(args)-1]
	if strings.Contains(args[2], "cat >") {
		f.files[path] = stdin
		return nil, nil
	}
	return []byte(f.files[path]), nil
}

func (f *fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.got = append(f.got, r.Method+" "+r.URL.Path)
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	bearer := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	authed := bearer != "" && (bearer == f.token || slices.Contains(f.keys, bearer))
	answer := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	switch {
	case r.URL.Path == "/status":
		answer(map[string]any{"isInit": f.root != ""})
	case r.URL.Path == "/init":
		if f.root != "" {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		nr := body["newRoot"].(map[string]any)
		f.root, f.password = nr["username"].(string), nr["password"].(string)
	case r.URL.Path == "/login":
		switch {
		case f.limited:
			w.WriteHeader(http.StatusTooManyRequests)
		case body["username"] != f.root || body["password"] != f.password:
			w.WriteHeader(http.StatusUnauthorized)
		default:
			answer(map[string]any{"user": map[string]any{"id": "root-id", "accessToken": f.token}})
		}
	case !authed:
		w.WriteHeader(http.StatusUnauthorized)
	case r.URL.Path == "/api/api-keys":
		f.lastKeyMade = fmt.Sprintf("key-%d", len(f.keys)+1)
		f.keys = append(f.keys, f.lastKeyMade)
		answer(map[string]any{"apiKey": map[string]any{"apiKey": f.lastKeyMade, "name": body["name"]}})
	case r.URL.Path == "/api/users":
		answer(map[string]any{"users": []map[string]any{{"id": "guest-id", "username": "a-guest", "type": "guest"}, {"id": "root-id", "username": f.root, "type": "root"}}})
	case r.URL.Path == "/api/users/root-id" && r.Method == http.MethodPatch:
		f.password = body["password"].(string)
		answer(map[string]any{})
	case r.URL.Path == "/api/auth-settings" && r.Method == http.MethodGet:
		answer(f.settings)
	case r.URL.Path == "/api/auth-settings" && r.Method == http.MethodPatch:
		f.patched = append(f.patched, body)
		for k, v := range body {
			f.settings[k] = v
		}
		answer(map[string]any{"updated": true})
	case r.URL.Path == "/api/libraries":
		f.libraries = append(f.libraries, fmt.Sprintf("%s %s %v", body["name"], body["mediaType"], body["folders"]))
		answer(map[string]any{})
	default:
		f.t.Errorf("Audiobookshelf was asked %s %s, which briard should not ask", r.Method, r.URL.Path)
		http.NotFound(w, r)
	}
}

// asked counts the requests to a path.
func (f *fake) asked(what string) int {
	n := 0
	for _, g := range f.got {
		if g == what {
			n++
		}
	}
	return n
}

var provider = Provider{
	Issuer: "https://briard.local/oidc/audiobookshelf", Authorize: "http://briard.local/oidc/audiobookshelf/authorize",
	Token: "http://host.containers.internal/oidc/audiobookshelf/token", Userinfo: "http://host.containers.internal/oidc/audiobookshelf/userinfo",
	Keys: "http://host.containers.internal/oidc/audiobookshelf/jwks", Client: Name, Secret: "the-boot's-secret",
}

// A fresh Audiobookshelf is set up at the first check: the first user under the user's own name
// with words briard keeps, briard's key, a library over each folder, and the provider written in
// two steps, the method off and then on. The second check finds all of it and writes nothing.
func TestAFreshAudiobookshelfIsMadeReadyOnce(t *testing.T) {
	f, m := newFake(t)
	admin, err := m.Ready(context.Background(), "kostas", provider)
	if err != nil || admin != "kostas" {
		t.Fatalf("Ready = %q, %v", admin, err)
	}
	if f.root != "kostas" || f.password != "three kept words 1" || f.files[wordsFile] != f.password {
		t.Errorf("the first user is %q with %q, kept %q; want the user's name and the kept words", f.root, f.password, f.files[wordsFile])
	}
	if len(f.keys) != 1 || f.files[keyFile] != f.keys[0] {
		t.Errorf("keys %v, kept %q: want one, kept", f.keys, f.files[keyFile])
	}
	if want := []string{"Audiobooks book [map[fullPath:/audiobooks]]", "Podcasts podcast [map[fullPath:/podcasts]]"}; !slices.Equal(f.libraries, want) {
		t.Errorf("libraries = %v, want %v", f.libraries, want)
	}
	if len(f.patched) != 2 || fmt.Sprint(f.patched[0][methods]) != "[local]" || f.patched[0]["authOpenIDAuthorizationURL"] != provider.Authorize ||
		len(f.patched[1]) != 1 || fmt.Sprint(f.patched[1][methods]) != "[local openid]" {
		t.Fatalf("the settings were written as %v; want the values with the method off, then the method on alone", f.patched)
	}
	for k, want := range map[string]any{
		"authOpenIDClientSecret": provider.Secret, "authOpenIDTokenURL": provider.Token, "authOpenIDAutoLaunch": false,
		"authOpenIDAutoRegister": false, "authOpenIDMatchExistingBy": "username", "authOpenIDSubfolderForRedirectURLs": "",
	} {
		if f.settings[k] != want {
			t.Errorf("setting %s = %v, want %v", k, f.settings[k], want)
		}
	}

	before := len(f.got)
	if admin, err := m.Ready(context.Background(), "kostas", provider); err != nil || admin != "kostas" {
		t.Fatalf("the second Ready = %q, %v", admin, err)
	}
	if got := f.got[before:]; !slices.Equal(got, []string{"GET /status", "GET /api/users", "GET /api/auth-settings"}) {
		t.Errorf("a ready Audiobookshelf was asked %v; want three reads and no sign-in", got)
	}
}

// The settings follow the provider: a new authorize address, or a new boot's secret, is written,
// again off and then on. And the admin is whoever Audiobookshelf says, after a rename inside it.
func TestTheSettingsAndTheAdminAreReadAtEveryCheck(t *testing.T) {
	f, m := newFake(t)
	if _, err := m.Ready(context.Background(), "kostas", provider); err != nil {
		t.Fatal(err)
	}
	f.patched = nil
	moved := provider
	moved.Authorize = "https://brave-elf.briard.casa/oidc/audiobookshelf/authorize"
	f.root = "renamed-inside"
	admin, err := m.Ready(context.Background(), "kostas", moved)
	if err != nil || admin != "renamed-inside" {
		t.Fatalf("Ready = %q, %v; want the name Audiobookshelf's own list gives", admin, err)
	}
	if len(f.patched) != 2 || fmt.Sprint(f.patched[0][methods]) != "[local]" || f.settings["authOpenIDAuthorizationURL"] != moved.Authorize || fmt.Sprint(f.settings[methods]) != "[local openid]" {
		t.Errorf("a moved authorize address was written as %v", f.patched)
	}
	// Someone turned the provider off inside it: on again.
	f.patched, f.settings[methods] = nil, []any{"local"}
	if _, err := m.Ready(context.Background(), "kostas", moved); err != nil || len(f.patched) != 2 {
		t.Errorf("a method turned off inside it: %v, %d writes; want it on again", err, len(f.patched))
	}
}

// A key Audiobookshelf no longer takes is replaced by signing in with the kept words, once. When
// those no longer sign in either, briard says so and makes nothing: never a second first user.
func TestALostKeyIsMadeAgainFromTheKeptWords(t *testing.T) {
	f, m := newFake(t)
	if _, err := m.Ready(context.Background(), "kostas", provider); err != nil {
		t.Fatal(err)
	}
	f.keys = nil // deleted inside Audiobookshelf
	if _, err := m.Ready(context.Background(), "kostas", provider); err != nil {
		t.Fatalf("Ready after the key was deleted: %v", err)
	}
	if len(f.keys) != 1 || f.files[keyFile] != f.keys[0] || f.asked("POST /login") != 2 || f.asked("POST /init") != 1 {
		t.Errorf("keys %v, kept %q, %d sign-ins, %d inits; want a new key kept from one more sign-in", f.keys, f.files[keyFile], f.asked("POST /login"), f.asked("POST /init"))
	}

	f.keys, f.password = nil, "changed inside"
	_, err := m.Ready(context.Background(), "kostas", provider)
	if err == nil || !strings.Contains(err.Error(), "undo Audiobookshelf") || f.asked("POST /init") != 1 {
		t.Errorf("with no key and no words that sign in: %v, %d inits; want a refusal that names the way out", err, f.asked("POST /init"))
	}

	// A container that cannot be asked is not an Audiobookshelf with no key.
	f.shellDown = true
	before := len(f.got)
	if _, err := m.Ready(context.Background(), "kostas", provider); err == nil || strings.Contains(err.Error(), "undo") || !strings.Contains(err.Error(), "the container is not running") || f.asked("POST /init") != 1 || len(f.got)-before != 1 {
		t.Errorf("with the container down: %v, asked %v; want the container's own error after the status alone, and no advice to undo", err, f.got[before:])
	}
}

// "On your phone" shows the admin's username and the kept words while they sign in, a button
// when they do not, and new words after the button.
func TestThePhonesPassword(t *testing.T) {
	f, m := newFake(t)
	ctx := context.Background()
	user, pw, err := m.SignIn(ctx, "kostas", false)
	if err != nil || user != "kostas" || pw != "three kept words 1" {
		t.Fatalf("SignIn on a fresh Audiobookshelf = %q %q, %v; want it set up and its words", user, pw, err)
	}
	f.password = "changed inside"
	if user, pw, err := m.SignIn(ctx, "kostas", false); err != nil || user != "kostas" || pw != "" {
		t.Errorf("after a password change inside it = %q %q, %v; want no password and no error", user, pw, err)
	}
	user, pw, err = m.SignIn(ctx, "kostas", true)
	if err != nil || user != "kostas" || pw != "three kept words 2" || f.password != pw || f.files[wordsFile] != pw {
		t.Errorf("New password = %q %q, %v; set %q, kept %q", user, pw, err, f.password, f.files[wordsFile])
	}
	f.limited = true
	if _, _, err := m.SignIn(ctx, "kostas", false); !errors.Is(err, ErrLimited) {
		t.Errorf("while Audiobookshelf limits sign-ins: %v, want ErrLimited", err)
	}
	// A password the household set, with no words of briard's kept: theirs, until the button.
	f.limited = false
	delete(f.files, wordsFile)
	if _, pw, err := m.SignIn(ctx, "kostas", false); err != nil || pw != "" {
		t.Errorf("with no words kept = %q, %v; want none", pw, err)
	}
}

type prepRig struct {
	files map[string]string
	ran   []string
}

func (p *prepRig) Run(_ context.Context, name string, args ...string) ([]byte, error) {
	p.ran = append(p.ran, name+" "+strings.Join(args, " "))
	if name == "mv" {
		p.files[args[2]] = p.files[args[1]]
		delete(p.files, args[1])
	}
	return nil, nil
}
func (p *prepRig) WriteFile(path string, data []byte) error { p.files[path] = string(data); return nil }
func (p *prepRig) ReadFile(path string) ([]byte, error) {
	if v, ok := p.files[path]; ok {
		return []byte(v), nil
	}
	return nil, errors.New("no such file")
}

// The client's secret is the boot's: minted once, readable by root alone, and kept at the next
// converge, because the dashboard has told a running Audiobookshelf its value.
func TestPrepareKeepsTheBootsSecret(t *testing.T) {
	p := &prepRig{files: map[string]string{}}
	m := manifest.Manifest{Name: Name}
	if err := Prepare(context.Background(), p, m); err != nil {
		t.Fatal(err)
	}
	first := p.files[SecretPath]
	if len(first) != 64 || !slices.Contains(p.ran, "chmod 0400 "+SecretPath+".new") {
		t.Fatalf("secret %q, ran %v; want 32 bytes in hex, 0400", first, p.ran)
	}
	if err := Prepare(context.Background(), p, m); err != nil || p.files[SecretPath] != first {
		t.Errorf("a second Prepare: %v, secret changed = %v", err, p.files[SecretPath] != first)
	}
	if err := Prepare(context.Background(), p, manifest.Manifest{Name: "another"}); err != nil {
		t.Errorf("another app's manifest: %v", err)
	}
}
