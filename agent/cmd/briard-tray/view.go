// briard-tray is the Windows notification-area icon: it runs as the person who installed briard,
// unelevated, at their logon, and everything it does goes through the agent's local admin door
// -- the socket `briard` itself uses, which admits that one account (host.restrictDoor) -- so its
// clicks never ask for elevation. It reads the node's state with the status directive, opens the
// dashboard with a one-time link from the dashboard directive, and stops and starts briard the
// way `briard stop` and `briard start` do.
//
// This file is what the icon shows for what it read, kept apart from the Windows calls that show
// it, so the decision is testable anywhere.
package main

import (
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"time"

	"briard.io/agent/host"
)

// state is the icon: one of four.
type state int

const (
	serving  state = iota
	degraded       // something is wrong: an alert needs attention, or the node is not serving
	stopped        // briard is stopped, or this account cannot reach it
	working        // briard is updating, starting, or doing what was just asked of it
)

// reading is one poll: the status answer, or why there was none.
type reading struct {
	status  host.LocalStatus
	err     error  // the status directive's failure; nil when status is the answer
	down    bool   // with err: the agent's Windows service is stopped by a clean exit
	update  bool   // with err: a self-update's files are on disk beside the agent (staged, or swapped in)
	refusal string // the agent answered, and said no (the reason): a node with no network refuses every directive
	pending string // a stop or start this tray asked for and has not seen land: "stop", "start"
}

// view is what the icon shows for a reading: its state, its tooltip, and the one action its
// menu offers beside Open Briard -- "stop", "start", or "" while one is in flight.
type view struct {
	state  state
	tip    string
	action string
	open   int // alerts needing attention, for the menu's count; 0 hides it
	// updates is the menu's line for the apps' updates on offer, "" for none: an offer, not a
	// fault, so it never touches the icon's state.
	updates string
	// driver offers to turn the network driver on again, which Briard turned off.
	driver bool
}

func show(r reading) view {
	v := look(r)
	if r.err == nil && r.refusal == "" {
		v.updates = updatesLine(r.status.Updates)
		v.driver = r.status.DriverOff
	}
	return v
}

// look is the icon, its tooltip and its action for a reading.
func look(r reading) view {
	switch {
	case r.pending == "stop" && !(r.err != nil && r.down):
		return view{state: working, tip: "Briard is stopping"}
	case r.pending == "start" && r.err != nil:
		return view{state: working, tip: "Briard is starting"}
	case r.err != nil && errors.Is(r.err, fs.ErrPermission):
		return view{state: stopped, tip: "Briard was installed by another account on this computer"}
	case r.refusal != "":
		return view{state: degraded, tip: tip(r.refusal), action: "stop"}
	case r.err != nil && r.update:
		// The update stops the agent to swap it, and starts it again: not a stop to undo.
		return view{state: working, tip: "Briard is updating"}
	case r.err != nil && r.down:
		return view{state: stopped, tip: "Briard is stopped", action: "start"}
	case r.err != nil && errors.Is(r.err, host.ErrNoAgent):
		// Not answering, yet not cleanly stopped: starting, or restarting after a failure, which
		// the service manager is already doing.
		return view{state: working, tip: "Briard is starting"}
	case r.err != nil:
		// The door is there and nothing answered in time: the agent is bringing its VM up.
		return view{state: working, tip: "Briard is starting"}
	case r.status.Updating:
		return view{state: working, tip: "Briard is updating", action: "stop", open: r.status.Attention}
	case r.status.DriverOff:
		return view{state: degraded, tip: "Briard's network driver is turned off", action: "stop", open: r.status.Attention}
	case r.status.Refused != "":
		return view{state: degraded, tip: "Briard cannot take an address on your network", action: "stop", open: r.status.Attention}
	case r.status.Attention > 0:
		return view{state: degraded, tip: alerts(r.status.Attention), action: "stop", open: r.status.Attention}
	case !r.status.Serving:
		return view{state: degraded, tip: "Briard is not serving right now", action: "stop"}
	}
	return view{state: serving, tip: "Briard is running", action: "stop"}
}

// tip fits a sentence in a notification-area tooltip, which Windows cuts at 127 characters.
func tip(s string) string {
	if r := []rune(s); len(r) > 120 {
		return string(r[:119]) + "…"
	}
	return s
}

// alerts is the count as a person reads it.
func alerts(n int) string {
	if n == 1 {
		return "1 alert needs your attention"
	}
	return fmt.Sprintf("%d alerts need your attention", n)
}

// toast reports whether a reading after prev is news worth a notification: more alerts needing
// attention than the last answer said. The first answer is never news -- what needed it at logon
// is on the icon -- and a poll that got no answer neither raises nor clears one.
func toast(prev *host.LocalStatus, r reading) bool {
	return r.err == nil && prev != nil && r.status.Attention > prev.Attention
}

// driverToast is the notification that Briard has turned the network driver off, "" for none. Unlike
// an alert it is news on the first answer too: Windows has just crashed for it and started again, and
// nothing of the household's can be reached.
func driverToast(prev *host.LocalStatus, r reading) string {
	if r.err != nil || r.refusal != "" || !r.status.DriverOff || prev != nil && prev.DriverOff {
		return ""
	}
	return "Windows crashed in the network driver Briard uses, so Briard turned it off. Your apps cannot be reached. Click here to turn it on again."
}

// launchBound is how long a Start menu click waits for the dashboard before saying why it has
// not opened: the first start downloads the guest image, which is minutes on a slow line.
const launchBound = 10 * time.Minute

// step is what a Start menu click does next, decided against each poll (launch).
type step int

const (
	waitFor   step = iota // keep waiting: Briard is starting, finishing its install, or updating
	openPage              // Briard serves: open the page
	startIt               // Briard is cleanly stopped: start it, once
	failWith              // say why, in a message box, and stop waiting
	askDriver             // the network driver is off: ask whether to turn it on (driverQuestion)
)

// restartNote is what a click says when the start it made ended in a clean stop. That is the
// restart gate's refusal: the gate is the one way the agent ends cleanly at its start, and every
// other early end is an error, which the service manager restarts -- so a start that holds
// is not stopped, and one that fails is not clean. The tray cannot read the gate's own record:
// it lives where only the Windows service and an elevated administrator can.
const restartNote = "Windows has not restarted since Briard was installed. Restart Windows (Restart, " +
	"not Shut down) to finish the install; Briard starts by itself afterwards."

// driverQuestion is asked in the dashboard's place while the network driver is off: nothing in the
// guest can be reached then, the dashboard with the rest.
const driverQuestion = "Windows crashed in the network driver Briard uses more than once, so Briard turned it off. " +
	"Your apps cannot be reached without it.\n\nTurn it on again? Windows may crash again."

// launch is a Start menu click's next step after a poll: the page once Briard serves, a start if
// it is cleanly stopped and this click has not started it, and words when it cannot go on --
// at once when the agent says it cannot serve until the household acts, which no wait ends.
// started says this click's start has returned; waited is how long the click has waited.
func launch(r reading, started bool, waited time.Duration) (step, string) {
	switch {
	case r.err != nil && errors.Is(r.err, fs.ErrPermission):
		return failWith, "Briard was installed by another account on this computer, and only that account can open it here."
	case r.err == nil && r.refusal == "" && r.status.DriverOff: // whose own health, asked inside it, is fine
		return askDriver, ""
	case r.err == nil && r.refusal == "" && r.status.Serving:
		return openPage, ""
	case r.err == nil && r.refusal == "" && r.status.Refused != "":
		return failWith, "Briard cannot serve your home: " + r.status.Refused + "."
	case r.err != nil && r.down && !r.update && started:
		return failWith, restartNote
	case r.err != nil && r.down && !r.update:
		return startIt, ""
	case waited > launchBound:
		return failWith, "Briard is not ready after " + launchBound.String() + ": " + show(r).tip + ". Try again in a few minutes."
	}
	return waitFor, ""
}

// updatesLine is the menu's line for the updates on offer: the app and its version when there
// is one, the count when there are more.
func updatesLine(us []host.AppUpdate) string {
	switch len(us) {
	case 0:
		return ""
	case 1:
		return "Update available: " + us[0].Title + " " + us[0].Version
	}
	return fmt.Sprintf("%d app updates available", len(us))
}

// offerToast is the notification for an update the last answer did not offer, "" for none. As
// with alerts the first answer is never news -- what was on offer at logon is in the menu -- and
// a poll that got no answer offers nothing new. One update is named; the menu holds the rest.
func offerToast(prev *host.LocalStatus, r reading) string {
	if r.err != nil || r.refusal != "" || prev == nil {
		return ""
	}
	for _, u := range r.status.Updates {
		if !slices.Contains(prev.Updates, u) {
			return u.Title + " " + u.Version + " is available. Click to open Briard and update it."
		}
	}
	return ""
}
