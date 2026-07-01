package guestagent

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"briard.io/agent/drbd"
	"briard.io/shared/model"
)

// ControlPort is the virtio-serial port name for the host<->guest channel (§8.7);
// the guest device is ControlPortDev. The host launches QEMU with a virtserialport
// of this name; the guest agent opens ControlPortDev.
const (
	ControlPort    = "briard.control"
	ControlPortDev = "/dev/virtio-ports/" + ControlPort
)

// DefaultPollInterval is how often BringUpGuest polls for convergence.
const DefaultPollInterval = 500 * time.Millisecond

// Control verbs on the channel. The host owns bring-up (DESIGN §8.2): it renders
// the DRBD config and drives create-md / target / reactor through these; the
// guest just executes. None of them promote/demote -- drbd-reactor does that.
const (
	verbProvision = "drbd.provision"     // write configs + create-md
	verbUp        = "drbd.up"            // start drbd@<res>.target (attach+connect)
	verbInitUUID  = "drbd.init-uptodate" // new-current-uuid: declare a fresh resource UpToDate
	verbReactor   = "drbd.reactor.start" // start drbd-reactor (it then promotes)
	verbStatus    = "drbd.status"        // drbdsetup status --json -> QuorumState
)

// ProvisionRequest carries the host-rendered configs (drbd.Resource.Config and
// drbd.ReactorConfig) to drop in the guest, then create-md the resource.
// ReactorConfig is empty on a witness (no promoter there).
type ProvisionRequest struct {
	Resource      string `json:"resource"`
	ResConfig     string `json:"res_config"`
	ReactorConfig string `json:"reactor_config,omitempty"`
	Diskless      bool   `json:"diskless,omitempty"` // witness: no metadata, so no create-md
}

// resourceRequest names the resource for up/reactor/status.
type resourceRequest struct {
	Resource string `json:"resource"`
}

// Executor runs commands and writes files inside the guest. The real impl shells
// out (NewOSExecutor); tests supply a fake.
type Executor interface {
	Run(ctx context.Context, name string, args ...string) ([]byte, error)
	WriteFile(path string, data []byte) error
}

// dispatch is the guest-side verb switch: verb -> Executor calls (+ ParseStatus).
func dispatch(x Executor) dispatchFunc {
	return func(ctx context.Context, verb string, payload json.RawMessage) (any, error) {
		switch verb {
		case verbProvision:
			var req ProvisionRequest
			if err := json.Unmarshal(payload, &req); err != nil {
				return nil, err
			}
			if err := x.WriteFile(resPath(req.Resource), []byte(req.ResConfig)); err != nil {
				return nil, err
			}
			if req.ReactorConfig != "" {
				if err := x.WriteFile(reactorPath, []byte(req.ReactorConfig)); err != nil {
					return nil, err
				}
			}
			if req.Diskless {
				return nil, nil // a diskless witness has no metadata to create
			}
			_, err := x.Run(ctx, "drbdadm", "create-md", "--force", req.Resource)
			return nil, err
		case verbUp:
			req, err := resourceReq(payload)
			if err != nil {
				return nil, err
			}
			_, err = x.Run(ctx, "systemctl", "start", "drbd@"+req.Resource+".target")
			return nil, err
		case verbInitUUID:
			req, err := resourceReq(payload)
			if err != nil {
				return nil, err
			}
			// Declare a brand-new resource's local data current, skipping the initial
			// sync (there is no peer to sync from on first init). One-time; NOT a
			// force-promotion. The agent does this only when it first creates a resource.
			_, err = x.Run(ctx, "drbdadm", "new-current-uuid", "--clear-bitmap", req.Resource+"/0")
			return nil, err
		case verbReactor:
			if _, err := resourceReq(payload); err != nil {
				return nil, err
			}
			_, err := x.Run(ctx, "systemctl", "start", "drbd-reactor.service")
			return nil, err
		case verbStatus:
			req, err := resourceReq(payload)
			if err != nil {
				return nil, err
			}
			out, err := x.Run(ctx, "drbdsetup", "status", "--json")
			if err != nil {
				return nil, err
			}
			return drbd.ParseStatus(out, req.Resource)
		default:
			return nil, fmt.Errorf("guestagent: unknown verb %q", verb)
		}
	}
}

// Serve runs the guest dispatch loop over conn until it closes or ctx is done.
func Serve(ctx context.Context, conn io.ReadWriteCloser, x Executor) error {
	return serve(ctx, conn, dispatch(x))
}

const reactorPath = "/etc/drbd-reactor.d/briard.toml"

func resPath(resource string) string { return filepath.Join("/etc/drbd.d", resource+".res") }

func resourceReq(payload json.RawMessage) (resourceRequest, error) {
	var req resourceRequest
	err := json.Unmarshal(payload, &req)
	return req, err
}

// Client is the host end: typed calls to the guest agent over the channel.
type Client struct {
	c *conn
}

// NewClient wraps a connection to the guest (virtio-serial in prod, net.Pipe in tests).
func NewClient(rw io.ReadWriteCloser) *Client { return &Client{c: &conn{rw: rw}} }

// Provision drops the rendered DRBD + reactor configs and create-md's the resource.
func (g *Client) Provision(ctx context.Context, req ProvisionRequest) error {
	return g.c.call(ctx, verbProvision, req, nil)
}

// Up starts drbd@<res>.target (attach + connect; leaves the node Secondary).
func (g *Client) Up(ctx context.Context, resource string) error {
	return g.c.call(ctx, verbUp, resourceRequest{Resource: resource}, nil)
}

// InitUpToDate declares a brand-new resource's data current (skips the initial
// sync). One-time, first-init only -- never on an existing resource.
func (g *Client) InitUpToDate(ctx context.Context, resource string) error {
	return g.c.call(ctx, verbInitUUID, resourceRequest{Resource: resource}, nil)
}

// ReactorStart starts drbd-reactor, which then drives promotion (not us).
func (g *Client) ReactorStart(ctx context.Context, resource string) error {
	return g.c.call(ctx, verbReactor, resourceRequest{Resource: resource}, nil)
}

// Status reads the guest's DRBD/quorum ground truth into a QuorumState.
func (g *Client) Status(ctx context.Context, resource string) (model.QuorumState, error) {
	var qs model.QuorumState
	err := g.c.call(ctx, verbStatus, resourceRequest{Resource: resource}, &qs)
	return qs, err
}

// BringUpSpec is one DRBD resource to bring up on this node.
type BringUpSpec struct {
	Resource  drbd.Resource
	Diskless  bool     // this node is a diskless witness (no create-md, no promoter)
	FreshInit bool     // first-ever bring-up of this resource: declare it UpToDate (skip initial sync)
	Promoter  []string // drbd-reactor promoter units in start order; nil on a witness
}

// BringUp performs the agent-owned bring-up (DESIGN §8.2): render + drop the DRBD
// config and (on a data node) create-md, start drbd@<res>.target, then -- on a data
// node -- start drbd-reactor. Promotion is drbd-reactor's, done asynchronously once
// quorum forms; the caller observes convergence via Status. A witness (Diskless,
// no Promoter) provisions the config and comes up, but creates no metadata and
// runs no promoter.
func (g *Client) BringUp(ctx context.Context, spec BringUpSpec) error {
	res := spec.Resource
	var reactorCfg string
	if len(spec.Promoter) > 0 {
		reactorCfg = drbd.ReactorConfig(res.Name, spec.Promoter)
	}
	req := ProvisionRequest{
		Resource:      res.Name,
		ResConfig:     res.Config(),
		ReactorConfig: reactorCfg,
		Diskless:      spec.Diskless,
	}
	if err := g.Provision(ctx, req); err != nil {
		return err
	}
	if err := g.Up(ctx, res.Name); err != nil {
		return err
	}
	if spec.FreshInit {
		if err := g.InitUpToDate(ctx, res.Name); err != nil {
			return err
		}
	}
	if len(spec.Promoter) > 0 {
		return g.ReactorStart(ctx, res.Name)
	}
	return nil
}

// WaitPrimary polls Status until this node is the quorate primary -- i.e. bring-up
// has converged: drbd-reactor promoted once quorum formed. interval is the poll
// cadence; the caller bounds the total wait via ctx. Transient Status errors
// (guest still coming up) are ignored until ctx expires.
func (g *Client) WaitPrimary(ctx context.Context, resource string, interval time.Duration) error {
	for {
		if qs, err := g.Status(ctx, resource); err == nil && qs.Primary && qs.Quorate {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(interval):
		}
	}
}

// Close closes the underlying channel.
func (g *Client) Close() error { return g.c.close() }

// BringUpGuest is the host-side entry point once the guest VM is running: dial its
// control socket (the virtio-serial chardev's host end), bring the resource up, and
// wait for the node to converge to quorate primary.
func BringUpGuest(ctx context.Context, sock string, spec BringUpSpec) error {
	conn, err := net.Dial("unix", sock)
	if err != nil {
		return fmt.Errorf("guestagent: dial %s: %w", sock, err)
	}
	g := NewClient(conn)
	defer g.Close()
	if err := g.BringUp(ctx, spec); err != nil {
		return err
	}
	return g.WaitPrimary(ctx, spec.Resource.Name, DefaultPollInterval)
}

// osExecutor is the real guest Executor: shell out + write files.
type osExecutor struct{}

// NewOSExecutor returns the production Executor used by `agent --guest`.
func NewOSExecutor() Executor { return osExecutor{} }

func (osExecutor) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	return exec.CommandContext(ctx, name, args...).CombinedOutput()
}

func (osExecutor) WriteFile(path string, data []byte) error {
	return os.WriteFile(path, data, 0o644)
}
