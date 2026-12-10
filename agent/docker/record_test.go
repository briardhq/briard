package docker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"briard.io/shared/notify"
)

// engine is fake's guest with an engine in it: the docker commands the record and the reconcile
// run are answered from a model of a store, a registry and a projects directory.
type engine struct {
	fake
	images     map[string]*imageInfo // by id
	containers []containerInfo
	registry   map[string]string // digest -> the image id it fetches
	projFiles  []string          // files in the engine, for `test -f`
	failUp     []string          // projects whose compose up fails
	down       bool              // the engine does not answer
	docker     []string          // the docker commands run, in order
}

func newEngine() *engine {
	return &engine{fake: fake{files: map[string]string{}}, images: map[string]*imageInfo{}, registry: map[string]string{}}
}

func (e *engine) image(id string, tags ...string) {
	im := &imageInfo{ID: id, Tags: tags, Digests: []string{}}
	for _, t := range tags {
		im.Digests = append(im.Digests, repository(t)+"@sha256:"+id)
		e.registry[repository(t)+"@sha256:"+id] = id
	}
	e.images[id] = im
}

func (e *engine) container(id, name string, running bool, project string) {
	labels := map[string]string{}
	if project != "" {
		labels[labelProject] = project
		labels[labelDir] = ProjectsMount + "/" + project
		labels[labelFiles] = ProjectsMount + "/" + project + "/compose.yaml"
	}
	e.containers = append(e.containers, containerInfo{ID: id, Name: "/" + name, Running: running, Labels: labels})
}

func (e *engine) untag(tag string) {
	for _, im := range e.images {
		im.Tags = slices.DeleteFunc(im.Tags, func(t string) bool { return t == tag })
	}
}

func (e *engine) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	if name != "podman" || len(args) < 3 || args[0] != "exec" || args[1] != EngineName {
		return e.fake.Run(ctx, name, args...)
	}
	if args[2] == "test" {
		if slices.Contains(e.projFiles, args[4]) {
			return nil, nil
		}
		return nil, errors.New("exit status 1")
	}
	a := args[3:]
	e.docker = append(e.docker, strings.Join(a, " "))
	if e.down {
		return []byte("Cannot connect to the Docker daemon"), errors.New("exit status 1")
	}
	switch {
	case a[0] == "version":
		return []byte("29.10.1\n"), nil
	case a[0] == "image" && a[1] == "ls":
		var ids []string
		for id := range e.images {
			ids = append(ids, id, id) // an image with two tags is listed twice
		}
		return []byte(strings.Join(ids, "\n")), nil
	case a[0] == "image" && a[1] == "inspect":
		var out []string
		for _, id := range a[4:] {
			raw, _ := json.Marshal(e.images[id])
			out = append(out, string(raw))
		}
		return []byte(strings.Join(out, "\n")), nil
	case a[0] == "container" && a[1] == "ls":
		var ids []string
		for _, c := range e.containers {
			ids = append(ids, c.ID)
		}
		return []byte(strings.Join(ids, "\n")), nil
	case a[0] == "container" && a[1] == "inspect":
		var out []string
		for _, c := range e.containers {
			if slices.Contains(a[4:], c.ID) {
				raw, _ := json.Marshal(c)
				out = append(out, string(raw))
			}
		}
		return []byte(strings.Join(out, "\n")), nil
	case a[0] == "pull":
		id, ok := e.registry[a[2]]
		if !ok {
			return []byte("not found"), errors.New("exit status 1")
		}
		if e.images[id] == nil {
			e.images[id] = &imageInfo{ID: id, Tags: []string{}, Digests: []string{a[2]}}
		}
		return nil, nil
	case a[0] == "tag":
		id := a[1]
		if d, ok := e.registry[a[1]]; ok {
			id = d
		}
		if e.images[id] == nil {
			return []byte("No such image"), errors.New("exit status 1")
		}
		e.untag(a[2])
		e.images[id].Tags = append(e.images[id].Tags, a[2])
		return nil, nil
	case a[0] == "rm":
		e.containers = slices.DeleteFunc(e.containers, func(c containerInfo) bool { return slices.Contains(a[2:], c.ID) })
		return nil, nil
	case a[0] == "compose":
		for _, p := range e.failUp {
			if slices.Contains(a, p) {
				return []byte("network needs to be recreated"), errors.New("exit status 1")
			}
		}
		return nil, nil
	case a[0] == "start":
		if !slices.ContainsFunc(e.containers, func(c containerInfo) bool { return c.ID == a[1] }) {
			return []byte("No such container"), errors.New("exit status 1")
		}
		return nil, nil
	}
	return nil, fmt.Errorf("unexpected docker %q", a)
}

// raises records what a reconcile raises, and how many commands had run when it did, to place
// it among them; fail fails the raise.
type raises struct {
	e    *engine
	down [][]string
	at   []int
	fail error
}

func (r *raises) raise(down []string) error {
	r.down = append(r.down, down)
	r.at = append(r.at, len(r.e.runs))
	return r.fail
}

// A sample's engine: nginx and redis tagged, a project "web" running, a hand-made container
// running and one stopped.
func sampled() *engine {
	e := newEngine()
	e.image("n1", "nginx:latest")
	e.image("r1", "ghcr.io/x/redis:7")
	e.container("c-web", "web-nginx-1", true, "web")
	e.container("c-hand", "hand", true, "")
	e.container("c-off", "off", false, "")
	return e
}

// The record names each tag's image and the digest that fetches it again, every container and
// whether it ran, and the projects with one running, by Compose's labels; it is the same bytes
// however the engine lists them, and its copy is written with it, the record first.
func TestTheRecordIsWhatTheEngineRuns(t *testing.T) {
	e := sampled()
	e.container("c-idle", "idle-db-1", false, "idle")
	if _, err := WriteRecord(context.Background(), e); err != nil {
		t.Fatal(err)
	}
	var r Record
	if err := json.Unmarshal([]byte(e.files[RecordPath]), &r); err != nil {
		t.Fatal(err)
	}
	want := Record{
		Images: []Image{
			{Tag: "ghcr.io/x/redis:7", ID: "r1", Digest: "ghcr.io/x/redis@sha256:r1"},
			{Tag: "nginx:latest", ID: "n1", Digest: "nginx@sha256:n1"},
		},
		Containers: []Container{
			{ID: "c-hand", Name: "hand", Running: true},
			{ID: "c-idle", Name: "idle-db-1", Project: "idle"},
			{ID: "c-off", Name: "off"},
			{ID: "c-web", Name: "web-nginx-1", Running: true, Project: "web"},
		},
		Projects: []Project{{Name: "web", Dir: ProjectsMount + "/web", Files: []string{ProjectsMount + "/web/compose.yaml"}}},
	}
	got, _ := json.Marshal(r)
	exp, _ := json.Marshal(want)
	if string(got) != string(exp) {
		t.Errorf("the record:\n got %s\nwant %s", got, exp)
	}
	if e.files[CopyPath] != e.files[RecordPath] {
		t.Errorf("the copy differs from the record:\n%s\n%s", e.files[CopyPath], e.files[RecordPath])
	}
	rec := slices.Index(e.runs, "sync -f "+RecordPath)
	cp := slices.Index(e.runs, "sync -f "+CopyPath)
	if rec < 0 || cp < rec {
		t.Errorf("the record and its copy are not made durable, the record first: %q", e.runs)
	}
	again, runs := e.files[RecordPath], len(e.runs)
	if did, err := WriteRecord(context.Background(), e); err != nil || did != "" || e.files[RecordPath] != again {
		t.Errorf("a second record of the same engine (%q, %v):\n%s\n%s", did, err, again, e.files[RecordPath])
	}
	// Unchanged, it is not written again: the follower asks after every burst of events, and the
	// record is on the replicated volume.
	for _, r := range e.runs[runs:] {
		if !strings.HasPrefix(r, "podman exec "+EngineName+" docker ") {
			t.Errorf("an unchanged record was written: %q", e.runs[runs:])
			break
		}
	}
}

// A reconcile is due when the record and its copy differ, or there is a record and no copy (a
// restore onto a new machine); never without a record.
func TestAReconcileIsDueWhenTheRecordIsNotItsCopy(t *testing.T) {
	for _, c := range []struct {
		name         string
		record, copy string
		due          bool
	}{
		{"no record", "", "", false},
		{"no record, a copy", "", "a", false},
		{"a record, no copy", "a", "", true},
		{"the same", "a", "a", false},
		{"differ", "a", "b", true},
	} {
		e := newEngine()
		if c.record != "" {
			e.files[RecordPath] = c.record
		}
		if c.copy != "" {
			e.files[CopyPath] = c.copy
		}
		if due, err := Due(e); err != nil || due != c.due {
			t.Errorf("%s: due = %t, %v; want %t", c.name, due, err, c.due)
		}
	}
}

// While a reconcile is due the record is the state it has to reach, and nothing writes over it:
// not a sample, not a stop.
func TestTheRecordIsKeptWhileAReconcileIsDue(t *testing.T) {
	e := sampled()
	e.files[RecordPath], e.files[CopyPath] = "the sample's\n", "today's\n"
	did, err := WriteRecord(context.Background(), e)
	if err != nil || e.files[RecordPath] != "the sample's\n" || e.files[CopyPath] != "today's\n" || len(e.docker) != 0 {
		t.Errorf("a due record was written over (%q, %v): %q %q %q", did, err, e.files[RecordPath], e.files[CopyPath], e.docker)
	}
}

// The engine's start is held when a reconcile is due, and ordinary otherwise.
func TestTheEngineStartIsHeldOnlyForAReconcile(t *testing.T) {
	e := newEngine()
	if held, err := Starting(context.Background(), e); err != nil || held || e.files[configPath] != "{}\n" {
		t.Errorf("an ordinary start: held=%t %v, config %q", held, err, e.files[configPath])
	}
	e.files[RecordPath] = "a"
	if held, err := Starting(context.Background(), e); err != nil || !held || e.files[configPath] != `{"restart": false}`+"\n" {
		t.Errorf("a due start: held=%t %v, config %q", held, err, e.files[configPath])
	}
	e.files[CopyPath] = "a"
	if held, _ := Starting(context.Background(), e); held || e.files[configPath] != "{}\n" {
		t.Errorf("the start after: held=%t, config %q", held, e.files[configPath])
	}
}

// After an undo: the store has a later nginx under the tag and has lost the sample's redis, a
// container was made since, and the project's container was made again. The reconcile puts the
// tags back (retagged where the store has the image, fetched by digest where it does not),
// removes what the record does not name, brings the project up on the files put back with
// Arcane's variables, starts the hand-made container that ran and not the one that did not, and
// raises nothing, with nothing down; then the copy.
func TestTheReconcileMakesTheStoreMatchTheRecord(t *testing.T) {
	e := sampled()
	if _, err := WriteRecord(context.Background(), e); err != nil {
		t.Fatal(err)
	}
	rec := e.files[RecordPath]
	// Today's engine.
	e.image("n2", "nginx:latest")
	e.untag("nginx:latest")
	e.images["n2"].Tags = []string{"nginx:latest"}
	delete(e.images, "r1")
	e.containers = slices.DeleteFunc(e.containers, func(c containerInfo) bool { return c.ID == "c-web" })
	e.container("c-web2", "web-nginx-1", true, "web")
	e.container("c-new", "new", true, "")
	e.files[CopyPath] = "today's\n"
	e.projFiles = []string{globalEnv, ProjectsMount + "/web/.env"}
	e.docker = nil

	r := &raises{e: e}
	rep, err := Reconcile(context.Background(), e, r.raise)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Down) != 0 || len(r.down) != 0 {
		t.Errorf("down: %q, raised %q", rep.Down, r.down)
	}
	if !slices.Contains(e.images["n1"].Tags, "nginx:latest") || slices.Contains(e.images["n2"].Tags, "nginx:latest") {
		t.Errorf("nginx:latest is not the sample's: n1 %q, n2 %q", e.images["n1"].Tags, e.images["n2"].Tags)
	}
	if e.images["r1"] == nil || !slices.Contains(e.images["r1"].Tags, "ghcr.io/x/redis:7") {
		t.Errorf("the lost redis was not fetched by its digest and tagged: %v", e.images["r1"])
	}
	var ids []string
	for _, c := range e.containers {
		ids = append(ids, c.ID)
	}
	if want := []string{"c-hand", "c-off"}; !slices.Equal(ids, want) {
		t.Errorf("containers left: %q, want %q", ids, want)
	}
	up := "compose --project-name web --project-directory " + ProjectsMount + "/web --file " + ProjectsMount + "/web/compose.yaml" +
		" --env-file " + globalEnv + " --env-file " + ProjectsMount + "/web/.env up --detach --pull never --build"
	if !slices.Contains(e.docker, up) {
		t.Errorf("the project was not brought up as %q:\n%q", up, e.docker)
	}
	if !slices.Contains(e.docker, "start c-hand") || slices.Contains(e.docker, "start c-off") || slices.Contains(e.docker, "start c-web") {
		t.Errorf("the containers started: %q", e.docker)
	}
	if i, j := slices.Index(e.docker, "rm --force c-web2 c-new"), slices.Index(e.docker, up); i < 0 || j < i {
		t.Errorf("the containers made since were not removed before the project came up: %q", e.docker)
	}
	if e.files[CopyPath] != rec {
		t.Errorf("the copy is not the record after the reconcile: %q", e.files[CopyPath])
	}
	if due, _ := Due(e); due {
		t.Error("a reconcile is still due after one ended")
	}
}

// What the reconcile cannot bring back is down, by project or container name, raised before the
// copy is written, and the copy is written all the same: one reconcile per undo or restore. A
// raise that fails writes no copy, so the next start reconciles and raises again rather than the
// household never hearing. A project with no global variables and no .env is given no env file.
func TestWhatDidNotComeBackIsRaisedOnce(t *testing.T) {
	e := sampled()
	e.container("c-gone", "gone", true, "")
	if _, err := WriteRecord(context.Background(), e); err != nil {
		t.Fatal(err)
	}
	e.containers = slices.DeleteFunc(e.containers, func(c containerInfo) bool { return c.ID == "c-gone" })
	delete(e.images, "r1")
	delete(e.registry, "ghcr.io/x/redis@sha256:r1") // the registry lost it too
	e.failUp = []string{"web"}
	e.files[CopyPath] = "today's\n"
	e.docker = nil

	failed := &raises{e: e, fail: errors.New("the state disk is full")}
	if _, err := Reconcile(context.Background(), e, failed.raise); err == nil {
		t.Fatal("a reconcile whose raise failed ended well")
	}
	if due, _ := Due(e); !due {
		t.Fatal("a reconcile whose raise failed is not due again: the household would never hear")
	}

	e.docker = nil
	r := &raises{e: e}
	rep, err := Reconcile(context.Background(), e, r.raise)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"web", "gone"}
	if !slices.Equal(rep.Down, want) {
		t.Errorf("down %q, want %q", rep.Down, want)
	}
	if len(r.down) != 1 || !slices.Equal(r.down[0], want) {
		t.Fatalf("raised %q, want %q once", r.down, want)
	}
	c := -1 // the last: the sample wrote one too
	for i, run := range e.runs {
		if run == "sync -f "+CopyPath {
			c = i
		}
	}
	if c < r.at[0] {
		t.Errorf("the copy was not written after the raise (raised after %d runs): %q", r.at[0], e.runs)
	}
	if slices.ContainsFunc(e.docker, func(c string) bool { return strings.Contains(c, "--env-file") }) {
		t.Errorf("an env file that is not there was named: %q", e.docker)
	}
	if due, _ := Due(e); due {
		t.Error("a reconcile that brought back less is due again")
	}
	if a := Alert("n1", rep.Down); a.Kind != notify.Event || !strings.Contains(a.Body, "machine n1") || !strings.Contains(a.Body, "web, gone") {
		t.Errorf("the alert: %+v", a)
	}
}

// An engine that never answers within the budget brings nothing back: everything that ran is
// down. A reconcile stopped before its end (the engine stopping) is not that: it raises nothing
// and writes no copy, and the next start reconciles again.
func TestAnEngineThatDoesNotAnswerLeavesEverythingDown(t *testing.T) {
	e := sampled()
	if _, err := WriteRecord(context.Background(), e); err != nil {
		t.Fatal(err)
	}
	e.files[CopyPath] = "today's\n"
	e.down = true

	stopped, stop := context.WithCancel(context.Background())
	stop()
	r := &raises{e: e}
	if _, err := Reconcile(stopped, e, r.raise); err == nil {
		t.Fatal("a reconcile stopped before its end ended well")
	}
	if due, _ := Due(e); !due || len(r.down) != 0 {
		t.Fatalf("a stopped reconcile: due %t, raised %q; want due and nothing raised", due, r.down)
	}

	ctx, cancel := context.WithDeadline(context.Background(), time.Unix(0, 0))
	defer cancel()
	r = &raises{e: e}
	rep, err := Reconcile(ctx, e, r.raise)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"web", "hand"}; !slices.Equal(rep.Down, want) || len(r.down) != 1 || !slices.Equal(r.down[0], want) {
		t.Errorf("down %q, raised %q, want %q", rep.Down, r.down, want)
	}
	if due, _ := Due(e); due {
		t.Error("the reconcile is due again")
	}
}
