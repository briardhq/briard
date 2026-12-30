package host

import (
	"context"
	"os/exec"

	"briard.io/agent/selfupdate"
)

// updateLog is what the last update runs said, in their unit's own journal.
func updateLog(ctx context.Context) string {
	out, _ := exec.CommandContext(ctx, "journalctl", "-u", selfupdate.DefaultUpdateUnit, "--no-pager", "-o", "short-iso", "-n", "300").CombinedOutput()
	return string(out)
}
