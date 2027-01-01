// Command dashboard is the household dashboard: the page a home opens at its own name, served
// from the guest at the VIP behind the reverse proxy, which forwards to it every name it does not
// route. It is how the household gets in (the one-time code, trusted devices), opens its apps
// ("Open Home Assistant" lands on Home Assistant's own onboarding page, logged in), and asks the
// host for everything else: installs, undo, backup, the name, alerts.
//
// Only the code the host minted authenticates a browser. Proof of identity is proof of access to
// the `briard` CLI (whoever can drive it owns the node), so the CLI has the agent mint a code, the
// agent hands it to this guest (shared/dashboard), and the first browser to present it becomes a
// trusted device: a per-device token in an HttpOnly cookie, its hash on the replicated volume. No
// briard password exists; `briard open` re-mints, which is the reset. The page lists the trusted
// devices and revokes one -- from the registry only. The button needs the code: "Open Home
// Assistant" creates HA's first user and hands out its login, so unauthenticated it is a LAN race
// -- whoever reaches the URL first during the install window owns the household's Home Assistant.
// The code closes it.
//
// It is a promoter-chain member like the reverse proxy, because the registry lives on the volume
// and only the primary has it. It finds Home Assistant in the routing table the guest's converge
// writes, as the reverse proxy does, so the two cannot disagree about where an app is.
//
// Deliberately plain: templates, one stylesheet and one loaded script (htmx, which polls a card
// while it moves) beside three inline lines (fragment.go), built ahead of time (static/build.sh)
// and embedded, nothing fetched at run time -- it has to render on a node with no internet, and
// it is a supervisor next to Home Assistant, not a rival to it.
package main

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"html/template"
	"io/fs"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"briard.io/agent/files"
	"briard.io/agent/hass"
	"briard.io/agent/quadlet"
	"briard.io/shared/atomicfile"
	"briard.io/shared/casa"
	"briard.io/shared/dashboard"
	"briard.io/shared/manifest"
	"briard.io/shared/routes"
	"briard.io/shared/sdnotify"
)

//go:embed templates/*.html css/input.css
var pageFS embed.FS

// appCSS is the built stylesheet: Tailwind over Basecoat with the parts in css/input.css,
// committed so the build needs nothing but Go (static/build.sh regenerates it).
//
//go:embed static/app.css
var appCSS []byte

// htmxJS is the one script: htmx, which polls a card while it moves (fragment.go). Vendored by
// static/build.sh under its version, so a bump shows in the name.
//
//go:embed static/htmx-2.0.11.min.js
var htmxJS []byte

const htmxPath = "/htmx-2.0.11.min.js"

// images are the brand's, as briard.io shows them: the tab's icon (the mark, 96 px) and the
// sidebar's lockup, light and dark (3x its 32 px). They are generated with the other brand
// images; regenerate them, never edit one.
//
//go:embed static/favicon.png static/lockup.png static/lockup-dark.png
var images embed.FS

var page = template.Must(template.New("").Funcs(template.FuncMap{
	"shell": shellOf, "theme": theme, "drawer": drawer, "dialog": dialog, "copy": copyJS, "copyField": copyField, "linked": linked, "htmx": func() string { return htmxPath },
}).ParseFS(pageFS, "templates/*.html"))

// shellView is what the shell renders around a page: the section the sidebar marks current
// ("" for a page with no sidebar -- an untrusted browser's), the title, and the seconds the page
// polls at ("" for none).
type shellView struct {
	Section, Title, Refresh string
}

// sections is each page of the sidebar: its path, the template that renders it, and its title.
// Every page reads the same view, so no two can disagree about where the home is.
var sections = map[string]struct{ tmpl, title string }{
	"/":         {"home", ""},
	"/apps":     {"apps", "Apps"},
	"/history":  {"history", "History"},
	"/backup":   {"backup", "Backup"},
	"/secure":   {"address", "Secure access"},
	"/devices":  {"devices", "Trusted devices"},
	"/activity": {"activity", "Activity"},
}

// shellOf is the template function behind "head" and "foot": the section by its template name,
// and whether the page polls (a bool, every five seconds while something is moving).
func shellOf(section string, refresh bool) shellView {
	v := shellView{Section: section}
	if refresh {
		v.Refresh = "5"
	}
	for _, s := range sections {
		if s.tmpl == section {
			v.Title = s.title
		}
	}
	return v
}

func main() {
	listen := flag.String("listen", "127.0.0.1:8087", "listen address (loopback: the reverse proxy forwards to it)")
	routesPath := flag.String("routes", routes.Path, "the routing table written by the guest's converge")
	handoffPath := flag.String("handoff", dashboard.HandoffPath, "the one-time code the host handed over")
	statePath := flag.String("state", dashboard.StateDir, "device registry + the user's record (on the volume)")
	tokenPath := flag.String("hass-token", hass.TokenPath, "the control channel's Home Assistant token")
	adminPortPath := flag.String("admin-port", dashboard.AdminPortDev, "the guest end of the host's admin port (an app install rides it)")
	layersPath := flag.String("layers", defaultPullPaths.layers, "podman's layer store, for pull progress")
	tmpPath := flag.String("pull-tmp", defaultPullPaths.tmp, "where the pull units' PrivateTmp roots live, for pull progress")
	testLaunch := flag.Bool("test-launch", false, "the push protocol's cheap self-test: exec, parse, bind-and-release a loopback port, exit 0")
	flag.Parse()
	if *testLaunch {
		// A staged copy proving itself before it is trialled: it execs, its flags parse, the page
		// template compiles (a package-level Must), and its network stack can bind -- on an
		// ephemeral loopback port, never the real one (in use on a primary). The state directory
		// is on the volume and may be absent; the real start creates it, so it is not tested.
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			log.Fatalf("dashboard: test launch: %v", err)
		}
		ln.Close()
		fmt.Println("dashboard: test launch ok")
		return
	}
	a := newApp(*routesPath, *handoffPath, *statePath, *tokenPath)
	a.port = &serialPort{path: *adminPortPath}
	a.pulls = pullPaths{records: dashboard.Dir, layers: *layersPath, tmp: *tmpPath}
	srv := &http.Server{Addr: *listen, Handler: a, ReadHeaderTimeout: 10 * time.Second}
	log.Printf("dashboard: serving %s; routes from %s, state at %s", *listen, *routesPath, *statePath)
	// Listen, then say READY: the unit is Type=notify under the guest's pivot, and a trial agent
	// reads this unit's start as its verdict on the pushed copy -- so READY means "the port is
	// bound", never "the process exists".
	ln, err := net.Listen("tcp", *listen)
	if err != nil {
		log.Fatalf("dashboard: listen %s: %v", *listen, err)
	}
	_ = sdnotify.Ready()
	log.Fatalf("dashboard: %v", srv.Serve(ln))
}

// app is the dashboard: the files it reads, the directory it owns (statePath), and what it holds
// in memory between requests.
type app struct {
	routesPath, handoffPath, statePath, tokenPath string
	now                                           func() time.Time
	// mu serialises consuming the code and writing the registry, and guards every in-memory map
	// and field below: pending, hops, installs, restores, the casa asks and the backup's.
	mu sync.Mutex
	// pending is quick-connect: the devices asking to be let in, by the code each one shows. In
	// memory on purpose -- a request outlives neither its five minutes nor this process, and the
	// volume keeps only what is trusted.
	pending map[string]*pending
	// hops is trust on its way from one of the dashboard's names to another (hop.go), by code,
	// each for a minute. In memory like pending.
	hops map[string]hop
	// port is the host's admin port; installs is what was asked through it, by
	// app, from the click until the routes table lists the app.
	port     adminPort
	installs map[string]*install
	// restores is every undo (history.go) and restore from the backup (backup.go) this page asked
	// for: one in flight per app, from the confirmation until the page has said how it ended. In
	// memory for the same reason installs is.
	restores map[string]*restoreOp
	// pulls is where a pull's progress is read from: the host's pull records, podman's layer
	// store and the pull units' private tmp.
	pulls pullPaths
	// casaPath is the host's view of the household's name (casa.go); casaAsked the
	// last claim asked from this page, until the host's view moves past it.
	casaPath  string
	casaAsked *casaAsk
	// casaRecheck is the last "check again" asked from this page (casa.go), until the host's view
	// moves past it.
	casaRecheck *casaRecheck
	// alertsPath is the host's copy of its alert store (alerts.go); contactPath the guest agent's
	// stamp of the host's last request, which says whether that copy is still current.
	alertsPath, contactPath string
	// backupPath is the host's view of the nightly backup (backup.go); backupAsked the host's
	// refusal of the last thing asked from that card; backupKeyPath and backupKeySavedPath the key
	// and the household's word on it, on the volume.
	backupPath, backupAsked, backupKeyPath, backupKeySavedPath string
	// backupNow is the run Back up now asked for, until the page has said how it ended (backup.go).
	backupNow *backupNowOp
	// catalogPath is the host's view of the catalog's index (catalog.go): every card's text and
	// icon, which apps are installable, which the household wished for.
	catalogPath string
	// snapshotsPath is the volume's History directory, whose names say what an uninstall kept
	// (uninstall.go).
	snapshotsPath string
	// viewWait is how long an act's answer waits for the host to push the view it changed
	// (awaitView, awaitCatalog, awaitDismissed): a few of the host's ticks.
	viewWait time.Duration
	// appLocks is a lock per app, held while its accounts are read or changed (appLock, apps.go);
	// appExec runs a command in an app's container in a test, by the app's name, podman
	// otherwise (inContainer).
	appLocks sync.Map
	appExec  map[string]func(ctx context.Context, stdin string, args ...string) ([]byte, error)
	// copyPages are the live tokens of the phone's copy page (copy.go), under copyMu, each with
	// its sign-in window (window.go); tries are the authorizes that found none, under mu.
	copyMu    sync.Mutex
	copyPages map[string]copyPage
	tries     []try
	// oidcCodes and oidcTokens are the provider's sign-ins on their way (oidc.go), by code and by
	// access token, under mu; oidcKeyPath is the boot's signing key, read once into key and kid.
	oidcCodes, oidcTokens map[string]oidcGrant
	oidcKeyPath           string
	keyOnce               sync.Once
	key                   *rsa.PrivateKey
	kid                   string
	keyErr                error
}

func newApp(routesPath, handoffPath, statePath, tokenPath string) *app {
	return &app{routesPath: routesPath, handoffPath: handoffPath, statePath: statePath, tokenPath: tokenPath, now: time.Now, viewWait: 15 * time.Second,
		pending: map[string]*pending{}, hops: map[string]hop{}, oidcCodes: map[string]oidcGrant{}, oidcTokens: map[string]oidcGrant{}, oidcKeyPath: dashboard.Dir + "/" + oidcKeyFile, appExec: map[string]func(context.Context, string, ...string) ([]byte, error){}, copyPages: map[string]copyPage{}, installs: map[string]*install{}, restores: map[string]*restoreOp{},
		port: &serialPort{path: dashboard.AdminPortDev}, pulls: defaultPullPaths, casaPath: dashboard.CasaPath,
		alertsPath: dashboard.AlertsPath, contactPath: dashboard.ContactStampPath, backupPath: dashboard.BackupPath, backupKeyPath: dashboard.BackupKeyPath, backupKeySavedPath: dashboard.BackupKeySavedPath, catalogPath: dashboard.CatalogPath, snapshotsPath: quadlet.SnapshotsDir}
}

const (
	cookieName  = "briard_session"
	joinCookie  = "briard_join"
	devicesFile = "devices.json"
	accountFile = "account.json"
	// joinTTL bounds a quick-connect request; maxPending bounds how many may wait at once, so a
	// stranger spamming the form fills a small table and nothing else.
	joinTTL    = 5 * time.Minute
	maxPending = 8
)

func (a *app) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Security-Policy", csp)
	// Another origin's page cannot ride the household's session here (routes.CrossOrigin says
	// what passes). The provider is the exception, as an app's open paths are at the reverse
	// proxy: its authorize is a navigation, which passes anyway, and its other endpoints take the
	// client's own secret, code or token, which another origin's page does not hold.
	if !strings.HasPrefix(r.URL.Path, oidcPath) && routes.CrossOrigin(r) {
		log.Printf("dashboard: refused a %s %s from another origin", r.Method, r.URL.Path)
		http.Error(w, "refused: a request from another site\n", http.StatusForbidden)
		return
	}
	// A hop answered with a code (hop.go): the code becomes this host's cookie, whatever the
	// page. An empty or spent one falls through to the page, which refuses an untrusted browser.
	if code := r.URL.Query().Get("hop"); code != "" && r.Method == http.MethodGet && a.redeemHop(w, r, code) {
		return
	}
	switch {
	case r.URL.Path == "/healthz":
		fmt.Fprint(w, "ok: dashboard up\n")
	case r.URL.Path == "/app.css" && r.Method == http.MethodGet:
		// The stylesheet and the script, to every browser: they say nothing about the home.
		w.Header().Set("Content-Type", "text/css; charset=utf-8")
		_, _ = w.Write(appCSS)
	case r.URL.Path == htmxPath && r.Method == http.MethodGet:
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		_, _ = w.Write(htmxJS)
	case (r.URL.Path == "/favicon.png" || r.URL.Path == "/lockup.png" || r.URL.Path == "/lockup-dark.png") && r.Method == http.MethodGet:
		b, _ := images.ReadFile("static" + r.URL.Path)
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(b)
	case strings.HasPrefix(r.URL.Path, "/f/") && r.Method == http.MethodGet:
		d, ok := a.session(r)
		if !ok {
			a.refuse(w, r)
			return
		}
		a.fragment(w, r, d, strings.TrimPrefix(r.URL.Path, "/f/"))
	case r.URL.Path == "/" && r.Method == http.MethodGet && r.URL.Query().Get("code") != "":
		a.redeem(w, r, r.URL.Query().Get("code"))
	case strings.HasPrefix(r.URL.Path, copyPath) && r.Method == http.MethodGet:
		// The phone's copy page, the one page served without a session: its token is the key
		// (copy.go).
		a.serveCopy(w, r, strings.TrimPrefix(r.URL.Path, copyPath))
	case strings.HasPrefix(r.URL.Path, copyPath) && r.Method == http.MethodPost:
		// Its Open, for a web app: the same token, spent (copy.go).
		a.openCopy(w, r, strings.TrimPrefix(r.URL.Path, copyPath))
	case strings.HasPrefix(r.URL.Path, oidcPath):
		// The provider (oidc.go): authorize asks for the session itself, and the app's own
		// requests carry the client's secret, a code or a token.
		a.serveOIDC(w, r)
	case r.URL.Path == "/hop" && r.Method == http.MethodGet:
		a.serveHop(w, r)
	case sections[r.URL.Path].tmpl != "" && r.Method == http.MethodGet:
		d, ok := a.session(r)
		if !ok {
			a.refuse(w, r)
			return
		}
		a.render(w, r, d, sections[r.URL.Path].tmpl)
	case r.URL.Path == "/open/home-assistant" && r.Method == http.MethodPost:
		if _, ok := a.session(r); !ok {
			a.refuse(w, r)
			return
		}
		a.openHomeAssistant(w, r)
	case strings.HasPrefix(r.URL.Path, "/open/") && r.Method == http.MethodGet:
		// A gated app (gate.go). A GET because the reverse proxy sends a browser here: a page
		// another site makes a browser load opens the household's own app, signed in as itself.
		if _, ok := a.session(r); !ok {
			a.refuse(w, r)
			return
		}
		if name := strings.TrimPrefix(r.URL.Path, "/open/"); appEntries[name].oidc != nil {
			// An app the provider signs in to (oidc.go).
			a.openProvided(w, r, name)
		} else {
			a.openGated(w, r, name)
		}
	case r.URL.Path == "/gate/redeem" && r.Method == http.MethodPost:
		a.gateRedeem(w, r)
	case r.URL.Path == "/gate/check" && r.Method == http.MethodGet:
		a.gateCheck(w, r)
	case r.URL.Path == "/devices/revoke" && r.Method == http.MethodPost:
		if _, ok := a.session(r); !ok {
			a.refuse(w, r)
			return
		}
		a.revoke(w, r)
	case r.URL.Path == "/alerts/dismiss" && r.Method == http.MethodPost:
		if _, ok := a.session(r); !ok {
			a.refuse(w, r)
			return
		}
		a.dismissAlert(w, r)
	case strings.HasPrefix(r.URL.Path, reportPath) && (r.Method == http.MethodGet || r.Method == http.MethodPost):
		if _, ok := a.session(r); !ok {
			a.refuse(w, r)
			return
		}
		a.report(w, r, strings.TrimPrefix(r.URL.Path, reportPath))
	case r.URL.Path == "/install" && r.Method == http.MethodPost:
		if _, ok := a.session(r); !ok {
			a.refuse(w, r)
			return
		}
		_ = r.ParseForm()
		a.requestInstallSet(w, r, r.PostForm["app"])
	case strings.HasPrefix(r.URL.Path, "/install/") && r.Method == http.MethodPost:
		if _, ok := a.session(r); !ok {
			a.refuse(w, r)
			return
		}
		a.requestInstall(w, r, strings.TrimPrefix(r.URL.Path, "/install/"), false)
	case strings.HasPrefix(r.URL.Path, "/update/") && r.Method == http.MethodPost:
		if _, ok := a.session(r); !ok {
			a.refuse(w, r)
			return
		}
		a.requestInstall(w, r, strings.TrimPrefix(r.URL.Path, "/update/"), true)
	case strings.HasPrefix(r.URL.Path, "/wish/") && r.Method == http.MethodPost:
		if _, ok := a.session(r); !ok {
			a.refuse(w, r)
			return
		}
		a.requestWish(w, r, strings.TrimPrefix(r.URL.Path, "/wish/"))
	case strings.HasPrefix(r.URL.Path, "/apps/") && r.Method == http.MethodGet:
		d, ok := a.session(r)
		if !ok {
			a.refuse(w, r)
			return
		}
		name := appOfPath(r.URL.Path)
		if !a.knows(name) {
			http.NotFound(w, r)
			return
		}
		a.showApp(w, r, d, name)
	case strings.HasPrefix(r.URL.Path, "/phone/") && r.Method == http.MethodPost:
		if _, ok := a.session(r); !ok {
			a.refuse(w, r)
			return
		}
		a.phone(w, r, strings.TrimPrefix(r.URL.Path, "/phone/"))
	case r.URL.Path == "/undo" && r.Method == http.MethodPost:
		if _, ok := a.session(r); !ok {
			a.refuse(w, r)
			return
		}
		a.requestUndo(w, r)
	case r.URL.Path == "/cache/clear" && r.Method == http.MethodPost:
		if _, ok := a.session(r); !ok {
			a.refuse(w, r)
			return
		}
		a.requestClearCache(w, r)
	case r.URL.Path == "/uninstall" && r.Method == http.MethodPost:
		if _, ok := a.session(r); !ok {
			a.refuse(w, r)
			return
		}
		a.requestUninstall(w, r)
	case r.URL.Path == "/join" && r.Method == http.MethodPost:
		a.ask(w, r)
	case r.URL.Path == "/join" && r.Method == http.MethodGet:
		a.wait(w, r)
	case r.URL.Path == "/devices/approve" && r.Method == http.MethodPost:
		if _, ok := a.session(r); !ok {
			a.refuse(w, r)
			return
		}
		a.approve(w, r)
	case r.URL.Path == "/casa/claim" && r.Method == http.MethodPost:
		if _, ok := a.session(r); !ok {
			a.refuse(w, r)
			return
		}
		a.requestCasa(w, r)
	case r.URL.Path == "/casa/skip" && r.Method == http.MethodPost:
		if _, ok := a.session(r); !ok {
			a.refuse(w, r)
			return
		}
		a.skipCasa(w, r)
	case r.URL.Path == "/casa/recheck" && r.Method == http.MethodPost:
		if _, ok := a.session(r); !ok {
			a.refuse(w, r)
			return
		}
		a.recheckCasa(w, r)
	case r.URL.Path == "/backup/folder" && r.Method == http.MethodGet:
		if _, ok := a.session(r); !ok {
			a.refuse(w, r)
			return
		}
		a.requestBackupFolder(w, r)
	case strings.HasPrefix(r.URL.Path, "/backup/") && r.Method == http.MethodGet:
		if _, ok := a.session(r); !ok {
			a.refuse(w, r)
			return
		}
		a.showBackup(w, r, strings.TrimPrefix(r.URL.Path, "/backup/"))
	case strings.HasPrefix(r.URL.Path, "/backup/") && r.Method == http.MethodPost:
		if _, ok := a.session(r); !ok {
			a.refuse(w, r)
			return
		}
		a.requestBackup(w, r, strings.TrimPrefix(r.URL.Path, "/backup/"))
	default:
		http.NotFound(w, r)
	}
}

// refuse is what a browser with no trusted session gets: no information, one instruction. The
// page says where a code comes from and nothing about what is installed, because reaching this
// port is not authentication. The household's name refuses the same way: it never sends a
// browser to the alias to find out whether it is trusted there (hop.go).
func (a *app) refuse(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusUnauthorized)
	_ = page.ExecuteTemplate(w, "refused", refusedView{})
}

// refuseCode is a code that opens nothing: spent, unparseable, expired, or wrong. A browser that
// already holds a session gets the dashboard it was asking for instead of the refusal -- the link
// the terminal printed is the same link on the second click, and the code behind it is gone
// because this very browser spent it. An untrusted browser gets the refusal, which is all
// reaching this port may ever teach it.
func (a *app) refuseCode(w http.ResponseWriter, r *http.Request, msg string) {
	if _, ok := a.session(r); ok {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	http.Error(w, msg, http.StatusForbidden)
}

// redeem turns the one-time code into a trusted device. The code is compared in constant time,
// consumed on success (the file goes), and refused past its TTL. A wrong code does not consume
// the right one: at 256 bits nobody is guessing it, and burning it would let a stranger deny the
// household its own bootstrap by spamming the URL.
func (a *app) redeem(w http.ResponseWriter, r *http.Request, code string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	raw, err := os.ReadFile(a.handoffPath)
	if err != nil {
		a.refuseCode(w, r, "no code is outstanding; run `briard open` on the machine to get one\n")
		return
	}
	var h dashboard.Handoff
	if err := json.Unmarshal(raw, &h); err != nil {
		a.refuseCode(w, r, "the handoff does not parse; run `briard open` again\n")
		return
	}
	if h.Expired(a.now()) {
		_ = os.Remove(a.handoffPath)
		a.refuseCode(w, r, "that code has expired; run `briard open` on the machine for a fresh one\n")
		return
	}
	if subtle.ConstantTimeCompare([]byte(h.Code), []byte(code)) != 1 {
		a.refuseCode(w, r, "that is not the code\n")
		return
	}
	if err := os.Remove(a.handoffPath); err != nil {
		log.Printf("dashboard: consume handoff: %v", err)
		http.Error(w, "could not consume the code\n", http.StatusInternalServerError)
		return
	}
	// The first redeemed open writes the user's record from what the host knew about the OS
	// account (account.go); every later one leaves it as it is. A record that could not be written
	// is written by the next open, so the device is still let in.
	if err := a.keepAccount(h); err != nil {
		log.Printf("dashboard: keep the user's record: %v", err)
	}
	tok, err := newSecret()
	if err != nil {
		http.Error(w, "could not mint a session\n", http.StatusInternalServerError)
		return
	}
	if err := a.addDevice(tok, r.UserAgent(), sessionToken(r), ""); err != nil {
		log.Printf("dashboard: register device: %v", err)
		http.Error(w, "could not register this device\n", http.StatusInternalServerError)
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name: cookieName, Value: tok, Path: "/",
		HttpOnly: true, SameSite: http.SameSiteLaxMode,
		// The reverse proxy terminates TLS and says so on this one path; a cookie marked Secure
		// over plain http would never come back.
		Secure:  scheme(r) == "https",
		Expires: a.now().Add(365 * 24 * time.Hour),
	})
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// sessionToken is the session the request carries, empty if it carries none.
func sessionToken(r *http.Request) string {
	c, err := r.Cookie(cookieName)
	if err != nil {
		return ""
	}
	return c.Value
}

// session says whether the request carries a registered device's token, and which device. One
// app's session (device.App) is not one: it opens its app and nothing of the dashboard's.
func (a *app) session(r *http.Request) (device, bool) {
	return a.deviceOf(sessionToken(r), "")
}

// deviceOf is the registered device a session token belongs to, if any: a whole device's, or,
// for an app named, that app's own session.
func (a *app) deviceOf(tok, app string) (device, bool) {
	if tok == "" {
		return device{}, false
	}
	var reg registry
	if err := a.readState(devicesFile, &reg); err != nil {
		return device{}, false
	}
	want := hashToken(tok)
	for _, d := range reg.Devices {
		if subtle.ConstantTimeCompare([]byte(d.Hash), []byte(want)) == 1 {
			return d, true
		}
		if app != "" && d.App == app && subtle.ConstantTimeCompare([]byte(d.AppHash), []byte(want)) == 1 {
			return d, true
		}
	}
	return device{}, false
}

// registry is the trusted-device list, on the volume so it follows the VIP. Tokens are stored
// hashed: the file replicates, and a hash is all a check needs.
type registry struct {
	Devices []device `json:"devices"`
	// SignIns are the last sign-ins of phones' apps by a window (window.go), oldest first.
	SignIns []signIn `json:"signIns,omitempty"`
}

// device is one trusted browser, or one app's session on a phone ("On your phone" for a web app,
// copy.go, or an app's sign-in let in by its code, ask): App names the app and AppHash is its token's hash, with Hash empty. The hash sits
// under a key of its own so that a dashboard older than the field, which compares Hash alone,
// never reads an app's session as a whole device.
type device struct {
	ID      string    `json:"id"`
	Hash    string    `json:"hash,omitempty"`
	App     string    `json:"app,omitempty"`
	AppHash string    `json:"appHash,omitempty"`
	Agent   string    `json:"agent,omitempty"`
	Created time.Time `json:"created"`
}

// addDevice registers a session. `replaces` is the session the same browser was carrying, if any:
// a browser holds one cookie, so the replaced session is retired in the same write rather than
// left on the list forever. A browser is listed exactly once, and a household using the `briard
// open` link as a bookmark grows no Trusted devices rows nothing can ever present again. `only`
// names the one app the session opens, "" for a whole device.
func (a *app) addDevice(tok, agent, replaces, only string) error {
	var reg registry
	if err := a.readState(devicesFile, &reg); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	id, err := newSecret()
	if err != nil {
		return err
	}
	if replaces != "" {
		old := hashToken(replaces)
		kept := make([]device, 0, len(reg.Devices))
		for _, d := range reg.Devices {
			if subtle.ConstantTimeCompare([]byte(d.Hash), []byte(old)) == 1 {
				continue
			}
			kept = append(kept, d)
		}
		reg.Devices = kept
	}
	d := device{ID: id[:16], Hash: hashToken(tok), Agent: agent, Created: a.now()}
	if only != "" {
		d.Hash, d.App, d.AppHash = "", only, hashToken(tok)
	}
	reg.Devices = append(reg.Devices, d)
	return a.writeState(devicesFile, reg)
}

// revoke takes a device out of the registry, and out of nothing else: the Home Assistant session
// that device already holds is HA's to end, in HA's own profile -- a minted code becomes a refresh
// token that carries no per-device handle, so there is nothing here to look it up by, and the page
// says so next to the list. A device revoking itself is a sign-out: the cookie goes with it. The
// last device may go too -- an empty registry is the state the install starts in, and `briard
// open` is the way back.
func (a *app) revoke(w http.ResponseWriter, r *http.Request) {
	id := r.FormValue("id")
	a.mu.Lock()
	defer a.mu.Unlock()
	var reg registry
	if err := a.readState(devicesFile, &reg); err != nil {
		http.Error(w, "no device registry\n", http.StatusInternalServerError)
		return
	}
	// An empty list, not null: the last device leaving must read as "no devices" to every
	// consumer of the file, not as a registry that was never written.
	kept := make([]device, 0, len(reg.Devices))
	var gone *device
	for i := range reg.Devices {
		if reg.Devices[i].ID == id && gone == nil {
			gone = &reg.Devices[i]
			continue
		}
		kept = append(kept, reg.Devices[i])
	}
	if gone == nil {
		http.Error(w, "no such device\n", http.StatusNotFound)
		return
	}
	reg.Devices = kept
	if err := a.writeState(devicesFile, reg); err != nil {
		log.Printf("dashboard: revoke device: %v", err)
		http.Error(w, "could not revoke the device\n", http.StatusInternalServerError)
		return
	}
	if c, err := r.Cookie(cookieName); err == nil && hashToken(c.Value) == gone.Hash {
		http.SetCookie(w, &http.Cookie{Name: cookieName, Value: "", Path: "/", HttpOnly: true, SameSite: http.SameSiteLaxMode, Secure: scheme(r) == "https", MaxAge: -1})
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, back(r), http.StatusSeeOther)
}

// back is where a form's act returns to: the section page it was pressed on, read from the
// Referer, or the home when there is none or it is not one of ours. An act is a POST that
// redirects, so the page the household was reading is the page it keeps reading.
func back(r *http.Request) string {
	if u, err := url.Parse(r.Referer()); err == nil && sections[u.Path].tmpl != "" {
		return u.Path
	}
	return "/"
}

// Quick-connect: a browser that is not trusted asks; a browser that is lets it in. The new device
// shows a six-digit code and the household types it on any trusted device, binding the approval
// to the device in the person's hand, not to "the request that is pending": a stranger asking at
// the same moment has a different code, so nothing can be approved by accident, and no request is
// ever approved without a human on a trusted device acting. The code is a selector, never a
// credential -- the session goes to whoever holds the request's own cookie, so a code read off the
// LAN collects nothing. Nothing here auto-approves, and reaching the form is not authentication:
// it produces, at most, a number on the asker's own screen.
type pending struct {
	code   string    // what the asker shows and the approver types
	secret string    // hash of the asker's cookie: the only thing that collects the approval
	agent  string    // the asker's user agent, the device's label once trusted
	asked  time.Time // the clock the TTL runs on, approved or not
	token  string    // the session token, from approval until the asker collects it
	app    string    // the one app it asks to sign in to, "" for a whole device
	to     string    // that app's authorize, where it goes once let in; "" for the home page
}

// ask opens a request: a code for the screen, a cookie for the collection, a bound on how many
// may wait. Asked from an app's sign-in (window.go), it is for that app alone and goes back to it.
// Called without the lock held.
func (a *app) ask(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.sweep()
	if len(a.pending) >= maxPending {
		http.Error(w, "too many devices are asking right now; try again in a few minutes\n", http.StatusTooManyRequests)
		return
	}
	secret, err := newSecret()
	if err != nil {
		http.Error(w, "could not open a request\n", http.StatusInternalServerError)
		return
	}
	var code string
	for {
		if code, err = newJoinCode(); err != nil {
			http.Error(w, "could not open a request\n", http.StatusInternalServerError)
			return
		}
		if _, taken := a.pending[code]; !taken {
			break
		}
	}
	p := &pending{code: code, secret: hashToken(secret), agent: r.UserAgent(), asked: a.now()}
	if to := r.FormValue("to"); authorizeOf(to) != "" {
		p.app, p.to = authorizeOf(to), to
	}
	a.pending[code] = p
	http.SetCookie(w, &http.Cookie{
		Name: joinCookie, Value: secret, Path: "/join",
		HttpOnly: true, SameSite: http.SameSiteLaxMode, Secure: scheme(r) == "https",
		MaxAge: int(joinTTL / time.Second),
	})
	http.Redirect(w, r, "/join", http.StatusSeeOther)
}

// wait is the asker's page: the code while nobody has approved, the session once somebody has
// (the request is spent on collection), and "ask again" once it has expired. The page refreshes
// itself; no script.
func (a *app) wait(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.sweep()
	var p *pending
	if c, err := r.Cookie(joinCookie); err == nil && c.Value != "" {
		want := hashToken(c.Value)
		for _, q := range a.pending {
			if subtle.ConstantTimeCompare([]byte(q.secret), []byte(want)) == 1 {
				p = q
			}
		}
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	switch {
	case p == nil:
		w.WriteHeader(http.StatusGone)
		_ = page.ExecuteTemplate(w, "join", joinView{Expired: true})
	case p.token != "":
		delete(a.pending, p.code)
		http.SetCookie(w, &http.Cookie{Name: joinCookie, Value: "", Path: "/join", HttpOnly: true, SameSite: http.SameSiteLaxMode, Secure: scheme(r) == "https", MaxAge: -1})
		http.SetCookie(w, &http.Cookie{
			Name: cookieName, Value: p.token, Path: "/",
			HttpOnly: true, SameSite: http.SameSiteLaxMode, Secure: scheme(r) == "https",
			Expires: a.now().Add(365 * 24 * time.Hour),
		})
		http.Redirect(w, r, cmp.Or(p.to, "/"), http.StatusSeeOther)
	default:
		_ = page.ExecuteTemplate(w, "join", joinView{Code: p.code[:3] + " " + p.code[3:]})
	}
}

type joinView struct {
	Code    string
	Expired bool
}

// approve is the trusted device letting one in: the typed code names the request, the device is
// registered now under the asker's agent, and the token waits for the asker to collect it. A
// code nobody is showing is refused by name; a request already approved cannot be approved twice
// (its code is gone with it once collected, and until then it already holds its token).
func (a *app) approve(w http.ResponseWriter, r *http.Request) {
	code := strings.Map(func(c rune) rune {
		if c >= '0' && c <= '9' {
			return c
		}
		return -1
	}, r.FormValue("code"))
	a.mu.Lock()
	defer a.mu.Unlock()
	a.sweep()
	p, ok := a.pending[code]
	if !ok || p.token != "" {
		http.Error(w, "no device is showing that code; check the new device's screen and try again\n", http.StatusNotFound)
		return
	}
	tok, err := newSecret()
	if err != nil {
		http.Error(w, "could not mint a session\n", http.StatusInternalServerError)
		return
	}
	// Nothing is replaced: this request's cookie is the approver's, which keeps its own row, and
	// the device being registered is the asker's -- untrusted by definition, or it would not be
	// at the form.
	if err := a.addDevice(tok, p.agent, "", p.app); err != nil {
		log.Printf("dashboard: register approved device: %v", err)
		http.Error(w, "could not register the device\n", http.StatusInternalServerError)
		return
	}
	p.token = tok
	http.Redirect(w, r, back(r), http.StatusSeeOther)
}

// sweep drops requests past their TTL, approved or not. Called with the lock held.
func (a *app) sweep() {
	for code, p := range a.pending {
		if a.now().Sub(p.asked) > joinTTL {
			delete(a.pending, code)
		}
	}
}

// newJoinCode is six digits: typed by a person on another device, so short and unambiguous;
// a selector among at most maxPending requests, so six is plenty.
func newJoinCode() (string, error) {
	n, err := rand.Int(rand.Reader, big.NewInt(1_000_000))
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%06d", n), nil
}

func hashToken(tok string) string {
	sum := sha256.Sum256([]byte(tok))
	return hex.EncodeToString(sum[:])
}

func newSecret() (string, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

// readState / writeState are the dashboard's own directory on the volume: 0700, files 0600,
// written whole with atomicfile, so a crash mid-write leaves the last good file and a guest stop
// (a power cut to the guest) right after a pairing or an account write does not lose it.
func (a *app) readState(name string, v any) error {
	raw, err := os.ReadFile(filepath.Join(a.statePath, name))
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, v)
}

func (a *app) writeState(name string, v any) error {
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return atomicfile.Write(filepath.Join(a.statePath, name), raw, 0o600, 0o700)
}

// homeAssistant is what the routing table says about Home Assistant on this node: where the
// guest reaches it, and the name the household does.
type homeAssistant struct {
	base string // in-guest, e.g. http://127.0.0.1:8123
	port int
	host string // the bare mDNS name the reverse proxy routes and the page links, e.g. briard-home-assistant.local
	// casaHost is its name under the household's (home-assistant.<flock>.briard.casa), which
	// a page served on that name links instead; "" when the table lists none.
	casaHost string
	app      routes.App // its entry in the table, for the address "On your phone" shows (phone.go)
}

// hostFor is the name a page links Home Assistant by: its casa name when the page itself came
// in on the household's name (and the table lists one), else the bare `.local` one.
func (h *homeAssistant) hostFor(onName bool) string {
	if onName && h.casaHost != "" {
		return h.casaHost
	}
	return h.host
}

// findHomeAssistant reads the table the way the reverse proxy does. nil means not installed (or not
// yet converged), which is a state the page shows rather than an error.
func (a *app) findHomeAssistant() *homeAssistant {
	raw, err := os.ReadFile(a.routesPath)
	if err != nil {
		return nil
	}
	t, err := routes.Parse(raw)
	if err != nil {
		log.Printf("dashboard: routes: %v", err)
		return nil
	}
	for _, s := range t.Apps {
		if s.Name != hass.Name {
			continue
		}
		rt, ok := s.Route(routes.ListenName)
		if !ok || len(s.Hosts) == 0 {
			return nil
		}
		u, err := s.Resolve(rt.To)
		if err != nil {
			return nil
		}
		port, _ := strconv.Atoi(u.Port())
		// The bare alias, which HostNames put in Hosts beside the flock-scoped name: it is what
		// the household types and every other print site shows, so the link matches them. The
		// casa name is the one entry under casa.Zone.
		ha := &homeAssistant{base: u.String(), port: port, host: routes.BareHostName(s.Name), app: s}
		for _, h := range s.Hosts {
			if strings.HasSuffix(h, "."+casa.Zone) {
				ha.casaHost = h
			}
		}
		return ha
	}
	return nil
}

// view is what the pages render: where the home is, and the parts each page is built from. The
// home shows what the household must do now and the rest is a section away: what comes first
// depends on the stage, never on the order features were built. The home page is what needs
// attention, the stage's one act, the steps still owed and a glance at the rest; each section's
// detail is its own page in the sidebar.
type view struct {
	// Stage is where the home is: "choose" before any app, "installing" while one is on its
	// way, "running" once one is. It decides what the home page's one act is.
	Stage string
	// Apps is every app the page has a card for: the catalog's index in its order, then anything
	// installed that the index does not list, each with what the routes table and, for Home
	// Assistant, its own API say about it. InstalledCount is how many are installed. Catalog says
	// whether the host has pushed an index at all: before it has, the page shows what is
	// installed and nothing it could add.
	Apps           []*appView
	InstalledCount int
	Catalog        bool
	// Installing is the app on its way while Stage is "installing".
	Installing *appView
	Devices    []deviceView
	// PhoneSignIns are the phones' sign-ins by a window, and the tries refused (window.go).
	PhoneSignIns []phoneSignInView
	// Casa is the household's name (casa.go).
	Casa *casaView
	// Alerts is the host's alert list (alerts.go), or the banner that its agent is away.
	Alerts *alertsView
	// Backup is the nightly backup (backup.go): where it goes, last night, the key.
	Backup *backupView
	// History is every installed app's history (history.go), read for its own page alone.
	History *historyPageView
	// Steps is what a fresh home still owes: the "finish setting up" list, gone when done.
	Steps stepsView
	// Secure is the household's own https address, offered on a page that came in by a
	// `.local` name or an address while the name resolves with a certificate; "" otherwise.
	Secure string
}

// stepsView is the steps only the household can do: each one line and one act, shown only while
// it is owed.
type stepsView struct {
	// Address: the name is not yet the household's -- offered, refused, expired, its link
	// pending -- or it is and the router blocks it; every state the household's own act moves.
	Address bool
	// Key: the backup's recovery key is nowhere but this machine.
	Key bool
}

func (s stepsView) Any() bool { return s.Address || s.Key }

// Installable is the apps a household can install now: listed with a manifest, not installed.
// Soon is the rest of the list: no manifest yet, a wish instead of a button.
func (v view) Installable() []*appView {
	return v.pick(func(a *appView) bool { return a.Available && !a.Installed })
}
func (v view) Soon() []*appView { return v.pick(func(a *appView) bool { return !a.Available }) }

// HomeApps are the home page's list: every installed app and every app on its way in, one row
// each -- an install is a row that turns into a running app, never a card of its own.
func (v view) HomeApps() []*appView {
	return v.pick(func(a *appView) bool { return a.Installed || a.Install != nil && a.Install.Running })
}

// AppsTitle names the list for what is in it.
func (v view) AppsTitle() string {
	switch {
	case v.Installing == nil:
		return "Apps running"
	case v.InstalledCount == 0:
		return "Installing apps"
	}
	return "Apps running and installing"
}

// AppsMoving says a row of the list is changing on its own -- an install or an update on its
// way, Home Assistant starting -- so the list refreshes itself until it is not.
func (v view) AppsMoving() bool {
	return len(v.pick(func(a *appView) bool {
		return a.Install != nil && a.Install.Running || a.Installed && a.HA != nil && !a.HA.Running
	})) > 0
}

// suggestedMax is how many apps the home page suggests: a few, the rest a section away.
const suggestedMax = 3

// Suggested are the apps the home page offers to install: Files first while it is not
// installed, then the catalog's order -- never one already on its way.
func (v view) Suggested() []*appView {
	s := v.pick(func(a *appView) bool { return a.Available && !a.Installed && !(a.Install != nil && a.Install.Running) })
	slices.SortStableFunc(s, func(x, y *appView) int {
		switch {
		case x.Name == files.Name && y.Name != files.Name:
			return -1
		case y.Name == files.Name && x.Name != files.Name:
			return 1
		}
		return 0
	})
	if len(s) > suggestedMax {
		s = s[:suggestedMax]
	}
	return s
}

func (v view) pick(keep func(*appView) bool) []*appView {
	var out []*appView
	for _, a := range v.Apps {
		if keep(a) {
			out = append(out, a)
		}
	}
	return out
}

// Heading and Status are the home page's first line: where the home is, in a word and a sentence.
func (v view) Heading() string {
	switch v.Stage {
	case "choose":
		return "Welcome"
	case "installing":
		return "Setting up"
	}
	return "Home"
}

func (v view) Status() string {
	switch {
	case v.Alerts != nil && v.Alerts.Unreachable != "":
		return "Briard is not answering · last heard from " + v.Alerts.Unreachable
	case v.Stage == "choose":
		return "Briard is installed and running. Nothing else is, yet."
	case v.Stage == "installing":
		return "Your apps are on their way."
	case v.Alerts != nil && len(v.Alerts.Attention) == 1:
		return "One thing needs your attention."
	case v.Alerts != nil && len(v.Alerts.Attention) > 1:
		return fmt.Sprintf("%d things need your attention.", len(v.Alerts.Attention))
	}
	for _, app := range v.Apps {
		if app.HA != nil && !app.HA.Running {
			return app.Title + " is starting."
		}
	}
	if v.Steps.Any() {
		return "Everything is running. The rest is only yours to do."
	}
	return "Everything is running."
}

// appView is one app on the page: what the catalog's index says of it (catalog.go), and what
// this machine does.
type appView struct {
	// Name is the catalog slug, the key. Title, Functionality, Description and Homepage are
	// the index's words; Icon its mark as a data URI (verified by the host; "" for none).
	Name, Title, Functionality, Description, Homepage string
	Icon                                              template.URL
	// Available: the catalog has a manifest for it, so this machine can install it. Wished: the
	// household asked for it while it had none.
	Available, Wished bool
	Installed         bool    // the routes table lists it
	Opens             bool    // the household is signed into it from here, by the reverse proxy (gate.go) or by the provider (oidc.go)
	NeedsHTTPS        bool    // it runs only over https and the casa name is not ready: Open says so (gate.go)
	Phone             bool    // a client on a phone signs in to it with what "On your phone" shows (phone.go)
	Preselected       bool    // the first run's chooser ticks it: the apps most homes start with
	HA                *haView // Home Assistant's own states, on its card alone
	// Running is the version this machine runs (the host's word, "" when it has none); Offer the
	// version the catalog offers as an update ("" for none), never taken until the household
	// presses Update. Offer equal to Running is a revision of how Briard runs that version.
	Running, Offer string
	// Install is an install or an update the household asked for from this page, while it runs
	// or after it failed.
	Install *installView
	// Here says the card is on the app's own page (its fragment asks with &here), which it
	// then need not link to.
	Here bool
	// Kept is what an uninstall kept of it, on the Apps page's Available card (uninstall.go).
	Kept *keptView
}

// deviceView is one row of the trusted-device list: a label a person can tell apart, when it
// was added, and whether it is the browser looking at the page.
type deviceView struct {
	ID, Label, Agent string
	Added            string
	This             bool
	Only             string // the app an app's session opens, by title; "" for a whole device
}

// deviceLabel is the browser and the OS, read off the user agent the device registered with --
// enough to tell the lost laptop from the phone in hand, never a fingerprint. Unknown shapes
// keep the raw agent, which the row shows on hover anyway.
func deviceLabel(ua string) string {
	pick := func(pairs ...string) string {
		for i := 0; i+1 < len(pairs); i += 2 {
			if strings.Contains(ua, pairs[i]) {
				return pairs[i+1]
			}
		}
		return ""
	}
	browser := pick("Firefox", "Firefox", "Edg", "Edge", "OPR", "Opera", "SamsungBrowser", "Samsung Internet", "Chrome", "Chrome", "Safari", "Safari", "curl", "curl")
	os := pick("Windows", "Windows", "Android", "Android", "iPhone", "iPhone", "iPad", "iPad", "Mac OS", "Mac", "CrOS", "ChromeOS", "Linux", "Linux")
	switch {
	case browser != "" && os != "":
		return browser + " on " + os
	case browser != "":
		return browser
	case os != "":
		return os
	case ua == "":
		return "Unknown device"
	}
	return ua
}

type haView struct {
	Host      string
	URL       string
	Reachable bool // answers HTTP
	Running   bool // HA's own RUNNING state -- the boundary an action may be taken on
	Onboarded bool // every onboarding step done
}

// render is one of the sidebar's pages, by template name, over the one view.
func (a *app) render(w http.ResponseWriter, r *http.Request, self device, name string) {
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	v := a.view(ctx, r, self)
	if name == "backup" && v.Backup != nil && r.URL.Query().Has("list") {
		bc := a.backupsCard(r.Context())
		v.Backup.Backups = &bc
	}
	if name == "backup" {
		a.sayRunEnded(v.Backup) // said on this page, once
	}
	if name == "apps" {
		a.readKept(v.Installable())
	}
	if name == "history" {
		hctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
		defer cancel()
		hp := a.historyPage(hctx, v.Apps)
		v.History = &hp
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := page.ExecuteTemplate(w, name, v); err != nil {
		log.Printf("dashboard: render %s: %v", name, err)
	}
}

func (a *app) view(ctx context.Context, r *http.Request, self device) view {
	v := view{}
	var reg registry
	if err := a.readState(devicesFile, &reg); err == nil {
		for _, d := range reg.Devices {
			dv := deviceView{ID: d.ID, Label: deviceLabel(d.Agent), Agent: d.Agent, Added: d.Created.In(zone()).Format("2 Jan 2006"), This: d.ID == self.ID}
			if d.App != "" {
				dv.Only = a.appTitle(d.App)
			}
			v.Devices = append(v.Devices, dv)
		}
	}
	v.PhoneSignIns = a.phoneSignIns(reg)
	routed := a.installedApps()
	v.Casa = a.casaState()
	if v.Casa != nil {
		// "Not now" is the home page's alone (its fragment asks with ?home): the Secure access
		// page offers the name throughout, so there is nothing there to put off.
		v.Casa.OnHome = r.URL.Path == "/" || r.URL.Query().Has("home")
		v.Casa.Host = hostOf(r)
	}
	// The page's apps are named the way the page itself was reached (hop.go, onName): under
	// the household's name on the name, by `.local` otherwise. A page reached by `.local` or an
	// address while the name resolves with a certificate is offered the name.
	byName := onName(r, v.Casa)
	if c := v.Casa; !byName && c.Ready() {
		v.Secure = "https://" + c.Name
	}
	var ha *haView
	if h := a.findHomeAssistant(); h != nil {
		host := h.hostFor(byName)
		ha = &haView{Host: host, URL: scheme(r) + "://" + host + "/"}
		if steps, err := hass.OnboardingSteps(ctx, h.base); err == nil {
			ha.Reachable = true
			ha.Onboarded = steps.Done()
			if _, access, err := hass.SystemAccess(ctx, a.exec(), h.port); err == nil {
				if st, err := hass.CoreState(ctx, h.base, access); err == nil {
					ha.Running = st == "RUNNING"
				}
			}
		}
	}
	// The cards: the index in its order, then anything installed that it does not list -- an
	// app installed before the index was read, or by hand -- under the slug made readable.
	var cards []*appView
	if c := a.catalogState(); c != nil {
		v.Catalog = true
		for _, ca := range c.Apps {
			av := &appView{Name: ca.Name, Title: ca.Title, Functionality: ca.Functionality, Description: ca.Description,
				Homepage: ca.Homepage, Icon: icon(ca.Icon), Available: ca.Available, Wished: ca.Wished, Installed: routed[ca.Name],
				Running: ca.Running}
			if ca.Update && av.Installed {
				av.Offer = cmp.Or(ca.Offer, ca.Version)
			}
			cards = append(cards, av)
		}
	}
	for _, name := range routedNames(a.routesPath) {
		if !slices.ContainsFunc(cards, func(av *appView) bool { return av.Name == name }) {
			cards = append(cards, &appView{Name: name, Title: dashboard.TitleOf(name), Available: true, Installed: true})
		}
	}
	gated := gatedApps(a.routesPath)
	var waiting []string
	for _, av := range cards {
		if av.Name == hass.Name {
			av.HA = ha
		}
		_, av.Opens = gated[av.Name]
		if appEntries[av.Name].oidc != nil {
			_, av.Opens = routedApp(a.routesPath, av.Name)
		}
		// Home Assistant's once it has an owner to sign in as: it is not gated, it signs in itself.
		phone := appEntries[av.Name].clients != nil
		// An app that runs only over https opens nowhere until the casa name is ready, on a phone too.
		av.NeedsHTTPS = av.Opens && appEntries[av.Name].https && !a.casaCertified()
		av.Phone = phone && !av.NeedsHTTPS && (av.Opens || av.HA != nil && av.HA.Reachable && av.HA.Onboarded)
		av.Preselected = av.Name == hass.Name || av.Name == files.Name
		av.Install = a.installState(av.Name, av.Installed, av.Offer != "")
		if av.Install != nil && av.Install.Updated {
			av.Offer = "" // taken; the host's next push says so too
		}
		switch {
		case av.Install != nil && av.Install.Running && av.Install.Waiting:
			// Behind another app of the same act: named on that one's card.
			waiting = append(waiting, av.Title)
		case av.Install != nil && av.Install.Running && !av.Install.Update:
			// An update is not the home being set up: the app's own card says it is updating.
			v.Installing = av
		}
		if av.Installed {
			v.InstalledCount++
		}
		v.Apps = append(v.Apps, av)
	}
	if v.Installing != nil {
		v.Installing.Install.Next = strings.Join(waiting, ", ")
	}
	switch {
	case v.Installing != nil:
		v.Stage = "installing"
	case v.InstalledCount > 0:
		v.Stage = "running"
	default:
		v.Stage = "choose"
	}
	v.Alerts = a.alertsState()
	v.Backup = a.backupState()
	v.Steps.Address = v.Casa != nil && !v.Casa.Skipped && (v.Casa.State != casa.ClaimRegistered || v.Casa.Resolves == dashboard.CasaBlocked)
	v.Steps.Key = v.Backup != nil && v.Backup.Key != "" && !v.Backup.KeySaved
	return v
}

// openHomeAssistant is the button. By HA's own onboarding state:
//   - user step not done: create the first user from the user's record (account.go), mark
//     analytics done with the control channel's token (the user's code is single-use and
//     belongs to the browser), and send the browser to HA's onboarding page with that code --
//     it resumes at the location step, then discovered devices, then logs in;
//   - user step done: mint a login for HA's owner through the in-HA integration and send the
//     browser to HA's own auth callback -- its front page once onboarding is done, the
//     onboarding page (which resumes) while it is not. Minted at click time, so the code's ten
//     minutes are never in play. Every trusted device is the owner: the unit is the device, not
//     the person.
//
// The first open refuses while HA is not RUNNING: a Home Assistant serving HTTP is not yet one
// that will act on a user step, and the code it returned would be for a user in a store that is
// still loading. The mint needs only the auth manager and refuses on its own.
func (a *app) openHomeAssistant(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	ha := a.findHomeAssistant()
	if ha == nil {
		http.Error(w, "Home Assistant is not installed on this machine\n", http.StatusNotFound)
		return
	}
	origin := scheme(r) + "://" + ha.hostFor(onName(r, a.casaState()))
	steps, err := hass.OnboardingSteps(ctx, ha.base)
	if err != nil {
		http.Error(w, "Home Assistant is not answering yet; try again in a moment\n", http.StatusServiceUnavailable)
		return
	}
	_, access, err := hass.SystemAccess(ctx, a.exec(), ha.port)
	if err != nil {
		http.Error(w, "Home Assistant's control channel is not up yet; try again in a moment\n", http.StatusServiceUnavailable)
		return
	}
	if steps[hass.StepUser] {
		a.openAsOwner(ctx, w, r, ha, origin, access, steps.Done())
		return
	}
	if st, err := hass.CoreState(ctx, ha.base, access); err != nil || st != "RUNNING" {
		http.Error(w, "Home Assistant is still starting; try again in a moment\n", http.StatusConflict)
		return
	}
	acct, err := a.account()
	if err != nil {
		http.Error(w, "Home Assistant's first user is made from your Briard profile, which is not written yet; run `briard open` on the machine\n", http.StatusConflict)
		return
	}
	pw, err := passphrase(4)
	if err != nil {
		http.Error(w, "could not generate a password\n", http.StatusInternalServerError)
		return
	}
	u := hass.NewUser{
		Name: acct.Name, Username: acct.Username, Password: pw,
		ClientID: hass.ClientID(origin), Language: acct.Language,
	}
	code, err := hass.CreateUser(ctx, ha.base, u)
	if err != nil {
		log.Printf("dashboard: user step: %v", err)
		http.Error(w, "Home Assistant refused the first user; it may already be set up\n", http.StatusBadGateway)
		return
	}
	// The password is four words the companion app signs in with, from "On your phone"; every
	// later open is minted, so no browser depends on it. The integration keeps it, in Home
	// Assistant's own storage, and shows it only while it still signs in. Not fatal: the dialog
	// then offers a new one.
	if _, err := hass.SetPhonePassword(ctx, ha.base, access, pw); err != nil {
		log.Printf("dashboard: keep the companion app's password: %v (On your phone offers a new one)", err)
	}
	if err := hass.MarkAnalytics(ctx, ha.base, access); err != nil {
		// Not fatal: HA then shows its analytics page, whose toggles default to off.
		log.Printf("dashboard: analytics step: %v (HA will ask; the defaults are off)", err)
	}
	http.Redirect(w, r, hass.OnboardingURL(origin, code), http.StatusSeeOther)
}

// openAsOwner is every open after the first: a code minted for HA's owner, and HA's own callback.
// A refusal is surfaced, with the plain address as the way in: the minter mints for the owner and
// nobody else, so with no owner (it can be deleted) the household logs in by hand, and a Home
// Assistant our integration did not load on gets its own login screen.
func (a *app) openAsOwner(ctx context.Context, w http.ResponseWriter, r *http.Request, ha *homeAssistant, origin, access string, done bool) {
	landing := origin + "/onboarding.html"
	if done {
		landing = origin + "/"
	}
	code, err := hass.MintLogin(ctx, ha.base, access, hass.ClientID(origin))
	switch {
	case errors.Is(err, hass.ErrNoOwner):
		http.Error(w, "Home Assistant has no owner account to log you in as; open "+landing+" and log in with a password\n", http.StatusConflict)
		return
	case errors.Is(err, hass.ErrNoMinter):
		http.Error(w, "this Home Assistant is not running the briard integration; open "+landing+" and log in with a password\n", http.StatusBadGateway)
		return
	case err != nil:
		log.Printf("dashboard: mint login: %v", err)
		http.Error(w, "Home Assistant did not issue a login; open "+landing+" and log in with a password\n", http.StatusBadGateway)
		return
	}
	if done {
		http.Redirect(w, r, hass.LoginURL(origin, code), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, hass.OnboardingURL(origin, code), http.StatusSeeOther)
}

// scheme is how the browser reached us: the reverse proxy terminates TLS and says so on its
// forward to the dashboard, and to the dashboard alone.
func scheme(r *http.Request) string {
	if r.Header.Get("X-Forwarded-Proto") == "https" {
		return "https"
	}
	return "http"
}

// newPassword is a password briard generates and forgets -- the one that replaces Mealie's shipped
// password (agent/mealie): 20 characters from a set with no look-alikes. Nothing signs in with it;
// the household sets its own inside the app.
func newPassword() (string, error) {
	const alphabet = "abcdefghjkmnpqrstuvwxyz23456789"
	var b [20]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	for i := range b {
		b[i] = alphabet[int(b[i])%len(alphabet)]
	}
	return string(b[:]), nil
}

// fileExec is the hass.Executor the dashboard hands the control-channel exchange: it can read
// files and nothing else, and the one file that path reads is mapped to -hass-token.
type fileExec struct{ token string }

func (a *app) exec() hass.Executor { return fileExec{token: a.tokenPath} }

func (e fileExec) ReadFile(path string) ([]byte, error) {
	if path == hass.TokenPath {
		path = e.token
	}
	return os.ReadFile(path)
}

func (fileExec) WriteFile(string, []byte) error {
	return errors.New("dashboard: does not write files through the executor")
}

func (fileExec) Run(context.Context, string, ...string) ([]byte, error) {
	return nil, errors.New("dashboard: does not run commands")
}

func (fileExec) Stat(string) (fs.FileInfo, error) {
	return nil, errors.New("dashboard: does not look at files beyond reading them")
}

func (fileExec) ListDir(string) ([]string, error) {
	return nil, errors.New("dashboard: does not list directories")
}

// Offering says the card offers the update: there is one, and it is not already under way.
func (av *appView) Offering() bool {
	return av.Offer != "" && (av.Install == nil || !av.Install.Running)
}

// OfferKeepsVersion says the offer keeps the version the app runs, and moves something under it
// (`2026.12.1 · Matter update`), which the offer already names: the card need not say the version
// twice.
func (av *appView) OfferKeepsVersion() bool {
	return av.Running != "" && strings.HasPrefix(av.Offer, av.Running+manifest.NoteSep)
}
