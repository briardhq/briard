// Command reverse-proxy is the reverse proxy at Briard's VIP: plain HTTP on :80, TLS on :443,
// each request forwarded to the app its hostname names.
//
// A promoter-chain member (runs on the primary alongside the VIP), it reads its cert/key from the
// DRBD volume, so they replicate and survive failover with the data, and hot-reloads them: a
// renewed cert is served from the next handshake, with no restart and no handshake gap. A failed
// reload (a half-written cert) keeps the last good one, so renewal is crash-safe without atomic
// writes.
//
// It routes from a table it does not build: `-routes` names the file the guest's converge writes
// at every promotion, install and reboot (shared/routes), reloaded by mtime with the cert's
// discipline, and the tables written beside it (Docker's containers' names) are added to it. An
// unparseable table keeps the last good one, since dropping every route over one
// half-done write would take a household's apps down for a file it is about to be able to read.
// It does not build the table from the volume's manifests because an app's address is a
// rendering fact: the manifest names a port, and what host answers on it is whatever the renderer
// wired the pod for. So it knows names and forwards; it never knows podman.
//
// It has no page of its own: a name it does not route (the bare IP, the flock's own
// `briard-<flock>.local`, a typo) is forwarded to the household dashboard (`-fallback`), a
// separate guest unit, so nothing of ours lives inside the reverse proxy and it stays
// replaceable. /healthz under such a name is always its own (router.ServeHTTP): a node with
// nothing routed is ready, not sick, which keeps the host agent's probe honest, and with N apps
// there is no single answer to forward. A down app must alert without making the node look broken
// enough to fail over (converge-at-promotion: an app error reports, it never demotes); per-app
// health is asked per app, through this same table.
package main

import (
	"context"
	"crypto/tls"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/signal"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"briard.io/shared/routes"
	"briard.io/shared/sdnotify"
)

func main() {
	// First, before anything can block: SIGHUP's default action is to terminate, and the guest
	// agent sends one at every app start (forwardTrust), including starts that race this proxy's.
	hup := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)
	httpAddr := flag.String("http", ":80", "plain-HTTP listen address (on the VIP)")
	listen := flag.String("listen", ":443", "TLS listen address (on the VIP)")
	routesPath := flag.String("routes", routes.Path, "the routing table written by the guest's converge")
	certPath := flag.String("cert", "/var/lib/briard/tls/fullchain.pem", "certificate chain PEM (on the DRBD volume)")
	keyPath := flag.String("key", "/var/lib/briard/tls/key.pem", "private key PEM (on the DRBD volume)")
	fallbackFlag := flag.String("fallback", "", "where a name this node does not route is forwarded: the household dashboard (empty answers 503)")
	testLaunch := flag.Bool("test-launch", false, "the push protocol's cheap self-test: exec, parse, bind-and-release a loopback port, exit 0")
	flag.Parse()
	if *testLaunch {
		// A staged copy proving itself before it is trialled: it execs here, its flags
		// parsed, and the network stack it links can bind -- on an ephemeral loopback port,
		// never the real ones (in use on a primary). The cert and the table are allowed to be
		// absent, as they are on a secondary; the real start tolerates both.
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			log.Fatalf("reverse-proxy: test launch: %v", err)
		}
		ln.Close()
		fmt.Println("reverse-proxy: test launch ok")
		return
	}
	var fallback *url.URL
	if *fallbackFlag != "" {
		u, err := url.Parse(*fallbackFlag)
		if err != nil {
			log.Fatalf("reverse-proxy: -fallback %q: %v", *fallbackFlag, err)
		}
		fallback = u
	}

	r := &certReloader{certPath: *certPath, keyPath: *keyPath}
	if _, err := r.load(); err != nil {
		// Not fatal: a node may never have a cert (no domain yet), and the renewal loop may
		// issue one after we start. We come up listening; getCertificate serves TLS once the
		// cert appears (handshakes error until then — plain HTTP on -http is unaffected).
		log.Printf("reverse-proxy: no cert yet (%v); listening, will serve once it appears", err)
	}
	tbl := &routeReloader{path: *routesPath}
	// Not fatal either: this unit starts after briard-apps on the promoter chain, so a missing
	// table means a node that converged to nothing, and refusing to start would replace "no app
	// routed" with "no reverse proxy at all" -- the same node with nothing to tell the household.
	if _, err := tbl.load(); err != nil {
		log.Printf("reverse-proxy: no routing table yet (%v); forwarding to the dashboard until one appears", err)
	}

	h := newRouter(tbl.current, fallback)
	h.gate.certified = r.held
	h.secure = r.covers
	// Whether each app accepts X-Forwarded-For from this proxy: asked now, and again at every
	// app start, which is when an app re-reads its proxy trust.
	h.trust.recheck(tbl.current())
	go func() {
		for range hup {
			h.trust.recheck(tbl.current())
		}
	}()
	// Sane timeout so a stuck client can't pin a connection forever.
	plain := &http.Server{Addr: *httpAddr, Handler: h, ReadHeaderTimeout: 10 * time.Second}
	tlsSrv := &http.Server{
		Addr:              *listen,
		Handler:           h,
		TLSConfig:         &tls.Config{GetCertificate: r.getCertificate},
		ReadHeaderTimeout: 10 * time.Second,
	}
	log.Printf("reverse-proxy: serving %s (plain) + %s (TLS, cert %s); routes from %s: %s",
		*httpAddr, *listen, *certPath, *routesPath, tbl.current().describe())
	// Either listener dying is fatal: the unit is Restart=on-failure, so systemd restarts it on
	// the primary rather than leaving it half open. Bind before saying READY, because READY is an
	// input to the trial: the trial agent try-restarts this proxy and blocks on the result, so READY
	// must mean "listening", not "started", or a pushed binary that cannot bind would pass the
	// verdict and be committed. (The commit is the agent's, never this unit's: no ExecStartPost.)
	plainLn, err := net.Listen("tcp", *httpAddr)
	if err != nil {
		log.Fatalf("reverse-proxy: listen %s: %v", *httpAddr, err)
	}
	tlsLn, err := net.Listen("tcp", *listen)
	if err != nil {
		log.Fatalf("reverse-proxy: listen %s: %v", *listen, err)
	}
	// The household name, bound before READY like the listeners: a reverse proxy that cannot answer
	// `.local` is a node a household without a `*.casa` name cannot reach at all, so the failure
	// belongs in the promoter chain, not a log line nobody reads (serveMDNS). Having nothing to
	// publish is not that failure: a node whose flock has no minted name binds nothing, says
	// nothing, and serves HTTP.
	ifaces, err := mdnsIfaces()
	if err != nil {
		log.Fatalf("reverse-proxy: %v", err)
	}
	// No cleanup path: the process exiting closes the sockets, so the unit's lifetime is the
	// lifetime of the records on the wire.
	resp := newMDNSResponder(ifaces)
	if err := serveMDNS(context.Background(), resp, tbl); err != nil {
		log.Fatalf("reverse-proxy: %v", err)
	}
	log.Printf("reverse-proxy: mdns answering for %s", resp.world().describe())

	_ = sdnotify.Ready()
	go func() {
		// Cert/key come from TLSConfig.GetCertificate, so ServeTLS takes empty paths.
		log.Fatalf("reverse-proxy: %v", tlsSrv.ServeTLS(tlsLn, "", ""))
	}()
	log.Fatalf("reverse-proxy: %v", plain.Serve(plainLn))
}

// router routes the VIP: /healthz is always Briard's own answer, a request whose Host names a
// routed app goes to that app, and everything else is forwarded to the dashboard.
//
// Owning /healthz (not passing it through) gives the host agent's probe a target stable across
// zero, one and N apps, which is the whole point of it not being an app's answer: a node with
// nothing installed is not reported unhealthy, and no reflex has to tell that from a broken app.
type router struct {
	routes   func() *routing
	proxy    http.Handler
	fallback *url.URL // the dashboard; nil answers 503 for a name nobody routes
	trust    forwardTrust
	gate     *gate // signs the user into a gated app (gate.go)
	// secure says whether HTTPS answers for a name, which is then the one way it is reached
	// (ServeHTTP); nil is a proxy with no certificate to ask.
	secure func(host string) bool
}

// backendKey carries the resolved route from ServeHTTP into the proxy's Rewrite hook. One
// ReverseProxy serves every route (so they share http.DefaultTransport's connection pooling and
// the header doctrine below is written once); the per-request route rides the context.
type backendKey struct{}

func newRouter(current func() *routing, fallback *url.URL) *router {
	p := &router{routes: current, fallback: fallback, gate: newGate(fallback)}
	p.proxy = &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			rt := r.In.Context().Value(backendKey{}).(route)
			r.SetURL(rt.to)
			// Keep the client's Host: an app builds absolute URLs from it, and it selected this
			// backend, so rewriting it to 127.0.0.1 would hand the app a name nobody typed.
			r.Out.Host = r.In.Host
			// X-Forwarded-For only to an app that has said it accepts it (forwardTrust). We do
			// not own the app's configuration, and an app not expecting a proxy must keep
			// working behind one: Home Assistant answers 400 to the header from a proxy it has
			// not been told to trust. Rewrite (not Director) strips every inbound X-Forwarded-*
			// first, so the value is always the peer this proxy saw: the reverse proxy is the
			// edge, and a client's own claim is never passed on. Nor in the other headers that make
			// the same claim, which Rewrite leaves: an app that trusts this proxy believes them
			// over X-Forwarded-For (Navidrome and Audiobookshelf key their sign-in limits on them), so
			// a client could otherwise pick the address it is limited as.
			r.Out.Header.Del("X-Real-IP")
			r.Out.Header.Del("True-Client-IP")
			r.Out.Header.Del("X-Client-IP")
			if rt.name != "" && p.trust.allows(rt.name) {
				if ip, _, err := net.SplitHostPort(r.In.RemoteAddr); err == nil {
					r.Out.Header.Set("X-Forwarded-For", ip)
				}
				// And the scheme the client came on, to the same app: one that builds its own
				// addresses would otherwise call itself http behind the TLS ended here.
				r.Out.Header.Set("X-Forwarded-Proto", schemeOf(r.In))
			}
			//
			// The dashboard is ours: built for this proxy, and it needs the scheme the browser
			// used -- a Secure cookie set over plain http would never come back, and the Home
			// Assistant origin it hands the browser must match. So X-Forwarded-Proto goes to the
			// dashboard always, on the forward the table did not choose. The client's address goes
			// with it: a phone's app is signed in from the address its code was opened from.
			if p.fallback != nil && r.Out.URL.Host == p.fallback.Host {
				r.Out.Header.Set("X-Forwarded-Proto", schemeOf(r.In))
				if ip, _, err := net.SplitHostPort(r.In.RemoteAddr); err == nil {
					r.Out.Header.Set("X-Forwarded-For", ip)
				}
			}
		},
	}
	return p
}

func (p *router) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	// A name the certificate covers is reached over HTTPS alone: a request for it over plain
	// HTTP is sent there before anything reads it, the dashboard's pages and every app's alike.
	// The dashboard's session and an app's are cookies a browser keeps to HTTPS once it got them
	// there, so the same name over plain HTTP is a browser nobody knows. Sent for now, never for
	// good (307, which also keeps the method and the body): a household can give its name up,
	// and a browser that remembered the move could never reach it by plain HTTP again.
	if req.TLS == nil && p.secure != nil {
		if host := routes.Normalise(req.Host); p.secure(host) {
			http.Redirect(w, req, "https://"+host+req.URL.RequestURI(), http.StatusTemporaryRedirect)
			return
		}
	}
	t := p.routes()
	// The name is asked first, and /healthz is no exception: under a name we route, every path
	// belongs to that app, since answering /healthz ourselves would tell a client "the node is
	// fine" to a question asked about an app. The node's own /healthz is reached the way the node
	// is: by address, or by any name that is not an app's.
	r, ok := t.lookup(req.Host)
	if !ok {
		if req.URL.Path == "/healthz" {
			p.health(w, t)
			return
		}
		// Nobody's name — the bare IP, the node's own name, a stale name, a typo. The dashboard,
		// which is where the household finds out what this node runs and gets into it.
		if p.fallback == nil {
			http.Error(w, "nothing answers at this name on this machine\n", http.StatusServiceUnavailable)
			return
		}
		// The dashboard's answers to the gate are the reverse proxy's to ask, over loopback, and
		// never a browser's: they trade a code for a session and say whether a session stands.
		if strings.HasPrefix(req.URL.Path, "/gate/") {
			http.NotFound(w, req)
			return
		}
		p.proxy.ServeHTTP(w, req.WithContext(context.WithValue(req.Context(), backendKey{}, route{to: p.fallback})))
		return
	}
	if r.to == nil {
		// Ours, and nothing here answers HTTP. mosquitto is the live case: what a household
		// reaches on the broker is MQTT, which no reverse proxy can serve, and its manifest port
		// is a management API the reverse proxy is deliberately given no way to reach. Saying so
		// beats a 404 that reads as "you typed the name wrong".
		http.Error(w, fmt.Sprintf("%s does not answer HTTP; reach it on its own port\n", r.name), http.StatusNotImplemented)
		return
	}
	if r.app.Gated() {
		if r.app.IsOpen(req.URL.Path) {
			// The app's own credential is the way in here; the dashboard's session and every
			// sign-in header a client brings are taken off, so none of them reaches the app.
			unsigned(req, r)
		} else if routes.CrossOrigin(req) {
			// Another origin's page, riding the session the browser holds for this name: the
			// app is never asked (routes.CrossOrigin says what passes).
			log.Printf("reverse-proxy: %s: refused a %s %s from another origin", r.name, req.Method, req.URL.Path)
			http.Error(w, "refused: a request from another site\n", http.StatusForbidden)
			return
		} else if !p.gate.admit(w, req, r) {
			return
		}
	}
	p.proxy.ServeHTTP(w, req.WithContext(context.WithValue(req.Context(), backendKey{}, r)))
}

// health answers the node's readiness, and only ever its own: what it can see (how many apps
// are routed), never whether they are well. Different consequences: this answer is read by the
// OS health gate and the rollback reflex, where a wrong one costs a failover, while "is
// home-assistant serving" is read by a household and an alert, and asked per app, against this
// same table, by the guest's own probe.
//
// A node with nothing routed is ready: that is a fresh install's shipped state (running,
// replicating, able to fail over), and calling it unhealthy would make it a zombie.
//
// Naming what it routes is not a leak: the node publishes those same names on the LAN over mDNS,
// so anyone who can reach this port can already enumerate them. It answers in one curl the one
// question a human asks here: "does this node know about my app?"
func (p *router) health(w http.ResponseWriter, t *routing) {
	fmt.Fprintf(w, "ok: reverse proxy up, %s\n", t.describe())
}

// routing is one loaded routing table, prepared for lookup: each name resolved to its destination
// once per reload rather than per request, so a request costs a map read and nothing else.
type routing struct {
	table  routes.Table
	byHost map[string]route
}

// route is one resolved destination. A nil `to` is an app that is named but has no route on
// this listener — see router.ServeHTTP.
type route struct {
	name string
	to   *url.URL
	app  routes.App // its entry in the table: how it is gated, and where it is open
}

func newRouting(t routes.Table) *routing {
	r := &routing{table: t, byHost: make(map[string]route, len(t.Apps))}
	for _, s := range t.Apps {
		e := route{name: s.Name, app: s}
		// An app with no route on this listener keeps its name and gets no destination here.
		// The reverse proxy is never handed an address it must be trusted not to use: with nothing
		// to forward to, there is nothing to get wrong. mosquitto is the live case — its address is
		// the broker's management API, probed by the guest and relayed to nobody.
		if rt, ok := s.Route(routes.ListenName); ok {
			u, err := s.Resolve(rt.To)
			if err != nil {
				// One unusable route must not cost the other apps theirs. The name still
				// resolves and says the app is not served over HTTP, which is true.
				log.Printf("reverse-proxy: %s has an unusable route %q (%v); routing its name to nothing", s.Name, rt.To, err)
			} else {
				e.to = u
			}
		}
		for _, h := range s.Hosts {
			r.byHost[routes.Normalise(h)] = e
		}
	}
	return r
}

func (r *routing) lookup(host string) (route, bool) {
	e, ok := r.byHost[routes.Normalise(host)]
	return e, ok
}

// describe is the one-line summary the log line and /healthz both use.
func (r *routing) describe() string {
	if len(r.table.Apps) == 0 {
		return "no apps routed"
	}
	names := make([]string, 0, len(r.table.Apps))
	for _, s := range r.table.Apps {
		names = append(names, s.Name)
	}
	sort.Strings(names)
	return fmt.Sprintf("%d app(s) routed: %s", len(names), strings.Join(names, " "))
}

// routeReloader serves the current routing table, reloading it from disk when the file changes
// (mtime) and keeping the last good one when a reload fails. Deliberately certReloader's shape,
// for the same two reasons: converge rewrites this file while we serve, so picking it up must
// need no restart; and a read that catches a half-done write must cost nothing, because the
// alternative is dropping every route a household has.
//
// The tables beside it (routes.Others) are added to it at every reload, and any of them changing
// is a change. One that does not parse is left out and the rest are served: its writer replaces
// it whole, and converge's table is the one whose loss would cost the household its apps.
type routeReloader struct {
	path string

	mu     sync.RWMutex
	cached *routing
	stamp  string
}

// current returns the table to route this request against, reloading first if the file changed.
func (r *routeReloader) current() *routing {
	if !r.changed() {
		r.mu.RLock()
		c := r.cached
		r.mu.RUnlock()
		if c != nil {
			return c
		}
	}
	c, err := r.load()
	if err != nil {
		r.mu.RLock()
		prev := r.cached
		r.mu.RUnlock()
		if prev != nil {
			log.Printf("reverse-proxy: routes reload failed, keeping the current table: %v", err)
			return prev
		}
		// Nothing has ever loaded: an empty table, which forwards every name to the dashboard.
		// The node is not broken, it simply has nothing to say yet.
		return newRouting(routes.Table{})
	}
	return c
}

func (r *routeReloader) changed() bool {
	s, ok := stampOf(r.path)
	if !ok {
		return true
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.cached == nil || s != r.stamp
}

// stampOf is the tables' names and modification times, false while converge's is absent: what
// changes when any of them is written, added or removed.
func stampOf(path string) (string, bool) {
	var b strings.Builder
	for i, p := range append([]string{path}, routes.Others(path)...) {
		fi, err := os.Stat(p)
		if err != nil {
			if i == 0 {
				return "", false
			}
			continue // removed between the listing and here; the next request sees it gone
		}
		fmt.Fprintf(&b, "%s %d %d\n", p, fi.ModTime().UnixNano(), fi.Size())
	}
	return b.String(), true
}

func (r *routeReloader) load() (*routing, error) {
	stamp, _ := stampOf(r.path)
	raw, err := os.ReadFile(r.path)
	if err != nil {
		return nil, err
	}
	t, err := routes.Parse(raw)
	if err != nil {
		return nil, err
	}
	for _, p := range routes.Others(r.path) {
		raw, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		other, err := routes.Parse(raw)
		if err != nil {
			log.Printf("reverse-proxy: %s left out: %v", p, err)
			continue
		}
		var left []string
		t, left = t.Add(other)
		for _, l := range left {
			log.Printf("reverse-proxy: %s left out %s", p, l)
		}
	}
	cur := newRouting(t)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.cached = cur
	r.stamp = stamp
	return cur, nil
}

// certReloader serves the current cert, reloading from disk when the files change (mtime),
// and keeps the last good cert if a reload fails — so a renewal is picked up live without a
// restart, and a half-written cert never drops TLS.
type certReloader struct {
	certPath, keyPath string

	mu       sync.RWMutex
	cached   *tls.Certificate
	certTime time.Time // cert file mtime when cached
	keyTime  time.Time // key file mtime when cached
}

// getCertificate is the tls.Config.GetCertificate hook (called per handshake): it reloads
// from disk when the cert/key mtimes changed, otherwise serves the cached cert.
func (r *certReloader) getCertificate(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	if !r.changed() {
		r.mu.RLock()
		c := r.cached
		r.mu.RUnlock()
		if c != nil {
			return c, nil
		}
	}
	c, err := r.load()
	if err != nil {
		// A failed reload (e.g. a half-written cert mid-renewal) must not drop TLS: keep
		// serving the last good cert if we have one.
		r.mu.RLock()
		prev := r.cached
		r.mu.RUnlock()
		if prev != nil {
			log.Printf("reverse-proxy: cert reload failed, keeping the current cert: %v", err)
			return prev, nil
		}
		return nil, err
	}
	return c, nil
}

// held reports whether a cert can be served now, loading one that appeared since the last
// handshake: a first certificate is issued while the proxy runs.
func (r *certReloader) held() bool {
	_, err := r.getCertificate(nil)
	return err == nil
}

// covers reports whether the cert served now answers for host today: it names it and is in its
// dates. The question a plain-HTTP request is sent to HTTPS on, so a cert for another name, or
// one that ran out, sends nobody to a page their browser would refuse.
func (r *certReloader) covers(host string) bool {
	c, err := r.getCertificate(nil)
	if err != nil || c.Leaf == nil {
		return false
	}
	now := time.Now()
	return !now.Before(c.Leaf.NotBefore) && !now.After(c.Leaf.NotAfter) && c.Leaf.VerifyHostname(host) == nil
}

// changed reports whether the cert or key file mtime differs from the cached load (or
// nothing is cached / the files can't be stat'd -> attempt a reload).
func (r *certReloader) changed() bool {
	ci, cerr := os.Stat(r.certPath)
	ki, kerr := os.Stat(r.keyPath)
	if cerr != nil || kerr != nil {
		return true
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.cached == nil || !ci.ModTime().Equal(r.certTime) || !ki.ModTime().Equal(r.keyTime)
}

// load reads the cert/key from disk and caches them with their mtimes.
func (r *certReloader) load() (*tls.Certificate, error) {
	cert, err := tls.LoadX509KeyPair(r.certPath, r.keyPath)
	if err != nil {
		return nil, err
	}
	ci, _ := os.Stat(r.certPath)
	ki, _ := os.Stat(r.keyPath)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.cached = &cert
	if ci != nil {
		r.certTime = ci.ModTime()
	}
	if ki != nil {
		r.keyTime = ki.ModTime()
	}
	return &cert, nil
}

// schemeOf is the scheme a client's request came on, as this proxy saw it.
func schemeOf(r *http.Request) string {
	if r.TLS != nil {
		return "https"
	}
	return "http"
}
