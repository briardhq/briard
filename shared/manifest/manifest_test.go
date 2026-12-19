package manifest

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

const digestA = "ghcr.io/home-assistant/home-assistant@sha256:" + hex64
const digestB = "docker.io/library/redis@sha256:" + hex64b
const hex64 = "1111111111111111111111111111111111111111111111111111111111111111"
const hex64b = "2222222222222222222222222222222222222222222222222222222222222222"

func good() Manifest {
	return Manifest{
		Name:    "home-assistant",
		Version: "2026.7.1",
		Containers: []Container{{
			Name:       "ha",
			Image:      digestA,
			Mounts:     []Mount{{Tier: TierData, Dir: "config", Path: "/config"}},
			Primary:    true,
			Port:       8123,
			HealthPath: "/manifest.json",
			Env:        map[string]string{"TZ": "Europe/Athens"},
		}},
	}
}

func raw(t *testing.T, m Manifest) []byte {
	t.Helper()
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return b
}

func TestParseGood(t *testing.T) {
	m, id, err := Parse(raw(t, good()))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if m.Name != "home-assistant" || m.Primary().Port != 8123 {
		t.Fatalf("parsed %+v, want the fixture back", m)
	}
	if !strings.HasPrefix(string(id), "sha256:") || len(id) != len("sha256:")+64 {
		t.Fatalf("identity = %q, want sha256:<64 hex>", id)
	}
}

// TestIdentityIsTheBytes: identity is the hash of the exact bytes given, not of a re-marshalling.
// Documents differing only in whitespace are different signed artifacts and must not collide, or a
// re-encode anywhere in the chain silently mints a new identity for the same app (or, worse, the
// same identity for two different ones).
func TestIdentityIsTheBytes(t *testing.T) {
	compact := raw(t, good())
	spaced := append(append([]byte(nil), compact...), '\n')
	_, id1, err := Parse(compact)
	if err != nil {
		t.Fatalf("compact: %v", err)
	}
	_, id2, err := Parse(spaced)
	if err != nil {
		t.Fatalf("spaced: %v", err)
	}
	if id1 == id2 {
		t.Fatal("identity ignored a byte difference — it is not hashing the raw document")
	}
	_, again, err := Parse(compact)
	if err != nil || again != id1 {
		t.Fatalf("identity is not stable for identical bytes: %q vs %q (%v)", again, id1, err)
	}
}

// TestParseIgnoresUnknownFields: a field this build does not know is ignored, and grants
// nothing: the app parses as the same app without it. What an older node must not run without
// is held back by minBriard; the catalog's own check refuses unknown fields.
func TestParseIgnoresUnknownFields(t *testing.T) {
	plain := raw(t, good())
	with := append(append([]byte{}, plain[:len(plain)-1]...), []byte(`,"privileged":true}`)...)
	a, _, err := Parse(plain)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	b, _, err := Parse(with)
	if err != nil {
		t.Fatalf("an unknown field was refused: %v", err)
	}
	if ja, jb := raw(t, a), raw(t, b); string(ja) != string(jb) {
		t.Fatalf("an unknown field changed the app:\n%s\n%s", ja, jb)
	}
}

// TestShownIsTheFirstContainersVersion: an entry whose containers carry their versions shows
// the first's; one written before shows its own.
func TestShownIsTheFirstContainersVersion(t *testing.T) {
	m := good()
	if got := m.Shown(); got != "2026.7.1" {
		t.Fatalf("an entry without container versions shows %q, want its own", got)
	}
	m.Version = ""
	m.Containers[0].Version = "2026.12.1"
	m.Containers = append(m.Containers, Container{Name: "matter", Version: "1.5.5", Image: digestB})
	if err := m.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if got := m.Shown(); got != "2026.12.1" {
		t.Fatalf("shows %q, want the first container's 2026.12.1", got)
	}
}

func TestValidateContainerVersionsAllOrNone(t *testing.T) {
	m := good()
	m.Version = ""
	if err := m.Validate(); !errors.Is(err, ErrInvalid) {
		t.Fatalf("an entry naming no version validated: %v", err)
	}
	m.Containers[0].Version = "2026.12.1"
	m.Containers = append(m.Containers, Container{Name: "matter", Image: digestB})
	if err := m.Validate(); !errors.Is(err, ErrInvalid) {
		t.Fatalf("a second container without a version validated: %v", err)
	}
	m.Containers[1].Version = "1.5.5\nPodmanArgs=--privileged"
	if err := m.Validate(); !errors.Is(err, ErrInvalid) {
		t.Fatalf("a container version with a line break validated: %v", err)
	}
}

// TestReleaseSince is the one wording: the new version when it moved and nothing of the rest;
// when it did not, the version and a word for what did.
func TestReleaseSince(t *testing.T) {
	part := func(name, version, image string) Part { return Part{Name: name, Version: version, Image: image} }
	ha := func(v, mv, img string) Release {
		return Release{Version: v, Parts: []Part{part("app", v, digestA), part("matter", mv, img)}}
	}
	for _, tc := range []struct {
		name     string
		from, to Release
		want     string
	}{
		{"the version moved, Matter too", ha("2026.12.1", "1.5.5", digestA), ha("2026.12.2", "1.5.6", digestB), "2026.12.2"},
		{"the version moved alone", ha("2026.12.1", "1.5.5", digestA), ha("2026.12.2", "1.5.5", digestA), "2026.12.2"},
		{"Matter moved alone", ha("2026.12.1", "1.5.5", digestA), ha("2026.12.1", "1.5.6", digestB), "2026.12.1 · Matter update"},
		{"Matter rebuilt under its version", ha("2026.12.1", "1.5.5", digestA), ha("2026.12.1", "1.5.5", digestB), "2026.12.1 · Matter update"},
		{"nothing moved", ha("2026.12.1", "1.5.5", digestA), ha("2026.12.1", "1.5.5", digestA), "2026.12.1 · settings update"},
		{"Matter added", Release{Version: "2026.12.1", Parts: []Part{part("app", "", digestA)}}, ha("2026.12.1", "1.5.5", digestA), "2026.12.1 · Matter update"},
		{"two moved", Release{Version: "2.1.0", Parts: []Part{part("app", "2.1.0", digestA), part("samba", "4.25.1", digestA), part("cache", "1", digestA)}},
			Release{Version: "2.1.0", Parts: []Part{part("app", "2.1.0", digestA), part("samba", "4.25.2", digestB), part("cache", "2", digestB)}}, "2.1.0 · Samba and Cache update"},
		{"entries written before", Release{Version: "2.1.0-4.25.1.1"}, Release{Version: "2.1.0-4.25.1.2"}, "2.1.0-4.25.1.2"},
	} {
		if got := tc.to.Since(tc.from); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}

// TestValidateRejects is the security boundary, case by case. Each entry is a way a rotten or
// hostile catalog entry could reach past the schema; all of them must be refused.
func TestValidateRejects(t *testing.T) {
	for _, tc := range []struct {
		name string
		bend func(*Manifest)
	}{
		{"empty app name", func(m *Manifest) { m.Name = "" }},
		{"app name with slash", func(m *Manifest) { m.Name = "evil/../../etc" }},
		{"app name with dots", func(m *Manifest) { m.Name = ".." }},
		{"uppercase app name", func(m *Manifest) { m.Name = "HomeAssistant" }},
		{"no containers", func(m *Manifest) { m.Containers = nil }},
		{"negative minimum memory", func(m *Manifest) { m.MinMemoryMB = -1 }},
		{"negative peak memory", func(m *Manifest) { m.MinMemoryMB, m.PeakMemoryMB = 64, -2 }},
		{"no ceiling with no typical figure", func(m *Manifest) { m.PeakMemoryMB = NoPeak }},
		{"peak memory under the typical figure", func(m *Manifest) { m.MinMemoryMB, m.PeakMemoryMB = 64, 32 }},
		{"peak memory with no typical figure", func(m *Manifest) { m.PeakMemoryMB = 256 }},
		{"container name not a slug", func(m *Manifest) { m.Containers[0].Name = "../escape" }},
		{"tagged image", func(m *Manifest) { m.Containers[0].Image = "ghcr.io/foo/bar:latest" }},
		{"bare image", func(m *Manifest) { m.Containers[0].Image = "redis" }},
		{"short digest", func(m *Manifest) { m.Containers[0].Image = "r@sha256:abc" }},
		{"relative mount", func(m *Manifest) { m.Containers[0].Mounts[0].Path = "config" }},
		{"mount with dotdot", func(m *Manifest) { m.Containers[0].Mounts[0].Path = "/config/../../etc" }},
		{"unclean mount", func(m *Manifest) { m.Containers[0].Mounts[0].Path = "/config/" }},
		{"unknown tier", func(m *Manifest) { m.Containers[0].Mounts[0].Tier = "backup" }},
		{"no tier", func(m *Manifest) { m.Containers[0].Mounts[0].Tier = "" }},
		{"mount dir a path", func(m *Manifest) { m.Containers[0].Mounts[0].Dir = "a/b" }},
		{"mount dir dotdot", func(m *Manifest) { m.Containers[0].Mounts[0].Dir = ".." }},
		{"no mount dir", func(m *Manifest) { m.Containers[0].Mounts[0].Dir = "" }},
		{"mount path with newline", func(m *Manifest) { m.Containers[0].Mounts[0].Path = "/config\nPodmanArgs=--privileged" }},
		{"two mounts at one path", func(m *Manifest) {
			m.Containers[0].Mounts = append(m.Containers[0].Mounts, Mount{Tier: TierCache, Dir: "c", Path: "/config"})
		}},
		{"bad env key", func(m *Manifest) { m.Containers[0].Env = map[string]string{"a b": "c"} }},
		{"env naming a variable", func(m *Manifest) { m.Containers[0].Env = map[string]string{"K": "--user ${HOME}"} }},
		{"env with a bare dollar", func(m *Manifest) { m.Containers[0].Env = map[string]string{"K": "costs $5"} }},
		{"env with a doubled dollar", func(m *Manifest) { m.Containers[0].Env = map[string]string{"K": "$" + UserPlaceholder} }},
		{"command argument with a space", func(m *Manifest) { m.Containers[0].Command = []string{"serve --privileged"} }},
		{"command argument with a newline", func(m *Manifest) { m.Containers[0].Command = []string{"serve\nPodmanArgs=--privileged"} }},
		{"command naming a variable", func(m *Manifest) { m.Containers[0].Command = []string{"--home=$HOME"} }},
		{"command with a specifier", func(m *Manifest) { m.Containers[0].Command = []string{"--host=%H"} }},
		{"command with a quote", func(m *Manifest) { m.Containers[0].Command = []string{`--name="x"`} }},
		{"command with a backslash", func(m *Manifest) { m.Containers[0].Command = []string{`a\b`} }},
		{"command with a lone semicolon", func(m *Manifest) { m.Containers[0].Command = []string{"serve", ";", "rm"} }},
		{"command with an empty argument", func(m *Manifest) { m.Containers[0].Command = []string{""} }},
		{"port zero", func(m *Manifest) { m.Containers[0].Port = 0 }},
		{"port too high", func(m *Manifest) { m.Containers[0].Port = 70000 }},
		{"health path relative", func(m *Manifest) { m.Containers[0].HealthPath = "healthz" }},
		{"health path dotdot", func(m *Manifest) { m.Containers[0].HealthPath = "/a/../../b" }},
		{"no primary", func(m *Manifest) { m.Containers[0].Primary = false }},
		{"two primaries", func(m *Manifest) {
			c := m.Containers[0]
			c.Name = "second"
			c.Image = digestB
			m.Containers = append(m.Containers, c)
		}},
		{"duplicate container names", func(m *Manifest) {
			c := m.Containers[0]
			c.Primary = false
			c.Image = digestB
			m.Containers = append(m.Containers, c)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := good()
			tc.bend(&m)
			if err := m.Validate(); err == nil {
				t.Fatalf("Validate accepted %s: %+v", tc.name, m)
			}
		})
	}
}

// TestValidateRejectsUnitInjection is the sharpest edge of the boundary. The renderer writes INI,
// so a newline smuggled through any rendered field lets a catalog entry append its own directives
// ("PodmanArgs=--privileged"), granting by injection exactly what the schema withholds by
// omission. If this ever goes green with the check removed, the "inexpressible" property is gone
// and only the wording survives.
func TestValidateRejectsUnitInjection(t *testing.T) {
	const inject = "x\nPodmanArgs=--privileged"
	for _, tc := range []struct {
		name string
		bend func(*Manifest)
	}{
		{"version", func(m *Manifest) { m.Version = inject }},
		{"env value", func(m *Manifest) { m.Containers[0].Env = map[string]string{"TZ": inject} }},
		{"health path", func(m *Manifest) { m.Containers[0].HealthPath = "/ok" + inject }},
		{"carriage return in env", func(m *Manifest) { m.Containers[0].Env = map[string]string{"TZ": "a\rb"} }},
		{"NUL in env", func(m *Manifest) { m.Containers[0].Env = map[string]string{"TZ": "a\x00b"} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := good()
			tc.bend(&m)
			if err := m.Validate(); err == nil {
				t.Fatalf("Validate accepted a line break in %s — unit injection is possible", tc.name)
			}
		})
	}
}

// TestAcceptsRealWorldRegistryForms: the shapes a real catalog entry carries. The ported form is a
// regression test: a digest pattern with no `:` silently refuses every registry on a non-default
// port, which otherwise only an integration test running one would find.
func TestAcceptsRealWorldRegistryForms(t *testing.T) {
	for _, image := range []string{
		"ghcr.io/home-assistant/home-assistant@sha256:" + hex64,
		"registry.example.com:5000/briard-fixture@sha256:" + hex64,
		"10.0.0.99:5000/briard-fixture@sha256:" + hex64,
		"docker.io/library/redis@sha256:" + hex64,
		"redis@sha256:" + hex64,
		"registry.example.com:5000/a/b/c@sha256:" + hex64,
	} {
		t.Run(image, func(t *testing.T) {
			m := good()
			m.Containers[0].Image = image
			if err := m.Validate(); err != nil {
				t.Fatalf("Validate rejected a legitimate reference %q: %v", image, err)
			}
		})
	}
}

// TestStillRejectsMalformedRegistryForms: allowing ports in the pattern must not open it to
// references that are not digest-pinned at all, which is the property doing the work.
func TestStillRejectsMalformedRegistryForms(t *testing.T) {
	for _, image := range []string{
		"registry.example.com:5000/foo:latest",                             // tagged, not pinned
		"registry.example.com:notaport/foo@sha256:" + hex64,                // bogus port
		"registry.example.com:5000/foo@sha512:" + hex64,                    // wrong algorithm
		"registry.example.com:5000/foo@sha256:abc",                         // truncated digest
		"registry.example.com:5000/../foo@sha256:" + hex64,                 // path traversal
		"registry.example.com:5000/foo@sha256:" + strings.Repeat("AB", 32), // non-lowercase hex
	} {
		t.Run(image, func(t *testing.T) {
			m := good()
			m.Containers[0].Image = image
			if err := m.Validate(); err == nil {
				t.Fatalf("Validate accepted %q", image)
			}
		})
	}
}

// TestStatelessContainerNeedsNoMount: no mounts is legitimate and means "keeps nothing",
// which must not be confused with a validation failure.
func TestStatelessContainerNeedsNoMount(t *testing.T) {
	m := good()
	m.Containers[0].Mounts = nil
	if err := m.Validate(); err != nil {
		t.Fatalf("Validate rejected a stateless container: %v", err)
	}
}

// TestMultiContainerPod: the two-container shape of one pod.
func TestMultiContainerPod(t *testing.T) {
	m := good()
	m.Containers = append(m.Containers, Container{
		Name:   "cache",
		Image:  digestB,
		Mounts: []Mount{{Tier: TierData, Dir: "cache", Path: "/data"}},
	})
	if err := m.Validate(); err != nil {
		t.Fatalf("Validate rejected a two-container pod: %v", err)
	}
	if m.Primary().Name != "ha" {
		t.Fatalf("Primary() = %q, want ha", m.Primary().Name)
	}
}

// The network field is a closed enum and its silence means private. Both halves carry weight:
// silence yielding the less capable shape is property 2 working as stated, and refusing an
// unrecognised word stops a misspelled `"network":"hostt"` from installing, running, and finding
// no devices with nothing anywhere saying why.
func TestNetworkIsAClosedEnumDefaultingToPrivate(t *testing.T) {
	base := func(network string) Manifest {
		m := Manifest{Name: "svc", Version: "1", Network: network, Containers: []Container{{
			Name: "app", Image: digestA, Primary: true, Port: 8080, HealthPath: "/healthz",
		}}}
		return m
	}
	// Absent and explicit-private are the same answer, so no caller can handle them differently.
	for _, network := range []string{"", NetworkPrivate} {
		m := base(network)
		if err := m.Validate(); err != nil {
			t.Errorf("network %q rejected: %v", network, err)
		}
		if m.HostNetwork() {
			t.Errorf("network %q reads as host networking; silence must mean private", network)
		}
	}
	host := base(NetworkHost)
	if err := host.Validate(); err != nil {
		t.Errorf("network %q rejected: %v", NetworkHost, err)
	}
	if !host.HostNetwork() {
		t.Error("an explicit host manifest does not read as host networking")
	}
	for _, bad := range []string{"hostt", "HOST", "bridge", "none", "container:x"} {
		if err := base(bad).Validate(); err == nil {
			t.Errorf("network %q validated; an unrecognised mode must be refused, never defaulted", bad)
		}
	}
}

// A manifest written before the field existed still parses, and parses as private -- which is what
// makes "silence means private" a compatibility property as well as a security one.
func TestAManifestWithoutTheFieldParsesAsPrivate(t *testing.T) {
	raw := []byte(`{"name":"svc","version":"1","containers":[{"name":"app",` +
		`"image":"` + digestA + `","primary":true,"port":8080,"healthPath":"/healthz"}]}`)
	m, _, err := Parse(raw)
	if err != nil {
		t.Fatalf("a manifest with no network field did not parse: %v", err)
	}
	if m.HostNetwork() {
		t.Error("a manifest that says nothing about networking got host networking")
	}
}

// TestMountsInEveryTier: each tier is sayable, a mount may sit inside another (Home Assistant's
// backups inside its config), and two containers may share one directory. UsesTier answers for
// the app and for each container.
func TestMountsInEveryTier(t *testing.T) {
	m := good()
	m.Containers[0].Mounts = []Mount{
		{Tier: TierData, Dir: "config", Path: "/config"},
		{Tier: TierUnversioned, Dir: "backups", Path: "/config/backups"},
		{Tier: TierFiles, Dir: "media", Path: "/media"},
	}
	m.Containers = append(m.Containers, Container{Name: "worker", Image: digestB,
		Mounts: []Mount{{Tier: TierCache, Dir: "thumbs", Path: "/cache"}, {Tier: TierFiles, Dir: "media", Path: "/media"}}})
	if err := m.Validate(); err != nil {
		t.Fatalf("Validate refused mounts in every tier: %v", err)
	}
	for _, tier := range Tiers {
		if !m.UsesTier(tier) {
			t.Errorf("UsesTier(%q) = false", tier)
		}
	}
	if m.Containers[0].UsesTier(TierCache) || !m.Containers[1].UsesTier(TierCache) {
		t.Error("UsesTier answered for the app, not the container")
	}
	m.Containers = m.Containers[:1]
	if m.UsesTier(TierCache) {
		t.Error("UsesTier(cache) = true for an app that mounts no cache")
	}
}

// TestMinBriardIsAReleaseID: the floor a version may carry is a release id of the release
// channel, compared on its date field, so anything without one is refused at parse and never
// reaches a node as a floor nothing can satisfy. No floor is the ordinary case.
func TestMinBriardIsAReleaseID(t *testing.T) {
	doc := func(floor string) []byte {
		return []byte(`{"name":"x","version":"1","minBriard":"` + floor + `","containers":[{"name":"a","image":"example.org/a@sha256:` +
			strings.Repeat("1", 64) + `","primary":true,"port":80,"healthPath":"/"}]}`)
	}
	m, _, err := Parse(doc("v5.26112015.d76f0bc"))
	if err != nil || m.MinBriard != "v5.26112015.d76f0bc" {
		t.Fatalf("a release id as the floor: %q, %v", m.MinBriard, err)
	}
	for _, bad := range []string{"5.26112015.d76f0bc", "v5.2611201.d76f0bc", "v5.dirty", "v5.26112015", "latest", "v5.26112015.d76f0bc; rm -rf /"} {
		if _, _, err := Parse(doc(bad)); !errors.Is(err, ErrInvalid) {
			t.Errorf("minBriard %q was accepted (%v)", bad, err)
		}
	}
}

// The user's placeholder is the one `$` an env value may hold: the node expands it when the
// container starts, and any other would be expanded or emptied the same way, unasked.
func TestAnEnvValueMayNameTheUser(t *testing.T) {
	m := good()
	if m.NamesUser() {
		t.Fatal("a manifest with no placeholder is read as naming the user")
	}
	m.Containers[0].Env = map[string]string{"INSTALL": "--default-user " + UserPlaceholder + " --api", "TZ": "Europe/Athens"}
	if err := m.Validate(); err != nil {
		t.Fatalf("Validate refused the placeholder: %v", err)
	}
	if !m.NamesUser() || !m.Containers[0].NamesUser() {
		t.Fatal("a manifest holding the placeholder is not read as naming the user")
	}
}

// The commands the catalog gives, Docker's engine's and ESPHome's dashboard's, are what the
// argument pattern must let through.
func TestACommandOfFlagsPathsAndAddresses(t *testing.T) {
	m := good()
	m.Containers[0].Command = []string{
		"dockerd", "--host=unix:///run/briard/docker.sock", "--default-address-pool=base=172.16.0.0/12,size=24",
		"dashboard", "/config", "--ha-addon", "--ingress-host", "127.0.0.1", "--ingress-port", "6052",
	}
	if err := m.Validate(); err != nil {
		t.Fatalf("Validate refused a command of flags, paths and addresses: %v", err)
	}
}

// An entry's peak is the figure it declares, and PeakFactor times what it typically holds when it
// declares none; an entry that declares neither has none, and neither has one that declares no
// ceiling, which is valid with a typical figure.
func TestPeakIsDeclaredOrDerived(t *testing.T) {
	for _, c := range []struct{ typical, declared, want int }{
		{128, 0, 512},
		{128, 400, 400},
		{128, 128, 128},
		{0, 0, 0},
		{128, NoPeak, 0},
	} {
		m := Manifest{MinMemoryMB: c.typical, PeakMemoryMB: c.declared}
		if got := m.PeakMB(); got != c.want {
			t.Errorf("typical %d, declared peak %d: PeakMB() = %d, want %d", c.typical, c.declared, got, c.want)
		}
	}
	m := good()
	m.MinMemoryMB, m.PeakMemoryMB = 128, NoPeak
	if err := m.Validate(); err != nil {
		t.Errorf("a typical figure with no ceiling is refused: %v", err)
	}
}

// A container started on connect is a second container of a host-networked app, with the port
// that starts it; anything else is refused, as is a value that is not the one the node knows.
func TestStartOnConnect(t *testing.T) {
	onConnect := func() Manifest {
		m := good()
		m.Network = NetworkHost
		m.Containers = append(m.Containers, Container{Name: "matter", Image: digestB, Start: StartOnConnect, Port: 5580,
			Command: []string{"--listen-address", OnConnectSocket}})
		return m
	}
	m := onConnect()
	if err := m.Validate(); err != nil {
		t.Fatalf("Validate refused a container started on connect: %v", err)
	}
	if !m.Containers[1].OnConnect() || m.Containers[0].OnConnect() {
		t.Fatal("OnConnect does not read Start")
	}
	for name, spoil := range map[string]func(*Manifest){
		"a private pod":    func(m *Manifest) { m.Network = "" },
		"the primary":      func(m *Manifest) { m.Containers[0].Start = StartOnConnect },
		"no port":          func(m *Manifest) { m.Containers[1].Port = 0 },
		"a port too large": func(m *Manifest) { m.Containers[1].Port = 70000 },
		"another value":    func(m *Manifest) { m.Containers[1].Start = "on-demand" },
	} {
		m := onConnect()
		spoil(&m)
		if err := m.Validate(); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: Validate = %v, want ErrInvalid", name, err)
		}
	}
}
