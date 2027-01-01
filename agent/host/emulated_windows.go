package host

import (
	"context"

	"briard.io/agent/platform"
	"briard.io/agent/reportcard"
	"briard.io/shared/notify"
)

// tellEmulated asks qemu what runs the guest and asserts both alerts. Once per start of the agent is
// enough: what Windows can run changes only with a restart of Windows. No answer says nothing.
func tellEmulated(ctx context.Context, g *platform.Guest, n notify.Notifier, logf func(string, ...any)) {
	accel, err := g.Accelerator(ctx)
	if err != nil {
		return // logAcceleration has said so
	}
	installed, runs := reportcard.Hypervisor()
	for _, a := range emulatedAlerts(accel == platform.AccelTCG, installed && !runs) {
		fireAlert(ctx, n, logf, a)
	}
}
