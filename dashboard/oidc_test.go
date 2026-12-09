package main

import (
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"briard.io/shared/casa"
	"briard.io/shared/dashboard"
	"briard.io/shared/routes"
)

const (
	shelf         = "shelf"
	shelfLocal    = "briard-shelf.local"
	shelfCasa     = "shelf.brave-elf.briard.casa"
	shelfCallback = "/auth/callback"
	shelfSecret   = "the-boot's-secret"
	shelfVerifier = "a-verifier-the-app-made-and-kept-to-itself"
)

// oidcRig is the dashboard rig with an app the provider signs in to: routed by name, with a
// client whose secret is on disk and whose account is found by the app's own data.
func oidcRig(t *testing.T) *rig {
	t.Helper()
	r := newRig(t)
	raw, _ := os.ReadFile(filepath.Join(r.dir, "routes.json"))
	var tbl routes.Table
	must(t, json.Unmarshal(raw, &tbl))
	tbl.Apps = append(tbl.Apps, routes.App{
		Name: shelf, Hosts: routes.HostNames("brave-elf", shelf), Address: "10.12.7.9",
		Health: "http://:80/healthcheck", Routes: []routes.Route{{Listen: routes.ListenName, To: "http://:80"}},
	})
	raw, _ = json.Marshal(tbl)
	must(t, os.WriteFile(filepath.Join(r.dir, "routes.json"), raw, 0o644))
	secret := filepath.Join(r.dir, "shelf-secret")
	must(t, os.WriteFile(secret, []byte(shelfSecret+"\n"), 0o600))
	appEntries[shelf] = appEntry{oidc: &oidcClient{
		callbacks: []string{shelfCallback}, secret: secret,
		user: func(*app, context.Context, routes.App, account) (string, error) { return "the-apps-admin", nil },
	}}
	t.Cleanup(func() { delete(appEntries, shelf) })
	r.app.oidcKeyPath = filepath.Join(r.dir, "run", oidcKeyFile)
	return r
}

// challengeOf is the S256 challenge of a verifier.
func challengeOf(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// authorizeQuery is the authorize request the app's own server sends a browser with, for a
// redirect address, with each of `change` put over it ("" takes the parameter out).
func authorizeQuery(redirect string, change map[string]string) string {
	q := url.Values{
		"client_id": {shelf}, "response_type": {"code"}, "scope": {"openid profile email"},
		"redirect_uri": {redirect}, "state": {"the-apps-state"},
		"code_challenge": {challengeOf(shelfVerifier)}, "code_challenge_method": {"S256"},
	}
	for k, v := range change {
		if q.Del(k); v != "" {
			q.Set(k, v)
		}
	}
	return oidcPath + shelf + "/authorize?" + q.Encode()
}

// askToken is the app's own request for the token, and the answer's fields.
func (r *rig) askToken(secret string, form url.Values) (int, map[string]any) {
	r.t.Helper()
	req, _ := http.NewRequest("POST", r.srv.URL+oidcPath+shelf+"/token", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetBasicAuth(url.QueryEscape(shelf), url.QueryEscape(secret))
	resp, err := noRedirect.Do(req)
	must(r.t, err)
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

// codeFor signs a trusted browser in as far as the code: the redirect back to the app.
func (r *rig) codeFor(c *http.Cookie, redirect string) string {
	r.t.Helper()
	resp := r.on(routes.BareFlockHostName, authorizeQuery(redirect, nil), c)
	loc, _ := url.Parse(resp.Header.Get("Location"))
	if resp.StatusCode != http.StatusFound || loc.Query().Get("code") == "" {
		r.t.Fatalf("authorize = %d %q, want a redirect with a code", resp.StatusCode, loc)
	}
	return loc.Query().Get("code")
}

func tokenForm(code, redirect, verifier string) url.Values {
	return url.Values{"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {redirect}, "code_verifier": {verifier}}
}

// A browser the dashboard trusts is signed in to the app with no dialog: authorize answers with a
// code for the app's own callback, the app trades it -- with its secret and the verifier -- for an
// ID token the key set verifies, and userinfo names the account the app's own data names.
func TestTheProviderSignsATrustedBrowserIn(t *testing.T) {
	r := oidcRig(t)
	c := r.trust()
	redirect := "http://" + shelfLocal + shelfCallback
	resp := r.on(routes.BareFlockHostName, authorizeQuery(redirect, nil), c)
	loc, _ := url.Parse(resp.Header.Get("Location"))
	if resp.StatusCode != http.StatusFound || loc.Host != shelfLocal || loc.Path != shelfCallback || loc.Query().Get("state") != "the-apps-state" {
		t.Fatalf("authorize = %d %q, want the app's callback with its state", resp.StatusCode, loc)
	}
	code := loc.Query().Get("code")
	status, tok := r.askToken(shelfSecret, tokenForm(code, redirect, shelfVerifier))
	if status != http.StatusOK || tok["token_type"] != "Bearer" {
		t.Fatalf("token = %d %v", status, tok)
	}

	// The ID token: signed by the key the key set publishes, for this client, about the record.
	resp2, err := http.Get(r.srv.URL + oidcPath + shelf + "/jwks")
	must(t, err)
	var set struct {
		Keys []map[string]string `json:"keys"`
	}
	must(t, json.NewDecoder(resp2.Body).Decode(&set))
	resp2.Body.Close()
	parts := strings.Split(tok["id_token"].(string), ".")
	if len(parts) != 3 || len(set.Keys) != 1 {
		t.Fatalf("id_token has %d parts, the key set %d keys", len(parts), len(set.Keys))
	}
	enc := base64.RawURLEncoding
	var head, claims map[string]any
	rawHead, _ := enc.DecodeString(parts[0])
	rawClaims, _ := enc.DecodeString(parts[1])
	must(t, json.Unmarshal(rawHead, &head))
	must(t, json.Unmarshal(rawClaims, &claims))
	n, _ := enc.DecodeString(set.Keys[0]["n"])
	e, _ := enc.DecodeString(set.Keys[0]["e"])
	pub := &rsa.PublicKey{N: new(big.Int).SetBytes(n), E: int(new(big.Int).SetBytes(e).Int64())}
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	sig, _ := enc.DecodeString(parts[2])
	if err := rsa.VerifyPKCS1v15(pub, crypto.SHA256, sum[:], sig); err != nil {
		t.Fatalf("the ID token is not signed by the published key: %v", err)
	}
	acct, err := r.app.account()
	must(t, err)
	if head["alg"] != "RS256" || head["kid"] != set.Keys[0]["kid"] || claims["iss"] != oidcIssuer(shelf) || claims["aud"] != shelf || claims["sub"] != acct.ID {
		t.Errorf("head %v, claims %v: want RS256 by the published key, this issuer and client, the record's id", head, claims)
	}
	if exp, _ := claims["exp"].(float64); time.Unix(int64(exp), 0).Before(time.Now()) {
		t.Errorf("the ID token is already expired: %v", claims["exp"])
	}

	// Userinfo, by the access token: the record's id, the account the app's own data names, and
	// an address made from it that is never delivered, verified.
	req, _ := http.NewRequest("GET", r.srv.URL+oidcPath+shelf+"/userinfo", nil)
	req.Header.Set("Authorization", "Bearer "+tok["access_token"].(string))
	resp3, err := http.DefaultClient.Do(req)
	must(t, err)
	var who map[string]any
	must(t, json.NewDecoder(resp3.Body).Decode(&who))
	resp3.Body.Close()
	if who["sub"] != acct.ID || who["preferred_username"] != "the-apps-admin" || who["name"] != acct.Name ||
		who["email"] != "the-apps-admin@briard.invalid" || who["email_verified"] != true {
		t.Errorf("userinfo = %v, want the record's id and name, the app's own admin and its address", who)
	}

	// The code was the one use.
	if status, tok := r.askToken(shelfSecret, tokenForm(code, redirect, shelfVerifier)); status != http.StatusBadRequest || tok["error"] != "invalid_grant" {
		t.Errorf("the code a second time = %d %v, want invalid_grant", status, tok)
	}
}

// Authorize sends a code nowhere but the app's own callback, to nobody but a trusted browser, and
// says what is wrong itself: a refused request is never a redirect.
func TestAuthorizeRefuses(t *testing.T) {
	r := oidcRig(t)
	c := r.trust()
	good := "http://" + shelfLocal + shelfCallback
	for name, tc := range map[string]struct {
		path   string
		cookie *http.Cookie
		want   int
	}{
		"a browser nobody trusts":       {authorizeQuery(good, nil), nil, http.StatusUnauthorized},
		"another client":                {authorizeQuery(good, map[string]string{"client_id": "files"}), c, http.StatusBadRequest},
		"a callback on another host":    {authorizeQuery("http://evil.example"+shelfCallback, nil), c, http.StatusBadRequest},
		"a callback on another app":     {authorizeQuery("http://briard-home-assistant.local"+shelfCallback, nil), c, http.StatusBadRequest},
		"a path that is not a callback": {authorizeQuery("http://"+shelfLocal+"/elsewhere", nil), c, http.StatusBadRequest},
		"a callback with a query":       {authorizeQuery(good+"?next=http://evil.example", nil), c, http.StatusBadRequest},
		"a callback that is no address": {authorizeQuery("audiobookshelf://oauth", nil), c, http.StatusBadRequest},
		"the implicit flow":             {authorizeQuery(good, map[string]string{"response_type": "token"}), c, http.StatusBadRequest},
		"no challenge":                  {authorizeQuery(good, map[string]string{"code_challenge": ""}), c, http.StatusBadRequest},
		"a plain challenge":             {authorizeQuery(good, map[string]string{"code_challenge_method": "plain"}), c, http.StatusBadRequest},
		"an app with no client":         {strings.Replace(authorizeQuery(good, nil), "/"+shelf+"/", "/home-assistant/", 1), c, http.StatusNotFound},
		"an app this node does not run": {strings.Replace(authorizeQuery(good, nil), "/"+shelf+"/", "/elsewhere/", 1), c, http.StatusNotFound},
	} {
		resp := r.on(routes.BareFlockHostName, tc.path, tc.cookie)
		if resp.StatusCode != tc.want || resp.Header.Get("Location") != "" {
			t.Errorf("%s: %d, Location %q; want %d and no redirect", name, resp.StatusCode, resp.Header.Get("Location"), tc.want)
		}
	}
	if len(r.app.oidcCodes) != 0 {
		t.Errorf("%d codes were minted by refused requests", len(r.app.oidcCodes))
	}
}

// The token is for the client that knows its secret and made the challenge, at the address the
// code was sent to, within the code's minute. A refused attempt spends the code all the same.
func TestTheTokenRefuses(t *testing.T) {
	r := oidcRig(t)
	c := r.trust()
	redirect := "http://" + shelfLocal + shelfCallback
	for name, tc := range map[string]struct {
		secret string
		form   func(code string) url.Values
		status int
		want   string
	}{
		"a wrong secret":   {"not-the-secret", func(code string) url.Values { return tokenForm(code, redirect, shelfVerifier) }, http.StatusUnauthorized, "invalid_client"},
		"a wrong verifier": {shelfSecret, func(code string) url.Values { return tokenForm(code, redirect, "another-verifier") }, http.StatusBadRequest, "invalid_grant"},
		"no verifier":      {shelfSecret, func(code string) url.Values { return tokenForm(code, redirect, "") }, http.StatusBadRequest, "invalid_grant"},
		"another address": {shelfSecret, func(code string) url.Values {
			return tokenForm(code, "http://"+shelfCasa+shelfCallback, shelfVerifier)
		}, http.StatusBadRequest, "invalid_grant"},
		"a code nobody minted": {shelfSecret, func(string) url.Values { return tokenForm("0000", redirect, shelfVerifier) }, http.StatusBadRequest, "invalid_grant"},
		"another grant": {shelfSecret, func(code string) url.Values {
			f := tokenForm(code, redirect, shelfVerifier)
			f.Set("grant_type", "password")
			return f
		}, http.StatusBadRequest, "unsupported_grant_type"},
	} {
		code := r.codeFor(c, redirect)
		if status, tok := r.askToken(tc.secret, tc.form(code)); status != tc.status || tok["error"] != tc.want || tok["id_token"] != nil {
			t.Errorf("%s: %d %v, want %d %s", name, status, tok, tc.status, tc.want)
		}
	}

	// A wrong verifier spent the code: the right one, after it, gets nothing.
	code := r.codeFor(c, redirect)
	r.askToken(shelfSecret, tokenForm(code, redirect, "another-verifier"))
	if status, tok := r.askToken(shelfSecret, tokenForm(code, redirect, shelfVerifier)); status != http.StatusBadRequest || tok["error"] != "invalid_grant" {
		t.Errorf("a code after a refused attempt = %d %v, want invalid_grant", status, tok)
	}

	// A code past its minute.
	code = r.codeFor(c, redirect)
	now := time.Now()
	r.app.now = func() time.Time { return now.Add(oidcCodeLife + time.Second) }
	if status, tok := r.askToken(shelfSecret, tokenForm(code, redirect, shelfVerifier)); status != http.StatusBadRequest || tok["error"] != "invalid_grant" {
		t.Errorf("a code past its minute = %d %v, want invalid_grant", status, tok)
	}

	// Userinfo for a token nobody was given.
	req, _ := http.NewRequest("GET", r.srv.URL+oidcPath+shelf+"/userinfo", nil)
	req.Header.Set("Authorization", "Bearer 0000")
	resp, err := http.DefaultClient.Do(req)
	must(t, err)
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized || len(body) != 0 {
		t.Errorf("userinfo for an unknown token = %d %q, want 401 and nothing", resp.StatusCode, body)
	}
}

// An app holds one authorize address, so a browser can arrive on the dashboard's other kind of
// name than the one it reached the app by. It is sent to the name of the redirect address's kind,
// where its session is, with the request as it was; on that name it is answered.
func TestAuthorizeGoesToTheNameOfTheRedirectsKind(t *testing.T) {
	r := oidcRig(t)
	r.app.casaPath = r.dir + "/casa.json"
	const name = "brave-elf.briard.casa"
	onLocal, onCasa := authorizeQuery("http://"+shelfLocal+shelfCallback, nil), authorizeQuery("https://"+shelfCasa+shelfCallback, nil)

	// No casa name at all: a redirect address under one has no dashboard name to go to.
	c := r.trust()
	if resp := r.on(routes.BareFlockHostName, onCasa, c); resp.StatusCode != http.StatusBadRequest || resp.Header.Get("Location") != "" {
		t.Errorf("a casa callback in a home with no name = %d %q, want 400", resp.StatusCode, resp.Header.Get("Location"))
	}

	r.hostSays(t, dashboard.Casa{State: casa.ClaimRegistered, Name: name, Resolves: dashboard.CasaResolves, CertUntil: time.Now().Add(60 * 24 * time.Hour)})
	if got := r.app.authorizeBase(); got != "https://"+name {
		t.Errorf("the app is given %q for authorize, want the certified name by https", got)
	}
	// On the name, sent by an app reached by its `.local` name: over to the alias.
	resp := r.on(name, onLocal, c)
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "http://"+routes.BareFlockHostName+onLocal {
		t.Errorf("a .local callback on the name = %d %q, want the same request on the alias", resp.StatusCode, resp.Header.Get("Location"))
	}
	// On the alias, sent by an app reached by its casa name: over to the name, by https.
	resp = r.on(routes.BareFlockHostName, onCasa, c)
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "https://"+name+onCasa {
		t.Errorf("a casa callback on the alias = %d %q, want the same request on the name", resp.StatusCode, resp.Header.Get("Location"))
	}
	// On the matching name: answered, with a code for a trusted browser and the refusal for another.
	if resp := r.on(name, onCasa, c); resp.StatusCode != http.StatusFound || !strings.HasPrefix(resp.Header.Get("Location"), "https://"+shelfCasa+shelfCallback+"?") {
		t.Errorf("a casa callback on the name = %d %q, want a code for the app's casa name", resp.StatusCode, resp.Header.Get("Location"))
	}
	if resp := r.on(name, onCasa); resp.StatusCode != http.StatusUnauthorized || resp.Header.Get("Location") != "" {
		t.Errorf("an untrusted browser on the matching name = %d, want the refusal", resp.StatusCode)
	}
}

// The signing key is the boot's: a dashboard that starts again reads the one kept and signs with
// it under the same id, readable by nobody else.
func TestTheSigningKeyOutlivesARestart(t *testing.T) {
	r := oidcRig(t)
	_, kid, err := r.app.oidcKey()
	must(t, err)
	fi, err := os.Stat(r.app.oidcKeyPath)
	must(t, err)
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("the key file is %v, want 0600", fi.Mode().Perm())
	}
	again := newApp(r.app.routesPath, r.app.handoffPath, r.app.statePath, r.app.tokenPath)
	again.oidcKeyPath = r.app.oidcKeyPath
	if _, kid2, err := again.oidcKey(); err != nil || kid2 != kid {
		t.Errorf("a restarted dashboard's key id = %q (%v), want %q", kid2, err, kid)
	}
	other := newApp(r.app.routesPath, r.app.handoffPath, r.app.statePath, r.app.tokenPath)
	other.oidcKeyPath = filepath.Join(r.dir, "another-boot", oidcKeyFile)
	if _, kid3, err := other.oidcKey(); err != nil || kid3 == kid {
		t.Errorf("another boot's key id = %q (%v), want a new one", kid3, err)
	}
}
