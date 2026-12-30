// The guest's admin port: the household dashboard's way to ask the host for something. The
// dashboard lives in the guest and an app install is a host directive, so "Set up Home Assistant"
// needs a way for a process in the guest to reach the supervisor. It is deliberately not the
// network: host and guest already share a virtio-serial bus, and qemu serves a second port on it
// as a unix socket on the host, exactly like the control channel with the roles reversed. The
// dashboard writes one directive as a JSON line to its end; this file dials the host end, hands
// the directive to the observe loop through the same channel the local admin door uses, and
// writes the outcome back. No listener, no address, no credential: only the host agent and a
// root-owned unit inside this guest can see the wire, on Linux and Windows alike.
//
// The guest runs no logic on it: a person on a trusted device pressed a button, and the host
// decides through the one dispatch every directive takes. What the port does restrict is what the
// guest may ask for: only the directives guestMayAsk lists, each with what a taken-over guest
// gains from it. It cannot roll the host's OS, hand the flock over, change the node's address, or
// open the debug console.
package host

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"time"

	"briard.io/shared/api"
)

// guestMayAsk is the allowlist: the directives whose effect stays inside the guest.
//
// app-members and app-usage (the app page's History and Storage) read what one app keeps on this
// node, a walk the guest runs in its own background. app-restore's effect is one app's data and
// code on this node, the same blast radius an install already has.
//
// backup-restore and backup-list are the Backup page's restore: one app's data and code put back
// from the household's own repository (an app-restore, or on a node without the app an install),
// and a read of what that repository holds. Neither reaches past the guest's own data: the
// repository is the folder the host already serves the guest, opened with the key on the guest's
// own volume. backup-now starts the run 02:00 starts, into the folder the household chose;
// backup-folder reads a folder the household names and moves the backup there once confirmed,
// which the backup-dir setting below already may, behind the same checkBackupFolder; the read is
// read-only and restic's paths alone.
//
// config-set is allowed for the backup's settings only, never the address: the Backup section
// turns the nightly backup off and on, moves it to another folder, and records that the key is
// saved. Outside itself, a taken-over guest can stop tomorrow's backup of data it already holds,
// or point it at a folder that is empty or already a backup repository and fill it with
// ciphertext; checkBackupFolder refuses any other folder (and, on Linux, root's), so the store
// never serves the guest some other file. It cannot touch the address, whose change restarts the
// guest onto the host's network.
//
// alert-dismiss is the alert list's Dismiss: it marks one record seen. A taken-over guest can
// clear the tray's count of what needs attention (the dashboard it serves could hide those alerts
// anyway), but it resolves nothing, deletes no record, and stops no delivery.
//
// report-show and report-send are the Report dialog's: one failure record of this host's, read, and
// sent to us as it stands. A taken-over guest can read what the host logged about a failure, this
// machine's names taken out of it, and can press Send on it in the household's place; it cannot
// choose or change the text, and it goes to us and nowhere else.
func guestMayAsk(d api.Directive) bool {
	switch d.Kind {
	case api.DirectiveAppInstall, api.DirectiveAppPrewarm, api.DirectiveAppRestore,
		api.DirectiveAppMembers, api.DirectiveAppUsage, // the app page's History and Storage
		api.DirectiveAppCacheEmpty, api.DirectiveAppUninstall, // and its Storage card's Clear, its Uninstall
		api.DirectiveBackupRestore, api.DirectiveBackupList, // the Backup page's restore
		api.DirectiveBackupNow, api.DirectiveBackupFolder, // its Back up now, and its Change
		api.DirectiveCasaClaim,                           // a name for this household, asked from its own page
		api.DirectiveCasaRecheck,                         // and its network asked again about it
		api.DirectiveWish,                                // the Apps page's "I want this": a name on this node, counted with us
		api.DirectiveReportShow, api.DirectiveReportSend, // a failure's Report dialog, and its Send
		api.DirectiveAlertDismiss: // an alert's Dismiss
		return true
	case api.DirectiveConfigSet:
		return isBackupSetting(d.Payload)
	}
	return false
}

// serveAdminPort dials the host end of the guest's admin port and serves it until ctx ends,
// reconnecting whenever the wire drops (qemu restarted with the guest, or the socket was not
// there yet). Every failure is logged and survived: a node whose dashboard cannot ask for an
// install still serves, and the CLI is the same request typed.
func serveAdminPort(ctx context.Context, sock string, reqs chan<- localRequest, asks *askers, logf func(string, ...any)) {
	if sock == "" {
		return // no port: a launch without a dashboard
	}
	for ctx.Err() == nil {
		conn, err := dialControl(ctx, sock)
		if err != nil {
			return // ctx ended
		}
		logf("admin port: serving the guest's dashboard at %s", sock)
		err = serveAdminPortConn(ctx, conn, reqs, asks, logf)
		_ = conn.Close()
		if ctx.Err() != nil {
			return
		}
		logf("admin port: %v; reconnecting", err)
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Second):
		}
	}
}

// serveAdminPortConn is one life of the wire: a directive per line, its outcome per line as it
// ends, multiplexed by ID, because an install runs minutes and the app page's History and Storage
// are pulls the loop answers beside it, so a request never waits on the answer to an earlier one.
// Each outcome is one write, which a net.Conn keeps whole among concurrent writers. A line that
// does not parse gets a failed outcome with no ID, which the dashboard (waiting for the ID it
// sent) ignores, so a stale half-line from a dashboard that died mid-write cannot be mistaken for
// the answer to a request. Returns when the wire ends.
func serveAdminPortConn(ctx context.Context, conn net.Conn, reqs chan<- localRequest, asks *askers, logf func(string, ...any)) error {
	sc := bufio.NewScanner(conn)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var d api.Directive
		if err := json.Unmarshal(line, &d); err != nil {
			writeOutcome(conn, api.DirectiveOutcome{State: api.OutcomeFailed, Detail: "bad request: " + err.Error()})
			continue
		}
		if !guestMayAsk(d) {
			logf("admin port: refused a %q directive from the guest", d.Kind)
			writeOutcome(conn, api.DirectiveOutcome{ID: d.ID, State: api.OutcomeFailed, Detail: "the VM may not ask for " + d.Kind + "; only an app install"})
			continue
		}
		logf("admin port: directive kind=%s submitted by the guest's dashboard", d.Kind)
		asks.asked()
		go func() {
			defer asks.answered()
			resp := make(chan api.DirectiveOutcome, 1)
			select {
			case reqs <- localRequest{d: d, resp: resp}:
			case <-ctx.Done():
				writeOutcome(conn, api.DirectiveOutcome{ID: d.ID, State: api.OutcomeFailed, Detail: "agent is shutting down"})
				return
			}
			writeOutcome(conn, asks.outcome(ctx, d, resp))
		}()
	}
	if err := sc.Err(); err != nil && !errors.Is(err, net.ErrClosed) {
		return err
	}
	return io.EOF
}
