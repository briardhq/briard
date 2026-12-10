package guestagent

import (
	"context"

	"briard.io/agent/apps"
)

// RunAppHook runs one of an app's own hooks (apps.RunStarting and its kind) for the unit's hook of
// that name, with the image's tools on PATH: the rendered line carries none.
func RunAppHook(ctx context.Context, x Executor, app string, hook func(context.Context, apps.Executor, string) (string, error)) (string, error) {
	ensureToolsOnPath()
	return hook(ctx, x, app)
}
