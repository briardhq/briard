// Package routes is the reverse proxy's routing table: the file the guest's converge writes and the
// reverse proxy reads, mapping a hostname a household types to the app that answers it.
//
// It is a derived projection, not the catalog: the signed manifest is stored verbatim on the
// replicated volume because the app identity is the sha256 of those exact bytes, so enriching it
// would remint the identity on every node and the catalog document physically cannot be what we
// add fields to. This separate document derives from three places, no one of which could supply
// it alone:
//
//   - the manifest: the app's name, its port and its health path.
//   - the renderer: Address, a rendering fact rather than a manifest fact (the manifest names a
//     port; what host answers on it is decided by how the pod was wired).
//   - node identity: Hosts, composed from the flock's minted name, which cannot exist in a
//     published catalog because it is per-household and chosen at install.
//
// So it lives in /run: node-local, tmpfs, re-derived by every converge rather than replicated,
// exactly like the quadlet units it is written beside.
//
// A hostname appears here and nowhere else: these entries are what the reverse proxy's mDNS
// responder answers for on the LAN and what its router matches on, so a `.local` name published
// but not routed, or routed but not published, is not expressible. That is why the names are
// composed once, here (HostNames), rather than independently by the router and the responder.
package routes

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"briard.io/shared/casa"
)

// Path is where converge writes the table and the reverse proxy (router and mDNS responder) and
// the dashboard read it. One file, because a second, pre-flattened projection is a second thing
// that can be stale.
const Path = "/run/briard/routes.json"

// Others are the tables something other than converge writes beside a table at path, in its
// shape: `routes.<name>.json` beside `routes.json`, sorted. The reverse proxy adds them to
// converge's (Add), and nothing else reads them. Docker's engine puts there the names its
// containers' labels ask for, which change with every container started, where converge's table
// changes only when an app is installed or the node promoted.
func Others(path string) []string {
	all, _ := filepath.Glob(OtherPath(path, "*")) // the pattern is well-formed; Glob sorts
	return all
}

// OtherPath is the table called name beside the one at path.
func OtherPath(path, name string) string {
	return strings.TrimSuffix(path, ".json") + "." + name + ".json"
}

// Add puts other's apps after t's, each unless its name or one of its hosts is already taken:
// what is in t first wins, so an app keeps its name over a table written after it. It returns
// what it left out and why, for the caller to log.
func (t Table) Add(other Table) (Table, []string) {
	names := map[string]bool{}
	hosts := map[string]string{}
	for _, s := range t.Apps {
		names[s.Name] = true
		for _, h := range s.Hosts {
			hosts[Normalise(h)] = s.Name
		}
	}
	out := Table{Apps: slices.Clone(t.Apps)}
	var left []string
	for _, s := range other.Apps {
		if names[s.Name] {
			left = append(left, fmt.Sprintf("%s: the name is taken", s.Name))
			continue
		}
		taken := ""
		for _, h := range s.Hosts {
			if owner, ok := hosts[Normalise(h)]; ok {
				taken = fmt.Sprintf("%s: %s is %s's", s.Name, h, owner)
				break
			}
		}
		if taken != "" {
			left = append(left, taken)
			continue
		}
		names[s.Name] = true
		for _, h := range s.Hosts {
			hosts[Normalise(h)] = s.Name
		}
		out.Apps = append(out.Apps, s)
	}
	return out, left
}

// Table is the reverse proxy's whole routing, as one file. Ordered by app name, because converge
// renders in that order and a table two nodes disagree about the order of is a diff nobody wants
// to read.
type Table struct {
	Apps []App `json:"apps"`
}

// App is one runtime-installed app as the node needs to see it.
type App struct {
	// Name is the catalog slug, the same one the manifest and the units carry.
	Name string `json:"name"`
	// Hosts are the names this app answers to, in the order HostNames composes them: the
	// flock-scoped mDNS label HostName composes first (it is the SRV target announcements point
	// at), then the bare alias BareHostName composes, and the per-home `<app>.<flock>.briard.casa`
	// name CasaHostName composes, which resolves only once the household has claimed its name and
	// is harmless in the table until then. Materialised rather than derived, though every form is
	// computable from (flock, slug): stored, the mDNS responder composes nothing (it answers
	// whatever this list says) and every rule for building a name stays in this package
	// (HostNames).
	//
	// Empty is a real state: a node whose flock has no minted name publishes nothing rather than
	// a guess (net.mdnsname), so it routes nothing either. The app is still installed and still
	// reachable on any port it publishes; it simply has no name yet.
	Hosts []string `json:"hosts,omitempty"`
	// Address is the host this app answers on: the guest's own loopback under host networking, the
	// pod's address under a private pod network. A bare host with no port: an app is one pod and a
	// pod is one network namespace, so one address serves every port it listens on, and Health and
	// Routes below carry only the port. It comes from the renderer, the only thing that knows how
	// the pod was wired, and never appears in the catalog: a published, signed, node-independent
	// document cannot carry a fact that differs per node and per render.
	Address string `json:"address,omitempty"`
	// Health is the endpoint that answers "is this app serving", as a host-less URL resolved
	// against Address (see Resolve). It is deliberately not a route: the guest probes the app
	// directly, never through the proxy, so an app the reverse proxy may not front is still probed
	// here every cycle (mosquitto's management API is exactly that, bound inside the pod and
	// relayed to nobody).
	Health string `json:"health,omitempty"`
	// Routes is what the reverse proxy does about this app; an empty list means nothing is done:
	// the app is named and probed, and no request is ever forwarded to it. Absence rather than a
	// flag, deliberately: a boolean saying "do not front this" leaves the reverse proxy holding an
	// address it is trusted not to use, one inverted condition away from relaying a pod-internal
	// endpoint to the LAN. With no route there is nothing to forward and nothing to get wrong, the
	// same reason shared/manifest grants capability by omission.
	Routes []Route `json:"routes,omitempty"`
	// Ports are what this app publishes to the household, reachable at the node's service address
	// on the same number. Not the reverse proxy's business (it forwards HTTP, and these exist for
	// the apps that do not speak it) but the node's, because the page and `briard app install`
	// have to be able to say where an app actually is. They are the manifest's declared exposure
	// (its `ports`), never inferred: under host networking every port a container listens on is
	// reachable at the service address, and the manifest's primary port alone would be a partial
	// list printed as the whole truth.
	Ports []int `json:"ports,omitempty"`
	// Announce are the mDNS service records this app wants on the household LAN: what a device
	// looking for a broker browses for, as opposed to Hosts, which are names something has to know
	// already in order to ask. Product knowledge, never the manifest's: which service type a thing
	// is found under is the kind of per-app fact a curated catalog exists to let us encode
	// (agent/apps), and a publisher declaring its own type would be claiming a well-known name on a
	// household's LAN. The catalog names a port; what protocol answers there is ours to say.
	//
	// Materialised, for the same reason Hosts is: every rule for composing a name lives in this
	// package (InstanceName) and the responder composes nothing. Each record points at the app's
	// own name, the first of Hosts, which is why Validate refuses an announcement on an app that
	// has none: an SRV record needs a target, and the only other candidate is the guest's own
	// hostname, which is node-scoped and would send every device on the LAN to a machine that just
	// stopped being the Primary.
	Announce []Announcement `json:"announce,omitempty"`
	// Gate, when set, is the file holding the secret the reverse proxy signs the household into
	// this app with, and its presence (or GateByAddress's) is what makes the app gated: the reverse proxy lets a browser
	// through only with the household dashboard's session, and tells the app who it is in a
	// short-lived token signed with this secret, which the app verifies on every request. Empty is
	// an app with a login of its own, forwarded as it is. A path, never the secret: this table is
	// world-readable on the node, and the secret is root's.
	Gate string `json:"gate,omitempty"`
	// GateHeader, when set beside Gate, is the other way the reverse proxy tells a gated app who it
	// is, for an app that reads its user from a reverse proxy's header rather than a token: the
	// username in X-Forwarded-User, and the secret itself in this header, which the app compares
	// with its own copy. Empty is the signed token.
	GateHeader string `json:"gateHeader,omitempty"`
	// GateByAddress, set instead of Gate, is the third way: for an app that reads its user from a
	// reverse proxy's header and checks no secret, only that the request comes from an address it
	// trusts, the reverse proxy's own on the pod network. The username goes in X-Forwarded-User
	// and nothing beside it. Whatever else connects from that address can sign in too, which is
	// accepted wherever an app is given this.
	GateByAddress bool `json:"gateByAddress,omitempty"`
	// Open are the paths of a gated app the reverse proxy forwards without the dashboard's
	// session, each a prefix ending in "/": an API a client app calls with the app's own
	// credential, which a redirect to the dashboard would only break. On them the reverse proxy
	// signs nobody in and takes off the dashboard's cookie and the sign-in headers, so a client
	// cannot bring its own.
	Open []string `json:"open,omitempty"`
}

// UserHeader is the header the reverse proxy names the user in, to an app that reads its user
// from a reverse proxy: one name, which the reverse proxy sends and every such app is told to
// read.
const UserHeader = "X-Forwarded-User"

// CrossOrigin says a request comes from a page on another origin and is refused, by Fetch
// Metadata's resource isolation: what the reverse proxy asks of every request to a gated app
// that is not on an open path, and the dashboard of every request it answers with the session.
// The session cookie is SameSite=Lax, which stops a page on another site but not one on the same
// site, and under a .casa name every app is the same site.
//
// Allowed: a request the browser says is same-origin or that no page made (a typed address, a
// bookmark), and a GET or HEAD navigation from anywhere, which is how a link or a redirect from
// the dashboard arrives, and an app shown in another app's frame. Refused: anything else another
// origin's page makes: a WebSocket, a POST, a script's fetch, an image or a script. A request
// with no Fetch Metadata (a client that is not a browser, or an old one) is refused only for a
// WebSocket or a method other than GET and HEAD whose Origin names another host than the one
// asked.
func CrossOrigin(req *http.Request) bool {
	safe := req.Method == http.MethodGet || req.Method == http.MethodHead
	upgrade := strings.EqualFold(req.Header.Get("Upgrade"), "websocket")
	switch req.Header.Get("Sec-Fetch-Site") {
	case "same-origin", "none":
		return false
	case "":
		origin := req.Header.Get("Origin")
		if (safe && !upgrade) || origin == "" {
			return false
		}
		u, err := url.Parse(origin)
		return err != nil || !strings.EqualFold(u.Host, req.Host)
	default:
		return !safe || upgrade || req.Header.Get("Sec-Fetch-Mode") != "navigate"
	}
}

// Gated reports whether the reverse proxy admits only the dashboard's session to this app.
func (a App) Gated() bool { return a.Gate != "" || a.GateByAddress }

// IsOpen reports whether a request path is under one of the app's open paths. Only a clean path
// is: "/rest/../app/" names the app's pages, whatever its first segment says.
func (a App) IsOpen(p string) bool {
	if c := path.Clean(p); c != p && c+"/" != p {
		return false
	}
	for _, o := range a.Open {
		if strings.HasPrefix(p, o) {
			return true
		}
	}
	return false
}

// Announcement is one mDNS service record: the label a browser shows, the type it browses for,
// and the port the SRV record carries. The target host is deliberately absent -- it is the
// app's own Hosts[0], so there is one name per app rather than two that can disagree.
type Announcement struct {
	// Name is the service-instance label, composed by InstanceName.
	Name string `json:"name"`
	// Type is the RFC 6763 service type: `_mqtt._tcp` and its kin.
	Type string `json:"type"`
	// Port is what the SRV record advertises -- the port a household connects to, which is not
	// always the manifest's, since that one names what the health floor probes.
	Port int `json:"port"`
}

// Route is one way in to an app: which listener the request arrives on, and where it goes.
type Route struct {
	// Listen is the listener this route is served on. ListenName is the reverse proxy's shared
	// :80/:443 listener, matched against the app's own Hosts; a dedicated listener is spelled
	// "tls:<port>" and is not implemented yet (Validate refuses it, loudly — a route the reverse
	// proxy silently ignored would be an app unreachable with nothing saying why).
	Listen string `json:"listen"`
	// To is where the reverse proxy forwards, as a host-less URL resolved against the app's
	// Address. The scheme says how to speak to it: "http" is a proxied request, upgrades included.
	// The missing host is a security property, not a spelling convenience: the only address the
	// reverse proxy can ever splice in is the app's own, so no table, however it was written, can
	// point the reverse proxy at another machine. Validate refuses a host here.
	To string `json:"to"`
}

// ListenName is the reverse proxy's shared listener: :80 and :443, matched on the request's Host
// header against the app's Hosts. The two ports are one listener here because the reverse proxy
// treats them identically; separating them is a new value, not a new shape.
const ListenName = "name"

// HostName is the single place an app's LAN name is composed: `briard-<flock>-<app>.local`.
//
// One label, measured rather than stylistic: `mdns4_minimal`, the resolver in Debian/Ubuntu's
// nsswitch, handles exactly one label before `.local`, so the flock-scoped
// `briard-picked-hornet-home-assistant.local` resolves on a stock client while the prettier
// `home-assistant.briard-picked-hornet.local` would publish fine and resolve nowhere (the same
// trap as for the flock name itself, one level down). Flock-scoped, because this is the app's
// identity on the LAN: the SRV target every announcement points at, and the name that stays
// unambiguous when two flocks share a house. The bare alias is BareHostName, and the split is the
// rule: the flock-scoped name is what the node relies on, the bare name is what it prints.
//
// Never bare `home-assistant.local` in either form: that is the name every Home Assistant tutorial
// uses and the one thing a household might already own. Measured: two avahi publishers of the
// same `-a` record both report Established, with no conflict, no rename and no log (the later
// silently shadows the earlier), and the household most likely to already own that name is the
// one migrating from an HAOS box. Claiming a name we can only lose silently is worse than a
// longer one nobody contests.
//
// An empty flock name yields no name at all, deliberately: `briard--home-assistant.local` is worse
// than silence, and FlockHostName follows the same rule.
func HostName(flock, app string) string {
	if flock == "" || app == "" {
		return ""
	}
	return "briard-" + flock + "-" + app + ".local"
}

// BareHostName is the app's convenience name: `briard-<app>.local`, the one a household types
// and every print site shows (the installer, `briard app install`, the dashboard's links). Every
// flock answers it beside its flock-scoped name, and nearly every home holds exactly one flock,
// so nearly every home gets the short name on its only no-account door.
//
// Ambiguous by design when two flocks share a LAN: both answer it, a client gets whichever replies
// first, and nothing the node does depends on which. The responder probes nothing, so no
// detection and no yielding exist here, deliberately: a name that is bare "unless a second
// install is detected" is a fact that depends on who was powered on at install time. The
// flock-scoped names still tell the two apart, and they are what the agent relies on. Not a name
// derived from the flock-scoped one: BareFlockHostName is the same prefix with no app, and the
// two are kept as literal strings so a reader sees the shape without computing it.
func BareHostName(app string) string {
	if app == "" {
		return ""
	}
	return "briard-" + app + ".local"
}

// HostNames is the ordered Hosts list for an app, and the only place that order is decided:
// the flock-scoped name first (Hosts[0] is the SRV target and the identity), the bare alias, the
// casa name. Converge writes it into the table; an empty flock name yields no names at all, so a
// nameless node routes nothing rather than answering the bare alias for a flock it cannot name.
func HostNames(flock, app string) []string {
	h := HostName(flock, app)
	if h == "" {
		return nil
	}
	return []string{h, BareHostName(app), CasaHostName(flock, app)}
}

// CasaHostName is the app's name under the household's casa domain:
// `<app>.<flock>.briard.casa`, covered by the flock's wildcard certificate and answered by
// the same reverse proxy that answers the `.local` name. Composed for every named flock, claimed or
// not: a name that does not resolve routes nothing, and the alternative -- the table knowing
// whether the household has an account -- would put a cloud fact where only local facts live.
func CasaHostName(flock, app string) string {
	if flock == "" || app == "" {
		return ""
	}
	return app + "." + flock + "." + casa.Zone
}

// InstanceName is the mDNS service-instance label an announcement carries: the same
// `briard-<flock>-<app>` HostName builds, without the domain. It is what a household sees in a
// device's broker picker, which is why it is the flock-scoped name and not the bare slug: two
// briard flocks in one house must be told apart by the person choosing between them. Derived from
// HostName on purpose rather than assembled a second time, so the instance and the SRV target it
// points at are the same name by construction, and a future name form changes one function.
func InstanceName(flock, app string) string {
	return strings.TrimSuffix(HostName(flock, app), ".local")
}

// Parse decodes and validates a table. Unknown fields are refused for the same reason
// shared/manifest refuses them: the writer and the reader ship together, so a field this build
// does not understand means the two have drifted, and routing traffic on a table you only partly
// understand is worse than keeping the last one you did.
func Parse(raw []byte) (Table, error) {
	var t Table
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&t); err != nil {
		return Table{}, fmt.Errorf("routes: %w", err)
	}
	if err := t.Validate(); err != nil {
		return Table{}, err
	}
	return t, nil
}

// Validate enforces the two rules that are not style. A host in a URL would let the reverse proxy
// be pointed off this node; an unrecognised listener would be a route silently not served.
func (t Table) Validate() error {
	for _, s := range t.Apps {
		if s.Name == "" {
			return fmt.Errorf("routes: an app has no name")
		}
		if s.Health != "" {
			if err := checkSpec(s.Name, "health", s.Health); err != nil {
				return err
			}
		}
		for _, r := range s.Routes {
			if r.Listen != ListenName {
				// Deliberately not "ignore what we do not know": a route the reverse proxy drops is
				// an app that is unreachable with nothing saying why.
				return fmt.Errorf("routes: app %q has a route on unknown listener %q", s.Name, r.Listen)
			}
			if err := checkSpec(s.Name, "route target", r.To); err != nil {
				return err
			}
		}
		if s.Gate != "" && (!path.IsAbs(s.Gate) || path.Clean(s.Gate) != s.Gate) {
			return fmt.Errorf("routes: app %q has a gate %q that is not an absolute, clean path", s.Name, s.Gate)
		}
		if s.GateHeader != "" && (s.Gate == "" || !headerName(s.GateHeader)) {
			return fmt.Errorf("routes: app %q has a gate header %q that is not a header name beside a gate", s.Name, s.GateHeader)
		}
		if s.GateByAddress && s.Gate != "" {
			return fmt.Errorf("routes: app %q is gated both by a secret and by address", s.Name)
		}
		for _, o := range s.Open {
			// An open path on an app nobody gates means nothing; "/" would open all of it; a path
			// that is not clean or not a directory prefix ("/rest" opens "/restore") opens more
			// than it says.
			if !s.Gated() || o == "/" || !path.IsAbs(o) || !strings.HasSuffix(o, "/") || path.Clean(o)+"/" != o {
				return fmt.Errorf("routes: app %q has an open path %q that is not a clean directory under a gated app", s.Name, o)
			}
		}
		if (s.Health != "" || len(s.Routes) > 0) && s.Address == "" {
			return fmt.Errorf("routes: app %q has endpoints but no address to resolve them against", s.Name)
		}
		for _, a := range s.Announce {
			if err := a.check(s); err != nil {
				return err
			}
		}
	}
	return nil
}

// serviceType is an RFC 6763 service type: an underscore-prefixed application protocol label of
// at most 15 characters, then `._tcp` or `._udp`. Narrow because these strings become arguments
// to a responder on a household's LAN, and because a malformed type would be a record that
// silently never appears.
var serviceType = regexp.MustCompile(`^_[a-z0-9]([a-z0-9-]{0,13}[a-z0-9])?\._(tcp|udp)$`)

// check is the announcement half of Validate. These fields become records on a household's LAN,
// so a name carrying a tab or a newline is refused here -- the same discipline shared/manifest
// applies to every string that reaches a unit file.
func (a Announcement) check(s App) error {
	if a.Name == "" {
		return fmt.Errorf("routes: app %q announces %q with no instance name", s.Name, a.Type)
	}
	if strings.ContainsAny(a.Name, "\t\r\n") {
		return fmt.Errorf("routes: app %q announces under a name containing whitespace: %q", s.Name, a.Name)
	}
	if !serviceType.MatchString(a.Type) {
		return fmt.Errorf("routes: app %q announces an unusable service type %q", s.Name, a.Type)
	}
	if a.Port < 1 || a.Port > 65535 {
		return fmt.Errorf("routes: app %q announces %s on port %d", s.Name, a.Type, a.Port)
	}
	if len(s.Hosts) == 0 {
		// The record's SRV target is Hosts[0]; with no name there is nothing to point devices at,
		// and pointing them at the guest's own hostname would name a node rather than the flock.
		return fmt.Errorf("routes: app %q announces %s but has no name to point it at", s.Name, a.Type)
	}
	return nil
}

// checkSpec is the host-less-URL rule both Health and Route.To follow.
func checkSpec(app, what, spec string) error {
	u, err := url.Parse(spec)
	if err != nil {
		return fmt.Errorf("routes: app %q %s %q: %w", app, what, spec, err)
	}
	if u.Scheme != "http" {
		return fmt.Errorf("routes: app %q %s %q: scheme must be http", app, what, spec)
	}
	if u.Hostname() != "" {
		// The whole point of the missing host: with nothing but the app's own Address to
		// splice, no table can aim the reverse proxy at another machine.
		return fmt.Errorf("routes: app %q %s %q names a host; it must be host-less", app, what, spec)
	}
	if u.Port() == "" {
		return fmt.Errorf("routes: app %q %s %q has no port", app, what, spec)
	}
	return nil
}

// Marshal renders the table for the file. Indented, because a human debugging why their app
// is not reachable will `cat` this before they do anything else.
func (t Table) Marshal() ([]byte, error) {
	b, err := json.MarshalIndent(t, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("routes: %w", err)
	}
	return append(b, '\n'), nil
}

// Resolve turns one of this app's host-less specs into a real URL by splicing in its Address.
// The one operation every consumer performs, implemented once so the reverse proxy and the health
// probe cannot disagree about where an app is.
func (s App) Resolve(spec string) (*url.URL, error) {
	u, err := url.Parse(spec)
	if err != nil {
		return nil, fmt.Errorf("routes: %s: %w", s.Name, err)
	}
	if s.Address == "" {
		return nil, fmt.Errorf("routes: %s has no address", s.Name)
	}
	if u.Hostname() != "" {
		// Validate already refused this; repeated here because Resolve is what actually hands an
		// address to a dialer, and a check at the point of use costs nothing.
		return nil, fmt.Errorf("routes: %s: %q names a host", s.Name, spec)
	}
	u.Host = net.JoinHostPort(s.Address, u.Port())
	return u, nil
}

// Route returns this app's route on the given listener.
func (s App) Route(listen string) (Route, bool) {
	for _, r := range s.Routes {
		if r.Listen == listen {
			return r, true
		}
	}
	return Route{}, false
}

// Lookup finds the app a request's Host header names. The header is normalised first, because
// what arrives is whatever the client typed: any case, a trailing dot from a fully-qualified
// resolver, and a `:port` whenever the port is not the scheme's default. A match says only that
// the name is ours; whether anything is served under it is the app's Routes, and the difference
// matters: the reverse proxy can then say "this is ours and does not answer HTTP" instead of a 404
// that reads as "you typed it wrong".
func (t Table) Lookup(host string) (App, bool) {
	h := Normalise(host)
	if h == "" {
		return App{}, false
	}
	for _, s := range t.Apps {
		for _, n := range s.Hosts {
			if Normalise(n) == h {
				return s, true
			}
		}
	}
	return App{}, false
}

// Get finds an app by name — what the per-app health probe resolves through, so that the
// address it probes is the one the renderer actually wired rather than one the caller assembled.
func (t Table) Get(name string) (App, bool) {
	for _, s := range t.Apps {
		if s.Name == name {
			return s, true
		}
	}
	return App{}, false
}

// Normalise reduces a Host header to the form Hosts are stored in: lowercase, no trailing dot, no
// port. IPv6 literals arrive bracketed (`[::1]:80`), so the port is split off the last colon and
// only when there is no unmatched bracket — a naive SplitN on ":" would truncate every v6 address
// to "[".
func Normalise(host string) string {
	h := strings.ToLower(strings.TrimSpace(host))
	if i := strings.LastIndex(h, "]"); i >= 0 { // bracketed IPv6, with or without a port
		h = h[:i+1]
	} else if i := strings.LastIndex(h, ":"); i >= 0 && !strings.Contains(h[:i], ":") {
		h = h[:i] // a single colon is a port; several mean a bare v6 literal, which has none
	}
	return strings.TrimSuffix(h, ".")
}

// FlockHostName is the flock's own name, `briard-<flock>.local`: the one that tells this flock
// from any other on the LAN and the one the doctor reports. It lives here for the reason HostName
// does: every rule for building a name belongs to one function, so a second name form is one
// change rather than one per language. The reverse proxy's mDNS responder composes nothing (it
// answers the names this package builds), so it and the agent (the doctor) cannot disagree about
// what a flock is called. An empty flock name yields no name at all, the same rule HostName
// follows: a node with no minted name publishes nothing rather than `briard-.local`, which is
// worse than silence.
func FlockHostName(flock string) string {
	if flock == "" {
		return ""
	}
	return "briard-" + flock + ".local"
}

// BareFlockHostName is the flock's convenience name, `briard.local`: what the installer prints
// and the one-time dashboard link carries, answered by every named flock beside FlockHostName. The
// same alias rule as BareHostName, and the same accepted ambiguity in a two-flock house. The
// reverse proxy forwards it to the dashboard the way it forwards every name it does not route.
const BareFlockHostName = "briard.local"

// headerName says a string is a plain HTTP header name: letters, digits and dashes.
func headerName(h string) bool {
	for _, c := range h {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-') {
			return false
		}
	}
	return h != ""
}
