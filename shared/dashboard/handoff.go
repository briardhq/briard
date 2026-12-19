// Package dashboard is the host→guest handoff behind the household dashboard's one-time code:
// the file the host writes onto the guest's tmpfs through the `dashboard.handoff` verb, and the
// dashboard consumes exactly once.
//
// The code is the whole of the dashboard's bootstrap authentication. Proof of identity is proof
// of access to the `briard` CLI (whoever can drive it already owns the node), so the CLI asks the
// agent to mint a code, the agent hands it to the guest here, and the browser that presents it
// becomes a trusted device. Nothing about a person is authenticated beyond that, on purpose:
// there is no briard password to invent, hide or reset, and `briard open` is the reset.
//
// It also carries what the host knows about the OS account, because the account is visible
// there: it seeds the user's record, from which the dashboard creates Home Assistant's first user.
//
// Beside the handoff, the package holds the rest of the host→guest contract for the page: the
// files the host keeps the dashboard told through (catalog, casa, backup, alerts, a pull in
// flight) and the shapes the host relays back over the admin port.
package dashboard

import (
	"cmp"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	"briard.io/shared/manifest"
	"briard.io/shared/routes"
)

// CatalogPath is where the host keeps the dashboard told what the catalog lists: written
// through `dashboard.catalog` whenever the host's view changes and at the start of every
// connection, for the reason CasaPath is. The host fetches and verifies the catalog's index and
// asks which listed apps have a manifest; the page reads this copy and never the network, so it
// renders on a node that is offline and shows nothing it was not told.
const CatalogPath = Dir + "/catalog.json"

// Catalog is that file's content: every app the index lists, in the index's order, with what
// this node knows about each beyond the index itself.
type Catalog struct {
	// Fetched is when the host last read the index.
	Fetched time.Time    `json:"fetched"`
	Apps    []CatalogApp `json:"apps"`
}

// CatalogApp is one listed app.
type CatalogApp struct {
	manifest.App // its Available is the index's own word
	// Wished: the household asked for it from the page.
	Wished bool `json:"wished,omitempty"`
	// Installed: this node runs it, at version Running (manifest.Manifest.Shown). Update: the
	// index's Identity is not the one it runs, so that version is on offer -- never taken until
	// the household asks. Offer is what a person is told of it (manifest.Release.Since):
	// `2026.12.2`, or `2026.12.1 · Matter update` when the version stays and something under it
	// moved; the index's Version when this node has not read the offered file. Versions are for
	// people: the same version under another identity is an update too.
	Installed bool   `json:"installed,omitempty"`
	Running   string `json:"running,omitempty"`
	Update    bool   `json:"update,omitempty"`
	Offer     string `json:"offer,omitempty"`
}

// Title is an app's name for a person: the index's, or the slug made readable for an app the
// index does not list (one installed before the index was read, or by hand). The dashboard's
// cards and Files' folders both say it, so a household reads one name for one app.
func (c *Catalog) Title(name string) string {
	if c != nil {
		for _, a := range c.Apps {
			if a.Name == name {
				return a.Title
			}
		}
	}
	return TitleOf(name)
}

// TitleOf is a slug as a title: "home-assistant" reads "Home Assistant". A fallback, never the
// first choice; the index carries the name the project spells.
func TitleOf(slug string) string {
	words := strings.Split(slug, "-")
	for i, w := range words {
		if w != "" {
			words[i] = strings.ToUpper(w[:1]) + w[1:]
		}
	}
	return strings.Join(words, " ")
}

// Dir is the guest-side directory, on tmpfs and node-local like the routing table beside it: a
// code is minted for the node that holds the VIP now, and a failover mints a new one.
const Dir = "/run/briard/dashboard"

// HandoffPath is the file the verb writes (0600, root) and the dashboard reads then removes.
const HandoffPath = Dir + "/handoff.json"

// StateDir is the dashboard's own directory on the replicated volume: the trusted devices and the
// user's record, which whichever node promotes next reads.
const StateDir = "/var/lib/briard/dashboard"

// AccountPath is the user's record: written once at the first redeemed open, and carried by the
// backup.
const AccountPath = StateDir + "/account.json"

// TTL is how long a code is presentable. Ten minutes matches Home Assistant's own auth-code
// lifetime and is long enough to walk from the terminal to a phone.
const TTL = 10 * time.Minute

// Handoff is the file's shape.
type Handoff struct {
	// Code is 32 random bytes, hex. Compared in constant time, consumed on first use.
	Code string `json:"code"`
	// Name, Username and Language describe the OS account the CLI ran under: the seed of the
	// user's record, which the first redeemed open writes and later ones ignore. Empty means
	// nothing is known, and the record takes its defaults.
	Name     string `json:"name,omitempty"`
	Username string `json:"username,omitempty"`
	Language string `json:"language,omitempty"`
	// Issued is when the host minted the code; TTL runs from it.
	Issued time.Time `json:"issued"`
}

// NewCode mints a fresh code.
func NewCode() (string, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("dashboard: mint code: %w", err)
	}
	return hex.EncodeToString(b[:]), nil
}

// Expired says whether a handoff is past its TTL at `now`.
func (h Handoff) Expired(now time.Time) bool {
	return now.After(h.Issued.Add(TTL))
}

// URL is where the household opens the dashboard with this code: the bare `briard.local` at the
// reverse proxy, which forwards every name it does not route to the dashboard. The bare alias
// rather than the flock-scoped name because this is the one line a household reads and types
// (routes.BareHostName has the trade: in a two-flock house the link may reach the other flock,
// which refuses the code, and the flock-scoped name still works).
func URL(code string) string {
	return "http://" + routes.BareFlockHostName + "/?code=" + code
}

// AdminPort is the second virtio-serial port between host and guest: the guest end
// of the host's admin door. The dashboard -- and only the dashboard, a root-owned unit in the
// guest -- opens AdminPortDev and relays a household's directive to the host agent as one JSON
// line, reading the outcome back the same way; it is the protocol `briard` speaks to the admin
// socket, over a wire only these two processes can see. The guest runs no logic on it: a person
// on a trusted device pressed a button, and the host decides, through the same dispatch every
// directive takes. The host accepts only directives whose effect stays inside the guest.
const (
	AdminPort    = "briard.admin"
	AdminPortDev = "/dev/virtio-ports/" + AdminPort
)

// PullPath is where the host records an app install's pull for the dashboard: the
// manifest's Size and InstalledSize and when the pull started, written through `app.pulling`
// before the first byte moves and removed once the image is present. The manifest itself lands on
// the volume only after the pull, so this is the one place a total exists while a bar is wanted.
func PullPath(app string) string { return Dir + "/pull-" + app + ".json" }

// Pull is that file's content.
type Pull struct {
	App           string    `json:"app"`
	Size          int64     `json:"size"`
	InstalledSize int64     `json:"installedSize"`
	Started       time.Time `json:"started"`
}

// CasaPath is where the host keeps the dashboard told about the household's casa name:
// written through `dashboard.casa` whenever the host's view changes and again at the start of
// every connection, because the guest is disposable and this is the host's fact, not the
// guest's. The dashboard renders it; the claim itself is a directive it asks for through the
// admin port, and the host decides.
const CasaPath = Dir + "/casa.json"

// Casa is that file's content: the host's view of the name, for the page.
type Casa struct {
	// State is "" (nothing claimed) or one of shared/casa's claim states: pending (link sent,
	// not clicked), registered (the name is the household's), refused, expired.
	State string `json:"state"`
	// Name is `<flock>.briard.casa`; Email is what the claim was made for.
	Name  string `json:"name"`
	Email string `json:"email,omitempty"`
	// Reason says why a claim was refused, in the cloud's words.
	Reason string `json:"reason,omitempty"`
	// CertUntil is the current certificate's expiry (zero: none yet), so the page can say
	// whether the name already serves TLS.
	CertUntil time.Time `json:"certUntil,omitzero"`
	// Resolves is whether the household's own network finds the name: "" until a check has
	// positively answered, then CasaResolves or CasaBlocked. The page links the name only on
	// CasaResolves, because a name the house cannot resolve opens nothing.
	Resolves string `json:"resolves,omitempty"`
	// Address is the service address the guest holds on the home network, claimed or not: what
	// a household types to reach Briard from away. "" while this node holds none.
	Address string `json:"address,omitempty"`
}

// Casa.Resolves values. Not yet known (the public answer still on its way, or the household's
// resolver not answering) is "", never one of these: only a positive answer is reported.
const (
	CasaResolves = "yes"     // the household's resolver answers the name with the VIP
	CasaBlocked  = "blocked" // public DNS has the name, the household's resolver drops it
)

// AlertsDir holds the guest's one copy of the host's alert store, for every display on the
// guest: the dashboard reads it here, and Home Assistant's container gets the directory bound
// read-only (agent/hass), so Briard's integration can mirror it into Repairs. A directory of its
// own rather than a file in Dir, because Dir also holds the dashboard's one-time code, which no
// workload may see -- and a directory rather than a file bind, because the copy is replaced by a
// rename, which a file bind would never show the container.
const AlertsDir = "/run/briard/alerts"

// AppsPath is the installed apps' releases as Home Assistant's integration reads them
// ([]AppRelease): beside the alert copy because that is the directory the container sees, and
// written with the page's catalog view, so the two never disagree. Like the alerts, nothing
// reads it to act on an app: an update is taken from the page. The one act on it is Home
// Assistant's own: its planter drops the ESPHome dashboard's address Home Assistant stored, once
// the copy lists no ESPHome (agent/hass's plant.py).
const AppsPath = AlertsDir + "/apps.json"

// AppRelease is one installed, listed app: what it runs and what the catalog offers. Latest is
// Running when nothing is on offer.
type AppRelease struct {
	Name    string `json:"name"`
	Title   string `json:"title"`
	Running string `json:"running"`
	Latest  string `json:"latest"`
	Update  bool   `json:"update"`
}

// Releases is the catalog view's installed apps, in its order, as AppsPath carries them.
func (c Catalog) Releases() []AppRelease {
	out := []AppRelease{}
	for _, a := range c.Apps {
		if !a.Installed {
			continue
		}
		r := AppRelease{Name: a.Name, Title: a.Title, Running: a.Running, Latest: a.Running, Update: a.Update}
		if a.Update {
			r.Latest = cmp.Or(a.Offer, a.Version)
		}
		out = append(out, r)
	}
	return out
}

// AlertsPath is that copy ([]notify.Record, oldest first): written through `dashboard.alerts` at
// the first cycle of every connection and whenever the store records something, because the
// store is the host's and the guest is disposable. Every reader only displays it; nothing writes
// to it. The dashboard's Dismiss is a directive to the host over the admin port, and the host's
// next copy carries the result.
const AlertsPath = AlertsDir + "/alerts.json"

// ContactStampPath is the last-seen-host-agent stamp: the guest agent bumps its mtime on every
// request the host makes. The deadman reads it to decide when to act; the dashboard reads it to
// say the agent is unreachable instead of showing a copy of the alerts that has stopped moving.
const ContactStampPath = "/run/briard/.host-contact"

// BackupPath is where the host keeps the dashboard told about the household's backup: written
// through `dashboard.backup` whenever the host's view changes and at the start of every
// connection, for the reason CasaPath is.
const BackupPath = Dir + "/backup.json"

// The repository key is not in the host's view: it lives on the replicated volume, where the
// guest agent mints it when the volume first comes up on a serving node and where the dashboard,
// on the same volume, reads it when it shows the Backup page. The host acts on the backup, never
// on the key, so the key does not cross to it. BackupKeySavedPath exists once the household said
// it has a copy of the key somewhere else. The page shows either only to a trusted device.
const (
	BackupKeyPath      = "/var/lib/briard/.backup-key"
	BackupKeySavedPath = "/var/lib/briard/.backup-key-saved"
)

// Backup is that file's content: the host's view of the nightly backup, for the page.
type Backup struct {
	// Folder is where the backups go -- or, while they are off, where they went and will go again.
	Folder string `json:"folder"`
	// On is whether the nightly backup runs.
	On bool `json:"on"`
	// Previous is the folder the backups went to before the household moved them: still holding
	// the earlier backups, never touched again, theirs to delete. "" when never moved.
	Previous string `json:"previous,omitempty"`
	// Nights are the recent finished runs, newest first; empty until there has been one.
	Nights []BackupRun `json:"nights,omitempty"`
	// OffsiteIn is the sync client whose folder holds the backup folder, by the name it gives
	// itself (OneDrive); "" when none does, and on Linux. OffsiteSynced is whether it has
	// uploaded every file of the newest good night -- false while it could not tell.
	OffsiteIn     string `json:"offsiteIn,omitempty"`
	OffsiteSynced bool   `json:"offsiteSynced,omitempty"`
	// OffsiteUnknown: this host cannot tell whether any folder is copied off the machine (Linux
	// reads no sync client), so the page says that rather than advising as if it had looked.
	OffsiteUnknown bool `json:"offsiteUnknown,omitempty"`
	// Running is when the run going now started; zero while none goes. Ended is how the newest
	// run ended -- the night's or one asked for, and one that found nothing to back up, which
	// leaves no night -- so the page that asked for one can say how it ended.
	Running time.Time  `json:"running,omitzero"`
	Ended   *BackupEnd `json:"ended,omitempty"`
}

// BackupEnd is how one run ended: when it started, and what came of it in the host's words.
type BackupEnd struct {
	Started time.Time `json:"started"`
	Failed  bool      `json:"failed,omitempty"`
	Detail  string    `json:"detail"`
}

// BackupRun is one finished night.
type BackupRun struct {
	At         time.Time `json:"at"`
	Snapshot   string    `json:"snapshot,omitempty"`
	BytesAdded int64     `json:"bytesAdded"`
	// Size is what the backup folder held after the run.
	Size  int64  `json:"size,omitempty"`
	Error string `json:"error,omitempty"`
	// WrongKey says the Error is a backup in the folder that this household's key does not
	// open -- an earlier install's, or one made with another key. The page offers to adopt it.
	WrongKey bool `json:"wrongKey,omitempty"`
}

// BackupListing is one backup the household's repository holds, as the Backup page's restore card
// lists it: the guest reads it from the repository (data.backup.list), the host relays it
// (api.DirectiveBackupList). Not BackupRun: that is this node's record of its own runs, and an
// adopted folder's backups and the apps in each are in the repository alone.
type BackupListing struct {
	// ID is the restic snapshot id, which `backup-restore` takes.
	ID string    `json:"id"`
	At time.Time `json:"at"`
	// Own says this household made it; one an earlier machine left in an adopted folder is not.
	Own  bool        `json:"own"`
	Apps []BackupApp `json:"apps,omitempty"`
	// Added is what the backup added to the folder and Size the data it holds, from restic's own
	// summary of the run; 0 for a backup made before restic kept one.
	Added int64 `json:"added,omitempty"`
	Size  int64 `json:"size,omitempty"`
}

// BackupFolderCheck is what a folder the household asked to move the backup into holds, read
// before anything switches (api.DirectiveBackupFolder): nothing, or backups this household's key
// opens -- its own and an earlier install's -- or backups another key made.
type BackupFolderCheck struct {
	Folder string `json:"folder"`
	Empty  bool   `json:"empty,omitempty"`
	// OtherKey: the folder holds a backup this household's key does not open.
	OtherKey bool `json:"otherKey,omitempty"`
	// Own and Earlier count the backups this household made and those an earlier install made.
	Own     int       `json:"own,omitempty"`
	Earlier int       `json:"earlier,omitempty"`
	Newest  time.Time `json:"newest,omitzero"` // the newest of this household's
	// Previous is the folder the backup leaves, when it holds backups: they stay there.
	Previous string `json:"previous,omitempty"`
}

// BackupApp is one app in a backup: its name, the version its data was written under, and when
// that data was taken -- the History member the backup copied, not the backup's own time.
type BackupApp struct {
	Name    string    `json:"name"`
	Version string    `json:"version,omitempty"`
	TakenAt time.Time `json:"takenAt"`
}

// AppUsage is one app's share of the volume, as its page's Storage card shows it: the guest
// measures it (storage.usage), the host relays it (api.DirectiveAppUsage). A tier is nil when
// the app has no group in it.
type AppUsage struct {
	// Data counts the app's unversioned area with its data area: what it keeps.
	Data  *TierUsage `json:"data,omitempty"`
	Files *TierUsage `json:"files,omitempty"`
	// Cache is the app's cache area, nil when it mounts none: charged to the data group, so
	// Data's Total holds it and its History does not. Only Measured, Current and Uncompressed
	// mean anything here.
	Cache *TierUsage `json:"cache,omitempty"`
	// Measuring: a walk this answer waits on is running, or waits for another app's to end.
	Measuring bool `json:"measuring,omitempty"`
}

// TierUsage is one app in one tier. Bytes throughout.
type TierUsage struct {
	Total   int64 `json:"total"`   // the app's group: what is in it now and its history, on disk
	Cap     int64 `json:"cap"`     // the group's limit, -1 for none
	Members int   `json:"members"` // the History's (or the Versions') members
	// Measured: a walk of the area has finished. Current is what it holds on disk, Uncompressed
	// its bytes before compression, History the group less Current (the Versions, for files).
	Measured     bool  `json:"measured,omitempty"`
	Current      int64 `json:"current,omitempty"`
	Uncompressed int64 `json:"uncompressed,omitempty"`
	History      int64 `json:"history,omitempty"`
}
