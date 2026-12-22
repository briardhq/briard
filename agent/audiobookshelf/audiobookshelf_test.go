package audiobookshelf

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"briard.io/shared/manifest"
)

// fake is an Audiobookshelf as briard reaches it: its API, which takes a token signed with its
// own secret for its own root and nothing else, and its container, where the reader prints that
// secret and root and the shell keeps briard's words.
type fake struct {
	t                         *testing.T
	rootID, root, password    string
	secret                    string
	live                      string // the secret the running one checks with, when it is no longer the database's
	settings                  map[string]any
	libraries, got            []string
	patched                   []map[string]any
	words                     string
	limited, down, unreadable bool
	reads                     int
}

func newFake(t *testing.T) (*fake, Accounts) {
	f := &fake{t: t, secret: "the-secret-it-was-born-with", settings: map[string]any{methods: []any{"local"}, "authOpenIDAutoLaunch": false}}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	n := 0
	return f, Accounts{Base: srv.URL, In: f.in, Words: func() (string, error) { n++; return fmt.Sprintf("three kept words %d", n), nil }}
}

// in is the container: the database's reader, and the shell's two commands on the words file.
func (f *fake) in(_ context.Context, stdin string, args ...string) ([]byte, error) {
	switch {
	case f.down:
		return nil, errors.New("the container is not running")
	case args[0] == "node":
		f.reads++
		if f.unreadable {
			return nil, errors.New("SQLITE_ERROR: no such table: users")
		}
		return json.Marshal(map[string]string{"secret": f.secret, "id": f.rootID, "username": f.root})
	case args[len(args)-1] != wordsFile:
		return nil, errors.New("another file: " + args[len(args)-1])
	case strings.Contains(args[2], "cat >"):
		f.words = stdin
		return nil, nil
	}
	return []byte(f.words), nil
}

// signedByIt says a bearer is a token signed with the fake's secret for its root, not expired.
func (f *fake) signedByIt(bearer string) bool {
	parts := strings.Split(bearer, ".")
	if len(parts) != 3 || f.rootID == "" {
		return false
	}
	checks := f.secret
	if f.live != "" {
		checks = f.live
	}
	mac := hmac.New(sha256.New, []byte(checks))
	mac.Write([]byte(parts[0] + "." + parts[1]))
	raw, _ := base64.RawURLEncoding.DecodeString(parts[1])
	var c struct {
		UserID, Type string
		Exp          int64
	}
	_ = json.Unmarshal(raw, &c)
	return parts[2] == base64.RawURLEncoding.EncodeToString(mac.Sum(nil)) && c.UserID == f.rootID && c.Type == "access" && c.Exp > time.Now().Unix()
}

func (f *fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.got = append(f.got, r.Method+" "+r.URL.Path)
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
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
		f.rootID, f.root, f.password = "root-id", nr["username"].(string), nr["password"].(string)
	case r.URL.Path == "/login":
		switch {
		case f.limited:
			w.WriteHeader(http.StatusTooManyRequests)
		case body["username"] != f.root || body["password"] != f.password:
			w.WriteHeader(http.StatusUnauthorized)
		default:
			answer(map[string]any{"user": map[string]any{"id": f.rootID}})
		}
	case !f.signedByIt(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")):
		w.WriteHeader(http.StatusUnauthorized)
	case r.URL.Path == "/api/users/"+f.rootID && r.Method == http.MethodPatch:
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
// with words briard keeps, a library over each folder, and the provider written in two steps,
// the method off and then on. The second check finds all of it, signs nobody in and writes
// nothing.
func TestAFreshAudiobookshelfIsMadeReadyOnce(t *testing.T) {
	f, m := newFake(t)
	admin, err := m.Ready(context.Background(), "kostas", provider)
	if err != nil || admin != "kostas" {
		t.Fatalf("Ready = %q, %v", admin, err)
	}
	if f.root != "kostas" || f.password != "three kept words 1" || f.words != f.password {
		t.Errorf("the first user is %q with %q, kept %q; want the user's name and the kept words", f.root, f.password, f.words)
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
	if got := f.got[before:]; !slices.Equal(got, []string{"GET /status", "GET /api/auth-settings"}) || f.asked("POST /login") != 0 {
		t.Errorf("a ready Audiobookshelf was asked %v, %d sign-ins; want two reads and no sign-in ever", got, f.asked("POST /login"))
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
		t.Fatalf("Ready = %q, %v; want the name Audiobookshelf's own database gives", admin, err)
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

// A backup of another Audiobookshelf, applied inside this one, replaces its whole database: another
// admin with a password briard never knew, another signing secret, the provider gone. The next
// check follows it, with no password and no new first user: it acts as that admin, writes the
// provider again and names that account. The words kept for the old admin are shown to nobody.
func TestAnotherAudiobookshelfsDatabaseIsFollowed(t *testing.T) {
	f, m := newFake(t)
	ctx := context.Background()
	if _, err := m.Ready(ctx, "kostas", provider); err != nil {
		t.Fatal(err)
	}
	f.rootID, f.root, f.password, f.secret = "another-id", "old-admin", "a password briard never knew", "another-secret"
	f.settings, f.patched = map[string]any{methods: []any{"local"}}, nil
	admin, err := m.Ready(ctx, "kostas", provider)
	if err != nil || admin != "old-admin" {
		t.Fatalf("Ready after the database was replaced = %q, %v; want its own admin", admin, err)
	}
	if fmt.Sprint(f.settings[methods]) != "[local openid]" || f.settings["authOpenIDAuthorizationURL"] != provider.Authorize || f.asked("POST /init") != 1 || f.asked("POST /login") != 0 {
		t.Errorf("settings %v, %d inits, %d sign-ins; want the provider written again and neither", f.settings[methods], f.asked("POST /init"), f.asked("POST /login"))
	}
	user, pw, err := m.SignIn(ctx, "kostas", false)
	if err != nil || user != "old-admin" || pw != "" || f.password != "a password briard never knew" {
		t.Errorf("SignIn = %q %q, %v, password now %q; want that admin, no password shown and theirs untouched", user, pw, err, f.password)
	}
	if user, pw, err := m.SignIn(ctx, "kostas", true); err != nil || user != "old-admin" || pw == "" || f.password != pw || f.words != pw {
		t.Errorf("New password = %q %q, %v; want new words set on that admin and kept", user, pw, err)
	}
}

// Until an Audiobookshelf that took another database starts again, it checks sessions with the
// secret it started with, and a token signed with its database's is refused. Briard says which
// it is, and neither signs in with a password nor sets anything up.
func TestAnAudiobookshelfThatHasNotRestartedSinceIsSaid(t *testing.T) {
	f, m := newFake(t)
	ctx := context.Background()
	if _, err := m.Ready(ctx, "kostas", provider); err != nil {
		t.Fatal(err)
	}
	f.live, f.rootID, f.root, f.secret = f.secret, "another-id", "old-admin", "another-secret"
	if _, err := m.Ready(ctx, "kostas", provider); !errors.Is(err, ErrStale) {
		t.Errorf("Ready = %v, want ErrStale", err)
	}
	if _, _, err := m.SignIn(ctx, "kostas", true); !errors.Is(err, ErrStale) || f.asked("POST /init") != 1 || f.asked("POST /login") != 0 {
		t.Errorf("New password = %v after %d inits and %d sign-ins; want ErrStale and neither", err, f.asked("POST /init"), f.asked("POST /login"))
	}
	f.live = "" // it started again
	if admin, err := m.Ready(ctx, "kostas", provider); err != nil || admin != "old-admin" {
		t.Errorf("Ready once it has restarted = %q, %v", admin, err)
	}
}

// Only an answer the database's reader printed is believed. A container that cannot be asked, a
// database it cannot read and one with no root are each an error that says so, and never a fresh
// Audiobookshelf: no second first user is ever made.
func TestAFailedReadIsNeverAFreshAudiobookshelf(t *testing.T) {
	f, m := newFake(t)
	ctx := context.Background()
	if _, err := m.Ready(ctx, "kostas", provider); err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		set  func()
		want string
	}{
		"the container is down":       {func() { f.down = true }, "the container is not running"},
		"the database cannot be read": {func() { f.down, f.unreadable = false, true }, "no such table"},
		"no root in it":               {func() { f.unreadable, f.rootID = false, "" }, "hold no admin"},
	} {
		tc.set()
		before := len(f.got)
		if _, err := m.Ready(ctx, "kostas", provider); err == nil || !strings.Contains(err.Error(), tc.want) || f.asked("POST /init") != 1 || len(f.got)-before != 1 {
			t.Errorf("%s: %v, asked %v; want an error naming it after the status alone", name, err, f.got[before:])
		}
		if _, _, err := m.SignIn(ctx, "kostas", true); err == nil || f.asked("POST /init") != 1 {
			t.Errorf("%s: New password: %v; want an error and nothing set", name, err)
		}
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
	if err != nil || user != "kostas" || pw != "three kept words 2" || f.password != pw || f.words != pw {
		t.Errorf("New password = %q %q, %v; set %q, kept %q", user, pw, err, f.password, f.words)
	}
	f.limited = true
	if _, _, err := m.SignIn(ctx, "kostas", false); !errors.Is(err, ErrLimited) {
		t.Errorf("while Audiobookshelf limits sign-ins: %v, want ErrLimited", err)
	}
	// A password the household set, with no words of briard's kept: theirs, until the button.
	f.limited, f.words = false, ""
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

// Audiobookshelf hands a phone's sign-in back only to the addresses it lists: its own app's and
// AudioBooth's are added to whatever the household has there, once, and its "*", which allows
// them all and which Audiobookshelf refuses beside another, is left alone.
func TestThePhonesAppsAreAmongTheRedirects(t *testing.T) {
	const own, booth = "audiobookshelf://oauth", "audiobooth://oauth"
	for _, tc := range []struct {
		has, want []any
	}{
		{nil, []any{own, booth}},
		{[]any{own}, []any{own, booth}},
		{[]any{"another://app"}, []any{"another://app", own, booth}},
		{[]any{booth, own}, []any{booth, own}},
		{[]any{"*"}, []any{"*"}},
	} {
		f, m := newFake(t)
		if _, err := m.Ready(context.Background(), "kostas", provider); err != nil {
			t.Fatal(err)
		}
		f.settings[mobileURIs], f.patched = tc.has, nil
		if _, err := m.Ready(context.Background(), "kostas", provider); err != nil {
			t.Fatal(err)
		}
		if got := fmt.Sprint(f.settings[mobileURIs]); got != fmt.Sprint(tc.want) {
			t.Errorf("from %v the redirects are %s, want %v", tc.has, got, tc.want)
		}
		if wrote := len(f.patched) > 0; wrote != (len(tc.has) != len(tc.want)) {
			t.Errorf("from %v the settings were written: %v", tc.has, wrote)
		}
	}
}
