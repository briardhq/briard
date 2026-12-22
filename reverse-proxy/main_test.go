package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"

	"net/url"
	"os"
	"strings"
	"testing"

	"briard.io/shared/routes"
	"time"
)

// get issues a GET against a test server and returns the status and body.
func get(t *testing.T, base, path string) (int, string) {
	t.Helper()
	resp, err := http.Get(base + path)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body)
}

// getHost is the same GET with a chosen Host header — which is the whole input to routing, so
// nearly every assertion below is one of these.
func getHost(t *testing.T, base, path, host string) (int, string) {
	t.Helper()
	req, err := http.NewRequest("GET", base+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Host = host
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body)
}

// fronted is a table entry for an app the reverse proxy may serve: httptest hands back a full URL,
// and the table wants the host and the port apart — one address per app, ports on the endpoints —
// exactly as converge writes it.
func fronted(name, host, server string) routes.App {
	s := named(name, host, server)
	u, _ := url.Parse(server)
	s.Routes = []routes.Route{{Listen: routes.ListenName, To: "http://:" + u.Port()}}
	return s
}

// named is the same entry with NO route: an app the household can name and the node can probe,
// which the reverse proxy is given no way to reach. mosquitto's shape.
func named(name, host, server string) routes.App {
	u, _ := url.Parse(server)
	s := routes.App{Name: name, Address: u.Hostname(), Health: "http://:" + u.Port() + "/healthz"}
	if host != "" {
		s.Hosts = []string{host}
	}
	return s
}

// bareRouter is a router with no dashboard behind it: the routing under test, nothing else.
func bareRouter(current func() *routing) *router { return newRouter(current, nil) }

// dashboard stands in for the household dashboard: it records what it was handed.
type dashboard struct {
	srv   *httptest.Server
	host  string
	proto string
	hits  int
}

func newDashboard(t *testing.T) *dashboard {
	d := &dashboard{}
	d.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		d.hits++
		d.host, d.proto = r.Host, r.Header.Get("X-Forwarded-Proto")
		fmt.Fprint(w, "dashboard")
	}))
	t.Cleanup(d.srv.Close)
	return d
}

func (d *dashboard) url() *url.URL {
	u, _ := url.Parse(d.srv.URL)
	return u
}

// fixed is a routing table that never reloads — the shape most tests want.
func fixed(t routes.Table) func() *routing {
	r := newRouting(t)
	return func() *routing { return r }
}

// The shipped state of a fresh node: nothing installed. The VIP must still answer (every name the
// node does not route goes to the dashboard, where the household gets in) and /healthz must say
// the node is ready, not sick: a node unhealthy forever because no app was ever installed is the
// zombie state this guards against.
func TestZeroAppReverseProxy(t *testing.T) {
	dash := newDashboard(t)
	srv := httptest.NewServer(newRouter(fixed(routes.Table{}), dash.url()))
	defer srv.Close()

	if code, body := get(t, srv.URL, "/healthz"); code != http.StatusOK || !strings.Contains(body, "no apps routed") {
		t.Errorf("/healthz with nothing routed = %d %q, want 200 saying so", code, body)
	}
	if dash.hits != 0 {
		t.Error("/healthz was forwarded; it is the node's own answer")
	}
	// The bare IP and the node's own name both land on the dashboard, with the Host the browser
	// typed and the scheme it used.
	if code, body := getHost(t, srv.URL, "/", "briard-brave-elf.local"); code != http.StatusOK || body != "dashboard" {
		t.Errorf("/ under the node's own name = %d %q, want the dashboard", code, body)
	}
	if dash.host != "briard-brave-elf.local" || dash.proto != "http" {
		t.Errorf("the dashboard was handed Host %q proto %q; want the browser's name and http", dash.host, dash.proto)
	}
	if code, _ := get(t, srv.URL, "/nope"); code != http.StatusOK {
		t.Errorf("/nope = %d; every path under an unrouted name is the dashboard's", code)
	}
	// A reverse proxy with nothing behind it says so rather than pretending.
	bare := httptest.NewServer(bareRouter(fixed(routes.Table{})))
	defer bare.Close()
	if code, _ := get(t, bare.URL, "/"); code != http.StatusServiceUnavailable {
		t.Errorf("/ with no dashboard = %d, want 503", code)
	}
}

// At unit scale: a request whose Host names a runtime-installed app reaches that app through the
// reverse proxy. A reverse proxy with one backend baked at guest-build time would leave every
// runtime-installed app unreachable on :80/:443; this property is keyed on the name rather than
// on there being exactly one thing to forward to.
func TestRoutesByHostToTheNamedApp(t *testing.T) {
	ha := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, "home-assistant-ok")
	}))
	defer ha.Close()
	mq := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, "mosquitto-ok")
	}))
	defer mq.Close()

	srv := httptest.NewServer(bareRouter(fixed(routes.Table{Apps: []routes.App{
		fronted("home-assistant", "briard-brave-elf-home-assistant.local", ha.URL),
		fronted("mosquitto", "briard-brave-elf-mosquitto.local", mq.URL),
	}})))
	defer srv.Close()

	// Each name reaches its own app. Two apps behind one address is the whole reason the reverse
	// proxy needs a table rather than a backend.
	for host, want := range map[string]string{
		"briard-brave-elf-home-assistant.local": "home-assistant-ok",
		"briard-brave-elf-mosquitto.local":      "mosquitto-ok",
		// What a client actually sends: the port when it is not the scheme's default, a trailing
		// dot from a fully-qualified resolver, and whatever case the user typed.
		"briard-brave-elf-home-assistant.local:80": "home-assistant-ok",
		"briard-brave-elf-home-assistant.local.":   "home-assistant-ok",
		"BRIARD-Brave-Elf-Home-Assistant.local":    "home-assistant-ok",
		"briard-brave-elf-mosquitto.local.:80":     "mosquitto-ok",
	} {
		if code, body := getHost(t, srv.URL, "/", host); code != http.StatusOK || body != want {
			t.Errorf("Host %q = %d %q, want 200 %q", host, code, body, want)
		}
	}
	// A name we do not serve is not an app's 404: it is the dashboard's, and this proxy has none
	// behind it, so it says so.
	if code, _ := getHost(t, srv.URL, "/", "192.168.1.100"); code != http.StatusServiceUnavailable {
		t.Errorf("the bare address = %d, want 503 from a reverse proxy with no dashboard", code)
	}
}

// /healthz is the node's, always, which N apps force: one backend could forward the question to
// itself; N cannot, and an app that is down must not make its node read as broken. The OS health
// gate and the rollback reflex read this, and converge-at-promotion puts app failures
// deliberately outside the promoter's reach.
func TestHealthIsTheNodesOwnAnswerNotAApps(t *testing.T) {
	dead := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "wedged", http.StatusServiceUnavailable)
	}))
	defer dead.Close()
	srv := httptest.NewServer(bareRouter(fixed(routes.Table{Apps: []routes.App{
		fronted("home-assistant", "briard-brave-elf-home-assistant.local", dead.URL),
	}})))
	defer srv.Close()

	code, body := get(t, srv.URL, "/healthz")
	if code != http.StatusOK {
		t.Errorf("/healthz with a wedged app = %d, want 200: the NODE is fine", code)
	}
	if !strings.Contains(body, "1 app(s) routed") || !strings.Contains(body, "home-assistant") {
		t.Errorf("/healthz = %q, want it to name what it routes", body)
	}
	// The app's own 503 is still visible where it belongs — through its own name.
	if code, _ := getHost(t, srv.URL, "/healthz", "briard-brave-elf-home-assistant.local"); code != http.StatusServiceUnavailable {
		t.Errorf("the app's own /healthz = %d, want its 503 forwarded", code)
	}
}

// An app routed by name whose backend the reverse proxy must not expose; mosquitto is the live
// case, and it is a security property, not a nicety. Its manifest port is the broker's management
// API, bound by mosquitto.conf where only this guest reaches it (the private pod's own namespace;
// loopback under host networking), and the reverse proxy runs in that same guest, so forwarding
// to it by name would republish a guest-only endpoint on the LAN. The name is still ours (it
// resolves to the VIP, where MQTT listens), so the answer says so instead of 404ing.
func TestRoutedButNotFronted(t *testing.T) {
	var reached bool
	mgmt := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		reached = true
		fmt.Fprint(w, "management-api")
	}))
	defer mgmt.Close()
	srv := httptest.NewServer(bareRouter(fixed(routes.Table{Apps: []routes.App{
		// A reachable address, deliberately: the node does probe it (it is what the health floor
		// GETs), and a test whose app had no address would prove only that the reverse proxy
		// cannot reach what does not exist.
		named("mosquitto", "briard-brave-elf-mosquitto.local", mgmt.URL),
	}})))
	defer srv.Close()

	code, body := getHost(t, srv.URL, "/", "briard-brave-elf-mosquitto.local")
	if code != http.StatusNotImplemented || !strings.Contains(body, "mosquitto") {
		t.Errorf("a not-fronted app = %d %q, want 501 naming it", code, body)
	}
	if reached {
		t.Error("the reverse proxy forwarded to a backend the table says it must not expose")
	}
}

// A node whose flock has no minted name has no per-app names either (routes.HostName), so it
// routes nothing: every request is the dashboard's, which is where "installed but unnamed" is
// said. The reverse proxy must not reach the app under any name.
func TestInstalledButUnnamed(t *testing.T) {
	var reached bool
	ha := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { reached = true }))
	defer ha.Close()
	dash := newDashboard(t)
	srv := httptest.NewServer(newRouter(fixed(routes.Table{Apps: []routes.App{
		fronted("home-assistant", "", ha.URL),
	}}), dash.url()))
	defer srv.Close()

	if code, body := getHost(t, srv.URL, "/", "briard-brave-elf-home-assistant.local"); code != http.StatusOK || body != "dashboard" {
		t.Errorf("an unnamed app's would-be name = %d %q, want the dashboard", code, body)
	}
	if reached {
		t.Error("the reverse proxy forwarded to an app the table gives no name")
	}
}

// A table beside converge's is routed with it from the next request, written, rewritten or
// removed, and never takes an app's name; one that does not parse costs only its own names.
func TestOtherTablesAreAddedAndFollowed(t *testing.T) {
	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, "app") }))
	defer app.Close()
	box := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, "container") }))
	defer box.Close()

	dir := t.TempDir()
	path := dir + "/routes.json"
	other := routes.OtherPath(path, "docker")
	put := func(p string, tb routes.Table) {
		t.Helper()
		raw, err := tb.Marshal()
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, raw, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	put(path, routes.Table{Apps: []routes.App{fronted("docker", "briard-brave-elf-docker.local", app.URL)}})
	rr := &routeReloader{path: path}
	srv := httptest.NewServer(bareRouter(rr.current))
	defer srv.Close()

	put(other, routes.Table{Apps: []routes.App{
		fronted("site", "briard-brave-elf-site.local", box.URL),
		fronted("thief", "briard-brave-elf-docker.local", box.URL),
	}})
	if code, body := getHost(t, srv.URL, "/", "briard-brave-elf-site.local"); code != http.StatusOK || body != "container" {
		t.Errorf("the container's name = %d %q, want it routed", code, body)
	}
	if _, body := getHost(t, srv.URL, "/", "briard-brave-elf-docker.local"); body != "app" {
		t.Errorf("the app's name = %q, want the app's: a container may not take it", body)
	}

	if err := os.WriteFile(other, []byte(`{"apps": [{"nam`), 0o644); err != nil {
		t.Fatal(err)
	}
	if code, _ := getHost(t, srv.URL, "/", "briard-brave-elf-site.local"); code != http.StatusServiceUnavailable {
		t.Errorf("on a half-written table beside = %d, want its names gone", code)
	}
	if _, body := getHost(t, srv.URL, "/", "briard-brave-elf-docker.local"); body != "app" {
		t.Errorf("on a half-written table beside, the app = %q, want it still routed", body)
	}

	put(other, routes.Table{Apps: []routes.App{fronted("site", "briard-brave-elf-site.local", box.URL)}})
	if _, body := getHost(t, srv.URL, "/", "briard-brave-elf-site.local"); body != "container" {
		t.Errorf("rewritten = %q, want the container again", body)
	}
	if err := os.Remove(other); err != nil {
		t.Fatal(err)
	}
	if code, _ := getHost(t, srv.URL, "/", "briard-brave-elf-site.local"); code != http.StatusServiceUnavailable {
		t.Errorf("removed = %d, want the name gone", code)
	}
}

// The table is rewritten under a running reverse proxy (that is what an install is), so it must
// be picked up without a restart, and a write caught half-done must cost nothing. Same discipline
// as the cert, for a bigger stake: a bad parse that emptied the table would take every app in the
// household off its name at once.
func TestRoutesHotReloadAndSurviveABadWrite(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, "payload-ok")
	}))
	defer backend.Close()

	dir := t.TempDir()
	path := dir + "/routes.json"
	t0 := time.Now()
	write := func(raw []byte, mt time.Time) {
		t.Helper()
		if err := os.WriteFile(path, raw, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, mt, mt); err != nil {
			t.Fatal(err)
		}
	}
	marshal := func(tb routes.Table) []byte {
		t.Helper()
		raw, err := tb.Marshal()
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}

	// A reverse proxy that starts before anything is installed: no file at all, and it still
	// answers.
	rr := &routeReloader{path: path}
	srv := httptest.NewServer(bareRouter(rr.current))
	defer srv.Close()
	if code, body := get(t, srv.URL, "/healthz"); code != http.StatusOK || !strings.Contains(body, "no apps routed") {
		t.Fatalf("/healthz with no table = %d %q, want 200 saying nothing is routed", code, body)
	}

	// The install writes the table. No restart, no reload signal: the next request routes.
	write(marshal(routes.Table{Apps: []routes.App{
		fronted("fixture", "briard-brave-elf-fixture.local", backend.URL),
	}}), t0.Add(2*time.Second))
	if code, body := getHost(t, srv.URL, "/", "briard-brave-elf-fixture.local"); code != http.StatusOK || body != "payload-ok" {
		t.Fatalf("after the install = %d %q, want it routed to the app", code, body)
	}

	// A half-written table keeps the last good one: the household's app stays reachable.
	write([]byte("{\"apps\": [{\"nam"), t0.Add(4*time.Second))
	if code, body := getHost(t, srv.URL, "/", "briard-brave-elf-fixture.local"); code != http.StatusOK || body != "payload-ok" {
		t.Errorf("on a half-written table = %d %q, want the last good route kept", code, body)
	}

	// An uninstall is an empty table, and it must take effect — "keep the last good one" is for a
	// table that will not parse, never for one that parses and says less than it used to.
	write(marshal(routes.Table{}), t0.Add(6*time.Second))
	if code, _ := getHost(t, srv.URL, "/", "briard-brave-elf-fixture.local"); code != http.StatusServiceUnavailable {
		t.Errorf("after an uninstall = %d, want 503: the name is nobody's and this proxy has no dashboard behind it", code)
	}
	if _, body := getHost(t, srv.URL, "/", "briard-brave-elf-fixture.local"); strings.Contains(body, "payload-ok") {
		t.Errorf("after an uninstall the name still reaches the app: %q", body)
	}
}

// What the proxy passes through matters as much as that it does. Home Assistant answers 400 to an
// X-Forwarded-For header from a proxy it has not been told to trust, so adding one for an app that
// has not said it accepts it (forwardTrust; nothing has, here) silently breaks the flagship app.
// And the client's Host has to survive: an app builds its absolute URLs from it, and it is also
// what chose this backend.
func TestProxyPassesTheClientHostAndNoForwardedHeaders(t *testing.T) {
	var gotHost string
	var gotXFF []string
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHost, gotXFF = r.Host, r.Header.Values("X-Forwarded-For")
		fmt.Fprint(w, "payload-ok")
	}))
	defer backend.Close()
	srv := httptest.NewServer(bareRouter(fixed(routes.Table{Apps: []routes.App{
		fronted("fixture", "home.example.test", backend.URL),
	}})))
	defer srv.Close()

	if code, _ := getHost(t, srv.URL, "/", "home.example.test"); code != http.StatusOK {
		t.Fatalf("proxied request = %d, want 200", code)
	}
	if gotHost != "home.example.test" {
		t.Errorf("backend saw Host %q, want the client's own", gotHost)
	}
	if len(gotXFF) != 0 {
		t.Errorf("backend saw X-Forwarded-For %v, want none", gotXFF)
	}
}

// A client's own claim to an address never reaches an app, in any header that makes one: an app
// that trusts this proxy believes X-Real-IP, True-Client-IP and X-Client-IP over the address it sees.
func TestProxyDropsAClientsOwnAddressHeaders(t *testing.T) {
	var seen http.Header
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { seen = r.Header.Clone() }))
	defer backend.Close()
	srv := httptest.NewServer(bareRouter(fixed(routes.Table{Apps: []routes.App{
		fronted("fixture", "home.example.test", backend.URL),
	}})))
	defer srv.Close()
	req, _ := http.NewRequest("GET", srv.URL+"/", nil)
	req.Host = "home.example.test"
	for _, h := range []string{"X-Real-IP", "True-Client-IP", "X-Client-IP", "X-Forwarded-For"} {
		req.Header.Set(h, "203.0.113.9")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	for _, h := range []string{"X-Real-IP", "True-Client-IP", "X-Client-IP", "X-Forwarded-For"} {
		if v := seen.Values(h); len(v) != 0 {
			t.Errorf("the app was handed the client's %s %v", h, v)
		}
	}
}

// The dashboard is told the address the proxy saw, never one the client claims: a phone's app is
// signed in by it.
func TestProxyTellsTheDashboardTheClientsAddress(t *testing.T) {
	var seen []string
	dash := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { seen = r.Header.Values("X-Forwarded-For") }))
	defer dash.Close()
	u, _ := url.Parse(dash.URL)
	srv := httptest.NewServer(newRouter(fixed(routes.Table{}), u))
	defer srv.Close()
	req, _ := http.NewRequest("GET", srv.URL+"/", nil)
	req.Header.Set("X-Forwarded-For", "203.0.113.9")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if len(seen) != 1 || seen[0] != "127.0.0.1" {
		t.Errorf("the dashboard was told %v, want the address the request came from", seen)
	}
}

// genCert writes a self-signed cert/key (with the given serial, to tell reloads apart) to
// the paths, stamped with mtime mt so the reloader's mtime check is deterministic.
func genCert(t *testing.T, certPath, keyPath string, serial int64, mt time.Time) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(serial),
		Subject:      pkix.Name{CommonName: "briard-test"},
		DNSNames:     []string{"briard-test.local", "brave-elf.briard.casa", "*.brave-elf.briard.casa"},
		NotBefore:    mt.Add(-time.Hour),
		NotAfter:     mt.Add(24 * time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	if err := os.WriteFile(certPath, certPEM, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, keyPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	// Force a deterministic mtime so changed() is not at the mercy of fs timestamp resolution.
	if err := os.Chtimes(certPath, mt, mt); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(keyPath, mt, mt); err != nil {
		t.Fatal(err)
	}
}

// servedSerial dials TLS to addr and returns the serial of the leaf cert the server served.
func servedSerial(t *testing.T, addr string) int64 {
	t.Helper()
	conn, err := tls.Dial("tcp", addr, &tls.Config{InsecureSkipVerify: true})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	return conn.ConnectionState().PeerCertificates[0].SerialNumber.Int64()
}

// The proxy terminates TLS, forwards to the backend, and hot-reloads the cert when it changes on
// disk (no restart), which makes renewal gap-free. A failed reload keeps the last good cert.
func TestCertHotReloadAndProxy(t *testing.T) {
	dir := t.TempDir()
	certPath, keyPath := dir+"/fullchain.pem", dir+"/key.pem"
	t0 := time.Now()
	genCert(t, certPath, keyPath, 1, t0)

	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, "payload-ok")
	}))
	defer backend.Close()

	r := &certReloader{certPath: certPath, keyPath: keyPath}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: bareRouter(fixed(routes.Table{Apps: []routes.App{fronted("fixture", "briard-brave-elf-fixture.local", backend.URL)}})), TLSConfig: &tls.Config{GetCertificate: r.getCertificate}}
	go srv.ServeTLS(ln, "", "")
	defer srv.Close()
	addr := ln.Addr().String()

	// Handshake 1: serves cert serial 1, and proxies to the backend over TLS.
	if got := servedSerial(t, addr); got != 1 {
		t.Fatalf("initial served serial = %d, want 1", got)
	}
	// Through the reverse proxy over TLS, under the app's own name: the route and the cert are
	// independent, and a request has to pass both to reach the app.
	req, _ := http.NewRequest("GET", "https://"+addr+"/", nil)
	req.Host = "briard-brave-elf-fixture.local"
	resp, err := (&http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(body) != "payload-ok" {
		t.Errorf("proxied body = %q, want payload-ok", body)
	}

	// Renewal: drop a new cert (serial 2) with a later mtime -> next handshake serves it.
	genCert(t, certPath, keyPath, 2, t0.Add(2*time.Second))
	if got := servedSerial(t, addr); got != 2 {
		t.Fatalf("after renewal served serial = %d, want the hot-reloaded 2", got)
	}

	// A half-written (garbage) cert must not drop TLS: keep serving the last good one.
	if err := os.WriteFile(certPath, []byte("not a pem"), 0o644); err != nil {
		t.Fatal(err)
	}
	os.Chtimes(certPath, t0.Add(4*time.Second), t0.Add(4*time.Second))
	if got := servedSerial(t, addr); got != 2 {
		t.Errorf("on a bad cert write, served serial = %d, want the last good 2", got)
	}
}

// An app that accepts this proxy's word on the client is told both halves of it: the address, and
// the scheme the client came on. An app that builds its own addresses needs the scheme: behind
// TLS ended here it would otherwise call itself http, and refuse a sign-in that comes back to
// the https name the browser is on. An app that has not said it accepts the address is told
// neither, and a client's own claim of a scheme reaches no app.
func TestProxyTellsATrustingAppTheScheme(t *testing.T) {
	var seen http.Header
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { seen = r.Header.Clone() }))
	defer backend.Close()
	p := bareRouter(fixed(routes.Table{Apps: []routes.App{
		fronted("fixture", "home.example.test", backend.URL),
	}}))
	srv := httptest.NewServer(p)
	defer srv.Close()
	ask := func() {
		req, _ := http.NewRequest("GET", srv.URL+"/", nil)
		req.Host = "home.example.test"
		req.Header.Set("X-Forwarded-Proto", "https")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
	}
	ask()
	if v := seen.Values("X-Forwarded-Proto"); len(v) != 0 {
		t.Errorf("an app that has not said it accepts the proxy's word was told the scheme %v", v)
	}
	p.trust.set("fixture", true)
	ask()
	if v := seen.Values("X-Forwarded-Proto"); len(v) != 1 || v[0] != "http" || len(seen.Values("X-Forwarded-For")) != 1 {
		t.Errorf("a trusting app was told the scheme %v and the address %v; want http, as this request came, and one address", v, seen.Values("X-Forwarded-For"))
	}
}

// A name the certificate covers is answered over HTTPS alone: by plain HTTP a request for it is
// sent to the same address over HTTPS, with its path and query, whatever its method, and reaches
// neither the dashboard nor an app. Every other name is answered where it was asked, and so is
// the covered name over TLS, which would otherwise be sent to itself for ever.
func TestPlainHTTPForANameTheCertificateCoversGoesToHTTPS(t *testing.T) {
	dash := newDashboard(t)
	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, "app") }))
	defer app.Close()
	const casaName, appName = "brave-elf.briard.casa", "files.brave-elf.briard.casa"
	s := fronted("files", "briard-files.local", app.URL)
	s.Hosts = append(s.Hosts, appName)
	h := newRouter(fixed(routes.Table{Apps: []routes.App{s}}), dash.url())
	h.secure = func(host string) bool { return host == casaName || host == appName }
	plain := httptest.NewServer(h)
	defer plain.Close()
	secure := httptest.NewTLSServer(h)
	defer secure.Close()

	ask := func(c *http.Client, method, base, host, path string) (int, string, string) {
		t.Helper()
		req, err := http.NewRequest(method, base+path, strings.NewReader("a=b"))
		if err != nil {
			t.Fatal(err)
		}
		req.Host = host
		resp, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, resp.Header.Get("Location"), string(body)
	}
	stay := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	for _, c := range []struct{ method, host, path, want string }{
		{"GET", casaName, "/", "https://" + casaName + "/"},
		{"GET", casaName, "/apps/files?x=1&y=2", "https://" + casaName + "/apps/files?x=1&y=2"},
		{"GET", "Brave-Elf.Briard.Casa:80", "/", "https://" + casaName + "/"},
		{"GET", appName, "/files/a%20b", "https://" + appName + "/files/a%20b"},
		{"POST", appName, "/api/login", "https://" + appName + "/api/login"},
	} {
		if code, loc, _ := ask(stay, c.method, plain.URL, c.host, c.path); code != http.StatusTemporaryRedirect || loc != c.want {
			t.Errorf("%s http://%s%s = %d to %q, want 307 to %q", c.method, c.host, c.path, code, loc, c.want)
		}
	}
	if dash.hits != 0 {
		t.Errorf("the dashboard was asked %d times by plain HTTP under a name HTTPS answers for", dash.hits)
	}
	// A name the certificate does not cover, by plain HTTP: answered there.
	if code, loc, body := ask(stay, "GET", plain.URL, "briard.local", "/"); code != http.StatusOK || loc != "" || body != "dashboard" {
		t.Errorf("http://briard.local/ = %d %q to %q, want the dashboard", code, body, loc)
	}
	if code, _, body := ask(stay, "GET", plain.URL, "briard-files.local", "/"); code != http.StatusOK || body != "app" {
		t.Errorf("http://briard-files.local/ = %d %q, want the app", code, body)
	}
	// The covered names over TLS: answered there.
	over := secure.Client()
	over.CheckRedirect = stay.CheckRedirect
	if code, loc, body := ask(over, "GET", secure.URL, casaName, "/"); code != http.StatusOK || body != "dashboard" || dash.proto != "https" {
		t.Errorf("https://%s/ = %d %q to %q (proto %q), want the dashboard, told https", casaName, code, body, loc, dash.proto)
	}
	if code, _, body := ask(over, "POST", secure.URL, appName, "/api/login"); code != http.StatusOK || body != "app" {
		t.Errorf("POST https://%s/api/login = %d %q, want the app", appName, code, body)
	}
	// A proxy with no certificate to ask sends nobody anywhere.
	bare := httptest.NewServer(newRouter(fixed(routes.Table{}), dash.url()))
	defer bare.Close()
	if code, loc, body := ask(stay, "GET", bare.URL, casaName, "/"); code != http.StatusOK || loc != "" || body != "dashboard" {
		t.Errorf("with no certificate, http://%s/ = %d %q to %q, want the dashboard", casaName, code, body, loc)
	}
}

// HTTPS answers for a name when the certificate on disk names it and is in its dates: the
// household's name and one label under it (the wildcard), never a name deeper, another
// household's, or a .local one; and no name at all with no certificate, or one that ran out.
func TestTheCertificateCoversItsOwnNamesInItsDates(t *testing.T) {
	dir := t.TempDir()
	r := &certReloader{certPath: dir + "/fullchain.pem", keyPath: dir + "/key.pem"}
	if r.covers("brave-elf.briard.casa") {
		t.Fatal("with no certificate on disk, a name is covered")
	}
	genCert(t, r.certPath, r.keyPath, 1, time.Now())
	for host, want := range map[string]bool{
		"brave-elf.briard.casa":         true,
		"files.brave-elf.briard.casa":   true,
		"a.files.brave-elf.briard.casa": false,
		"other.briard.casa":             false,
		"files.other.briard.casa":       false,
		"briard.local":                  false,
		"briard-files.local":            false,
		"192.168.1.10":                  false,
		"":                              false,
	} {
		if got := r.covers(host); got != want {
			t.Errorf("covers(%q) = %v, want %v", host, got, want)
		}
	}
	// The same names on a certificate that ran out a day ago.
	genCert(t, r.certPath, r.keyPath, 2, time.Now().Add(-48*time.Hour))
	if r.covers("brave-elf.briard.casa") || r.covers("files.brave-elf.briard.casa") {
		t.Error("a certificate that ran out still covers its names")
	}
}
