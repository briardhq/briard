package docker

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"briard.io/agent/appdir"
	"briard.io/shared/routes"
)

// The labels a container carries to answer at a name of its own: the name, which the node
// composes into the names an app gets (routes.HostNames), and the port it answers HTTP on, which
// may be left out when the container exposes exactly one.
const (
	LabelName = "briard.name"
	LabelPort = "briard.port"
)

// FollowerUnit is the unit the engine's work once it has started runs in, which follows the
// engine for as long as it runs (Follow): the engine's unit and "-started", as the renderer
// names it (checked there).
const FollowerUnit = EngineName + "-started.service"

// NamesPath is the table of the containers' names, beside converge's, which the reverse proxy
// adds to it.
var NamesPath = routes.OtherPath(routes.Path, Name)

// flockEnv holds the flock's name, written by the guest agent when the host names the flock.
const flockEnv = "/run/briard/mdns.env"

// settle is how long the follower lets the engine's events gather before it writes: one
// `compose up` is a burst of them, and a container restarting in a loop is a stream of them,
// which this turns into one write a second at most.
const settle = time.Second

// stopBudget bounds the write a stop asks for: the engine still runs, and its stop waits on this.
const stopBudget = 30 * time.Second

// engineWait bounds the wait for the engine to answer at its start; past it the follower fails,
// and its unit starts it again.
const engineWait = 5 * time.Minute

// The engine's API, over its socket in the guest. No Timeout: the event stream has no end, so
// each call carries its context, and a read of the containers a deadline of its own (listBudget).
var engineAPI = &http.Client{
	Timeout: 0,
	Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", HostSocket)
	}},
}

const listBudget = 30 * time.Second

// The events that change what the follower writes: a container started or gone, renamed, or an
// image's tag moved. Health checks and execs, which some containers do every few seconds, are
// not among them.
var followed = url.Values{"filters": {`{"type":["container","image"],"event":["start","die","destroy","rename","pull","tag","untag","delete","load","import"]}`}}

// Follow keeps the containers' names and the record as the engine has them, until ctx ends: it
// writes both now, and again after each burst of the engine's events. The record is then always
// what the engine ran a second ago, so a member of the data has it with no write of its own, and
// it has no other writer.
//
// A stop (ctx ending) writes what is pending and removes the names: systemd stops this before
// the engine, whose containers still run. An engine that goes first ends the stream, and nothing
// is written of what it said as it went, its containers dying: that would be a record of nothing
// running. The names go then too, and the error fails the unit, which restarts.
//
// A flock renamed reaches the containers' names at the engine's next event: this is their
// table's one writer, and the rename rewrites only converge's.
func Follow(ctx context.Context, x Executor) error {
	// It starts as the engine's container does, and dockerd takes a moment to serve.
	wait, cancel := context.WithTimeout(ctx, engineWait)
	err := waitEngine(wait, x)
	cancel()
	if ctx.Err() != nil {
		return nil
	} else if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://engine/events?"+followed.Encode(), nil)
	if err != nil {
		return err
	}
	// Opened before the first write, so that nothing the engine does between is missed.
	resp, err := engineAPI.Do(req)
	if err != nil {
		return fmt.Errorf("docker: follow the engine: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("docker: follow the engine: HTTP %d", resp.StatusCode)
	}
	write(ctx, x)

	happened := make(chan struct{}, 1)
	ended := make(chan error, 1)
	go func() {
		dec := json.NewDecoder(resp.Body)
		for {
			var ev struct{}
			if err := dec.Decode(&ev); err != nil {
				ended <- err
				return
			}
			select {
			case happened <- struct{}{}:
			default:
			}
		}
	}()
	var due <-chan time.Time
	for {
		select {
		case <-happened:
			if due == nil {
				due = time.After(settle)
			}
		case <-due:
			due = nil
			write(ctx, x)
		case err := <-ended:
			if ctx.Err() == nil {
				removeNames(x)
				return fmt.Errorf("docker: the engine's events ended: %w", err)
			}
			stop(x, due != nil || len(happened) > 0)
			return nil
		case <-ctx.Done():
			stop(x, due != nil || len(happened) > 0)
			return nil
		}
	}
}

// stop is Follow's end at a stop: what is pending written, the names gone.
func stop(x Executor, pending bool) {
	if pending {
		ctx, cancel := context.WithTimeout(context.Background(), stopBudget)
		write(ctx, x)
		cancel()
	}
	removeNames(x)
}

// write puts the containers' names and the record as the engine has them now, each only where it
// changed. A failure is logged and the next event tries again.
func write(ctx context.Context, x Executor) {
	cs, err := labelled(ctx)
	if err != nil {
		log.Printf("docker: the containers' names: %v", err)
	} else {
		t, left := Names(flockName(x), cs)
		for _, l := range left {
			log.Printf("docker: no name for %s", l)
		}
		if err := putNames(ctx, x, t); err != nil {
			log.Printf("docker: %v", err)
		}
	}
	if did, err := WriteRecord(ctx, x); err != nil {
		log.Printf("docker: the record: %v", err)
	} else if did != "" {
		log.Printf("docker: %s", did)
	}
}

// Listed is a running container as the engine lists it, what Names reads of it.
type Listed struct {
	Names      []string          `json:"Names"`
	Labels     map[string]string `json:"Labels"`
	Ports      []ListedPort      `json:"Ports"`
	HostConfig struct {
		NetworkMode string `json:"NetworkMode"`
	} `json:"HostConfig"`
	NetworkSettings struct {
		Networks map[string]struct {
			IPAddress string `json:"IPAddress"`
		} `json:"Networks"`
	} `json:"NetworkSettings"`
}

// ListedPort is one port a container exposes, published or not.
type ListedPort struct {
	PrivatePort int    `json:"PrivatePort"`
	Type        string `json:"Type"`
}

// labelled lists the running containers that ask for a name.
func labelled(ctx context.Context) ([]Listed, error) {
	ctx, cancel := context.WithTimeout(ctx, listBudget)
	defer cancel()
	q := url.Values{"filters": {`{"label":["` + LabelName + `"]}`}}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://engine/containers/json?"+q.Encode(), nil)
	if err != nil {
		return nil, err
	}
	resp, err := engineAPI.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("list the containers: HTTP %d", resp.StatusCode)
	}
	var cs []Listed
	if err := json.NewDecoder(resp.Body).Decode(&cs); err != nil {
		return nil, fmt.Errorf("list the containers: %w", err)
	}
	return cs, nil
}

// label is a name a container may ask for: one DNS label, lowercase.
var label = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?$`)

// Names is the table of the names the containers ask for, under flock: each an entry of the kind
// converge writes for an app, reached at the container's own address on the engine's network
// (the guest's loopback for one on the guest's network), and taken by the first container to ask,
// by container name. It also says which containers it left out, and why.
func Names(flock string, cs []Listed) (routes.Table, []string) {
	sort.Slice(cs, func(i, j int) bool { return first(cs[i].Names) < first(cs[j].Names) })
	t := routes.Table{Apps: []routes.App{}}
	var left []string
	taken := map[string]bool{}
	for _, c := range cs {
		who := strings.TrimPrefix(first(c.Names), "/")
		name := c.Labels[LabelName]
		if !label.MatchString(name) || len(routes.InstanceName(flock, name)) > 63 {
			left = append(left, fmt.Sprintf("%s: %s=%q is not one lowercase DNS label short enough to take", who, LabelName, name))
			continue
		}
		if taken[name] {
			left = append(left, fmt.Sprintf("%s: %s is another container's", who, name))
			continue
		}
		port, why := portOf(c)
		if why != "" {
			left = append(left, who+": "+why)
			continue
		}
		addr := addressOf(c)
		if addr == "" {
			left = append(left, fmt.Sprintf("%s: it has no address of its own on the engine's network", who))
			continue
		}
		taken[name] = true
		t.Apps = append(t.Apps, routes.App{
			Name:    name,
			Hosts:   routes.HostNames(flock, name),
			Address: addr,
			Routes:  []routes.Route{{Listen: routes.ListenName, To: fmt.Sprintf("http://:%d", port)}},
		})
	}
	sort.Slice(t.Apps, func(i, j int) bool { return t.Apps[i].Name < t.Apps[j].Name })
	return t, left
}

func first(names []string) string {
	if len(names) == 0 {
		return ""
	}
	return names[0]
}

// portOf is the port a container answers HTTP on: its label's, or the one TCP port it exposes.
func portOf(c Listed) (int, string) {
	if v, ok := c.Labels[LabelPort]; ok {
		p, err := strconv.Atoi(v)
		if err != nil || p < 1 || p > 65535 {
			return 0, fmt.Sprintf("%s=%q is not a port", LabelPort, v)
		}
		return p, ""
	}
	ports := map[int]bool{}
	for _, p := range c.Ports {
		if p.Type == "tcp" {
			ports[p.PrivatePort] = true
		}
	}
	if len(ports) != 1 {
		return 0, fmt.Sprintf("it exposes %d TCP ports; %s says which one answers", len(ports), LabelPort)
	}
	for p := range ports {
		return p, ""
	}
	return 0, ""
}

// addressOf is where a container is reached from the guest: its address on the first of its
// networks, by name, or the guest's loopback for one on the guest's own network.
func addressOf(c Listed) string {
	if c.HostConfig.NetworkMode == "host" {
		return "127.0.0.1"
	}
	var nets []string
	for n, s := range c.NetworkSettings.Networks {
		if s.IPAddress != "" {
			nets = append(nets, n)
		}
	}
	if len(nets) == 0 {
		return ""
	}
	sort.Strings(nets)
	return c.NetworkSettings.Networks[nets[0]].IPAddress
}

// putNames writes the table where it changed.
func putNames(ctx context.Context, x Executor, t routes.Table) error {
	raw, err := t.Marshal()
	if err != nil {
		return err
	}
	if was, err := x.ReadFile(NamesPath); err == nil && bytes.Equal(was, raw) {
		return nil
	}
	return appdir.Write(ctx, x, NamesPath, raw, "", "0644")
}

func removeNames(x Executor) {
	ctx, cancel := context.WithTimeout(context.Background(), stopBudget)
	defer cancel()
	if out, err := x.Run(ctx, "rm", "-f", NamesPath); err != nil {
		log.Printf("docker: remove %s: %v: %s", NamesPath, err, strings.TrimSpace(string(out)))
	}
}

// flockName is the flock's name, "" while it has none, which names nothing (routes.HostNames).
func flockName(x Executor) string {
	raw, err := x.ReadFile(flockEnv)
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), "FLOCK_NAME="); ok {
			return strings.Trim(strings.TrimSpace(v), `"`)
		}
	}
	return ""
}

// healthPath is Arcane's own health answer, the entry's healthPath: what the probe of an app with
// no health of its own would ask (agent/apps), asked here beside the follower.
const healthPath = "/api/health"

// Answers says Arcane answers its health on the guest's loopback at port.
func Answers(ctx context.Context, port int) bool {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d%s", port, healthPath), nil)
	if err != nil {
		return false
	}
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}
