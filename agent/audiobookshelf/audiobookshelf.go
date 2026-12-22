// Package audiobookshelf is the product-side knowledge Briard holds about Audiobookshelf, the
// audiobook and podcast server: what it is told on this node, and how the user is signed in to it.
//
// Signed in by the dashboard's provider. Audiobookshelf reads its user from no header: a browser
// is signed in by OpenID Connect, with the dashboard as the provider, so it opens from the
// dashboard with no dialog. Its own "open the provider by yourself" setting stays off, because
// its phone app reads the same setting and would leave its own sign-in for the provider's the
// moment it connects; the dashboard's link starts the sign-in at its server instead (OpenPath). A
// phone's app signs in by the provider too, over https, which is all it takes it by; over http it
// signs in with Audiobookshelf's own password (accounts.go). Nothing of it is gated, and it checks
// every request itself.
//
// Nothing of its sign-in is in its environment: Audiobookshelf keeps those settings in its own
// database and takes them through its API, so the dashboard writes them there (accounts.go). What
// this package prepares on the node is the one thing the dashboard and Audiobookshelf must both
// hold, the client's secret.
package audiobookshelf

import (
	"context"
	"fmt"

	"briard.io/agent/appdir"
	"briard.io/shared/manifest"
)

// Name is Audiobookshelf's catalog slug. Everything in this package is keyed on it.
const Name = "audiobookshelf"

// Container is the catalog's name for its one container, which the dashboard keeps its two
// files in.
const Container = "app"

// Dir is Audiobookshelf's own directory on the guest; /run, so every boot re-derives it.
// SecretPath is the provider's secret for its client, the boot's: the dashboard reads it to
// check a token request, and tells Audiobookshelf the same value through its API.
const (
	Dir        = "/run/briard/audiobookshelf"
	SecretPath = Dir + "/oidc-secret"
)

// Books and Podcasts are the files-tier folders the household fills and Audiobookshelf reads, as
// the catalog entry names them; BooksPath and PodcastsPath are where its container sees them.
const (
	Books        = "audiobooks"
	Podcasts     = "podcasts"
	BooksPath    = "/audiobooks"
	PodcastsPath = "/podcasts"
)

// OpenPath is where the dashboard sends a browser to open it: the address its server starts a
// sign-in by the provider at, told to come back to its login page, which takes the token and
// goes on to the library. Never the login page asked to go to the provider by itself: that page
// draws its form before it leaves. Its web client lives under this prefix, and its server
// refuses a sign-in that would come back outside it.
const OpenPath = "/audiobookshelf/auth/openid?callback=/audiobookshelf/login"

// Callbacks are the paths, on its own names, its server takes the provider's answer at: the
// browser's, and the one its phone flow goes through.
var Callbacks = []string{"/auth/openid/callback", "/auth/openid/mobile-redirect"}

// Executor is the guest-side command runner this package needs.
type Executor interface {
	Run(ctx context.Context, name string, args ...string) ([]byte, error)
	WriteFile(path string, data []byte) error
	ReadFile(path string) ([]byte, error)
}

// Prepare keeps the boot's secret for the provider's client, readable by root alone. Kept, never
// minted anew at each converge: the dashboard has told a running Audiobookshelf the value, and a
// new one would leave it holding the old. /run ends it with the boot.
func Prepare(ctx context.Context, x Executor, m manifest.Manifest) error {
	if m.Name != Name {
		return nil
	}
	if _, err := x.Run(ctx, "mkdir", "-p", Dir); err != nil {
		return fmt.Errorf("audiobookshelf: %s: %w", Dir, err)
	}
	secret, fresh, err := appdir.Secret(x, SecretPath, 32)
	if err != nil {
		return fmt.Errorf("audiobookshelf: %w", err)
	}
	if !fresh {
		return nil
	}
	if err := appdir.Write(ctx, x, SecretPath, []byte(secret), "", "0400"); err != nil {
		return fmt.Errorf("audiobookshelf: %w", err)
	}
	return nil
}
