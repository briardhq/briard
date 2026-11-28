package audiobookshelf

// Audiobookshelf's accounts and sign-in settings, as the dashboard reads and sets them, all
// through Audiobookshelf's own API.
//
// Made ready where a sign-in passes (Ready): at the dashboard's Open, at "On your phone" and at
// the provider's authorize. A fresh Audiobookshelf has no user and says so; its first one is made
// then, an admin under the user's own username, with words as its password, and its two
// libraries over the folders the household fills. After that the user is found by role, never
// kept: the admin is whoever Audiobookshelf's own list says is its root, read at every check, so
// a rename inside it, an undo or a restore of its data is followed.
//
// The sign-in settings are compared at every check and written when they differ: the provider's
// addresses change when the household's name gains or loses its certificate, and the client's
// secret with every boot. Audiobookshelf builds its client of the provider once and makes it
// again only when the method is turned off and on, so a change is two writes, the first with the
// method off.
//
// Briard works through an API key of the admin's, made with the first user and kept in
// Audiobookshelf's own data, beside its database, so an undo, a restore and an uninstall carry it
// as they carry the account it belongs to. A key is off Audiobookshelf's limit on sign-in
// requests, which counts every one of them and which a household's own devices share. When the
// key is gone or refused, the kept words sign in once and make another.
//
// A phone's app signs in with the admin's username and password (SignIn). Audiobookshelf keeps
// only a hash, so the words are kept beside the key, and shown only while its own sign-in still
// takes them; otherwise the dialog offers a new password.

import (
	"bytes"
	"context"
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

// keyFile and wordsFile are briard's two files in Audiobookshelf's own data: the API key it
// works through, and the words it last set as the admin's password.
const (
	keyFile   = "/config/briard-key"
	wordsFile = "/config/briard-phone"
)

// keyName is what briard's API key is called in Audiobookshelf's own list of them.
const keyName = "briard"

// ButtonText is the provider's button on Audiobookshelf's own login page.
const ButtonText = "Briard"

// ErrLimited is Audiobookshelf refusing a sign-in request because it has had too many.
var ErrLimited = errors.New("Audiobookshelf is taking no sign-ins for a few minutes; try again then")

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

// user is one of Audiobookshelf's accounts, as its own list says it.
type user struct {
	ID       string `json:"id"`
	Username string `json:"username"`
	Type     string `json:"type"`
}

// Ready makes Audiobookshelf ready for a sign-in by the provider and returns its admin's
// username. username is the user's own, which a first account takes.
func (m Accounts) Ready(ctx context.Context, username string, p Provider) (string, error) {
	key, admin, err := m.admin(ctx, username)
	if err != nil {
		return "", err
	}
	var now map[string]any
	if err := m.call(ctx, http.MethodGet, "/api/auth-settings", key, nil, &now); err != nil {
		return "", fmt.Errorf("read Audiobookshelf's sign-in settings: %w", err)
	}
	want := p.settings()
	same := hasBoth(now[methods])
	for k, v := range want {
		same = same && now[k] == v
	}
	if same {
		return admin.Username, nil
	}
	// Off with the new values, then on: the client is made again only at the second.
	off := map[string]any{methods: []string{"local"}}
	maps.Copy(off, want)
	for _, body := range []map[string]any{off, {methods: both}} {
		if err := m.call(ctx, http.MethodPatch, "/api/auth-settings", key, body, nil); err != nil {
			return "", fmt.Errorf("write Audiobookshelf's sign-in settings: %w", err)
		}
	}
	return admin.Username, nil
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

// admin is briard's API key and Audiobookshelf's admin account, its root: the first user, made
// here when there is none.
func (m Accounts) admin(ctx context.Context, username string) (string, user, error) {
	var status struct {
		IsInit bool `json:"isInit"`
	}
	if err := m.call(ctx, http.MethodGet, "/status", "", nil, &status); err != nil {
		return "", user{}, fmt.Errorf("ask Audiobookshelf whether it is set up: %w", err)
	}
	key := ""
	if !status.IsInit {
		var err error
		if key, err = m.first(ctx, username); err != nil {
			return "", user{}, err
		}
	} else {
		kept, err := m.kept(ctx, keyFile)
		if err != nil {
			return "", user{}, err
		}
		key = kept
	}
	list, err := m.users(ctx, key)
	if errors.Is(err, errRefused) {
		// No key, or one Audiobookshelf no longer takes: the kept words sign in and make another.
		words, werr := m.kept(ctx, wordsFile)
		if werr != nil {
			return "", user{}, werr
		}
		if key, err = m.newKey(ctx, username, words); err != nil {
			return "", user{}, fmt.Errorf("Audiobookshelf has an admin account briard cannot sign in to (%w); undo Audiobookshelf to before that, or reinstall it", err)
		}
		list, err = m.users(ctx, key)
	}
	if err != nil {
		return "", user{}, fmt.Errorf("list Audiobookshelf's accounts: %w", err)
	}
	for _, u := range list {
		if u.Type == "root" && u.Username != "" {
			return key, u, nil
		}
	}
	return "", user{}, errors.New("Audiobookshelf's accounts hold no admin")
}

// first sets a fresh Audiobookshelf up: its first user, under username with words for a
// password; briard's key; and a library over each folder the household fills, which nobody
// should have to name a path in a container for. The words are kept before the user is made, so
// an Audiobookshelf whose first user exists always has them beside it.
func (m Accounts) first(ctx context.Context, username string) (string, error) {
	words, err := m.Words()
	if err != nil {
		return "", err
	}
	if err := m.keep(ctx, wordsFile, words); err != nil {
		return "", err
	}
	body := map[string]any{"newRoot": map[string]string{"username": username, "password": words}}
	if err := m.call(ctx, http.MethodPost, "/init", "", body, nil); err != nil {
		return "", fmt.Errorf("make your account in Audiobookshelf: %w", err)
	}
	key, err := m.newKey(ctx, username, words)
	if err != nil {
		return "", err
	}
	for _, lib := range []struct{ name, path, media string }{{"Audiobooks", BooksPath, "book"}, {"Podcasts", PodcastsPath, "podcast"}} {
		body := map[string]any{"name": lib.name, "mediaType": lib.media, "folders": []map[string]string{{"fullPath": lib.path}}}
		if err := m.call(ctx, http.MethodPost, "/api/libraries", key, body, nil); err != nil {
			return "", fmt.Errorf("make Audiobookshelf's %s library: %w", lib.name, err)
		}
	}
	return key, nil
}

// newKey signs in with a username and password, once, makes briard's API key and keeps it.
func (m Accounts) newKey(ctx context.Context, username, password string) (string, error) {
	if password == "" {
		return "", errors.New("no password of briard's is kept for it")
	}
	var in struct {
		User struct {
			ID          string `json:"id"`
			AccessToken string `json:"accessToken"`
		} `json:"user"`
	}
	if err := m.call(ctx, http.MethodPost, "/login", "", map[string]string{"username": username, "password": password}, &in); err != nil {
		return "", fmt.Errorf("sign in to Audiobookshelf: %w", err)
	}
	var made struct {
		APIKey struct {
			Key string `json:"apiKey"`
		} `json:"apiKey"`
	}
	body := map[string]any{"name": keyName, "userId": in.User.ID, "isActive": true}
	if err := m.call(ctx, http.MethodPost, "/api/api-keys", in.User.AccessToken, body, &made); err != nil {
		return "", fmt.Errorf("make briard's key in Audiobookshelf: %w", err)
	}
	if made.APIKey.Key == "" {
		return "", errors.New("Audiobookshelf made briard a key and did not say it")
	}
	return made.APIKey.Key, m.keep(ctx, keyFile, made.APIKey.Key)
}

// users is Audiobookshelf's list of accounts, by key: errRefused for no key or one it does not
// take.
func (m Accounts) users(ctx context.Context, key string) ([]user, error) {
	if key == "" {
		return nil, errRefused
	}
	var out struct {
		Users []user `json:"users"`
	}
	if err := m.call(ctx, http.MethodGet, "/api/users", key, nil, &out); err != nil {
		return nil, err
	}
	return out.Users, nil
}

// SignIn is what a phone's app signs in to Audiobookshelf with: the admin's username, and the
// password, "" when no kept words sign in any more. `replace` first sets new words and keeps
// them. The password returned is one Audiobookshelf's own sign-in took, never the one briard
// meant to set. username is the user's own, as for Ready.
func (m Accounts) SignIn(ctx context.Context, username string, replace bool) (string, string, error) {
	key, admin, err := m.admin(ctx, username)
	if err != nil {
		return "", "", err
	}
	words := ""
	if replace {
		if words, err = m.Words(); err != nil {
			return "", "", err
		}
		if err := m.call(ctx, http.MethodPatch, "/api/users/"+admin.ID, key, map[string]string{"password": words}, nil); err != nil {
			return "", "", fmt.Errorf("set your password in Audiobookshelf: %w", err)
		}
		if err := m.keep(ctx, wordsFile, words); err != nil {
			return "", "", err
		}
	} else if words, err = m.kept(ctx, wordsFile); err != nil || words == "" {
		// No words kept: a password the household set itself is theirs, and only the button
		// replaces it.
		return admin.Username, "", err
	}
	err = m.call(ctx, http.MethodPost, "/login", "", map[string]string{"username": admin.Username, "password": words}, nil)
	switch {
	case errors.Is(err, errRefused) && !replace:
		return admin.Username, "", nil
	case err != nil:
		return "", "", fmt.Errorf("try your password in Audiobookshelf: %w", err)
	}
	return admin.Username, words, nil
}

// kept is one of briard's files in Audiobookshelf's data, "" for one that is not there. A
// container that cannot be asked fails, and a failure is never taken for no file.
func (m Accounts) kept(ctx context.Context, path string) (string, error) {
	out, err := m.In(ctx, "", "sh", "-c", `[ ! -e "$1" ] || cat "$1"`, "sh", path)
	if err != nil {
		return "", fmt.Errorf("read briard's file in Audiobookshelf: %w", err)
	}
	return strings.TrimSpace(string(out)), nil
}

// keep writes one of briard's files there. On the replicated volume, where stopping the guest is
// a power cut: written beside, renamed over and synced, as any fact whose only copy is the file.
func (m Accounts) keep(ctx context.Context, path, value string) error {
	if _, err := m.In(ctx, value, "sh", "-c", `umask 077 && cat > "$1.new" && mv -f "$1.new" "$1" && sync -f "$1"`, "sh", path); err != nil {
		return fmt.Errorf("keep briard's file in Audiobookshelf: %w", err)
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
