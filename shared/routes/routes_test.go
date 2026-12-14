package routes

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// svc is a fronted app in the shape converge writes.
func svc(name, host string, port string) App {
	return App{
		Name: name, Hosts: []string{host}, Address: "127.0.0.1",
		Health: "http://:" + port + "/healthz",
		Routes: []Route{{Listen: ListenName, To: "http://:" + port}},
	}
}

// The one measured constraint the design turns on: one label before `.local`, because
// `mdns4_minimal` (the resolver in Debian/Ubuntu's nsswitch) handles exactly one. A hierarchical
// `home-assistant.briard-brave-elf.local` would publish fine and resolve nowhere -- invisible from
// the publishing side.
func TestHostNameIsASingleLabel(t *testing.T) {
	got := HostName("brave-elf", "home-assistant")
	if got != "briard-brave-elf-home-assistant.local" {
		t.Fatalf("HostName = %q, want the flock-scoped single label", got)
	}
	if labels := strings.Split(strings.TrimSuffix(got, ".local"), "."); len(labels) != 1 {
		t.Fatalf("HostName = %q, which is %d labels before .local; mdns4_minimal resolves one", got, len(labels))
	}
	// No flock name, no name: `briard--home-assistant.local` is worse than silence, and the same
	// rule already governs the flock's own publisher.
	if got := HostName("", "home-assistant"); got != "" {
		t.Errorf("HostName with no flock = %q, want no name at all", got)
	}
}

// What a client actually sends in Host, all of which must find the same app: the port when it
// is not the scheme's default, a trailing dot from a fully-qualified resolver, and any case.
func TestLookupNormalisesWhatClientsSend(t *testing.T) {
	tbl := Table{Apps: []App{svc("home-assistant", "briard-brave-elf-home-assistant.local", "8123")}}
	for _, host := range []string{
		"briard-brave-elf-home-assistant.local",
		"briard-brave-elf-home-assistant.local:80",
		"briard-brave-elf-home-assistant.local.",
		"briard-brave-elf-home-assistant.local.:443",
		"BRIARD-BRAVE-ELF-Home-Assistant.local",
		"  briard-brave-elf-home-assistant.local  ",
	} {
		if s, ok := tbl.Lookup(host); !ok || s.Name != "home-assistant" {
			t.Errorf("Lookup(%q) = %+v %v, want the app", host, s, ok)
		}
	}
	if _, ok := tbl.Lookup("192.168.1.100"); ok {
		t.Error("the bare address matched an app; it belongs to the node, not to one of them")
	}
}

// An IPv6 literal has colons of its own, so the port must come off the last one and only when the
// address is not bare -- a naive split truncates every v6 Host to "[".
func TestNormaliseKeepsIPv6Literals(t *testing.T) {
	for in, want := range map[string]string{
		"[fe80::1]:8080": "[fe80::1]",
		"[fe80::1]":      "[fe80::1]",
		"fe80::1":        "fe80::1",
		"host.local:80":  "host.local",
	} {
		if got := Normalise(in); got != want {
			t.Errorf("Normalise(%q) = %q, want %q", in, got, want)
		}
	}
}

// One address per app, spliced into every host-less spec: an app is one pod, a pod one network
// namespace, so the address is an app fact and endpoints carry only ports -- the private-network
// flip changes one field rather than every URL in the file.
func TestResolveSplicesTheServiceAddress(t *testing.T) {
	s := App{Name: "x", Address: "10.89.0.7", Health: "http://:9883/api/v1/listeners",
		Routes: []Route{{Listen: ListenName, To: "http://:9001"}}}
	for spec, want := range map[string]string{
		"http://:9883/api/v1/listeners": "http://10.89.0.7:9883/api/v1/listeners",
		"http://:9001":                  "http://10.89.0.7:9001",
	} {
		u, err := s.Resolve(spec)
		if err != nil || u.String() != want {
			t.Errorf("Resolve(%q) = %v, %v; want %q", spec, u, err, want)
		}
	}
	// IPv6 addresses must come back bracketed, or the dialer parses the last group as a port.
	v6 := App{Name: "x", Address: "fd00::5"}
	if u, err := v6.Resolve("http://:8080"); err != nil || u.String() != "http://[fd00::5]:8080" {
		t.Errorf("Resolve on a v6 address = %v, %v", u, err)
	}
	// No address is an error, never a silent localhost.
	if _, err := (App{Name: "x"}).Resolve("http://:1"); err == nil {
		t.Error("an app with no address resolved; the caller would dial nowhere")
	}
}

// The host-less rule is a security boundary, not a spelling convention: the only address ever
// spliced in is the app's own, so no table, however written, can aim the reverse proxy at another
// machine. Validate makes that true of the document rather than of whatever code happens to read
// it.
func TestValidateRefusesATargetThatNamesAHost(t *testing.T) {
	for _, tbl := range []Table{
		{Apps: []App{{Name: "x", Address: "127.0.0.1",
			Routes: []Route{{Listen: ListenName, To: "http://evil.example:80"}}}}},
		{Apps: []App{{Name: "x", Address: "127.0.0.1", Health: "http://evil.example:80/z"}}},
	} {
		if err := tbl.Validate(); err == nil {
			t.Errorf("a table naming another host validated: %+v", tbl.Apps)
		} else if !strings.Contains(err.Error(), "host") {
			t.Errorf("unhelpful error for an off-node target: %v", err)
		}
	}
	// And a port is required: a spec without one would dial :80 by default, silently.
	bad := Table{Apps: []App{{Name: "x", Address: "127.0.0.1",
		Routes: []Route{{Listen: ListenName, To: "http://"}}}}}
	if err := bad.Validate(); err == nil {
		t.Error("a route with no port validated")
	}
}

// A gate header names a plain header beside a gate: never alone (there would be no secret to send),
// and never something that could split the request or name a second header.
func TestValidateHoldsAGateHeaderToAHeaderBesideAGate(t *testing.T) {
	ok := App{Name: "mealie", Gate: "/run/briard/mealie/secret", GateHeader: "X-Mealie-Reverse-Proxy-Secret"}
	if err := (Table{Apps: []App{ok}}).Validate(); err != nil {
		t.Fatalf("a gate header beside a gate was refused: %v", err)
	}
	for _, a := range []App{
		{Name: "mealie", GateHeader: "X-Mealie-Reverse-Proxy-Secret"},
		{Name: "mealie", Gate: "/run/s", GateHeader: "X-Secret: 1\r\nX-Forwarded-User: admin"},
		{Name: "mealie", Gate: "/run/s", GateHeader: "X Secret"},
	} {
		if err := (Table{Apps: []App{a}}).Validate(); err == nil {
			t.Errorf("gate header %q (gate %q) validated", a.GateHeader, a.Gate)
		}
	}
}

// A gate by address stands alone, never beside a secret; an open path is a clean directory of a
// gated app, never "/" and never a bare prefix that would open more than it names.
func TestValidateHoldsOpenPathsToCleanDirectoriesOfAGatedApp(t *testing.T) {
	ok := App{Name: "navidrome", GateByAddress: true, Open: []string{"/rest/", "/a/b/"}}
	if err := (Table{Apps: []App{ok}}).Validate(); err != nil {
		t.Fatalf("open paths of an app gated by address were refused: %v", err)
	}
	for _, a := range []App{
		{Name: "navidrome", GateByAddress: true, Gate: "/run/s"},
		{Name: "navidrome", GateByAddress: true, Gate: "/run/s", GateHeader: "X-Secret"},
		{Name: "navidrome", Open: []string{"/rest/"}},
		{Name: "navidrome", GateByAddress: true, Open: []string{"/"}},
		{Name: "navidrome", GateByAddress: true, Open: []string{"/rest"}},
		{Name: "navidrome", GateByAddress: true, Open: []string{"rest/"}},
		{Name: "navidrome", GateByAddress: true, Open: []string{"/rest/../"}},
		{Name: "navidrome", GateByAddress: true, Open: []string{"/rest//"}},
	} {
		if err := (Table{Apps: []App{a}}).Validate(); err == nil {
			t.Errorf("%+v validated", a)
		}
	}
}

// An unknown listener is refused, never skipped: a route the reverse proxy silently drops is an
// app unreachable with nothing saying why, which looks like a user error. It also makes adding
// `tls:<port>` a change nobody can half-deploy.
func TestValidateRefusesAnUnimplementedListener(t *testing.T) {
	tbl := Table{Apps: []App{{Name: "mosquitto", Address: "127.0.0.1",
		Routes: []Route{{Listen: "tls:8883", To: "http://:1883"}}}}}
	if err := tbl.Validate(); err == nil {
		t.Fatal("a route on an unimplemented listener validated; it would be silently unserved")
	} else if !strings.Contains(err.Error(), "tls:8883") {
		t.Errorf("the error does not name the listener it refused: %v", err)
	}
}

// The table is written by one process and read by two: it must survive the round trip exactly,
// and refuse a field this build does not understand rather than route on a partly read table.
func TestMarshalParseRoundTripAndRefusesUnknownFields(t *testing.T) {
	in := Table{Apps: []App{
		svc("home-assistant", "briard-brave-elf-home-assistant.local", "8123"),
		// The broker: named and probed, with no route. Absence says "the reverse proxy may not
		// serve this" -- no address here for the reverse proxy to be trusted not to use.
		{Name: "mosquitto", Hosts: []string{"briard-brave-elf-mosquitto.local"},
			Address: "127.0.0.1", Health: "http://:9883/api/v1/listeners"},
	}}
	raw, err := in.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	out, err := Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Apps) != 2 {
		t.Fatalf("round trip lost an app: %+v", out.Apps)
	}
	ha, ok := out.Lookup("briard-brave-elf-home-assistant.local")
	if !ok {
		t.Fatal("the fronted app did not survive the round trip")
	}
	if r, ok := ha.Route(ListenName); !ok || r.To != "http://:8123" {
		t.Errorf("route = %+v %v, want the host-less target", r, ok)
	}
	// The broker's name is ours -- it matches -- and there is nothing to serve under it. Both
	// halves matter: the reverse proxy needs the match to say so instead of 404ing.
	mq, ok := out.Lookup("briard-brave-elf-mosquitto.local")
	if !ok {
		t.Fatal("the broker's name did not match; the reverse proxy would 404 a name it owns")
	}
	if _, ok := mq.Route(ListenName); ok {
		t.Error("the broker has a route; its management API would be republished on the LAN")
	}
	if mq.Health == "" {
		t.Error("the broker has no health endpoint; not-fronted must not mean not-probed")
	}
	if _, err := Parse([]byte(`{"apps":[{"name":"x","privileged":true}]}`)); err == nil {
		t.Error("a table carrying an unknown field parsed; a partly-understood table must be refused")
	}
}

// TestInstanceNameIsTheHostNameWithoutTheDomain — the instance label and its SRV target must be
// the same name, guaranteed by deriving one from the other. A second composition would drift
// silently: the record resolves nowhere while both halves look plausible in the file.
func TestInstanceNameIsTheHostNameWithoutTheDomain(t *testing.T) {
	host := HostName("brave-elf", "mosquitto")
	name := InstanceName("brave-elf", "mosquitto")
	if name != "briard-brave-elf-mosquitto" {
		t.Errorf("InstanceName = %q, want the flock-scoped label", name)
	}
	if name+".local" != host {
		t.Errorf("the instance %q and the host %q are not the same name", name, host)
	}
	// No flock name yields no label, exactly as it yields no host: a node between install and its
	// first name announces nothing rather than a guess.
	if got := InstanceName("", "mosquitto"); got != "" {
		t.Errorf("a nameless flock produced the instance label %q", got)
	}
}

// TestValidateRefusesAnAnnouncementWithNothingToPointAt — the SRV target is the app's own name,
// so an announcement without one is aimed nowhere. Refused rather than published against the
// node-scoped guest hostname: after a failover every device that browsed for the broker would
// keep dialling the machine that just demoted.
func TestValidateRefusesAnAnnouncementWithNothingToPointAt(t *testing.T) {
	tbl := Table{Apps: []App{{Name: "mosquitto", Address: "10.12.9.3",
		Announce: []Announcement{{Name: "briard-brave-elf-mosquitto", Type: "_mqtt._tcp", Port: 1883}}}}}
	if err := tbl.Validate(); err == nil {
		t.Fatal("an announcement with no host validated; it would resolve nowhere")
	} else if !strings.Contains(err.Error(), "no name to point it at") {
		t.Errorf("the error does not say what is missing: %v", err)
	}
}

// TestValidateRefusesUnusableAnnouncements — these strings become arguments to a publisher on a
// household's LAN, and the publisher splits them on tabs. A malformed type is a record avahi
// refuses and nobody notices; a tab in a name is a shifted line, i.e. a port parsed as a type.
func TestValidateRefusesUnusableAnnouncements(t *testing.T) {
	for _, tc := range []struct {
		what string
		a    Announcement
	}{
		{"no instance name", Announcement{Type: "_mqtt._tcp", Port: 1883}},
		{"a tab in the name", Announcement{Name: "briard\tevil", Type: "_mqtt._tcp", Port: 1883}},
		{"a newline in the name", Announcement{Name: "briard\nevil", Type: "_mqtt._tcp", Port: 1883}},
		{"no type", Announcement{Name: "briard-x", Port: 1883}},
		{"a bare protocol name", Announcement{Name: "briard-x", Type: "mqtt", Port: 1883}},
		{"an unknown transport", Announcement{Name: "briard-x", Type: "_mqtt._sctp", Port: 1883}},
		{"port zero", Announcement{Name: "briard-x", Type: "_mqtt._tcp"}},
		{"a port out of range", Announcement{Name: "briard-x", Type: "_mqtt._tcp", Port: 70000}},
	} {
		tbl := Table{Apps: []App{{Name: "mosquitto", Hosts: []string{"briard-x.local"},
			Address: "10.12.9.3", Announce: []Announcement{tc.a}}}}
		if err := tbl.Validate(); err == nil {
			t.Errorf("an announcement with %s validated: %+v", tc.what, tc.a)
		}
	}
	// The control: the shape converge actually writes has to pass, or the assertions above are
	// vacuous and the broker is never announced at all.
	tbl := Table{Apps: []App{{Name: "mosquitto", Hosts: []string{"briard-brave-elf-mosquitto.local"},
		Address: "10.12.9.3", Announce: []Announcement{{Name: "briard-brave-elf-mosquitto", Type: "_mqtt._tcp", Port: 1883}}}}}
	if err := tbl.Validate(); err != nil {
		t.Errorf("the broker's own announcement was refused: %v", err)
	}
	// And it survives the file, which is the only form the publisher ever sees.
	raw, err := tbl.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	out, err := Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	mq, _ := out.Get("mosquitto")
	if len(mq.Announce) != 1 || mq.Announce[0].Type != "_mqtt._tcp" || mq.Announce[0].Port != 1883 {
		t.Errorf("the announcement did not survive the round trip: %+v", mq.Announce)
	}
}

// The casa name is the app under the flock under the zone, and nothing for a flock
// with no name -- the same rule HostName follows, so a nameless node routes nothing in either form.
func TestCasaHostNameIsTheAppUnderTheFlock(t *testing.T) {
	if got := CasaHostName("brave-elf", "home-assistant"); got != "home-assistant.brave-elf.briard.casa" {
		t.Fatalf("CasaHostName = %q", got)
	}
	if got := CasaHostName("", "home-assistant"); got != "" {
		t.Fatalf("a nameless flock has a casa name: %q", got)
	}
	if got := CasaHostName("brave-elf", ""); got != "" {
		t.Fatalf("a nameless app has a casa name: %q", got)
	}
}

// The bare names are what a household types and every print site shows; the flock-scoped names
// stay the identity. HostNames alone decides the order, and Hosts[0] must stay flock-scoped: it
// is the SRV target announcements point at, and two flocks aiming broker records at one shared
// `briard-mosquitto.local` would send a device to whichever answered first.
func TestBareNamesRideBesideTheFlockScopedOnes(t *testing.T) {
	if got := BareHostName("home-assistant"); got != "briard-home-assistant.local" {
		t.Errorf("BareHostName = %q", got)
	}
	if labels := strings.Split(strings.TrimSuffix(BareHostName("home-assistant"), ".local"), "."); len(labels) != 1 {
		t.Errorf("the bare name is %d labels before .local; mdns4_minimal resolves one", len(labels))
	}
	if BareFlockHostName != "briard.local" {
		t.Errorf("BareFlockHostName = %q", BareFlockHostName)
	}
	want := []string{"briard-brave-elf-home-assistant.local", "briard-home-assistant.local", "home-assistant.brave-elf.briard.casa"}
	got := HostNames("brave-elf", "home-assistant")
	if len(got) != len(want) {
		t.Fatalf("HostNames = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("HostNames[%d] = %q, want %q", i, got[i], want[i])
		}
	}
	// The bare alias never stands alone: a flock with no minted name routes nothing, rather than
	// answering `briard-home-assistant.local` for a flock it cannot name.
	if got := HostNames("", "home-assistant"); got != nil {
		t.Errorf("HostNames with no flock = %v, want none", got)
	}
	if got := BareHostName(""); got != "" {
		t.Errorf("BareHostName with no app = %q, want none", got)
	}
	// And the reverse proxy routes on the alias exactly as it does on the identity.
	tbl := Table{Apps: []App{{Name: "home-assistant", Hosts: HostNames("brave-elf", "home-assistant"),
		Address: "127.0.0.1", Routes: []Route{{Listen: ListenName, To: "http://:8123"}}}}}
	if s, ok := tbl.Lookup("BRIARD-HOME-ASSISTANT.local:80"); !ok || s.Name != "home-assistant" {
		t.Errorf("the bare alias is not routed: %v %v", s, ok)
	}
}

// A table written beside converge's is added after it, and an app keeps its name and every host it
// answers to: a container labelled with an app's name, or answering at one of its hosts, gets
// nothing, while the rest of that table still comes in.
func TestAddKeepsWhatIsThereFirst(t *testing.T) {
	apps := Table{Apps: []App{svc("docker", "briard-brave-elf-docker.local", "3552")}}
	other := Table{Apps: []App{
		svc("docker", "briard-brave-elf-other.local", "80"),
		svc("thief", "BRIARD-brave-elf-docker.local.", "80"),
		svc("site", "briard-brave-elf-site.local", "80"),
		svc("site", "briard-brave-elf-site2.local", "80"),
	}}
	got, left := apps.Add(other)
	var names []string
	for _, s := range got.Apps {
		names = append(names, s.Name)
	}
	if strings.Join(names, " ") != "docker site" {
		t.Errorf("added = %v, want the app, then the one new name", names)
	}
	if got.Apps[0].Hosts[0] != "briard-brave-elf-docker.local" {
		t.Errorf("the app lost its host: %v", got.Apps[0].Hosts)
	}
	if len(left) != 3 {
		t.Errorf("left out %q, want the app's name, its host and the second site", left)
	}
	if len(apps.Apps) != 1 {
		t.Errorf("Add changed the table it was called on: %v", apps.Apps)
	}
}

// The tables beside converge's are found by their names, and only theirs.
func TestOthers(t *testing.T) {
	dir := t.TempDir()
	for _, f := range []string{"routes.json", "routes.docker.json", "routes.a.json", "routesx.json", "routes.docker.json.tmp"} {
		if err := os.WriteFile(filepath.Join(dir, f), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	got := Others(filepath.Join(dir, "routes.json"))
	want := []string{filepath.Join(dir, "routes.a.json"), filepath.Join(dir, "routes.docker.json")}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("Others = %v, want %v", got, want)
	}
}

// Every row of the policy: what a browser sends for each kind of request, and what a client that
// is not a browser sends.
func TestCrossOriginIsRefusedAndEverythingElsePasses(t *testing.T) {
	for _, c := range []struct {
		name, method, site, mode, origin string
		upgrade, refused                 bool
	}{
		{"the page's own fetch", "POST", "same-origin", "cors", "http://a.local", false, false},
		{"the page's own WebSocket", "GET", "same-origin", "websocket", "http://a.local", true, false},
		{"a typed address", "GET", "none", "navigate", "", false, false},
		{"a link from another site", "GET", "cross-site", "navigate", "", false, false},
		{"a redirect from the same site", "GET", "same-site", "navigate", "", false, false},
		{"a form posted from another site", "POST", "cross-site", "navigate", "http://evil.local", false, true},
		{"a form posted from the same site", "POST", "same-site", "navigate", "https://x.brave-elf.briard.casa", false, true},
		{"a WebSocket from the same site", "GET", "same-site", "websocket", "https://x.brave-elf.briard.casa", true, true},
		{"another site's fetch", "GET", "cross-site", "cors", "http://evil.local", false, true},
		{"another site's image", "GET", "cross-site", "no-cors", "", false, true},
		{"a native client's GET", "GET", "", "", "", false, false},
		{"a native client's PUT", "PUT", "", "", "", false, false},
		{"an old browser's own POST", "POST", "", "", "http://a.local", false, false},
		{"an old browser's own WebSocket", "GET", "", "", "http://a.local", true, false},
		{"an old browser's POST from elsewhere", "POST", "", "", "http://evil.local", false, true},
		{"an old browser's WebSocket from elsewhere", "GET", "", "", "http://evil.local", true, true},
		{"an opaque origin's POST", "POST", "", "", "null", false, true},
	} {
		req := httptest.NewRequest(c.method, "http://a.local/x", nil)
		for k, v := range map[string]string{"Sec-Fetch-Site": c.site, "Sec-Fetch-Mode": c.mode, "Origin": c.origin} {
			if v != "" {
				req.Header.Set(k, v)
			}
		}
		if c.upgrade {
			req.Header.Set("Upgrade", "websocket")
		}
		if got := CrossOrigin(req); got != c.refused {
			t.Errorf("%s: refused %t, want %t", c.name, got, c.refused)
		}
	}
}
