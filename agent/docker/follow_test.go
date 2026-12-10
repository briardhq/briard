package docker

import (
	"strings"
	"testing"

	"briard.io/shared/routes"
)

// listed is a running container as the engine lists it: on one network, exposing ports.
func listed(name string, labels map[string]string, ip string, ports ...int) Listed {
	c := Listed{Names: []string{"/" + name}, Labels: labels}
	c.HostConfig.NetworkMode = "bridge"
	c.NetworkSettings.Networks = map[string]struct {
		IPAddress string `json:"IPAddress"`
	}{"bridge": {IPAddress: ip}}
	for _, p := range ports {
		c.Ports = append(c.Ports, ListedPort{PrivatePort: p, Type: "tcp"}, ListedPort{PrivatePort: p, Type: "tcp"})
	}
	return c
}

// A container that asks for a name gets the names an app would, reached at its own address on
// the port it says or the one it exposes; one that cannot be named is left out, saying why, and
// a name two containers ask for is the first's by container name.
func TestNames(t *testing.T) {
	host := listed("proxy", map[string]string{LabelName: "web", LabelPort: "8080"}, "")
	host.HostConfig.NetworkMode = "host"
	host.NetworkSettings.Networks = nil
	t0, left := Names("brave-elf", []Listed{
		listed("site-caddy-1", map[string]string{LabelName: "site"}, "172.18.0.2", 80),
		listed("a-site", map[string]string{LabelName: "site"}, "172.18.0.3", 80),
		listed("db", map[string]string{LabelName: "db"}, "172.18.0.4", 5432, 8080),
		listed("odd", map[string]string{LabelName: "Odd_Name"}, "172.18.0.5", 80),
		listed("noport", map[string]string{LabelName: "noport", LabelPort: "http"}, "172.18.0.6", 80),
		listed("joined", map[string]string{LabelName: "joined"}, "", 80),
		listed("long", map[string]string{LabelName: strings.Repeat("a", 50)}, "172.18.0.7", 80),
		host,
	})
	want := []routes.App{
		{Name: "site", Hosts: routes.HostNames("brave-elf", "site"), Address: "172.18.0.3",
			Routes: []routes.Route{{Listen: routes.ListenName, To: "http://:80"}}},
		{Name: "web", Hosts: routes.HostNames("brave-elf", "web"), Address: "127.0.0.1",
			Routes: []routes.Route{{Listen: routes.ListenName, To: "http://:8080"}}},
	}
	if len(t0.Apps) != len(want) {
		t.Fatalf("named %+v, want %+v", t0.Apps, want)
	}
	for i := range want {
		g, w := t0.Apps[i], want[i]
		if g.Name != w.Name || strings.Join(g.Hosts, " ") != strings.Join(w.Hosts, " ") || g.Address != w.Address || g.Routes[0] != w.Routes[0] {
			t.Errorf("entry %d = %+v, want %+v", i, g, w)
		}
	}
	for _, who := range []string{"site-caddy-1", "db", "odd", "noport", "joined", "long"} {
		if !strings.Contains(strings.Join(left, "\n"), who+":") {
			t.Errorf("%s is not said to be left out: %q", who, left)
		}
	}
	// What the reverse proxy reads: a table that parses.
	raw, err := t0.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := routes.Parse(raw); err != nil {
		t.Errorf("the names do not parse as a table: %v", err)
	}
	// A flock with no name yet names nothing, and still writes a table that parses.
	none, _ := Names("", []Listed{listed("x", map[string]string{LabelName: "x"}, "172.18.0.9", 80)})
	if len(none.Apps) != 1 || len(none.Apps[0].Hosts) != 0 {
		t.Errorf("with no flock name = %+v, want the entry with no hosts", none.Apps)
	}
}
