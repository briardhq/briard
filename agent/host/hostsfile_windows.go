package host

import (
	"context"
	"errors"
	"net"
	"path/filepath"

	"golang.org/x/sys/windows"
)

// hostsPath is the hosts file.
func hostsPath() string {
	dir, err := windows.GetSystemDirectory()
	if err != nil {
		dir = `C:\Windows\System32`
	}
	return filepath.Join(dir, "drivers", "etc", "hosts")
}

// resolveHere is the IPv4 addresses this machine's own resolver finds for name, none when it finds
// no such name.
func resolveHere(ctx context.Context, name string) ([]string, error) {
	ips, err := net.DefaultResolver.LookupIP(ctx, "ip4", name)
	var dns *net.DNSError
	if errors.As(err, &dns) && dns.IsNotFound {
		return nil, nil
	}
	out := make([]string, 0, len(ips))
	for _, ip := range ips {
		out = append(out, ip.String())
	}
	return out, err
}
