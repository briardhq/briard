package host

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"briard.io/agent/drbd"
	"briard.io/agent/guest"
	"briard.io/agent/guestagent"
	"briard.io/shared/model"
)

// statusExec is a guest that answers one question honestly -- `drbdsetup status --json` -- from
// a captured fixture, and refuses everything else. Refusing the rest is the point: it proves the
// gate decides before the sequence touches anything, because a gate that ran later would trip
// over one of these instead.
type statusExec struct{ status []byte }

func (e *statusExec) Run(_ context.Context, name string, args ...string) ([]byte, error) {
	if name == "drbdsetup" && len(args) > 0 && args[0] == "status" {
		return e.status, nil
	}
	return nil, errors.New("statusExec: refusing " + name + " " + strings.Join(args, " "))
}

func (e *statusExec) WriteFile(string, []byte) error {
	return errors.New("statusExec: refusing WriteFile")
}

func (e *statusExec) ReadFile(string) ([]byte, error) {
	return nil, errors.New("statusExec: refusing ReadFile")
}

func (e *statusExec) Sethostname(string) error {
	return errors.New("statusExec: refusing Sethostname")
}

// dialStatus wires a real client to a real Serve over a pipe, so the fixture travels the whole
// path the field uses -- parse, verb, wire, client -- rather than being handed to the gate.
func dialStatus(t *testing.T, fixture string) *guestagent.Client {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "drbd", "testdata", fixture))
	if err != nil {
		t.Fatal(err)
	}
	// The fixture is the ground truth this test rests on: read it the way the product does and
	// fail loudly if it ever stops saying what the case names.
	if _, err := drbd.ParseCluster(raw, "r0"); err != nil {
		t.Fatal(err)
	}
	cconn, sconn := net.Pipe()
	go guestagent.Serve(context.Background(), sconn, &statusExec{status: raw})
	c := guestagent.NewClient(cconn)
	t.Cleanup(func() { c.Close() })
	return c
}

func newTestUpgrade(t *testing.T, fixture string) *osUpgrade {
	t.Helper()
	cfg := Config{}
	cfg.Resource.Name = "r0"
	return newOSUpgrade(cfg, nil, dialStatus(t, fixture), guest.Config{}, func(string, ...any) {})
}

// The B.54 gate. A reboot is a failover on an HA pair, and scheduling a failover is the cloud's
// job -- so a node that would hand its work to a peer declines instead of demoting itself.
func TestRebootUpgradeDeclinesWhenAPeerCanTakeOver(t *testing.T) {
	u := newTestUpgrade(t, "status-primary.json") // node2 is connected, diskful, UpToDate

	back, err := u.RebootUpgrade(context.Background(), model.ServiceSpec{Name: "dummy"}, "/nix/store/target")
	if !errors.Is(err, ErrHandoverRequired) {
		t.Fatalf("want ErrHandoverRequired, got %v", err)
	}
	if !back {
		t.Error("a declined upgrade leaves the node on its previous generation, so rolledBack must be true")
	}
	// The refusal has to name the successor, or a human reading the log has to reproduce the
	// state to learn why their upgrade did not happen.
	if !strings.Contains(err.Error(), "node2") || !strings.Contains(err.Error(), "CAN take over") {
		t.Errorf("the refusal should name the peer it declined for; got %v", err)
	}
	// ...and it must NOT have been the witness that decided it: a diskless peer is quorate
	// company, not a successor.
	if !strings.Contains(err.Error(), "witness[Secondary connected=true diskful=false") {
		t.Errorf("the witness should be reported as unable to take over; got %v", err)
	}
}

// The other half, and the one that makes the test above mean something: a node with no possible
// successor is exactly where a local reboot upgrade IS allowed, because it stays Primary
// throughout and the payload-shaped health gate is then the right question.
//
// status-lone-anchor is the case that pins the predicate down. A sole diskful anchor beside a
// connected witness is Primary AND fully quorate AND has nobody to take over -- so it is the one
// fixture where "quorate without me" and "someone can take over" disagree. Swap the gate to the
// quorum-shaped test B.54 warns against and this test goes red while every other one stays green:
// the node would sail through, reboot, and take the house down to install an update.
func TestRebootUpgradeProceedsWithNoSuccessor(t *testing.T) {
	for _, fixture := range []string{
		"status-noquorum.json",    // peers unreachable: no quorum and no successor
		"status-lone-anchor.json", // quorate, and still no successor
	} {
		t.Run(fixture, func(t *testing.T) {
			u := newTestUpgrade(t, fixture)

			_, err := u.RebootUpgrade(context.Background(), model.ServiceSpec{Name: "dummy"}, "/nix/store/target")
			if errors.Is(err, ErrHandoverRequired) {
				t.Fatalf("a node with no possible successor must not be declined: %v", err)
			}
			// It fails, of course -- statusExec answers nothing else -- and that failure is the
			// proof it got past the gate and into the sequence.
			if err == nil {
				t.Fatal("want the sequence to proceed (and then fail on the refusing guest), got success")
			}
		})
	}
}

// A node that cannot read its own cluster state declines too. Not knowing whether a peer would
// take over is not the same as knowing none would, and the two answers are a reboot apart.
func TestRebootUpgradeDeclinesWhenTheClusterIsUnreadable(t *testing.T) {
	cconn, sconn := net.Pipe()
	// A guest whose drbdsetup fails: every verb errors, including the status read.
	go guestagent.Serve(context.Background(), sconn, &statusExec{status: []byte("not json")})
	c := guestagent.NewClient(cconn)
	t.Cleanup(func() { c.Close() })
	cfg := Config{}
	cfg.Resource.Name = "r0"
	u := newOSUpgrade(cfg, nil, c, guest.Config{}, func(string, ...any) {})

	back, err := u.RebootUpgrade(context.Background(), model.ServiceSpec{Name: "dummy"}, "/nix/store/target")
	if err == nil {
		t.Fatal("want a refusal when the cluster cannot be read")
	}
	if !strings.Contains(err.Error(), "read cluster") {
		t.Errorf("the refusal should say the read is what failed; got %v", err)
	}
	if !back {
		t.Error("nothing moved, so the node is still on its previous generation")
	}
}
