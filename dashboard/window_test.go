package main

import (
	"context"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"briard.io/shared/casa"
	"briard.io/shared/dashboard"
	"briard.io/shared/routes"
)

const (
	phoneAddr  = "192.168.1.40"
	otherAddr  = "192.168.1.41"
	iphoneUA   = "Mozilla/5.0 (iPhone; CPU iPhone OS 18_1 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.1 Mobile/15E148 Safari/604.1"
	androidUA  = "Mozilla/5.0 (Linux; Android 15; Pixel 9) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Mobile Safari/537.36"
	shelfStore = "https://play.google.com/store/apps/details?id=org.example.shelf"
)

// windowRig is oidcRig with a client on a phone that signs in by the provider, on a home whose
// casa name is certified: the one place a client does.
func windowRig(t *testing.T) (*rig, *http.Cookie) {
	t.Helper()
	r := oidcRig(t)
	e := appEntries[shelf]
	e.clients = &phoneClients{Noun: "a player", Recommended: []phoneLink{{"Shelf for Android", shelfStore}, {"Shelf for iPhone", "https://apps.apple.com/app/id1"}},
		OpenID: true, Android: "shelfapp://open", IPhone: "shelfios://open"}
	appEntries[shelf] = e
	r.app.casaPath = r.dir + "/casa.json"
	r.hostSays(t, dashboard.Casa{State: casa.ClaimRegistered, Name: hopName, Resolves: dashboard.CasaResolves, CertUntil: time.Now().Add(60 * 24 * time.Hour)})
	return r, r.trust()
}

// from is a request the reverse proxy forwarded for a client at addr, on the casa name.
func (r *rig) from(addr, ua, method, path string, form url.Values, cookies ...*http.Cookie) (*http.Response, string) {
	r.t.Helper()
	req, _ := http.NewRequest(method, r.srv.URL+path, strings.NewReader(form.Encode()))
	req.Host = hopName
	req.Header.Set("X-Forwarded-Proto", "https")
	req.Header.Set("User-Agent", ua)
	if addr != "" {
		req.Header.Set("X-Forwarded-For", addr)
	}
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	for _, c := range cookies {
		req.AddCookie(c)
	}
	resp, err := noRedirect.Do(req)
	must(r.t, err)
	return resp, bodyOf(r.t, resp)
}

// drawCode presses "On your phone" for the app and returns the dialog and its page's path.
func (r *rig) drawCode(c *http.Cookie) (dialog, path string) {
	r.t.Helper()
	_, dialog = press(r.t, r, "/phone/"+shelf, c, true)
	r.app.copyMu.Lock()
	defer r.app.copyMu.Unlock()
	for tok, p := range r.app.copyPages {
		if p.app == shelf {
			return dialog, copyPath + tok
		}
	}
	r.t.Fatalf("the dialog drew no code: %s", dialog)
	return "", ""
}

// signIn is the app's authorize, opened by a browser with no session at addr.
func (r *rig) signIn(addr string, cookies ...*http.Cookie) (*http.Response, string) {
	r.t.Helper()
	return r.from(addr, iphoneUA, "GET", authorizeQuery("https://"+shelfCasa+shelfCallback, nil), nil, cookies...)
}

// signedIn says an authorize was answered with a code for the app.
func signedIn(resp *http.Response) bool {
	loc, err := url.Parse(resp.Header.Get("Location"))
	return err == nil && resp.StatusCode == http.StatusFound && loc.Host == shelfCasa && loc.Query().Get("code") != ""
}

// The whole sign-in: the dialog gives the address and no username or password; before its page is
// opened no address signs in; the page opened, the address that opened it does, with no cookie
// given or asked, once; and another address never does. The page ends with the sign-in, so a
// reload arms nothing.
func TestOpeningTheCodeSignsThatAddressInOnce(t *testing.T) {
	r, c := windowRig(t)
	dialog, path := r.drawCode(c)
	if got := keys(dialog); len(got) != 1 || got[0] != "https://"+shelfCasa || strings.Contains(dialog, "Username") || strings.Contains(dialog, "Password") {
		t.Errorf("the dialog shows %q, want the address alone: %s", got, dialog)
	}
	if resp, _ := r.signIn(phoneAddr); signedIn(resp) || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("a sign-in before the page was opened = %d", resp.StatusCode)
	}
	if resp, page := r.from(phoneAddr, iphoneUA, "GET", path, nil); resp.StatusCode != http.StatusOK || len(keys(page)) != 1 {
		t.Fatalf("the page = %d: %s", resp.StatusCode, page)
	}
	if resp, _ := r.signIn(otherAddr); signedIn(resp) {
		t.Fatal("another address signed in by the window")
	}
	if resp, _ := r.signIn(""); signedIn(resp) {
		t.Fatal("a request with no address signed in")
	}
	resp, _ := r.signIn(phoneAddr)
	if !signedIn(resp) {
		t.Fatalf("the phone's sign-in = %d %q", resp.StatusCode, resp.Header.Get("Location"))
	}
	if len(resp.Cookies()) != 0 {
		t.Errorf("the sign-in left the browser %v", resp.Cookies())
	}
	if resp, _ := r.from(phoneAddr, iphoneUA, "GET", path, nil); resp.StatusCode != http.StatusNotFound {
		t.Errorf("the page after the sign-in = %d, want the expired page", resp.StatusCode)
	}
	if resp, _ := r.signIn(phoneAddr); signedIn(resp) {
		t.Error("the window signed in twice")
	}
	if n := len(r.registry().Devices); n != 1 {
		t.Errorf("%d trusted devices, want the one that drew the code", n)
	}
}

// A window lasts windowFor from the last open of its page, is for the address that opened it
// last, and is for its own app alone.
func TestAWindowIsForItsTimeItsAddressAndItsApp(t *testing.T) {
	r, c := windowRig(t)
	_, path := r.drawCode(c)
	now := time.Now()
	r.app.now = func() time.Time { return now }
	r.from(phoneAddr, iphoneUA, "GET", path, nil)
	if !r.app.window(shelf, phoneAddr, false) || r.app.window("another", phoneAddr, false) {
		t.Fatal("the window is not its app's alone")
	}
	now = now.Add(windowFor)
	if r.app.window(shelf, phoneAddr, false) {
		t.Error("the window outlived its time")
	}
	r.from(phoneAddr, iphoneUA, "GET", path, nil)
	if !r.app.window(shelf, phoneAddr, false) {
		t.Error("opening the page again did not open the window again")
	}
	r.from(otherAddr, iphoneUA, "GET", path, nil)
	if r.app.window(shelf, phoneAddr, false) || !r.app.window(shelf, otherAddr, false) {
		t.Error("the window is not the last opener's alone")
	}
	// A new code replaces the page, and the window goes with it.
	r.drawCode(c)
	if r.app.window(shelf, otherAddr, false) {
		t.Error("a new code left the old page's window open")
	}
}

// An address that keeps asking with no window has none once one opens, until triesFor has passed;
// another address is not held by it. A browser with a session is never counted or held.
func TestAnAddressThatPollsHasNoWindow(t *testing.T) {
	r, c := windowRig(t)
	now := time.Now()
	r.app.now = func() time.Time { return now }
	for range maxTries {
		r.signIn(otherAddr)
	}
	_, path := r.drawCode(c)
	r.from(otherAddr, iphoneUA, "GET", path, nil)
	if resp, _ := r.signIn(otherAddr); signedIn(resp) {
		t.Error("the address that polled signed in")
	}
	if resp, _ := r.signIn(otherAddr, c); !signedIn(resp) {
		t.Errorf("a trusted browser at that address = %d", resp.StatusCode)
	}
	r.from(phoneAddr, iphoneUA, "GET", path, nil)
	if resp, _ := r.signIn(phoneAddr); !signedIn(resp) {
		t.Error("another address was held by the tries")
	}
	now = now.Add(triesFor)
	_, path = r.drawCode(c)
	r.from(otherAddr, iphoneUA, "GET", path, nil)
	if resp, _ := r.signIn(otherAddr); !signedIn(resp) {
		t.Error("the address is still held after its tries are old")
	}
	for i := range keptTries + 10 {
		r.signIn("10.0.0." + string(rune('a'+i%26)))
	}
	if n := len(r.app.tries); n > keptTries {
		t.Errorf("%d tries kept, want at most %d", n, keptTries)
	}
}

// Trusted devices shows each sign-in by a window and each address's refused tries, and nothing
// where there was none. The sign-ins are kept with the registry, across a revoke too.
func TestTrustedDevicesShowsPhoneSignIns(t *testing.T) {
	r, c := windowRig(t)
	if _, body := get(t, r, "/devices", c); strings.Contains(body, "Phone sign-ins") {
		t.Error("the list is shown empty")
	}
	_, path := r.drawCode(c)
	r.from(phoneAddr, iphoneUA, "GET", path, nil)
	r.signIn(phoneAddr)
	r.signIn(otherAddr)
	r.signIn(otherAddr)
	_, body := get(t, r, "/devices", c)
	for _, want := range []string{"Phone sign-ins", "<td>Safari on iPhone</td>", "2 tries refused", "<td>" + otherAddr + "</td>"} {
		if !strings.Contains(body, want) {
			t.Errorf("Trusted devices does not show %q: %s", want, body)
		}
	}
	if got := r.registry().SignIns; len(got) != 1 || got[0].App != shelf {
		t.Fatalf("the registry keeps %v", got)
	}
	r.reissue("another", nil)
	if got := r.registry().SignIns; len(got) != 1 {
		t.Error("a new trusted device dropped the sign-ins")
	}
}

var joinTo = regexp.MustCompile(`name="to" value="([^"]+)"`)

// With no window the page offers quick-connect, which lets the browser in to that app alone and
// goes back to the sign-in it left. No other address is one it goes back to.
func TestQuickConnectComesBackToTheSignIn(t *testing.T) {
	r, c := windowRig(t)
	resp, page := r.signIn(phoneAddr)
	m := joinTo.FindStringSubmatch(page)
	if resp.StatusCode != http.StatusUnauthorized || m == nil || !strings.Contains(page, "Sign in to "+r.app.appTitle(shelf)) {
		t.Fatalf("the refusal = %d with no way back: %s", resp.StatusCode, page)
	}
	to := strings.ReplaceAll(m[1], "&amp;", "&")
	resp, _ = r.from(phoneAddr, iphoneUA, "POST", "/join", url.Values{"to": {to}})
	join := resp.Cookies()[0]
	_, page = r.from(phoneAddr, iphoneUA, "GET", "/join", nil, join)
	code := regexp.MustCompile(`<p class="code">([0-9 ]+)</p>`).FindStringSubmatch(page)
	if code == nil {
		t.Fatalf("no code is shown: %s", page)
	}
	if resp := r.approve(t, c, code[1]); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("approve = %d", resp.StatusCode)
	}
	resp, _ = r.from(phoneAddr, iphoneUA, "GET", "/join", nil, join)
	if resp.Header.Get("Location") != to {
		t.Fatalf("let in, the browser went to %q, want the sign-in %q", resp.Header.Get("Location"), to)
	}
	var session *http.Cookie
	for _, k := range resp.Cookies() {
		if k.Name == cookieName {
			session = k
		}
	}
	if resp, _ := r.signIn(phoneAddr, session); !signedIn(resp) {
		t.Errorf("the sign-in it came back to = %d", resp.StatusCode)
	}
	if resp, _ := r.from(phoneAddr, iphoneUA, "GET", "/apps", nil, session); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("the app's session opened the dashboard: %d", resp.StatusCode)
	}
	for _, bad := range []string{"", "https://evil.example/oidc/shelf/authorize", "//evil.example/oidc/shelf/authorize", "/devices", "/oidc/shelf/token", "/oidc/navidrome/authorize", "/oidc/../devices"} {
		if got := authorizeOf(bad); got != "" {
			t.Errorf("quick-connect would come back to %q, as %q's", bad, got)
		}
	}
}

// Open the app is a link of the phone's own kind: an intent with the store behind it on Android,
// the client's own address on an iPhone, and none in a browser that is no phone's, or in the
// dialog.
func TestThePageOpensTheAppOnThePhoneItIsOn(t *testing.T) {
	r, c := windowRig(t)
	dialog, path := r.drawCode(c)
	if strings.Contains(dialog, "Open the app") {
		t.Error("the dialog, on a computer, opens the phone's app")
	}
	for _, tc := range []struct{ ua, want string }{
		{androidUA, `href="intent://open#Intent;scheme=shelfapp;S.browser_fallback_url=` + url.QueryEscape(shelfStore) + `;end"`},
		{iphoneUA, `href="shelfios://open"`},
		{"curl/8", ""},
	} {
		_, page := r.from(phoneAddr, tc.ua, "GET", path, nil)
		if tc.want == "" && strings.Contains(page, "Open the app") || !strings.Contains(page, tc.want) {
			t.Errorf("for %s the page does not have %s: %s", tc.ua, tc.want, page)
		}
	}
}

// By http the client is given a password, as its own OpenID sign-in is https only; and such a
// page arms nothing.
func TestByHTTPTheClientIsGivenAPassword(t *testing.T) {
	r, c := windowRig(t)
	e := appEntries[shelf]
	e.phone = func(*app, context.Context, bool) (string, string, string, error) {
		return "http://" + shelfLocal, "kostas", "three plain words", nil
	}
	appEntries[shelf] = e
	r.hostSays(t, dashboard.Casa{})
	dialog, path := r.drawCode(c)
	if got := keys(dialog); len(got) != 3 || strings.Contains(dialog, "OpenID") {
		t.Errorf("the dialog shows %q", got)
	}
	r.from(phoneAddr, iphoneUA, "GET", path, nil)
	if r.app.window(shelf, phoneAddr, false) {
		t.Error("a page with a password armed a window")
	}
}

// What the app cannot be made ready for is said in the dialog, with no code to scan.
func TestAnAppThatIsNotReadyDrawsNoCode(t *testing.T) {
	r, c := windowRig(t)
	appEntries[shelf].oidc.user = func(*app, context.Context, routes.App, account) (string, error) {
		return "", io.ErrUnexpectedEOF
	}
	_, body := press(t, r, "/phone/"+shelf, c, true)
	if qrImage.MatchString(body) || !strings.Contains(body, "Could not read the sign-in") {
		t.Errorf("the dialog of an app that is not ready: %s", body)
	}
}
