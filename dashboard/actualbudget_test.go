package main

import (
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"briard.io/agent/actualbudget"
	"briard.io/shared/casa"
	"briard.io/shared/dashboard"
	"briard.io/shared/routes"
)

// actualRig is the dashboard rig with Actual Budget in its routing table, gated by header, and a
// casa name the test sets.
func actualRig(t *testing.T) *rig {
	r := newRig(t)
	r.app.casaPath = filepath.Join(r.dir, "casa.json")
	raw, _ := os.ReadFile(filepath.Join(r.dir, "routes.json"))
	var tbl routes.Table
	must(t, json.Unmarshal(raw, &tbl))
	tbl.Apps = append(tbl.Apps, routes.App{
		Name: actualbudget.Name, Hosts: routes.HostNames("brave-elf", actualbudget.Name), Address: "10.12.7.3",
		Health: "http://:5006/health", Routes: []routes.Route{{Listen: routes.ListenName, To: "http://:5006"}},
		Gate: filepath.Join(r.dir, ".server-password"), GateHeader: actualbudget.PasswordHeader,
	})
	raw, _ = json.Marshal(tbl)
	must(t, os.WriteFile(filepath.Join(r.dir, "routes.json"), raw, 0o644))
	return r
}

// openActual is the card's Open: as htmx asks for it, or as a page without a script.
func openActual(t *testing.T, r *rig, c *http.Cookie, htmx bool) (*http.Response, string) {
	t.Helper()
	req, _ := http.NewRequest("GET", r.srv.URL+"/open/"+actualbudget.Name, nil)
	req.AddCookie(c)
	if htmx {
		req.Header.Set("HX-Request", "true")
	}
	resp, err := noRedirect.Do(req)
	must(t, err)
	return resp, bodyOf(t, resp)
}

// Actual Budget runs only over https. With no casa name ready its Open goes nowhere: the card asks
// for a dialog that says why and leads to Secure access (a page without a script), and no phone
// is shown it. With one ready it opens on the casa name over https, from wherever the page is and
// whatever name the gate was asked on, and the phone is shown it.
func TestActualBudgetOpensOnlyOnTheCasaName(t *testing.T) {
	r := actualRig(t)
	c := r.trust()
	_, apps := get(t, r, "/apps", c)
	if !strings.Contains(apps, `href="/open/actual-budget" hx-get="/open/actual-budget" hx-target="body" hx-swap="beforeend">`) {
		t.Fatalf("the card's Open does not ask for the dialog:\n%s", apps)
	}
	if strings.Contains(apps, `action="/phone/actual-budget"`) {
		t.Error("a phone is shown an app that cannot open")
	}
	resp, dialog := openActual(t, r, c, true)
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(dialog, "<dialog") || !strings.Contains(dialog, `href="/secure"`) || !strings.Contains(dialog, "Register a free .casa address") {
		t.Fatalf("Open with no casa name = %d:\n%s", resp.StatusCode, dialog)
	}
	resp, page := openActual(t, r, c, false)
	if resp.StatusCode != http.StatusOK || strings.Contains(page, "<dialog") || !strings.Contains(page, `href="/secure"`) {
		t.Fatalf("Open without a script = %d:\n%s", resp.StatusCode, page)
	}
	// Registered, its certificate not yet in place: the name is the household's, waiting.
	r.hostSays(t, dashboard.Casa{State: casa.ClaimRegistered, Name: hopName, Resolves: dashboard.CasaResolves})
	if _, dialog := openActual(t, r, c, true); !strings.Contains(dialog, "once it is ready") || strings.Contains(dialog, "Register") {
		t.Errorf("Open with a name not yet ready:\n%s", dialog)
	}

	r.hostSays(t, dashboard.Casa{State: casa.ClaimRegistered, Name: hopName, Resolves: dashboard.CasaResolves, CertUntil: time.Now().Add(time.Hour)})
	resp = r.on(routes.BareFlockHostName, "/open/actual-budget?host=briard-actual-budget.local&to=/budget", c)
	loc, _ := url.Parse(resp.Header.Get("Location"))
	if resp.StatusCode != http.StatusSeeOther || loc.Scheme != "https" || loc.Host != "actual-budget."+hopName || loc.Path != "/budget" || loc.Query().Get(gateHopParam) == "" {
		t.Fatalf("Open with the name ready = %d %q, want https://actual-budget.%s/budget with a code", resp.StatusCode, loc, hopName)
	}
	_, apps = get(t, r, "/apps", c)
	if !strings.Contains(apps, `href="/open/actual-budget" target="_blank"`) || !strings.Contains(apps, `action="/phone/actual-budget"`) {
		t.Errorf("with the name ready the card does not open it in a new tab, or shows no phone:\n%s", apps)
	}
}
