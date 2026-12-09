package docker

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fakeArcane is Arcane's API as Ready and SignIn use it: one admin, its password, its address,
// and its sign-in settings.
type fakeArcane struct {
	password, email string
	logins          []string // every password a sign-in was tried with
	changed         bool
	down            bool              // its sign-in fails as a server that cannot be reached would
	settings        map[string]string // its sign-in settings as they were last written
}

// addresses are the settings Arcane changes only with the client's secret given too.
var addresses = []string{"oidcIssuerUrl", "oidcAuthorizationEndpoint", "oidcTokenEndpoint", "oidcUserinfoEndpoint", "oidcJwksEndpoint"}

func (f *fakeArcane) serve(t *testing.T) *httptest.Server {
	t.Helper()
	if f.settings == nil {
		f.settings = map[string]string{}
	}
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		if r.Body != nil {
			_ = json.NewDecoder(r.Body).Decode(&body)
		}
		authed := r.Header.Get("Authorization") == "Bearer tok"
		switch {
		case f.down:
			w.WriteHeader(http.StatusInternalServerError)
		case r.URL.Path == "/api/auth/login":
			f.logins = append(f.logins, body["password"])
			if body["username"] != "kostas" || body["password"] != f.password {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"token": "tok", "user": map[string]string{"id": "u1", "email": f.email}}})
		case r.URL.Path == "/api/auth/password" && authed:
			if body["currentPassword"] != f.password {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			f.password, f.changed = body["newPassword"], true
		case r.URL.Path == "/api/users/u1" && r.Method == http.MethodPatch && authed && f.settings[merging] == "true":
			w.WriteHeader(http.StatusForbidden) // its rule: no address changes while merging
		case r.URL.Path == "/api/users/u1" && r.Method == http.MethodPatch && authed:
			f.email = body["email"]
		case r.URL.Path == "/api/settings/authentication" && r.Method == http.MethodPatch:
			if r.Header.Get("X-Api-Key") != "arc_key" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			for _, k := range addresses {
				if v, ok := body[k]; ok && v != f.settings[k] && body[SecretSetting] != "s3cret" {
					w.WriteHeader(http.StatusBadRequest) // its rule: a changed address asks for the secret
					return
				}
			}
			if v, ok := body["oidcIssuerUrl"]; (ok && v == "") || (!ok && f.settings["oidcIssuerUrl"] == "") {
				w.WriteHeader(http.StatusBadRequest) // its rule: the provider on, its issuer given
				return
			}
			for k, v := range body {
				f.settings[k] = v
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(s.Close)
	return s
}

// newArcane is the fake reached as the dashboard reaches Arcane.
func newArcane(t *testing.T, f *fakeArcane) Arcane {
	return Arcane{
		Base: f.serve(t).URL, Key: "arc_key", Data: t.TempDir(),
		Words: func() (string, error) { return "oak sun fig elm", nil },
	}
}

var prov = Provider{Issuer: "i", Authorize: "http://briard.local/oidc/docker/authorize", Token: "t", Userinfo: "u", Keys: "k", Secret: "s3cret"}

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func exists(path string) bool { _, err := os.Stat(path); return err == nil }

func TestTheProviderIsWrittenAtEveryReady(t *testing.T) {
	f := &fakeArcane{}
	z := newArcane(t, f)
	ctx := context.Background()
	casa := prov
	casa.Authorize = "https://x.briard.casa/oidc/docker/authorize"
	for i, p := range []Provider{prov, casa} {
		if err := z.Ready(ctx, "kostas", "kostas@briard.invalid", p); err != nil {
			t.Fatalf("ready %d: %v", i, err)
		}
		if f.settings["oidcAuthorizationEndpoint"] != p.Authorize || f.settings[merging] != "true" {
			t.Fatalf("ready %d: settings %v", i, f.settings)
		}
	}
	// The household changed one in Arcane's page: the next Ready puts it back.
	f.settings["oidcTokenEndpoint"] = "theirs"
	if err := z.Ready(ctx, "kostas", "kostas@briard.invalid", casa); err != nil || f.settings["oidcTokenEndpoint"] != "t" {
		t.Fatalf("after the household's change: %v, token %q", err, f.settings["oidcTokenEndpoint"])
	}
}

func TestAKeyArcaneRefusesIsAnError(t *testing.T) {
	z := newArcane(t, &fakeArcane{})
	z.Key = "arc_old"
	if err := z.Ready(context.Background(), "kostas", "kostas@briard.invalid", prov); err == nil {
		t.Fatal("settings Arcane refused were taken for written")
	}
}

func TestTheFirstAdminIsClaimed(t *testing.T) {
	f := &fakeArcane{password: "drawn", email: defaultEmail}
	z := newArcane(t, f)
	os.WriteFile(filepath.Join(z.Data, initialFile), []byte("drawn\n"), 0o600)
	if err := z.Ready(context.Background(), "kostas", "kostas@briard.invalid", prov); err != nil {
		t.Fatal(err)
	}
	if f.password != "oak sun fig elm" || f.email != "kostas@briard.invalid" {
		t.Fatalf("after the claim: password %q, address %q", f.password, f.email)
	}
	// Claimed with the merging off, which allows the address; then on, for the first sign-in.
	if f.settings[merging] != "true" {
		t.Fatalf("after the claim: merging %q, want on", f.settings[merging])
	}
	if got := read(t, filepath.Join(z.Data, wordsFile)); got != f.password {
		t.Fatalf("kept %q, set %q", got, f.password)
	}
	if exists(filepath.Join(z.Data, initialFile)) {
		t.Fatal("the drawn password is still there")
	}
	// The next Ready signs in nowhere.
	f.logins = nil
	if err := z.Ready(context.Background(), "kostas", "kostas@briard.invalid", prov); err != nil || len(f.logins) != 0 {
		t.Fatalf("a second ready: %v, signed in %d times", err, len(f.logins))
	}
}

func TestTheClaimTurnsTheMergingOffToGiveTheAddress(t *testing.T) {
	// The merging is on before the claim: the settings were written first, or by the household.
	f := &fakeArcane{password: "drawn", email: defaultEmail, settings: map[string]string{merging: "true"}}
	z := newArcane(t, f)
	os.WriteFile(filepath.Join(z.Data, initialFile), []byte("drawn\n"), 0o600)
	if err := z.Ready(context.Background(), "kostas", "kostas@briard.invalid", prov); err != nil {
		t.Fatal(err)
	}
	if f.email != "kostas@briard.invalid" || f.settings[merging] != "true" {
		t.Fatalf("address %q, merging %q", f.email, f.settings[merging])
	}
}

func TestAClaimCutShortIsFinished(t *testing.T) {
	// The words were kept and set, and the address never was.
	f := &fakeArcane{password: "oak sun fig elm", email: defaultEmail}
	z := newArcane(t, f)
	os.WriteFile(filepath.Join(z.Data, initialFile), []byte("drawn\n"), 0o600)
	os.WriteFile(filepath.Join(z.Data, wordsFile), []byte("oak sun fig elm"), 0o600)
	if err := z.Ready(context.Background(), "kostas", "kostas@briard.invalid", prov); err != nil {
		t.Fatal(err)
	}
	if f.email != "kostas@briard.invalid" || exists(filepath.Join(z.Data, initialFile)) {
		t.Fatalf("address %q, drawn file there: %v", f.email, exists(filepath.Join(z.Data, initialFile)))
	}
}

func TestKeptWordsNotYetSetAreSet(t *testing.T) {
	// The words were kept, and the change never reached Arcane.
	f := &fakeArcane{password: "drawn", email: defaultEmail}
	z := newArcane(t, f)
	z.Words = func() (string, error) { t.Fatal("new words were drawn over kept ones"); return "", nil }
	os.WriteFile(filepath.Join(z.Data, initialFile), []byte("drawn\n"), 0o600)
	os.WriteFile(filepath.Join(z.Data, wordsFile), []byte("ash bee cod dew"), 0o600)
	if err := z.Ready(context.Background(), "kostas", "kostas@briard.invalid", prov); err != nil {
		t.Fatal(err)
	}
	if f.password != "ash bee cod dew" || f.email != "kostas@briard.invalid" {
		t.Fatalf("password %q, address %q", f.password, f.email)
	}
}

func TestAnAddressTheHouseholdSetIsKept(t *testing.T) {
	f := &fakeArcane{password: "oak sun fig elm", email: "me@example.com"}
	z := newArcane(t, f)
	os.WriteFile(filepath.Join(z.Data, initialFile), []byte("drawn\n"), 0o600)
	os.WriteFile(filepath.Join(z.Data, wordsFile), []byte("oak sun fig elm"), 0o600)
	if err := z.Ready(context.Background(), "kostas", "kostas@briard.invalid", prov); err != nil {
		t.Fatal(err)
	}
	if f.email != "me@example.com" {
		t.Fatalf("the household's address was replaced by %q", f.email)
	}
}

func TestARefusedDrawnPasswordIsRemoved(t *testing.T) {
	// Neither password signs in: the household changed it. Nothing is set, the drawn one goes.
	f := &fakeArcane{password: "theirs", email: defaultEmail}
	z := newArcane(t, f)
	os.WriteFile(filepath.Join(z.Data, initialFile), []byte("drawn\n"), 0o600)
	if err := z.Ready(context.Background(), "kostas", "kostas@briard.invalid", prov); err != nil {
		t.Fatal(err)
	}
	if f.changed || f.email != defaultEmail || exists(filepath.Join(z.Data, initialFile)) {
		t.Fatalf("changed %v, address %q, drawn file there %v", f.changed, f.email, exists(filepath.Join(z.Data, initialFile)))
	}
}

func TestADrawnPasswordNotTriedIsKept(t *testing.T) {
	// Arcane could not answer: no answer is a refusal, and the drawn password stays.
	f := &fakeArcane{password: "drawn", email: defaultEmail, down: true}
	z := newArcane(t, f)
	os.WriteFile(filepath.Join(z.Data, initialFile), []byte("drawn\n"), 0o600)
	if err := z.Ready(context.Background(), "kostas", "kostas@briard.invalid", prov); err == nil {
		t.Fatal("a sign-in that failed was taken for done")
	}
	if !exists(filepath.Join(z.Data, initialFile)) || exists(filepath.Join(z.Data, wordsFile)) {
		t.Fatal("the drawn password was removed, or words kept, on no answer")
	}
}

func TestThePhoneIsShownTheWordsOnlyWhileTheySignIn(t *testing.T) {
	f := &fakeArcane{password: "oak sun fig elm"}
	z := newArcane(t, f)
	ctx := context.Background()
	if pw, err := z.SignIn(ctx, "kostas"); pw != "" || err != nil {
		t.Fatalf("no words kept: %q, %v", pw, err)
	}
	os.WriteFile(filepath.Join(z.Data, wordsFile), []byte("oak sun fig elm\n"), 0o600)
	if pw, err := z.SignIn(ctx, "kostas"); pw != "oak sun fig elm" || err != nil {
		t.Fatalf("kept words that sign in: %q, %v", pw, err)
	}
	f.password = "theirs"
	if pw, err := z.SignIn(ctx, "kostas"); pw != "" || err != ErrNotBriards {
		t.Fatalf("kept words that no longer sign in: %q, %v", pw, err)
	}
	f.down = true
	if _, err := z.SignIn(ctx, "kostas"); err == nil || strings.Contains(err.Error(), "no longer") {
		t.Fatalf("an Arcane that cannot answer: %v", err)
	}
}
