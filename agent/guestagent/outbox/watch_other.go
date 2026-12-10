//go:build !linux

package outbox

import (
	"context"
	"errors"
)

// Watch has nothing to watch with off Linux, where no guest runs.
func Watch(ctx context.Context, dir string, ring func()) error {
	return errors.New("outbox: no watch on this system")
}
