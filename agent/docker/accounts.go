package docker

// Arcane's sign-in, as the dashboard makes it ready and reads it.
//
// A browser is signed in by the dashboard as provider. What Arcane is told of the provider is
// the settings its entry leaves open, written through its API with its admin's key (KeyPath) at
// every Ready, which Arcane takes at once and keeps in its database: the provider's addresses,
// one of which a browser loads and so changes with the household's name, and its account
// merging. The household, Arcane's admin, can change them in its page too, and the next Ready
// writes them back. Arcane refuses a change of the provider's addresses unless the client's
// secret is given with it, so it is: the one its entry gives it, which Arcane leaves as it is.
//
// Its first admin is Arcane's own, made at its first start under the user's own username, with
// a password Arcane draws and writes beside its database (initialFile), to be changed at the
// first sign-in. It is kept for "On your phone", whose app signs in with a username and a
// password: at the first Ready briard signs in with that password, sets words in its place and
// keeps them beside the database, as Audiobookshelf's are kept, and gives the admin the user's
// address at the provider, which Arcane gives every admin it makes as `admin@localhost`. The
// provider's first sign-in then finds the admin by that address, verified, and links it; every
// later one finds it by the link. The file Arcane drew is removed once a sign-in has positively
// refused it, or once its words are replaced.
//
// Arcane finds an account by its address only with its account merging on, and with it on
// refuses any change of an address: so the claim turns it off before it gives the address, and
// the settings turn it on after.
//
// It rests on things of Arcane's own that an update could move: the file's name, the address
// it gives an admin, the merging's two rules, the secret asked with an address, and the API's
// paths and shapes.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"briard.io/shared/atomicfile"
)

// Files are Arcane's own, beside its database: the password it draws for its first admin, and
// the words briard last set as that admin's password.
const (
	initialFile = "initial-admin-password"
	wordsFile   = "briard-phone"
)

// defaultEmail is the address Arcane gives the admin it makes.
const defaultEmail = "admin@localhost"

// Provider is what Arcane is told of the provider. Authorize is the one address a browser
// loads; Token, Userinfo and Keys are asked by Arcane itself. Secret is the client's, which
// Arcane asks for with any change of an address.
type Provider struct {
	Issuer, Authorize, Token, Userinfo, Keys, Secret string
}

// Settings is the provider as Arcane's settings, with its account merging on: what Ready writes,
// and so what Arcane's entry must leave open, its secret apart.
func (p Provider) Settings() map[string]string {
	return map[string]string{
		"oidcIssuerUrl": p.Issuer, "oidcAuthorizationEndpoint": p.Authorize, "oidcTokenEndpoint": p.Token,
		"oidcUserinfoEndpoint": p.Userinfo, "oidcJwksEndpoint": p.Keys, SecretSetting: p.Secret,
		merging: "true",
	}
}

// SecretSetting is the client's secret among Arcane's settings, the one its entry gives it.
const SecretSetting = "oidcClientSecret"

// merging is Arcane's setting that merges an account the provider signs in with into an account
// of the same address.
const merging = "oidcMergeAccounts"

// ErrNotBriards is the admin's password no longer being the words briard set: someone changed
// it in Arcane, and only they know it.
var ErrNotBriards = errors.New("the admin's password in Arcane is no longer the one briard set, so it is the one you set there")

// Arcane is Arcane as the dashboard reaches it: at Base, its address on this guest, with Key,
// its admin's API key; its data in Data (ArcaneDataDir); Words makes a password a person types.
type Arcane struct {
	Base, Key, Data string
	Words           func() (string, error)
}

// Ready makes Arcane ready for a sign-in by the provider: its first admin, username's, given the
// password a phone is shown and email, the address the provider gives the user; and the
// provider in its settings.
func (z Arcane) Ready(ctx context.Context, username, email string, p Provider) error {
	if err := z.claim(ctx, username, email, p); err != nil {
		return err
	}
	return z.set(ctx, p.Settings())
}

// set writes settings of Arcane's sign-in. Arcane keeps a value equal to the one it has as it is.
func (z Arcane) set(ctx context.Context, settings map[string]string) error {
	if err := z.call(ctx, http.MethodPatch, "/api/settings/authentication", http.Header{"X-Api-Key": {z.Key}}, settings, nil); err != nil {
		return fmt.Errorf("write Arcane's sign-in settings: %w", err)
	}
	return nil
}

// claim makes the admin Arcane made briard's to show, while the password Arcane drew is there.
func (z Arcane) claim(ctx context.Context, username, email string, p Provider) error {
	initial, err := os.ReadFile(filepath.Join(z.Data, initialFile))
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err != nil:
		return fmt.Errorf("read the password Arcane drew: %w", err)
	}
	words, err := z.kept()
	if err != nil {
		return err
	}
	s, err := z.login(ctx, username, strings.TrimSpace(string(initial)))
	switch {
	case err == nil:
		if words == "" {
			if words, err = z.Words(); err != nil {
				return err
			}
			if err := atomicfile.Write(filepath.Join(z.Data, wordsFile), []byte(words), 0o600, 0o755); err != nil {
				return fmt.Errorf("keep your password in Arcane: %w", err)
			}
		}
		body := map[string]string{"currentPassword": strings.TrimSpace(string(initial)), "newPassword": words}
		if err := z.call(ctx, http.MethodPost, "/api/auth/password", s.bearer(), body, nil); err != nil {
			return fmt.Errorf("set your password in Arcane: %w", err)
		}
		fallthrough
	case errors.Is(err, errRefused) && words != "":
		// Words set before the address was: a change cut short.
		if s, err = z.login(ctx, username, words); errors.Is(err, errRefused) {
			break
		} else if err != nil {
			return err
		}
		if s.User.Email == defaultEmail {
			// With the provider: Arcane refuses a write that leaves its sign-in without one.
			off := p.Settings()
			off[merging] = "false"
			if err := z.set(ctx, off); err != nil {
				return err
			}
			if err := z.call(ctx, http.MethodPatch, "/api/users/"+s.User.ID, s.bearer(), map[string]string{"email": email}, nil); err != nil {
				return fmt.Errorf("give your account in Arcane your address: %w", err)
			}
		}
	case !errors.Is(err, errRefused):
		return err
	}
	// Refused, or replaced: no sign-in takes it any more.
	if err := os.Remove(filepath.Join(z.Data, initialFile)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("remove the password Arcane drew: %w", err)
	}
	return nil
}

// SignIn is what a phone's app signs in to Arcane with: the admin's username, and the words
// briard set, "" before the first Ready has set them. A password the household set itself is
// theirs, and briard cannot replace it without it (ErrNotBriards).
func (z Arcane) SignIn(ctx context.Context, username string) (string, error) {
	words, err := z.kept()
	if err != nil || words == "" {
		return "", err
	}
	if _, err := z.login(ctx, username, words); errors.Is(err, errRefused) {
		return "", ErrNotBriards
	} else if err != nil {
		return "", fmt.Errorf("try your password in Arcane: %w", err)
	}
	return words, nil
}

// kept is the words briard last set, "" when it keeps none.
func (z Arcane) kept() (string, error) {
	raw, err := os.ReadFile(filepath.Join(z.Data, wordsFile))
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	} else if err != nil {
		return "", fmt.Errorf("read your password in Arcane: %w", err)
	}
	return strings.TrimSpace(string(raw)), nil
}

// session is a sign-in's answer: the token, and who it is.
type session struct {
	Token string `json:"token"`
	User  struct {
		ID    string `json:"id"`
		Email string `json:"email"`
	} `json:"user"`
}

// bearer is the header a request signed in as s carries.
func (s session) bearer() http.Header { return http.Header{"Authorization": {"Bearer " + s.Token}} }

// login signs in to Arcane with a username and password.
func (z Arcane) login(ctx context.Context, username, password string) (session, error) {
	var out struct {
		Data session `json:"data"`
	}
	err := z.call(ctx, http.MethodPost, "/api/auth/login", nil, map[string]string{"username": username, "password": password}, &out)
	if err == nil && (out.Data.Token == "" || out.Data.User.ID == "") {
		err = errors.New("Arcane's sign-in answered no token")
	}
	return out.Data, err
}

// errRefused is Arcane answering that the caller is not signed in, or may not.
var errRefused = errors.New("Arcane refused the sign-in")

// call is one request to Arcane's API: a JSON body when there is one, the headers that sign it
// in, and the answer decoded into out when it is asked for.
func (z Arcane) call(ctx context.Context, method, path string, auth http.Header, body, out any) error {
	var send io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return err
		}
		send = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, z.Base+path, send)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range auth {
		req.Header[k] = v
	}
	resp, err := (&http.Client{Timeout: 15 * time.Second}).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusUnauthorized:
		return errRefused
	case resp.StatusCode != http.StatusOK:
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("%s %s answered %s: %s", method, path, resp.Status, strings.TrimSpace(string(msg)))
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(out)
}
