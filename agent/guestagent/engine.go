package guestagent

import (
	"context"
	"fmt"
	"os"
	"time"

	"briard.io/agent/docker"
	"briard.io/agent/guestagent/outbox"
)

// A container engine's hooks, which its rendered unit runs (agent/quadlet): its config before
// it starts, the reconcile after it, and its record at a clean stop, while it still runs.
// Docker's is the one engine (agent/docker); another app named here is refused.

// engineStopBudget bounds the record at a stop: a read of the engine's images and containers,
// and the stop waits on it.
const engineStopBudget = 30 * time.Second

func engineApp(app string) error {
	if app != docker.Name {
		return fmt.Errorf("%s runs no container engine", app)
	}
	return nil
}

// EngineStarting writes the engine's config before its start, and says whether it holds the
// engine's own start of its containers for a reconcile.
func EngineStarting(ctx context.Context, x Executor, app string) (bool, error) {
	ensureToolsOnPath()
	if err := engineApp(app); err != nil {
		return false, err
	}
	return docker.Starting(ctx, x)
}

// EngineReconcileDue says whether a reconcile is due, which the hook after the engine's start
// then runs in the background.
func EngineReconcileDue(app string, x Executor) (bool, error) {
	if err := engineApp(app); err != nil {
		return false, err
	}
	return docker.Due(x)
}

// EngineReconcile runs the reconcile in line, within its budget, raising what did not come back
// through the outbox, for the host to deliver. The guest's name is the machine's: the host sets
// it at every bring-up.
func EngineReconcile(ctx context.Context, x Executor, app string) (docker.Report, error) {
	ensureToolsOnPath()
	if err := engineApp(app); err != nil {
		return docker.Report{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, docker.ReconcileBudget)
	defer cancel()
	return docker.Reconcile(ctx, x, func(down []string) error {
		node, err := os.Hostname()
		if err != nil {
			return err
		}
		return outbox.Put(outboxDir, outbox.KindAlert, docker.Alert(node, down))
	})
}

// EngineStopping records what the engine runs, before it stops.
func EngineStopping(ctx context.Context, x Executor, app string) (string, error) {
	ensureToolsOnPath()
	if err := engineApp(app); err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, engineStopBudget)
	defer cancel()
	return docker.WriteRecord(ctx, x)
}
