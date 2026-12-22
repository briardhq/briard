package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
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

// actualRig is the dashboard rig with Actual Budget in its routing table, up, with the boot's
// secret for its client and a casa name the test sets. told is the last row the dashboard wrote.
func actualRig(t *testing.T) (r *rig, told *string) {
	r = newRig(t)
	r.app.casaPath = filepath.Join(r.dir, "casa.json")
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	t.Cleanup(srv.Close)
	u, _ := url.Parse(srv.URL)
	raw, _ := os.ReadFile(filepath.Join(r.dir, "routes.json"))
	var tbl routes.Table
	must(t, json.Unmarshal(raw, &tbl))
	tbl.Apps = append(tbl.Apps, routes.App{
		Name: actualbudget.Name, Hosts: routes.HostNames("brave-elf", actualbudget.Name), Address: u.Hostname(),
		Health: "http://:" + u.Port() + "/health", Routes: []routes.Route{{Listen: routes.ListenName, To: "http://:" + u.Port()}},
	})
	raw, _ = json.Marshal(tbl)
	must(t, os.WriteFile(filepath.Join(r.dir, "routes.json"), raw, 0o644))
	told = new(string)
	r.app.appExec[actualbudget.Name] = func(_ context.Context, stdin string, _ ...string) ([]byte, error) {
		*told = stdin
		return []byte(`{"owner":""}`), nil
	}
	secret := filepath.Join(r.dir, "actual-secret")
	must(t, os.WriteFile(secret, []byte("the-boot's-secret"), 0o400))
	c := appEntries[actualbudget.Name].oidc
	was := c.secret
	c.secret = secret
	t.Cleanup(func() { c.secret = was })
	return r, told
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
// is shown it. With one ready it opens on the casa name over https, from wherever the page is,
// told the provider as this home has it; and the phone is shown it.
func TestActualBudgetOpensOnlyOnTheCasaName(t *testing.T) {
	r, told := actualRig(t)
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
	if _, body := press(t, r, "/phone/actual-budget", c, true); !strings.Contains(body, `href="/secure"`) {
		t.Errorf("On your phone with no casa name:\n%s", body)
	}
	// Registered, its certificate not yet in place: the name is the household's, waiting.
	r.hostSays(t, dashboard.Casa{State: casa.ClaimRegistered, Name: hopName, Resolves: dashboard.CasaResolves})
	if _, dialog := openActual(t, r, c, true); !strings.Contains(dialog, "once it is ready") || strings.Contains(dialog, "Register") {
		t.Errorf("Open with a name not yet ready:\n%s", dialog)
	}
	if *told != "" {
		t.Errorf("Actual was told a provider with nowhere to open it: %s", *told)
	}

	r.hostSays(t, dashboard.Casa{State: casa.ClaimRegistered, Name: hopName, Resolves: dashboard.CasaResolves, CertUntil: time.Now().Add(time.Hour)})
	resp = r.on(routes.BareFlockHostName, "/open/actual-budget", c)
	if want := "https://actual-budget." + hopName + "/"; resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != want {
		t.Fatalf("Open with the name ready = %d %q, want %s", resp.StatusCode, resp.Header.Get("Location"), want)
	}
	for _, want := range []string{
		`"server_hostname":"https://actual-budget.` + hopName + `"`,
		`"authorization_endpoint":"https://` + hopName + `/oidc/actual-budget/authorize"`,
		`"token_endpoint":"http://host.containers.internal/oidc/actual-budget/token"`,
		`"client_secret":"the-boot's-secret"`,
	} {
		if !strings.Contains(*told, want) {
			t.Errorf("Actual was not told %s: %s", want, *told)
		}
	}
	_, apps = get(t, r, "/apps", c)
	if !strings.Contains(apps, `href="/open/actual-budget" target="_blank"`) || !strings.Contains(apps, `action="/phone/actual-budget"`) {
		t.Errorf("with the name ready the card does not open it in a new tab, or shows no phone:\n%s", apps)
	}
	// The phone's dialog makes Actual ready too, and gives the address alone.
	*told = ""
	_, body := press(t, r, "/phone/actual-budget", c, true)
	if got := keys(body); len(got) != 1 || got[0] != "https://actual-budget."+hopName || *told == "" || !strings.Contains(body, "Actua for Android") {
		t.Errorf("On your phone shows %q (told %q):\n%s", got, *told, body)
	}
}
