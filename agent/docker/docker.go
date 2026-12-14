// Package docker is the product-side knowledge Briard holds about one catalogued app: a Docker
// engine, nested in a podman container, with Arcane beside it as its viewer. A household runs any
// container or Compose project there, the ones the catalog lacks.
//
// The engine asks more of the guest than any other app: every capability, the paths podman
// masks unmasked, and a command of its own. None of it can come from the manifest, whose schema
// withholds host binds and privilege on purpose so that a catalog entry cannot ask for the
// guest; it comes from here, keyed on the catalog name, as every app's binds do. It is against
// accidents, not malice: a household's container can reach the guest through this one, as it
// could reach any Docker host it runs on.
//
// The engine's root is read-only. What it can write is its mounts: the store (the images and
// the containers' layers), unversioned; the volumes and the projects directory, in the data
// tier; /files, the household's. A bind of any other absolute path then fails when the container
// is created, in Docker's own words, rather than landing in the engine's own layer and being
// lost at its next update. Three binds a Compose file commonly asks for are given so that they
// succeed: the time zone files, which the image lacks, and the Docker socket at its usual path,
// a second socket the engine listens on.
//
// Arcane is ours, as FileBrowser is in Files: its entry sets in its environment every setting
// the product relies on, which Arcane then locks in its page, and leaves the rest to the
// household, Arcane's admin. The product gives it beyond them the key its database is encrypted
// with, and its sign-in: the dashboard is its provider, and writes the provider's settings
// through Arcane's API with the admin's key (accounts.go).
package docker

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"strings"

	"briard.io/agent/appdir"
	"briard.io/shared/manifest"
)

// Name is the app's catalog slug. Everything in this package is keyed on it.
const Name = "docker"

// The app's two containers, as the catalog entry names them. The engine is listed first: it is
// the first that mounts the data, so it takes the app's start member and Arcane starts after it.
const (
	EngineContainer = "engine"
	ArcaneContainer = "arcane"
)

// Dir is the product's directory for the app on the guest, under /run so every boot derives it
// again. It holds the engine's socket and the time zone file, and it is bound into the engine
// and Arcane at SocketMount, where the socket is the one both, and the guest agent, reach the
// engine by. A directory and not the socket file: the socket does not exist until the engine
// has started, and podman makes a missing bind source a directory.
const Dir = "/run/briard/docker"

// SocketMount is where Dir appears in both containers, and Socket the engine's socket there.
const (
	SocketMount = "/run/briard"
	Socket      = SocketMount + "/docker.sock"
)

// HostSocket is the engine's socket as the guest sees it.
const HostSocket = Dir + "/docker.sock"

// SecretPath is the provider's secret for Arcane's client, the boot's: the dashboard reads it to
// check a token request, and Arcane reads it at SocketMount, as arcaneUser and nobody else.
const SecretPath = Dir + "/oidc-secret"

// KeyPath is the key to Arcane's API, the boot's: Arcane gives it at its every start to the admin
// it made, and the dashboard writes Arcane's sign-in settings with it. Arcane takes a key only in
// its own form, apiKeyPrefix and then the key.
const (
	KeyPath      = Dir + "/api-key"
	apiKeyPrefix = "arc_"
)

// arcaneUser is the user Arcane runs as: its image starts as root and starts itself again as
// this one, its default when no PUID is given, so a file it reads after that must be its own.
const arcaneUser = "65532:65532"

// OpenPath is where the dashboard sends a browser to open Arcane: its page that asks Arcane for
// the provider's address and goes there at once. Callbacks are the paths, on its own names, the
// provider's answer comes back to.
const OpenPath = "/oidc/login"

var Callbacks = []string{"/auth/oidc/callback"}

// timezonePath is /etc/timezone for the engine, written by Prepare. The guest sets no time zone
// of its own (it keeps UTC), and a Compose file that binds /etc/timezone or /etc/localtime has
// to find a file there: on a read-only root a missing bind source fails the container. The
// localtime is the guest's own zone file for UTC.
const (
	timezonePath = Dir + "/timezone"
	localtime    = "/etc/zoneinfo/UTC"
)

// AddressPool is the range the engine carves its networks from, a /24 each. 172.16.0.0/12 is
// the range the node's own draw leaves to Docker (agent/subnet), and naming it keeps the engine
// off its fallback, 192.168.0.0/16, the range a household's LAN is most often on: the pod shares
// the guest's network, so a Docker network there would hide part of the LAN from the guest.
const AddressPool = "172.16.0.0/12"

// EngineCommand is the engine's command line, which Docker's catalog entry gives it and the
// catalog's test holds the entry to. Given whole because the image's entrypoint, given none, also
// listens on TCP on every interface, which under host networking is the household's LAN. Two sockets: the one Arcane and the guest agent share, and the usual path inside the
// engine, which a container that binds /var/run/docker.sock is given. The classic overlay2
// store, named: Docker 29 would otherwise keep its images in containerd's store, and on a btrfs
// filesystem its classic drivers pick btrfs, a subvolume per layer. And a config file the guest
// writes before every start (record.go), which holds the engine's own start of its containers
// when a reconcile is due.
func EngineCommand() []string {
	return []string{
		"dockerd",
		"--host=unix://" + Socket,
		"--host=unix:///var/run/docker.sock",
		"--storage-driver=overlay2",
		"--feature=containerd-snapshotter=false",
		"--config-file=" + ConfigMount,
		"--default-address-pool=base=" + AddressPool + ",size=24",
		fmt.Sprintf("--shutdown-timeout=%d", shutdownSeconds),
	}
}

// shutdownSeconds is how long the engine waits, at its own stop, for its containers to stop;
// each is given its own stop timeout first (10 s unless its Compose file says otherwise), and
// one whose process ignores SIGTERM takes all of it. StopSeconds is how long podman waits for
// the engine before it kills it, longer, so that a stop of the app is a clean stop of the engine
// and its member says quiesced.
const (
	shutdownSeconds = 20
	StopSeconds     = 30
)

// DataRoot is the app's data area on the guest, the same path agent/quadlet derives for it
// (checked there): this package cannot import that one, which imports the registry of apps.
const DataRoot = "/var/lib/briard/data/" + Name

// ArcaneData is where Arcane keeps its database, ArcaneDir the directory of the data area its
// mount there names, ArcaneDataDir that directory on the guest, and KeyFile the key the
// database is encrypted with, beside it.
const (
	ArcaneData    = "/app/data"
	ArcaneDir     = "arcane"
	ArcaneDataDir = DataRoot + "/" + ArcaneDir
	KeyFile       = ".encryption-key"
)

// Files is the files-tier folder the engine sees as /files: the household's, filled through
// Files or the drive and read by its containers.
const Files = "files"

// Executor is the guest-side command runner. ReadFile's error for a missing file is one
// os.IsNotExist recognises.
type Executor interface {
	Run(ctx context.Context, name string, args ...string) ([]byte, error)
	WriteFile(path string, data []byte) error
	ReadFile(path string) ([]byte, error)
}

// Volumes are the binds each container needs beyond its own mounts: the socket's directory for
// both, and the time zone files for the engine.
func Volumes(m manifest.Manifest, c manifest.Container) []string {
	if m.Name != Name {
		return nil
	}
	switch c.Name {
	case EngineContainer:
		return []string{
			Dir + ":" + SocketMount,
			localtime + ":/etc/localtime:ro",
			timezonePath + ":/etc/timezone:ro",
		}
	case ArcaneContainer:
		// Read-write: connect(2) needs write permission on the socket.
		return []string{Dir + ":" + SocketMount}
	}
	return nil
}

// Prepare writes what the binds name, the provider's secret for Arcane and the key to its API,
// and Arcane's key.
//
// The secret and the API's key are kept, never minted anew at each converge: Arcane read them at
// its start, and a new one would leave it holding the old. /run ends them with the boot.
//
// The key is minted once and kept with the database it encrypts, in the data tier, so the two
// go back together at an undo and are in the backup together: a key minted anew would leave
// every secret Arcane holds unreadable. So a new one is written only where the file is
// positively absent; a key that cannot be read stops the app rather than being replaced.
func Prepare(ctx context.Context, x Executor, m manifest.Manifest) error {
	if m.Name != Name {
		return nil
	}
	if _, err := x.Run(ctx, "mkdir", "-p", Dir); err != nil {
		return fmt.Errorf("docker: %s: %w", Dir, err)
	}
	if err := appdir.Write(ctx, x, timezonePath, []byte("Etc/UTC\n"), "", "0644"); err != nil {
		return fmt.Errorf("docker: the time zone: %w", err)
	}
	// The engine's command names its config file, and the engine does not start without it: the
	// start hook writes it again, and this one is there should the hook not run.
	if _, err := Starting(ctx, x); err != nil {
		return err
	}
	if secret, fresh, err := appdir.Secret(x, SecretPath, 32); err != nil {
		return fmt.Errorf("docker: %w", err)
	} else if fresh {
		if err := appdir.Write(ctx, x, SecretPath, []byte(secret), arcaneUser, "0400"); err != nil {
			return fmt.Errorf("docker: %w", err)
		}
	}
	if k, fresh, err := appdir.Secret(unprefixed{x}, KeyPath, 32); err != nil {
		return fmt.Errorf("docker: %w", err)
	} else if fresh {
		if err := appdir.Write(ctx, x, KeyPath, []byte(apiKeyPrefix+k), arcaneUser, "0400"); err != nil {
			return fmt.Errorf("docker: %w", err)
		}
	}
	if !arcaneMounted(m) {
		return fmt.Errorf("docker: the entry mounts no data directory %q at %s for Arcane", ArcaneDir, ArcaneData)
	}
	if err := writeTemplates(ctx, x); err != nil {
		return err
	}
	dir := ArcaneDataDir
	key := dir + "/" + KeyFile
	raw, err := x.ReadFile(key)
	switch {
	case err == nil:
		if k := strings.TrimSpace(string(raw)); !strings.HasPrefix(k, "hex:") || len(k) != 4+64 {
			return fmt.Errorf("docker: Arcane's key at %s is not one this product wrote; it is left as it is", key)
		}
		return nil
	case !errors.Is(err, fs.ErrNotExist):
		return fmt.Errorf("docker: read Arcane's key: %w", err)
	}
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return fmt.Errorf("docker: mint Arcane's key: %w", err)
	}
	if _, err := x.Run(ctx, "mkdir", "-p", dir); err != nil {
		return fmt.Errorf("docker: %s: %w", dir, err)
	}
	if err := appdir.Write(ctx, x, key, []byte("hex:"+hex.EncodeToString(buf)), "", "0600"); err != nil {
		return fmt.Errorf("docker: Arcane's key: %w", err)
	}
	// On the replicated volume: the key is the one copy, and a guest stop is a power cut.
	if out, err := x.Run(ctx, "sync", "-f", key); err != nil {
		return fmt.Errorf("docker: sync Arcane's key: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// unprefixed reads a file as appdir.Secret reads a secret, without the prefix of Arcane's keys.
type unprefixed struct{ Executor }

func (u unprefixed) ReadFile(path string) ([]byte, error) {
	raw, err := u.Executor.ReadFile(path)
	return []byte(strings.TrimPrefix(strings.TrimSpace(string(raw)), apiKeyPrefix)), err
}

// arcaneMounted says the entry mounts the data area's ArcaneDir at ArcaneData in Arcane's
// container, where the product and the dashboard look for Arcane's files.
func arcaneMounted(m manifest.Manifest) bool {
	for _, c := range m.Containers {
		if c.Name != ArcaneContainer {
			continue
		}
		for _, mt := range c.Mounts {
			if mt.Tier == manifest.TierData && mt.Path == ArcaneData && mt.Dir == ArcaneDir {
				return true
			}
		}
	}
	return false
}
