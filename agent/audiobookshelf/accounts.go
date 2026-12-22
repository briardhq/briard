package audiobookshelf

// Audiobookshelf's accounts and sign-in settings, as the dashboard reads and sets them.
//
// Made ready where a sign-in passes (Ready): at the dashboard's Open, at "On your phone" and at
// the provider's authorize. A fresh Audiobookshelf has no user and says so; its first one is made
// then, an admin under the user's own username, with words as its password, and its two
// libraries over the folders the household fills. After that the user is found by role, never
// kept: the admin is whoever Audiobookshelf's own database says is its root, read at every check,
// so a rename inside it, an undo or a restore of its data, and a backup of another
// Audiobookshelf applied inside it, are all followed.
//
// Briard can always act as that admin, with no password and nothing of its own stored in
// Audiobookshelf: the secret Audiobookshelf signs its sessions with is in its database, beside
// its users, and its image carries the database's own reader. So one command in its container
// reads the secret and the admin (credential), and briard signs a token itself, good for a few
// minutes, for each check. Whoever can run that command is root on this node already. The one
// time the token is refused is after a backup of another Audiobookshelf was applied inside it:
// the running one checks sessions with the secret it started with until it starts again
// (ErrStale). It rests
// on two things of Audiobookshelf's own that an update could move: the two tables read, and the
// token's shape.
//
// The sign-in settings are compared at every check and written when they differ: the provider's
// addresses change when the household's name gains or loses its certificate, and the client's
// secret with every boot. Audiobookshelf builds its client of the provider once and makes it
// again only when the method is turned off and on, so a change is two writes, the first with the
// method off.
//
// A phone's app signs in with the admin's username and password (SignIn). Audiobookshelf keeps
// only a hash, so the words briard sets are kept in Audiobookshelf's own data, beside its
// database, where an undo, a restore and an uninstall carry them as they carry the account. They
// are shown only while its own sign-in still takes them; otherwise the dialog offers a new
// password. That one sign-in is the only request of briard's that Audiobookshelf's limit on
// sign-ins counts.

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"
)

// Exec runs a command in Audiobookshelf's container, with stdin, and returns what it printed to
// stdout.
type Exec func(ctx context.Context, stdin string, args ...string) ([]byte, error)

// wordsFile is briard's one file in Audiobookshelf's own data: the words it last set as the
// admin's password.
const wordsFile = "/config/briard-phone"

// tokenLife is how long a token briard signs for itself is good for: one check's requests.
const tokenLife = 5 * time.Minute

// ButtonText is the provider's button on Audiobookshelf's own login page and in its phone app, in
// the words "On your phone" names the sign-in by.
const ButtonText = "Sign in with OpenID"

// mobileRedirects are where Audiobookshelf may hand a phone's sign-in back to: its own app, which
// is all it allows unless told, and AudioBooth, the app an iPhone is recommended.
var mobileRedirects = []string{"audiobookshelf://oauth", "audiobooth://oauth"}

// mobileURIs is the settings' list of them.
const mobileURIs = "authOpenIDMobileRedirectURIs"

// ErrStale is a running Audiobookshelf that does not take a token signed with the secret in its
// database: it took another database since it started, from a backup applied inside it, and
// checks sessions with the secret it started with until it starts again.
var ErrStale = errors.New("Audiobookshelf was given another database since it started, and briard can act in it again once it has restarted")

// ErrLimited is Audiobookshelf refusing a sign-in request because it has had too many.
var ErrLimited = errors.New("Audiobookshelf is taking no sign-ins for a few minutes; try again then")

// readAdmin prints, as JSON, the secret Audiobookshelf signs its sessions with and its root
// user, read from its database with the reader its image runs on, and nothing else of it. Read
// only, and patient with a write in progress.
const readAdmin = `
const sqlite3 = require("/app/node_modules/sqlite3");
const db = new sqlite3.Database("/config/absdatabase.sqlite", sqlite3.OPEN_READONLY, fail);
db.configure("busyTimeout", 5000);
function fail(e) { if (e) { console.error(e.message); process.exit(1); } }
db.get("SELECT value FROM settings WHERE key = ?", ["server-settings"], (e, s) => {
  fail(e || (!s && new Error("no server settings")));
  db.get("SELECT id, username FROM users WHERE type = ? AND isActive = 1", ["root"], (e2, u) => {
    fail(e2);
    const v = typeof s.value === "string" ? JSON.parse(s.value) : s.value;
    console.log(JSON.stringify({ secret: v.tokenSecret || "", id: u ? u.id : "", username: u ? u.username : "" }));
  });
});`

// Provider is what Audiobookshelf is told of the provider. Authorize is the one address a browser
// loads; Token, Userinfo and Keys are asked by Audiobookshelf itself.
type Provider struct {
	Issuer, Authorize, Token, Userinfo, Keys string
	Client, Secret                           string
}

// settings is the provider as Audiobookshelf's own settings name it, with what briard decides
// beside it: accounts are never made by a sign-in, an account with no link yet is found by its
// username, and the redirect address has no prefix.
func (p Provider) settings() map[string]any {
	return map[string]any{
		"authOpenIDIssuerURL":                p.Issuer,
		"authOpenIDAuthorizationURL":         p.Authorize,
		"authOpenIDTokenURL":                 p.Token,
		"authOpenIDUserInfoURL":              p.Userinfo,
		"authOpenIDJwksURL":                  p.Keys,
		"authOpenIDClientID":                 p.Client,
		"authOpenIDClientSecret":             p.Secret,
		"authOpenIDTokenSigningAlgorithm":    "RS256",
		"authOpenIDButtonText":               ButtonText,
		"authOpenIDAutoLaunch":               false,
		"authOpenIDAutoRegister":             false,
		"authOpenIDMatchExistingBy":          "username",
		"authOpenIDSubfolderForRedirectURLs": "",
	}
}

// methods is the settings' list of sign-in methods; both is Audiobookshelf's own password and
// the provider.
const methods = "authActiveAuthMethods"

var both = []string{"local", "openid"}

// Accounts is Audiobookshelf as the dashboard reaches it: at Base, its address on this guest,
// and through In, its container. Words makes a password a person types.
type Accounts struct {
	Base  string
	In    Exec
	Words func() (string, error)
}

// admin is Audiobookshelf's root user and a token briard signed as it.
type admin struct {
	ID, Username, token string
}

// Ready makes Audiobookshelf ready for a sign-in by the provider and returns its admin's
// username. username is the user's own, which a first account takes.
func (m Accounts) Ready(ctx context.Context, username string, p Provider) (string, error) {
	a, err := m.admin(ctx, username)
	if err != nil {
		return "", err
	}
	var now map[string]any
	if err := m.call(ctx, http.MethodGet, "/api/auth-settings", a.token, nil, &now); errors.Is(err, errRefused) {
		return "", ErrStale
	} else if err != nil {
		return "", fmt.Errorf("read Audiobookshelf's sign-in settings: %w", err)
	}
	want := p.settings()
	redirects, hasOurs := withOurs(now[mobileURIs])
	same := hasBoth(now[methods]) && hasOurs
	for k, v := range want {
		same = same && now[k] == v
	}
	if same {
		return a.Username, nil
	}
	// Off with the new values, then on: the client is made again only at the second.
	off := map[string]any{methods: []string{"local"}, mobileURIs: redirects}
	maps.Copy(off, want)
	for _, body := range []map[string]any{off, {methods: both}} {
		if err := m.call(ctx, http.MethodPatch, "/api/auth-settings", a.token, body, nil); err != nil {
			return "", fmt.Errorf("write Audiobookshelf's sign-in settings: %w", err)
		}
	}
	return a.Username, nil
}

// withOurs is a settings' list of redirect addresses with briard's among them, and whether they
// were already. The household's own, for another app, stay; its "*" allows them all, and stands
// alone.
func withOurs(v any) (list []string, had bool) {
	got, _ := v.([]any)
	for _, u := range got {
		if s, ok := u.(string); ok {
			list = append(list, s)
		}
	}
	if slices.Contains(list, "*") {
		return list, true
	}
	had = true
	for _, u := range mobileRedirects {
		if !slices.Contains(list, u) {
			list, had = append(list, u), false
		}
	}
	return list, had
}

// hasBoth says a settings' list of methods is the password and the provider.
func hasBoth(v any) bool {
	list, _ := v.([]any)
	var got []string
	for _, m := range list {
		if s, ok := m.(string); ok {
			got = append(got, s)
		}
	}
	slices.Sort(got)
	return slices.Equal(got, both)
}

// admin is Audiobookshelf's admin account, its root, with a token for it: the first user, made
// here when Audiobookshelf says it has none.
func (m Accounts) admin(ctx context.Context, username string) (admin, error) {
	var status struct {
		IsInit bool `json:"isInit"`
	}
	if err := m.call(ctx, http.MethodGet, "/status", "", nil, &status); err != nil {
		return admin{}, fmt.Errorf("ask Audiobookshelf whether it is set up: %w", err)
	}
	if status.IsInit {
		return m.credential(ctx)
	}
	return m.first(ctx, username)
}

// first sets a fresh Audiobookshelf up: its first user, under username with words for a
// password, and a library over each folder the household fills, which nobody should have to
// name a path in a container for. The words are kept before the user is made, so an
// Audiobookshelf whose first user exists always has them beside it.
func (m Accounts) first(ctx context.Context, username string) (admin, error) {
	words, err := m.Words()
	if err != nil {
		return admin{}, err
	}
	if err := m.keep(ctx, words); err != nil {
		return admin{}, err
	}
	body := map[string]any{"newRoot": map[string]string{"username": username, "password": words}}
	if err := m.call(ctx, http.MethodPost, "/init", "", body, nil); err != nil {
		return admin{}, fmt.Errorf("make your account in Audiobookshelf: %w", err)
	}
	a, err := m.credential(ctx)
	if err != nil {
		return admin{}, err
	}
	for _, lib := range []struct{ name, path, media string }{{"Audiobooks", BooksPath, "book"}, {"Podcasts", PodcastsPath, "podcast"}} {
		body := map[string]any{"name": lib.name, "mediaType": lib.media, "folders": []map[string]string{{"fullPath": lib.path}}}
		if err := m.call(ctx, http.MethodPost, "/api/libraries", a.token, body, nil); err != nil {
			return admin{}, fmt.Errorf("make Audiobookshelf's %s library: %w", lib.name, err)
		}
	}
	return a, nil
}

// credential reads Audiobookshelf's root user and its signing secret off its own database and
// signs a token as that user. Only an answer the reader printed is believed: a container that
// cannot be asked, or a database it cannot read, is an error and never an Audiobookshelf with
// no admin.
func (m Accounts) credential(ctx context.Context) (admin, error) {
	out, err := m.In(ctx, "", "node", "-e", readAdmin)
	if err != nil {
		return admin{}, fmt.Errorf("read Audiobookshelf's admin from its database: %w", err)
	}
	var got struct {
		Secret, ID, Username string
	}
	if err := json.Unmarshal(out, &got); err != nil {
		return admin{}, fmt.Errorf("read Audiobookshelf's admin from its database: %w", err)
	}
	switch {
	case got.ID == "" || got.Username == "":
		return admin{}, errors.New("Audiobookshelf's accounts hold no admin")
	case got.Secret == "":
		return admin{}, errors.New("Audiobookshelf's database holds no signing secret; it may be given one from outside, which briard does not read")
	}
	now := time.Now()
	return admin{ID: got.ID, Username: got.Username, token: signHS256(got.Secret, map[string]any{
		"userId": got.ID, "username": got.Username, "type": "access", "iat": now.Unix(), "exp": now.Add(tokenLife).Unix(),
	})}, nil
}

// signHS256 is a JSON Web Token of claims, signed with secret as Audiobookshelf signs its own.
func signHS256(secret string, claims map[string]any) string {
	enc := base64.RawURLEncoding
	head, _ := json.Marshal(map[string]string{"alg": "HS256", "typ": "JWT"})
	body, _ := json.Marshal(claims)
	unsigned := enc.EncodeToString(head) + "." + enc.EncodeToString(body)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(unsigned))
	return unsigned + "." + enc.EncodeToString(mac.Sum(nil))
}

// SignIn is what a phone's app signs in to Audiobookshelf with: the admin's username, and the
// password, "" when no kept words sign in any more. `replace` first sets new words and keeps
// them. The password returned is one Audiobookshelf's own sign-in took, never the one briard
// meant to set. username is the user's own, as for Ready.
func (m Accounts) SignIn(ctx context.Context, username string, replace bool) (string, string, error) {
	a, err := m.admin(ctx, username)
	if err != nil {
		return "", "", err
	}
	words := ""
	if replace {
		if words, err = m.Words(); err != nil {
			return "", "", err
		}
		if err := m.call(ctx, http.MethodPatch, "/api/users/"+a.ID, a.token, map[string]string{"password": words}, nil); errors.Is(err, errRefused) {
			return "", "", ErrStale
		} else if err != nil {
			return "", "", fmt.Errorf("set your password in Audiobookshelf: %w", err)
		}
		if err := m.keep(ctx, words); err != nil {
			return "", "", err
		}
	} else if words, err = m.kept(ctx); err != nil || words == "" {
		// No words kept: a password the household set itself is theirs, and only the button
		// replaces it.
		return a.Username, "", err
	}
	err = m.call(ctx, http.MethodPost, "/login", "", map[string]string{"username": a.Username, "password": words}, nil)
	switch {
	case errors.Is(err, errRefused) && !replace:
		return a.Username, "", nil
	case err != nil:
		return "", "", fmt.Errorf("try your password in Audiobookshelf: %w", err)
	}
	return a.Username, words, nil
}

// kept is the words briard last set, "" when it keeps none. A container that cannot be asked
// fails, and a failure is never taken for no words.
func (m Accounts) kept(ctx context.Context) (string, error) {
	out, err := m.In(ctx, "", "sh", "-c", `[ ! -e "$1" ] || cat "$1"`, "sh", wordsFile)
	if err != nil {
		return "", fmt.Errorf("read your password in Audiobookshelf: %w", err)
	}
	return strings.TrimSpace(string(out)), nil
}

// keep writes the words there. On the replicated volume, where stopping the guest is a power
// cut: written beside, renamed over and synced, as any fact whose only copy is the file.
func (m Accounts) keep(ctx context.Context, words string) error {
	if _, err := m.In(ctx, words, "sh", "-c", `umask 077 && cat > "$1.new" && mv -f "$1.new" "$1" && sync -f "$1"`, "sh", wordsFile); err != nil {
		return fmt.Errorf("keep your password in Audiobookshelf: %w", err)
	}
	return nil
}

// errRefused is Audiobookshelf answering that the caller is not signed in, or may not.
var errRefused = errors.New("Audiobookshelf refused the sign-in")

// call is one request to Audiobookshelf's API: a JSON body when there is one, a bearer when
// there is one, and the answer decoded into out when it is asked for.
func (m Accounts) call(ctx context.Context, method, path, bearer string, body, out any) error {
	var send io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return err
		}
		send = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, m.Base+path, send)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := (&http.Client{Timeout: 15 * time.Second}).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return errRefused
	case resp.StatusCode == http.StatusTooManyRequests:
		return ErrLimited
	case resp.StatusCode != http.StatusOK:
		return fmt.Errorf("%s %s answered %s", method, path, resp.Status)
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(out)
}
