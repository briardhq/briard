package api

import (
	"net/url"
	"time"

	"briard.io/shared/model"
)

// The host<->guest control protocol (its verb set and the handshake that advertises it) lives in
// agent/guestfirmware, not here: the guest image's inputs hash covers whole directories, so
// anything in shared/ that the guest links republishes a 400 MB guest chain for every unrelated
// edit; and nothing on that channel leaves the house, so this file's audited allowlist is not its
// register.

// EnrollRequest asks an overlay provider to admit this node to the tenant network.
type EnrollRequest struct {
	Tenant   string
	NodeName string
}

// NodeIdentity is who this node is on the overlay after enrollment.
type NodeIdentity struct {
	Name    string
	Address string // overlay address
}

// NodeInfo is what a node tells the cloud about itself at registration.
type NodeInfo struct {
	NodeName string     `json:"node_name"`
	Role     model.Role `json:"role"`
	// Timezone is this machine's IANA zone name ("Europe/Athens"), read from the host at
	// registration; "" when it cannot be determined. A scheduling input, not telemetry: automatic
	// updates run inside a window the household states in local time (03:00 in the wrong zone is
	// the middle of someone's evening). Without it a home cannot be scheduled at all, and since
	// updates are obligatory that is a fault, not a preference. The allowlist argument for one
	// coarse-location field: a zone is roughly a continent and an hour, already derivable from the
	// local timestamps a node sends, and the window cannot be delivered without it. The cloud
	// stores it against the home, first reporter winning; a later disagreement raises an operator
	// alert rather than moving a schedule the household already has.
	Timezone string `json:"timezone,omitempty"`
}

// Assignment is the cloud's answer: which tenant/role this node belongs to.
type Assignment struct {
	Tenant string     `json:"tenant"`
	Role   model.Role `json:"role"`
}

// NodeStatus is the periodic state a node reports up. This
// carries health *signals*, never user-home contents.
type NodeStatus struct {
	NodeName string            `json:"node_name"`
	Role     model.Role        `json:"role"`
	Quorum   model.QuorumState `json:"quorum"`
	Healthy  bool              `json:"healthy"`
	// Tenant is the tenant this node was assigned at registration. Single-tenant (the cloud's
	// DefaultTenant), and advisory: binding a tenant to the node's identity is the cloud's job,
	// so the controller keys storage on its own tenant, not this self-asserted value. Empty on a
	// node that hasn't registered.
	Tenant string `json:"tenant,omitempty"`
	// System is the guest release this node runs (`vm.<date>.<inputs>`): the OS moves
	// only by swapping the image, so the host is the authority and reports the release whose
	// image its guest booted. Ground truth for the OS rollout -- the controller confirms the
	// node reached the target release. Empty on a witness, or a node with no record.
	System string `json:"system,omitempty"`
	// GuestBundle is the guest bundle the guest runs: the host release id its pushed binaries
	// came from, "" while it runs the image's firmware. The allowlist argument: the cloud's
	// agent rollout converges on a node only when both halves run the release -- without this a
	// stuck guest (a pushed binary that reverted, a firmware without the push verbs) would read
	// as converged the moment the host committed. It is a release id, nothing about the household.
	GuestBundle string `json:"guest_bundle,omitempty"`
	// Apps is what this node has installed at runtime, one entry per app, ordered by name: the
	// whole answer to "what is this node running". The allowlist argument for a repeated field:
	// the cloud must be able to confirm an app rollout, and a node running several apps must
	// describe each, or a crash-loop in one goes unseen behind a rollout confirmed against another.
	//
	// The manifest hash, not the name: a catalog name is stable across versions (home-assistant
	// 2026.8 -> 2026.9 is one name), so names alone are blind to precisely the change a rollout
	// observes. A runtime-installed app's identity is its manifest, and its upgrade is an
	// app-install directive that lands a new one; the hash is over the exact signed bytes
	// (shared/manifest.Identity), so the catalog can state it in advance and the node be held to
	// it afterwards. Deliberately not carried: the manifest's Version string (a human label the
	// cloud can look up from the identity) and the image refs (derivable from the manifest).
	// Per-app liveness and health are AppStatus.State and AppStatus.Health.
	//
	// Empty on a witness and on the zero-app node a fresh install leaves. A node that has
	// promoted reports what the volume says it runs, not merely what it was itself told to
	// install (adoptVolumeApps).
	Apps []AppStatus `json:"apps,omitempty"`
	// AgentVersion is the release id of the host-agent binary now running. It makes a
	// host-agent self-update observable through the seam the same way Apps does for what the
	// node runs: the cloud confirms a canary committed the offered version (its trial went
	// healthy) before it offers the fleet -- a reverted trial keeps the old version, so a bad
	// build never advances past the canary. Empty when the binary is built without a version.
	AgentVersion string `json:"agent_version,omitempty"`
	// PublishedName is the flock name this node is actually answering for over mDNS, bare
	// ("brave-elf"), read back from what the reverse proxy's responder recorded rather than
	// echoed from config. Empty on a node publishing none: a Secondary (the name is bound to the
	// VIP, so only the serving node publishes it), a witness, or a flock with no minted name. The
	// allowlist argument: it is the household's own public LAN name, a curated random word pair
	// carrying no login name (exactly why it is not $SUDO_USER), and the cloud needs it to
	// reconcile a name claim against what is really being served.
	PublishedName string `json:"published_name,omitempty"`
	// OtherBriard is the LAN address of another briard installation this node heard answering
	// the shared `briard.local` when it came up (the bare name every flock answers beside its own
	// `briard-<flock>.local`, ambiguous by design when two flocks share a house); empty when none
	// was heard, or on a node publishing nothing. Asked once per bring-up, never probed
	// continuously: a snapshot of who was on at that moment. The allowlist argument: a private
	// address on the household's own LAN, not the other household's name nor anything that
	// identifies a person, carrying the one fact the doctor needs to say "two households share
	// this LAN; yours is briard-<flock>.local" and support needs to see first about a name that
	// "sometimes opens the wrong page". Nothing about it is remotely toggleable; the node sends it
	// or it does not.
	OtherBriard string `json:"other_briard,omitempty"`
	// Overlay is this node's remote-reach state. Nil when the node runs no
	// overlay (standalone / LAN-only, the default) -- the overlay is off the failover
	// critical path, so it reports as a signal, never a gate.
	Overlay *OverlayStatus `json:"overlay,omitempty"`
	// Resource-footprint telemetry (RSS/FDs/load/disk, guest kernel errors, restart counts)
	// deliberately does not ride this wire: it is a soak leak-instrument, not product health,
	// so it stays home on the internal host→lab channel (shared/telemetry). A product-health
	// subset reaches the cloud through the separate MetricsReport (volume used, load -- rolled
	// up, never raw). Expanding that set is a deliberate, visible act.
}

// AppStatus is one runtime-installed app as the node reports it: what it is, which version of
// it, whether its unit is running, and whether the app works. See NodeStatus.Apps for the
// first two.
type AppStatus struct {
	// Name is the catalog slug the app was installed under ("home-assistant"). Stable
	// across upgrades, which is exactly why it cannot be the identity on its own.
	Name string `json:"name"`
	// Manifest is the sha256 of the signed manifest bytes this node is running for that name,
	// spelled "sha256:<64 hex>" (shared/manifest.Identity). The cloud confirms an app rollout
	// by comparing it against the identity the catalog published -- ground truth read back from
	// the node, never echoed from the directive it was sent.
	Manifest string `json:"manifest"`
	// State is what this node observes the app's own serving unit doing: StateRunning,
	// StateStopped, or empty when the question does not apply or could not be answered. Empty is
	// a real answer and must not be read as "stopped": a Secondary is not supposed to be running
	// anything (the apps run on whoever holds the volume), and a node whose control channel
	// hiccuped this cycle knows nothing; reporting either as stopped would make an ordinary
	// standby indistinguishable from a broken primary.
	//
	// The allowlist argument is a measured one. Node-level Healthy is the reverse proxy at the
	// VIP, which answers its own /healthz on a zero-app node: a survivor that promoted and ran no
	// app at all reported `healthy=true`, and every signal said fine. Healthy is not wrong about
	// its own subject; it is pointed at a different one. Converge-at-promotion keeps the app units
	// out of the promoter chain, so a crashed container alerts instead of demoting the node, and
	// drbd-reactor does not notice one at all; this field and Health are what do.
	//
	// It reports and never gates: promotion gate and health signal need separate carriers, and
	// conflating them produces both the flap this avoids and the silence it fixes. It answers "is
	// the unit up", not "does the application work" (that is Health).
	State string `json:"state,omitempty"`
	// Health is app health: whether the app works, as the guest answers it (the app's own health
	// endpoint, resolved through the node's routing table, or a curated app's own check), reported
	// as StateHealthy, StateUnhealthy or StateStarting. StateStarting means still booting and
	// nothing else; without it a restarting app reads as unhealthy for the minute it takes, a
	// false alarm on a field whose value is that someone acts on it. Empty means the question does
	// not apply or could not be asked: a Secondary (which runs nothing), an app that is not
	// running (State already says so), a cycle whose control channel hiccuped, or an app that
	// told us nothing (our login to it failing).
	//
	// The allowlist argument is the second half of State's: a container that is up while the
	// application inside it is broken reads as `running`, and Healthy answers for the node, so an
	// app that starts and then fails to serve is invisible to every other signal. It carries
	// nothing about the household beyond healthy/unhealthy/starting, and is asked through the
	// routing table so it is a claim about the address the household reaches, not about a URL
	// some caller assembled.
	//
	// Like State, it reports and never gates: app failures are kept out of the promoter's reach
	// on purpose, because a code fault is deterministic and failing over to a peer running the
	// identical closure only flaps. This makes such a failure visible without making it
	// actionable by the wrong machinery.
	Health string `json:"health,omitempty"`
}

// The values AppStatus.State takes. A closed set, spelled here rather than at each end, so
// the node and the cloud cannot disagree about what a node meant.
const (
	StateRunning = "running"
	StateStopped = "stopped"
)

// The values AppStatus.Health takes. Separate from State's set, because they answer different
// questions about the same app and a single field could not say "running but not serving" --
// which is the only interesting combination of the two.
const (
	StateHealthy   = "healthy"
	StateUnhealthy = "unhealthy"
	StateStarting  = "starting"
)

// MetricAggregate is one field's hourly rollup a node uploads: min/max/avg over the
// raw samples it measured in the hour beginning at PeriodStart, plus Samples (the count behind
// them). Aggregates only -- raw samples never leave the node. The read-side
// mirror of store.MetricAggregate, like NodeReport mirrors NodeStatus.
type MetricAggregate struct {
	Metric      string    `json:"metric"`
	PeriodStart time.Time `json:"period_start"`
	Min         float64   `json:"min"`
	Max         float64   `json:"max"`
	Avg         float64   `json:"avg"`
	Samples     int       `json:"samples"`
}

// MetricsReport is a node's upload of its hourly aggregates (MetricsPath POST). Node names
// itself in the envelope (like NodeStatus.NodeName on a report); the cloud keys on its own
// tenant. Aggregates carry only the deliberate dashboard allowlist of numeric fields (volume
// used, load) -- the soak's internal leak instruments stay home on shared/telemetry.
// Expanding the set is a visible act: the wire is the closed allowlist.
type MetricsReport struct {
	Node       string            `json:"node"`
	Aggregates []MetricAggregate `json:"aggregates"`
}

// MetricsResponse carries a page of a node's aggregates for one metric in PeriodStart order
// (MetricsPath GET) -- the read a cloud dashboard renders. Advance by passing the last
// PeriodStart as the next request's `since`.
type MetricsResponse struct {
	Aggregates []MetricAggregate `json:"aggregates"`
}

// CloudDiag is the controller's self-report of its own health — the cloud reporting on
// itself, read by the soak's trend oracle (the analog of a node's resource telemetry, for the
// cloud). Two surfaces: the controller's process footprint (RSS/FDs — the ingestion/connection
// -leak surface a long run would expose, e.g. a pgx pool that never releases) and the durable
// store's size (the growth-bounded surface — does retention hold the line, does node_states stay
// flat). Not privacy-sensitive: these are the cloud's own operational numbers, never a node's.
type CloudDiag struct {
	RSSKB int64      `json:"rss_kb"` // controller resident set (KB)
	FDs   int        `json:"fds"`    // controller open file descriptors
	Store StoreStats `json:"store"`
}

// StoreStats is per-table row counts plus the on-disk size (DBBytes 0 for the in-memory Fake).
// The soak watches these for unbounded growth: NodeStates must stay flat (upsert = one row per
// node, so a climb means ingest is leaking rows per heartbeat), Events grow only on transitions
// (legitimate), and the metric tiers are held by retention policy.
type StoreStats struct {
	NodeStates    int64 `json:"node_states"`
	Events        int64 `json:"events"`
	MetricsHourly int64 `json:"metrics_hourly"`
	MetricsDaily  int64 `json:"metrics_daily"`
	Directives    int64 `json:"directives"`
	DBBytes       int64 `json:"db_bytes"`
}

// OverlayStatus is a node's remote-reach health, mirrored from overlay.Health.
type OverlayStatus struct {
	Up      bool `json:"up"`
	Relayed bool `json:"relayed,omitempty"` // peer connectivity is via relay, not direct
	PeersUp int  `json:"peers_up,omitempty"`
}

// Directive is an instruction to a node: sent down by the controller in the answer to a report,
// or injected locally over the admin socket. Which door it came through is the call site's to
// know, never a field here.
type Directive struct {
	ID      string `json:"id,omitempty"`      // stable intent id the node echoes in its outcome
	Kind    string `json:"kind"`              // e.g. DirectiveNoop, DirectiveAppInstall
	Payload string `json:"payload,omitempty"` // opaque to transport; interpreted by the agent
}

// DirectiveOutcome is a node's report of a planned op's terminal result, keyed by the directive
// ID it acted on: the cloud moves that intent to a terminal state so
// a post-outage reconcile knows the op finished. Detail carries the cause on a non-clean result.
type DirectiveOutcome struct {
	ID     string `json:"id"`
	State  string `json:"state"` // OutcomeDone / OutcomeRolledBack / OutcomeFailed
	Detail string `json:"detail,omitempty"`
	// Report names this machine's own record of the failure, for the asker to offer to send
	// (DirectiveReportShow). For a local asker only: it is cleared on an outcome the cloud is told.
	Report string `json:"report,omitempty"`
}

// Terminal outcome states a node reports for a planned op. They mirror the cloud store's
// directive states 1:1 -- the wire value is the persisted value.
const (
	OutcomeDone       = "done"        // the op succeeded
	OutcomeRolledBack = "rolled-back" // the op failed its health-gate and auto-reverted
	OutcomeFailed     = "failed"      // the op failed with no clean revert (e.g. a wedged rollback)
)

// Directive kinds the agent understands. The down-channel carries cheap, safe directives plus the
// ones that change what a node runs (a whole-OS upgrade, an agent update, an app install). There
// is no app `upgrade` kind: a runtime-installed app is identified by its manifest, so moving one
// to a new version is an app-install directive carrying the catalog name whose published manifest
// changed.
const (
	DirectiveNoop          = "noop"           // acknowledge only -- proves the round-trip
	DirectiveLog           = "log"            // agent logs Payload -- push a marker/instruction to a node
	DirectiveUpgradeSystem = "upgrade-system" // Payload = a VM release id (`vm.<date>.<inputs>`) on the
	//                              release channel. The node fetches and verifies that
	//                              release's image, swaps it under a fresh OS disk, proves the boot
	//                              against the signed manifest, health-gates, and swaps back on
	//                              failure. The OS moves only by image; nothing is switched in band.
	DirectiveCert = "cert" // Payload = a JSON CertBundle (cert-only); the agent pairs it with the
	//                        key it holds and writes both to the replicated volume, where the
	//                        reverse proxy hot-reloads them (renewal, cloud-scheduled).
	DirectiveCertRequest = "cert-request" // Payload = the DNS name; the node generates a keypair +
	//                        CSR (the private key stays home) and
	//                        uploads the CSR on its next report (ReportRequest.CSR). The cloud signs
	//                        it (DNS-01) and returns the cert via DirectiveCert.
	DirectiveAgentUpdate = "agent-update" // Payload = a JSON AgentUpdate. The node writes the
	//                        target and starts its frozen update unit, which fetches a fresh agent
	//                        from the channel and lets that binary run the update -- verified against
	//                        the release keyring, swapped in, and reverted unless the new agent
	//                        reaches READY. Answered "done" once the run is started; whether the node
	//                        moved is NodeStatus.AgentVersion.
	DirectiveAppInstall = "app-install" // Payload = a catalog name (a slug, e.g.
	//                        "home-assistant"), or several separated by spaces, installed in that
	//                        order as one act that stops at the first that does not come up. For
	//                        each, the node fetches that name's signed manifest from the
	//                        catalog, verifies it against the release keyring, renders quadlet
	//                        units and warms the images, stages the manifest on the volume (Primary
	//                        only), converges and health-gates -- committing on a pass, undoing to
	//                        the rollback point on a failure. It never touches the promoter chain:
	//                        app units are not members of it. Deliberately a name and not the
	//                        manifest itself: shipping the document down this channel would make the
	//                        directive a second delivery path for signed content, and the node would
	//                        then be trusting the sender rather than the signature. Sent by the cloud,
	//                        or injected locally by `briard app install` over the admin socket
	//                        — both land in the same dispatch.
	DirectiveAppPrewarm = "app-prewarm" // Payload = a catalog name, as app-install. Renders
	//                        the quadlet units and pulls the images without touching the volume or
	//                        what is currently serving: the warm-standby half, made a named
	//                        operation. Idempotent and safe to re-send (rendering is a file write,
	//                        pulling a digest already present is a no-op); it never changes what the
	//                        node serves, which is what lets the cloud fan it out to every anchor
	//                        before committing anything.
	//
	//                        Its own kind for safety, not tidiness. An app-install on a node that is
	//                        not serving does only this much (the phase inferred from the role), and
	//                        roles are not ours to control: drbd-reactor promotes on quorum events.
	//                        A "download this" enqueued to a Secondary that promoted before executing
	//                        it would silently become "stage onto the volume, converge, health-gate":
	//                        an execute the sender never asked for, landing mid-failover. A download
	//                        and an execute are different operations and must not be the same
	//                        message read twice. A second reason, and why the Primary gets one too:
	//                        every anchor warms in parallel, so the expensive pull happens once end
	//                        to end and the Primary's later install finds the image already local.
	DirectiveAppMembers = "app-members" // Payload = an app name. Outcome.Detail is a
	//                        JSON array of quadlet.SnapshotEntry: one app's ring, oldest
	//                        first, as the picker shows it. Read-only — it changes
	//                        nothing and is safe to re-send. JSON in Detail, deliberately: the
	//                        alternative is a second transport beside the directive channel for one
	//                        query, and two ways to ask a node something is how they drift. Both
	//                        readers want structure: the CLI prints a table, the dashboard a list.
	DirectiveAppUsage = "app-usage" // Payload = an app name. Outcome.Detail is a JSON
	//                        dashboard.AppUsage: what the app's data and history hold on the
	//                        volume, per tier, for its page's Storage card. Read-only; the split
	//                        between current data and history comes from a walk the guest runs in
	//                        its background when the last one is stale, so the first answer may
	//                        say it is still measuring. Local-only: what a household stores is the
	//                        household's to see.
	DirectiveAppRestore = "app-restore" // Payload = a ring member's subvolume path
	//                        exactly as the listing the picker read returned it. The
	//                        node puts that app back to the member: its data, and — when the
	//                        member's pinned manifest differs from the running one — its code with
	//                        it, which is the designed {code identity + data} rollback reached
	//                        deliberately rather than through a failed upgrade. A path and not a
	//                        title, deliberately, by app-install's reasoning from the other end: a
	//                        title is for people, and is neither unique nor stable; the directive
	//                        names the thing, never a description of it.
	//
	//                        ⚠️ It refuses before it stops anything: the member's images are
	//                        pre-flighted first, so a household whose rollback target can no longer
	//                        be fetched is told while its app is still running. An install is
	//                        allowed to stop things, because the household asked for a change; a
	//                        restore that cannot finish must cost nothing.
	DirectiveAppCacheEmpty = "app-cache-empty" // Payload = an app name. The node stops
	//                        the app, empties its cache area and starts it again: the Storage
	//                        card's Clear. Refused for an app that keeps no cache. Local-only: a
	//                        household's app restarting is the household's to ask for.
	DirectiveAppUninstall = "app-uninstall" // Payload = an app name, or the name and "now". The
	//                        node stops the app and removes it, keeping its data and files areas
	//                        as they stood for 30 days -- installing it again in that time brings
	//                        it back as it was -- and deleting everything else of it at once. With
	//                        "now" it keeps nothing, and on an app already uninstalled it deletes
	//                        the copy kept: Delete now. Local-only: what a household runs and keeps
	//                        is the household's to remove.
	DirectiveRescue = "rescue" // Payload = "" — restart this node's guest on its verified,
	//                        read-only image: stop the VM and bring it up again, its scratch emptied
	//                        at boot and every binary pushed afresh. The replicated data disk and the
	//                        state disk are not touched, so identity, replica and app pin all
	//                        survive: the same node returns with a factory code half. The one
	//                        directive that is never a reflex: every other recovery rung fires on its
	//                        own, this waits for a human (or, later, a cloud that has read the logs
	//                        and decided), because it stops the household's app and its result is
	//                        uncertain when the cause is unknown.
	DirectiveDashboard = "dashboard" // Payload = a JSON {name, username, language} describing the OS account the
	//                                  CLI ran under (all optional). The node mints a one-time code, hands
	//                                  it to the guest with that account (shared/dashboard), and reports
	//                                  the URLs to open, one per line, as the outcome Detail. Local-door only
	//                                  in practice: the code is for the person at the machine.
	DirectiveCasaClaim = "casa-claim" // Payload = an email address. The node claims `<flock>.briard.casa`
	//                                   for it: mints its casa key if it has none, opens the
	//                                   claim at the cloud, and from then on polls it, writes its own
	//                                   address and keeps a certificate renewed. Local-only: the household
	//                                   asks from its dashboard (the guest admin port) or the CLI; the
	//                                   cloud has no business claiming a name on a node's behalf.
	DirectiveCasaRecheck = "casa-recheck" // No payload. The node asks again whether the household's
	//                                       network resolves its registered casa name, for when the
	//                                       household changed its router after the name was found
	//                                       blocked. Local-only, like the claim.
	DirectiveWish = "wish" // Payload = a catalog name the catalog's index lists. Toggles the
	//                        household's wish for an app that is listed but not yet installable:
	//                        recorded on the node when absent, removed when present. The node
	//                        tells the household from its own dashboard and alerts when a wished
	//                        app gains a manifest. Local-only: a wish is the household's, asked
	//                        from its dashboard. A new wish is also counted with us (Wish).
	DirectiveCatalogRead = "catalog-read" // No payload. The node reads the catalog's list now,
	//                                       whatever the age of the copy it holds, and answers with
	//                                       what it lists; a failed read keeps the copy. For an app
	//                                       published since the last daily read. Local-only, like
	//                                       the wish.

	DirectivePair = "pair" // Payload = a JSON MeshSpec: reconcile this node's DRBD to a target mesh
	//                        (runtime anchor pairing). The serving primary adjusts in place
	//                        (keeps its data); a blank joiner (anchor/witness) brings up and resyncs
	//                        as SyncTarget. The cloud computes the mesh and is the authorized sender;
	//                        a stub injects it in the test. Blank-join only — re-homing
	//                        an already-seeded island is cloud-composed.
	//
	//                        ⚠️ A lone node has no resource to adjust: a home with one
	//                        diskful member runs no DRBD, so the serving anchor's side of its first
	//                        pairing is a conversion -- the host records the mesh and reboots the
	//                        guest, and bring-up creates the metadata on the LV the layout reserved
	//                        for it, declares this copy UpToDate before any peer connects, and the
	//                        joiner syncs from it. One reboot, never a migration.
	DirectiveUnpair = "unpair" // Payload = a JSON MeshSpec: the mesh that remains after a member left
	//                        sent to a surviving anchor (Join=false, always). With two or
	//                        more diskful members left the survivor adjusts in place, as pair does;
	//                        with one -- itself -- the flock has ended and the node goes back to
	//                        running its volume without DRBD: the host records the mesh, asserts the
	//                        one-shot convert-disable intent (the only thing that lets a node found
	//                        alone with metadata wipe it rather than refuse), and reboots the guest.
	//                        Refused unless this node is serving and UpToDate, so a removal never
	//                        makes a stale copy the only one. Cloud-composed, like pair; the leaver
	//                        receives nothing here. A local variant waits for the OSS flock design.
	DirectiveHandover = "handover" // Payload = "" (plain), "keep-masked", or "unmask". Give this node's
	//                        Work to a peer: a planned failover, which is what lets a healthy node
	//                        reboot into a new generation while its peer serves the house. Runs
	//                        drbd-reactorctl's own `evict`; see the guest verb for why that rather
	//                        than a demote dance. It says "not me", not "you": the destination is
	//                        drbd-reactor's election, so the sender must verify where the work landed
	//                        rather than assume it went where intended (deterministic only because
	//                        our shipped topology has exactly one other node that can hold the
	//                        resource). `keep-masked` leaves the node ineligible to take the work
	//                        back, which the reboot path needs so an unverified generation cannot
	//                        reclaim the house on the way up; `unmask` releases that and evicts
	//                        nothing. Sent by the cloud when rolling a pair, or injected locally by
	//                        `briard handover`; both land in the same dispatch.
	DirectiveSync = "sync" // Payload empty. Flush the node's replicated data volume (dirty page
	//                        cache -> both disks), so a handover issued moments later unmounts a
	//                        volume that owes almost nothing -- the pre-copy half of the eviction
	//                        discipline. The sequencer sends it to the node it is about
	//                        to evict before its settle window, so the flush's own replication
	//                        burst lands while the fleet is still under observation rather than
	//                        inside the demote path. Node-local and idempotent; a node with
	//                        nothing mounted (a Secondary, a witness) reports done("skipped"),
	//                        which is an answer, not a failure.

	// Local-only kinds. These, like the kinds above marked Local-only, are refused when they
	// arrive on the cloud's down-channel (the allowlist is localOnlyKinds in agent/host). They
	// share this block because the taxonomy is one: what differs is which door may carry them, a
	// property of the call site, never of anything on the Directive struct.
	DirectiveDoctor = "doctor" // Payload empty. The agent's half of `briard doctor`:
	//                        the node judged live from the agent's own view -- the network it
	//                        built, the guest channel, role vs DRBD, replication, the address vs
	//                        the role, the data disk, the name it publishes, the casa name, the
	//                        volume's space, an available update and the cert. Outcome Detail = a JSON
	//                        list of agent/reportcard.Check. Local-only because the answer is for
	//                        the person at the machine; what the cloud may learn about a node is
	//                        NodeStatus, and this must never become a second, wider path upward.
	DirectiveConfigSet = "config-set" // Payload = a JSON ConfigSetting. Change one of this node's
	//                        settings and apply it. Four keys. `vip`: an address in CIDR form, or
	//                        "dhcp", validated as the install validates it, written durably where
	//                        the installer wrote it (config.env), then the guest restarts so the
	//                        next bring-up carries it; refused on a node with peers, because the
	//                        address belongs to the whole flock. The backup's `backup-dir`,
	//                        `backup-key-saved` and `backup-adopt`, applied in place. Local-only:
	//                        the household's settings are the household's to change.
	DirectiveDebugArm = "debug-arm" // Payload empty. Swap the guest's second serial port from its
	//                        null backend to a unix socket, so the getty that has been sitting on
	//                        that port since boot becomes reachable. Outcome Detail = the socket's
	//                        path, which the caller then connects to. The agent derives that path
	//                        from its own QMPSock, so no second setting exists that could place it
	//                        outside the 0700 root directory the monitor already lives in.
	DirectiveDebugDisarm = "debug-disarm" // Payload empty. Put that port back on a null backend.
	//                        QEMU unlinks the socket, so "is this node open?" stays a question the
	//                        filesystem answers. Idempotent -- disarming a console that was never
	//                        armed is the same monitor call -- which is what lets a caller run it
	//                        from an unconditional cleanup path.
	DirectiveBackupRestore = "backup-restore" // Payload = a JSON BackupRestore. Put one app back to
	//                        one night of the household's backup: the night's copy is materialised
	//                        in the app's ring as a member, and that member is restored exactly
	//                        as app-restore restores one -- images first, the undo point, stop,
	//                        swap, the member's manifest, converge -- so a night from the backup
	//                        and a point from the ring are one path, and the restore is itself a
	//                        row in the history that can be undone. Local-only: the household's
	//                        data is the household's to put back.
	DirectiveBackupList = "backup-list" // Payload empty. Outcome.Detail is a JSON array of
	//                        dashboard.BackupListing: every backup the household's repository holds,
	//                        newest first, with the apps in each -- what the Backup page restores
	//                        from. Read-only, read with no lock, so it neither waits for a running
	//                        backup nor holds one up. Local-only, as the restore is: what the
	//                        household backed up is the household's to see.
	DirectiveBackupNow = "backup-now" // Payload empty or BackupNowStart. The nightly backup, now:
	//                        the newest History snapshot of every app into the folder, answered once
	//                        the run has ended (Outcome.Detail says what it added, or why not) -- or,
	//                        with BackupNowStart, as soon as it is asked for: a run may take an hour,
	//                        far past the Backup page's request timeout, so the page follows the run
	//                        in the host's view instead. The scheduler's own run, asked for -- never a
	//                        second one beside the night's -- and it does not count as the night.
	//                        Local-only: `briard backup`, and the page's Back up now.
	DirectiveBackupFolder = "backup-folder" // Payload = a JSON BackupFolder. Move the backup to
	//                        another folder, the folder read first: without Confirm nothing changes,
	//                        and Outcome.Detail is a JSON dashboard.BackupFolderCheck -- empty, this
	//                        household's backups, or another key's; with Confirm it is read again
	//                        and the backup moves there, adopting it with Key when another key made
	//                        it, and staying where it was when that key does not open it.
	//                        Local-only, as the backup's settings are: the Backup page's Change.
	DirectiveStop = "stop" // Payload empty. Bring this node down until it is started again or the
	//                        machine next boots: the act in flight aborted (the outcome names it),
	//                        the guest powered off cleanly, the agent exited. `briard stop`.
	//                        Local-only: the household's machine is the household's to stop.
	DirectiveStatus = "status" // Payload empty. What the tray shows: whether the node served at its
	//                        last tick, how many alerts need attention, whether an update is in
	//                        flight, why the node refuses to serve if it does, and the app updates
	//                        on offer. Answered from what the host already holds, never a guest round trip,
	//                        so a poll costs the loop nothing. Outcome Detail = a JSON
	//                        host.LocalStatus. Local-only: the answer is for the person at the
	//                        machine, like doctor's.
	DirectiveDrive = "drive" // Payload empty. Where this machine finds the household's files as a
	//                        drive, and the account it opens them with. Outcome Detail = a JSON
	//                        host.LocalDrive. Answered from what the host already holds, like
	//                        status. Local-only, and of the local doors only this machine's own
	//                        socket: the answer carries a password, which is for the machine
	//                        that mounts the drive and for nothing inside the guest.
	DirectiveAlertDismiss = "alert-dismiss" // Payload = a JSON AlertDismiss. The household has seen
	//                        one alert: its record in the node's alert store is marked dismissed, so
	//                        it no longer needs attention. Nothing resolves and nothing is
	//                        delivered; the history keeps it. Local-only: the dashboard's Dismiss.
	DirectiveDriverRetry = "driver-retry" // Payload empty. Turn the network driver on again on a
	//                        Windows machine where Briard turned it off, because Windows had crashed
	//                        in it too often; only its crashes from now on count. Refused when it is
	//                        not off. Local-only, and of the local doors only this machine's own
	//                        socket: the tray's press, since the dashboard cannot be reached while
	//                        the driver is off.
	DirectiveStorageResize = "storage-resize" // Payload = a JSON StorageResize. Grow this node's data
	//                        volume by an amount, or shrink it, while the apps run. A grow is
	//                        the disk's file on this machine, then every layer above it in the
	//                        guest; a shrink is those layers from the filesystem down, then the
	//                        file, and needs twice what goes free in the volume. Without Confirm
	//                        nothing changes, and Outcome.Detail says what it would do and what
	//                        room there is for it. It survives a restart of the agent,
	//                        the guest or the machine: the node records what it began and
	//                        finishes it. Refused on a node whose volume is replicated, since
	//                        that volume's size is every member's. `briard storage resize`.
	//                        Local-only, and of the local doors only this machine's own
	//                        socket: the room it takes is this machine's, and nothing inside
	//                        the guest may ask for it.
	DirectiveStorageResizeCancel = "storage-resize-cancel" // Payload empty. End the resize in
	//                        flight and leave the volume as it was. Honoured only while its slow
	//                        part runs: a grow's file being reserved, a shrink's filesystem
	//                        moving what is stored past its new end. Past that the resize
	//                        finishes, and the outcome says so. `briard storage resize cancel`.
	//                        Local-only, like the resize it ends.
	DirectiveStorageMove = "storage-move" // Payload = a JSON StorageMove. Move this node's disks to
	//                        another folder on this machine while the apps run: each disk not
	//                        already there is copied by the VM's own disk layer, and the VM is
	//                        switched to the copy under a pause of a moment. The data disk goes
	//                        first, then the state disk; one that is moved stays moved. Without
	//                        Confirm nothing changes, and Outcome.Detail says which disks would
	//                        move and what room there is for them. Not resumed across a
	//                        restart: what was not moved is moved by asking again.
	//                        `briard storage move`. Local-only, like the resize.
	DirectiveStorageMoveCancel = "storage-move-cancel" // Payload empty. End the move in flight
	//                        while its copy runs: the copy is deleted and the disk stays where
	//                        it is. Past the copy the move finishes in a moment, and the outcome
	//                        says so. `briard storage move cancel`. Local-only.
	DirectiveReportShow = "report-show" // Payload = a failure record's id. Read this machine's own
	//                        record of something that failed here: Outcome.Detail is a JSON
	//                        ReportView, the whole text that a send would send. Local-only: the
	//                        dashboard's Report dialog, for the person at the page.
	DirectiveReportSend = "report-send" // Payload = a JSON ReportSend. Send one failure record to us
	//                        (Report), because the person pressed Send. Refused when the record is not
	//                        the text they were shown. Outcome.Detail = the reference. Local-only: a
	//                        report is the household's to send, so the cloud can neither ask for one
	//                        nor press for them.
)

// ReportView is a DirectiveReportShow's answer.
type ReportView struct {
	Title string    `json:"title"` // what failed, as its alert says it
	At    time.Time `json:"at"`
	Text  string    `json:"text"`
	Hash  string    `json:"hash"`           // of Text: what a ReportSend names
	Sent  string    `json:"sent,omitempty"` // the reference it was sent under
}

// ReportSend is a DirectiveReportSend's payload: the record, the text the person was shown (by its
// hash), and where they asked to be answered.
type ReportSend struct {
	ID      string `json:"id"`
	Hash    string `json:"hash"`
	Contact string `json:"contact,omitempty"`
}

// AlertDismiss is a DirectiveAlertDismiss's payload: the record, by its key and the time it was
// written -- never the key alone, which would dismiss a newer record the household has not seen.
type AlertDismiss struct {
	Key string    `json:"key"`
	At  time.Time `json:"at"`
}

// BackupRestore is a DirectiveBackupRestore's payload: the app, and the night -- a restic
// snapshot id as the dashboard's Backup section lists them, or "latest".
type BackupRestore struct {
	App      string `json:"app"`
	Snapshot string `json:"snapshot"`
}

// BackupNowStart is the DirectiveBackupNow payload that asks for the run without waiting for it.
const BackupNowStart = "start"

// BackupFolder is a DirectiveBackupFolder's payload: the folder, whether the household has
// confirmed the move, and -- for a folder holding another key's backups -- that key.
type BackupFolder struct {
	Folder  string `json:"folder"`
	Key     string `json:"key,omitempty"`
	Confirm bool   `json:"confirm,omitempty"`
}

// StorageResize is a DirectiveStorageResize's payload: an amount with its sign, in whole GiB as
// the data volume's size is written ("+16G" to grow, "-4G" to shrink), and whether to do it or
// only say what it would do.
type StorageResize struct {
	Amount  string `json:"amount"`
	Confirm bool   `json:"confirm,omitempty"`
}

// StorageMove is a DirectiveStorageMove's payload: the folder the disks go to, absolute, and
// whether to do it or only say what it would do.
type StorageMove struct {
	Folder  string `json:"folder"`
	Confirm bool   `json:"confirm,omitempty"`
}

// ConfigSetting is a DirectiveConfigSet's payload: one setting and its new value.
type ConfigSetting struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

// CertBundle is a renewed cert the controller pushes down (JSON-encoded into a DirectiveCert's
// Payload). Cert-only: the node generated the keypair and holds the private key, so only the
// signed certificate crosses the wire (the key never leaves home). The cloud/controller schedules
// + issues (it holds the DNS token + does DNS-01); the node pairs this cert with its stashed key
// and applies both to the replicated volume.
type CertBundle struct {
	Name string `json:"name"`
	Cert string `json:"cert"` // full chain PEM
}

// AgentUpdate is the payload of a DirectiveAgentUpdate: the host-agent release the cloud asks a
// node to converge to. It names a version and nothing else: the node resolves it through the
// signed channel manifest — `stable`, `latest`, or an exact id, floored at stable — so the cloud
// cannot name an arbitrary URL, and everything that ever runs on a node is a published signed
// release (canary builds included). A bad pin or a bad signature is refused and the running
// binary kept (the certificate rule's sibling principle: the node validates, never trusts the
// transport). Version is echoed in NodeStatus.AgentVersion once it commits, so the cloud can
// tell a canary converged before it offers the fleet.
type AgentUpdate struct {
	Version string `json:"version"` // the release to converge to (idempotency + convergence signal)
}

// MeshPeer is one node's placement in a DRBD pairing mesh. The sender (the cloud, or a pairing
// test) computes the whole mesh and sends the same peer set to every node; each renders it into
// its DRBD .res. Disk empty marks the diskless witness (the quorum tiebreaker).
type MeshPeer struct {
	Name    string `json:"name"`
	NodeID  int    `json:"node_id"`
	Address string `json:"address"`        // ip:port on the replication subnet
	Disk    string `json:"disk,omitempty"` // "" = diskless witness
}

// MeshSpec is a DirectivePair payload: the target DRBD mesh plus how this recipient joins it.
// Join selects the side of the pairing: false = the existing serving primary (adjust the running
// resource in place, keep its data), true = a blank joiner (bring up fresh + resync as SyncTarget;
// blank-join only, never merging existing data). SystemDev/SystemCIDR give this node its
// replication-subnet NIC address, configured before DRBD is touched because DRBD binds and
// connects there; SystemDev empty skips it (the address is already configured). The sender
// fills SystemCIDR per recipient.
type MeshSpec struct {
	Resource   string       `json:"resource"`
	Device     string       `json:"device"`
	Peers      []MeshPeer   `json:"peers"`
	Join       bool         `json:"join"`
	SystemDev  string       `json:"system_dev,omitempty"`
	SystemCIDR string       `json:"system_cidr,omitempty"`
	Witness    *MeshWitness `json:"witness,omitempty"`
}

// MeshWitness carries the host-side cloud-witness forwarder wiring for a managed pairing.
// Non-nil only when the mesh's diskless voter is the forwarded cloud witness, reached through
// each anchor's own host witness-forwarder over a private guest↔host link
// (logic lives on the host by default). The recipient anchor uses it to (a) render the explicit-connection
// .res (LocalAddr → drbd.Peer.WitnessLocal; the diskless peer's mesh Address is the host forwarder
// the guest's DRBD dials), (b) address its guest witness NIC (Dev/CIDR = eth3), and (c) start its
// host witness-forwarder (tunnelling that link to Target over mTLS with the host-held anchor cert).
// The private-link numbering is fleet-constant, so this block is identical on every anchor. Nil for
// single-node, LAN-witness, and blank-join meshes — those render as a plain connection-mesh.
type MeshWitness struct {
	Dev        string `json:"dev"`         // guest witness NIC, e.g. "eth3"
	CIDR       string `json:"cidr"`        // its address on the private link, e.g. "10.11.9.2/24"
	LocalAddr  string `json:"local_addr"`  // the anchor's DRBD witness-side local "ip:port", e.g. "10.11.9.2:7789"
	Target     string `json:"target"`      // the cloud witness-proxy address the host forwarder tunnels to
	ServerName string `json:"server_name"` // expected SAN on the witness-proxy server cert
}

// The north-bound control seam. A node POSTs its status up and gets any pending directives back in
// the same response -- poll-based + node-initiated, so it works from behind NAT. Versioned paths so
// node<->controller can't silently drift.
const (
	RegisterPath  = "/v1/register"  // node -> cloud: NodeInfo up, Assignment (tenant/role) back
	ReportPath    = "/v1/report"    // node -> controller: status up, directives down
	ClusterPath   = "/v1/cluster"   // read the aggregate fleet view + verdict
	DirectivePath = "/v1/directive" // admin: enqueue a directive for a node
	HistoryPath   = "/v1/history"   // read a node's event history: ?node=<name>&after=<seq>
	MetricsPath   = "/v1/metrics"   // POST: node uploads hourly aggregates; GET: read ?node=&metric=&since=
	DiagPath      = "/v1/diag"      // read the controller's self-diagnostics (footprint + store size)
	ReadyzPath    = "/readyz"       // deploy readiness: 200+serving when the schema matches this binary, else 503
)

// WishPath is where a node tells us a household's wish (Wish). No token and no node name ride
// it, and it is served outside the managed channel: a node that is not managed sends it too.
const WishPath = "/v1/wish"

// Wish is one of the two things a node sends that are neither health nor control (Report is the
// other): a household pressed "I want this" on an app the catalog lists but cannot install yet, and
// the node tells us which app, once, so the next app built is the one most asked for. Taking the
// wish back sends nothing.
//
// Voter is not the flock's id but a one-way hash of it made for this alone: it lets us count a
// household once however often it presses, and matches nothing else the id feeds (the
// service address, the backup's group). The cloud forgets it after a while and keeps the count.
// Form-encoded rather than JSON, so a plain HTML form with no node behind it can post the same
// fields, Voter empty.
type Wish struct {
	App   string // the catalog name, as the index lists it
	Voter string // 32 hex digits; "" from a form
}

// Form is the request body's fields.
func (w Wish) Form() url.Values {
	v := url.Values{"app": {w.App}}
	if w.Voter != "" {
		v.Set("voter", w.Voter)
	}
	return v
}

// FailureReportPath is where a machine sends a failure report (Report). Like WishPath: no token and
// no node name ride it, and it is served outside the managed channel.
const FailureReportPath = "/v1/failure"

// ReportKeptFor is how long a machine keeps a failure record for somebody to send.
const ReportKeptFor = 14 * 24 * time.Hour

// The bounds of a report, which the sender keeps and the receiver enforces.
const (
	ReportTextMax    = 200_000 // bytes of Text
	ReportContactMax = 200     // bytes of Contact
)

// Report is what a person sends us about something that failed here, by pressing Send on a page
// that shows them the text. It is the one free text that leaves the house, and nothing sends it but
// that press: no schedule, no setting, nothing the cloud can switch on.
//
// It names no home: no node name, no id, no .casa name. This machine's own names are taken out of
// Text before the person is shown it, so what they read is what we get.
type Report struct {
	Kind    string `json:"kind"`              // what failed: "install", or the failure's alert key
	Step    string `json:"step,omitempty"`    // which one: an app's catalog name, or the installer's step
	Release string `json:"release,omitempty"` // the briard release it failed on
	OS      string `json:"os,omitempty"`      // the machine's system (agent/reportcard's OSName)
	Text    string `json:"text"`              // the record, as shown
	Contact string `json:"contact,omitempty"` // where the person asked to be answered; "" is nowhere
}

// ReportReceipt is the answer to a Report: a reference the person can quote when they ask for help.
type ReportReceipt struct {
	Reference string `json:"reference"`
}

// Readyz is a controller instance's deploy-readiness self-report: the /readyz body,
// also the 503 body the gate returns while not serving. State is "serving" (200),
// "starting" (503 -- store unreachable, or the migration hasn't run yet), or "superseded"
// (503 -- a newer instance migrated the DB past this binary; forward-only, so it stands down
// to be retired). Detail is a human-readable reason. The deploy gates cutover on State ==
// serving; a node/UI that gets a 503 simply retries (the report loop already does).
type Readyz struct {
	State  string `json:"state"`
	Detail string `json:"detail,omitempty"`
}

// ReportRequest is a node's periodic status report. CSR carries a DER-encoded certificate
// signing request when the node is responding to a DirectiveCertRequest: the node
// generated the keypair at home and uploads only the CSR for the cloud to sign. Empty on
// every other report.
type ReportRequest struct {
	Status   NodeStatus         `json:"status"`
	CSR      []byte             `json:"csr,omitempty"`
	Outcomes []DirectiveOutcome `json:"outcomes,omitempty"` // terminal results of prior directives
}

// ReportResponse carries any directives queued for the reporting node.
type ReportResponse struct {
	Directives []Directive `json:"directives,omitempty"`
}

// EnqueueRequest queues a directive for a node (admin, DirectivePath).
type EnqueueRequest struct {
	Node      string    `json:"node"`
	Directive Directive `json:"directive"`
}

// Fleet health verdicts (the controller's one-word answer; mirrors fleet-status.sh).
const (
	VerdictHealthy    = "HEALTHY"
	VerdictDegraded   = "DEGRADED"
	VerdictOutage     = "OUTAGE"
	VerdictSplitBrain = "SPLIT-BRAIN"
)

// NodeReport is a node's latest status plus how stale it is.
type NodeReport struct {
	Status NodeStatus `json:"status"`
	AgeSec int        `json:"age_sec"` // since last report; large => not reporting
	Down   bool       `json:"down"`    // never reported, or stale past the threshold
}

// ClusterView is the controller's aggregate answer (ClusterPath): the fleet's nodes, plus a
// one-word verdict and the reasons behind a non-healthy one.
type ClusterView struct {
	Verdict string       `json:"verdict"`
	Reasons []string     `json:"reasons,omitempty"`
	Nodes   []NodeReport `json:"nodes"`
}

// Event is one entry in a node's transition/alert history, the read-side mirror of
// the persisted store event -- like NodeReport mirrors NodeStatus. Seq is the per-node
// monotonic cursor (pass the last seen as `after` to page forward). Tenant is not on the wire
// (single-tenant, and the controller keys on its own tenant, not a client-supplied one).
type Event struct {
	NodeName   string    `json:"node_name"`
	Seq        int64     `json:"seq"`
	ID         string    `json:"id"`     // node-supplied idempotency key (stable across re-delivery)
	Kind       string    `json:"kind"`   // the closed transition taxonomy: health/failover/app/system/role
	Detail     string    `json:"detail"` // human-readable "was → now"
	OccurredAt time.Time `json:"occurred_at"`
	RecordedAt time.Time `json:"recorded_at"`
}

// HistoryResponse carries a page of a node's events in Seq order (HistoryPath). Advance by
// passing the last Seq as the next request's `after`.
type HistoryResponse struct {
	Events []Event `json:"events"`
}

// HealthReport is an aggregate health signal (placeholder).
type HealthReport struct {
	NodeName string
	OK       bool
}

// ClusterState is the cloud's view of a tenant's nodes (placeholder).
type ClusterState struct {
	Tenant string
	Nodes  []NodeStatus
}
