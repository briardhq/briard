package main

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"briard.io/shared/api"
	"briard.io/shared/dashboard"
	"briard.io/shared/manifest"
	"briard.io/shared/routes"
)

// fakePort is the host's admin port as the dashboard sees it: it records what was asked and
// answers what the test told it to, after the test says so.
type fakePort struct {
	mu      sync.Mutex
	asked   []api.Directive
	answer  chan api.DirectiveOutcome
	fail    error
	noPort  bool
	waiting chan struct{}
}

func (p *fakePort) Submit(ctx context.Context, d api.Directive) (api.DirectiveOutcome, error) {
	p.mu.Lock()
	p.asked = append(p.asked, d)
	noPort, fail := p.noPort, p.fail
	p.mu.Unlock()
	if noPort {
		return api.DirectiveOutcome{}, errNoAdminPort
	}
	if fail != nil {
		return api.DirectiveOutcome{}, fail
	}
	select {
	case p.waiting <- struct{}{}:
	default:
	}
	select {
	case o := <-p.answer:
		return o, nil
	case <-ctx.Done():
		return api.DirectiveOutcome{}, ctx.Err()
	}
}

func newFakePort() *fakePort {
	return &fakePort{answer: make(chan api.DirectiveOutcome, 1), waiting: make(chan struct{}, 1)}
}

// Set up Home Assistant: the button relays exactly one app-install directive to the host and
// nothing else; while the host works the page says so and polls itself; a second click while it
// runs asks nothing more; a refusal is shown with its reason and the CLI; success is forgotten
// once the routes table lists the app, and the ordinary card takes over.
func TestSetUpHomeAssistantRelaysOneInstallToTheHost(t *testing.T) {
	r := newRig(t)
	c := r.trust()
	must(t, os.Remove(filepath.Join(r.dir, "routes.json"))) // nothing installed yet
	port := newFakePort()
	r.app.port = port
	body := r.page(c)
	if !strings.Contains(body, `action="/install/home-assistant"`) || !strings.Contains(body, "Install Home Assistant") || strings.Contains(body, `http-equiv="refresh"`) {
		t.Fatalf("the not-installed card offers no button, or the idle page polls: %s", body)
	}
	// Untrusted cannot press it; an app the catalog has no manifest for is refused.
	if resp := r.do("POST", "/install/home-assistant", nil, nil); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("install with no session = %d, want 401", resp.StatusCode)
	}
	if resp := r.do("POST", "/install/immich", c, nil); resp.StatusCode != http.StatusNotFound {
		t.Errorf("install of another app = %d, want 404", resp.StatusCode)
	}
	if resp := r.do("POST", "/install/home-assistant", c, nil); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("press = %d, want 303", resp.StatusCode)
	}
	select {
	case <-port.waiting:
	case <-time.After(5 * time.Second):
		t.Fatal("the directive never reached the port")
	}
	body = r.page(c)
	if !strings.Contains(body, "Installing") || !strings.Contains(body, `hx-get="/f/install?app=home-assistant"`) || strings.Contains(body, "Install Home Assistant") {
		t.Errorf("the page while installing does not say so and poll: %s", body)
	}
	// A second press while it runs relays nothing more.
	if resp := r.do("POST", "/install/home-assistant", c, nil); resp.StatusCode != http.StatusSeeOther {
		t.Errorf("second press = %d", resp.StatusCode)
	}
	port.mu.Lock()
	asked := append([]api.Directive(nil), port.asked...)
	port.mu.Unlock()
	if len(asked) != 1 || asked[0].Kind != api.DirectiveAppInstall || asked[0].Payload != "home-assistant" {
		t.Fatalf("the host was asked %+v; want exactly one app-install of home-assistant", asked)
	}
	// The host says no: the reason and the CLI are on the page, and the button is back.
	port.answer <- api.DirectiveOutcome{ID: asked[0].ID, State: api.OutcomeFailed, Detail: "catalog: no such app"}
	deadline := time.Now().Add(5 * time.Second)
	for {
		body = r.page(c)
		if strings.Contains(body, "Could not install") || time.Now().After(deadline) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !strings.Contains(body, "catalog: no such app") || !strings.Contains(body, "<code>briard app install home-assistant</code>") || !strings.Contains(body, "Try again") || strings.Contains(body, `http-equiv="refresh"`) {
		t.Errorf("a refused install is not surfaced with its reason, the CLI and a retry, or the page still polls: %s", body)
	}
	// Try again, and this time the host does it: the routes table lists HA, the ordinary card
	// (Starting… / the button gated on RUNNING) takes over and the install is forgotten.
	if resp := r.do("POST", "/install/home-assistant", c, nil); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("retry = %d", resp.StatusCode)
	}
	<-port.waiting
	tbl := routes.Table{Apps: []routes.App{{
		Name: "home-assistant", Hosts: []string{"briard-brave-elf-home-assistant.local"},
		Address: r.haURL.Hostname(), Health: "http://:" + r.haURL.Port() + "/manifest.json",
		Routes: []routes.Route{{Listen: routes.ListenName, To: "http://:" + r.haURL.Port()}},
	}}}
	raw, _ := json.Marshal(tbl)
	must(t, os.WriteFile(filepath.Join(r.dir, "routes.json"), raw, 0o644))
	port.answer <- api.DirectiveOutcome{State: api.OutcomeDone, Detail: "installed"}
	deadline = time.Now().Add(5 * time.Second)
	for {
		body = r.page(c)
		if strings.Contains(body, "Open Home Assistant") && !strings.Contains(body, "Installing") || time.Now().After(deadline) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !strings.Contains(body, "Open Home Assistant") || strings.Contains(body, "Installing") || strings.Contains(body, "Could not install") {
		t.Errorf("after a successful install the ordinary card did not take over: %s", body)
	}
	r.app.mu.Lock()
	left := len(r.app.installs)
	r.app.mu.Unlock()
	if left != 0 {
		t.Errorf("%d install records kept after the app was routed", left)
	}
	// A host with no admin port (an older host, a rig that is not briard's qemu) is surfaced as
	// such, with the CLI.
	must(t, os.Remove(filepath.Join(r.dir, "routes.json")))
	port.mu.Lock()
	port.noPort = true
	port.mu.Unlock()
	r.do("POST", "/install/home-assistant", c, nil)
	deadline = time.Now().Add(5 * time.Second)
	for {
		body = r.page(c)
		if strings.Contains(body, "no admin port") || time.Now().After(deadline) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !strings.Contains(body, "no admin port") || !strings.Contains(body, "<code>briard app install home-assistant</code>") {
		t.Errorf("a host without the port is not surfaced: %s", body)
	}
}

// The first run picks several: the chooser ticks Files and Home Assistant, the choice goes to the
// host as one install, Files first (being small) and nothing the catalog cannot install, the app
// on its way names the one behind it, and a failure on the second leaves the first installed and
// the second saying why.
func TestTheChooserInstallsASetAsOneAct(t *testing.T) {
	r := newRig(t)
	c := r.trust()
	cat := testCatalog()
	cat.Apps = append(cat.Apps, dashboard.CatalogApp{App: manifest.App{Name: "files", Title: "Files", Functionality: "Web file browser", Description: "Every app's files.", Icon: testIcon, Homepage: "https://example.org", Available: true}})
	r.hostLists(t, cat)
	must(t, os.Remove(filepath.Join(r.dir, "routes.json"))) // nothing installed yet
	port := newFakePort()
	r.app.port = port
	_, home := get(t, r, "/", c)
	for _, want := range []string{`action="/install"`, `name="app" value="files" checked`, `name="app" value="home-assistant" checked`, `name="app" value="mosquitto">`} {
		if !strings.Contains(home, want) {
			t.Errorf("the chooser lacks %q:\n%s", want, home)
		}
	}
	req, _ := http.NewRequest("POST", r.srv.URL+"/install", strings.NewReader(url.Values{"app": {"home-assistant", "files", "paperless-ngx"}}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(c)
	resp, err := noRedirect.Do(req)
	must(t, err)
	resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("install = %d, want 303", resp.StatusCode)
	}
	<-port.waiting
	port.mu.Lock()
	asked := append([]api.Directive(nil), port.asked...)
	port.mu.Unlock()
	if len(asked) != 1 || asked[0].Payload != "files home-assistant" {
		t.Fatalf("the host was asked %+v; want one install of files then home-assistant, and nothing it cannot install", asked)
	}
	_, home = get(t, r, "/", c)
	// One list: Files on its way, Home Assistant waiting behind it, and no card of their own.
	fileRow, waitRow := strings.Index(home, "Files <span"), strings.Index(home, `Home Assistant <span class="badge" data-variant="secondary">Waiting</span>`)
	if !strings.Contains(home, "<h2>Installing apps</h2>") || fileRow < 0 || waitRow < 0 || strings.Contains(home, `hx-get="/f/install`) || !strings.Contains(home, `hx-get="/f/apps-running"`) {
		t.Errorf("the page does not list Files on its way and Home Assistant waiting behind it:\n%s", home)
	}
	port.answer <- api.DirectiveOutcome{ID: asked[0].ID, State: api.OutcomeFailed, Detail: "installed files; home-assistant: did not start"}
	deadline := time.Now().Add(5 * time.Second)
	for {
		r.app.mu.Lock()
		st := r.app.installs["home-assistant"]
		settled := st != nil && st.Done
		r.app.mu.Unlock()
		if settled || time.Now().After(deadline) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	r.app.mu.Lock()
	fl, ha := r.app.installs["files"], r.app.installs["home-assistant"]
	r.app.mu.Unlock()
	if fl == nil || !fl.Done || fl.Failed || ha == nil || !ha.Failed || ha.Detail != "did not start" {
		t.Fatalf("after the act files=%+v home-assistant=%+v; want files done and home-assistant failed with its reason", fl, ha)
	}
}

// The serial port itself, a unix socket standing in for the character device: one JSON line out,
// the answer with the matching ID back, and other lines (an ID-less failure for someone else's
// half-line, another request's outcome) skipped.
func TestSerialPortSubmitMatchesTheOutcomeByID(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "port")
	ln, err := net.Listen("unix", sock)
	must(t, err)
	defer ln.Close()
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		rd := bufio.NewReader(conn)
		for {
			line, err := rd.ReadBytes('\n')
			if err != nil {
				return
			}
			if len(strings.TrimSpace(string(line))) == 0 {
				continue
			}
			var d api.Directive
			if json.Unmarshal(line, &d) != nil {
				continue
			}
			// Noise first, then the answer.
			json.NewEncoder(conn).Encode(api.DirectiveOutcome{State: api.OutcomeFailed, Detail: "bad request: half a line"})
			json.NewEncoder(conn).Encode(api.DirectiveOutcome{ID: "someone-else", State: api.OutcomeDone})
			json.NewEncoder(conn).Encode(api.DirectiveOutcome{ID: d.ID, State: api.OutcomeDone, Detail: "did " + d.Payload})
		}
	}()
	// The device is a character special file the test cannot fake; the wire it carries is
	// what the claim is about, so the port is opened onto the socket instead.
	p := &serialPort{open: func() (io.ReadWriteCloser, error) { return net.Dial("unix", sock) }}
	got, err := p.Submit(context.Background(), api.Directive{Kind: api.DirectiveAppInstall, Payload: "home-assistant"})
	must(t, err)
	if got.State != api.OutcomeDone || got.Detail != "did home-assistant" || got.ID == "" {
		t.Errorf("outcome = %+v; want the matching answer, with the ID Submit minted", got)
	}
	// The context cuts a read short: a host that never answers does not hold the caller forever.
	silent := filepath.Join(t.TempDir(), "silent")
	sl, err := net.Listen("unix", silent)
	must(t, err)
	defer sl.Close()
	go func() {
		c, _ := sl.Accept()
		if c != nil {
			<-time.After(10 * time.Second)
			c.Close()
		}
	}()
	quiet := &serialPort{open: func() (io.ReadWriteCloser, error) { return net.Dial("unix", silent) }}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if _, err := quiet.Submit(ctx, api.Directive{Kind: api.DirectiveAppInstall}); err == nil || ctx.Err() == nil {
		t.Errorf("Submit against a silent host returned %v before the context ended", err)
	}
	// And the real device path when it does not exist: the no-port error, by name.
	absent := &serialPort{path: filepath.Join(t.TempDir(), "absent")}
	if _, err := absent.Submit(context.Background(), api.Directive{Kind: api.DirectiveAppInstall}); err != errNoAdminPort {
		t.Errorf("Submit on an absent port = %v; want errNoAdminPort", err)
	}
}

// The wire is multiplexed: an install's request is open for minutes, the app page's reads go out
// beside it and come back first, and the install's answer still finds its request. A host that
// drops the wire fails every request waiting on it, and the next one reopens it.
func TestSerialPortCarriesAReadBesideAnInstall(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "port")
	ln, err := net.Listen("unix", sock)
	must(t, err)
	defer ln.Close()
	accepted := make(chan net.Conn, 2)
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			accepted <- conn
		}
	}()
	p := &serialPort{open: func() (io.ReadWriteCloser, error) { return net.Dial("unix", sock) }}
	install := make(chan api.DirectiveOutcome, 1)
	go func() {
		o, _ := p.Submit(context.Background(), api.Directive{ID: "inst", Kind: api.DirectiveAppInstall, Payload: "files"})
		install <- o
	}()
	conn := <-accepted
	rd := bufio.NewReader(conn)
	readID := func() string {
		for {
			line, err := rd.ReadBytes('\n')
			if err != nil {
				t.Errorf("host read: %v", err)
				return ""
			}
			var d api.Directive
			if json.Unmarshal(line, &d) == nil && d.ID != "" {
				return d.ID
			}
		}
	}
	if id := readID(); id != "inst" {
		t.Fatalf("first request on the wire = %q", id)
	}
	read := make(chan api.DirectiveOutcome, 1)
	go func() {
		o, _ := p.Submit(context.Background(), api.Directive{ID: "hist", Kind: api.DirectiveAppMembers, Payload: "mosquitto"})
		read <- o
	}()
	if id := readID(); id != "hist" {
		t.Fatalf("the read did not reach the wire while the install was open: %q", id)
	}
	json.NewEncoder(conn).Encode(api.DirectiveOutcome{ID: "hist", State: api.OutcomeDone, Detail: "rows"})
	select {
	case o := <-read:
		if o.Detail != "rows" {
			t.Errorf("read outcome = %+v", o)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the read waited on the install")
	}
	json.NewEncoder(conn).Encode(api.DirectiveOutcome{ID: "inst", State: api.OutcomeDone, Detail: "installed"})
	if o := <-install; o.Detail != "installed" {
		t.Errorf("install outcome = %+v", o)
	}
	// The host drops the wire under a waiting request: it fails, and the next request reopens.
	gone := make(chan error, 1)
	go func() {
		_, err := p.Submit(context.Background(), api.Directive{ID: "lost", Kind: api.DirectiveAppMembers})
		gone <- err
	}()
	if id := readID(); id != "lost" {
		t.Fatalf("request on the wire = %q", id)
	}
	conn.Close()
	if err := <-gone; err == nil {
		t.Error("a request on a dropped wire did not fail")
	}
	again := make(chan api.DirectiveOutcome, 1)
	go func() {
		o, _ := p.Submit(context.Background(), api.Directive{ID: "again", Kind: api.DirectiveAppMembers})
		again <- o
	}()
	conn2 := <-accepted
	defer conn2.Close()
	rd = bufio.NewReader(conn2)
	if id := readID(); id != "again" {
		t.Fatalf("request after the drop = %q", id)
	}
	json.NewEncoder(conn2).Encode(api.DirectiveOutcome{ID: "again", State: api.OutcomeDone})
	if o := <-again; o.ID != "again" {
		t.Errorf("outcome after reopening = %+v", o)
	}
}

// virtioPort is what the guest sees of a virtio-serial port, as measured on a VM (qemu's
// socket chardev, the host end dropped and re-dialled as an agent restart does): a read with
// nothing waiting is an end of file while no host is connected; a write waits for a host and goes
// to whichever connects next; closing the device cancels a write still waiting.
type virtioPort struct {
	mu      sync.Mutex
	cond    *sync.Cond
	host    bool
	sent    []string // the IDs that reached a host, in order
	toGuest []byte
}

type virtioOpener struct {
	p      *virtioPort
	closed bool
}

func newVirtioPort() *virtioPort {
	p := &virtioPort{}
	p.cond = sync.NewCond(&p.mu)
	return p
}

func (p *virtioPort) set(host bool) {
	p.mu.Lock()
	p.host = host
	p.cond.Broadcast()
	p.mu.Unlock()
}

func (p *virtioPort) answer(id string) {
	b, _ := json.Marshal(api.DirectiveOutcome{ID: id, State: api.OutcomeDone})
	p.mu.Lock()
	p.toGuest = append(append(p.toGuest, b...), '\n')
	p.cond.Broadcast()
	p.mu.Unlock()
}

func (p *virtioPort) reached(id string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, s := range p.sent {
		if s == id {
			return true
		}
	}
	return false
}

func (o *virtioOpener) Read(b []byte) (int, error) {
	p := o.p
	p.mu.Lock()
	defer p.mu.Unlock()
	for {
		switch {
		case o.closed:
			return 0, os.ErrClosed
		case len(p.toGuest) > 0:
			n := copy(b, p.toGuest)
			p.toGuest = p.toGuest[n:]
			return n, nil
		case !p.host:
			return 0, io.EOF
		}
		p.cond.Wait()
	}
}

func (o *virtioOpener) Write(b []byte) (int, error) {
	p := o.p
	p.mu.Lock()
	defer p.mu.Unlock()
	for !p.host && !o.closed {
		p.cond.Wait()
	}
	if o.closed {
		return 0, os.ErrClosed
	}
	var d api.Directive
	if json.Unmarshal([]byte(strings.TrimSpace(string(b))), &d) == nil {
		p.sent = append(p.sent, d.ID)
	}
	p.cond.Broadcast()
	return len(b), nil
}

func (o *virtioOpener) Close() error {
	o.p.mu.Lock()
	o.closed = true
	o.p.cond.Broadcast()
	o.p.mu.Unlock()
	return nil
}

// A host agent restarting under the dashboard: a request the old host held is reported
// as possibly not done; one asked while no host is there fails at once and never reaches the next
// host, which would otherwise run it while the page says it failed; and once the host is back the
// next request runs.
func TestSerialPortAcrossAHostRestart(t *testing.T) {
	port := newVirtioPort()
	port.set(true)
	p := &serialPort{open: func() (io.ReadWriteCloser, error) { return &virtioOpener{p: port}, nil }}
	submit := func(id string) <-chan error {
		done := make(chan error, 1)
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			_, err := p.Submit(ctx, api.Directive{ID: id, Kind: api.DirectiveBackupList})
			done <- err
		}()
		return done
	}
	waitSent := func(id string) {
		for deadline := time.Now().Add(5 * time.Second); !port.reached(id); time.Sleep(time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("%s never reached the host", id)
			}
		}
	}

	before := submit("before")
	waitSent("before")
	port.answer("before")
	if err := <-before; err != nil {
		t.Fatalf("with the host there: %v", err)
	}

	held := submit("held")
	waitSent("held")
	port.set(false) // the old agent leaves with it unanswered
	if err := <-held; err != errHostLeft {
		t.Errorf("a request the leaving host held = %v; want errHostLeft", err)
	}

	away := submit("away")
	time.AfterFunc(300*time.Millisecond, func() { port.set(true) }) // the new agent dials
	select {
	case err := <-away:
		if err != errHostAway {
			t.Errorf("a request with no host = %v; want errHostAway", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a request with no host never returned")
	}
	time.Sleep(400 * time.Millisecond)
	if port.reached("away") {
		t.Error("a request the page reported unsent reached the next host")
	}

	after := submit("after")
	waitSent("after")
	port.answer("after")
	if err := <-after; err != nil {
		t.Errorf("after the host came back: %v", err)
	}
}
