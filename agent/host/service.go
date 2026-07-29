package host

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"briard.io/agent/drbd"
	"briard.io/agent/guestagent"
	"briard.io/agent/quadlet"
	"briard.io/agent/selfupdate"
	"briard.io/shared/api"
	"briard.io/shared/manifest"
	"briard.io/shared/model"
)

// Runtime service install (V3.16d). The host orchestrates; the guest is dumb hands.
//
// THE SHAPE, and why it is a maintenance bracket: since V3.15 a shipped node mounts, PROMOTES and
// serves the landing page with zero services, so by the time anyone installs one the resource is
// already Primary with drbd-reactor actively driving it. Installing means rewriting the promoter's
// start-list on a live promoted resource — which is an upgrade, from "empty service" to the
// current version, and belongs on the same rails as one rather than getting its own.
//
//	fetch+verify manifest -> render -> render units (this node) -> provision (Primary only)
//	  -> [ pause -> rewrite chain -> resume ] -> health-gate -> revert the chain on failure
//
// The bracket has more than one caller and no interlock (B.46). The interim guard is an
// assertion: refuse to start if the promoter is already paused, so an overlap fails loudly at the
// beginning instead of corrupting someone else's bracket from the middle. It cannot PREVENT the
// race — a pause can still land between the check and ours — and is not claimed to.

// serviceInstaller is the slice of the guest client an install drives. *guestagent.Client
// satisfies it; a fake drives the test. Narrow interface for DI, not a seam (AGENTS §4.6).
type serviceInstaller interface {
	Status(ctx context.Context, resource string) (model.QuorumState, error)
	ServiceRender(ctx context.Context, files map[string]string, stale []string) error
	ServiceProvision(ctx context.Context, dataDir string, subdirs []string, manifest string) error
	ServiceManifest(ctx context.Context) (string, error)
	ReactorActive(ctx context.Context) (bool, error)
	ReactorPause(ctx context.Context, snippet string) error
	ReactorResume(ctx context.Context, snippet string) error
	PayloadStart(ctx context.Context, unit string) error
	Adjust(ctx context.Context, req guestagent.ProvisionRequest) error
	PayloadHealth(ctx context.Context, url string) (bool, error)
}

// installBudget bounds the whole operation. Generous, because a first install legitimately pulls
// images; bounded, because a wedged install must not hold the bracket open forever — an
// unresumed promoter is a node that will not fail over.
const installBudget = 15 * time.Minute

// healthGate is how long the service gets to come up before the install is judged failed and the
// chain reverted. A container start plus an application's own boot; HA takes tens of seconds.
const healthGate = 5 * time.Minute

// applyServiceInstall installs the catalogued service named by the directive payload, returning
// the terminal outcome (announce-before-act, V2.3). Idempotent by construction: re-installing the
// same manifest re-renders identical units and reuses the existing subvolume, so a redelivered
// directive converges rather than duplicating.
func (cfg Config) applyServiceInstall(ctx context.Context, g serviceInstaller, d api.Directive, logf func(string, ...any)) api.DirectiveOutcome {
	failed := func(detail string) api.DirectiveOutcome {
		return api.DirectiveOutcome{ID: d.ID, State: api.OutcomeFailed, Detail: detail}
	}
	if d.Payload == "" {
		return failed("no service named")
	}
	ctx, cancel := context.WithTimeout(ctx, installBudget)
	defer cancel()

	m, raw, err := cfg.fetchManifest(ctx, d.Payload)
	if err != nil {
		logf("service install %s: %v", d.Payload, err)
		return failed(err.Error())
	}
	rendered, err := quadlet.Render(m)
	if err != nil {
		return failed(err.Error())
	}

	// B.46 interim. Checked BEFORE anything is written, so a refusal leaves the node untouched.
	active, err := g.ReactorActive(ctx)
	if err != nil {
		return failed(fmt.Sprintf("could not read promoter state: %v", err))
	}
	if !active {
		return failed("the promoter is already paused — another maintenance operation is in progress")
	}

	// Units are node-local (/run), so this node renders its own. A multi-node home has the
	// directive delivered to EVERY node, and each renders locally — that is what lets a survivor
	// start the pod. The volume holds the manifest as the identity they all render from.
	if err := g.ServiceRender(ctx, rendered.Files, nil); err != nil {
		return failed(fmt.Sprintf("render units: %v", err))
	}

	// WARM THE IMAGES, synchronously, here. The .image units are WantedBy=multi-user.target —
	// boot-time — so a service installed AFTER boot would never have them run, and the
	// containers' Pull=never would then fail the whole chain at promotion. Install time is also
	// the right moment on its own terms: it is where a human is watching and the CLI can report
	// the failure, whereas the failover path must never pull (DESIGN §8.5). The boot-time unit
	// stays what it is — a RE-warm on subsequent boots, not the primary fetch.
	//
	// This is also the one point where an offline node legitimately fails: `briard service
	// install` needs the network, while running an installed service never does.
	for _, u := range rendered.ImageUnits {
		if err := g.PayloadStart(ctx, u); err != nil {
			return failed(fmt.Sprintf("warm image (%s): %v", u, err))
		}
	}

	// The subvolume and the manifest live on the replicated volume, which only the Primary has
	// mounted. A secondary legitimately stops here: it has its units and will get the data by
	// replication.
	qs, err := g.Status(ctx, cfg.Resource.Name)
	if err != nil {
		return failed(fmt.Sprintf("read node status: %v", err))
	}
	if !qs.Primary {
		logf("service install %s: units rendered; not Primary, so no provisioning here", m.Name)
		return api.DirectiveOutcome{ID: d.ID, State: api.OutcomeDone, Detail: "units rendered (secondary)"}
	}
	if err := g.ServiceProvision(ctx, quadlet.DataRoot(m.Name), quadlet.Subdirs(m), string(raw)); err != nil {
		return failed(fmt.Sprintf("provision storage: %v", err))
	}

	// The bracket. Everything past here must restore the promoter, hence the explicit revert on
	// each failure path rather than a defer that would also fire on success.
	previous := cfg.Promoter
	next := promoterUnits(rendered.Units)
	if err := cfg.swapChain(ctx, g, next, logf); err != nil {
		return failed(fmt.Sprintf("install %s: %v", m.Name, err))
	}
	logf("service install %s: promoter chain now %v; waiting for health", m.Name, next)

	if err := cfg.awaitHealthy(ctx, g); err != nil {
		logf("service install %s failed its health gate (%v); reverting the chain", m.Name, err)
		// The revert gets a DETACHED context. The health gate's most likely failure is the budget
		// expiring, and a revert inheriting that dead context cannot pause, rewrite or resume —
		// so the node would be left mid-bracket precisely when the install went wrong. This is
		// B.13's lesson (the upgrade deadline closing the channel and breaking rollback) in a
		// second place: the undo path must never share a deadline with the thing it undoes.
		rctx, rcancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
		defer rcancel()
		if rerr := cfg.swapChain(rctx, g, previous, logf); rerr != nil {
			// Both the install AND its revert failed: the node is left with a chain naming a
			// service that did not come up. Say so plainly — this is the state that needs a human.
			return failed(fmt.Sprintf("%v; AND the revert failed: %v", err, rerr))
		}
		return api.DirectiveOutcome{ID: d.ID, State: api.OutcomeRolledBack, Detail: err.Error()}
	}
	// Record the manifest NODE-LOCALLY as well as on the volume. Both copies are needed and they
	// do different jobs: the volume's is the replicated identity (what the service IS), while
	// this one is what lets the agent rebuild the promoter chain at BRING-UP — before promotion,
	// when the volume is not yet mounted and the replicated copy is therefore unreadable. Without
	// it, an agent restart would re-derive the chain from the environment, silently dropping the
	// installed service back out of it. Same pattern, and the same reason, as AssignmentCache.
	if err := cfg.cacheService(raw); err != nil {
		// Not fatal: the service IS installed and serving. Say so loudly though — the node will
		// lose it from the chain on the next agent restart.
		logf("service install %s: WARNING: could not cache the manifest (%v); an agent restart will drop it from the promoter chain", m.Name, err)
	}
	logf("service install %s: healthy, serving", m.Name)
	return api.DirectiveOutcome{ID: d.ID, State: api.OutcomeDone}
}

// cacheService writes the manifest to the node-local cache. Written only after the health gate
// passes, so a failed install is never the thing a restart converges to.
func (cfg Config) cacheService(raw []byte) error {
	if cfg.ServiceCache == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(cfg.ServiceCache), 0o700); err != nil {
		return err
	}
	return os.WriteFile(cfg.ServiceCache, raw, 0o600)
}

// installedService reads the node-local manifest cache and returns the service spec + promoter
// chain it implies. Called at bring-up so a restarted agent rebuilds the chain it had, rather
// than reverting to whatever the environment describes.
//
// Every failure is a soft "nothing installed": a cache that is absent (the shipped zero-service
// node), unreadable, or no longer valid must leave the node bringing up empty rather than
// refusing to start. A node that will not boot is worse than a node that lost its service.
func (cfg Config) installedService(logf func(string, ...any)) (model.ServiceSpec, []string, bool) {
	if cfg.ServiceCache == "" {
		return model.ServiceSpec{}, nil, false
	}
	raw, err := os.ReadFile(cfg.ServiceCache)
	if err != nil {
		return model.ServiceSpec{}, nil, false // absent = nothing installed, the shipped state
	}
	m, _, err := manifest.Parse(raw)
	if err != nil {
		logf("installed-service cache at %s is unusable (%v); bringing up with no service", cfg.ServiceCache, err)
		return model.ServiceSpec{}, nil, false
	}
	rendered, err := quadlet.Render(m)
	if err != nil {
		logf("installed-service cache at %s does not render (%v); bringing up with no service", cfg.ServiceCache, err)
		return model.ServiceSpec{}, nil, false
	}
	primary := m.Primary()
	spec := model.ServiceSpec{
		Name:    m.Name,
		Image:   primary.Image,
		DataDir: quadlet.DataRoot(m.Name),
		Units:   rendered.Units,
		Unit:    "briard-" + m.Name + "-" + primary.Name + ".service",
	}
	return spec, promoterUnits(rendered.Units), true
}

// swapChain rewrites the promoter start-list inside the M3.4 bracket.
//
// Adjust is reused rather than a new verb, but note it writes the .res file UNCONDITIONALLY — so
// the full resource config must be passed, not just the reactor snippet, or the resource
// definition is truncated. `drbdadm adjust` against an unchanged .res is a no-op, so passing it
// costs nothing and omitting it would be catastrophic.
func (cfg Config) swapChain(ctx context.Context, g serviceInstaller, chain []string, logf func(string, ...any)) error {
	if err := g.ReactorPause(ctx, cfg.ReactorSnippet); err != nil {
		return fmt.Errorf("pause promoter: %w", err)
	}
	req := guestagent.ProvisionRequest{
		Resource:      cfg.Resource.Name,
		ResConfig:     cfg.Resource.Config(),
		ReactorConfig: drbd.ReactorConfig(cfg.Resource.Name, chain),
	}
	if err := g.Adjust(ctx, req); err != nil {
		// Resume regardless: leaving the promoter down is worse than a failed rewrite, because a
		// paused promoter is a node that will not fail over.
		if rerr := g.ReactorResume(ctx, cfg.ReactorSnippet); rerr != nil {
			logf("service install: promoter left PAUSED after a failed rewrite: %v", rerr)
		}
		return fmt.Errorf("rewrite promoter chain: %w", err)
	}
	if err := g.ReactorResume(ctx, cfg.ReactorSnippet); err != nil {
		return fmt.Errorf("resume promoter: %w", err)
	}
	return nil
}

// awaitHealthy polls the front door until the node reports healthy. The probe is the same one the
// observe loop uses — the VIP's /healthz, which forwards to the service — so "installed" means
// the same thing as "healthy" everywhere else rather than a second definition.
func (cfg Config) awaitHealthy(ctx context.Context, g serviceInstaller) error {
	if cfg.HealthURL == "" {
		return nil // a node with no probe (witness) has nothing to gate on
	}
	deadline := time.Now().Add(healthGate)
	for {
		ok, err := g.PayloadHealth(ctx, cfg.HealthURL)
		if err == nil && ok {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("service did not become healthy within %s", healthGate)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(5 * time.Second):
		}
	}
}

// fetchManifest pulls the named service's signed manifest from the catalog and returns it with
// the exact bytes that were signed — the bytes are what gets recorded on the volume, because the
// content hash of THOSE is the service identity (V3.16c).
func (cfg Config) fetchManifest(ctx context.Context, name string) (manifest.Manifest, []byte, error) {
	kr, err := selfupdate.NewKeyring(cfg.UpdateKeyring)
	if err != nil {
		return manifest.Manifest{}, nil, fmt.Errorf("release keyring: %w", err)
	}
	cat := &manifest.Catalog{BaseURL: cfg.CatalogURL, Verifier: kr}
	m, _, raw, err := cat.Fetch(ctx, name)
	return m, raw, err
}
