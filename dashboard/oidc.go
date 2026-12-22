package main

// The provider: sign-in for an app that takes its user from an OpenID Connect provider and from
// nothing a reverse proxy can set. The dashboard is that provider, and its session is the
// sign-in: a browser this dashboard trusts is sent back to the app with a code, with no dialog,
// as a gated app opens with none (gate.go). A client app on a phone that can sign in by a provider
// does so here too, through the browser it opens; one that cannot keeps the app's own password
// ("On your phone", phone.go).
//
// One client per app, named by the app's catalog name, under /oidc/<app>/:
//
//   - authorize, loaded by the browser on one of the dashboard's own names. A trusted browser
//     gets a one-time code, bound to the client, the redirect address and the PKCE challenge,
//     and good for a minute; any other is a phone's app, signed in by the window its QR code
//     opened or by a trusted device's word (window.go). The redirect address must be
//     one of the app's own names in the routing table, at a path the app's entry lists, so a
//     code goes nowhere else.
//   - token, userinfo and jwks, asked by the app itself from the pod, through the reverse proxy.
//     The client's secret and the PKCE verifier guard the token; the ID token is RS256.
//
// An app holds one authorize address, and a home has two kinds of name. So the app is given the
// household's casa name once that is certified and the alias before (authorizeBase), and
// authorize sends a browser whose redirect address is on the other kind of name to the
// dashboard's name of that kind, where its session is: the rule the gate's sign-in follows.
//
// The signing key lasts a boot: kept under /run, so a dashboard that restarts signs with the same
// key. A relying party fetches the key set again for a key it does not know only so often, and
// refuses sign-ins in between; a guest that restarts restarts the app too, which then knows no
// key at all. The client's secret is the boot's as well, in the app's directory (oidcClient).
//
// Who the user is: `sub` is the record's id, which no rename changes, and `preferred_username`
// is the account the app's own data names as the user's (oidcClient.user), the record's
// username for an app that has none yet. `email` is made from that username (oidcEmail), never
// the household's own address, and verified, being the provider's to say: an app that finds an
// account by its address finds the one briard gave the same address.

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math/big"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"briard.io/shared/atomicfile"
	"briard.io/shared/casa"
	"briard.io/shared/routes"
)

const (
	// oidcPath is where the provider answers, an app's name and an endpoint after it.
	oidcPath = "/oidc/"
	// oidcKeyFile is the boot's signing key, in the dashboard's own directory under /run.
	oidcKeyFile = "oidc-key"
	// oidcCodeLife is a code's: the redirect back to the app and the app's own request.
	oidcCodeLife = time.Minute
	// oidcTokenLife is the ID token's and the access token's, which the app spends at once on
	// userinfo. The app's session after that is its own.
	oidcTokenLife = 5 * time.Minute
)

// oidcClient is one app's client of the provider, in its entry (apps.go).
type oidcClient struct {
	// callbacks are the paths, on the app's own names, a code may be sent to.
	callbacks []string
	// secret is the file of the client's secret, the boot's, which the app's own preparation
	// writes and the app is told (the reverse proxy's secret for a gated app is kept the same
	// way).
	secret string
	// open is where on the app's own name the dashboard sends a browser to open it: the page of
	// the app's that goes on to authorize.
	open string
	// user makes the app ready to take the sign-in and names the account it signs in to, by the
	// app's own data; nil for an app that needs neither, which is given the record's username.
	user func(a *app, ctx context.Context, s routes.App, acct account) (string, error)
}

// oidcGrant is one sign-in on its way: from authorize to the token as a code, then to userinfo
// as an access token.
type oidcGrant struct {
	app, redirect, challenge, nonce string
	sub, user, name                 string
	at                              time.Time
}

// oidcIssuer is the `iss` of an app's ID tokens: a fixed string, the same on every node and
// under every name the home has, which the app is told and nothing loads.
func oidcIssuer(app string) string {
	return "https://" + routes.BareFlockHostName + oidcPath + app
}

// authorizeBase is the dashboard's name an app is given for authorize: the household's casa name,
// by https, once its network resolves it and a certificate is in place -- the one a browser
// reaches from away too -- and the alias, by http, before that.
func (a *app) authorizeBase() string { return a.copyBase() }

// oidcPodBase is where an app reaches the provider from the pod: the name podman gives every
// container for the host's side of its network, where the reverse proxy listens and forwards the
// provider's path to the dashboard.
const oidcPodBase = "http://host.containers.internal"

// oidcEmail is the address the provider gives a username: in .invalid, the name reserved for
// addresses that are never delivered (RFC 6761), so that mail an app sends to it goes nowhere.
func oidcEmail(user string) string { return user + "@briard.invalid" }

// oidcEndpoint is an app's endpoint under base.
func oidcEndpoint(base, app, endpoint string) string { return base + oidcPath + app + "/" + endpoint }

// routedApp is what the routing table says of an app this node routes by name.
func routedApp(routesPath, name string) (routes.App, bool) {
	raw, err := os.ReadFile(routesPath)
	if err != nil {
		return routes.App{}, false
	}
	t, err := routes.Parse(raw)
	if err != nil {
		log.Printf("dashboard: routes: %v", err)
		return routes.App{}, false
	}
	for _, s := range t.Apps {
		if _, ok := s.Route(routes.ListenName); ok && s.Name == name && len(s.Hosts) > 0 {
			return s, true
		}
	}
	return routes.App{}, false
}

// serveOIDC answers /oidc/<app>/<endpoint>, for an app that has a client and is routed here.
func (a *app) serveOIDC(w http.ResponseWriter, r *http.Request) {
	name, endpoint, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, oidcPath), "/")
	c := appEntries[name].oidc
	s, routed := routedApp(a.routesPath, name)
	if c == nil || !routed {
		http.NotFound(w, r)
		return
	}
	switch {
	case endpoint == "authorize" && r.Method == http.MethodGet:
		a.oidcAuthorize(w, r, s, c)
	case endpoint == "token" && r.Method == http.MethodPost:
		a.oidcToken(w, r, s, c)
	case endpoint == "userinfo" && (r.Method == http.MethodGet || r.Method == http.MethodPost):
		a.oidcUserinfo(w, r, s)
	case endpoint == "jwks" && r.Method == http.MethodGet:
		a.oidcKeys(w)
	default:
		http.NotFound(w, r)
	}
}

// redirectOf is the redirect address an authorize names, when it is one of the app's own: one of
// its names in the routing table, by http or https, at one of the client's callback paths, with
// nothing after the path.
func redirectOf(raw string, s routes.App, c *oidcClient) (*url.URL, bool) {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, false
	}
	host := routes.Normalise(u.Host)
	if !slices.ContainsFunc(s.Hosts, func(h string) bool { return routes.Normalise(h) == host }) {
		return nil, false
	}
	return u, slices.Contains(c.callbacks, u.Path)
}

// oidcAuthorize is the browser's leg. Whatever is wrong with the request is said here and never
// sent to the redirect address, which is not believed until it is checked.
func (a *app) oidcAuthorize(w http.ResponseWriter, r *http.Request, s routes.App, c *oidcClient) {
	q := r.URL.Query()
	back, ok := redirectOf(q.Get("redirect_uri"), s, c)
	switch {
	case q.Get("client_id") != s.Name:
		http.Error(w, "that is not this app's client\n", http.StatusBadRequest)
		return
	case !ok:
		http.Error(w, "that redirect address is not one of this app's\n", http.StatusBadRequest)
		return
	case q.Get("response_type") != "code":
		http.Error(w, "only the code flow is answered\n", http.StatusBadRequest)
		return
	case q.Get("code_challenge") == "" || q.Get("code_challenge_method") != "S256":
		http.Error(w, "a sign-in needs an S256 code challenge\n", http.StatusBadRequest)
		return
	}
	// The browser's session is on the dashboard's name of the kind it reached the app by. On the
	// other kind it is sent there, once: that name matches, so it is answered there.
	onCasa := strings.HasSuffix(routes.Normalise(back.Host), "."+casa.Zone)
	if own := a.casaName(); onCasa != (own != "" && hostOf(r) == own) {
		base := "http://" + routes.BareFlockHostName
		if onCasa {
			if own == "" {
				http.Error(w, "this home has no name of that kind\n", http.StatusBadRequest)
				return
			}
			base = a.casaScheme() + "://" + own
		}
		http.Redirect(w, r, base+r.URL.RequestURI(), http.StatusSeeOther)
		return
	}
	// A browser with no session is a phone's app signing in: its window stands for one (window.go).
	_, trusted := a.deviceOf(sessionToken(r), s.Name)
	if !trusted && !a.window(s.Name, clientAddr(r), false) {
		a.refuseSignIn(w, r, s.Name)
		return
	}
	acct, err := a.account()
	if err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	user := acct.Username
	if c.user != nil {
		ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
		defer cancel()
		if user, err = c.user(a, ctx, s, acct); err != nil {
			log.Printf("dashboard: make %s ready for a sign-in: %v", s.Name, err)
			http.Error(w, a.appTitle(s.Name)+" cannot be signed in to right now: "+err.Error()+"\n", http.StatusServiceUnavailable)
			return
		}
	}
	code, err := newSecret()
	if err != nil {
		http.Error(w, "could not sign in\n", http.StatusInternalServerError)
		return
	}
	if !trusted {
		// Closed by this sign-in, or by another since it was found open.
		if !a.window(s.Name, clientAddr(r), true) {
			a.refuseSignIn(w, r, s.Name)
			return
		}
		if err := a.keepSignIn(s.Name, r.UserAgent()); err != nil {
			log.Printf("dashboard: list a phone's sign-in to %s: %v", s.Name, err)
		}
	}
	a.mu.Lock()
	a.sweepGrants()
	a.oidcCodes[code] = oidcGrant{
		app: s.Name, redirect: back.String(), challenge: q.Get("code_challenge"), nonce: q.Get("nonce"),
		sub: acct.ID, user: user, name: acct.Name, at: a.now(),
	}
	a.mu.Unlock()
	v := url.Values{"code": {code}}
	if state := q.Get("state"); state != "" {
		v.Set("state", state)
	}
	back.RawQuery = v.Encode()
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, back.String(), http.StatusFound)
}

// sweepGrants forgets codes and access tokens past their time. Called with the lock held.
func (a *app) sweepGrants() {
	for k, g := range a.oidcCodes {
		if a.now().Sub(g.at) > oidcCodeLife {
			delete(a.oidcCodes, k)
		}
	}
	for k, g := range a.oidcTokens {
		if a.now().Sub(g.at) > oidcTokenLife {
			delete(a.oidcTokens, k)
		}
	}
}

// clientOf is the client a token request says it is, and its secret: in the Authorization header,
// each part form-encoded (RFC 6749, section 2.3.1), or in the form.
func clientOf(r *http.Request) (id, secret string) {
	if id, secret, ok := r.BasicAuth(); ok {
		if u, err := url.QueryUnescape(id); err == nil {
			id = u
		}
		if u, err := url.QueryUnescape(secret); err == nil {
			secret = u
		}
		return id, secret
	}
	return r.PostForm.Get("client_id"), r.PostForm.Get("client_secret")
}

// oidcError answers a token request that is refused, in the words the protocol gives it.
func oidcError(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	if status == http.StatusUnauthorized {
		w.Header().Set("WWW-Authenticate", `Basic realm="briard"`)
	}
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": code})
}

// oidcToken is the app's leg: a code, once, for an ID token and an access token. The client must
// know its secret, and the request the verifier of the challenge the code was made for. A code is
// spent by its first use, whoever made it and however it ends.
func (a *app) oidcToken(w http.ResponseWriter, r *http.Request, s routes.App, c *oidcClient) {
	if err := r.ParseForm(); err != nil {
		oidcError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	id, secret := clientOf(r)
	want, err := os.ReadFile(c.secret)
	kept := strings.TrimSpace(string(want))
	if err != nil || kept == "" || id != s.Name || subtle.ConstantTimeCompare([]byte(secret), []byte(kept)) != 1 {
		oidcError(w, http.StatusUnauthorized, "invalid_client")
		return
	}
	if r.PostForm.Get("grant_type") != "authorization_code" {
		oidcError(w, http.StatusBadRequest, "unsupported_grant_type")
		return
	}
	code := r.PostForm.Get("code")
	a.mu.Lock()
	a.sweepGrants()
	g, ok := a.oidcCodes[code]
	delete(a.oidcCodes, code)
	a.mu.Unlock()
	sum := sha256.Sum256([]byte(r.PostForm.Get("code_verifier")))
	verifier := base64.RawURLEncoding.EncodeToString(sum[:])
	if code == "" || !ok || g.app != s.Name || g.redirect != r.PostForm.Get("redirect_uri") ||
		subtle.ConstantTimeCompare([]byte(verifier), []byte(g.challenge)) != 1 {
		oidcError(w, http.StatusBadRequest, "invalid_grant")
		return
	}
	key, kid, err := a.oidcKey()
	access, err2 := newSecret()
	if err != nil || err2 != nil {
		log.Printf("dashboard: sign %s's token: %v", s.Name, errors.Join(err, err2))
		oidcError(w, http.StatusInternalServerError, "server_error")
		return
	}
	now := a.now()
	claims := map[string]any{
		"iss": oidcIssuer(s.Name), "sub": g.sub, "aud": s.Name,
		"iat": now.Unix(), "exp": now.Add(oidcTokenLife).Unix(),
	}
	if g.nonce != "" {
		claims["nonce"] = g.nonce
	}
	idToken, err := signRS256(key, kid, claims)
	if err != nil {
		log.Printf("dashboard: sign %s's token: %v", s.Name, err)
		oidcError(w, http.StatusInternalServerError, "server_error")
		return
	}
	g.at = now
	a.mu.Lock()
	a.oidcTokens[access] = g
	a.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"access_token": access, "token_type": "Bearer", "expires_in": int(oidcTokenLife / time.Second), "id_token": idToken,
	})
}

// oidcUserinfo says who an access token is for, to the app that was given it.
func (a *app) oidcUserinfo(w http.ResponseWriter, r *http.Request, s routes.App) {
	tok, bearer := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	a.mu.Lock()
	a.sweepGrants()
	g, ok := a.oidcTokens[tok]
	a.mu.Unlock()
	if !bearer || tok == "" || !ok || g.app != s.Name {
		w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token"`)
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"sub": g.sub, "preferred_username": g.user, "name": g.name,
		"email": oidcEmail(g.user), "email_verified": true,
	})
}

// oidcKeys is the key set: the boot's one key.
func (a *app) oidcKeys(w http.ResponseWriter) {
	key, kid, err := a.oidcKey()
	if err != nil {
		log.Printf("dashboard: the signing key: %v", err)
		http.Error(w, "no signing key\n", http.StatusInternalServerError)
		return
	}
	enc := base64.RawURLEncoding
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{{
		"kty": "RSA", "use": "sig", "alg": "RS256", "kid": kid,
		"n": enc.EncodeToString(key.N.Bytes()), "e": enc.EncodeToString(big.NewInt(int64(key.E)).Bytes()),
	}}})
}

// oidcKey is the boot's signing key and its id: the one kept at keyPath, or a new one, which is
// then kept there. Read once; the id is a digest of the public key, so the same key has the same
// id after a restart and a new key never an old one's.
func (a *app) oidcKey() (*rsa.PrivateKey, string, error) {
	a.keyOnce.Do(func() {
		var key *rsa.PrivateKey
		if raw, err := os.ReadFile(a.oidcKeyPath); err == nil {
			key, _ = x509.ParsePKCS1PrivateKey(raw)
		}
		if key == nil {
			var err error
			if key, err = rsa.GenerateKey(rand.Reader, 2048); err != nil {
				a.keyErr = err
				return
			}
			if err := atomicfile.Write(a.oidcKeyPath, x509.MarshalPKCS1PrivateKey(key), 0o600, 0o700); err != nil {
				a.keyErr = fmt.Errorf("keep the signing key: %w", err)
				return
			}
		}
		sum := sha256.Sum256(x509.MarshalPKCS1PublicKey(&key.PublicKey))
		a.key, a.kid = key, base64.RawURLEncoding.EncodeToString(sum[:8])
	})
	return a.key, a.kid, a.keyErr
}

// signRS256 is a JSON Web Token of claims, signed with key and naming it.
func signRS256(key *rsa.PrivateKey, kid string, claims map[string]any) (string, error) {
	enc := base64.RawURLEncoding
	head, _ := json.Marshal(map[string]string{"alg": "RS256", "typ": "JWT", "kid": kid})
	body, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	unsigned := enc.EncodeToString(head) + "." + enc.EncodeToString(body)
	sum := sha256.Sum256([]byte(unsigned))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	if err != nil {
		return "", err
	}
	return unsigned + "." + enc.EncodeToString(sig), nil
}

// openProvided sends a trusted browser to an app the provider signs in to, made ready first: the
// app's own page then goes to authorize, which finds this browser's session, and comes back
// signed in.
func (a *app) openProvided(w http.ResponseWriter, r *http.Request, name string) {
	c := appEntries[name].oidc
	s, ok := routedApp(a.routesPath, name)
	if c == nil || !ok {
		http.NotFound(w, r)
		return
	}
	if a.sayNeedsHTTPS(w, r, name) {
		return
	}
	acct, err := a.account()
	if err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	if c.user != nil {
		ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
		defer cancel()
		if _, err := c.user(a, ctx, s, acct); err != nil {
			log.Printf("dashboard: make %s ready to open: %v", name, err)
			http.Error(w, a.appTitle(name)+" cannot be opened right now: "+err.Error()+"\n", http.StatusServiceUnavailable)
			return
		}
	}
	scheme, host := a.nameFor(r, s)
	http.Redirect(w, r, scheme+"://"+host+c.open, http.StatusSeeOther)
}
