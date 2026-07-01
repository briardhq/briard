package drbd

import (
	"fmt"
	"strings"
)

// Peer is one node's placement in a DRBD resource. Address is "ip:port" on the
// private replication subnet (DESIGN §3); Disk is the backing device, or empty
// for a diskless witness (DESIGN §2 quorum tiebreaker).
type Peer struct {
	Name    string
	NodeID  int
	Address string
	Disk    string
}

// Resource describes a single-volume DRBD 9 resource. The safety options are
// fixed, not configurable — they are the mandatory arbiter config (DESIGN §2):
// quorum majority, on-no-quorum=io-error, force-secondary on outdated primary,
// no auto-promote (drbd-reactor promotes). This is the production form of what
// test-harness/lib.nix bakes for the nixosTests.
type Resource struct {
	Name   string // e.g. "r0"
	Device string // e.g. "/dev/drbd0"
	Peers  []Peer
}

// Config renders the resource as a drbd.d/<name>.res file.
func (r Resource) Config() string {
	var b strings.Builder
	fmt.Fprintf(&b, "resource %s {\n", r.Name)
	b.WriteString("\tnet {\n\t\tprotocol C;\n\t}\n")
	b.WriteString("\toptions {\n")
	b.WriteString("\t\tauto-promote no;\n")
	b.WriteString("\t\tquorum majority;\n")
	b.WriteString("\t\ton-no-quorum io-error;\n")
	b.WriteString("\t\ton-suspended-primary-outdated force-secondary;\n")
	b.WriteString("\t}\n")
	hosts := make([]string, len(r.Peers))
	for i, p := range r.Peers {
		hosts[i] = p.Name
		fmt.Fprintf(&b, "\ton %s {\n", p.Name)
		fmt.Fprintf(&b, "\t\tnode-id %d;\n", p.NodeID)
		fmt.Fprintf(&b, "\t\taddress %s;\n", p.Address)
		b.WriteString("\t\tvolume 0 {\n")
		fmt.Fprintf(&b, "\t\t\tdevice %s;\n", r.Device)
		if p.Disk == "" {
			b.WriteString("\t\t\tdisk none;\n")
		} else {
			fmt.Fprintf(&b, "\t\t\tdisk %s;\n", p.Disk)
			b.WriteString("\t\t\tmeta-disk internal;\n")
		}
		b.WriteString("\t\t}\n")
		b.WriteString("\t}\n")
	}
	fmt.Fprintf(&b, "\tconnection-mesh {\n\t\thosts %s;\n\t}\n", strings.Join(hosts, " "))
	b.WriteString("}\n")
	return b.String()
}

// ReactorConfig renders the drbd-reactor promoter snippet: the ordered unit that
// runs on the primary only, in start order (reverse on demote). drbd-reactor —
// not this code — drives that lifecycle (DESIGN §2). start lists the systemd
// units in the order they must come up (workload → VIP; DESIGN §2, §9.1).
func ReactorConfig(resource string, start []string) string {
	quoted := make([]string, len(start))
	for i, u := range start {
		quoted[i] = fmt.Sprintf("%q", u)
	}
	return fmt.Sprintf(
		"[[promoter]]\n[promoter.resources.%s]\nstart = [ %s ]\n",
		resource, strings.Join(quoted, ", "),
	)
}
