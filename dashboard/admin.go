package main

// The dashboard's end of the host's admin port, and the app installs it asks for.
//
// Every act the page asks of the host -- an install, an undo, a backup's run or setting, a name
// claim, a wish, a Dismiss -- is a host directive pressed from inside the guest, written as one
// JSON line (the protocol `briard` speaks to the host's admin socket) to the second virtio-serial
// port (shared/dashboard.AdminPortDev), with the outcome read back. The dashboard relays and
// decides nothing. The host answers through the same dispatch the CLI and the cloud go through,
// and accepts from this port only what stays inside the guest.

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"briard.io/agent/files"
	"briard.io/shared/api"
)

// adminPort relays one directive to the host and returns its outcome. The real one is the
// serial port; tests hand in a fake.
type adminPort interface {
	Submit(ctx context.Context, d api.Directive) (api.DirectiveOutcome, error)
}

// serialPort is the real port: the character device, opened once, kept open and multiplexed by
// ID -- a virtio-serial port has one opener, an install's request is open for minutes, and the app
// page's History and Storage are reads the host answers beside it. One reader hands each answer
// to the request that sent its fresh ID and skips any other line (the host deliberately answers a
// stale half-line from a dashboard that died mid-write with an ID-less failure).
//
// The host end goes away whenever the host agent restarts (an update, a crash), for as long as
// its bring-up takes. The guest sees an end of file on the port, and a write made meanwhile waits
// in the guest's kernel for whichever host connects next. So a request is written outside the
// lock: at the end of file the reader tells every waiting request and closes the wire, and the
// close cancels a write still waiting, unsent. A request asked while the host is away fails at
// once and never reaches the next host; one the host had and left unanswered is reported as
// possibly not done. The next request reopens the wire.
type serialPort struct {
	path string
	// open is how the wire is reached: the character device by default; a test dials a socket.
	open func() (io.ReadWriteCloser, error)
	mu   sync.Mutex
	f    io.ReadWriteCloser                   // the open wire, nil until a request opens it
	wait map[string]chan api.DirectiveOutcome // the requests on it, by ID
}

// errNoAdminPort is a host that offers no port: an older host agent, or a guest not launched by
// briard's own qemu (the hermetic rigs). Surfaced as such; the CLI is the same request typed.
var errNoAdminPort = errors.New("this node's host offers no admin port")

// errHostAway is a request written while the host agent was away: nothing reached the host.
// errHostLeft is one the host had and left without answering: it may or may not have been done.
var (
	errHostAway = errors.New("Briard is restarting and did not get this; try again in a moment")
	errHostLeft = errors.New("Briard restarted before it answered, so this may not have happened; check, then try again")
)

func (p *serialPort) openDevice() (io.ReadWriteCloser, error) {
	f, err := os.OpenFile(p.path, os.O_RDWR, 0)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, errNoAdminPort
		}
		return nil, err
	}
	return f, nil
}

func (p *serialPort) Submit(ctx context.Context, d api.Directive) (api.DirectiveOutcome, error) {
	if d.ID == "" {
		id, err := newSecret()
		if err != nil {
			return api.DirectiveOutcome{}, err
		}
		d.ID = id[:16]
	}
	raw, err := json.Marshal(d)
	if err != nil {
		return api.DirectiveOutcome{}, err
	}
	answer := make(chan api.DirectiveOutcome, 1)
	p.mu.Lock()
	if p.f == nil {
		open := p.open
		if open == nil {
			open = p.openDevice
		}
		f, err := open()
		if err != nil {
			p.mu.Unlock()
			return api.DirectiveOutcome{}, err
		}
		p.f, p.wait = f, map[string]chan api.DirectiveOutcome{}
		go p.read(f)
	}
	f := p.f
	p.wait[d.ID] = answer
	p.mu.Unlock()
	// A leading newline ends whatever a previous writer left unfinished on the line. A failed
	// write sent nothing: the line is one write, and the reader's close cancels it while it waits.
	if _, err := f.Write(append(append([]byte{'\n'}, raw...), '\n')); err != nil {
		p.mu.Lock()
		delete(p.wait, d.ID)
		p.mu.Unlock()
		log.Printf("dashboard: write to the admin port: %v", err)
		return api.DirectiveOutcome{}, errHostAway
	}
	select {
	case o, ok := <-answer:
		if !ok {
			return api.DirectiveOutcome{}, errHostLeft
		}
		return o, nil
	case <-ctx.Done():
		// The host's late answer finds no one waiting and is skipped.
		p.mu.Lock()
		if p.wait != nil {
			delete(p.wait, d.ID)
		}
		p.mu.Unlock()
		return api.DirectiveOutcome{}, ctx.Err()
	}
}

// read is the wire's one reader: every answer to the request that sent its ID, until the wire
// ends -- the host left -- then every request still waiting is told, the wire is closed (which
// cancels a write still waiting for a host), and the next request opens it again.
func (p *serialPort) read(f io.ReadWriteCloser) {
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		var o api.DirectiveOutcome
		if err := json.Unmarshal(sc.Bytes(), &o); err != nil || o.ID == "" {
			continue
		}
		p.mu.Lock()
		answer := p.wait[o.ID]
		delete(p.wait, o.ID)
		p.mu.Unlock()
		if answer != nil {
			answer <- o
		}
	}
	p.mu.Lock()
	if p.f == f {
		for _, answer := range p.wait {
			close(answer)
		}
		p.f, p.wait = nil, nil
	}
	p.mu.Unlock()
	_ = f.Close()
}

// install is one app install the dashboard asked the host for, from the click until the routes
// table lists the app (or the host said no). Update: the Update button on an installed app -- the
// same directive, since an update is an install over what runs; the card says "updating" instead
// of turning back into a chooser.
type install struct {
	Started time.Time
	Update  bool
	Done    bool
	Failed  bool
	Detail  string
	Report  string // the host's record of the failure, "" for a refusal (report.go)
	// Set is the act this install is part of, in the host's order (requestInstallSet); nil for
	// one app alone.
	Set []string
}

// installView is the card's view of it. Updated: an update finished well while the host's view
// still offers it -- the offer is hidden until the host's next push takes it away. Waiting: it is
// in a set, behind an app still on its way.
type installView struct {
	Running bool
	Update  bool
	Updated bool
	Failed  bool
	Waiting bool
	Detail  string
	Report  string
	Since   string
	// Progress is the pull so far; nil when no download is on: the host clears its record once
	// the images are in, and an image already here is never downloaded.
	Progress *progressView
	// Next names the apps waiting behind this one, for the card of the one on its way.
	Next string
}

// Phase is the install's one word: waiting behind another app of its set, downloading while
// bytes are still arriving, and installing for the rest -- the last layers unpacked, the app
// started and checked, none of which has a fraction to show.
func (v installView) Phase() string {
	switch {
	case v.Waiting:
		return "Waiting"
	case v.Progress != nil && !v.Progress.Received:
		return "Downloading"
	}
	return "Installing"
}

// requestInstall is the Install button, and with update the Update button: one install in flight
// per app, relayed in the background because a pull runs minutes and a browser should not hold a
// request that long; the page shows the state and refreshes itself. An update is asked only of an
// app the host's view offers one for; the host decides again.
func (a *app) requestInstall(w http.ResponseWriter, r *http.Request, name string, update bool) {
	switch {
	case update && !a.offered(name):
		http.Error(w, "the catalog offers no update for that app\n", http.StatusNotFound)
		return
	case !update && !a.installable(name):
		http.Error(w, "the catalog has no manifest for that app\n", http.StatusNotFound)
		return
	}
	a.mu.Lock()
	if cur, ok := a.installs[name]; ok && !cur.Done {
		a.mu.Unlock()
		http.Redirect(w, r, back(r), http.StatusSeeOther)
		return
	}
	a.installs[name] = &install{Started: a.now(), Update: update}
	a.mu.Unlock()
	go func() {
		// The pull is bounded on the host; this is the ceiling on waiting for its answer.
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Minute)
		defer cancel()
		o, err := a.port.Submit(ctx, api.Directive{Kind: api.DirectiveAppInstall, Payload: name})
		a.mu.Lock()
		defer a.mu.Unlock()
		st := a.installs[name]
		st.Done = true
		switch {
		case err != nil:
			st.Failed, st.Detail = true, err.Error()
		case o.State != api.OutcomeDone:
			st.Failed, st.Detail, st.Report = true, o.Detail, o.Report
		}
		log.Printf("dashboard: install %s (update=%v): outcome=%+v err=%v", name, update, o, err)
	}()
	http.Redirect(w, r, back(r), http.StatusSeeOther)
}

// requestInstallSet is the chooser's one Install button: every app it ticked, as one directive the
// host installs in order -- one act, because a second act while one runs is refused "busy", and a
// queue here would be a second place holding the household's intent that dies with this process.
// Files goes first when it is ticked: it is small, so something works within seconds.
func (a *app) requestInstallSet(w http.ResponseWriter, r *http.Request, picked []string) {
	var names []string
	for _, n := range picked {
		if a.installable(n) && !slices.Contains(names, n) {
			names = append(names, n)
		}
	}
	if len(names) == 0 {
		http.Error(w, "pick at least one app the catalog has a manifest for\n", http.StatusBadRequest)
		return
	}
	slices.SortStableFunc(names, func(x, y string) int {
		switch {
		case x == files.Name && y != files.Name:
			return -1
		case y == files.Name && x != files.Name:
			return 1
		}
		return 0
	})
	a.mu.Lock()
	for _, n := range names {
		if cur, ok := a.installs[n]; ok && !cur.Done {
			a.mu.Unlock()
			http.Redirect(w, r, back(r), http.StatusSeeOther)
			return
		}
	}
	for _, n := range names {
		a.installs[n] = &install{Started: a.now(), Set: names}
	}
	a.mu.Unlock()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Minute)
		defer cancel()
		o, err := a.port.Submit(ctx, api.Directive{Kind: api.DirectiveAppInstall, Payload: strings.Join(names, " ")})
		a.mu.Lock()
		defer a.mu.Unlock()
		// The host names the one that failed after those it installed ("installed a, b; c: why"):
		// that one says why, the ones before it are done, and the ones after were never tried.
		failed, why := "", ""
		switch {
		case err != nil:
			failed, why = names[0], err.Error()
		case o.State != api.OutcomeDone:
			rest := o.Detail
			if i := strings.Index(rest, "; "); strings.HasPrefix(rest, "installed ") && i >= 0 {
				rest = rest[i+2:]
			}
			failed, why = names[0], o.Detail
			for _, n := range names {
				if strings.HasPrefix(rest, n+": ") {
					failed, why = n, strings.TrimPrefix(rest, n+": ")
				}
			}
		}
		tried := true
		for _, n := range names {
			st := a.installs[n]
			switch {
			case !tried:
				delete(a.installs, n)
			case n == failed:
				st.Done, st.Failed, st.Detail, st.Report = true, true, why, o.Report
				tried = false
			default:
				st.Done = true
			}
		}
		log.Printf("dashboard: install %v: outcome=%+v err=%v", names, o, err)
	}()
	http.Redirect(w, r, back(r), http.StatusSeeOther)
}

// installState is what the card shows for an app, nil when nothing was asked. A successful
// install is forgotten once the routes table lists the app, a successful update once the host's
// view no longer offers it; the card's ordinary states take over from there.
func (a *app) installState(name string, routed, offered bool) *installView {
	a.mu.Lock()
	defer a.mu.Unlock()
	st, ok := a.installs[name]
	if !ok {
		return nil
	}
	if st.Done && !st.Failed && routed && !(st.Update && offered) {
		delete(a.installs, name)
		return nil
	}
	v := &installView{Running: !st.Done, Update: st.Update, Updated: st.Done && !st.Failed && st.Update,
		Failed: st.Failed, Detail: st.Detail, Report: st.Report, Since: st.Started.In(zone()).Format("15:04")}
	if v.Running && st.Set != nil {
		// The host installs a set in its order, so the table says where it is: a member it lists
		// is installed (its own card shows it); of the rest the first is on its way and the others
		// wait their turn. The end of the act settles each as done or failed.
		if routed {
			return nil
		}
		routedNow := routedNames(a.routesPath)
		for _, n := range st.Set {
			if n == name {
				break
			}
			if !slices.Contains(routedNow, n) {
				v.Waiting = true
			}
		}
	}
	if v.Running && !v.Waiting {
		v.Progress = a.pullProgress(name)
	}
	return v
}
