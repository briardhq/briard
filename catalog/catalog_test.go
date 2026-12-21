//go:build catalog

// Package catalog checks the app catalog (its own repository), laid here by `nix build
// .#catalog-test` from the pinned `catalog` flake input or one given with --override-input. It
// has no code: the test is the point. The build tag keeps a plain `go test ./...` from compiling
// it, so a checkout without the files reports nothing rather than an unearned pass.
//
// It parses every version file with the same function a node uses, so the schema check happens
// here rather than first on a household's node. It catches the failures cheap here and expensive
// live (an image not digest-pinned, a container name not a slug, a missing or duplicated primary,
// a health path that is not a path), each a manifest a node refuses only after the list verified
// and the fetch succeeded. And it holds the entries to what Briard's code for each app assumes,
// which nothing at runtime would notice drifting apart.
package catalog

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"briard.io/agent/actualbudget"
	"briard.io/agent/apps"
	"briard.io/agent/audiobookshelf"
	"briard.io/agent/docker"
	"briard.io/agent/esphome"
	"briard.io/agent/files"
	"briard.io/agent/freshrss"
	"briard.io/agent/hass"
	"briard.io/agent/mealie"
	"briard.io/agent/mosquitto"
	"briard.io/agent/navidrome"
	"briard.io/shared/manifest"
)

// list is the list as the catalog holds it, main.json: each app's newest version there, which
// is what the tests run. latest.json beside it is the catalog's copy of the list nodes are
// served, checked where it is signed.
const list = "main.json"

// versionFiles is every published version of every app: `<app>/<version>.json`.
func versionFiles(t *testing.T) []string {
	t.Helper()
	out, err := filepath.Glob("*/*.json")
	if err != nil {
		t.Fatal(err)
	}
	if len(out) == 0 {
		t.Fatal("no version files found; this test is vacuous without them")
	}
	return out
}

// strict decodes refusing fields Briard does not know, which a node ignores.
func strict(t *testing.T, raw []byte, v any) {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		t.Errorf("a field Briard does not know, which a node would ignore: %v", err)
	}
}

// fileVersion is the name a version file is served at: its own version, for a file written
// before its containers carried theirs; else the version it shows and its identity's first seven
// hex digits, `2026.12.1.3f9a2c1`.
func fileVersion(m manifest.Manifest, id manifest.Identity) string {
	if m.Version != "" {
		return m.Version
	}
	return m.Shown() + "." + strings.TrimPrefix(string(id), "sha256:")[:7]
}

func TestEveryVersionFileParses(t *testing.T) {
	for _, path := range versionFiles(t) {
		t.Run(path, func(t *testing.T) {
			raw := read(t, path)
			m, id, err := manifest.Parse(raw)
			if err != nil {
				t.Fatalf("a node would refuse this entry: %v", err)
			}
			strict(t, raw, &manifest.Manifest{})
			// The path is what a list line names (`<name>/<version>.json`), so a file whose
			// name or version differs is one no line can reach, or reaches as another app.
			if dir, ver := filepath.Dir(path), strings.TrimSuffix(filepath.Base(path), ".json"); m.Name != dir || fileVersion(m, id) != ver {
				t.Errorf("served as %s %s but is %s %s", dir, ver, m.Name, fileVersion(m, id))
			}
			// The identity is the hash of the bytes as published. Recording it in the log is how
			// a reviewer sees that an edit here is a new app version, not a cosmetic change.
			t.Logf("%s %s -> %s", m.Name, fileVersion(m, id), id)
			// A trailing newline is a different identity for the same app (see the README).
			if strings.HasSuffix(string(raw), "\n") {
				t.Error("entry ends in a newline; the published bytes do not, and the bytes are the identity")
			}
		})
	}
}

// TestTheListNamesItsVersionFiles parses the list as a node does and checks its ties to the files
// beside it. An app is installable when it has a version file, so one with files and no line is
// one no page can show; an entry is marked available exactly when its directory is here. An
// available line names a file by version and by the sha256 of its bytes -- what a node checks
// before parsing it and compares with the identity it runs -- so a stale line is an install
// refused or an update offered for nothing. An entry with no files and no mark is the point of
// the list: an app a household may ask for.
func TestTheListNamesItsVersionFiles(t *testing.T) {
	idx, err := manifest.ParseIndex(read(t, list))
	if err != nil {
		t.Fatalf("a node would refuse the list: %v", err)
	}
	strict(t, read(t, list), &manifest.Index{})
	published := make(map[string]bool)
	for _, path := range versionFiles(t) {
		published[filepath.Dir(path)] = true
	}
	listed := make(map[string]bool, len(idx.Apps))
	for _, a := range idx.Apps {
		listed[a.Name] = true
		// Every entry carries its mark: the title's initial is a page's fallback for an icon
		// that could not be sourced, not a shape this file ships.
		if a.Icon == "" {
			t.Errorf("%s has no icon", a.Name)
		}
		if a.Available != published[a.Name] {
			t.Errorf("%s: available=%v in the list, version files beside it=%v", a.Name, a.Available, published[a.Name])
		}
		if a.Available {
			m, id, err := manifest.Parse(read(t, filepath.Join(a.Name, a.Version+".json")))
			switch {
			case err != nil:
				t.Errorf("%s %s: %v", a.Name, a.Version, err)
			case a.Identity != id || a.Version != fileVersion(m, id):
				t.Errorf("%s: the list names %q %s, the file is %q %s", a.Name, a.Version, a.Identity, fileVersion(m, id), id)
			}
		}
	}
	for name := range published {
		if !listed[name] {
			t.Errorf("%s has version files but is not in the list", name)
		}
	}
	t.Logf("%d apps listed, %d installable", len(idx.Apps), len(published))
}

// current is the version file the list names for an app: what a node installs now, and what
// Briard's code for the app has to agree with. Older versions agreed with the code of their day.
func current(t *testing.T, name string) []byte {
	t.Helper()
	idx, err := manifest.ParseIndex(read(t, list))
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range idx.Apps {
		if a.Name == name && a.Available {
			return read(t, filepath.Join(name, a.Version+".json"))
		}
	}
	t.Fatalf("the list names no version of %s", name)
	return nil
}

// TestMosquittoEntryMatchesTheProductsConfig is the cross-document check: this entry and the
// config agent/apps renders for it must agree across two languages, and nothing at runtime would
// notice them drift. A port changed on one side only is a health gate that can never pass; a
// mount changed on one side only puts the broker's retained state outside the replicated volume,
// where a failover silently loses it.
func TestMosquittoEntryMatchesTheProductsConfig(t *testing.T) {
	m, _, err := manifest.Parse(current(t, mosquitto.Name))
	if err != nil {
		t.Fatal(err)
	}
	p := m.Primary()
	if p.Port != mosquitto.HealthPort {
		t.Errorf("nodes are told to probe port %d; the config opens %d", p.Port, mosquitto.HealthPort)
	}
	if p.HealthPath != mosquitto.HealthPath {
		t.Errorf("nodes are told to probe %q; the broker's API serves %q", p.HealthPath, mosquitto.HealthPath)
	}
	if want := []manifest.Mount{{Tier: manifest.TierData, Dir: "data", Path: mosquitto.DataMount}}; !slices.Equal(p.Mounts, want) {
		t.Errorf("the broker mounts %v; the config persists into %q, in its data", p.Mounts, mosquitto.DataMount)
	}
}

// TestHomeAssistantEntryMatchesWhatTheProductAssumes is HA's half of the same check, against what
// agent/hass takes for granted rather than a config it renders. Its scripts (plant.py, the token
// mint) write into /config, HA's config directory in its image, so the replicated volume mounted
// anywhere else leaves the integration, the token and the household's configuration on the
// container's own disk, gone at the next start. And HA exists to find devices on the household's
// network: off host networking, its mDNS and SSDP discovery sees nothing.
//
// Its own backups are the one nested mount, in the unversioned tier: a second copy of its data,
// not to be snapshotted or backed up again. Nothing else under /config may be a mount: a restore
// from those backups removes every entry of /config but `backups`, and a mount point refuses its
// removal, leaving /config half cleared (homeassistant/backup_restore.py).
func TestHomeAssistantEntryMatchesWhatTheProductAssumes(t *testing.T) {
	m, _, err := manifest.Parse(current(t, hass.Name))
	if err != nil {
		t.Fatal(err)
	}
	want := []manifest.Mount{
		{Tier: manifest.TierData, Dir: "config", Path: "/config"},
		{Tier: manifest.TierUnversioned, Dir: "backups", Path: "/config/backups"},
	}
	if p := m.Primary(); !slices.Equal(p.Mounts, want) {
		t.Errorf("Home Assistant mounts %v; agent/hass writes into /config, in its data, and only backups may sit apart", p.Mounts)
	}
	if !m.HostNetwork() {
		t.Error("Home Assistant is off host networking; its discovery would see nothing on the household's LAN")
	}
}

// Files' entry is what agent/files configures: it reads the config written into its own
// directory, keeps its state in its cache (its index and users are disposable), owns no data of
// its own, and its browser answers only inside its pod -- the reverse proxy is the one way in,
// and it signs.
func TestFilesEntryMatchesWhatTheProductAssumes(t *testing.T) {
	m, _, err := manifest.Parse(current(t, files.Name))
	if err != nil {
		t.Fatal(err)
	}
	p := m.Primary()
	if got, want := p.Env["FILEBROWSER_CONFIG"], apps.AppMount+"/config.yaml"; got != want {
		t.Errorf("Files reads its config from %q; agent/files writes it at %q", got, want)
	}
	for _, mt := range p.Mounts {
		if mt.Tier != manifest.TierCache {
			t.Errorf("Files mounts %v; its own state is disposable and belongs in the cache", mt)
		}
	}
	if m.HostNetwork() {
		t.Errorf("Files is on host networking: network %q", m.Network)
	}
	// The drive is the one thing Files publishes, and only a version that runs it: the same view
	// over SMB, on the drive's port, by a container the agent has to configure. Such a version
	// names the oldest briard that can, so an older one refuses it.
	drive := slices.ContainsFunc(m.Containers, func(c manifest.Container) bool { return c.Name == files.DriveContainer })
	switch {
	case !drive && len(m.Ports) != 0:
		t.Errorf("Files publishes %v and runs no drive: the reverse proxy is its one way in", m.Ports)
	case drive && !slices.Equal(m.Ports, []int{files.DrivePort}):
		t.Errorf("Files with the drive publishes %v, want the drive's port %d alone", m.Ports, files.DrivePort)
	case drive && m.MinBriard == "":
		t.Error("Files with the drive names no minBriard: a briard that predates the drive would start a Samba it cannot configure")
	}
}

// Mealie is reached only through the reverse proxy and told only by briard: private, nothing
// published, since the reverse proxy signs the user in; its data one area at /app/data; and none
// of the settings agent/mealie writes as files set in its manifest, because Mealie lets an
// environment variable win over its settings file, so an entry setting one (the password form,
// the sign-in, the address) would quietly overrule the product.
func TestMealieEntryMatchesWhatTheProductAssumes(t *testing.T) {
	m, _, err := manifest.Parse(current(t, mealie.Name))
	if err != nil {
		t.Fatal(err)
	}
	if m.HostNetwork() || len(m.Ports) != 0 {
		t.Errorf("Mealie is reachable other than through the reverse proxy: network %q, ports %v", m.Network, m.Ports)
	}
	p := m.Primary()
	if p.Name != mealie.Container {
		t.Errorf("Mealie's container is %q; the dashboard runs Mealie's admin tool in %q", p.Name, mealie.Container)
	}
	if want := []manifest.Mount{{Tier: manifest.TierData, Dir: "app", Path: "/app/data"}}; !slices.Equal(p.Mounts, want) {
		t.Errorf("Mealie mounts %v, want its data at /app/data", p.Mounts)
	}
	for k := range p.Env {
		for _, owned := range []string{"ALLOW_PASSWORD_LOGIN", "REVERSE_PROXY_AUTH", "BASE_URL", "OIDC_", "LDAP_", "ALLOW_SIGNUP"} {
			if strings.HasPrefix(k, owned) {
				t.Errorf("Mealie's entry sets %s, which would overrule what briard tells it", k)
			}
		}
	}
}

// Navidrome's entry is what agent/navidrome configures: it reads the settings file written into
// its own directory, its library is the files-tier folder the registry names as the household's,
// and it is reached only through the reverse proxy, which it trusts by address -- so private, with
// nothing published. None of the settings briard writes is set in the entry, because Navidrome
// lets an environment variable win over its settings file. And it names the oldest briard that
// configures it: an older one would run it ungated, its first-admin form open to the LAN.
func TestNavidromeEntryMatchesWhatTheProductAssumes(t *testing.T) {
	m, _, err := manifest.Parse(current(t, navidrome.Name))
	if err != nil {
		t.Fatal(err)
	}
	if m.HostNetwork() || len(m.Ports) != 0 {
		t.Errorf("Navidrome is reachable other than through the reverse proxy: network %q, ports %v", m.Network, m.Ports)
	}
	if m.MinBriard == "" {
		t.Error("Navidrome names no minBriard: a briard that predates it would run it ungated")
	}
	p := m.Primary()
	if got, want := p.Env["ND_CONFIGFILE"], apps.AppMount+"/navidrome.toml"; got != want || navidrome.ConfigPath != apps.AppDir(navidrome.Name)+"/navidrome.toml" {
		t.Errorf("Navidrome reads its settings from %q; agent/navidrome writes them at %q", got, navidrome.ConfigPath)
	}
	if !slices.Contains(p.Mounts, manifest.Mount{Tier: manifest.TierFiles, Dir: navidrome.Music, Path: "/music"}) || p.Env["ND_MUSICFOLDER"] != "" {
		t.Errorf("Navidrome's library is not the files-tier %q at the image's /music: %v", navidrome.Music, p.Mounts)
	}
	for k := range p.Env {
		for _, owned := range []string{"ND_EXTAUTH", "ND_REVERSEPROXY", "ND_ENABLEINSIGHTSCOLLECTOR", "ND_ENABLESHARING"} {
			if strings.HasPrefix(k, owned) {
				t.Errorf("Navidrome's entry sets %s, which would overrule what briard tells it", k)
			}
		}
	}
}

// FreshRSS's entry is what agent/freshrss and the dashboard assume: installed by its image's own
// entrypoint in HTTP sign-in with the API on and the user's name as the default user's, its
// state in the data tier where the dashboard reads and keeps it, and reached only through the
// reverse proxy, which it trusts by the address agent/freshrss's file names -- so private, with
// nothing published, and no trust, sign-in or OIDC of the entry's own. It names the oldest briard
// that writes that file and resolves the user's name: an older one would start it with the
// image's own trust and no hook, its pages refusing everyone, or hand its installer the
// placeholder's own text.
func TestFreshRSSEntryMatchesWhatTheProductAssumes(t *testing.T) {
	m, _, err := manifest.Parse(current(t, freshrss.Name))
	if err != nil {
		t.Fatal(err)
	}
	if m.HostNetwork() || len(m.Ports) != 0 {
		t.Errorf("FreshRSS is reachable other than through the reverse proxy: network %q, ports %v", m.Network, m.Ports)
	}
	if m.MinBriard == "" {
		t.Error("FreshRSS names no minBriard: a briard that predates it would start it with no hook")
	}
	p := m.Primary()
	if p.Name != freshrss.Container {
		t.Errorf("FreshRSS's container is %q; the dashboard runs FreshRSS's tools in %q", p.Name, freshrss.Container)
	}
	if !slices.Contains(p.Mounts, manifest.Mount{Tier: manifest.TierData, Dir: "data", Path: freshrss.Data}) {
		t.Errorf("FreshRSS's state is not the data tier at %s: %v", freshrss.Data, p.Mounts)
	}
	install := " " + p.Env["FRESHRSS_INSTALL"] + " "
	for _, want := range []string{" --auth-type http_auth ", " --default-user " + manifest.UserPlaceholder + " ", " --api-enabled "} {
		if !strings.Contains(install, want) {
			t.Errorf("FreshRSS's install lacks %q: %q", strings.TrimSpace(want), p.Env["FRESHRSS_INSTALL"])
		}
	}
	for k := range p.Env {
		for _, owned := range []string{"TRUSTED_PROXY", "OIDC_", "LISTEN"} {
			if strings.HasPrefix(k, owned) {
				t.Errorf("FreshRSS's entry sets %s, which would overrule what briard tells it", k)
			}
		}
	}
}

// Actual Budget's entry is what agent/actualbudget assumes: reached only through the reverse
// proxy, which signs the user in with the password it holds -- so private, with nothing
// published; its data one area at the directory the settings file names, so the password kept
// beside that area is out of the container's sight; the container the dashboard runs Actual's
// scripts in; and no setting of Actual's own, because Actual lets an environment variable
// overrule its settings file. It names the oldest briard that knows it: an older one would run
// it with the image's own settings, where the password form takes anyone on the network.
func TestActualBudgetEntryMatchesWhatTheProductAssumes(t *testing.T) {
	m, _, err := manifest.Parse(current(t, actualbudget.Name))
	if err != nil {
		t.Fatal(err)
	}
	if m.HostNetwork() || len(m.Ports) != 0 {
		t.Errorf("Actual Budget is reachable other than through the reverse proxy: network %q, ports %v", m.Network, m.Ports)
	}
	if m.MinBriard == "" {
		t.Error("Actual Budget names no minBriard: a briard that predates it would run it ungated")
	}
	p := m.Primary()
	if p.Name != actualbudget.Container {
		t.Errorf("Actual Budget's container is %q; the dashboard runs Actual's scripts in %q", p.Name, actualbudget.Container)
	}
	if want := []manifest.Mount{{Tier: manifest.TierData, Dir: "data", Path: actualbudget.DataMount}}; !slices.Equal(p.Mounts, want) {
		t.Errorf("Actual Budget mounts %v, want its data at %s", p.Mounts, actualbudget.DataMount)
	}
	for k := range p.Env {
		if strings.HasPrefix(k, "ACTUAL_") {
			t.Errorf("Actual Budget's entry sets %s, which would overrule what briard tells it", k)
		}
	}
}

// Audiobookshelf's entry is what agent/audiobookshelf and the dashboard assume: its database in
// the data tier at the path the dashboard reads it and keeps its one file, a library folder in
// the files tier for each library the first set-up makes, both the household's to fill, and
// reached only through the reverse proxy. Its sign-in is written through its API, so the
// entry sets none of it, and above all not the secret it signs sessions with: given one from
// outside, the one in its database, which briard reads, is no longer the one it checks with.
// It names the oldest briard that has the provider it signs in by.
func TestAudiobookshelfEntryMatchesWhatTheProductAssumes(t *testing.T) {
	m, _, err := manifest.Parse(current(t, audiobookshelf.Name))
	if err != nil {
		t.Fatal(err)
	}
	if m.HostNetwork() || len(m.Ports) != 0 {
		t.Errorf("Audiobookshelf is reachable other than through the reverse proxy: network %q, ports %v", m.Network, m.Ports)
	}
	if m.MinBriard == "" {
		t.Error("Audiobookshelf names no minBriard: a briard that predates the provider would leave it with no way in from the dashboard")
	}
	p := m.Primary()
	if p.Name != audiobookshelf.Container {
		t.Errorf("Audiobookshelf's container is %q; the dashboard reads its database in %q", p.Name, audiobookshelf.Container)
	}
	for _, want := range []manifest.Mount{
		{Tier: manifest.TierData, Dir: "config", Path: "/config"},
		{Tier: manifest.TierFiles, Dir: audiobookshelf.Books, Path: audiobookshelf.BooksPath},
		{Tier: manifest.TierFiles, Dir: audiobookshelf.Podcasts, Path: audiobookshelf.PodcastsPath},
	} {
		if !slices.Contains(p.Mounts, want) {
			t.Errorf("Audiobookshelf's entry lacks the mount %+v: %v", want, p.Mounts)
		}
	}
	for _, dir := range []string{audiobookshelf.Books, audiobookshelf.Podcasts} {
		if !apps.HouseholdWrites(m, dir) {
			t.Errorf("the household cannot fill Audiobookshelf's %s", dir)
		}
	}
	if apps.Gate(m) != "" || apps.GateByAddress(m) {
		t.Error("Audiobookshelf is gated: its phone app reaches every path with its own sign-in")
	}
	for k := range p.Env {
		for _, owned := range []string{"JWT_SECRET_KEY", "ROUTER_BASE_PATH"} {
			if k == owned {
				t.Errorf("Audiobookshelf's entry sets %s, which briard's own reading of it relies on being the image's", k)
			}
		}
	}
}

// Every entry states its networking, though the schema lets silence mean private. The default is
// a safety property (an unknown manifest gets the least capable shape); this is a curation rule,
// and they do not conflict: in a document a human reviews before it reaches every household, the
// deployment shape should be visible, not inferred from an absence. It also catches an entry that
// means host networking and says nothing: silence moves Home Assistant onto a private network and
// takes the mDNS/SSDP discovery it exists for with it.
// Docker is two containers on the guest's network: the engine first, the first that mounts the
// data, so it takes the app's start member and Arcane starts after it; Arcane the primary, on
// the guest's loopback alone, since the pod shares the node's address. What the product writes
// and binds (agent/docker) and what the entry names have to agree: the socket Arcane is told to
// use, the key it is told to read, the data area the key is written in. The store is
// unversioned and the volumes are in the data tier, nested in it; the projects directory is at
// one path in both containers, since the engine resolves a project's relative binds where
// Arcane wrote them. A briard that predates the engine would start it with the image's own
// command, which listens on TCP, so the entry names the oldest that can.
func TestDockerEntryMatchesWhatTheProductAssumes(t *testing.T) {
	m, _, err := manifest.Parse(current(t, docker.Name))
	if err != nil {
		t.Fatal(err)
	}
	if !m.HostNetwork() || len(m.Ports) != 0 {
		t.Errorf("Docker wants the guest's network and publishes nothing: network %q, ports %v", m.Network, m.Ports)
	}
	if m.MinBriard == "" {
		t.Error("Docker names no minBriard")
	}
	if len(m.Containers) != 2 || m.Containers[0].Name != docker.EngineContainer || m.Containers[1].Name != docker.ArcaneContainer {
		t.Fatalf("Docker's containers are %v, want the engine then Arcane", m.Containers)
	}
	engine, arcane := m.Containers[0], m.Containers[1]
	if engine.Primary || !arcane.Primary || !engine.UsesTier(manifest.TierData) {
		t.Error("Arcane is the primary, and the engine holds the start, mounting the data")
	}
	// The engine's command names the sockets, the config file and the address pool the guest
	// agent sets up and reads; the image's own would listen on TCP on every interface.
	if !slices.Equal(engine.Command, docker.EngineCommand()) {
		t.Errorf("the engine's command is %q, want %q", engine.Command, docker.EngineCommand())
	}
	if len(arcane.Command) != 0 {
		t.Errorf("Arcane is given a command, %q; its image's own serves it", arcane.Command)
	}
	at := func(c manifest.Container, path string) manifest.Mount {
		for _, mt := range c.Mounts {
			if mt.Path == path {
				return mt
			}
		}
		return manifest.Mount{}
	}
	if mt := at(engine, "/var/lib/docker"); mt.Tier != manifest.TierUnversioned {
		t.Errorf("the engine's store is %v, want the unversioned tier", mt)
	}
	if mt := at(engine, "/var/lib/docker/volumes"); mt.Tier != manifest.TierData {
		t.Errorf("the engine's volumes are %v, want the data tier", mt)
	}
	if mt := at(arcane, docker.ArcaneData); mt.Tier != manifest.TierData || mt.Dir != docker.ArcaneDir {
		t.Errorf("Arcane's database is %v, want the data tier's %s at %s", mt, docker.ArcaneDir, docker.ArcaneData)
	}
	projects := docker.ProjectsMount // where the reconcile looks for Arcane's projects and their variables
	if a, e := at(arcane, projects), at(engine, projects); a.Tier != manifest.TierData || a != e {
		t.Errorf("the projects directory is %v in Arcane and %v in the engine, want one data directory at %s in both", a, e, projects)
	}
	// The sign-in: the provider's client, the admin's key the dashboard writes the provider's
	// settings with, its first admin the user's and the provider's user an admin, found by
	// address. And locked, what the product relies on that Arcane's page would otherwise open:
	// the password sign-in a phone uses, the scopes the provider's user is found by, and the
	// folders, which are on the data area and, the projects', where the engine finds them too.
	want := map[string]string{
		"DOCKER_HOST":                      "unix://" + docker.Socket,
		"ARCANE_ENCRYPTION_KEY_FILE":       docker.ArcaneData + "/" + docker.KeyFile,
		"ARCANE_LISTEN":                    "127.0.0.1",
		"ARCANE_OIDC_ENABLED":              "true",
		"ARCANE_OIDC_CLIENT_ID":            docker.Name,
		"ARCANE_OIDC_CLIENT_SECRET_FILE":   docker.SocketMount + strings.TrimPrefix(docker.SecretPath, docker.Dir),
		"ARCANE_OIDC_GROUPS_CLAIM":         "preferred_username",
		"ARCANE_OIDC_ROLE_MAPPINGS":        `[{"claimValue":"` + manifest.UserPlaceholder + `","roleId":"role_admin"}]`,
		"ARCANE_OIDC_SCOPES":               "openid email profile",
		"ARCANE_ADMIN_STATIC_API_KEY_FILE": docker.SocketMount + strings.TrimPrefix(docker.KeyPath, docker.Dir),
		"ARCANE_DEFAULT_ADMIN_USERNAME":    manifest.UserPlaceholder,
		"ARCANE_AUTH_LOCAL_ENABLED":        "true",
		// Four words a phone is shown: no capital, no digit.
		"ARCANE_AUTH_PASSWORD_REQUIRE_NUMBER":    "false",
		"ARCANE_AUTH_PASSWORD_REQUIRE_UPPERCASE": "false",
		"ARCANE_PROJECTS_DIRECTORY":              projects,
		"ARCANE_PROJECTS_DIRECTORIES":            "[]",
		"ARCANE_TEMPLATES_DIRECTORY":             docker.ArcaneData + "/templates",
		"ARCANE_SWARM_STACK_SOURCES_DIRECTORY":   docker.ArcaneData + "/swarm/sources",
		"ARCANE_BUILDS_DIRECTORY":                "/builds",
	}
	for k, w := range want {
		if got := arcane.Env[k]; got != w {
			t.Errorf("Arcane's %s is %q, want %q", k, got, w)
		}
	}
	// What the dashboard writes is left open, or Arcane would refuse it; its page is open.
	for key := range (docker.Provider{}).Settings() {
		name := "ARCANE_" + strings.ToUpper(regexp.MustCompile(`([A-Z])`).ReplaceAllString(key, "_$1"))
		for _, n := range []string{name, name + "_FILE", name + "__FILE"} {
			if _, ok := arcane.Env[n]; ok && key != docker.SecretSetting {
				t.Errorf("Arcane's %s is set, and the dashboard writes it", n)
			}
		}
	}
	if _, ok := arcane.Env["ARCANE_UI_CONFIGURATION_DISABLED"]; ok {
		t.Error("Arcane's settings are closed in its page, and the dashboard writes the provider's there")
	}
	if _, ok := arcane.Env["ARCANE_DEFAULT_ADMIN_DISABLED"]; ok {
		t.Error("Arcane's first admin is turned off; it is the one a phone signs in with")
	}
}

// ESPHome's entry is what agent/esphome, the registry and Home Assistant's integration assume:
// the dashboard's trusted site alone, on the guest's loopback at the port Home Assistant is told,
// so it is reached only through the reverse proxy, gated by address, and by Home Assistant;
// compiles held to two jobs; its toolchain in the cache tier, which the registry empties when
// the monthly release changes, and the devices' YAML in the data tier. It names the oldest briard
// that runs a container's command: an older one refuses the entry.
func TestESPHomeEntryMatchesWhatTheProductAssumes(t *testing.T) {
	m, _, err := manifest.Parse(current(t, esphome.Name))
	if err != nil {
		t.Fatal(err)
	}
	if !m.HostNetwork() || len(m.Ports) != 0 {
		t.Errorf("ESPHome wants the guest's network, where Home Assistant reaches it, and publishes nothing: network %q, ports %v", m.Network, m.Ports)
	}
	if m.MinBriard == "" {
		t.Error("ESPHome names no minBriard")
	}
	if len(m.Containers) != 1 {
		t.Fatalf("ESPHome's containers are %v, want the dashboard alone", m.Containers)
	}
	p := m.Primary()
	want := []string{"dashboard", "/config", "--ha-addon", "--ingress-host", "127.0.0.1", "--ingress-port", strconv.Itoa(esphome.Port)}
	if !slices.Equal(p.Command, want) || p.Port != esphome.Port {
		t.Errorf("ESPHome runs %q on %d, want %q: its trusted site alone, on loopback, at agent/esphome's port", p.Command, p.Port, want)
	}
	if p.Env["ESPHOME_DEFAULT_COMPILE_PROCESS_LIMIT"] != "2" {
		t.Errorf("ESPHome's compiles are not held to two jobs: %v", p.Env)
	}
	for _, mt := range []manifest.Mount{
		{Tier: manifest.TierData, Dir: "config", Path: "/config"},
		{Tier: manifest.TierCache, Dir: "cache", Path: "/cache"},
		{Tier: manifest.TierCache, Dir: "build", Path: "/build"},
	} {
		if !slices.Contains(p.Mounts, mt) {
			t.Errorf("ESPHome does not mount %v: %v", mt, p.Mounts)
		}
	}
	if got := apps.CacheRelease(m); got == "" || !strings.HasPrefix(m.Shown(), got+".") {
		t.Errorf("ESPHome's cache is kept for release %q of version %s", got, m.Shown())
	}
}

func TestEveryEntryDeclaresItsNetworking(t *testing.T) {
	for _, path := range versionFiles(t) {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		m, _, err := manifest.Parse(raw)
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		if m.Network == "" {
			t.Errorf("%s does not say what networking it wants; a published entry must state it, "+
				"even where silence would be valid", path)
		}
	}
}

// The broker is private and publishes only MQTT: the shape the port-list schema exists to express,
// and the one entry where getting it wrong is a security regression, not an outage. Its manifest
// `port` is the management API, which must reach the guest and nothing else: private keeps it off
// the LAN, 1883 and only 1883 is what the household reaches, and the reverse proxy is not
// involved: none can serve MQTT.
func TestTheBrokerIsPrivateAndPublishesOnlyMQTT(t *testing.T) {
	m, _, err := manifest.Parse(current(t, mosquitto.Name))
	if err != nil {
		t.Fatal(err)
	}
	if m.HostNetwork() {
		t.Fatal("the broker asks for host networking; its management API would be on the household's LAN")
	}
	if len(m.Ports) != 1 || m.Ports[0] != mosquitto.MQTTPort {
		t.Errorf("published ports = %v, want exactly MQTT (%d)", m.Ports, mosquitto.MQTTPort)
	}
	for _, p := range m.Ports {
		if p == m.Primary().Port {
			t.Errorf("the broker publishes its management port %d to the household", p)
		}
	}
}

// read is the entry's exact bytes -- the thing the identity is taken over.
func read(t *testing.T, name string) []byte {
	t.Helper()
	raw, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// Every entry says what it costs: the bytes a node downloads (`size`, compressed layers), a
// progress bar's denominator, and the bytes the image store then holds (`installedSize`,
// uncompressed), the free-space gate's operand; a node can learn neither until the pull is over.
// Measured with skopeo (copy, then sum the manifest's layer sizes and the decompressed layers).
func TestEveryEntryDeclaresItsSizes(t *testing.T) {
	for _, path := range versionFiles(t) {
		m, _, err := manifest.Parse(read(t, path))
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		if m.Size <= 0 || m.InstalledSize <= 0 {
			t.Errorf("%s: size=%d installedSize=%d; every published entry declares both", path, m.Size, m.InstalledSize)
		}
		if m.InstalledSize < m.Size {
			t.Errorf("%s: installed %d < downloaded %d; swapped?", path, m.InstalledSize, m.Size)
		}
	}
}

// imageHashes is the catalog's catalog-images.json, laid beside the version files: the hash nix
// checks each pulled image against, keyed on the image ref, one per arch.
const imageHashes = "catalog-images.json"

// TestEveryImageHasItsHash: every image a version file names has its amd64 hash. The tests pull
// by it; an image without one builds with nix's placeholder hash and fails every test that pulls
// it, found only once the tests read the catalog as published.
func TestEveryImageHasItsHash(t *testing.T) {
	var hashes map[string]map[string]string
	if err := json.Unmarshal(read(t, imageHashes), &hashes); err != nil {
		t.Fatalf("%s: %v", imageHashes, err)
	}
	for _, path := range versionFiles(t) {
		m, _, err := manifest.Parse(read(t, path))
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		for _, c := range m.Containers {
			if h := hashes[c.Image]["amd64"]; !strings.HasPrefix(h, "sha256-") {
				t.Errorf("%s: %s has no amd64 hash in %s (got %q)", path, c.Image, imageHashes, h)
			}
		}
	}
}
