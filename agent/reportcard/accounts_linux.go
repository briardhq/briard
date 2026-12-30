package reportcard

import (
	"os"
	"strconv"
	"strings"
)

// localAccounts are the people's accounts on this machine: the uids a distribution gives them, and
// not nobody's.
func localAccounts() []string {
	b, _ := os.ReadFile("/etc/passwd")
	var out []string
	for line := range strings.Lines(string(b)) {
		f := strings.Split(line, ":")
		if len(f) < 3 {
			continue
		}
		if uid, err := strconv.Atoi(f[2]); err == nil && uid >= 1000 && uid < 60000 {
			out = append(out, f[0])
		}
	}
	return out
}
