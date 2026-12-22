package main

// The gate's dashboard half (reverse-proxy/gate.go is the reverse proxy's). A gated app -- Files,
// Mealie, Navidrome, FreshRSS -- has no login of its own; the household reaches it with this
// dashboard's session, carried to the app's own name the way the hop carries it between the
// dashboard's names:
//
//   - GET /open/<app>, on a browser this dashboard trusts, mints a one-time code for the device's
//     own token and sends the browser to the app's name with it; an untrusted browser gets the
//     ordinary refusal, with the address kept.
//   - The reverse proxy redeems the code at /gate/redeem and sets the token as the app name's
//     cookie, then asks /gate/check whether a token still stands for the app before it signs
//     anyone in. That question precedes every way in (an open, an address typed, a page left
//     open), so it is where an app is made ready for the user (Mealie's first account, agent/mealie).
//
// Both answers are the reverse proxy's alone, over loopback: it never forwards /gate/ from a
// browser, and refusing a request that came through it (it always says the scheme) is the second
// guard.

import (
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"

	"briard.io/shared/casa"
	"briard.io/shared/routes"
)

// gateHopParam carries the code to the app's name; the reverse proxy's name for it.
const gateHopParam = "briard_hop"

// gatedApps is every app the routing table gates, by name.
func gatedApps(routesPath string) map[string]routes.App {
	raw, err := os.ReadFile(routesPath)
	if err != nil {
		return nil
	}
	t, err := routes.Parse(raw)
	if err != nil {
		log.Printf("dashboard: routes: %v", err)
		return nil
	}
	out := map[string]routes.App{}
	for _, s := range t.Apps {
		if _, ok := s.Route(routes.ListenName); ok && s.Gated() && len(s.Hosts) > 0 {
			out[s.Name] = s
		}
	}
	return out
}

// needsHTTPS is the dialog of an app that runs only over https on a node without a casa name
// ready: Registered says the household has one, waiting on its certificate or its check.
type needsHTTPS struct {
	Name, Title string
	Registered  bool
}

// sayNeedsHTTPS answers for an app that runs only over https on a node whose casa name is not
// ready, and says whether it did: the dialog says why, and leads to Secure access (a page of its
// own without a script).
func (a *app) sayNeedsHTTPS(w http.ResponseWriter, r *http.Request, name string) bool {
	if !appEntries[name].https || a.casaCertified() {
		return false
	}
	tmpl := "needs-https-page"
	if r.Header.Get("HX-Request") == "true" {
		tmpl = "needs-https-dialog"
	}
	v := needsHTTPS{Name: name, Title: a.appTitle(name), Registered: a.hostCasa().State == casa.ClaimRegistered}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if err := page.ExecuteTemplate(w, tmpl, v); err != nil {
		log.Printf("dashboard: render %s: %v", tmpl, err)
	}
	return true
}

// openGated sends a trusted browser to a gated app, signed in.
func (a *app) openGated(w http.ResponseWriter, r *http.Request, name string) {
	s, ok := gatedApps(a.routesPath)[name]
	if !ok {
		http.NotFound(w, r)
		return
	}
	if a.sayNeedsHTTPS(w, r, name) {
		return
	}
	scheme, host := a.nameFor(r, s)
	to := r.URL.Query().Get("to")
	if !strings.HasPrefix(to, "/") || strings.HasPrefix(to, "//") {
		to = "/"
	}
	u, err := url.Parse(scheme + "://" + host + to)
	if err != nil {
		http.Error(w, "that address is not one this app answers\n", http.StatusBadRequest)
		return
	}
	code, err := newSecret()
	if err != nil {
		http.Error(w, "could not open the app\n", http.StatusInternalServerError)
		return
	}
	a.mu.Lock()
	a.sweepHops()
	a.hops[code] = hop{token: sessionToken(r), at: a.now()}
	a.mu.Unlock()
	q := u.Query()
	q.Set(gateHopParam, code)
	u.RawQuery = q.Encode()
	http.Redirect(w, r, u.String(), http.StatusSeeOther)
}

// viaProxy says a request came through the reverse proxy, which names the scheme on everything it
// forwards here; the reverse proxy's own loopback questions name none.
func viaProxy(r *http.Request) bool { return r.Header.Get("X-Forwarded-Proto") != "" }

// gateRedeem trades a code openGated minted for the token it was minted for, once.
func (a *app) gateRedeem(w http.ResponseWriter, r *http.Request) {
	if viaProxy(r) {
		http.NotFound(w, r)
		return
	}
	code := r.FormValue("code")
	a.mu.Lock()
	a.sweepHops()
	h, ok := a.hops[code]
	delete(a.hops, code)
	a.mu.Unlock()
	if code == "" || !ok {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	fmt.Fprint(w, h.token)
}

// gateCheck says whether a session token is still a trusted device's, or that app's own session,
// and whose, for the app the reverse proxy names: 200 with the username the reverse proxy signs
// into the app, which the app's own accounts say (userIn, apps.go); 401 not a trusted device; 409
// a trusted device with no record, which only an open writes and an app's first account takes its
// name from; 503 an app still starting, one with no account of the user's to open, or one this
// dashboard has no sign-in for.
func (a *app) gateCheck(w http.ResponseWriter, r *http.Request) {
	if viaProxy(r) {
		http.NotFound(w, r)
		return
	}
	// A whole device's session opens every app; one app's session (copy.go) opens that app alone.
	app := r.URL.Query().Get("app")
	if _, ok := a.deviceOf(r.Header.Get("X-Briard-Session"), app); !ok {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	if _, err := a.account(); err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	user, err := a.userIn(r.Context(), app)
	if err != nil {
		log.Printf("dashboard: find the user's account in %s: %v", app, err)
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	fmt.Fprint(w, user)
}

// nameFor is the one of an app's names a browser on this page is sent to, and its scheme: the
// name the browser was on when it is one of the app's own; else the one that matches how this
// page was reached -- the household's name on its name, the alias otherwise. An app that runs
// only over https is sent to the household's name wherever the page is.
func (a *app) nameFor(r *http.Request, s routes.App) (scheme, host string) {
	host = routes.Normalise(r.URL.Query().Get("host"))
	https := appEntries[s.Name].https
	if https || !slices.ContainsFunc(s.Hosts, func(h string) bool { return routes.Normalise(h) == host }) {
		host = routes.BareHostName(s.Name)
		if https || onName(r, a.casaState()) {
			for _, h := range s.Hosts {
				if strings.HasSuffix(h, "."+casa.Zone) {
					host = h
				}
			}
		}
	}
	scheme = "http"
	if strings.HasSuffix(host, "."+casa.Zone) {
		scheme = a.casaScheme()
	}
	return scheme, host
}
