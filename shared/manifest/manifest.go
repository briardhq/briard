// Package manifest is the Briard app manifest: the signed, published description of a
// catalogued app, and the thing `briard app install` acts on. Three properties, none of them
// incidental:
//
//  1. It is runtime-neutral. The layering is manifest (published, signed) -> a renderer on the
//     node (podman/quadlet-specific, swappable) -> systemd units. The manifest names what an app
//     is, never how one podman version spells it: the same reasoning that named `reverse-proxy`
//     for the role rather than the mechanism.
//
//  2. It is a security boundary. Upstream compose can ask for `privileged`, arbitrary host binds,
//     the docker socket; this schema cannot express any of them, and the node is designed to
//     execute what it is given without judgement, so capability comes by omission, and what we do
//     not model is not merely refused but unsayable. The discipline this demands: model only what
//     catalogued apps need and expand deliberately, or it becomes a compose reimplementation. Host
//     networking is the one capability that is sayable (`Network`): silence means private, so
//     omission yields the less capable shape, and asking for host is a deliberate act recorded in
//     the identity hash.
//
//     ⚠️ The test for the next field, because the risk is not one bad field but a plausible
//     fourth, fifth and sixth: a field earns its place only if a catalogued app cannot be operated
//     correctly without it, and the alternative is worse than the field. Host networking passes
//     both: Home Assistant cannot find devices without it, and the alternative is granting it to
//     every app. "Some app might want it", "compose has it" and "it would be more flexible" are
//     not arguments; the answer to those is a curated catalog.
//
//     Validate() is the second half of that boundary. A renderer writes INI, so every string that
//     reaches a unit file is checked for newlines here: otherwise a single manifest field could
//     carry "\nPodmanArgs=--privileged" and re-open by injection precisely what the schema closed
//     by omission. Names are checked as slugs for the same reason: they become path elements and
//     unit names, where "../" is arbitrary file write as root.
//
//  3. Its content hash is the app identity. That transitively pins the whole container set, keeps
//     the identity content-addressed and node-independent, and gives the upgrade path its shape:
//     a new manifest is a new identity -> announce -> snapshot -> switch -> health-gate -> roll
//     back to the previous manifest, already on the volume.
package manifest

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"
)

// slug is what may become a systemd unit name or a path element: lowercase alphanumeric with
// internal dashes. Deliberately narrow — this is the check that keeps a catalog entry from
// naming "../../etc/systemd/system/anything" or a unit that collides with ours.
var slug = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,30}[a-z0-9])?$`)

// releaseID is a release id of the release channel: the epoch, the commit hour as eight digits,
// and the short revision. MinBriard is one, and is compared on the middle field.
var releaseID = regexp.MustCompile(`^v[0-9]+\.[0-9]{8}\.[0-9a-f]{7,40}$`)

// ValidName reports whether name has the shape of a catalog name, for a reader that receives
// one from outside the catalog and must not hold anything else.
func ValidName(name string) bool { return slug.MatchString(name) }

// envKey mirrors the shell/systemd convention. Values are free-form apart from the newline ban.
var envKey = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// commandArg is what one argument of a container's command may hold: letters, digits and the
// punctuation of flags, paths and addresses. Closed rather than escaped, because the node writes
// the arguments into a unit's command line, where a space splits one in two, a quote or a
// backslash changes what follows, `$` names a variable and `%` a specifier, and a lone `;` once
// began a second command. None of those has a use in a flag that escaping would be worth.
var commandArg = regexp.MustCompile(`^[A-Za-z0-9._,:=+/@-]+$`)

// digestRef matches a fully digest-pinned OCI reference (repo@sha256:<64 hex>). A tag is
// deliberately not accepted: it is mutable, so a tagged manifest would make the app identity a
// promise someone else can silently change, the one thing the content-hash identity exists to
// prevent. The optional `:<port>` after the first component is load-bearing, not decoration: a
// registry on a non-default port (`registry.example.com:5000/foo@sha256:…`) is an ordinary
// deployment, and a pattern without it silently refuses every one of them.
var digestRef = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]*(:[0-9]{1,5})?(/[a-zA-Z0-9._-]+)*@sha256:[a-f0-9]{64}$`)

// ErrInvalid wraps every schema violation, so a caller can refuse a whole manifest on one check.
var ErrInvalid = errors.New("manifest: invalid")

// Manifest describes one installable app. An app is one or more containers sharing a
// network namespace (a pod), and what they keep lives in the storage tiers: one area per tier the
// app mounts, each a subvolume of its own, with the directories its containers mount as plain
// subdirectories inside it. Plain, and a requirement rather than a preference: `data.restore`
// runs `btrfs subvolume delete`, which refuses on a subvolume that contains nested subvolumes, so
// a mounted directory cannot itself be a subvolume.
type Manifest struct {
	// Name is the app slug — its unit prefix, its subvolume name, and the handle a user
	// types. Stable across versions; changing it is a different app, not an upgrade.
	Name string `json:"name"`
	// Version is the version of an entry written before each container carried its own: its
	// containers' versions joined by `-`, which is also its file's name. An entry written since
	// leaves it empty, and its list line names its file. For people only (Shown): what decides
	// an update is the Identity, never a version.
	Version string `json:"version,omitempty"`
	// Containers is the pod, in the order they should be declared. Exactly one must be marked
	// Primary (see Container.Primary).
	Containers []Container `json:"containers"`
	// Size is what a node downloads to install this app: the compressed layers of every
	// container's image, summed -- the number a progress bar is a fraction of.
	// InstalledSize is what the image store holds once pulled: the same layers uncompressed --
	// the number a free-space check is against, because compressed bytes understate disk by
	// two to four times (Home Assistant 2026.7.1: 622 MB down, 2.49 GB on disk). Two scalars
	// rather than a layer table: the digest above already commits to every layer, and podman's
	// own store knows each finished layer's size; the totals are the only numbers a node cannot
	// learn until the pull is over. Size also bounds each image pull (quadlet.PullTimeout).
	// Both or neither; zero means unmeasured (no bar, no gate, the default pull bound).
	Size          int64 `json:"size,omitempty"`
	InstalledSize int64 `json:"installedSize,omitempty"`
	// MinMemoryMB is what the app typically holds, in MB: what covers half of its time in
	// ordinary use, with data in it -- a median, not its worst case and, the field's name
	// notwithstanding, not the least it runs in. The node grows its guest to the system's share
	// plus every installed app's figure before the apps start, and before installing one more;
	// anything above it is found at runtime, by growth. Zero means the entry does not say (the
	// app counts for nothing until it needs more, and has no limit).
	MinMemoryMB int `json:"minMemoryMB,omitempty"`
	// PeakMemoryMB is the app's heaviest ordinary work on a large install, in MB (a library
	// scan, a full sync, with far more in the app than a new household has): the line between
	// what the app is expected to hold and what it is not. A ceiling, so it errs high: set
	// under an install's real size it has an app that is only large killed, reported or
	// restarted, and set over it a leak is only noticed later. Optional; an entry that does not
	// say has PeakFactor times MinMemoryMB (PeakMB). It sizes the container's memory limit
	// (agent/quadlet), and it is what the node compares the app against when it says the app
	// holds more than expected. Never under MinMemoryMB; or NoPeak, for an app whose own containers
	// are a household's choice (an engine running whatever it is given), where any ceiling is a
	// guess: it has a typical figure and no limit, and is never reported or restarted for its size.
	PeakMemoryMB int `json:"peakMemoryMB,omitempty"`
	// MinBriard is the oldest briard release that can run this version, as a release id of the
	// release channel (`v5.26112015.d76f0bc`); empty means any. A version that needs something
	// of the agent that an older one lacks, a container the agent has to configure, says so
	// here, and an older agent refuses it and names the remedy, where it would otherwise start
	// a pod it only half understands. The agent updates first, then what it manages.
	//
	// Here and not on the list's line: the floor is a fact about this version's contents, and it
	// travels with the manifest wherever one is kept. It is how a field an older agent would
	// ignore is held back from that agent (Parse): one that changes how the app runs, where its
	// data lives or who reaches it names the first release that knows it.
	MinBriard string `json:"minBriard,omitempty"`
	// Network is the pod's networking mode: "host" or "private". Silence means private, which is
	// property 2 in the small: omission yields the less capable shape, a pod that can reach
	// nothing but itself and whatever the node deliberately routes or publishes to it.
	//
	// It is a neutral word, never a quadlet directive ("host", not "Network=host"), by property 1:
	// this document names what an app is, never how one podman version spells it, so that the
	// renderer stays swappable. A raw directive would weld a permanently-identified signed artifact
	// to podman's config syntax, and because the content hash is the identity the spelling could
	// not be quietly fixed later without re-minting every entry in the catalog. `Mounts` already
	// draw this line correctly: they say `/config`, not `Volume=…:/config`.
	//
	// Host networking is for the discovery-dependent few: Home Assistant needs mDNS/SSDP to find
	// devices on the household LAN, and the HASS periphery skews the same way (ESPHome, Music
	// Assistant). A broker, a media server or a photo app wants a private pod, reached through the
	// reverse proxy or a published port, which is why the default does not hand a container the
	// household's LAN, and saying "host" is a deliberate, reviewable act recorded in the identity
	// hash.
	Network string `json:"network,omitempty"`
	// Ports are the container ports this app publishes to the household, each reachable at the
	// node's service address on the same number. A list rather than a host:container map: for every
	// app we can foresee the two are the same number, and a map would spend a second field on
	// expressing the identity function. The catalog picks them, a node-level allocation decided in
	// a published document: safe because the catalog is curated and hand-checked for conflicts,
	// which is also why there is no runtime port-collision pre-flight; two entries wanting one port
	// is a review failure, not a runtime one.
	//
	// It is how an app that cannot be fronted reaches anyone: a reverse proxy can serve HTTP and
	// nothing else, so mosquitto's MQTT on 1883 has no route and never will; publishing is the
	// whole of its reachability, and the reverse proxy is not involved.
	//
	// ⚠️ Meaningless under host networking, and refused there rather than ignored: a host-networked
	// pod already holds the guest's ports, so there is nothing to publish, and podman rejects the
	// combination outright. A manifest asking for both would describe an app no node could run,
	// exactly what Validate exists to catch before a household does.
	Ports []int `json:"ports,omitempty"`
}

// Container is one member of the app's pod.
type Container struct {
	// Name is the container's slug within the app, and its unit's.
	Name string `json:"name"`
	// Version is the release of what Image holds: its upstream's, or for an image of ours the
	// release of what it packages (Samba's), whatever it is rebuilt as. The first container's is
	// the app's version as a person is told it (Shown); every container of an entry carries one,
	// or none does. An image that moves under the same release is said to move all the same
	// (Release.Moved compares images too).
	Version string `json:"version,omitempty"`
	// Image is a digest-pinned OCI reference. Digest-pinned means trust is source-independent,
	// which is what lets the image come from upstream, from our mirror, or from a tarball
	// without changing what "this app" means.
	Image string `json:"image"`
	// Mounts are the only places the container may write that outlive it. None means the
	// container is stateless — the honest encoding of "this one keeps nothing", rather than
	// handing it a directory it will never write. There is no access to a tier as a whole: a
	// tier is what the node does with a directory, and the manifest names the directories.
	Mounts []Mount `json:"mounts,omitempty"`
	// Env is the container's environment. A value is opaque but for UserPlaceholder, the one
	// meaning a `$` may carry; newlines are forbidden.
	Env map[string]string `json:"env,omitempty"`
	// Command is the container's command line, its image's own when empty: the arguments its
	// entrypoint is given, never the entrypoint. For an image whose own command would listen where
	// the product does not want it to (Docker's engine, ESPHome's dashboard); it runs inside the
	// container's confinement, in an image this entry already pins, so it grants nothing. Each
	// argument is one word of commandArg's characters: what the node writes is a unit's command line,
	// where a space splits, a quote quotes, and `$` and `%` expand.
	Command []string `json:"command,omitempty"`
	// Primary marks the container the reverse proxy forwards to and the health gate probes.
	// Exactly one container carries it, because "is the app serving?" must have one answer.
	Primary bool `json:"primary,omitempty"`
	// Port is the primary container's listening port, and HealthPath its readiness path. Both
	// are meaningful only on the primary; the routing table's route and health URL are built
	// from them (agent/guestagent's routesFor). On a container started on connect (Start), Port
	// is the one whose first connection starts it.
	Port       int    `json:"port,omitempty"`
	HealthPath string `json:"healthPath,omitempty"`
	// Start says when the container runs: empty for with its app, StartOnConnect for at the first
	// connection to its Port on the guest's loopback. For a container that only another of the
	// app's containers talks to, and that a household may never use (Home Assistant's Matter
	// Server): installed with the app, and holding no memory until it is asked for. Named for
	// the property rather than the mechanism, so that another way to start on demand is another
	// value.
	Start string `json:"start,omitempty"`
}

// StartOnConnect is Container.Start for a container started by the first connection to its
// port. The node holds the port on the guest's loopback and passes each connection to
// OnConnectSocket, which the container listens on: a unix socket, so that what holds the port
// before the container runs and what answers on it once it does are never two listeners on one
// address.
const StartOnConnect = "on-connect"

// OnConnectSocket is where a container started on connect listens, inside the container: the
// node's to fix, and the entry's to name in the command it gives the container.
const OnConnectSocket = "/run/briard-socket/socket"

// OnConnect reports whether the container is started by the first connection to its port.
func (c Container) OnConnect() bool { return c.Start == StartOnConnect }

// Mount is one directory of the app's area in a tier, at Path inside the container. Two
// containers naming the same tier and Dir share the directory. A mount is a rename and an rmdir
// boundary: the container cannot move a file across it, nor remove the mount point itself, so a
// mount nested inside another goes only where the app's own code tolerates both, read in its
// upstream source for each entry.
type Mount struct {
	// Tier is what the node does with the directory: one of the Tier* values.
	Tier string `json:"tier"`
	// Dir is the directory's name in the app's area. In the files tier it is what the
	// household sees.
	Dir string `json:"dir"`
	// Path is where it appears inside the container: absolute and clean.
	Path string `json:"path"`
}

// The storage tiers, named for what the node does with what they hold. A closed set, spelled here
// rather than at each end, so a catalog entry and a node cannot disagree about one.
const (
	// TierData is what the app keeps to run -- its settings, its database: snapshotted as its
	// History, backed up, rolled back with the app.
	TierData = "data"
	// TierFiles is what the household keeps in the app: versioned, backed up, never rolled back.
	TierFiles = "files"
	// TierCache is what the app can make again: neither snapshotted nor backed up, and emptied
	// whenever its data is rolled back -- a newer version's cache beside older data is how a
	// downgrade breaks an app.
	TierCache = "cache"
	// TierUnversioned is what is kept but not copied: neither snapshotted nor backed up, never
	// emptied -- an app's own backups, its exports.
	TierUnversioned = "unversioned"
)

// Tiers lists the storage tiers.
var Tiers = []string{TierData, TierFiles, TierCache, TierUnversioned}

// UsesTier reports whether any container of the app mounts the tier.
func (m Manifest) UsesTier(tier string) bool {
	return slices.ContainsFunc(m.Containers, func(c Container) bool { return c.UsesTier(tier) })
}

// UsesTier reports whether the container mounts the tier.
func (c Container) UsesTier(tier string) bool {
	return slices.ContainsFunc(c.Mounts, func(mt Mount) bool { return mt.Tier == tier })
}

// UserPlaceholder, in a container's env value, stands for the username of the person the node
// belongs to. The node resolves it when the container starts, so one manifest names a first
// account after whoever installed it. It is the only variable a value may name: a username is
// letters, digits, `_` and `-`, which is safe wherever an app puts it, and a value that could
// name anything else would be a catalog entry reading the node's environment.
const UserPlaceholder = "${BRIARD_USERNAME}"

// NamesUser reports whether any container of the app names the user in its env.
func (m Manifest) NamesUser() bool {
	return slices.ContainsFunc(m.Containers, Container.NamesUser)
}

// NamesUser reports whether the container's env names the user.
func (c Container) NamesUser() bool {
	for _, v := range c.Env {
		if strings.Contains(v, UserPlaceholder) {
			return true
		}
	}
	return false
}

// Identity is the manifest's content hash — the app identity (property 3 above). It is
// computed over the exact signed bytes, never a re-marshalling of the parsed struct, because
// re-encoding can reorder or reformat and would silently mint a different identity for the same
// signed document.
type Identity string

// Primary returns the container the reverse proxy forwards to. Validate guarantees exactly one.
func (m Manifest) Primary() Container {
	for _, c := range m.Containers {
		if c.Primary {
			return c
		}
	}
	return Container{}
}

// Parse decodes and validates a manifest, returning it with the identity of the bytes given.
// A field this build does not know is ignored, and the app runs without it: what the schema
// cannot say it cannot grant, so a field a node ignores is a capability it does not give. What
// an older node must not run without (a field that changes how the app runs, where its data
// lives or who reaches it) is held back by MinBriard, which every node reads. The catalog's own
// check refuses unknown fields, so a misspelt one fails there, never quietly on a node.
func Parse(raw []byte) (Manifest, Identity, error) {
	var m Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return Manifest{}, "", fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	if err := m.Validate(); err != nil {
		return Manifest{}, "", err
	}
	return m, identityOf(raw), nil
}

// identityOf is the Identity of exact bytes, before anything has parsed them.
func identityOf(raw []byte) Identity {
	sum := sha256.Sum256(raw)
	return Identity("sha256:" + hex.EncodeToString(sum[:]))
}

// Validate enforces the security boundary. Every rule here exists because the renderer writes
// INI and the paths become real paths; none of it is style.
func (m Manifest) Validate() error {
	if !slug.MatchString(m.Name) {
		return fmt.Errorf("%w: app name %q is not a slug", ErrInvalid, m.Name)
	}
	if err := safeValue("version", m.Version); err != nil {
		return err
	}
	if len(m.Containers) > 0 && m.Shown() == "" {
		return fmt.Errorf("%w: app %q names no version", ErrInvalid, m.Name)
	}
	if m.MinBriard != "" && !releaseID.MatchString(m.MinBriard) {
		return fmt.Errorf("%w: minBriard %q is not a release id", ErrInvalid, m.MinBriard)
	}
	switch m.Network {
	case "", NetworkPrivate, NetworkHost:
	default:
		// A closed enum, refused rather than defaulted. Defaulting an unrecognised word to private
		// would be the safe-looking choice and the wrong one: a catalog entry that means to ask for
		// host networking and misspells it would install, run, and fail to find a single device,
		// with nothing anywhere saying why. Refusing names the typo at the door.
		return fmt.Errorf("%w: app %q network %q is not one of %q, %q (or absent, meaning private)",
			ErrInvalid, m.Name, m.Network, NetworkHost, NetworkPrivate)
	}
	seenPort := map[int]bool{}
	for _, p := range m.Ports {
		if p < 1 || p > 65535 {
			return fmt.Errorf("%w: app %q publishes port %d, out of range", ErrInvalid, m.Name, p)
		}
		if seenPort[p] {
			return fmt.Errorf("%w: app %q publishes port %d twice", ErrInvalid, m.Name, p)
		}
		seenPort[p] = true
	}
	if len(m.Ports) > 0 && m.HostNetwork() {
		// Not a style rule: podman refuses port bindings on a host-networked pod, so this manifest
		// describes an app no node could start. Caught here rather than at the household.
		return fmt.Errorf("%w: app %q asks for host networking and publishes ports; a host-networked pod already holds the guest's ports", ErrInvalid, m.Name)
	}
	if len(m.Containers) == 0 {
		return fmt.Errorf("%w: app %q declares no containers", ErrInvalid, m.Name)
	}
	if m.MinMemoryMB < 0 {
		return fmt.Errorf("%w: app %q has a negative minMemoryMB", ErrInvalid, m.Name)
	}
	if (m.PeakMemoryMB < 0 && m.PeakMemoryMB != NoPeak) || (m.PeakMemoryMB > 0 && m.PeakMemoryMB < max(m.MinMemoryMB, 1)) || (m.PeakMemoryMB != 0 && m.MinMemoryMB == 0) {
		return fmt.Errorf("%w: app %q has a peakMemoryMB of %d, which is under its minMemoryMB of %d or stands without one", ErrInvalid, m.Name, m.PeakMemoryMB, m.MinMemoryMB)
	}
	if m.Size < 0 || m.InstalledSize < 0 {
		return fmt.Errorf("%w: app %q has a negative size", ErrInvalid, m.Name)
	}
	if (m.Size == 0) != (m.InstalledSize == 0) {
		// Both or neither: a bar with no gate, or a gate with no bar, is an entry half-measured.
		return fmt.Errorf("%w: app %q declares size and installedSize together or not at all", ErrInvalid, m.Name)
	}
	if m.InstalledSize < m.Size {
		return fmt.Errorf("%w: app %q is smaller installed (%d) than downloaded (%d); the two are swapped", ErrInvalid, m.Name, m.InstalledSize, m.Size)
	}
	seen := make(map[string]bool, len(m.Containers))
	primaries := 0
	for _, c := range m.Containers {
		if !slug.MatchString(c.Name) {
			return fmt.Errorf("%w: container name %q is not a slug", ErrInvalid, c.Name)
		}
		if seen[c.Name] {
			// Duplicate names would collide on the unit and container name
			// (quadlet.ContainerName), so one container would silently replace the other.
			return fmt.Errorf("%w: duplicate container name %q", ErrInvalid, c.Name)
		}
		seen[c.Name] = true
		if (c.Version == "") != (m.Containers[0].Version == "") {
			// All or none: the first container's version is the app's, and what an update moved
			// is read container by container (Release.Since).
			return fmt.Errorf("%w: container %q names a version and another does not; every container names one, or none does", ErrInvalid, c.Name)
		}
		if err := safeValue("container version", c.Version); err != nil {
			return err
		}
		if !digestRef.MatchString(c.Image) {
			return fmt.Errorf("%w: container %q image %q is not digest-pinned (want repo@sha256:...)", ErrInvalid, c.Name, c.Image)
		}
		// `..` is a legal-looking path component to the pattern above (dots and dashes are allowed
		// inside a component) but is not one the OCI grammar permits, and a reference carrying it
		// is either malformed or trying something. Same refusal as mounts and health paths.
		if strings.Contains(c.Image, "..") {
			return fmt.Errorf("%w: container %q image %q contains %q", ErrInvalid, c.Name, c.Image, "..")
		}
		paths := map[string]bool{}
		for _, mt := range c.Mounts {
			if !slices.Contains(Tiers, mt.Tier) {
				// A closed enum, refused rather than defaulted, as Network is: a misspelt tier
				// read as data would roll a household's files back with the app.
				return fmt.Errorf("%w: container %q mounts tier %q, not one of %q", ErrInvalid, c.Name, mt.Tier, Tiers)
			}
			if !slug.MatchString(mt.Dir) {
				return fmt.Errorf("%w: container %q mount dir %q is not one plain name", ErrInvalid, c.Name, mt.Dir)
			}
			if !path.IsAbs(mt.Path) || path.Clean(mt.Path) != mt.Path || strings.Contains(mt.Path, "..") {
				return fmt.Errorf("%w: container %q mount %q is not a clean absolute path", ErrInvalid, c.Name, mt.Path)
			}
			if err := safeValue("mount", mt.Path); err != nil {
				return err
			}
			if paths[mt.Path] {
				return fmt.Errorf("%w: container %q mounts two directories at %q", ErrInvalid, c.Name, mt.Path)
			}
			paths[mt.Path] = true
		}
		for k, v := range c.Env {
			if !envKey.MatchString(k) {
				return fmt.Errorf("%w: container %q env key %q is not an identifier", ErrInvalid, c.Name, k)
			}
			if err := safeValue("env "+k, v); err != nil {
				return err
			}
			// The node's init system expands a `$` in a unit's command line, so one left in a value
			// would reach the app as something the entry never wrote.
			if strings.Contains(strings.ReplaceAll(v, UserPlaceholder, ""), "$") {
				return fmt.Errorf("%w: container %q env %s holds a $ that is not %s", ErrInvalid, c.Name, k, UserPlaceholder)
			}
		}
		for _, a := range c.Command {
			if !commandArg.MatchString(a) {
				return fmt.Errorf("%w: container %q command argument %q holds more than one plain word", ErrInvalid, c.Name, a)
			}
		}
		switch c.Start {
		case "":
		case StartOnConnect:
			// The node holds the port on the guest's loopback, which is the pod's only under host
			// networking; a private pod has a loopback of its own, out of the guest's reach.
			if !m.HostNetwork() {
				return fmt.Errorf("%w: container %q is started on connect in a pod that is not on the guest's network", ErrInvalid, c.Name)
			}
			// Started by a connection, the primary would be started by the health probe, and an
			// app whose serving container is not running is down.
			if c.Primary {
				return fmt.Errorf("%w: primary container %q cannot be started on connect", ErrInvalid, c.Name)
			}
			if c.Port < 1 || c.Port > 65535 {
				return fmt.Errorf("%w: container %q is started on connect with port %d, out of range", ErrInvalid, c.Name, c.Port)
			}
		default:
			// A closed enum, refused rather than defaulted, as Network is: a misspelt value read as
			// "with the app" would start what the entry meant to keep stopped.
			return fmt.Errorf("%w: container %q start %q is not %q (or absent, meaning with its app)", ErrInvalid, c.Name, c.Start, StartOnConnect)
		}
		if c.Primary {
			primaries++
			if c.Port < 1 || c.Port > 65535 {
				return fmt.Errorf("%w: primary container %q port %d out of range", ErrInvalid, c.Name, c.Port)
			}
			if !strings.HasPrefix(c.HealthPath, "/") || strings.Contains(c.HealthPath, "..") {
				return fmt.Errorf("%w: primary container %q healthPath %q must be an absolute URL path", ErrInvalid, c.Name, c.HealthPath)
			}
			if err := safeValue("healthPath", c.HealthPath); err != nil {
				return err
			}
		}
	}
	if primaries != 1 {
		// Not a style rule: the reverse proxy has one backend and the health gate one verdict, so
		// zero primaries leaves both undefined and two makes them ambiguous.
		return fmt.Errorf("%w: app %q must mark exactly one primary container, found %d", ErrInvalid, m.Name, primaries)
	}
	return nil
}

// safeValue rejects anything that could break out of a rendered INI line. A newline is the
// injection: "\nPodmanArgs=--privileged" in any rendered field would grant, by smuggling, the
// exact capability the schema withholds by omission. NUL and carriage return go too — both are
// line-terminator-adjacent and neither has a legitimate use in these fields.
func safeValue(what, v string) error {
	if strings.ContainsAny(v, "\n\r\x00") {
		return fmt.Errorf("%w: %s contains a line break or NUL", ErrInvalid, what)
	}
	return nil
}

// The values Manifest.Network takes. A closed set, spelled here rather than at each end, so a
// catalog entry and a node cannot disagree about what a manifest meant. NetworkPrivate is also
// what an absent field means, and both spellings are accepted: the explicit word is clearer in a
// catalog entry a human reviews, and silence means the same.
const (
	NetworkHost    = "host"
	NetworkPrivate = "private"
)

// HostNetwork reports whether this app's pod shares the guest's network namespace. The one
// question every reader asks (the renderer, converge, agent/mosquitto), so that "" and "private"
// cannot be handled differently by accident.
func (m Manifest) HostNetwork() bool { return m.Network == NetworkHost }

// PeakFactor is an app's peak as a multiple of what it typically holds, for an entry that
// declares no peak of its own.
const PeakFactor = 4

// NoPeak is the PeakMemoryMB of an app with a typical figure and no ceiling.
const NoPeak = -1

// PeakMB is the app's peak memory in MB: the entry's PeakMemoryMB, or PeakFactor times what it
// typically holds. Zero when the entry declares neither, or NoPeak.
func (m Manifest) PeakMB() int {
	if m.PeakMemoryMB == NoPeak {
		return 0
	}
	if m.PeakMemoryMB > 0 {
		return m.PeakMemoryMB
	}
	return PeakFactor * m.MinMemoryMB
}

// Shown is the app's version as a person is told it: its first container's, or for an entry
// written before containers carried theirs, the entry's own. Home Assistant's is the one its
// households follow; the Matter Server's beside it, nobody does.
func (m Manifest) Shown() string {
	if len(m.Containers) > 0 && m.Containers[0].Version != "" {
		return m.Containers[0].Version
	}
	return m.Version
}

// Release is what a person is told of one version of an app, and what tells two versions
// apart for them: its shown version and each container's.
type Release struct {
	Version string
	Parts   []Part
}

// Part is one container of a release: its name, its version (empty in an entry written before
// containers carried theirs) and its image.
type Part struct {
	Name    string `json:"name"`
	Version string `json:"version,omitempty"`
	Image   string `json:"image"`
}

// Release is the manifest's release.
func (m Manifest) Release() Release {
	r := Release{Version: m.Shown()}
	for _, c := range m.Containers {
		r.Parts = append(r.Parts, Part{Name: c.Name, Version: c.Version, Image: c.Image})
	}
	return r
}

// NoteSep joins a version and what else an update moved: `2026.12.1 · Matter update`.
const NoteSep = " · "

// Since is what a person is told of the move to r from another release of the app, in one
// wording wherever a version is said: the new version when it moved, and nothing of the other
// containers; when it did not, the version and a word for what did, `2026.12.1 · Matter
// update`, or `2026.12.1 · settings update` when no container moved (a change of how the entry
// runs). "update" reads as a change, never as a version, so two in a row say the same.
func (r Release) Since(from Release) string {
	if r.Version != from.Version {
		return r.Version
	}
	if names := r.Moved(from); len(names) > 0 {
		return r.Version + NoteSep + names + " update"
	}
	return r.Version + NoteSep + "settings update"
}

// Moved names, for a person, the containers after the first whose version or image differs
// from another release's, or that it did not have: `Matter`, `Matter and Samba`. Empty when
// none did. The first container's is the version itself, which Since says.
func (r Release) Moved(from Release) string {
	var names []string
	for i, p := range r.Parts {
		if i == 0 {
			continue
		}
		j := slices.IndexFunc(from.Parts, func(q Part) bool { return q.Name == p.Name })
		if j < 0 || from.Parts[j].Version != p.Version || from.Parts[j].Image != p.Image {
			names = append(names, strings.ToUpper(p.Name[:1])+p.Name[1:])
		}
	}
	switch len(names) {
	case 0:
		return ""
	case 1:
		return names[0]
	}
	return strings.Join(names[:len(names)-1], ", ") + " and " + names[len(names)-1]
}
