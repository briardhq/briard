package host

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"briard.io/shared/api"
	"briard.io/shared/dashboard"
	"briard.io/shared/manifest"
	"briard.io/shared/model"
	"briard.io/shared/notify"
)

// indexRing verifies with one throwaway key, the way the release keyring does.
type indexRing struct{ pub ed25519.PublicKey }

func (r indexRing) Verify(artifact, sig []byte) error {
	if !ed25519.Verify(r.pub, artifact, sig) {
		return errors.New("bad signature")
	}
	return nil
}

// fakeCatalog is a published catalog: a signed index of two apps -- Home Assistant installable
// from the start, Paperless-ngx when a test publishes it, which re-signs the index with the
// mark. Beside the index it serves the version files a test puts in files, by path; a line's
// file it does not hold is not found. A refresh that asks for anything the list does not name
// fails the test: what a node reads never depends on what it runs.
type fakeCatalog struct {
	srv   *httptest.Server
	priv  ed25519.PrivateKey
	mu    sync.Mutex
	idx   string
	files map[string][]byte
	// asked is every version file asked for, by path.
	asked []string
	// fail is how many reads of the list are answered 503 before it is served; reads counts them all.
	fail, reads int
}

// listedID is the identity the test list names for Home Assistant 2026.9.4.
const listedID = "sha256:" + "0000000000000000000000000000000000000000000000000000000000000000"

const testIndex = `{"apps":[` +
	`{"name":"home-assistant","available":true,"version":"2026.9.4","identity":"` + listedID + `","title":"Home Assistant","functionality":"Smart home control","description":"Runs your home.","homepage":"https://www.home-assistant.io"},` + "\n" +
	`{"name":"paperless-ngx","title":"Paperless-ngx","functionality":"Document management system","description":"Scan it, find it.","homepage":"https://docs.paperless-ngx.com"}` +
	`]}`

func newFakeCatalog(t *testing.T) (*fakeCatalog, *manifest.Catalog) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeCatalog{priv: priv, idx: testIndex}
	mux := http.NewServeMux()
	mux.HandleFunc("/catalog/latest.json", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.reads++; f.fail > 0 {
			f.fail--
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		w.Write([]byte(f.idx))
	})
	mux.HandleFunc("/catalog/latest.json.sig", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		w.Write(ed25519.Sign(f.priv, []byte(f.idx)))
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		idx, err := manifest.ParseIndex([]byte(f.idx))
		named := false
		for _, a := range idx.Apps {
			named = named || err == nil && a.Available && r.URL.Path == "/catalog/"+a.Name+"/"+a.Version+".json"
		}
		if !named {
			t.Errorf("the node asked the catalog for %s, which the list does not name", r.URL.Path)
		}
		f.asked = append(f.asked, r.URL.Path)
		if b, ok := f.files[r.URL.Path]; ok && named {
			w.Write(b)
			return
		}
		http.NotFound(w, r)
	})
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f, &manifest.Catalog{URL: f.srv.URL + "/catalog/latest.json", Verifier: indexRing{pub}, Client: f.srv.Client()}
}

// publish marks name available in the index, as the catalog's publish does beside the manifest.
func (f *fakeCatalog) publish(name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.idx = strings.Replace(f.idx, `{"name":"`+name+`",`, `{"name":"`+name+`","available":true,"version":"1.0","identity":"`+listedID+`",`, 1)
}

// newTestCatalog is a catalog state over a temp directory on a fixed clock.
func newTestCatalog(t *testing.T, cat *manifest.Catalog) (*catalogState, *time.Time) {
	t.Helper()
	now := time.Date(2026, 10, 31, 9, 0, 0, 0, time.UTC)
	s := newCatalogState(t.TempDir(), cat, func(f string, v ...any) { t.Logf(f, v...) })
	s.now = func() time.Time { return now }
	s.firstRetry = []time.Duration{0, 0, 0}
	return s, &now
}

func appOf(t *testing.T, v dashboard.Catalog, name string) dashboard.CatalogApp {
	t.Helper()
	for _, a := range v.Apps {
		if a.Name == name {
			return a
		}
	}
	t.Fatalf("%s is not in the view: %+v", name, v.Apps)
	return dashboard.CatalogApp{}
}

// A refresh reads the index, and nothing else, and keeps it on disk: a fresh state over the
// same directory knows it with no network, and is not due again until the cache is a day old.
func TestCatalogRefreshReadsTheIndexAndWhatIsInstallable(t *testing.T) {
	_, cat := newFakeCatalog(t)
	s, now := newTestCatalog(t, cat)
	ctx := context.Background()
	if v := s.view(nil); len(v.Apps) != 0 || !v.Fetched.IsZero() {
		t.Fatalf("before any read the view must be empty, got %+v", v)
	}
	s.refresh(ctx)
	v := s.view(nil)
	if len(v.Apps) != 2 || !v.Fetched.Equal(*now) {
		t.Fatalf("view = %+v", v)
	}
	if !appOf(t, v, "home-assistant").Available || appOf(t, v, "paperless-ngx").Available {
		t.Errorf("availability is the index's word: %+v", v.Apps)
	}
	if appOf(t, v, "paperless-ngx").Functionality != "Document management system" {
		t.Errorf("the index's text must reach the view: %+v", appOf(t, v, "paperless-ngx"))
	}

	// The same directory and list, a catalog that cannot be reached: the cache answers, and
	// nothing is asked for until the cache is a day old.
	asked := 0
	down := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		asked++
		return nil, errors.New("unreachable")
	})}
	off := newCatalogState(s.dir, &manifest.Catalog{URL: cat.URL, Verifier: indexRing{}, Client: down}, s.logf)
	off.now = s.now
	off.refresh(ctx)
	if v2 := off.view(nil); len(v2.Apps) != 2 || !appOf(t, v2, "home-assistant").Available {
		t.Errorf("the cache must answer with the catalog unreachable: %+v", v2)
	}
	if asked != 0 {
		t.Errorf("a cache under a day old asked the catalog %d times", asked)
	}
	*now = now.Add(catalogRefreshEvery)
	off.refresh(ctx) // due, fails, keeps what it had
	if asked == 0 {
		t.Error("a day-old cache must be read again")
	}
	if v2 := off.view(nil); len(v2.Apps) != 2 {
		t.Errorf("a failed read must keep the last index: %+v", v2)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// A node pointed at another list reads that one at the next tick, not a day later: the copy says
// which list it is. A copy kept before it said so is read again once.
func TestCatalogReadsAgainWhenItsListChanges(t *testing.T) {
	_, cat1 := newFakeCatalog(t)
	s, _ := newTestCatalog(t, cat1)
	ctx := context.Background()
	s.refresh(ctx)
	if appOf(t, s.view(nil), "paperless-ngx").Available {
		t.Fatal("the first list does not offer paperless-ngx")
	}

	f2, cat2 := newFakeCatalog(t)
	f2.publish("paperless-ngx")
	moved := newCatalogState(s.dir, cat2, s.logf)
	moved.now = s.now
	moved.refresh(ctx) // the same hour: due only because the list changed
	if f2.count() != 1 || !appOf(t, moved.view(nil), "paperless-ngx").Available {
		t.Fatalf("a node pointed at another list must read it at once: %d reads, %+v", f2.count(), moved.view(nil).Apps)
	}
	moved.refresh(ctx)
	if f2.count() != 1 {
		t.Errorf("once read, the new list waits for its day like any other: %d reads", f2.count())
	}

	// A copy from before the URL was kept: read again once, then left for its day.
	raw, err := os.ReadFile(filepath.Join(s.dir, catalogCacheName))
	if err != nil {
		t.Fatal(err)
	}
	old := strings.Replace(string(raw), `"url":"`+cat2.URL+`",`, "", 1)
	if old == string(raw) {
		t.Fatalf("the copy does not name its list: %s", raw[:80])
	}
	if err := os.WriteFile(filepath.Join(s.dir, catalogCacheName), []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	before := f2.count()
	again := newCatalogState(s.dir, cat2, s.logf)
	again.now = s.now
	again.refresh(ctx)
	again.refresh(ctx)
	if f2.count() != before+1 {
		t.Errorf("a copy that names no list is read again once: %d reads", f2.count()-before)
	}
}

// `briard update -catalog` reads the list whatever the copy's age and says what it holds; a failed
// read says why and keeps the copy. Local-only, like the wish.
func TestCatalogReadNow(t *testing.T) {
	f, cat := newFakeCatalog(t)
	s, _ := newTestCatalog(t, cat)
	ctx := context.Background()
	s.refresh(ctx)
	f.publish("paperless-ngx")
	s.refresh(ctx)
	if appOf(t, s.view(nil), "paperless-ngx").Available {
		t.Fatal("a fresh copy is not read again on its own; this test would prove nothing")
	}

	cfg := Config{catalog: s}
	o := cfg.dispatch(ctx, api.Directive{ID: "c1", Kind: api.DirectiveCatalogRead}, originLocal, nil, nil, nil, nil, nil, nil, s.logf)
	if o.State != api.OutcomeDone || o.ID != "c1" || !strings.Contains(o.Detail, "2 apps listed, 2 installable") || !strings.Contains(o.Detail, cat.URL) {
		t.Fatalf("read now = %+v", o)
	}
	if !appOf(t, s.view(nil), "paperless-ngx").Available {
		t.Error("the list read now must be the one the page shows")
	}

	f.mu.Lock()
	f.fail = 1
	f.mu.Unlock()
	o = cfg.dispatch(ctx, api.Directive{ID: "c2", Kind: api.DirectiveCatalogRead}, originLocal, nil, nil, nil, nil, nil, nil, s.logf)
	if o.State != api.OutcomeFailed || !strings.Contains(o.Detail, "the list read before stands") {
		t.Errorf("a failed read now = %+v", o)
	}
	if !appOf(t, s.view(nil), "paperless-ngx").Available {
		t.Error("a failed read must keep the copy")
	}

	o = Config{}.dispatch(ctx, api.Directive{ID: "c3", Kind: api.DirectiveCatalogRead}, originLocal, nil, nil, nil, nil, nil, nil, s.logf)
	if o.State != api.OutcomeFailed || o.Detail != "this machine reads no catalog" {
		t.Errorf("a node without a catalog = %+v", o)
	}
	if !localOnlyKinds[api.DirectiveCatalogRead] || !offLoopPulls[api.DirectiveCatalogRead] {
		t.Error("catalog-read is the household's, asked off the loop")
	}
}

// The first read is retried: a node that has never read the index tries again after each of its
// waits, so the first page has a list, and gives up to the next tick after the last. A node that
// has a list keeps it on a failed read and does not retry.
func TestCatalogFirstReadIsRetried(t *testing.T) {
	ctx := context.Background()
	reads := func(f *fakeCatalog) int { f.mu.Lock(); defer f.mu.Unlock(); return f.reads }

	f, cat := newFakeCatalog(t)
	f.fail = 2
	s, now := newTestCatalog(t, cat)
	s.refresh(ctx)
	if v := s.view(nil); len(v.Apps) != 2 {
		t.Fatalf("two failed reads then a good one must land the list: %+v", v)
	}
	if got := reads(f); got != 3 {
		t.Errorf("reads = %d, want 3 (two failures, one success)", got)
	}

	*now = now.Add(catalogRefreshEvery)
	f.mu.Lock()
	f.fail = 1
	f.mu.Unlock()
	s.refresh(ctx)
	if got := reads(f); got != 4 {
		t.Errorf("reads = %d, want 4: a node with a list must not retry a failed read", got)
	}
	if v := s.view(nil); len(v.Apps) != 2 {
		t.Errorf("a failed read must keep the list: %+v", v)
	}

	g, cat2 := newFakeCatalog(t)
	g.fail = 100
	s2, _ := newTestCatalog(t, cat2)
	s2.refresh(ctx)
	if got := reads(g); got != 1+len(s2.firstRetry) {
		t.Errorf("reads = %d, want %d: one try, then one after each wait", got, 1+len(s2.firstRetry))
	}
	if v := s2.view(nil); len(v.Apps) != 0 {
		t.Errorf("no read landed, so the view must be empty: %+v", v)
	}
}

// The wish toggles: recorded, kept across a restart, then removed. It is refused
// before the index is read, for a name the index does not list, and for an app that is
// installable (the page offers Install there).
func TestCatalogWishTogglesAndIsRefusedWhereItMakesNoSense(t *testing.T) {
	_, cat := newFakeCatalog(t)
	s, _ := newTestCatalog(t, cat)
	wish := func(name string) api.DirectiveOutcome {
		return s.toggle(api.Directive{ID: "w", Kind: api.DirectiveWish, Payload: name})
	}
	if o := wish("paperless-ngx"); o.State != api.OutcomeFailed || !strings.Contains(o.Detail, "not read the catalog") {
		t.Errorf("before the index: %+v", o)
	}
	s.refresh(context.Background())
	if o := wish("immich"); o.State != api.OutcomeFailed || !strings.Contains(o.Detail, "does not list") {
		t.Errorf("an unlisted name: %+v", o)
	}
	if o := wish("home-assistant"); o.State != api.OutcomeFailed || !strings.Contains(o.Detail, "install it instead") {
		t.Errorf("an installable app: %+v", o)
	}
	if o := wish("paperless-ngx"); o.State != api.OutcomeDone || !strings.Contains(o.Detail, "recorded") {
		t.Errorf("the first press: %+v", o)
	}
	if !appOf(t, s.view(nil), "paperless-ngx").Wished {
		t.Error("the view does not show the wish")
	}
	again := newCatalogState(s.dir, cat, s.logf)
	if !appOf(t, again.view(nil), "paperless-ngx").Wished {
		t.Error("the wish did not survive a restart")
	}
	if o := wish("paperless-ngx"); o.State != api.OutcomeDone || !strings.Contains(o.Detail, "removed") {
		t.Errorf("the second press: %+v", o)
	}
	if appOf(t, s.view(nil), "paperless-ngx").Wished {
		t.Error("the second press did not remove the wish")
	}
	if raw, err := os.ReadFile(filepath.Join(s.dir, wishesName)); err != nil || string(raw) != "[]" {
		t.Errorf("wishes on disk = %q, %v; want an empty list", raw, err)
	}
}

// A wish is counted when it is recorded and at no other press: not on a refusal, not when it
// is taken back -- and again when it is pressed a third time, which the cloud de-duplicates.
func TestCatalogWishIsCountedOnlyWhenRecorded(t *testing.T) {
	_, cat := newFakeCatalog(t)
	s, _ := newTestCatalog(t, cat)
	var told []string
	s.tell = func(app string) { told = append(told, app) }
	wish := func(name string) { s.toggle(api.Directive{ID: "w", Kind: api.DirectiveWish, Payload: name}) }
	wish("paperless-ngx") // before the index: refused
	s.refresh(context.Background())
	wish("immich")         // unlisted: refused
	wish("home-assistant") // installable: refused
	if len(told) != 0 {
		t.Fatalf("a refused wish was counted: %v", told)
	}
	wish("paperless-ngx")
	wish("paperless-ngx") // taken back
	if strings.Join(told, ",") != "paperless-ngx" {
		t.Fatalf("counted %v, want the one recorded wish", told)
	}
	wish("paperless-ngx")
	if len(told) != 2 {
		t.Fatalf("a wish recorded again must be told again, counted %v", told)
	}
}

// The count's retry: tried again after each wait, then dropped; a stopping agent ends it.
func TestTellWishRetriesThenGivesUp(t *testing.T) {
	logf := func(f string, v ...any) { t.Logf(f, v...) }
	waits := []time.Duration{0, 0}
	calls := 0
	failTwice := func(context.Context) error {
		calls++
		if calls < 3 {
			return errors.New("offline")
		}
		return nil
	}
	tellWish(context.Background(), failTwice, "paperless-ngx", waits, logf)
	if calls != 3 {
		t.Errorf("a send that succeeds on the third try: %d calls, want 3", calls)
	}
	calls = 0
	never := func(context.Context) error { calls++; return errors.New("offline") }
	tellWish(context.Background(), never, "paperless-ngx", waits, logf)
	if calls != 3 {
		t.Errorf("a send that never succeeds: %d calls, want 3 and then nothing", calls)
	}
	calls = 0
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	tellWish(ctx, never, "paperless-ngx", []time.Duration{time.Hour, time.Hour}, logf)
	if calls != 1 {
		t.Errorf("a stopped agent: %d calls, want the one try and no wait", calls)
	}
}

// The voter is one value per flock, the same from every node of it, and is not the flock's id:
// the count must match nothing else that id feeds.
func TestWishVoterIsAHashOfTheFlock(t *testing.T) {
	const flock = "6f1c2a9e-0b7d-4e3a-9c55-2d8f4b1a7e60"
	a := Config{FlockID: flock, Node: "briard-node-a"}.wishVoter()
	b := Config{FlockID: flock, Node: "briard-node-b"}.wishVoter()
	other := Config{FlockID: "0d4e7b21-5f3c-4a8e-b1d9-7c6a2e9f0b13", Node: "briard-node-a"}.wishVoter()
	if a != b {
		t.Errorf("two nodes of one flock vote as %q and %q, want one voter", a, b)
	}
	if a == other {
		t.Error("two flocks share a voter")
	}
	if len(a) != 32 || strings.Trim(a, "0123456789abcdef") != "" {
		t.Errorf("voter = %q, want 32 hex digits", a)
	}
	if strings.Contains(a, strings.ReplaceAll(flock, "-", "")[:8]) {
		t.Errorf("voter %q carries the flock id", a)
	}
	if (Config{Node: "briard-node-a"}).wishVoter() == (Config{Node: "briard-node-b"}).wishVoter() {
		t.Error("with no flock id the node's name must stand in")
	}
}

// The notice: nothing while the wished app has no manifest; one open alert when a refresh finds
// one; silence while that holds; resolved once the app is installed -- or, in the other
// scenario, once the wish is taken back.
func TestCatalogWishNoticeIsAnEdge(t *testing.T) {
	for _, settle := range []string{"installed", "taken back"} {
		t.Run(settle, func(t *testing.T) {
			f, cat := newFakeCatalog(t)
			s, now := newTestCatalog(t, cat)
			fn := &fakeNotifier{}
			st := newAlertStore(filepath.Join(t.TempDir(), "alerts.json"), fn, s.logf)
			ctx := context.Background()
			none := map[string]model.AppSpec{}
			s.refresh(ctx)
			s.toggle(api.Directive{Kind: api.DirectiveWish, Payload: "paperless-ngx"})
			s.notices(ctx, st, none)
			if len(fn.alerts) != 0 {
				t.Fatalf("a wish with no manifest alerted: %+v", fn.alerts)
			}
			f.publish("paperless-ngx")
			*now = now.Add(catalogRefreshEvery)
			s.refresh(ctx)
			s.notices(ctx, st, none)
			s.notices(ctx, st, none)
			if got := levels(fn.alerts); got != "open" {
				t.Fatalf("after the manifest appeared: %q (%+v); want one open", got, fn.alerts)
			}
			if a := fn.alerts[0]; a.Key != "catalog:paperless-ngx" || !strings.Contains(a.Title, "Paperless-ngx is now available") || a.Severity != notify.Warning {
				t.Errorf("the notice: %+v", a)
			}
			if settle == "installed" {
				none = map[string]model.AppSpec{"paperless-ngx": {Name: "paperless-ngx"}}
			} else {
				s.toggle(api.Directive{Kind: api.DirectiveWish, Payload: "paperless-ngx"})
			}
			s.notices(ctx, st, none)
			s.notices(ctx, st, none)
			if got := levels(fn.alerts); got != "open,resolved" {
				t.Fatalf("settled by being %s: %q; want open,resolved", settle, got)
			}
		})
	}
}

type fakeCatalogGuest struct {
	views    []dashboard.Catalog
	supports bool
}

func (g *fakeCatalogGuest) DashboardCatalog(_ context.Context, c dashboard.Catalog) error {
	g.views = append(g.views, c)
	return nil
}
func (g *fakeCatalogGuest) SupportsDashboardCatalog() bool { return g.supports }

// The page's copy is pushed once per connection and again only when the view moved; a guest
// that does not take it is left alone.
func TestCatalogViewIsPushedWhenItMoves(t *testing.T) {
	_, cat := newFakeCatalog(t)
	s, _ := newTestCatalog(t, cat)
	s.refresh(context.Background())
	cfg := Config{catalog: s}
	g := &fakeCatalogGuest{supports: true}
	pushed := ""
	ctx := context.Background()
	cfg.pushCatalogView(ctx, g, &fakeNotifier{}, &pushed, s.logf)
	cfg.pushCatalogView(ctx, g, &fakeNotifier{}, &pushed, s.logf)
	if len(g.views) != 1 || len(g.views[0].Apps) != 2 {
		t.Fatalf("pushed %d views (%+v); want the one", len(g.views), g.views)
	}
	s.toggle(api.Directive{Kind: api.DirectiveWish, Payload: "paperless-ngx"})
	cfg.pushCatalogView(ctx, g, &fakeNotifier{}, &pushed, s.logf)
	if len(g.views) != 2 || !appOf(t, g.views[1], "paperless-ngx").Wished {
		t.Fatalf("the wish did not move the view: %+v", g.views)
	}
	old := &fakeCatalogGuest{}
	pushed = ""
	cfg.pushCatalogView(ctx, old, &fakeNotifier{}, &pushed, s.logf)
	if len(old.views) != 0 {
		t.Error("a guest without the verb was pushed to")
	}
	none := ""
	Config{}.pushCatalogView(ctx, g, &fakeNotifier{}, &none, s.logf) // no catalog: nothing, no panic
}

// The offer is the index's identity against the one this node runs, at every look: an app run
// under another identity has the index's version on offer; the same identity, an app not
// installed, or an app the index cannot install offers nothing. The Home Assistant file carries
// the same answer.
func TestCatalogViewOffersAnUpdate(t *testing.T) {
	f, cat := newFakeCatalog(t)
	const newer = "sha256:" + "1111111111111111111111111111111111111111111111111111111111111111"
	s, _ := newTestCatalog(t, cat)
	ctx := context.Background()
	s.refresh(ctx)
	running := func(id string) map[string]model.AppSpec {
		return map[string]model.AppSpec{
			"home-assistant": {Name: "home-assistant", Manifest: id, Version: "2026.9.4"},
			"paperless-ngx":  {Name: "paperless-ngx", Manifest: "sha256:by-hand", Version: "2.0"},
		}
	}
	if a := appOf(t, s.view(running(listedID)), "home-assistant"); !a.Installed || a.Running != "2026.9.4" || a.Update {
		t.Fatalf("a node running what the list names has nothing on offer: %+v", a)
	}

	f.mu.Lock()
	f.idx = strings.Replace(f.idx, `"version":"2026.9.4","identity":"`+listedID+`",`, `"version":"2026.10.1","identity":"`+newer+`",`, 1)
	f.mu.Unlock()
	s2 := newCatalogState(t.TempDir(), cat, s.logf)
	s2.now = s.now
	s2.refresh(ctx)

	cases := []struct {
		name      string
		installed map[string]model.AppSpec
		inst      bool
		update    bool
	}{
		{"not installed", nil, false, false},
		{"runs what the index names", running(newer), true, false},
		{"runs another identity", running("sha256:old"), true, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			v := s2.view(c.installed)
			a := appOf(t, v, "home-assistant")
			if a.Installed != c.inst || a.Update != c.update {
				t.Fatalf("installed=%v update=%v; want %v %v (%+v)", a.Installed, a.Update, c.inst, c.update, a)
			}
			if p := appOf(t, v, "paperless-ngx"); c.installed != nil && (!p.Installed || p.Update) {
				t.Errorf("an app the index cannot install is never offered an update: %+v", p)
			}
			rel := v.Releases()
			if c.installed == nil {
				if len(rel) != 0 {
					t.Fatalf("nothing installed, yet releases %+v", rel)
				}
				return
			}
			want := dashboard.AppRelease{Name: "home-assistant", Title: "Home Assistant", Running: "2026.9.4", Latest: "2026.9.4"}
			if c.update {
				want.Latest, want.Update = "2026.10.1", true
			}
			if len(rel) != 2 || rel[0] != want {
				t.Fatalf("releases %+v; want %+v first", rel, want)
			}
		})
	}
}

// count is how many reads of the list the catalog has answered.
func (f *fakeCatalog) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reads
}

// TestCatalogViewSaysWhatAnUpdateMoved: the offer is said from the offered version file, read
// with the list: a version that stays, with only the Matter Server under it moved, is
// `2026.12.1 · Matter update` on every surface the view feeds. The file is kept by identity, so a
// state over the same directory says the same with no network, and a later read of an unchanged
// list does not read it again.
func TestCatalogViewSaysWhatAnUpdateMoved(t *testing.T) {
	ha := func(matter, image string) manifest.Manifest {
		return manifest.Manifest{Name: "home-assistant", Network: manifest.NetworkHost, Containers: []manifest.Container{
			{Name: "app", Version: "2026.12.1", Image: "ghcr.io/home-assistant/home-assistant@sha256:" + strings.Repeat("a", 64),
				Primary: true, Port: 8123, HealthPath: "/manifest.json"},
			{Name: "matter", Version: matter, Image: "ghcr.io/matter-js/matterjs-server@sha256:" + strings.Repeat(image, 64)},
		}}
	}
	encode := func(m manifest.Manifest) ([]byte, manifest.Identity) {
		raw, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		_, id, err := manifest.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		return raw, id
	}
	_, runningID := encode(ha("1.5.5", "b"))
	offeredRaw, offeredID := encode(ha("1.5.6", "c"))
	name := "2026.12.1." + string(offeredID)[len("sha256:"):][:7]
	path := "/catalog/home-assistant/" + name + ".json"

	f, cat := newFakeCatalog(t)
	f.mu.Lock()
	f.idx = strings.Replace(f.idx, `"version":"2026.9.4","identity":"`+listedID+`",`, `"version":"`+name+`","identity":"`+string(offeredID)+`",`, 1)
	f.files = map[string][]byte{path: offeredRaw}
	f.mu.Unlock()
	s, now := newTestCatalog(t, cat)
	ctx := context.Background()
	s.refresh(ctx)

	running := ha("1.5.5", "b")
	installed := map[string]model.AppSpec{"home-assistant": {Name: "home-assistant", Manifest: string(runningID),
		Version: running.Shown(), Parts: running.Release().Parts}}
	const want = "2026.12.1 · Matter update"
	a := appOf(t, s.view(installed), "home-assistant")
	if !a.Update || a.Running != "2026.12.1" || a.Offer != want {
		t.Fatalf("running %q, offered %q (update %v); want 2026.12.1 and %q", a.Running, a.Offer, a.Update, want)
	}
	if rel := s.view(installed).Releases(); len(rel) != 1 || rel[0].Running != "2026.12.1" || rel[0].Latest != want {
		t.Fatalf("releases %+v; want Home Assistant 2026.12.1 -> %q", rel, want)
	}

	// The same directory, with no network: the kept file says the same.
	again := newCatalogState(s.dir, &manifest.Catalog{URL: cat.URL, Verifier: cat.Verifier, Client: &http.Client{
		Transport: roundTripFunc(func(*http.Request) (*http.Response, error) { return nil, errors.New("unreachable") })}}, s.logf)
	again.now = s.now
	again.refresh(ctx)
	if a := appOf(t, again.view(installed), "home-assistant"); a.Offer != want {
		t.Fatalf("from the kept file, offered %q; want %q", a.Offer, want)
	}

	// A day later the list is read again, unchanged: its file is not.
	*now = now.Add(catalogRefreshEvery)
	s.refresh(ctx)
	f.mu.Lock()
	asked := slices.Clone(f.asked)
	f.mu.Unlock()
	if n := len(slices.DeleteFunc(asked, func(p string) bool { return p != path })); n != 1 {
		t.Fatalf("the offered file was read %d times; want once, then kept", n)
	}
}

// TestCatalogViewOffersTheListsVersionWithoutItsFile: an offered file this node could not read
// leaves the offer standing, under the version the list names.
func TestCatalogViewOffersTheListsVersionWithoutItsFile(t *testing.T) {
	f, cat := newFakeCatalog(t)
	f.mu.Lock()
	f.idx = strings.Replace(f.idx, `"version":"2026.9.4"`, `"version":"2026.10.1"`, 1)
	f.mu.Unlock()
	s, _ := newTestCatalog(t, cat)
	s.refresh(context.Background())
	a := appOf(t, s.view(map[string]model.AppSpec{"home-assistant": {Name: "home-assistant", Manifest: "sha256:old", Version: "2026.9.4"}}), "home-assistant")
	if !a.Update || a.Offer != "2026.10.1" {
		t.Fatalf("offered %q (update %v); want the list's 2026.10.1", a.Offer, a.Update)
	}
}
