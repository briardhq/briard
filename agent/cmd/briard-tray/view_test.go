package main

import (
	"context"
	"fmt"
	"io/fs"
	"strings"
	"testing"
	"time"

	"briard.io/agent/host"
)

// leaseRefused is the agent's refusal as the status carries it: the lease's reason, then its fix.
const leaseRefused = "your router leases Briard nothing of its own: it offered 192.168.7.144, the address of the machine Briard runs on; " +
	"pick a free address outside your router's DHCP range and run `briard config set vip <address>/24` in a terminal opened as administrator"

// Every reading the poll can make, and what the icon shows for it.
func TestShow(t *testing.T) {
	refused := fmt.Errorf("%w: %w", host.ErrNoAgent, fs.ErrPermission)
	absent := fmt.Errorf("%w: no such file", host.ErrNoAgent)
	for _, tc := range []struct {
		name string
		r    reading
		want view
	}{
		{"serving", reading{status: host.LocalStatus{Serving: true}},
			view{state: serving, tip: "Briard is running", action: "stop"}},
		{"an alert needing attention", reading{status: host.LocalStatus{Serving: true, Attention: 1}},
			view{state: degraded, tip: "1 alert needs your attention", action: "stop", open: 1}},
		{"two", reading{status: host.LocalStatus{Attention: 2}},
			view{state: degraded, tip: "2 alerts need your attention", action: "stop", open: 2}},
		{"not serving", reading{status: host.LocalStatus{}},
			view{state: degraded, tip: "Briard is not serving right now", action: "stop"}},
		{"updating", reading{status: host.LocalStatus{Serving: true, Updating: true, Attention: 1}},
			view{state: working, tip: "Briard is updating", action: "stop", open: 1}},
		{"no address", reading{status: host.LocalStatus{Attention: 1, Refused: leaseRefused}},
			view{state: degraded, tip: "Briard cannot take an address on your network", action: "stop", open: 1}},
		{"the driver off", reading{status: host.LocalStatus{Serving: true, Attention: 1, DriverOff: true}},
			view{state: degraded, tip: "Briard's network driver is turned off", action: "stop", open: 1, driver: true}},
		{"refused", reading{refusal: "this machine has no usable network device: no wired or wireless adapter is up"},
			view{state: degraded, tip: "this machine has no usable network device: no wired or wireless adapter is up", action: "stop"}},
		{"stopped", reading{err: absent, down: true},
			view{state: stopped, tip: "Briard is stopped", action: "start"}},
		{"stopped to be updated", reading{err: absent, down: true, update: true},
			view{state: working, tip: "Briard is updating"}},
		{"starting, no door yet", reading{err: absent},
			view{state: working, tip: "Briard is starting"}},
		{"bringing its VM up", reading{err: context.DeadlineExceeded},
			view{state: working, tip: "Briard is starting"}},
		{"another account's", reading{err: refused, down: true},
			view{state: stopped, tip: "Briard was installed by another account on this computer"}},
		{"stop asked, still up", reading{status: host.LocalStatus{Serving: true}, pending: "stop"},
			view{state: working, tip: "Briard is stopping"}},
		{"stop asked, door gone", reading{err: absent, pending: "stop"},
			view{state: working, tip: "Briard is stopping"}},
		{"stop landed", reading{err: absent, down: true, pending: "stop"},
			view{state: stopped, tip: "Briard is stopped", action: "start"}},
		{"start asked", reading{err: absent, down: true, pending: "start"},
			view{state: working, tip: "Briard is starting"}},
		{"start landed", reading{status: host.LocalStatus{Serving: true}, pending: "start"},
			view{state: serving, tip: "Briard is running", action: "stop"}},
	} {
		if got := show(tc.r); got != tc.want {
			t.Errorf("%s: %+v, want %+v", tc.name, got, tc.want)
		}
	}
}

// A toast is more alerts needing attention than the last answer said -- never the first answer, never a poll
// that got none, never fewer.
func TestToast(t *testing.T) {
	one := &host.LocalStatus{Attention: 1}
	for _, tc := range []struct {
		name string
		prev *host.LocalStatus
		r    reading
		want bool
	}{
		{"first answer", nil, reading{status: host.LocalStatus{Attention: 3}}, false},
		{"a new one", one, reading{status: host.LocalStatus{Attention: 2}}, true},
		{"same", one, reading{status: host.LocalStatus{Attention: 1}}, false},
		{"resolved", one, reading{status: host.LocalStatus{}}, false},
		{"no answer", one, reading{err: host.ErrNoAgent, status: host.LocalStatus{Attention: 5}}, false},
	} {
		if got := toast(tc.prev, tc.r); got != tc.want {
			t.Errorf("%s: toast = %t, want %t", tc.name, got, tc.want)
		}
	}
}

// The driver being off is said once, and at the first answer too.
func TestDriverToast(t *testing.T) {
	off := reading{status: host.LocalStatus{Serving: true, DriverOff: true}}
	for _, tc := range []struct {
		name string
		prev *host.LocalStatus
		r    reading
		want bool
	}{
		{"first answer", nil, off, true},
		{"turned off now", &host.LocalStatus{}, off, true},
		{"said before", &off.status, off, false},
		{"on", nil, reading{status: host.LocalStatus{Serving: true}}, false},
		{"no answer", nil, reading{err: host.ErrNoAgent}, false},
	} {
		if got := driverToast(tc.prev, tc.r); (got != "") != tc.want {
			t.Errorf("%s: %q", tc.name, got)
		}
	}
}

// A Start menu click, against every reading the poll can make: the page once Briard serves,
// whatever else is open; one start of a cleanly stopped Briard, and the restart note when that
// start ends in a clean stop; the other account's refusal at once; and patience for everything
// in between, up to the bound.
func TestLaunch(t *testing.T) {
	refused := fmt.Errorf("%w: %w", host.ErrNoAgent, fs.ErrPermission)
	absent := fmt.Errorf("%w: no such file", host.ErrNoAgent)
	stopped := reading{err: absent, down: true}
	for _, tc := range []struct {
		name    string
		r       reading
		started bool
		waited  time.Duration
		want    step
		says    string
	}{
		{"serving", reading{status: host.LocalStatus{Serving: true}}, false, 0, openPage, ""},
		{"serving with an alert open", reading{status: host.LocalStatus{Serving: true, Attention: 2}}, true, time.Minute, openPage, ""},
		{"no address, at once", reading{status: host.LocalStatus{Attention: 1, Refused: leaseRefused}}, true, 30 * time.Second, failWith, "cannot serve your home: your router leases Briard nothing"},
		{"no address, with the fix", reading{status: host.LocalStatus{Attention: 1, Refused: leaseRefused}}, false, 0, failWith, "config set vip"},
		{"the driver off", reading{status: host.LocalStatus{Serving: true, DriverOff: true}}, false, 0, askDriver, ""},
		{"stopped", stopped, false, 0, startIt, ""},
		{"stopped again after this click's start", stopped, true, 5 * time.Second, failWith, "Restart Windows"},
		{"another account's", reading{err: refused}, false, 0, failWith, "another account"},
		{"starting, not answering yet", reading{err: absent}, true, time.Minute, waitFor, ""},
		{"the VM coming up", reading{status: host.LocalStatus{}}, true, 2 * time.Minute, waitFor, ""},
		{"finishing its install", reading{refusal: "busy: briard is finishing its install: fetching the VM image"}, true, 5 * time.Minute, waitFor, ""},
		{"an update swapping it", reading{err: absent, down: true, update: true}, false, time.Minute, waitFor, ""},
		{"still finishing at the bound", reading{refusal: "busy: briard is finishing its install: fetching the VM image"}, true, launchBound + time.Second, failWith, "finishing its install"},
	} {
		got, says := launch(tc.r, tc.started, tc.waited)
		if got != tc.want || !strings.Contains(says, tc.says) || (tc.says == "") != (says == "") {
			t.Errorf("%s: launch = %v %q; want %v saying %q", tc.name, got, says, tc.want, tc.says)
		}
	}
}

// An update on offer is a menu line, never the icon's state: the app and its version for one,
// the count for more, nothing while the agent does not answer.
func TestUpdatesLine(t *testing.T) {
	ha := host.AppUpdate{Name: "home-assistant", Title: "Home Assistant", Version: "2026.10.1"}
	mq := host.AppUpdate{Name: "mosquitto", Title: "Mosquitto", Version: "2.1.3"}
	for _, tc := range []struct {
		name string
		r    reading
		want view
	}{
		{"one", reading{status: host.LocalStatus{Serving: true, Updates: []host.AppUpdate{ha}}},
			view{state: serving, tip: "Briard is running", action: "stop", updates: "Update available: Home Assistant 2026.10.1"}},
		{"two, with an alert", reading{status: host.LocalStatus{Serving: true, Attention: 1, Updates: []host.AppUpdate{ha, mq}}},
			view{state: degraded, tip: "1 alert needs your attention", action: "stop", open: 1, updates: "2 app updates available"}},
		{"no answer", reading{err: host.ErrNoAgent, status: host.LocalStatus{Updates: []host.AppUpdate{ha}}},
			view{state: working, tip: "Briard is starting"}},
	} {
		if got := show(tc.r); got != tc.want {
			t.Errorf("%s: %+v, want %+v", tc.name, got, tc.want)
		}
	}
}

// An offer is news once: the first answer never, an offer already made never, a new version of
// one already offered yes, and a poll that got no answer never.
func TestOfferToast(t *testing.T) {
	old := host.AppUpdate{Name: "home-assistant", Title: "Home Assistant", Version: "2026.10.1"}
	newer := host.AppUpdate{Name: "home-assistant", Title: "Home Assistant", Version: "2026.11.0"}
	prev := &host.LocalStatus{Updates: []host.AppUpdate{old}}
	for _, tc := range []struct {
		name string
		prev *host.LocalStatus
		r    reading
		want string
	}{
		{"first answer", nil, reading{status: host.LocalStatus{Updates: []host.AppUpdate{old}}}, ""},
		{"already offered", prev, reading{status: host.LocalStatus{Updates: []host.AppUpdate{old}}}, ""},
		{"a newer version", prev, reading{status: host.LocalStatus{Updates: []host.AppUpdate{newer}}}, "Home Assistant 2026.11.0 is available. Click to open Briard and update it."},
		{"taken", prev, reading{status: host.LocalStatus{}}, ""},
		{"no answer", prev, reading{err: host.ErrNoAgent, status: host.LocalStatus{Updates: []host.AppUpdate{newer}}}, ""},
	} {
		if got := offerToast(tc.prev, tc.r); got != tc.want {
			t.Errorf("%s: offerToast = %q, want %q", tc.name, got, tc.want)
		}
	}
}
