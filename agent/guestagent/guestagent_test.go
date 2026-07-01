package guestagent

import (
	"context"
	"errors"
	"net"
	"reflect"
	"testing"
)

// fakeExec records writes/runs and returns canned output; stands in for the guest.
type fakeExec struct {
	files  map[string]string
	runs   [][]string
	output []byte
	err    error
}

func (f *fakeExec) Run(_ context.Context, name string, args ...string) ([]byte, error) {
	f.runs = append(f.runs, append([]string{name}, args...))
	return f.output, f.err
}

func (f *fakeExec) WriteFile(path string, data []byte) error {
	if f.files == nil {
		f.files = map[string]string{}
	}
	f.files[path] = string(data)
	return nil
}

// dial wires a host Client to a guest Serve(fake) over an in-memory pipe.
func dial(t *testing.T, x Executor) *Client {
	t.Helper()
	cconn, sconn := net.Pipe()
	go Serve(context.Background(), sconn, x)
	g := NewClient(cconn)
	t.Cleanup(func() { g.Close() })
	return g
}

func TestProvisionWritesConfigsAndCreatesMD(t *testing.T) {
	f := &fakeExec{}
	g := dial(t, f)
	req := ProvisionRequest{Resource: "r0", ResConfig: "RES", ReactorConfig: "REACTOR"}
	if err := g.Provision(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if f.files["/etc/drbd.d/r0.res"] != "RES" {
		t.Errorf(".res = %q", f.files["/etc/drbd.d/r0.res"])
	}
	if f.files["/etc/drbd-reactor.d/briard.toml"] != "REACTOR" {
		t.Errorf("reactor toml = %q", f.files["/etc/drbd-reactor.d/briard.toml"])
	}
	if len(f.runs) != 1 || !reflect.DeepEqual(f.runs[0], []string{"drbdadm", "create-md", "--force", "r0"}) {
		t.Errorf("runs = %v", f.runs)
	}
}

// A witness has no promoter, so an empty ReactorConfig writes no reactor file.
func TestProvisionWitnessSkipsReactorConfig(t *testing.T) {
	f := &fakeExec{}
	g := dial(t, f)
	if err := g.Provision(context.Background(), ProvisionRequest{Resource: "r0", ResConfig: "RES"}); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.files["/etc/drbd-reactor.d/briard.toml"]; ok {
		t.Error("witness should not write a reactor config")
	}
}

func TestUpAndReactorStartCommands(t *testing.T) {
	f := &fakeExec{}
	g := dial(t, f)
	if err := g.Up(context.Background(), "r0"); err != nil {
		t.Fatal(err)
	}
	if err := g.ReactorStart(context.Background(), "r0"); err != nil {
		t.Fatal(err)
	}
	want := [][]string{
		{"systemctl", "start", "drbd@r0.target"},
		{"systemctl", "start", "drbd-reactor.service"},
	}
	if !reflect.DeepEqual(f.runs, want) {
		t.Errorf("runs = %v, want %v", f.runs, want)
	}
}

// The full stack: Client.Status -> channel -> Handler -> drbdsetup -> ParseStatus.
func TestStatusParsesQuorumState(t *testing.T) {
	f := &fakeExec{output: []byte(`[{"name":"r0","role":"Primary",` +
		`"devices":[{"quorum":true}],"connections":[{"connection-state":"Connected"}]}]`)}
	g := dial(t, f)
	qs, err := g.Status(context.Background(), "r0")
	if err != nil {
		t.Fatal(err)
	}
	if !qs.Primary || !qs.Quorate || qs.Connected != 1 {
		t.Errorf("QuorumState = %+v; want Primary=true Quorate=true Connected=1", qs)
	}
}

func TestExecErrorPropagatesToHost(t *testing.T) {
	f := &fakeExec{err: errors.New("systemctl boom")}
	g := dial(t, f)
	err := g.Up(context.Background(), "r0")
	if err == nil || err.Error() != "systemctl boom" {
		t.Errorf("err = %v, want systemctl boom", err)
	}
}
