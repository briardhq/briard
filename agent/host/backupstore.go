package host

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"briard.io/agent/guestagent"
	"briard.io/agent/platform"
	"briard.io/shared/atomicfile"
)

// The backup repository's store: restic's REST backend protocol, served to the guest over the
// private link and written into the household's backup folder on this machine. It is the one
// listener that serves the guest -- every other channel is the host driving the guest -- because
// restic runs where the volume is mounted and the folder is here; a file server over HTTP is the
// same on every host OS, where a shared filesystem into the VM is not. It listens only on the
// host's own system-subnet address and answers only who has the store's password; what crosses it
// is restic's ciphertext, which the repository key, not this door, protects.
//
// The folder is the person's: every file and directory written is given the folder's own owner,
// so they can copy, move, delete or restore it without us. The owner is the fact, so nothing
// records a uid, and a folder moved or re-owned is followed on the next write. The folder itself
// is never created here: a missing one may be an unmounted disk, and creating it would write the
// backup onto whatever is underneath.
//
// Writes are durable and never overwrite: temp + fsync + rename, the directory flushed after, so
// restic is told "saved" only of a file that survives a power cut. Every name is a content hash,
// so a second write of one that exists is refused rather than replacing it, as restic's own REST
// server does.

// backupStorePort is the store's port on the host's system-subnet address.
const backupStorePort = guestagent.BackupStorePort

// backupStoreUser is the name that goes with the store's password, which HTTP wants beside it.
const backupStoreUser = "briard"

// backupStoreKey is the store's password, minted here and handed to the guest in the store's URL. A
// password and not the caller's address, which says nothing where the guest's connections reach this
// host from the host itself. Recorded, because a run outlives a restart of the agent and goes on with
// the URL it was started with.
func (cfg Config) backupStoreKey() (string, error) {
	return cfg.nodeKey("backup-store-key", "the backup store's password")
}

// backupStoreURL is the store as the guest is told it, password included. One that cannot be read is
// left out: the store then answers the run with what is wrong with it.
func (cfg Config) backupStoreURL() string {
	key, _ := cfg.backupStoreKey()
	u := url.URL{Scheme: "http", User: url.UserPassword(backupStoreUser, key), Host: net.JoinHostPort(cfg.hostNodeIP(), backupStorePort), Path: "/"}
	return u.String()
}

// backupStore serves one repository directory to whoever has its password.
type backupStore struct {
	// folder is the household's backup folder as it stands now -- `config set` turns it off ("")
	// and on again with no restart -- read once per request into dir, the repository that request
	// works in.
	folder func() string
	// candidate is the folder served read-only under /candidate/, "" while none is (serveCandidate).
	candidate func() string
	dir       string
	key       func() (string, error)       // the store's password; "" lets nobody in
	own       func(dir, path string) error // gives path dir's owner (platform.ChownLike)
}

// backupReadme is the README.txt the store puts in a repository it creates: whoever finds the
// folder in three years -- the household, a relative, a technician -- learns what it is and how to
// get the files out with no Briard anywhere.
const backupReadme = `This folder holds the encrypted nightly backups of a Briard home server.

Every night Briard copies the apps' data into it, and then your own files in
the apps (photos, media, documents) as a backup of their own. It is a standard
restic repository (https://restic.net), and only the recovery key opens it: the
key shown in the Backup section of the Briard dashboard. Whoever holds this
folder and that key holds everything in it; without the key it cannot be read.

To get the files back on any computer, without Briard:

  1. Install restic.
  2. Run, with the path of this folder and a folder to put the files in, one or
     both of:

       restic -r "/path/to/Briard Backup" restore latest --tag data --target ~/briard-restore
       restic -r "/path/to/Briard Backup" restore latest --tag files --target ~/briard-restore

     the first for the apps' data (under run/briard/backup/data), the second
     for your files (under run/briard/backup/files), and type the
     recovery key when it asks for the password.

Deleting this folder deletes the backups. Briard never deletes it.
`

// backupObjectTypes are the repository's directories, one per kind of object restic stores.
var backupObjectTypes = []string{"data", "keys", "locks", "snapshots", "index"}

// backupObjectName is every object name restic writes: a SHA-256, hex. Anything else is refused
// before it can become a path.
var backupObjectName = regexp.MustCompile(`^[0-9a-f]{64}$`)

const resticV2 = "application/vnd.x.restic.rest.v2"

func (s *backupStore) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	key, err := s.key()
	if err != nil {
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
		return
	}
	if _, given, _ := r.BasicAuth(); key == "" || subtle.ConstantTimeCompare([]byte(given), []byte(key)) != 1 {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if p, ok := strings.CutPrefix(r.URL.Path, "/"+backupCandidateRoot+"/"); ok {
		s.serveCandidate(w, r, p)
		return
	}
	if s.folder != nil {
		c := *s
		c.dir = s.folder()
		s = &c
	}
	if s.dir == "" {
		http.Error(w, "the backup is turned off", http.StatusServiceUnavailable)
		return
	}
	if _, err := os.Stat(s.dir); err != nil {
		// The folder is gone: unmounted, deleted, or a home not mounted while its user is logged
		// out. Say so to restic as a server error; the run fails, and the run's report says why.
		http.Error(w, "the backup folder is not there: "+err.Error(), http.StatusServiceUnavailable)
		return
	}
	s.route(w, r, strings.Trim(r.URL.Path, "/"))
}

// The candidate root: a folder the household asked to move the backup into, served under
// /candidate/ while the host reads it with the household's key (backup-folder) -- restic's
// snapshot list decrypts, so it proves whose backups are there before anything switches. Read-only
// and restic's own paths only: nothing is written into a folder the household has not confirmed,
// and checkBackupFolder has passed it (empty, or a restic repository) before it is set. Nothing is
// served while none is set.
const backupCandidateRoot = "candidate"

func (s *backupStore) serveCandidate(w http.ResponseWriter, r *http.Request, p string) {
	dir := ""
	if s.candidate != nil {
		dir = s.candidate()
	}
	if dir == "" {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "the folder is only being read", http.StatusMethodNotAllowed)
		return
	}
	c := *s
	c.dir = dir
	c.route(w, r, strings.Trim(p, "/"))
}

// route answers one of restic's paths in s.dir.
func (s *backupStore) route(w http.ResponseWriter, r *http.Request, p string) {
	switch {
	case p == "":
		if r.Method == http.MethodPost && r.URL.Query().Get("create") == "true" {
			s.create(w)
			return
		}
	case p == "config":
		s.object(w, r, filepath.Join(s.dir, "config"))
		return
	default:
		typ, name, _ := strings.Cut(p, "/")
		if !isObjectType(typ) {
			break
		}
		if name == "" {
			if r.Method == http.MethodGet {
				s.list(w, r, typ)
				return
			}
			break
		}
		if !backupObjectName.MatchString(name) {
			http.Error(w, "bad object name", http.StatusBadRequest)
			return
		}
		s.object(w, r, s.path(typ, name))
		return
	}
	http.Error(w, "not found", http.StatusNotFound)
}

func isObjectType(t string) bool {
	for _, o := range backupObjectTypes {
		if t == o {
			return true
		}
	}
	return false
}

// path is where an object lives: data/ is fanned out by the name's first two hex digits, as in
// every restic repository, so a folder opened with plain restic is the same repository.
func (s *backupStore) path(typ, name string) string {
	if typ == "data" {
		return filepath.Join(s.dir, typ, name[:2], name)
	}
	return filepath.Join(s.dir, typ, name)
}

// create lays out an empty repository's directories. Idempotent: restic writes the config after.
func (s *backupStore) create(w http.ResponseWriter) {
	dirs := []string{}
	for _, t := range backupObjectTypes {
		dirs = append(dirs, filepath.Join(s.dir, t))
	}
	for i := 0; i < 256; i++ {
		dirs = append(dirs, filepath.Join(s.dir, "data", fmt.Sprintf("%02x", i)))
	}
	for _, d := range dirs {
		if err := s.mkdir(d); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
	}
	readme := filepath.Join(s.dir, "README.txt")
	if _, err := os.Lstat(readme); err == nil {
		return // the household's copy, perhaps annotated: never replaced
	}
	if err := s.save(readme, strings.NewReader(backupReadme)); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

// mkdir makes one directory inside the folder, the folder's owner's.
func (s *backupStore) mkdir(d string) error {
	if err := os.Mkdir(d, 0o700); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return nil
		}
		return err
	}
	return s.own(s.dir, d)
}

// object answers HEAD/GET/POST/DELETE on one file.
func (s *backupStore) object(w http.ResponseWriter, r *http.Request, path string) {
	switch r.Method {
	case http.MethodHead, http.MethodGet:
		f, err := os.Open(path)
		if err != nil {
			storeError(w, err)
			return
		}
		defer f.Close()
		fi, err := f.Stat()
		if err != nil {
			storeError(w, err)
			return
		}
		// Ranges and HEAD's length come with it: restic reads parts of a pack by Range.
		http.ServeContent(w, r, "", fi.ModTime(), f)
	case http.MethodPost:
		if _, err := os.Lstat(path); err == nil {
			http.Error(w, "exists", http.StatusForbidden)
			return
		}
		if err := s.save(path, r.Body); err != nil {
			storeError(w, err)
		}
	case http.MethodDelete:
		if err := os.Remove(path); err != nil {
			storeError(w, err)
		}
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// save writes one object durably: temp beside it, fsync, the folder's owner, rename, the
// directory flushed. A failure at any step leaves no object, only a temp that is removed.
func (s *backupStore) save(path string, body io.Reader) error {
	dir := filepath.Dir(path)
	if err := s.mkdir(dir); err != nil { // a data/xx a hand-made repository lacks
		return err
	}
	tmp, err := os.CreateTemp(dir, ".tmp-")
	if err != nil {
		return err
	}
	ok := false
	defer func() {
		if !ok {
			tmp.Close()
			os.Remove(tmp.Name())
		}
	}()
	if _, err := io.Copy(tmp, body); err != nil {
		return err
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := s.own(s.dir, tmp.Name()); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return err
	}
	ok = true
	return atomicfile.SyncDir(dir)
}

// list answers a directory listing, in the protocol version the client asked for.
func (s *backupStore) list(w http.ResponseWriter, r *http.Request, typ string) {
	type entry struct {
		Name string `json:"name"`
		Size int64  `json:"size"`
	}
	dirs := []string{filepath.Join(s.dir, typ)}
	if typ == "data" {
		subs, err := os.ReadDir(dirs[0])
		if err != nil {
			storeError(w, err)
			return
		}
		dirs = dirs[:0]
		for _, d := range subs {
			if d.IsDir() {
				dirs = append(dirs, filepath.Join(s.dir, typ, d.Name()))
			}
		}
	}
	entries := []entry{}
	for _, d := range dirs {
		files, err := os.ReadDir(d)
		if err != nil {
			storeError(w, err)
			return
		}
		for _, f := range files {
			if !backupObjectName.MatchString(f.Name()) { // temps, and anything not restic's
				continue
			}
			fi, err := f.Info()
			if err != nil {
				continue // removed between the listing and the stat
			}
			entries = append(entries, entry{Name: f.Name(), Size: fi.Size()})
		}
	}
	var body any = entries
	if r.Header.Get("Accept") == resticV2 {
		w.Header().Set("Content-Type", resticV2)
	} else {
		names := make([]string, len(entries))
		for i, e := range entries {
			names[i] = e.Name
		}
		body = names
		w.Header().Set("Content-Type", "application/vnd.x.restic.rest.v1")
	}
	_ = json.NewEncoder(w).Encode(body)
}

// storeError maps a filesystem error to the status restic reads: absent is 404, anything else 500.
func storeError(w http.ResponseWriter, err error) {
	if errors.Is(err, fs.ErrNotExist) {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	http.Error(w, err.Error(), http.StatusInternalServerError)
}

// ServeBackupStore serves the repository in folder() -- read per request, "" while the backup is
// off -- to the guest until ctx ends; skipped, not an error, with no private link to serve it on.
// Every failure is logged and non-fatal, as the admin socket's is: a node that cannot take
// tonight's backup still serves the household, and the run's report says the store is unreachable.
// The bind waits for the address: the network converger puts hostIP on the private link, which may
// not exist yet when the agent starts, so it retries until it holds; once held it outlives the
// address going and coming back with a guest relaunch, since a bound socket keeps its address.
// Exported for one other caller, the agent-less rig's store (nixosTest/backup-store), which serves
// the same code with no agent around it.
func ServeBackupStore(ctx context.Context, folder func() string, hostIP, password string, logf func(string, ...any)) {
	serveBackupStore(ctx, folder, nil, hostIP, func() (string, error) { return password, nil }, logf)
}

// serveBackupStore is ServeBackupStore with the candidate root the agent's folder check reads.
func serveBackupStore(ctx context.Context, folder, candidate func() string, hostIP string, key func() (string, error), logf func(string, ...any)) {
	if hostIP == "" {
		return
	}
	// Minted before the first run asks for it.
	if _, err := key(); err != nil {
		logf("backup store: %v", err)
	}
	var ln net.Listener
	for said := false; ; said = true {
		var err error
		if ln, err = net.Listen("tcp", net.JoinHostPort(hostIP, backupStorePort)); err == nil {
			break
		}
		if !said {
			logf("backup store: listen: %v (retrying until the private link is up)", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(5 * time.Second):
		}
	}
	store := &backupStore{folder: folder, candidate: candidate, key: key, own: platform.ChownLike}
	srv := &http.Server{Handler: store, ReadHeaderTimeout: 30 * time.Second}
	go func() {
		<-ctx.Done()
		_ = srv.Close()
	}()
	logf("backup store: serving %q on %s", folder(), ln.Addr())
	if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		logf("backup store: %v", err)
	}
}
