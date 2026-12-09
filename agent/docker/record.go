package docker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"slices"
	"sort"
	"strings"
	"time"

	"briard.io/agent/appdir"
)

// The record is what the engine ran, kept with the data so that an undo or a restore puts it
// back with them: each tag's image, each container and whether it ran, and the Compose
// projects that were up. The engine's store is unversioned (its images and layers are too
// large to keep in every member), so after an undo or a restore the store is newer than the
// data under it: a tag may name a later image, and the containers made since the sample are
// still there, on their later images, over the volumes put back. The reconcile then makes the
// store match the record.
//
// Its copy, beside the store, is written with it every time, so the two differ only when an
// undo or a restore put another data tier under the store; the store has none after a
// restore onto a new machine. Written whenever the engine is sampled (Capture, at a clock
// sample and at a clean stop), never while they differ: the record is then the state the
// reconcile has yet to reach. The record first and its copy second, so a cut between the two
// leaves a reconcile to the state the store already has, which changes nothing.
const (
	RecordPath      = DataRoot + "/record.json"
	UnversionedRoot = "/var/lib/briard/unversioned/" + Name
	CopyPath        = UnversionedRoot + "/record.json"
)

// The engine's container, its unit, and the projects directory both containers mount, where
// Arcane keeps every project and its global variables. Named here because this package cannot
// import the renderer that derives the names (checked there).
const (
	EngineName    = "briard-" + Name + "-" + EngineContainer
	EngineUnit    = EngineName + ".service"
	ProjectsMount = ArcaneData + "/projects"
	globalEnv     = ProjectsMount + "/.env.global"
)

// The engine's config file, written before every start (Starting), and the reconcile's report,
// where the guest agent finds it (State). Both in Dir, so /run ends them with the boot.
const (
	configPath  = Dir + "/daemon.json"
	ConfigMount = SocketMount + "/daemon.json"
	reportPath  = Dir + "/reconcile.json"
)

// ReconcileBudget bounds one reconcile: pulls are the long part. What has not come back when it
// runs out is down, and the household is told.
const ReconcileBudget = 30 * time.Minute

// Record is what the engine ran.
type Record struct {
	Images     []Image     `json:"images"`
	Containers []Container `json:"containers"`
	Projects   []Project   `json:"projects"`
}

// Image is one tag: the image it named, and the repository digest that fetches that image again,
// "" for one built or loaded here.
type Image struct {
	Tag    string `json:"tag"`
	ID     string `json:"id"`
	Digest string `json:"digest,omitempty"`
}

// Container is one container, the Compose project it belongs to, and whether it ran.
type Container struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Running bool   `json:"running"`
	Project string `json:"project,omitempty"`
}

// Project is a Compose project with a container running: its directory and files as Compose
// labelled them, which Arcane writes under ProjectsMount, the same path in the engine.
type Project struct {
	Name  string   `json:"name"`
	Dir   string   `json:"dir"`
	Files []string `json:"files"`
}

// The labels Compose sets on every container it makes.
const (
	labelProject = "com.docker.compose.project"
	labelDir     = "com.docker.compose.project.working_dir"
	labelFiles   = "com.docker.compose.project.config_files"
)

// dockerCmd runs the engine's own CLI inside its container.
func dockerCmd(ctx context.Context, x Executor, args ...string) ([]byte, error) {
	out, err := x.Run(ctx, "podman", append([]string{"exec", EngineName, "docker"}, args...)...)
	if err != nil {
		return out, fmt.Errorf("docker %s: %w: %s", args[0], err, strings.TrimSpace(string(out)))
	}
	return out, nil
}

// jsonLines decodes the lines of a --format '{{json ...}}' listing, skipping any other line.
func jsonLines[T any](out []byte) ([]T, error) {
	var all []T
	for _, line := range strings.Split(string(out), "\n") {
		if line = strings.TrimSpace(line); !strings.HasPrefix(line, "{") {
			continue
		}
		var v T
		if err := json.Unmarshal([]byte(line), &v); err != nil {
			return nil, fmt.Errorf("read %q: %w", line, err)
		}
		all = append(all, v)
	}
	return all, nil
}

type imageInfo struct {
	ID      string   `json:"id"`
	Tags    []string `json:"tags"`
	Digests []string `json:"digests"`
}

type containerInfo struct {
	ID      string            `json:"id"`
	Name    string            `json:"name"`
	Running bool              `json:"running"`
	Labels  map[string]string `json:"labels"`
}

// ids lists the store's images or containers, by full id.
func ids(ctx context.Context, x Executor, kind string) ([]string, error) {
	args := []string{kind, "ls", "-q", "--no-trunc"}
	if kind == "container" {
		args = append(args, "-a")
	}
	out, err := dockerCmd(ctx, x, args...)
	if err != nil {
		return nil, err
	}
	var all []string
	for _, f := range strings.Fields(string(out)) {
		if !slices.Contains(all, f) {
			all = append(all, f)
		}
	}
	return all, nil
}

func images(ctx context.Context, x Executor) ([]imageInfo, error) {
	all, err := ids(ctx, x, "image")
	if err != nil || len(all) == 0 {
		return nil, err
	}
	out, err := dockerCmd(ctx, x, append([]string{"image", "inspect", "--format",
		`{"id":{{json .Id}},"tags":{{json .RepoTags}},"digests":{{json .RepoDigests}}}`}, all...)...)
	if err != nil {
		return nil, err
	}
	return jsonLines[imageInfo](out)
}

func containers(ctx context.Context, x Executor) ([]containerInfo, error) {
	all, err := ids(ctx, x, "container")
	if err != nil || len(all) == 0 {
		return nil, err
	}
	out, err := dockerCmd(ctx, x, append([]string{"container", "inspect", "--format",
		`{"id":{{json .Id}},"name":{{json .Name}},"running":{{json .State.Running}},"labels":{{json .Config.Labels}}}`}, all...)...)
	if err != nil {
		return nil, err
	}
	return jsonLines[containerInfo](out)
}

// repository is a tag's or a digest's repository: what comes before the tag's last colon after
// its last slash, or before a digest's @.
func repository(ref string) string {
	if at := strings.Index(ref, "@"); at >= 0 {
		return ref[:at]
	}
	if c := strings.LastIndex(ref, ":"); c > strings.LastIndex(ref, "/") {
		return ref[:c]
	}
	return ref
}

// Capture reads what the engine runs now.
func Capture(ctx context.Context, x Executor) (Record, error) {
	r := Record{Images: []Image{}, Containers: []Container{}, Projects: []Project{}}
	imgs, err := images(ctx, x)
	if err != nil {
		return r, err
	}
	for _, im := range imgs {
		for _, tag := range im.Tags {
			i := Image{Tag: tag, ID: im.ID}
			for _, d := range im.Digests {
				if repository(d) == repository(tag) {
					i.Digest = d
				}
			}
			r.Images = append(r.Images, i)
		}
	}
	cs, err := containers(ctx, x)
	if err != nil {
		return r, err
	}
	projects := map[string]Project{}
	for _, c := range cs {
		p := c.Labels[labelProject]
		r.Containers = append(r.Containers, Container{ID: c.ID, Name: strings.TrimPrefix(c.Name, "/"), Running: c.Running, Project: p})
		if p == "" || !c.Running || c.Labels[labelDir] == "" || c.Labels[labelFiles] == "" {
			continue
		}
		projects[p] = Project{Name: p, Dir: c.Labels[labelDir], Files: strings.Split(c.Labels[labelFiles], ",")}
	}
	for _, p := range projects {
		r.Projects = append(r.Projects, p)
	}
	sort.Slice(r.Images, func(i, j int) bool { return r.Images[i].Tag < r.Images[j].Tag })
	sort.Slice(r.Containers, func(i, j int) bool { return r.Containers[i].ID < r.Containers[j].ID })
	sort.Slice(r.Projects, func(i, j int) bool { return r.Projects[i].Name < r.Projects[j].Name })
	return r, nil
}

// Due says the record and its copy differ: an undo or a restore put the record back and the
// reconcile has not reached it yet. No record is nothing to reach.
func Due(x Executor) (bool, error) {
	rec, err := x.ReadFile(RecordPath)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	} else if err != nil {
		return false, fmt.Errorf("docker: read the record: %w", err)
	}
	cp, err := x.ReadFile(CopyPath)
	if errors.Is(err, fs.ErrNotExist) {
		return true, nil
	} else if err != nil {
		return false, fmt.Errorf("docker: read the record's copy: %w", err)
	}
	return !bytes.Equal(rec, cp), nil
}

// WriteRecord samples the engine into the record and its copy, unless a reconcile is due, and
// says which.
func WriteRecord(ctx context.Context, x Executor) (string, error) {
	if due, err := Due(x); err != nil {
		return "", err
	} else if due {
		return "the record is kept: a reconcile to it has not ended", nil
	}
	r, err := Capture(ctx, x)
	if err != nil {
		return "", fmt.Errorf("docker: read the engine: %w", err)
	}
	raw, err := json.Marshal(r)
	if err != nil {
		return "", err
	}
	if err := writeDurable(ctx, x, RecordPath, append(raw, '\n')); err != nil {
		return "", err
	}
	if err := writeDurable(ctx, x, CopyPath, append(raw, '\n')); err != nil {
		return "", err
	}
	return fmt.Sprintf("recorded %d tags, %d containers, %d projects up", len(r.Images), len(r.Containers), len(r.Projects)), nil
}

// writeDurable writes a file whole and has its filesystem commit it: both files are on the
// replicated volume, and a guest stop is a power cut.
func writeDurable(ctx context.Context, x Executor, path string, content []byte) error {
	if err := appdir.Write(ctx, x, path, content, "", "0600"); err != nil {
		return fmt.Errorf("docker: %w", err)
	}
	if out, err := x.Run(ctx, "sync", "-f", path); err != nil {
		return fmt.Errorf("docker: sync %s: %w: %s", path, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// Starting writes the engine's config file before its start: when a reconcile is due, one that
// keeps the engine from starting any container itself, so that none starts on a later image over
// the data put back before the reconcile has removed it; otherwise none of its own. A record
// that cannot be read is an ordinary start: no reconcile could read it either, and a held start
// with none to follow would leave every container down.
func Starting(ctx context.Context, x Executor) (bool, error) {
	due, err := Due(x)
	if err != nil {
		log.Printf("%v; an ordinary start", err)
	}
	conf := []byte("{}\n")
	if due {
		conf = []byte(`{"restart": false}` + "\n")
	}
	if err := appdir.Write(ctx, x, configPath, conf, "", "0644"); err != nil {
		return due, fmt.Errorf("docker: the engine's config: %w", err)
	}
	return due, nil
}

// Report is a finished reconcile's: what it could not bring back, by Compose project or by
// container name.
type Report struct {
	At   time.Time `json:"at"`
	Down []string  `json:"down"`
}

// ReconcileState is what the guest agent answers the host: whether a reconcile is due, whether
// the engine is up to run it, and a finished one's report, once.
type ReconcileState struct {
	Due     bool    `json:"due"`
	Running bool    `json:"running"`
	Report  *Report `json:"report,omitempty"`
}

// State reads the reconcile's state, handing a finished one's report over once.
func State(ctx context.Context, x Executor) (ReconcileState, error) {
	var s ReconcileState
	raw, err := x.ReadFile(reportPath)
	switch {
	case err == nil:
		var r Report
		if err := json.Unmarshal(raw, &r); err != nil {
			return s, fmt.Errorf("docker: read the reconcile's report: %w", err)
		}
		if out, err := x.Run(ctx, "rm", "-f", reportPath); err != nil {
			return s, fmt.Errorf("docker: hand over the reconcile's report: %w: %s", err, strings.TrimSpace(string(out)))
		}
		s.Report = &r
	case !errors.Is(err, fs.ErrNotExist):
		return s, fmt.Errorf("docker: read the reconcile's report: %w", err)
	}
	if s.Due, err = Due(x); err != nil {
		return s, err
	}
	if s.Due {
		_, err := x.Run(ctx, "systemctl", "is-active", "--quiet", EngineUnit)
		s.Running = err == nil
	}
	return s, nil
}

// Reconcile makes the engine's store match the record, once: the images its tags named, the
// containers made since removed, the projects that were up brought up on the files put back,
// and the other containers that ran started. What it cannot bring back stays down and is named
// in its report; it is not tried again. The copy is written when it ends, whatever it brought
// back, so the next start is an ordinary one; an engine stopped before then leaves it due, and
// the next start reconciles again.
//
// Compose is told to pull nothing (`pull_policy: always` would fetch the tag's image of today
// over the one put back), to build what it builds (the store holds the latest build, not the
// sample's), and to read Arcane's global variables before the project's own, as Arcane does
// when it deploys: an env file named on the command line replaces the project's .env, so both
// are named. A project whose files Compose cannot use stays down with the rest.
func Reconcile(ctx context.Context, x Executor, now func() time.Time) (Report, error) {
	rec, err := x.ReadFile(RecordPath)
	if err != nil {
		return Report{}, fmt.Errorf("docker: read the record: %w", err)
	}
	var r Record
	if err := json.Unmarshal(rec, &r); err != nil {
		return Report{}, fmt.Errorf("docker: the record does not parse: %w", err)
	}
	rep := Report{Down: []string{}}
	if err := waitEngine(ctx, x); err != nil {
		// Nothing came back: everything that ran is down, and this was the one reconcile.
		log.Printf("docker reconcile: %v", err)
		for _, p := range r.Projects {
			rep.Down = append(rep.Down, p.Name)
		}
		for _, c := range r.Containers {
			if c.Running && c.Project == "" {
				rep.Down = append(rep.Down, c.Name)
			}
		}
		return finish(ctx, x, rep, rec, now)
	}

	// The images: retagged where the store still has them, fetched by digest where it does not.
	have := map[string]bool{}
	if imgs, err := images(ctx, x); err != nil {
		log.Printf("docker reconcile: %v", err)
	} else {
		for _, im := range imgs {
			have[im.ID] = true
		}
	}
	for _, im := range r.Images {
		src := im.ID
		if !have[im.ID] {
			if im.Digest == "" {
				log.Printf("docker reconcile: %s: the store no longer has %s, and nothing can fetch it again", im.Tag, im.ID)
				continue
			}
			if _, err := dockerCmd(ctx, x, "pull", "--quiet", im.Digest); err != nil {
				log.Printf("docker reconcile: %s: %v", im.Tag, err)
				continue
			}
			src = im.Digest
		}
		if _, err := dockerCmd(ctx, x, "tag", src, im.Tag); err != nil {
			log.Printf("docker reconcile: %s: %v", im.Tag, err)
		}
	}

	// The containers made since the sample, and the ones it ran that were made again.
	recorded := map[string]bool{}
	for _, c := range r.Containers {
		recorded[c.ID] = true
	}
	if present, err := ids(ctx, x, "container"); err != nil {
		log.Printf("docker reconcile: %v", err)
	} else {
		var gone []string
		for _, id := range present {
			if !recorded[id] {
				gone = append(gone, id)
			}
		}
		if len(gone) > 0 {
			if _, err := dockerCmd(ctx, x, append([]string{"rm", "--force"}, gone...)...); err != nil {
				log.Printf("docker reconcile: %v", err)
			} else {
				log.Printf("docker reconcile: removed %d containers made since the sample", len(gone))
			}
		}
	}

	// The projects that were up.
	up := map[string]bool{}
	for _, p := range r.Projects {
		up[p.Name] = true
		args := []string{"compose", "--project-name", p.Name, "--project-directory", p.Dir}
		for _, f := range p.Files {
			args = append(args, "--file", f)
		}
		for _, env := range envFiles(ctx, x, p) {
			args = append(args, "--env-file", env)
		}
		args = append(args, "up", "--detach", "--pull", "never", "--build")
		if _, err := dockerCmd(ctx, x, args...); err != nil {
			log.Printf("docker reconcile: project %s: %v", p.Name, err)
			rep.Down = append(rep.Down, p.Name)
		}
	}

	// The other containers that ran.
	for _, c := range r.Containers {
		if !c.Running || up[c.Project] {
			continue
		}
		if _, err := dockerCmd(ctx, x, "start", c.ID); err != nil {
			log.Printf("docker reconcile: container %s: %v", c.Name, err)
			rep.Down = append(rep.Down, c.Name)
		}
	}

	return finish(ctx, x, rep, rec, now)
}

// finish writes the reconcile's report and then the copy, past the budget: what it says is
// what the household is told. The report first: an engine stopped between the two reconciles
// again, and reports again.
func finish(ctx context.Context, x Executor, rep Report, rec []byte, now func() time.Time) (Report, error) {
	ctx = context.WithoutCancel(ctx)
	rep.At = now()
	raw, err := json.Marshal(rep)
	if err != nil {
		return rep, err
	}
	if err := appdir.Write(ctx, x, reportPath, raw, "", "0644"); err != nil {
		return rep, fmt.Errorf("docker: the reconcile's report: %w", err)
	}
	return rep, writeDurable(ctx, x, CopyPath, rec)
}

// envFiles are the env files a project's deploy by Arcane reads, in its order, as the engine
// sees them: the global variables of every project under ProjectsMount, then the project's own.
func envFiles(ctx context.Context, x Executor, p Project) []string {
	var out []string
	cands := []string{p.Dir + "/.env"}
	if strings.HasPrefix(p.Dir, ProjectsMount+"/") {
		cands = append([]string{globalEnv}, cands...)
	}
	for _, f := range cands {
		if _, err := x.Run(ctx, "podman", "exec", EngineName, "test", "-f", f); err == nil {
			out = append(out, f)
		}
	}
	return out
}

// waitEngine waits for the engine to answer: the reconcile starts as its container does, and
// dockerd takes a moment to serve.
func waitEngine(ctx context.Context, x Executor) error {
	for {
		_, err := dockerCmd(ctx, x, "version", "--format", "{{.Server.Version}}")
		if err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("docker: the engine did not answer: %w", err)
		case <-time.After(time.Second):
		}
	}
}
