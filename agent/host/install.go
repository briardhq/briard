// `briard-agent install`: lay this node down from a verified artifact set, and -- as a second
// call once the agent's systemd or Windows service runs -- wait for it to answer and hand the
// household its link.
//
// The installer's body lives in the binary the channel can fix: install.sh is fetched from the
// channel root and run once, so whatever it does in shell is frozen where no release can reach it.
// It does only what supervises the agent's own arrival -- root, the bootstrap fetch, this call,
// enabling the systemd unit, the hand-over -- and everything that lays files down is here. The
// Windows installer (install.ps1) calls the same verb rather than re-implementing it.
//
// Two tests decide what belongs in the layout at all, the second wider than the first. Would a
// release ever need to change it? Which device the guest's L2 hangs off, the substrate that
// implies, the addresses this node numbers itself from, whether the tun driver is loaded: all
// revisited at every start (the agent's tick), none laid here. Is it a decision about this
// machine? The identifiers, the console's rotation: the agent's first start makes them, so no
// installer of any OS writes them. The disks are the one exception, made here on a first install
// only (fillEarly): a start of a node that has run never makes one, since a disk missing then is a
// drive that went away, never a node that is new.
//
// It installs no app: a node is a node first (ready, replicating, able to fail over), then you
// choose what runs on it. So the VIP answers with Briard's own page, and the health probe watches
// the reverse proxy there, the one address that answers whether or not anything is installed.
//
// Cattle/pet FHS:
//
//	/opt/briard     = cattle: signed self-updating binaries + qemu bundle + guest image, plus
//	                  config.env, which is not cattle: it says where the disks are and holds
//	                  what the household set, so a reinstall over the node keeps those lines.
//	/var/lib/briard = pet: the data volume and the state disk, which the install makes, and this
//	                  node's identifiers and the subnets it drew, which the agent does.
//	/run/briard     = tmpfs flags.
//
// BRIARD_ARTIFACTS=<dir> installs from a local, already-verified staging dir (the hermetic install
// tests, and a future offline install). Unset = the signed network fetch over the channel.
package host

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"briard.io/agent/install"
	"briard.io/agent/selfupdate"
	"briard.io/shared/atomicfile"
)

// installRoots are the three directories an install lays down, as one value so a test can point
// them at a temp dir. In a real install they are the constants (config_linux.go's note on why the
// prefix cannot move).
type installRoots struct {
	prefix, state, run string
	unitDir            string // where the shipped units go (BRIARD_UNIT_DIR)
	cliLink            string // `briard` on $PATH
}

// Install lays this node down: the verified artifact set (fetched over the channel, or the
// caller's BRIARD_ARTIFACTS dir), the qemu and guest trees, the image, the manifests, the
// frozen update launcher, config.env and the systemd units or Windows services -- everything a
// node's first start reads. It enables nothing and starts nothing; that is the installer's hand-over.
//
// The report card is not here: the caller runs it first, so a refusal means nothing was written.
func Install(ctx context.Context, say, logf func(string, ...any)) (err error) {
	r := installRoots{prefix: prefixDir, state: stateDir, run: runDir}.osRoots()
	if err := os.MkdirAll(filepath.Join(r.prefix, "agent"), 0o755); err != nil {
		return err
	}
	for _, d := range []string{r.state, r.run} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return err
		}
	}

	// ---- the disks, beside the download, on a first install only ----
	fill := r.fillEarly(logf)
	defer func() {
		if err != nil {
			fill.undo()
		}
	}()

	// ---- the artifacts (cattle) ----
	hostSrc, guestSrc := os.Getenv("BRIARD_ARTIFACTS"), os.Getenv("BRIARD_ARTIFACTS")
	staging := "" // the staging dir this call created, if any -- see the removal at the end
	if hostSrc == "" {
		// The signed release channel root, and which release off it: `stable` (what strangers get,
		// a tested pair by construction), `latest` (the most recent publish -- how a release is
		// proven before promotion), `dev` (the last cut from HEAD, ungated, for a test node), or an
		// exact host id. One selector, both chains.
		channel := env("BRIARD_CHANNEL_URL", "https://get.briard.io")
		release := env("BRIARD_RELEASE", install.TargetStable)
		// The release public key: the installer writes it before this runs (it travels inside
		// the installer script, the one thing fetched before anything is on disk to trust).
		keyPath := env("BRIARD_UPDATE_KEYRING", filepath.Join(prefixDir, "keyring.pem"))
		pemBytes, err := os.ReadFile(keyPath)
		if err != nil {
			return fmt.Errorf("read the release keyring %s: %w", keyPath, err)
		}
		kr, err := selfupdate.NewKeyring(pemBytes)
		if err != nil {
			return err
		}
		// Ours to delete, and the only staging dir that is. Recorded in the branch that creates it,
		// not re-derived from BRIARD_ARTIFACTS at the far end: the other branch's artifact dir is
		// the caller's and read-only, and deleting it would be a considerably worse bug than the
		// leak this closes.
		staging = filepath.Join(r.prefix, "staging")
		if err := os.RemoveAll(staging); err != nil {
			return err
		}
		say("fetching + verifying the signed artifact set (briard/%s + vm) ...", release)
		// Both chains, all-or-nothing: staging appears only once both have verified, so a
		// briard bundle never lands without the VM image it was published beside -- unless that
		// image is the one installed here already, which is kept rather than fetched again.
		if err := install.FetchRelease(ctx, channel, release, kr, staging, r.installedImage(), logf); err != nil {
			if install.Unreachable(err) && ctx.Err() == nil {
				logf("%v", err)
				return install.NotReached(channel, "the installer")
			}
			return fmt.Errorf("artifact verification failed (%w); nothing installed", err)
		}
		hostSrc, guestSrc = filepath.Join(staging, install.ChainBriard), filepath.Join(staging, install.ChainVM)
		// The verified qemu bundle arrives as a tarball (FetchRelease expanded the .zst) rooted at
		// the bundle itself (bin/ lib/ share/ PROVENANCE), not at a qemu/ dir, so it is extracted
		// into one -- the shape the local staging dir has.
		if err := os.MkdirAll(filepath.Join(hostSrc, "qemu"), 0o755); err != nil {
			return err
		}
		if err := run(ctx, "tar", "-xf", filepath.Join(hostSrc, qemuBundleTar), "-C", filepath.Join(hostSrc, "qemu")); err != nil {
			return err
		}
		os.Remove(filepath.Join(hostSrc, qemuBundleTar))
	}
	if err := fill.wait(); err != nil {
		return err
	}

	// ---- a node already running here stops first ----
	// Only now, with everything fetched and verified: the household's apps are down for the
	// lay-down alone, never for the download.
	if err := stopRunning(ctx, say); err != nil {
		return fmt.Errorf("stopping the node already installed here: %w", err)
	}
	if err := r.layDown(ctx, hostSrc, guestSrc, say); err != nil {
		return err
	}

	// ---- the staging dir goes ----
	// Every artifact has been copied out, so what is left is a second copy of the largest thing we
	// ship (the guest image byte for byte, a second qemu tree, a second agent: about 1.2 GB) on the
	// same filesystem as the state disk that must grow to hold every app image the household
	// installs. Never fatal: this is space reclaimed from a finished install, not a step whose
	// failure means the install did not happen.
	if staging != "" {
		say("removing the staging directory")
		os.RemoveAll(staging)
	}

	// ---- everything reaches the disk before anything runs it ----
	// A copy returns with the bytes in the page cache, and a rename or a new file's name can reach
	// the disk before its contents do: a power cut in the next few seconds would leave a truncated
	// qemu or image under a verified name, surfacing at the next boot where nobody would connect it
	// to the install. One sync covers every file laid down; it costs seconds, once.
	return flushInstall(ctx, say)
}

// earlyFill is a first install's making of this node's disks (provisionDisks), beside the
// download, on the disks config.env will name, before the agent exists. A start makes one only to
// finish an install that did not (finishDisks). made is the disks it is making for the first time,
// the ones an install that fails removes again: a household that gives up on a failed install would
// otherwise keep gigabytes of zeros that no Installed apps entry removes. A nil earlyFill is no
// fill, and every method is a no-op on it.
//
// They are removed only while config.env is not written. Once it names them this is a node, whatever
// step failed after: the install run again is one over a node, which makes no disk, and a restart
// before it starts the agent, which waits for them.
type earlyFill struct {
	config string // config.env, absent when the fill began
	done   chan struct{}
	err    error // the fill's result, once done is closed
	made   []string
}

// fillEarly starts the fill on a first install. First means no config.env and no identity in the
// state directory: an install over a node makes no disk, and one an uninstall kept the data of
// (config.env stays with the state directory) or whose config.env went another way is a node
// that is not new either, however its files look. The size is the agent's: what the operator
// named (BRIARD_DATA_SIZE, which writeConfig copies in), else its default.
//
// On Windows the disks are made before the lay-down restricts the tree to SYSTEM and
// Administrators (layDownOS), in a directory Users can read, and hold nothing but zeros until
// then; the restriction's reset reaches them, as it does every file under the prefix. Elsewhere
// the reservation is instant (fallocate), and the fill is over before the download has begun.
func (r installRoots) fillEarly(logf func(string, ...any)) *earlyFill {
	if exists(filepath.Join(r.prefix, "config.env")) || recordedIdentity(r.state).node != "" {
		return nil
	}
	cfg := Config{DataDisk: r.dataDisk(), StateDisk: r.stateDisk(), DataSize: env("BRIARD_DATA_SIZE", defaultDataSize)}
	var made []string
	for _, p := range []string{cfg.DataDisk, cfg.StateDisk} {
		if _, err := os.Lstat(p); errors.Is(err, os.ErrNotExist) {
			made = append(made, p)
		}
	}
	if len(made) == 0 {
		return nil
	}
	e := &earlyFill{config: filepath.Join(r.prefix, "config.env"), done: make(chan struct{}), made: made}
	go func() { e.err = cfg.provisionDisks(context.Background(), logf); close(e.done) }()
	return e
}

// wait ends the fill, and its failure is the install's: no start makes what it could not.
func (e *earlyFill) wait() error {
	if e == nil {
		return nil
	}
	<-e.done
	if e.err != nil {
		return fmt.Errorf("making this node's disks: %w", e.err)
	}
	return nil
}

// undo removes the disks this fill made, once it has ended, unless config.env names them by now.
// Each was absent when this install looked, and only this install writes there before the agent
// exists: the branch that made them is the proof they are its own.
func (e *earlyFill) undo() {
	if e == nil {
		return
	}
	<-e.done
	if _, err := os.Lstat(e.config); !errors.Is(err, os.ErrNotExist) {
		return
	}
	for _, p := range e.made {
		os.Remove(p)
	}
}

// layDown places a staged artifact set -- hostSrc the briard chain, guestSrc the vm chain (the
// same flat dir on the BRIARD_ARTIFACTS path) -- under the roots.
func (r installRoots) layDown(ctx context.Context, hostSrc, guestSrc string, say func(string, ...any)) error {
	agentDir := filepath.Join(r.prefix, "agent")
	if err := installFile(filepath.Join(hostSrc, agentExe), filepath.Join(agentDir, agentExe), 0o755); err != nil {
		return fmt.Errorf("staging dir %s has no usable %s: %w", hostSrc, agentExe, err)
	}

	// tether, beside the agent, which installs it as an OS service once it runs (tether.go).
	// Existence-guarded: a local artifact dir may carry none.
	if src := filepath.Join(hostSrc, tetherExe); exists(src) {
		if err := installFile(src, filepath.Join(agentDir, tetherExe), 0o755); err != nil {
			return err
		}
		if err := tetherAt(r.prefix, agentDir).forget(); err != nil {
			return err
		}
	}

	// The qemu tree, reached through a link: one extracted bundle per release lives at
	// agent/qemu-<release>/, inside the directory self-update swaps in, and agent/qemu is a symlink
	// to the current one. An update extracts the next release's tree beside it and stages qemu.next
	// as a link; the swap moves qemu by renaming links, so no recursive delete ever runs near the
	// committed tree. The tree is named by the installed release when a manifest is present, so a
	// later pin back to it reuses the tree; the local staging path has no manifest and gets a fixed
	// name. (On Linux <prefix>/qemu is also a public link onto agent/qemu -- install_linux.go says
	// why.)
	rel := "install"
	if m, err := install.ReadManifest(filepath.Join(hostSrc, install.ManifestName)); err == nil && m.Version != "" {
		rel = m.Version
	}
	qemuTree := filepath.Join(agentDir, "qemu-"+rel)
	if err := freshDir(qemuTree); err != nil {
		return err
	}
	if err := copyTree(ctx, filepath.Join(hostSrc, "qemu"), qemuTree); err != nil {
		return err
	}
	if err := makeWritable(ctx, qemuTree); err != nil {
		return err
	}
	if err := relink(filepath.Base(qemuTree), filepath.Join(agentDir, "qemu")); err != nil {
		return err
	}

	// The guest bundle: the briard binaries the guest runs, shipped in the host chain and pushed
	// into the guest by the agent at every bring-up; same tree-and-link shape as qemu, same swap.
	// Existence-guarded: a channel without one leaves the guest on the image's firmware, which
	// refuses every non-firmware verb, so an install that finds a bundle must land it.
	if bundle := filepath.Join(hostSrc, "guest-bundle.tar"); exists(bundle) {
		guestTree := filepath.Join(agentDir, "guest-"+rel)
		if err := freshDir(guestTree); err != nil {
			return err
		}
		if err := run(ctx, "tar", "-xf", bundle, "-C", guestTree); err != nil {
			return err
		}
		if err := makeWritable(ctx, guestTree); err != nil {
			return err
		}
		if err := relink(filepath.Base(guestTree), filepath.Join(agentDir, "guest")); err != nil {
			return err
		}
	}
	// The installed manifest, beside what it describes: the exact signed bytes that verified, so
	// the node can say which release it is on and the update path can diff the target's manifest
	// against it to fetch only what changed. Absent on a local staging path that carries none.
	if m := filepath.Join(hostSrc, install.ManifestName); exists(m) {
		if err := installFile(m, filepath.Join(agentDir, install.ManifestName), 0o644); err != nil {
			return err
		}
	}
	if err := r.layDownImage(guestSrc, say); err != nil {
		return err
	}
	return r.layDownOS(ctx, hostSrc, say)
}

// dataDisk and stateDisk are where this node's disks live (config.env's DATA_DISK and STATE_DISK).
func (r installRoots) dataDisk() string  { return filepath.Join(r.state, "data.img") }
func (r installRoots) stateDisk() string { return filepath.Join(r.state, "state.img") }

// imagePath is where the guest image lives (config.env's GUEST_IMAGE).
func (r installRoots) imagePath() string {
	return filepath.Join(r.prefix, "guest-image", "nixos.qcow2")
}

// installedImage is the vm release of the image installed here, by the manifest kept beside it;
// "" when there is no image, or no manifest to say which it is -- either way it is fetched.
func (r installRoots) installedImage() string {
	if !exists(r.imagePath()) {
		return ""
	}
	m, err := install.ReadManifest(filepath.Join(filepath.Dir(r.imagePath()), install.ManifestName))
	if err != nil {
		return ""
	}
	return m.Version
}

// layDownImage places the guest image from src -- the vm chain's verified set, or a caller's flat
// staging dir -- with its manifest. It is the one way the image lands: the install calls it, and
// so does the first start that fetches an image the install did not lay down (finish.go). A src
// with no image is not a failure: the image installed here is kept, or, with none, the first
// start fetches it -- the Store's exe may fetch nothing while it runs.
//
// The guest chain's manifest goes twice: the copy under guest-image/ describes the image on disk;
// the one in the state dir is the node-local record (pet state) of the release this node runs,
// because the guest itself knows only a closure path and the stable path orders on a release id;
// it follows the running OS as updates land.
func (r installRoots) layDownImage(src string, say func(string, ...any)) error {
	image := r.imagePath()
	if !exists(filepath.Join(src, "nixos.qcow2")) {
		if exists(image) {
			say("keeping the VM image installed here")
		} else {
			say("no VM image in this install: briard's first start fetches it")
		}
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(image), 0o755); err != nil {
		return err
	}
	if err := installFile(filepath.Join(src, "nixos.qcow2"), image, 0); err != nil {
		return err
	}
	m := filepath.Join(src, install.ManifestName)
	if !exists(m) {
		// A manifest left by the image this one replaced would vouch for the wrong bytes, and the
		// skip rule (installedImage) believes it.
		if err := os.Remove(filepath.Join(filepath.Dir(image), install.ManifestName)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	}
	for _, dst := range []string{filepath.Join(filepath.Dir(image), install.ManifestName), filepath.Join(r.state, "guest-release.json")} {
		if err := installFile(m, dst, 0o644); err != nil {
			return err
		}
	}
	return nil
}

// installEnvKey is an operator setting in the installer's environment: BRIARD_ + a config.env key.
var installEnvKey = regexp.MustCompile(`^BRIARD_[A-Z0-9_]*$`)

// installOnlyKeys configure the install rather than the node: a local artifact dir, which release,
// where the units go -- plus BRIARD_CONFIG, which names config.env itself, so copying it in would
// be a node telling itself where it already is.
var installOnlyKeys = map[string]bool{
	"BRIARD_ARTIFACTS": true, "BRIARD_RELEASE": true, "BRIARD_UNIT_DIR": true, "BRIARD_CONFIG": true,
}

// writeConfig writes config.env -- a file, not the unit, because some of these are decisions the
// agent revisits, and a decision it can revisit has to live somewhere it can rewrite
// (configset.go). The agent layers the environment on top (loadConfigFile), so a rig that exports
// a variable still wins. Plain and greppable at 2am; 0600 because it is root's business alone.
//
// ⚠️ Four kinds of line, and only four: what this install laid down (the paths of what it
// created or staged, and where the agent's disks go), who installed it (their backup folder, and
// on Windows their SID: only a human at install knows whose machine it is), what the operator
// said, copied verbatim from the environment, and what the household changed since with `briard
// config set` (configSetKeys), carried over from the file this one replaces unless the
// environment names the key. An install over a node is the upgrade path, and it must not turn a
// backup the household turned off back on, or give its address back to DHCP. Deliberately no
// defaults: an absent key is answered from config.go's shipped default, which a release can
// change and a line in this file could not.
// ⚠️ And no identifiers: the node id, the flock id and the flock name are minted once into pet
// state at the agent's first start (identity.go), never written here.
//
// bundle is the per-OS block naming the qemu this install laid down (and, on Linux, the launch
// wrapper): the one part of the file whose shape differs by OS.
func (r installRoots) writeConfig(ctx context.Context, bundle string, say func(string, ...any)) error {
	path := filepath.Join(r.prefix, "config.env")
	kept := keptSettings(path)
	var b strings.Builder
	fmt.Fprintf(&b, `# briard node configuration, written by `+"`briard-agent install`"+`. KEY=value, one per line; blank lines and
# '#' comments are ignored, whitespace either side of the '=' is trimmed, and NOTHING else is
# parsed -- no quoting, no expansion, no export. Every value is a path, a device name, an
# address or a duration. What each key MEANS, and what it defaults to when absent, is
# agent/host/config.go -- not this file, and not the installer that wrote it.
# The bundle THIS INSTALL laid down, and the disks: where a first install made them, or where
# "briard storage move" put them since. Paths to files, so they are facts about this host rather than defaults -- and their absence is a decision too, which is
# why the agent defaults none of them: an empty one is how a harness says it has no such disk.
%sGUEST_IMAGE=%s
DATA_DISK=%s
STATE_DISK=%s
`, bundle, r.imagePath(), keptDisk(kept, "DATA_DISK", r.dataDisk()), keptDisk(kept, "STATE_DISK", r.stateDisk()))
	for _, k := range configSetKeys {
		if v, ok := kept[k]; ok && k != "DATA_DISK" && k != "STATE_DISK" {
			fmt.Fprintf(&b, "%s=%s\n", k, v)
		}
	}
	if v, ok := kept["BACKUP_DIR"]; ok {
		if v == "" {
			say("nightly backups stay off, as this node had them")
		} else {
			say("nightly backups still go to %s", strings.Replace(v, documentsPlaceholder, "Documents", 1))
		}
	} else if dir := backupFolder(ctx); dir != "" {
		fmt.Fprintf(&b, "BACKUP_DIR=%s\n", dir)
		say("nightly backups go to %s", strings.Replace(dir, documentsPlaceholder, "Documents", 1))
	}
	if sid := installUser(); sid != "" {
		fmt.Fprintf(&b, "INSTALL_USER_SID=%s\n", sid)
	}
	// The operator's own settings: every BRIARD_* in the environment, prefix stripped, so
	// `BRIARD_CPU=qemu64` becomes `CPU=qemu64` and the rule is one sentence rather than a table to
	// keep in step with config.go. Sorted, so two installs given the same environment produce
	// byte-identical files; single-line by the format's own rule.
	var lines []string
	for _, kv := range os.Environ() {
		k, v, _ := strings.Cut(kv, "=")
		if !installEnvKey.MatchString(k) || installOnlyKeys[k] || strings.Contains(v, "\n") {
			continue
		}
		lines = append(lines, strings.TrimPrefix(kv, "BRIARD_"))
	}
	sort.Strings(lines)
	for _, l := range lines {
		b.WriteString(l + "\n")
	}
	// Durable, as setConfigKey writes it too: an install interrupted by a
	// power cut leaves the last complete file, never a torn one the agent would boot on.
	if err := atomicfile.Write(path, []byte(b.String()), 0o600, 0o755); err != nil {
		return err
	}
	return os.Chmod(path, 0o600)
}

// keptDisk is where a disk is: where the config.env this install replaces says, when it names it
// (`briard storage move` put it elsewhere), else where this install lays its disks.
func keptDisk(kept map[string]string, key, laid string) string {
	if v := kept[key]; v != "" {
		return v
	}
	return laid
}

// keptSettings reads the `config set` keys from the config.env an install is about to replace,
// as the agent reads them (KEY=value, both halves trimmed), leaving out any the installer's
// environment names: that line comes from the environment instead. An empty value is kept, since
// `BACKUP_DIR=` is how the household turned the backup off. No file, as on a first install,
// keeps nothing.
func keptSettings(path string) map[string]string {
	kept := map[string]string{}
	b, err := os.ReadFile(path)
	if err != nil {
		return kept
	}
	for _, line := range strings.Split(string(b), "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
		k = strings.TrimSpace(k)
		if _, named := os.LookupEnv("BRIARD_" + k); !ok || named || !slices.Contains(configSetKeys, k) {
			continue
		}
		kept[k] = strings.TrimSpace(v)
	}
	return kept
}

// installFile copies src to dst whole: into a temp name beside it, then renamed over, so a binary
// a running process holds is replaced rather than rewritten under it (install(1)'s unlink, without
// the moment where neither exists). mode 0 keeps the source's permissions under the umask, the
// way cp(1) creates a file; anything else is set exactly, the way install -m does.
func installFile(src, dst string, mode os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	fi, err := in.Stat()
	if err != nil {
		return err
	}
	tmp := dst + ".install-tmp"
	os.Remove(tmp)
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, fi.Mode().Perm())
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		os.Remove(tmp)
		return fmt.Errorf("copy %s: %w", src, err)
	}
	if err := out.Sync(); err != nil {
		out.Close()
		os.Remove(tmp)
		return err
	}
	if err := out.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	if mode != 0 {
		if err := os.Chmod(tmp, mode); err != nil {
			os.Remove(tmp)
			return err
		}
	}
	return os.Rename(tmp, dst)
}

// freshDir makes dir empty: whatever an earlier install left under this release's name goes.
// On a reinstall the node was running a moment ago (stopRunning), and on Windows a file of the
// qemu tree can still be held briefly after qemu has gone (`Access is denied`), so the delete is
// retried (removeRetried).
func freshDir(dir string) error {
	if err := removeRetried(dir, func(f string, a ...any) { log.Printf("install: "+f, a...) }); err != nil {
		return err
	}
	return os.MkdirAll(dir, 0o755)
}

// removeRetried is os.RemoveAll, retried and bounded: on Windows something can still hold a file
// briefly after the process that used it has gone. The retry outlasts a holder that lets go, and
// the logf line says it was needed; a delete that still fails past the bound is a real failure,
// and the caller says so.
func removeRetried(dir string, logf func(string, ...any)) error {
	deadline := time.Now().Add(removeBound)
	for first := true; ; first = false {
		err := os.RemoveAll(dir)
		if err == nil {
			return nil
		}
		if time.Now().After(deadline) {
			return err
		}
		if first {
			logf("%v; retrying for up to %s", err, removeBound)
		}
		time.Sleep(500 * time.Millisecond)
	}
}

// removeBound bounds removeRetried's retries.
const removeBound = 30 * time.Second

// relink points link at target, replacing whatever link was there (ln -sfnT).
func relink(target, link string) error {
	if err := os.Remove(link); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return os.Symlink(target, link)
}

// run executes one tool every host we install on already has -- tar, cp, chmod, sync; on Windows
// tar, icacls, netsh, schtasks -- and returns its output as the error.
func run(ctx context.Context, name string, args ...string) error {
	if out, err := exec.CommandContext(ctx, name, args...).CombinedOutput(); err != nil {
		return fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}

// installWaitBound is how long the closing waits for the node to answer. Past it the closing says
// how to get a link instead: one printed before the reverse proxy is up would 503 in the household's face.
const installWaitBound = 180 * time.Second

// installLink picks the coded dashboard link out of what `briard open` printed; installHealthy is
// the agent's status line once the node is primary and its chain passed the health gate.
var (
	installLink    = regexp.MustCompile(`https?://[^ ]+/\?code=[0-9a-f]+`)
	installHealthy = regexp.MustCompile(`primary=true.*healthy=true`)
)

// InstallWait is `briard-agent install -wait`, install.sh's hand-over once the agent's unit runs
// (on Windows the tray's --open is the hand-over): wait, bounded, for the agent's own word that
// the node is primary and its chain (the reverse proxy, the dashboard) passed its health gate --
// the status line it logs, the same signal the tier-4 rig waits on, and local (no name to
// resolve, no address to know under DHCP) -- then print what `briard open` says, its one-time
// link included, and hand that link to a desktop browser.
//
// ⚠️ The agent's own words are printed, not re-rendered here: `briard open` says what is on the
// node, the same answer a household gets running it a month from now. No address is printed
// before the node answers: until then a name or an address is a promise about a node still
// booting -- and under DHCP there is no address to print at all.
func InstallWait(ctx context.Context, say func(string, ...any)) error {
	// The mark the agent's log is read from: a reinstall's log still holds the previous life's
	// "healthy=true", and a link minted on a stale line is minted before the guest exists.
	since := agentLogMark()
	say("installed. briard is starting (up to 3 minutes)...")
	report := ""
	if agentLogReadable() {
		for deadline := time.Now().Add(installWaitBound); time.Now().Before(deadline); {
			journal := agentLogSince(ctx, since)
			// The agent refusing ends the wait as a failure, in its own words: a node that cannot
			// serve must not leave the household waiting out the bound for a sentence that says
			// "still starting". Two say so: a router that leases the flock nothing of its own on a
			// single-anchor substrate (lease.go, remedied by `config set vip`), and a Windows
			// restart still owed (restart.go). ⚠️ Asked before healthy: a refusal is final for this
			// wait, and a status line logged in the same pass must not outvote it.
			if refused := refusedLine(journal); refused != "" {
				return fmt.Errorf("briard is installed but cannot serve your home: %s", refused)
			}
			if installHealthy.Match(journal) {
				out, err := exec.CommandContext(ctx, filepath.Join(prefixDir, "agent", agentExe), "open").Output()
				if report = string(out); err != nil {
					report = ""
				}
				if report != "" {
					break
				}
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(5 * time.Second):
			}
		}
	}
	if report == "" {
		say("briard is still starting. once it answers, get a one-time link to the Briard dashboard with: %s", openHint)
		return nil
	}
	say("your Briard dashboard is ready:")
	say("")
	fmt.Print(strings.TrimRight(report, "\n") + "\n")
	say("another link, any time: %s", openHint)
	// The desktop hand-off needs the bare URL, so it is picked back out of what was printed rather
	// than minted a second time -- a second mint would burn the link just shown.
	openForUser(installLink.FindString(report), say)
	return nil
}

// refusedLine is the first "network: refused: <why>" the agent logged, as <why>; "" if none.
func refusedLine(journal []byte) string {
	for _, l := range bytes.Split(journal, []byte("\n")) {
		if _, why, ok := bytes.Cut(l, []byte("network: refused: ")); ok {
			return string(why)
		}
	}
	return ""
}
