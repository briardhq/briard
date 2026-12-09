package docker

import (
	"context"
	"errors"
	"io/fs"
	"slices"
	"strings"
	"testing"

	"briard.io/shared/manifest"
)

func entry() manifest.Manifest {
	return manifest.Manifest{
		Name: Name, Version: "1", Network: manifest.NetworkHost,
		Containers: []manifest.Container{
			{Name: EngineContainer, Image: "e", Mounts: []manifest.Mount{{Tier: manifest.TierData, Dir: "volumes", Path: "/var/lib/docker/volumes"}}},
			{Name: ArcaneContainer, Image: "a", Primary: true, Port: 3552, HealthPath: "/api/health",
				Mounts: []manifest.Mount{{Tier: manifest.TierData, Dir: "arcane", Path: ArcaneData}}},
		},
	}
}

const keyPath = DataRoot + "/arcane/" + KeyFile

// fake records every command, models `mv`, and answers a read of a missing file as the guest
// does, or with readErr for every read when set.
type fake struct {
	files   map[string]string
	runs    []string
	readErr error
}

func (f *fake) Run(_ context.Context, name string, args ...string) ([]byte, error) {
	f.runs = append(f.runs, strings.Join(append([]string{name}, args...), " "))
	if name == "mv" && len(args) == 3 && args[0] == "-f" {
		f.files[args[2]] = f.files[args[1]]
		delete(f.files, args[1])
	}
	return nil, nil
}

func (f *fake) WriteFile(path string, data []byte) error {
	f.files[path] = string(data)
	return nil
}

func (f *fake) ReadFile(path string) ([]byte, error) {
	if f.readErr != nil {
		return nil, f.readErr
	}
	if v, ok := f.files[path]; ok {
		return []byte(v), nil
	}
	return nil, fs.ErrNotExist
}

// The first Prepare mints Arcane's key beside its database, root's alone, and makes it durable
// on the volume; the time zone file is written for the engine's bind.
func TestTheKeyIsMintedWhereNoneIs(t *testing.T) {
	x := &fake{files: map[string]string{}}
	if err := Prepare(context.Background(), x, entry()); err != nil {
		t.Fatal(err)
	}
	key := x.files[keyPath]
	if !strings.HasPrefix(key, "hex:") || len(key) != 4+64 {
		t.Fatalf("the key is %q, want hex: and 32 bytes", key)
	}
	if s := x.files[SecretPath]; len(s) != 64 {
		t.Errorf("the provider's secret is %q, want 32 bytes in hex", s)
	}
	if k := x.files[KeyPath]; !strings.HasPrefix(k, apiKeyPrefix) || len(k) != len(apiKeyPrefix)+64 {
		t.Errorf("the key to Arcane's API is %q, want %s and 32 bytes in hex", k, apiKeyPrefix)
	}
	for _, want := range []string{"chmod 0600 " + keyPath + ".new", "sync -f " + keyPath, "chmod 0400 " + SecretPath + ".new", "chown " + arcaneUser + " " + SecretPath + ".new", "chmod 0400 " + KeyPath + ".new", "chown " + arcaneUser + " " + KeyPath + ".new"} {
		if !slices.Contains(x.runs, want) {
			t.Errorf("Prepare did not run %q: %v", want, x.runs)
		}
	}
	if x.files[timezonePath] != "Etc/UTC\n" {
		t.Errorf("the time zone file is %q", x.files[timezonePath])
	}
}

// Every later Prepare keeps the key, the provider's secret and the key to Arcane's API: a new key
// would leave every secret Arcane holds unreadable, and a new secret or API key would not be the
// one Arcane read.
func TestTheKeyIsKept(t *testing.T) {
	x := &fake{files: map[string]string{}}
	if err := Prepare(context.Background(), x, entry()); err != nil {
		t.Fatal(err)
	}
	first, secret, api := x.files[keyPath], x.files[SecretPath], x.files[KeyPath]
	if err := Prepare(context.Background(), x, entry()); err != nil {
		t.Fatal(err)
	}
	if x.files[keyPath] != first || x.files[SecretPath] != secret || x.files[KeyPath] != api {
		t.Error("a second Prepare replaced the key, the provider's secret or the key to the API, which Arcane read at its start")
	}
}

// A key that cannot be read, or that this product did not write, is left as it is and the app
// is not started: only a key positively absent is minted.
func TestAKeyNotReadIsNeverReplaced(t *testing.T) {
	for name, x := range map[string]*fake{
		"unreadable": {files: map[string]string{}, readErr: errors.New("input/output error")},
		"foreign":    {files: map[string]string{keyPath: "something else"}},
	} {
		t.Run(name, func(t *testing.T) {
			before := x.files[keyPath]
			if err := Prepare(context.Background(), x, entry()); err == nil {
				t.Fatal("Prepare went on")
			}
			if x.files[keyPath] != before || slices.ContainsFunc(x.runs, func(r string) bool { return strings.Contains(r, KeyFile) }) {
				t.Errorf("the key was touched: %q, %v", x.files[keyPath], x.runs)
			}
		})
	}
}

// Another app gets nothing of this.
func TestOtherAppsAreNotDocker(t *testing.T) {
	m := entry()
	m.Name = "mealie"
	x := &fake{files: map[string]string{}}
	if err := Prepare(context.Background(), x, m); err != nil || len(x.runs) != 0 {
		t.Errorf("Prepare acted for %s: %v %v", m.Name, err, x.runs)
	}
	if v := Volumes(m, m.Containers[0]); v != nil {
		t.Errorf("binds for %s: %v", m.Name, v)
	}
}
