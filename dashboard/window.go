package main

// The phone's sign-in window: how a client app on a phone signs in by the provider (oidc.go) with
// nothing typed and no session. The app opens the provider's authorize address in whichever
// browser it likes, which is rarely one this dashboard trusts and may share no cookies with the
// one that opened anything else. So what is trusted is an act and not a browser: opening the copy
// page's QR code (copy.go), which only a signed-in person can draw, arms a window for that page's
// app and the address that opened it. An authorize for that app from that address signs the
// person in.
//
//   - The address is required. A device that asks over and over for a window to open finds none,
//     because the one that opens is not for its address.
//   - One sign-in closes it, and ends the copy page with it, so a page reloaded later on the
//     phone arms nothing. Opening the page again before that starts the window again, for the
//     address that opened it last.
//   - Tries that found no window are counted, per app and address, and past maxTries in triesFor
//     that address has no window for that app. It is for the one case the address does not
//     answer: a household reached through a tunnel of its own, where everyone outside has the
//     tunnel's address. The limit is per address so that one device on the home's network cannot
//     shut the household's own phones out.
//   - Both are shown on Trusted devices: each sign-in by a window, kept with the registry, and
//     the tries that were refused, this process's.
//
// With no window, quick-connect is the way in (main.go), for that app alone and back to the
// sign-in it left.
//
// The address is the one the reverse proxy saw. It strips the header a client brings and sets its
// own; with none, nothing is armed and nothing is signed in.

import (
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	// windowFor is how long a window stays open: to install the app and paste the address.
	windowFor = 10 * time.Minute
	// maxTries with no window in triesFor is all an address has for an app.
	maxTries = 5
	triesFor = time.Hour
	// keptTries bounds the tries kept, across apps and addresses; the oldest go first.
	keptTries = 256
	// keptSignIns bounds the sign-ins kept in the registry.
	keptSignIns = 20
)

// signIn is one sign-in by a window, in the registry: the app, the browser the app opened, and
// when.
type signIn struct {
	App   string    `json:"app"`
	Agent string    `json:"agent,omitempty"`
	At    time.Time `json:"at"`
}

// try is one authorize that found no session and no window.
type try struct {
	app, addr string
	at        time.Time
}

// clientAddr is the address the reverse proxy saw a request come from, "" for a request that did
// not come through it.
func clientAddr(r *http.Request) string { return r.Header.Get("X-Forwarded-For") }

// arm opens the window of a copy page, for the address that opened the page. Called with copyMu
// held, for a page whose app signs its phone's client in by the provider.
func (a *app) arm(tok, addr string) {
	p := a.copyPages[tok]
	p.from, p.armed = addr, a.now().Add(windowFor)
	a.copyPages[tok] = p
}

// window says whether app's window is open for addr, and closes it when `spend` is set.
func (a *app) window(app, addr string, spend bool) bool {
	if addr == "" || a.triesOf(app, addr) >= maxTries {
		return false
	}
	a.copyMu.Lock()
	defer a.copyMu.Unlock()
	for tok, p := range a.copyPages {
		if p.app == app && p.from == addr && a.now().Before(p.armed) {
			if spend {
				delete(a.copyPages, tok)
			}
			return true
		}
	}
	return false
}

// triesOf counts an address's tries for an app in triesFor.
func (a *app) triesOf(app, addr string) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	n := 0
	for _, t := range a.tries {
		if t.app == app && t.addr == addr && a.now().Sub(t.at) < triesFor {
			n++
		}
	}
	return n
}

// refuseSignIn answers an authorize with no session and no window: the try is counted, and the
// page offers quick-connect, which comes back to this same authorize.
func (a *app) refuseSignIn(w http.ResponseWriter, r *http.Request, app string) {
	a.mu.Lock()
	a.tries = append(a.tries, try{app: app, addr: clientAddr(r), at: a.now()})
	if over := len(a.tries) - keptTries; over > 0 {
		a.tries = append([]try(nil), a.tries[over:]...)
	}
	a.mu.Unlock()
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusUnauthorized)
	_ = page.ExecuteTemplate(w, "refused", refusedView{App: a.appTitle(app), To: r.URL.RequestURI()})
}

// refusedView is the refusal's page: for an app's sign-in, the app and the address quick-connect
// comes back to; nothing for the dashboard's own.
type refusedView struct{ App, To string }

// keepSignIn records a sign-in by a window.
func (a *app) keepSignIn(app, agent string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	var reg registry
	if err := a.readState(devicesFile, &reg); err != nil {
		return err
	}
	reg.SignIns = append(reg.SignIns, signIn{App: app, Agent: agent, At: a.now()})
	if over := len(reg.SignIns) - keptSignIns; over > 0 {
		reg.SignIns = reg.SignIns[over:]
	}
	return a.writeState(devicesFile, reg)
}

// authorizeOf is the app whose authorize a local address is, "" for any other address: the one
// place quick-connect comes back to other than the dashboard's home.
func authorizeOf(to string) string {
	u, err := url.Parse(to)
	if err != nil || u.IsAbs() || u.Host != "" {
		return ""
	}
	name, endpoint, _ := strings.Cut(strings.TrimPrefix(u.Path, oidcPath), "/")
	if !strings.HasPrefix(to, oidcPath) || endpoint != "authorize" || appEntries[name].oidc == nil {
		return ""
	}
	return name
}

// phoneSignInView is one row of Trusted devices' list of phone sign-ins: a sign-in by a window,
// or an address's refused tries for an app (Refused, how many).
type phoneSignInView struct {
	App, What, When string
	Refused         int
}

// phoneSignIns is that list: the refused tries of the last triesFor, then the sign-ins, each
// newest first. Called without the lock held.
func (a *app) phoneSignIns(reg registry) []phoneSignInView {
	var out []phoneSignInView
	a.mu.Lock()
	seen := map[[2]string]int{}
	for i := len(a.tries) - 1; i >= 0; i-- {
		t := a.tries[i]
		if a.now().Sub(t.at) >= triesFor {
			break
		}
		k := [2]string{t.app, t.addr}
		at, ok := seen[k]
		if !ok {
			at = len(out)
			seen[k] = at
			out = append(out, phoneSignInView{App: a.appTitle(t.app), What: t.addr, When: t.at.In(zone()).Format("2 Jan 15:04")})
		}
		out[at].Refused++
	}
	a.mu.Unlock()
	for i := len(reg.SignIns) - 1; i >= 0; i-- {
		s := reg.SignIns[i]
		out = append(out, phoneSignInView{App: a.appTitle(s.App), What: deviceLabel(s.Agent), When: s.At.In(zone()).Format("2 Jan 15:04")})
	}
	return out
}
