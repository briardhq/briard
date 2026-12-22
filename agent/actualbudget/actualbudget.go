// Package actualbudget is the product-side knowledge Briard holds about Actual Budget, the
// household budget: what it is told on this node, and how the user is signed in to it.
//
// Signed in by the dashboard's provider, in a browser and in a phone's app alike: Actual has its
// own OpenID Connect sign-in, and nothing of it is gated, since it checks every request itself.
// It has no password here: OpenID is its one way in, its first sign-in makes the user its owner,
// and it makes nobody else's account.
//
// What it is told is in two places, by how long it holds. Its settings file, written by Prepare
// and bound read-only where Actual looks for it with nothing to say otherwise, says that OpenID
// is the only sign-in, which is true on every node. Who the provider is changes with the
// household's name and with the boot, and Actual keeps that in its own database, read at every
// sign-in: the dashboard writes it there (accounts.go). Given in the file, Actual would take it
// at its start alone.
//
// It runs only over https: its page needs cross-origin isolation, which a browser gives only to a
// secure origin. The dashboard opens it on the household's casa name and nowhere else.
package actualbudget

import (
	"context"
	"encoding/json"
	"fmt"

	"briard.io/agent/appdir"
	"briard.io/shared/manifest"
)

// Name is Actual Budget's catalog slug. Everything in this package is keyed on it.
const Name = "actual-budget"

// Container is the catalog's name for Actual's one container, which the dashboard runs Actual's
// own Node in.
const Container = "app"

// Dir is Actual's own directory on the guest; /run, so every boot re-derives it. ConfigPath is
// its settings there, bound read-only at ConfigMount, where Actual reads them. SecretPath is the
// provider's secret for its client, the boot's: the dashboard reads it to check a token request,
// and writes the same value into Actual's database.
const (
	Dir         = "/run/briard/" + Name
	ConfigPath  = Dir + "/config.json"
	ConfigMount = "/app/config.json"
	SecretPath  = Dir + "/oidc-secret"
)

// DataMount is where the entry mounts the app's data, the data directory config.json names.
const DataMount = "/data"

// OpenPath is where the dashboard sends a browser to open Actual, whose page goes on to its
// sign-in when it has none. Callbacks are the paths, on its own names, the provider's answer comes
// back to.
const OpenPath = "/"

var Callbacks = []string{"/openid/callback"}

// Executor is the guest-side command runner Prepare needs.
type Executor interface {
	Run(ctx context.Context, name string, args ...string) ([]byte, error)
	WriteFile(path string, data []byte) error
	ReadFile(path string) ([]byte, error)
}

// config is Actual's settings, the same on every node: OpenID and no other sign-in, and the data
// where the entry mounts it.
func config() ([]byte, error) {
	return json.Marshal(map[string]any{
		"loginMethod":         "openid",
		"allowedLoginMethods": []string{"openid"},
		"enforceOpenId":       true,
		"dataDir":             DataMount,
	})
}

// Volumes is the bind Actual's container needs beyond its own data: its settings, read-only.
func Volumes(m manifest.Manifest, c manifest.Container) []string {
	if m.Name != Name || !c.Primary {
		return nil
	}
	return []string{ConfigPath + ":" + ConfigMount + ":ro"}
}

// Prepare writes Actual's settings and keeps the boot's secret for the provider's client, before
// the container starts. The secret is kept, never minted anew at each converge: the dashboard has
// told a running Actual the value, and a new one would leave it holding the old.
func Prepare(ctx context.Context, x Executor, m manifest.Manifest) error {
	if m.Name != Name {
		return nil
	}
	conf, err := config()
	if err != nil {
		return fmt.Errorf("actual-budget: %w", err)
	}
	if _, err := x.Run(ctx, "mkdir", "-p", Dir); err != nil {
		return fmt.Errorf("actual-budget: %s: %w", Dir, err)
	}
	if err := appdir.Write(ctx, x, ConfigPath, conf, "", "0644"); err != nil {
		return fmt.Errorf("actual-budget: %w", err)
	}
	secret, fresh, err := appdir.Secret(x, SecretPath, 32)
	if err != nil {
		return fmt.Errorf("actual-budget: %w", err)
	}
	if !fresh {
		return nil
	}
	if err := appdir.Write(ctx, x, SecretPath, []byte(secret), "", "0400"); err != nil {
		return fmt.Errorf("actual-budget: %w", err)
	}
	return nil
}
