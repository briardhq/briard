// Package actualbudget is the product-side knowledge Briard holds about Actual Budget, the
// household budget: what it is told on this node, and how the reverse proxy signs the user into it.
//
// Signed in by the reverse proxy, by header. Actual's header sign-in carries its server password
// itself, in X-Actual-Password, and Actual takes it only from the addresses it is told to trust
// for it: here the one address the reverse proxy reaches the pod network from. The password is
// briard's, made once and never typed, and the reverse proxy sends it on every request it lets
// through with the dashboard's session (shared/routes: Gate, GateHeader). Actual has one
// anonymous admin under the password and header sign-ins, so there is no username to send: the
// one the reverse proxy adds beside it is ignored.
//
// Actual keeps the password only as a hash in its own data, so the password the reverse proxy
// sends has to be the one that database was given. It is kept beside that database, in the app's
// data area (KeyPath), so an undo or a restore takes the two back together. The dashboard makes
// Actual ready at every check of a session (accounts.go): the password made and set the first
// time, and set again whenever Actual refuses it.
//
// Its settings are a file: Prepare writes config.json, bound read-only where Actual looks for it
// with nothing to say otherwise. A file and not the container's environment, because the address
// to trust is this node's, and the environment is the catalog's, the same on every node.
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
// own scripts in.
const Container = "app"

// Dir is Actual's own directory on the guest; /run, so every boot re-derives it. ConfigPath is
// its settings there, bound read-only at ConfigMount, where Actual reads them.
const (
	Dir         = "/run/briard/" + Name
	ConfigPath  = Dir + "/config.json"
	ConfigMount = "/app/config.json"
)

// DataRoot is the app's data area on the guest, the same path agent/quadlet derives for it
// (checked there): this package cannot import that one, which imports the registry of apps.
// DataMount is where the entry mounts it, the data directory config.json names.
const (
	DataRoot  = "/var/lib/briard/data/" + Name
	DataMount = "/data"
)

// KeyPath is the server password the reverse proxy sends Actual, in PasswordHeader. In the data
// area and out of the container's sight: rolled back with the database that holds its hash.
const (
	KeyPath        = DataRoot + "/.server-password"
	PasswordHeader = "X-Actual-Password"
)

// SessionPath is the one session of Actual's the dashboard keeps to see that the password still
// signs in without making a new session at every check (accounts.go). On /run: a boot without it
// signs in once.
const SessionPath = Dir + "/session"

// Executor is the guest-side command runner Prepare needs.
type Executor interface {
	Run(ctx context.Context, name string, args ...string) ([]byte, error)
	WriteFile(path string, data []byte) error
}

// Config is Actual's settings on a node whose reverse proxy reaches the pod network from trusted:
// the header sign-in and no other, taken from that one address, and the data where the entry
// mounts it (which Actual's own scripts, run in its container, find by this file too).
func Config(trusted string) ([]byte, error) {
	return json.Marshal(map[string]any{
		"loginMethod":         "header",
		"allowedLoginMethods": []string{"header"},
		"trustedAuthProxies":  []string{trusted + "/32"},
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

// Prepare writes Actual's settings on this node, before the container starts. trusted is the
// address the reverse proxy reaches the pod network from. The file holds no secret; it is written
// beside and renamed over, so a container that starts mid-Prepare never reads half of it.
func Prepare(ctx context.Context, x Executor, m manifest.Manifest, trusted string) error {
	if m.Name != Name {
		return nil
	}
	if trusted == "" {
		return fmt.Errorf("actual-budget: no address for the reverse proxy on the pod network")
	}
	conf, err := Config(trusted)
	if err != nil {
		return fmt.Errorf("actual-budget: %w", err)
	}
	if _, err := x.Run(ctx, "mkdir", "-p", Dir); err != nil {
		return fmt.Errorf("actual-budget: %s: %w", Dir, err)
	}
	if err := appdir.Write(ctx, x, ConfigPath, conf, "", "0644"); err != nil {
		return fmt.Errorf("actual-budget: %w", err)
	}
	return nil
}
