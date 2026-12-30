package reportcard

import (
	"os"
	"strings"

	"golang.org/x/sys/unix"
)

// OSName is the machine's system in one line, as a failure report names it: the distribution in its
// own words and the kernel. "" for whatever half cannot be read.
func OSName() string {
	b, err := os.ReadFile("/etc/os-release")
	if err != nil {
		b, _ = os.ReadFile("/usr/lib/os-release")
	}
	kernel := ""
	var u unix.Utsname
	if unix.Uname(&u) == nil {
		kernel = unix.ByteSliceToString(u.Release[:])
	}
	return osName(string(b), kernel)
}

func osName(osRelease, kernel string) string {
	fields := map[string]string{}
	for line := range strings.Lines(osRelease) {
		if k, v, ok := strings.Cut(strings.TrimSpace(line), "="); ok {
			fields[k] = strings.Trim(v, `"'`)
		}
	}
	name := fields["PRETTY_NAME"]
	if name == "" {
		name = strings.TrimSpace(fields["NAME"] + " " + fields["VERSION_ID"])
	}
	if name == "" {
		name = "Linux"
	}
	if kernel != "" {
		name += ", kernel " + kernel
	}
	return name
}
