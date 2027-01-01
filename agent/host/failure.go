package host

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"briard.io/agent/cloud"
	"briard.io/agent/install"
	"briard.io/agent/reportcard"
	"briard.io/shared/api"
	"briard.io/shared/atomicfile"
	"briard.io/shared/notify"
)

// The failure records: what went wrong here, written down when it went wrong, for the household to
// read and to send us if they choose. Made at the failure and not when somebody asks, because the
// logs roll and a retry changes the state.
//
// Everything here is automatic but the send. SendFailure is reached from two presses only, the
// dashboard's Send and `briard report send`, and there is no setting, queue or timer that calls it.
//
// They live on the host, one file each, so `briard report` reads and sends them with the agent down.

// FailuresDir is where they are kept, node-local beside the alert store.
var FailuresDir = filepath.Join(stateDir, "reports")

// failuresKept bounds them beside api.ReportKeptFor: a failure older than two weeks is not one
// anybody is still asking about.
const failuresKept = 10

// Failure is one record. ID names it on this machine and is never sent.
type Failure struct {
	ID      string    `json:"id"`
	Kind    string    `json:"kind"` // api.Report's
	Step    string    `json:"step,omitempty"`
	Title   string    `json:"title"` // the alert's, or the installer's word for it
	At      time.Time `json:"at"`
	Release string    `json:"release,omitempty"`
	OS      string    `json:"os,omitempty"`
	Text    string    `json:"text"`
	// Making says the logs are still being gathered, and Text is the header alone.
	Making bool   `json:"making,omitempty"`
	Sent   string `json:"sent,omitempty"` // the reference it was sent under
}

// Hash is what a send names, so that what goes is what was read.
func (f Failure) Hash() string {
	sum := sha256.Sum256([]byte(f.Text))
	return hex.EncodeToString(sum[:])
}

// making is Making while it can be true: an agent that was stopped part-way left its header behind,
// and that is the record then.
func (f Failure) making(now time.Time) bool {
	return f.Making && now.Sub(f.At) < gatherBound+time.Minute
}

// gatherBound bounds the reading of the logs: doctor alone waits 30 s on an agent that is busy.
const gatherBound = 90 * time.Second

// ReadFailures is every record still kept, oldest first. A file that does not parse is skipped: it
// is a report nobody can read, and no reason to hide the others.
func ReadFailures(dir string) ([]Failure, error) {
	es, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []Failure
	for _, e := range es {
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			continue
		}
		var f Failure
		if json.Unmarshal(b, &f) == nil && f.ID+".json" == e.Name() && time.Since(f.At) < api.ReportKeptFor {
			out = append(out, f)
		}
	}
	slices.SortFunc(out, func(a, b Failure) int { return a.At.Compare(b.At) })
	return out, nil
}

// readFailure is one record by its id.
func readFailure(dir, id string) (Failure, error) {
	fs, err := ReadFailures(dir)
	if err != nil {
		return Failure{}, err
	}
	for _, f := range fs {
		if f.ID == id {
			return f, nil
		}
	}
	return Failure{}, errors.New("that report is no longer kept on this machine")
}

func writeFailure(dir string, f Failure) error {
	b, err := json.MarshalIndent(f, "", " ")
	if err != nil {
		return err
	}
	return atomicfile.Write(filepath.Join(dir, f.ID+".json"), b, 0o600, 0o700)
}

// pruneFailures removes what is past either bound.
func pruneFailures(dir string) {
	fs, err := ReadFailures(dir)
	if err != nil {
		return
	}
	keep := map[string]bool{}
	for _, f := range fs[max(0, len(fs)-failuresKept):] {
		keep[f.ID+".json"] = true
	}
	es, _ := os.ReadDir(dir)
	for _, e := range es {
		if strings.HasSuffix(e.Name(), ".json") && !keep[e.Name()] {
			os.Remove(filepath.Join(dir, e.Name()))
		}
	}
}

// SendFailure sends one record to us and returns the reference it was filed under. hash is the text
// the person read ("" when the caller read it to them itself): a record that is another text by now
// is refused. One already sent answers with its reference and sends nothing.
//
// Only a person's press may reach it (internal/arch, TestOnlyThePressSendsAReport).
func SendFailure(ctx context.Context, dir, base, id, hash, contact string) (string, error) {
	f, err := readFailure(dir, id)
	switch {
	case err != nil:
		return "", err
	case f.Sent != "":
		return f.Sent, nil
	case f.making(time.Now()):
		return "", errors.New("the report is still being put together; try again in a moment")
	case hash != "" && hash != f.Hash():
		return "", errors.New("the report has changed since it was shown; open it again")
	case len(contact) > api.ReportContactMax:
		return "", errors.New("the address to answer is too long")
	}
	ref, err := cloud.SendReport(ctx, base, api.Report{
		Kind: f.Kind, Step: f.Step, Release: f.Release, OS: f.OS, Text: f.Text, Contact: strings.TrimSpace(contact)})
	if err != nil {
		return "", fmt.Errorf("the report was not sent: %w", err)
	}
	f.Sent = ref
	// It has arrived whether or not this machine can write that down, and the reference is what the
	// person needs.
	_ = writeFailure(dir, f)
	return ref, nil
}

// failureRecorder makes the records: the alert store calls it for each alert that is a failure, the
// installer for an install that stopped, and `briard report create` for a machine that does not work
// though nothing failed.
type failureRecorder struct {
	dir   string
	cfg   Config
	state string // where this node's identity is recorded, read afresh: it is minted after the agent starts
	run   func(ctx context.Context, args ...string) string
	logf  func(string, ...any)
}

func newFailureRecorder(cfg Config, logf func(string, ...any)) *failureRecorder {
	return &failureRecorder{dir: FailuresDir, cfg: cfg, state: stateDir, run: ownVerb, logf: logf}
}

// ownVerb is what one of this binary's own commands prints. The node's logs and its diagnosis
// already have one reader each, `briard logs` and `briard doctor`; a report quotes them.
func ownVerb(ctx context.Context, args ...string) string {
	self, err := os.Executable()
	if err != nil {
		return err.Error()
	}
	out, err := exec.CommandContext(ctx, self, args...).CombinedOutput()
	if len(out) == 0 && err != nil {
		return err.Error()
	}
	return string(out)
}

// reportable is whether an alert says that something briard was doing failed for good. The rest are
// conditions (a full disk, a wrong clock), which name their own remedy.
func reportable(a notify.Alert) bool {
	if a.Kind == notify.Resolved {
		return false
	}
	switch a.Key {
	case "updates", finishAlertKey, "guest", "address", driverAlertKey, ndisAlertKey, emulatedAlertKey:
		return true
	}
	return strings.HasPrefix(a.Key, failedChangeKey)
}

// failedApp is the app an alert's failed install or update was about, "" for any other alert.
func failedApp(a notify.Alert) string {
	switch a.Key {
	case failedChangeKey + "app-install", failedChangeKey + "app-update":
		app, _, _ := strings.Cut(a.Body, ": ") // escalate's subject
		return app
	}
	return ""
}

// record writes a failure down at once, its header alone, and gathers the logs behind the caller,
// which is an act or the loop. It returns the record's id, "" when it could not be written.
func (r *failureRecorder) record(a notify.Alert, recent []notify.Record) string {
	f, head, err := r.begin(a.Key, failedApp(a), a.Title, a.Body, recent)
	if err != nil {
		r.logf("report: could not record %s: %v", a.Key, err)
		return ""
	}
	go func() {
		if err := r.gather(context.Background(), &f, head); err != nil {
			r.logf("report: could not complete the record of %s: %v", a.Key, err)
		}
	}()
	return f.ID
}

// begin makes the record with its header.
func (r *failureRecorder) begin(kind, step, title, why string, recent []notify.Record) (Failure, []reportcard.Field, error) {
	id := make([]byte, 3)
	if _, err := rand.Read(id); err != nil {
		return Failure{}, nil, err
	}
	f := Failure{ID: hex.EncodeToString(id), Kind: kind, Step: step, Title: title, At: time.Now(),
		Release: r.cfg.Version, OS: reportcard.OSName(), Making: true}
	vm := ""
	if m, err := install.ReadManifest(r.cfg.GuestReleaseCache); err == nil {
		vm = m.Version
	}
	head := append([]reportcard.Field{
		{Name: "what", Value: title},
		{Name: "why", Value: why},
		{Name: "when", Value: f.At.Format(time.RFC3339)},
		{Name: "briard", Value: f.Release},
		{Name: "vm", Value: vm},
	}, reportcard.MachineFields(filepath.Dir(r.dir))...)
	head = append(head, reportcard.Field{Name: "accel", Value: r.cfg.Accel})
	for i, a := range slices.Backward(recent) {
		if len(recent)-i > 10 {
			break
		}
		head = append(head, reportcard.Field{Name: "alert", Value: fmt.Sprintf("%s %s %s", a.At.Format(time.RFC3339), a.Kind, a.Title)})
	}
	f.Text = reportcard.FailureText(head, nil, r.redactor())
	if err := writeFailure(r.dir, f); err != nil {
		return Failure{}, nil, err
	}
	pruneFailures(r.dir)
	return f, head, nil
}

// gather completes the record with what the node has logged, after what its caller has. The bounds
// share api.ReportTextMax out, most of it to the agent, whose log is where nearly every cause is.
func (r *failureRecorder) gather(ctx context.Context, f *Failure, head []reportcard.Field, first ...reportcard.Section) error {
	ctx, cancel := context.WithTimeout(ctx, gatherBound)
	defer cancel()
	secs := append(first,
		reportcard.Section{Name: "briard doctor", Text: r.run(ctx, "doctor"), Max: 10_000},
		reportcard.Section{Name: "the update's log", Text: updateLog(ctx), Max: 20_000},
		reportcard.Section{Name: "the agent's log", Text: r.run(ctx, "logs", "-host", "-n", "8000"), Max: 100_000},
		reportcard.Section{Name: "the VM's console", Text: r.run(ctx, "logs", "-guest", "-n", "8000"), Max: 60_000})
	f.Text, f.Making = reportcard.FailureText(head, secs, r.redactor()), false
	return writeFailure(r.dir, *f)
}

// redactor knows what this machine and this home are called.
func (r *failureRecorder) redactor() reportcard.Redactor {
	red := reportcard.NewRedactor()
	id := recordedIdentity(r.state)
	for _, v := range []string{id.node, r.cfg.Node} {
		red.Name(v, "node")
	}
	for _, v := range []string{id.flockName, r.cfg.FlockName, id.flockID, r.cfg.FlockID} {
		red.Name(v, "home")
	}
	return red
}

// RecordInstallFailure records an install that stopped, with everything it printed, for the person at
// the terminal to send with `briard report`. laid says the node is laid down and its agent was
// started, so it has logs of its own to read.
func RecordInstallFailure(why error, output string, laid bool) error {
	r := newFailureRecorder(ConfigFromEnv(), nil)
	f, head, err := r.begin("install", "", "Installing Briard failed", why.Error(), nil)
	if err != nil {
		return err
	}
	if laid {
		return r.gather(context.Background(), &f, head, reportcard.Section{Name: "the installer", Text: output, Max: 10_000})
	}
	f.Making = false
	f.Text = reportcard.FailureText(head, []reportcard.Section{{Name: "the installer", Text: output, Max: 150_000}}, r.redactor())
	return writeFailure(r.dir, f)
}

// CreateReport records the machine as it is, asked for by the person at it: the road for when it does
// not work and nothing says it failed.
func CreateReport(ctx context.Context) (Failure, error) {
	r := newFailureRecorder(ConfigFromEnv(), nil)
	recent, err := ReadAlerts(AlertStorePath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return Failure{}, err
	}
	f, head, err := r.begin("manual", "", "Made by hand", "", recent)
	if err != nil {
		return Failure{}, err
	}
	return f, r.gather(ctx, &f, head)
}

// showWait bounds how long the dialog waits for a record whose logs are still being read.
const showWait = 45 * time.Second

// applyReportShow is the dashboard's Report dialog opening: the record, whole.
func applyReportShow(ctx context.Context, d api.Directive, dir string) api.DirectiveOutcome {
	failed := func(why string) api.DirectiveOutcome {
		return api.DirectiveOutcome{ID: d.ID, State: api.OutcomeFailed, Detail: why}
	}
	for deadline := time.Now().Add(showWait); ; {
		f, err := readFailure(dir, d.Payload)
		if err != nil {
			return failed(err.Error())
		}
		if !f.making(time.Now()) {
			b, err := json.Marshal(api.ReportView{Title: f.Title, At: f.At, Text: f.Text, Hash: f.Hash(), Sent: f.Sent})
			if err != nil {
				return failed(err.Error())
			}
			return api.DirectiveOutcome{ID: d.ID, State: api.OutcomeDone, Detail: string(b)}
		}
		if time.Now().After(deadline) {
			return failed("the report is still being put together; try again in a moment")
		}
		select {
		case <-ctx.Done():
			return failed(ctx.Err().Error())
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// applyReportSend is that dialog's Send.
func (cfg Config) applyReportSend(ctx context.Context, d api.Directive, dir string, logf func(string, ...any)) api.DirectiveOutcome {
	failed := func(why string) api.DirectiveOutcome {
		return api.DirectiveOutcome{ID: d.ID, State: api.OutcomeFailed, Detail: why}
	}
	var s api.ReportSend
	if err := json.Unmarshal([]byte(d.Payload), &s); err != nil || s.Hash == "" {
		return failed("bad payload")
	}
	ref, err := SendFailure(ctx, dir, cfg.CasaURL, s.ID, s.Hash, s.Contact)
	if err != nil {
		logf("report: %v", err)
		return failed(err.Error())
	}
	logf("report: sent, reference %s", ref)
	return api.DirectiveOutcome{ID: d.ID, State: api.OutcomeDone, Detail: ref}
}
