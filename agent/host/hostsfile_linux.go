package host

import (
	"context"
	"errors"
	"os/exec"
	"slices"
	"strings"
)

// hostsPath is the hosts file.
func hostsPath() string { return "/etc/hosts" }

// resolveHere is the IPv4 addresses this machine's own resolver finds for name, none when it finds
// no such name. getent, because the static agent's resolver reads the hosts file and DNS itself and
// knows none of the system's other sources, mDNS among them.
func resolveHere(ctx context.Context, name string) ([]string, error) {
	out, err := exec.CommandContext(ctx, "getent", "ahostsv4", name).Output()
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 2 {
		return nil, nil // no such name
	}
	if err != nil {
		return nil, err
	}
	var ips []string
	for _, l := range strings.Split(string(out), "\n") {
		if f := strings.Fields(l); len(f) > 0 && !slices.Contains(ips, f[0]) {
			ips = append(ips, f[0])
		}
	}
	return ips, nil
}
