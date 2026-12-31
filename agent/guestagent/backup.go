package guestagent

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base32"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"path"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"briard.io/agent/guestagent/outbox"
	"briard.io/agent/quadlet"
	"briard.io/shared/dashboard"
	"briard.io/shared/manifest"
)

// The backup runs in the background, the recorder check's shape (dbcheck.go): data.backup starts
// it and answers at once, and the report goes to the outbox once it is over. A first run copies the
// whole volume and a later one still reads every changed file; either would far outlast the
// host's short call, which its loop waits on.
//
// What is backed up is everything a fresh install needs to come back as this household, laid out
// under one root (backupRoot), one directory per storage tier, in two snapshots. The data's,
// tagged data:
//
//	data/<app>/                the newest member of the app's ring, bind-mounted read-only
//	briard/members/<app>.json  that member's sidecar: the manifest its data was written under
//	briard/volume/                 the volume's flock-scoped facts -- .vip-address, .apps/, tls/,
//	                               the user's record (account.json)
//	briard/host/<name>             the host's own facts, handed over in the request
//
// and then the household's files', tagged files:
//
//	files/<app>/                   the newest version of the files of every app that mounts the files tier
//
// The data is the History sample, whatever trigger took it, so consistency comes with it and
// there is no second snapshot schedule; crash-consistent is what every nightly tool gives, and
// waiting for a quiesced member would skip an app that never has one. Its sidecar travels with it
// because an app's data is only usable beside the code that wrote it. The volume's facts and the
// host's are read at run time, not at the member's: they are what the household has now. Members
// are read from the ring, never from the request (no path comes off the wire); the host's facts
// arrive as content under names the guest checks.
//
// The repository is the host's: restic's REST backend, served by the host agent on the private
// link and written into the household's folder. The request carries its URL; the guest keeps
// neither it nor the host's facts past the run. The key is the volume's (backupKey below). The
// report goes to the outbox once the run is over. The busy flag is this process's, as the check's
// is: a restart loses a running backup, and the next run's unlock clears the lock it leaves.
var backups struct {
	sync.Mutex
	busy bool // a backup is running, or its report is not yet in the outbox
}

// The repository key lives on the replicated volume, beside the certificate's private key: one
// repository per household and one key opens it, so the key is the flock's, shared by every node
// and read by whichever is Primary tonight. In a node's own state directory, each node of a pair
// would mint its own and the one that promoted next could not open what the other wrote. Nothing
// needs the key without the volume (the run, a restore and the page all stand on it mounted), and
// a household whose volume is gone has only the copy it saved.
//
// Minted when the volume is mounted on the node that promoted (PrimaryStorage), so the dashboard,
// which reads the file itself, has a key to show from the page's first open; anything that needs
// the key before that mints it too. Only where the volume is mounted (anywhere else the path is
// the empty mountpoint) and only when the file is absent, never when it cannot be read: a new key
// over an unreadable old one would orphan every snapshot the old one opens. Synced like
// .vip-address, as the next promotion may follow a power cut. Under one mutex, because two of the
// agent's own asks (a run, a restore) may both find no key at once, and two minted keys would
// leave the repository opened under one the volume does not hold. The mount's mint runs in its
// own process, which the mutex does not reach; nothing races it, because it is the first member of
// the chain and nothing else stands on the volume until it has finished. Base32 in groups of four: a person copies it by hand from the dashboard, and 160
// bits read aloud is eight short groups.
const (
	backupKeyFile = dashboard.BackupKeyPath
	// backupKeySavedFile marks that the household said it has a copy of the key elsewhere -- the
	// household's word, so the flock's, like the key it is about.
	backupKeySavedFile = dashboard.BackupKeySavedPath
)

var backupKeyMu sync.Mutex

func backupKey(ctx context.Context, x Executor) (string, error) {
	backupKeyMu.Lock()
	defer backupKeyMu.Unlock()
	if !isMountPoint(x, dataMountRoot) {
		return "", errors.New("the data volume is not mounted here")
	}
	if exists(x, backupKeyFile) {
		b, err := x.ReadFile(backupKeyFile)
		if err != nil {
			return "", err
		}
		if k := strings.TrimSpace(string(b)); k != "" {
			return k, nil
		}
		return "", errors.New(backupKeyFile + " is empty")
	}
	raw := make([]byte, 20)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	enc := strings.ToLower(base32.StdEncoding.EncodeToString(raw))
	var groups []string
	for i := 0; i < len(enc); i += 4 {
		groups = append(groups, enc[i:i+4])
	}
	k := strings.Join(groups, "-")
	if out, err := x.Run(ctx, "install", "-m", "0600", "/dev/null", backupKeyFile); err != nil {
		return "", fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
	}
	if err := x.WriteFile(backupKeyFile, []byte(k+"\n")); err != nil {
		return "", err
	}
	if out, err := x.Run(ctx, "sync", "-f", dataMountRoot); err != nil {
		return "", fmt.Errorf("sync: %w: %s", err, strings.TrimSpace(string(out)))
	}
	log.Printf("backup: minted the household's repository key")
	return k, nil
}

// BackupKey is what the page shows of the key: the key itself, and whether the household said it
// has a copy somewhere else.
type BackupKey struct {
	Key   string `json:"key"`
	Saved bool   `json:"saved"`
}

// backupKeyRequest asks for the key, minting it if there is none; Saved true records the
// household's word that it is saved.
type backupKeyRequest struct {
	Saved bool `json:"saved,omitempty"`
}

func backupKeyState(ctx context.Context, x Executor, req backupKeyRequest) (BackupKey, error) {
	k, err := backupKey(ctx, x)
	if err != nil {
		return BackupKey{}, err
	}
	if req.Saved {
		if out, err := x.Run(ctx, "touch", backupKeySavedFile); err != nil {
			return BackupKey{}, fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
		}
		if out, err := x.Run(ctx, "sync", "-f", dataMountRoot); err != nil {
			return BackupKey{}, fmt.Errorf("sync: %w: %s", err, strings.TrimSpace(string(out)))
		}
	}
	return BackupKey{Key: k, Saved: exists(x, backupKeySavedFile)}, nil
}

const (
	// backupRoot holds the paths restic backs up, which never change: restic finds a run's parent
	// snapshot by them, and member names carry their stamp -- backing up `.snapshots/...`
	// directly, or one path per app, would rescan every file whenever either changed.
	backupRoot = "/run/briard/backup"
	// The data's snapshot is backupData, the mount points, and backupFacts, the copies -- ours
	// alone and never a mount, so clearing them cannot reach a member.
	backupData  = backupRoot + "/data"
	backupFacts = backupRoot + "/briard"
	// The files' snapshot is backupFiles: a path of its own, so restic's forget (grouped by host
	// and paths) keeps its nights apart from the data's and finds its parent among its own.
	backupFiles = backupRoot + "/files"
	// Each snapshot is tagged with its tier: the list and a "latest" restore read the data's by
	// it, and a person reading `restic snapshots` tells the two apart by it.
	backupDataTag  = "data"
	backupFilesTag = "files"
	// backupPasswordFile holds the repository password for the run only, 0600 on tmpfs and outside
	// backupRoot: an argument or an environment variable would put it in /proc for the run's whole
	// length, and inside the root it would be backed up beside what it opens.
	backupPasswordFile = "/run/briard/backup.password"
	// backupRepositoryFile holds where the repository is, on the same terms: the host's URL carries
	// the store's password, and a command line is repeated in every error this file reports.
	backupRepositoryFile = "/run/briard/backup.repository"
	// backupHost is the name a snapshot is taken under when the request names no group: a guest
	// with no host (Backup below).
	backupHost = "briard"
)

// volumeFacts are the replicated volume's flock-scoped facts -- the ones every node shares and
// whichever promotes next reads -- copied whole when present. tls/ carries the private key; the
// repository is encrypted under the household's key. The user's record rides with them because
// every app matches its account on the username in it: a restore that came back as a different
// user would be a stranger to every app it restored.
var volumeFacts = []string{dataMountRoot + "/.vip-address", manifestDir, tlsDir, dashboard.AccountPath}

// backupRequest is what the host hands a run: where the repository is, whose snapshots these are,
// and the facts only the host holds.
type backupRequest struct {
	// Repository is the REST endpoint's URL (http://...). The guest prefixes the backend itself,
	// so the host can only ever point a run at a REST server.
	Repository string `json:"repository"`
	// Group is the name every snapshot is taken under and the only group the retention touches:
	// restic groups snapshots by host for parent detection and for forget. The household's, not
	// the node's -- the flock id -- so a failover continues one ladder rather than starting a
	// second, and a repository an earlier household wrote is never pruned by this one: its nights
	// stay, there to restore from until somebody deletes them on purpose, rather than pushed out
	// by a new install's near-empty data.
	Group string `json:"group,omitempty"`
	// Host is the host's node-held facts a new install could not re-derive, by file name.
	Host map[string][]byte `json:"host,omitempty"`
	// Started is the host's time for the run, which the report carries back: the host records the
	// night by it, and may take the report in a later session than the one that started it.
	Started time.Time `json:"started,omitzero"`
}

// BackupReport is one finished run. Error set with a Snapshot is a snapshot restic took but
// could not complete cleanly (a file it could not read); Error alone is a run that saved nothing.
// Neither set is a node with nothing to back up.
type BackupReport struct {
	Snapshot string   `json:"snapshot,omitempty"`
	Apps     []string `json:"apps,omitempty"`
	// FilesSnapshot is the household's files' snapshot and FilesAreas the apps whose files it holds;
	// Files and BytesAdded count both snapshots.
	FilesSnapshot string   `json:"filesSnapshot,omitempty"`
	FilesAreas    []string `json:"filesAreas,omitempty"`
	Files         int      `json:"files"`
	BytesAdded    int64    `json:"bytesAdded"`
	Error         string   `json:"error,omitempty"`
	// WrongKey says the Error is a repository the volume's key does not open: one an earlier
	// install of this folder wrote, or one made with another key. The page offers to adopt it.
	WrongKey bool `json:"wrongKey,omitempty"`
	// Started is the request's: the host's time for the run.
	Started time.Time `json:"started,omitzero"`
}

// ResticWrongKey is what restic says when a repository exists and the password is not one of
// its keys -- the one open failure that is a question for the household rather than for a disk.
const ResticWrongKey = "wrong password or no key found"

// startBackup starts a run in the background and reports whether it did. It does not when one is
// running. The report goes to the outbox once the run is over.
func startBackup(x Executor, req backupRequest) (bool, error) {
	if !strings.HasPrefix(req.Repository, "http://") && !strings.HasPrefix(req.Repository, "https://") {
		return false, fmt.Errorf("%s: the repository is not a REST URL: %q", verbDataBackup, req.Repository)
	}
	for name := range req.Host {
		if name == "" || name == "." || strings.ContainsAny(name, `/\`) || strings.Contains(name, "..") {
			return false, fmt.Errorf("%s: unsafe host fact name %q", verbDataBackup, name)
		}
	}
	backups.Lock()
	defer backups.Unlock()
	if backups.busy {
		return false, nil
	}
	backups.busy = true
	go func() {
		// Not the request's context: that ends with the reply, and this outlives it.
		rep := runBackup(context.Background(), x, req)
		rep.Started = req.Started
		spoolReport(outbox.KindBackupReport, rep)
		backups.Lock()
		backups.busy = false
		backups.Unlock()
	}()
	return true, nil
}

// newestMembers is the member each installed app's backup reads: the newest of its ring.
// An app with no member yet (installed, never started) is left out. An uninstalled app's kept copy
// is its member while it is kept (uninstall.go).
func newestMembers(ctx context.Context, x Executor) (map[string]string, error) {
	out, err := installedNewestMembers(ctx, x)
	if err != nil {
		return nil, err
	}
	for _, k := range keptCopies(ctx, x) { // oldest first, so the newest wins
		if !k.files {
			out[k.app] = k.path
		}
	}
	return out, nil
}

func installedNewestMembers(ctx context.Context, x Executor) (map[string]string, error) {
	names, err := manifestNames(ctx, x)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, n := range names {
		svc := strings.TrimSuffix(n, ".json")
		ring, err := listMembers(ctx, x, svc)
		if err != nil {
			return nil, err
		}
		if len(ring) > 0 {
			out[svc] = ring[len(ring)-1].Member // oldest first
		}
	}
	return out, nil
}

// newestFileVersions is the version each files area's backup reads: the newest. An app has a
// files area only if it mounts the files tier, so every app with a version is one the household
// keeps files in.
func newestFileVersions(ctx context.Context, x Executor) map[string]string {
	out, at := map[string]string{}, map[string]time.Time{}
	for _, m := range fileVersions(ctx, x) {
		if m.at.After(at[m.app]) {
			out[m.app], at[m.app] = m.path, m.at
		}
	}
	for _, k := range keptCopies(ctx, x) { // an uninstalled app's files, while they are kept
		if k.files {
			out[k.app] = k.path
		}
	}
	return out
}

// markKept marks the kept copies among the members a finished backup holds (uninstall.go).
func markKept(x Executor, run func(string, ...string) error, members map[string]string) {
	for _, m := range members {
		if _, tr, _, ok := quadlet.ParseSnapshotMember(path.Base(m)); ok && tr == quadlet.TriggerUninstall {
			markBackedUp(x, run, m)
		}
	}
}

// runBackup is one run: lay out the tree, open (or create) the repository, clear a stale lock,
// back up, apply the retention, take the tree down. Everything that stops it becomes the
// report's Error.
func runBackup(ctx context.Context, x Executor, req backupRequest) BackupReport {
	run := func(name string, args ...string) ([]byte, error) {
		out, err := x.Run(ctx, name, args...)
		if err != nil {
			return out, fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, strings.TrimSpace(string(out)))
		}
		return out, nil
	}
	fail := func(err error) BackupReport {
		log.Printf("backup: %v", err)
		return BackupReport{Error: err.Error()}
	}
	members, err := newestMembers(ctx, x)
	if err != nil {
		return fail(fmt.Errorf("the ring could not be read: %w", err))
	}
	if len(members) == 0 {
		return BackupReport{}
	}

	secret := func(path string, data []byte) error {
		if _, err := run("install", "-D", "-m", "0600", "/dev/null", path); err != nil {
			return err
		}
		if err := x.WriteFile(path, data); err != nil {
			return fmt.Errorf("write %s: %w", path, err)
		}
		return nil
	}
	key, err := backupKey(ctx, x)
	if err != nil {
		return fail(fmt.Errorf("no repository key: %w", err))
	}
	defer x.Run(ctx, "rm", "-f", backupPasswordFile, backupRepositoryFile)
	if err := secret(backupPasswordFile, []byte(key)); err != nil {
		return fail(err)
	}
	if err := secret(backupRepositoryFile, []byte("rest:"+req.Repository)); err != nil {
		return fail(err)
	}

	// The tree. The copies first: a run that died left them (and they may hold the host's
	// secrets), and they are never a mount. Then a mount a dead run left is in the way of this
	// one; not being mounted is the ordinary answer.
	var mounted, apps []string
	defer func() {
		for _, p := range mounted {
			if _, err := run("umount", p); err != nil {
				log.Printf("backup: %v", err)
			}
		}
		if _, err := run("rm", "-rf", backupFacts); err != nil {
			log.Printf("backup: %v", err)
		}
	}()
	if _, err := run("rm", "-rf", backupFacts); err != nil {
		return fail(err)
	}
	for _, d := range []string{backupFacts + "/members", backupFacts + "/volume"} {
		if _, err := run("mkdir", "-p", d); err != nil {
			return fail(err)
		}
	}
	for _, svc := range slices.Sorted(maps.Keys(members)) {
		member, p := members[svc], backupData+"/"+svc
		_, _ = x.Run(ctx, "umount", p)
		if _, err := run("mkdir", "-p", p); err != nil {
			return fail(err)
		}
		if _, err := run("mount", "-o", "bind,ro", member, p); err != nil {
			return fail(err)
		}
		mounted = append(mounted, p)
		apps = append(apps, svc)
		if _, err := run("cp", "-a", quadlet.SnapshotSidecar(member), backupFacts+"/members/"+svc+".json"); err != nil {
			return fail(err)
		}
	}
	for _, f := range volumeFacts {
		if !exists(x, f) {
			continue // not every volume has every fact: no VIP set, no cert yet
		}
		if _, err := run("cp", "-a", f, backupFacts+"/volume/"); err != nil {
			return fail(err)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(req.Host)) {
		if err := secret(backupFacts+"/host/"+name, req.Host[name]); err != nil {
			return fail(err)
		}
	}

	repo := []string{"--repository-file", backupRepositoryFile, "--password-file", backupPasswordFile,
		// No local cache: the guest's root is tmpfs, so a cache is memory, and the repository is
		// one hop away on the private link.
		"--no-cache"}
	restic := func(args ...string) ([]byte, error) { return run("restic", append(slices.Clone(repo), args...)...) }

	// Opened, or else created. init refuses a repository that exists, so a config that could
	// not be read for any other reason (a wrong password, the store down) fails here too rather
	// than being replaced.
	if _, err := restic("cat", "config"); err != nil {
		if strings.Contains(err.Error(), ResticWrongKey) {
			rep := fail(fmt.Errorf("the folder holds a backup made with another key"))
			rep.WrongKey = true
			return rep
		}
		if _, ierr := restic("init"); ierr != nil {
			return fail(errors.Join(err, ierr))
		}
	}
	// One writer by construction -- only the Primary runs this, one run at a time -- so a lock
	// still in the repository is always a run that died (a guest reboot mid-run).
	if _, err := restic("unlock"); err != nil {
		return fail(err)
	}
	group := req.Group
	if group == "" {
		group = backupHost
	}
	// An app's own backups are no second copy here: they are in its unversioned area, never in a
	// member.
	out, err := restic("backup", "--json", "--quiet", "--host", group, "--tag", backupDataTag, backupData, backupFacts)
	rep := backupSummary(out)
	rep.Apps = apps
	runErr := func(name string, args ...string) error { _, err := run(name, args...); return err }
	if err != nil {
		rep.Error = err.Error()
		log.Printf("backup: %v", err)
		if rep.Snapshot == "" {
			return rep
		}
	} else {
		markKept(x, runErr, members)
	}
	// The household's files, after the data, in a snapshot of their own: a library's first copy
	// can run for hours and a folder can fill on it, and neither may cost the night its apps'
	// backup, which has landed by now. An interrupted run is not lost either: the next reuses every
	// block this one wrote. Nothing restores it: the household's files are never rolled back.
	files := func() error {
		members := newestFileVersions(ctx, x)
		if len(members) == 0 {
			return nil
		}
		for _, app := range slices.Sorted(maps.Keys(members)) {
			p := backupFiles + "/" + app
			_, _ = x.Run(ctx, "umount", p)
			if _, err := run("mkdir", "-p", p); err != nil {
				return err
			}
			if _, err := run("mount", "-o", "bind,ro", members[app], p); err != nil {
				return err
			}
			mounted = append(mounted, p)
			rep.FilesAreas = append(rep.FilesAreas, app)
		}
		out, err := restic("backup", "--json", "--quiet", "--host", group, "--tag", backupFilesTag, backupFiles)
		u := backupSummary(out)
		rep.FilesSnapshot, rep.Files, rep.BytesAdded = u.Snapshot, rep.Files+u.Files, rep.BytesAdded+u.BytesAdded
		if err == nil {
			markKept(x, runErr, members)
		}
		return err
	}
	if err := files(); err != nil {
		rep.Error = strings.TrimSpace(rep.Error + "\nyour files: " + err.Error())
		log.Printf("backup: your files: %v", err)
	}
	// Our group only (backupRequest.Group): restic applies the policy per group and keep-* counts
	// snapshots, not days, so another household's nights in this repository stay exactly as they
	// are -- but the flag says so, rather than the policy's arithmetic. The data's and the files'
	// snapshots have different paths, so they are two groups under the one policy.
	//
	// Three weekly are two past ones: restic counts the running week, whose last is the newest
	// night, already kept as a daily. Two would leave one past week, and on a Monday its last night
	// is yesterday's: with three, a night at least a week old is always there.
	if _, err := restic("forget", "--host", group, "--keep-daily", "2", "--keep-weekly", "3", "--prune"); err != nil {
		rep.Error = strings.TrimSpace(rep.Error + "\n" + err.Error())
		log.Printf("backup: %v", err)
	}
	log.Printf("backup: snapshot %s of %s: %d files, %d bytes added", rep.Snapshot, strings.Join(apps, ", "), rep.Files, rep.BytesAdded)
	if rep.FilesSnapshot != "" {
		log.Printf("backup: snapshot %s of the files of %s", rep.FilesSnapshot, strings.Join(rep.FilesAreas, ", "))
	}
	return rep
}

// backupSummary reads `restic backup --json`'s summary line out of its output.
func backupSummary(out []byte) BackupReport {
	var rep BackupReport
	for _, line := range strings.Split(string(out), "\n") {
		var s struct {
			Type      string `json:"message_type"`
			Snapshot  string `json:"snapshot_id"`
			Files     int    `json:"total_files_processed"`
			DataAdded int64  `json:"data_added"`
		}
		if json.Unmarshal([]byte(line), &s) == nil && s.Type == "summary" {
			rep = BackupReport{Snapshot: s.Snapshot, Files: s.Files, BytesAdded: s.DataAdded}
		}
	}
	return rep
}

// Backup is one run in line for a guest with no host, the accommodation CheckRecorder makes: the
// agent-less rigs drive the product's own backup through it against a real store. Nothing in the
// product invokes it; the host's facts and the group are the host's, and a rig has neither.
func Backup(ctx context.Context, x Executor, url string) BackupReport {
	return runBackup(ctx, x, backupRequest{Repository: url})
}

// The restore's guest half: one app's copy from one night of the backup, materialised as a ring
// member -- a read-only subvolume with a sidecar, beside the members the ring took itself. Putting
// it back is then the ordinary restore of a member (the host's app-restore: the images first, the
// undo point, stop, swap, the member's manifest, converge), so the backup joins the one restore
// path rather than adding a second.
//
// It reads what the backup wrote (runBackup): the app's data from data/<app>/ and the member's own
// sidecar from briard/members/<app>.json, which names the manifest the data was written under. The
// sidecar is the member's, verbatim, except for its trigger (TriggerFromBackup says where these
// bytes come from) and Pending (nothing is waiting to evaluate it). The snapshot may be any
// night's, of any group in the repository ("latest" for the newest), so an earlier install's
// nights restore the same way as this one's.
//
// An act, in line: it writes the ring, and the channel serves acts one at a time beside its reads,
// so a restore that takes minutes holds up other acts but none of the host's reads. Sidecar before
// data, and the member goes if either cannot be finished: a half-restored member would be offered
// as a restore point, which is worse than none. The subvolume is created empty, restic restores
// into it, and only then is it made read-only and labelled.
type backupRestoreRequest struct {
	Repository string `json:"repository"`
	Snapshot   string `json:"snapshot"`
	App        string `json:"app"`
}

// backupSnapshotID is what a restic snapshot may be named by: a (prefix of a) hex id, or latest.
var backupSnapshotID = regexp.MustCompile(`^([0-9a-f]{8,64}|latest)$`)

func restoreBackupMember(ctx context.Context, x Executor, req backupRestoreRequest, now time.Time) (string, error) {
	if !strings.HasPrefix(req.Repository, "http://") && !strings.HasPrefix(req.Repository, "https://") {
		return "", fmt.Errorf("the repository is not a REST URL: %q", req.Repository)
	}
	if !backupSnapshotID.MatchString(req.Snapshot) {
		return "", fmt.Errorf("%q is not a snapshot id", req.Snapshot)
	}
	if err := safeUnitName(req.App); err != nil {
		return "", err
	}
	run := func(name string, args ...string) ([]byte, error) {
		out, err := x.Run(ctx, name, args...)
		if err != nil {
			return out, fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, strings.TrimSpace(string(out)))
		}
		return out, nil
	}
	key, err := backupKey(ctx, x)
	if err != nil {
		return "", fmt.Errorf("no repository key: %w", err)
	}
	defer x.Run(ctx, "rm", "-f", backupPasswordFile, backupRepositoryFile)
	for path, data := range map[string]string{backupPasswordFile: key, backupRepositoryFile: "rest:" + req.Repository} {
		if _, err := run("install", "-D", "-m", "0600", "/dev/null", path); err != nil {
			return "", err
		}
		if err := x.WriteFile(path, []byte(data)); err != nil {
			return "", fmt.Errorf("write %s: %w", path, err)
		}
	}
	restic := func(args ...string) ([]byte, error) {
		return run("restic", append([]string{"--repository-file", backupRepositoryFile, "--password-file", backupPasswordFile, "--no-cache"}, args...)...)
	}

	// "latest" is the newest data snapshot: the files' own is newer every night, and holds no app.
	var apps []string
	if req.Snapshot == "latest" {
		apps = []string{"--tag", backupDataTag}
	}
	raw, err := restic(append([]string{"dump", req.Snapshot, backupFacts + "/members/" + req.App + ".json"}, apps...)...)
	if err != nil {
		return "", fmt.Errorf("that night has no %s: %w", req.App, err)
	}
	var meta quadlet.SnapshotMeta
	if err := json.Unmarshal(raw, &meta); err != nil || meta.App != req.App || meta.Manifest == "" {
		return "", fmt.Errorf("the backup's sidecar for %s does not describe it (%v)", req.App, err)
	}
	meta.Trigger, meta.Pending = quadlet.TriggerFromBackup, false
	sidecar, err := json.Marshal(meta)
	if err != nil {
		return "", err
	}
	member := quadlet.SnapshotMember(req.App, quadlet.TriggerFromBackup, now)
	if _, err := x.Run(ctx, "btrfs", "subvolume", "show", member); err == nil {
		return "", fmt.Errorf("%s already exists -- refusing to replace a ring member", member)
	}
	group, err := areaGroup(ctx, x, quadlet.DataRoot(req.App))
	if err != nil {
		return "", err
	}
	if _, err := run("btrfs", "subvolume", "create", "-i", group, member); err != nil {
		return "", err
	}
	undo := func(err error) (string, error) {
		if _, derr := run("btrfs", "subvolume", "delete", member); derr != nil {
			return "", fmt.Errorf("%w; AND the half-made member could not be removed: %v", err, derr)
		}
		return "", fmt.Errorf("%w (nothing was left in the ring)", err)
	}
	if _, err := restic(append([]string{"restore", req.Snapshot + ":" + backupData + "/" + req.App, "--target", member}, apps...)...); err != nil {
		return undo(err)
	}
	if _, err := run("btrfs", "property", "set", "-ts", member, "ro", "true"); err != nil {
		return undo(err)
	}
	if err := x.WriteFile(quadlet.SnapshotSidecar(member), sidecar); err != nil {
		return undo(fmt.Errorf("write the sidecar: %w", err))
	}
	if _, err := run("sync", "-f", dataMountRoot); err != nil {
		return undo(err)
	}
	log.Printf("backup: %s of %s from snapshot %s is in the ring as %s", meta.TakenAt.Format(time.RFC3339), req.App, req.Snapshot, member)
	return member, nil
}

// RestoreBackupMember is one materialisation in line for a guest with no host, as Backup is:
// the agent-less rigs prove it against a real ring and a real store.
func RestoreBackupMember(ctx context.Context, x Executor, url, snapshot, app string) (string, error) {
	return restoreBackupMember(ctx, x, backupRestoreRequest{Repository: url, Snapshot: snapshot, App: app}, time.Now())
}

// The list, for the Backup page's restore: every backup the repository holds, newest first, each
// with the apps it carries -- their version and when their data was taken, read from the members'
// sidecars the backup put beside the data (briard/members/<app>.json), one `restic dump` of that
// directory per backup, as a tar. Any group's: an earlier machine's backups in an adopted folder
// restore the same way, and Own says which are this household's. A read with no lock, so it
// neither waits for a running backup nor holds one up, and with a password file of its own: its
// cleanup must never remove the one a running backup or restore is still to read.
type backupListRequest struct {
	Repository string `json:"repository"`
	Group      string `json:"group"`
}

// backupListPasswordFile holds the key for the list's commands, 0600 on tmpfs, and
// backupListRepositoryFile where they find the repository.
const (
	backupListPasswordFile   = "/run/briard/backup.list.password"
	backupListRepositoryFile = "/run/briard/backup.list.repository"
)

func listBackups(ctx context.Context, x Executor, req backupListRequest) ([]dashboard.BackupListing, error) {
	if !strings.HasPrefix(req.Repository, "http://") && !strings.HasPrefix(req.Repository, "https://") {
		return nil, fmt.Errorf("the repository is not a REST URL: %q", req.Repository)
	}
	run := func(name string, args ...string) ([]byte, error) {
		out, err := x.Run(ctx, name, args...)
		if err != nil {
			return out, fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, strings.TrimSpace(string(out)))
		}
		return out, nil
	}
	key, err := backupKey(ctx, x)
	if err != nil {
		return nil, fmt.Errorf("no repository key: %w", err)
	}
	defer x.Run(ctx, "rm", "-f", backupListPasswordFile, backupListRepositoryFile)
	for path, data := range map[string]string{backupListPasswordFile: key, backupListRepositoryFile: "rest:" + req.Repository} {
		if _, err := run("install", "-D", "-m", "0600", "/dev/null", path); err != nil {
			return nil, err
		}
		if err := x.WriteFile(path, []byte(data)); err != nil {
			return nil, fmt.Errorf("write %s: %w", path, err)
		}
	}
	restic := func(args ...string) ([]byte, error) {
		return run("restic", append([]string{"--repository-file", backupListRepositoryFile, "--password-file", backupListPasswordFile, "--no-cache", "--no-lock"}, args...)...)
	}
	raw, err := restic("snapshots", "--json")
	if err != nil {
		return nil, err
	}
	type snapshot struct {
		ID       string    `json:"id"`
		Time     time.Time `json:"time"`
		Hostname string    `json:"hostname"` // the group: the household that made it
		Tags     []string  `json:"tags"`
		// Summary is restic's own account of the run that made it; absent before restic 0.17.
		Summary struct {
			DataAdded  int64 `json:"data_added"`
			TotalBytes int64 `json:"total_bytes_processed"`
		} `json:"summary"`
	}
	var snaps []snapshot
	if err := json.Unmarshal(raw, &snaps); err != nil {
		return nil, fmt.Errorf("restic's snapshot list does not parse: %w", err)
	}
	slices.SortFunc(snaps, func(a, b snapshot) int { return b.Time.Compare(a.Time) })
	list := make([]dashboard.BackupListing, 0, len(snaps))
	for _, s := range snaps {
		// Only the data's snapshots are backups the page restores an app from; the files' are not.
		if !slices.Contains(s.Tags, backupDataTag) {
			continue
		}
		b := dashboard.BackupListing{ID: s.ID, At: s.Time, Own: s.Hostname == req.Group, Added: s.Summary.DataAdded, Size: s.Summary.TotalBytes}
		// A backup whose members cannot be read is still listed, with no apps: the page says so
		// rather than hiding a backup the household may be looking for.
		if out, err := restic("dump", "--archive", "tar", s.ID, backupFacts+"/members"); err != nil {
			log.Printf("backup list: %s: %v", s.ID, err)
		} else {
			b.Apps = backupApps(out)
		}
		list = append(list, b)
	}
	return list, nil
}

// backupApps reads one backup's members directory, as restic dumps it: a tar of sidecars, one per
// app. A sidecar that does not describe its app is skipped -- the restore would refuse it too.
func backupApps(archive []byte) []dashboard.BackupApp {
	var apps []dashboard.BackupApp
	tr := tar.NewReader(bytes.NewReader(archive))
	for {
		h, err := tr.Next()
		if err != nil {
			break // io.EOF, or an archive cut short: what was read stands
		}
		if h.Typeflag != tar.TypeReg || !strings.HasSuffix(h.Name, ".json") {
			continue
		}
		raw, err := io.ReadAll(io.LimitReader(tr, 1<<20))
		if err != nil {
			break
		}
		var meta quadlet.SnapshotMeta
		if json.Unmarshal(raw, &meta) != nil || meta.App+".json" != path.Base(h.Name) || meta.Manifest == "" {
			continue
		}
		app := dashboard.BackupApp{Name: meta.App, TakenAt: meta.TakenAt}
		if m, _, err := manifest.Parse([]byte(meta.Manifest)); err == nil {
			app.Version = m.Shown()
		}
		apps = append(apps, app)
	}
	slices.SortFunc(apps, func(a, b dashboard.BackupApp) int { return strings.Compare(a.Name, b.Name) })
	return apps
}

// The adoption: a repository in the folder that the volume's key does not open (an earlier
// install's, or one made with another key) is opened once with the key the household typed, to add
// this household's key to its key set. restic repositories hold a set of keys, so nothing is
// replaced: the volume's key never changes (the page keeps showing the one key, the save-your-key
// story stays true, and a folder it opened before still opens), the earlier key still works, and
// the typed key is used for this one command and then gone. From the next night the repository is
// this household's to write, under its own group (backupRequest.Group), so the earlier nights stay
// exactly as they are.
type backupAdoptRequest struct {
	Repository string `json:"repository"`
	Password   string `json:"password"`
}

// backupAdoptFile holds the typed key for the one command, 0600 on tmpfs, as the password file is.
const backupAdoptFile = "/run/briard/backup.adopt"

func adoptBackup(ctx context.Context, x Executor, req backupAdoptRequest) error {
	if !strings.HasPrefix(req.Repository, "http://") && !strings.HasPrefix(req.Repository, "https://") {
		return fmt.Errorf("the repository is not a REST URL: %q", req.Repository)
	}
	if strings.TrimSpace(req.Password) == "" {
		return errors.New("no key was given")
	}
	run := func(name string, args ...string) ([]byte, error) {
		out, err := x.Run(ctx, name, args...)
		if err != nil {
			return out, fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, strings.TrimSpace(string(out)))
		}
		return out, nil
	}
	key, err := backupKey(ctx, x)
	if err != nil {
		return fmt.Errorf("no repository key: %w", err)
	}
	secret := func(path, data string) error {
		if _, err := run("install", "-D", "-m", "0600", "/dev/null", path); err != nil {
			return err
		}
		if err := x.WriteFile(path, []byte(data)); err != nil {
			return fmt.Errorf("write %s: %w", path, err)
		}
		return nil
	}
	defer x.Run(ctx, "rm", "-f", backupPasswordFile, backupAdoptFile, backupRepositoryFile)
	if err := secret(backupRepositoryFile, "rest:"+req.Repository); err != nil {
		return err
	}
	if err := secret(backupPasswordFile, key); err != nil {
		return err
	}
	if err := secret(backupAdoptFile, strings.TrimSpace(req.Password)); err != nil {
		return err
	}
	repo := []string{"--repository-file", backupRepositoryFile, "--no-cache"}
	// Already ours: adopted before, or the household typed its own key. Nothing to add.
	if _, err := run("restic", append(slices.Clone(repo), "--password-file", backupPasswordFile, "cat", "config")...); err == nil {
		return nil
	}
	if _, err := run("restic", append(slices.Clone(repo), "--password-file", backupAdoptFile, "key", "add", "--new-password-file", backupPasswordFile)...); err != nil {
		if strings.Contains(err.Error(), ResticWrongKey) {
			return errors.New("that key does not open the backup in this folder")
		}
		return err
	}
	// Verified with the volume's key alone, so "adopted" means what the next night needs.
	if _, err := run("restic", append(slices.Clone(repo), "--password-file", backupPasswordFile, "cat", "config")...); err != nil {
		return fmt.Errorf("the key was added but does not open the repository: %w", err)
	}
	log.Printf("backup: adopted the repository under the household's key")
	return nil
}

// AdoptBackup is one adoption in line for a guest with no host, as Backup is.
func AdoptBackup(ctx context.Context, x Executor, url, password string) error {
	return adoptBackup(ctx, x, backupAdoptRequest{Repository: url, Password: password})
}
