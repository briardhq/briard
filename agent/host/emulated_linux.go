package host

import (
	"context"

	"briard.io/agent/platform"
	"briard.io/shared/notify"
)

// tellEmulated is for Windows alone (emulated_windows.go); here the log says it (logAcceleration).
func tellEmulated(context.Context, *platform.Guest, notify.Notifier, func(string, ...any)) {}
