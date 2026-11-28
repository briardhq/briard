package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"briard.io/agent/audiobookshelf"
	"briard.io/shared/casa"
	"briard.io/shared/dashboard"
	"briard.io/shared/routes"
)

// fakeShelf is Audiobookshelf as the dashboard reaches it: its API over HTTP, and its container,
// where its database is read and briard keeps one file. No user until /init; one root after.
type fakeShelf struct {
	root, password string
	settings       map[string]any
	files          map[string]string
	requests       int
}

func (f *fakeShelf) exec(_ context.Context, stdin string, args ...string) ([]byte, error) {
	if args[0] == "node" {
		id := ""
		if f.root != "" {
			id = "root-id"
		}
		return json.Marshal(map[string]string{"secret": "its-signing-secret", "id": id, "username": f.root})
	}
	path := args[len(args)-1]
	if strings.Contains(args[2], "cat >") {
		f.files[path] = stdin
		return nil, nil
	}
	return []byte(f.files[path]), nil
}

func (f *fakeShelf) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.requests++
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	answer := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	// A token of three parts: that it is signed with the database's secret is the package's own test.
	authed := strings.Count(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "), ".") == 2
	switch {
	case r.URL.Path == "/status":
		answer(map[string]any{"isInit": f.root != ""})
	case r.URL.Path == "/init":
		nr := body["newRoot"].(map[string]any)
		f.root, f.password = nr["username"].(string), nr["password"].(string)
	case r.URL.Path == "/login":
		if body["username"] != f.root || body["password"] != f.password {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		answer(map[string]any{"user": map[string]any{"id": "root-id", "accessToken": "a-token"}})
	case !authed:
		w.WriteHeader(http.StatusUnauthorized)
	case r.URL.Path == "/api/auth-settings" && r.Method == http.MethodPatch:
		for k, v := range body {
			f.settings[k] = v
		}
		answer(map[string]any{"updated": true})
	case r.URL.Path == "/api/auth-settings":
		answer(f.settings)
	default:
		answer(map[string]any{})
	}
}

// installShelf routes Audiobookshelf on the rig, fresh, with the boot's secret for its client.
func installShelf(t *testing.T, r *rig) *fakeShelf {
	t.Helper()
	f := &fakeShelf{settings: map[string]any{"authActiveAuthMethods": []any{"local"}}, files: map[string]string{}}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	u, _ := url.Parse(srv.URL)
	raw, _ := os.ReadFile(filepath.Join(r.dir, "routes.json"))
	var tbl routes.Table
	must(t, json.Unmarshal(raw, &tbl))
	tbl.Apps = append(tbl.Apps, routes.App{
		Name: audiobookshelf.Name, Hosts: routes.HostNames("brave-elf", audiobookshelf.Name), Address: u.Hostname(),
		Health: "http://:" + u.Port() + "/healthcheck", Routes: []routes.Route{{Listen: routes.ListenName, To: "http://:" + u.Port()}},
	})
	raw, _ = json.Marshal(tbl)
	must(t, os.WriteFile(filepath.Join(r.dir, "routes.json"), raw, 0o644))
	r.app.appExec[audiobookshelf.Name] = f.exec
	secret := filepath.Join(r.dir, "oidc-secret")
	must(t, os.WriteFile(secret, []byte("the-boot's-secret\n"), 0o400))
	c := appEntries[audiobookshelf.Name].oidc
	was := c.secret
	c.secret = secret
	t.Cleanup(func() { c.secret = was })
	r.app.oidcKeyPath = filepath.Join(r.dir, "run", oidcKeyFile)
	return f
}

// Open, on a browser the dashboard trusts, makes a fresh Audiobookshelf ready -- its first user
// under the user's own name, the provider as this home has it -- and sends the browser to where
// its server starts the sign-in, to come back to its login page. An untrusted browser makes
// nothing.
func TestOpeningAudiobookshelfMakesItReadyAndStartsItsSignIn(t *testing.T) {
	r := newRig(t)
	f := installShelf(t, r)
	if resp := r.on(routes.BareFlockHostName, "/open/audiobookshelf"); resp.StatusCode != http.StatusUnauthorized || f.requests != 0 {
		t.Fatalf("an untrusted browser's open = %d after %d requests to Audiobookshelf; want the refusal and none", resp.StatusCode, f.requests)
	}
	c := r.trust()
	resp := r.on(routes.BareFlockHostName, "/open/audiobookshelf", c)
	if want := "http://briard-audiobookshelf.local/audiobookshelf/auth/openid?callback=/audiobookshelf/login"; resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != want {
		t.Fatalf("open = %d %q, want %q", resp.StatusCode, resp.Header.Get("Location"), want)
	}
	if f.root != "kostas" || f.password == "" || f.files["/config/briard-phone"] != f.password || len(f.files) != 1 {
		t.Errorf("the first user is %q, files %v; want the record's username and its words kept, and nothing else of briard's", f.root, f.files)
	}
	for k, want := range map[string]any{
		"authOpenIDIssuerURL":        "https://briard.local/oidc/audiobookshelf",
		"authOpenIDAuthorizationURL": "http://briard.local/oidc/audiobookshelf/authorize",
		"authOpenIDTokenURL":         "http://host.containers.internal/oidc/audiobookshelf/token",
		"authOpenIDUserInfoURL":      "http://host.containers.internal/oidc/audiobookshelf/userinfo",
		"authOpenIDJwksURL":          "http://host.containers.internal/oidc/audiobookshelf/jwks",
		"authOpenIDClientID":         "audiobookshelf", "authOpenIDClientSecret": "the-boot's-secret",
		"authOpenIDAutoLaunch": false,
	} {
		if f.settings[k] != want {
			t.Errorf("Audiobookshelf was told %s = %v, want %v", k, f.settings[k], want)
		}
	}

	// With the household's name certified, from the name: its casa name, and authorize by it.
	r.app.casaPath = r.dir + "/casa.json"
	const name = "brave-elf.briard.casa"
	r.hostSays(t, dashboard.Casa{State: casa.ClaimRegistered, Name: name, Resolves: dashboard.CasaResolves, CertUntil: time.Now().Add(60 * 24 * time.Hour)})
	resp = r.on(name, "/open/audiobookshelf", c)
	if want := "https://audiobookshelf." + name + "/audiobookshelf/auth/openid?callback=/audiobookshelf/login"; resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != want {
		t.Errorf("open on the name = %d %q, want %q", resp.StatusCode, resp.Header.Get("Location"), want)
	}
	if got, want := f.settings["authOpenIDAuthorizationURL"], "https://"+name+"/oidc/audiobookshelf/authorize"; got != want {
		t.Errorf("with a certified name Audiobookshelf was told to authorize at %v, want %v", got, want)
	}
}

// The provider signs a browser in to Audiobookshelf as the account its own list calls its root,
// read at the sign-in: a rename inside it is followed, and the record's id never changes.
func TestTheProviderNamesAudiobookshelfsOwnAdmin(t *testing.T) {
	r := newRig(t)
	f := installShelf(t, r)
	c := r.trust()
	r.on(routes.BareFlockHostName, "/open/audiobookshelf", c)
	f.root = "renamed-inside"
	redirect := "http://briard-audiobookshelf.local/auth/openid/callback"
	q := url.Values{
		"client_id": {audiobookshelf.Name}, "response_type": {"code"}, "redirect_uri": {redirect}, "state": {"s"},
		"code_challenge": {challengeOf(shelfVerifier)}, "code_challenge_method": {"S256"},
	}
	resp := r.on(routes.BareFlockHostName, oidcPath+audiobookshelf.Name+"/authorize?"+q.Encode(), c)
	loc, _ := url.Parse(resp.Header.Get("Location"))
	if resp.StatusCode != http.StatusFound || loc.Host != "briard-audiobookshelf.local" || loc.Path != "/auth/openid/callback" {
		t.Fatalf("authorize = %d %q", resp.StatusCode, loc)
	}
	form := tokenForm(loc.Query().Get("code"), redirect, shelfVerifier)
	req, _ := http.NewRequest("POST", r.srv.URL+oidcPath+audiobookshelf.Name+"/token", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetBasicAuth(audiobookshelf.Name, url.QueryEscape("the-boot's-secret"))
	resp2, err := http.DefaultClient.Do(req)
	must(t, err)
	var tok map[string]any
	must(t, json.NewDecoder(resp2.Body).Decode(&tok))
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("token = %d %v", resp2.StatusCode, tok)
	}
	req, _ = http.NewRequest("GET", r.srv.URL+oidcPath+audiobookshelf.Name+"/userinfo", nil)
	req.Header.Set("Authorization", "Bearer "+tok["access_token"].(string))
	resp3, err := http.DefaultClient.Do(req)
	must(t, err)
	var who map[string]string
	must(t, json.NewDecoder(resp3.Body).Decode(&who))
	resp3.Body.Close()
	acct, _ := r.app.account()
	if who["preferred_username"] != "renamed-inside" || who["sub"] != acct.ID {
		t.Errorf("userinfo = %v, want Audiobookshelf's own admin and the record's id", who)
	}
	// The phone flow's address is one of its callbacks too; anything else of its is not.
	q.Set("redirect_uri", "http://briard-audiobookshelf.local/auth/openid/mobile-redirect")
	if resp := r.on(routes.BareFlockHostName, oidcPath+audiobookshelf.Name+"/authorize?"+q.Encode(), c); resp.StatusCode != http.StatusFound {
		t.Errorf("authorize for the phone flow's address = %d, want a code", resp.StatusCode)
	}
	q.Set("redirect_uri", "http://briard-audiobookshelf.local/audiobookshelf/login")
	if resp := r.on(routes.BareFlockHostName, oidcPath+audiobookshelf.Name+"/authorize?"+q.Encode(), c); resp.StatusCode != http.StatusBadRequest {
		t.Errorf("authorize for another of its paths = %d, want 400", resp.StatusCode)
	}
}

// "On your phone" for Audiobookshelf: its address, its admin's username and the words briard
// set, with an Open on its card -- it is signed in from here though no gate stands before it.
func TestAudiobookshelfOnAPhone(t *testing.T) {
	r := newRig(t)
	f := installShelf(t, r)
	c := r.trust()
	req, _ := http.NewRequest("POST", r.srv.URL+"/phone/audiobookshelf", nil)
	req.AddCookie(c)
	resp, err := http.DefaultClient.Do(req)
	must(t, err)
	raw := make([]byte, 1<<16)
	n, _ := resp.Body.Read(raw)
	resp.Body.Close()
	page := string(raw[:n])
	if resp.StatusCode != http.StatusOK || f.password == "" {
		t.Fatalf("the dialog = %d, password set %q", resp.StatusCode, f.password)
	}
	for _, want := range []string{"http://briard-audiobookshelf.local", "kostas", f.password, "AudioBooth for iPhone"} {
		if !strings.Contains(page, want) {
			t.Errorf("the dialog does not show %q", want)
		}
	}
	if home := r.page(c); !strings.Contains(home, `href="/open/audiobookshelf"`) {
		t.Error("Audiobookshelf's card has no Open")
	}
}
