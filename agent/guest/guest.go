package guest

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"path"
	"strconv"
	"time"

	"briard.io/agent/guestagent"
	"briard.io/shared/model"
)

// GuestManager is the host↔guest boundary and the upgrade/rollback mechanism.
// The guest is the VM that carries the payload; this seam starts/stops/
// health-checks it, snapshots/restores its data, and switches its code (the NixOS
// system closure) — the {code+data} rollback unit (DESIGN §7.4). ("unit" here is
// the systemd/rollback sense, not the guest.)
//
// Scope is asymmetric on purpose (§7.4): payload lifecycle, health and data
// snapshot/restore are per-service (contain the data blast radius); the code half
// (SystemPath/Switch) is whole-VM. So Snapshot/Restore move only data, and it is
// the payload upgrade sequence (Manager.UpgradePayload) that moves image and data
// back together on a failed health-gate. The OS upgrade moves neither: it is a
// property of the node, and it leaves the workload alone ([B.59], V3.17c2-v).
type GuestManager interface {
	Start(ctx context.Context, spec model.ServiceSpec) error
	Stop(ctx context.Context, spec model.ServiceSpec) error
	Health(ctx context.Context, spec model.ServiceSpec) (Health, error)
	Snapshot(ctx context.Context, spec model.ServiceSpec) (SnapshotRef, error)
	Restore(ctx context.Context, ref SnapshotRef) error
	SystemPath(ctx context.Context) (string, error)   // current code identity (closure store path)
	Switch(ctx context.Context, closure string) error // switch the whole-VM system closure
}

// Health is the guest's health-gate signal.
type Health struct {
	Running bool // the payload unit is active
	Ready   bool // passed its /healthz
}

// ReadinessAssessor is an optional *differential* health signal layered above the
// HTTP-200 liveness floor (DESIGN §7.4, the S1 gate). The floor answers "is the payload
// answering?"; an assessor answers "did the upgrade break something that worked before?"
// — service-specific (HA config-entry state, V3.2c), so it stays behind this seam and
// the generic Manager keeps no service knowledge. nil = the floor alone (v0/dummy/
// non-HA payloads are unaffected).
//
// The Manager captures a Baseline before quiesce (old payload still serving), then after
// the floor reports ready calls Assess to settle and judge the post-upgrade signal. A
// Rollback verdict trips the {code+data} rollback; Hold keeps the upgrade but surfaces
// it (freeze/notify delivery is V3.5 — until then Hold leans on the rollback window +
// user-as-sensor); Pass keeps it silently. A failure to capture or assess degrades to
// the floor alone — S1 never blocks or reverts an upgrade because its own telemetry
// failed (the safe direction).
type ReadinessAssessor interface {
	// Baseline captures the pre-upgrade steady-state signal, returning an opaque token
	// handed back to Assess. Called while the old payload still serves.
	Baseline(ctx context.Context) (Baseline, error)
	// Assess settles the post-upgrade signal and judges it against base. Called only
	// after the liveness floor reports ready.
	Assess(ctx context.Context, base Baseline) (Verdict, string, error)
}

// Baseline is an assessor's opaque pre-upgrade sample, carried from Baseline to Assess.
type Baseline any

// Verdict is a ReadinessAssessor's decision, mapped from the service-specific gate (e.g.
// entrygate.Verdict) so the Manager stays service-agnostic.
type Verdict string

const (
	VerdictPass     Verdict = "pass"
	VerdictHold     Verdict = "hold"
	VerdictRollback Verdict = "rollback"
)

// SnapshotRef identifies a pre-upgrade {data} snapshot, self-contained so the
// upgrade sequence can restore it without re-deriving. Per-service (one subvolume,
// never the whole volume — §7.4) and pinned to the system closure it was taken
// under. System is the closure store path (node-independent), never a generation
// number (a per-node counter, meaningless on a peer — §7.4 identity).
type SnapshotRef struct {
	Service   string // ServiceSpec.Name
	DataDir   string // the live subvolume this snapshot restores over
	Subvolume string // the RO snapshot subvolume path in the guest
	System    string // system closure store path at snapshot time (the code↔data pin)
	Image     string // payload OCI image ref at snapshot time (the per-service pin, §7.7)
}

// control is the guest-side surface Manager drives — satisfied by *guestagent.Client
// (asserted below), faked in tests.
type control interface {
	PayloadStart(ctx context.Context, unit string) error
	PayloadStop(ctx context.Context, unit string) error
	PayloadActive(ctx context.Context, unit string) (bool, error)
	PayloadHealth(ctx context.Context, url string) (bool, error)
	Snapshot(ctx context.Context, dataDir, dest string) error
	Restore(ctx context.Context, dataDir, src string) error
	GCSnapshots(ctx context.Context, dir, prefix string, keep int) error
	SystemPath(ctx context.Context) (string, error)
	Stage(ctx context.Context, closure string, src guestagent.StageSource) error
	Components(ctx context.Context, closure string) (guestagent.SystemComponents, error)
	Switch(ctx context.Context, closure string) error
	StageBoot(ctx context.Context, closure string) error
	CollectGarbage(ctx context.Context) error
	PayloadPin(ctx context.Context, ref string) error
	WriteCert(ctx context.Context, cert, key string) error
	ReactorPause(ctx context.Context, snippet string) error
	ReactorResume(ctx context.Context, snippet string) error
	Cluster(ctx context.Context, resource string) (model.Cluster, error)
}

var _ control = (*guestagent.Client)(nil)

// Config carries Manager policy not derivable from a ServiceSpec.
type Config struct {
	// HealthURL is probed for readiness (the payload's /healthz, reached at its VIP).
	HealthURL string
	// Resource is the DRBD resource this node serves — what OSReady reads its own role and
	// disk state from ([B.68]). Empty means the OS gate has no cluster to consult, which it
	// treats as "nothing node-local to certify" rather than as a failure.
	Resource string
	// Diskless says this node is CONFIGURED as a witness rather than an anchor — the
	// declared intent OSReady measures the observed disk against ([B.69]). It is deliberately
	// config and not observation: "should this node have storage" is exactly the question the
	// observed state cannot answer once the storage has gone missing.
	Diskless bool
	// HTTPClient probes HealthURL; nil defaults to a short-timeout client.
	HTTPClient *http.Client
	// gateInterval is how often Upgrade re-checks health while waiting for ready;
	// the caller bounds the total wait via the Upgrade context. Zero defaults.
	gateInterval time.Duration
	// healthPollTimeout bounds each individual health poll in awaitReady. The poll runs
	// on a context *detached* from the upgrade deadline (B.13) so that deadline can never
	// fire inside a control-channel call and close the channel mid-call — which would
	// break the rollback that reuses it. This caps the detached poll so a wedged guest
	// can't stall it. Zero defaults.
	healthPollTimeout time.Duration
	// ReactorSnippet enables promoter-coordinated quiesce (M3.4): the payload is
	// drbd-reactor-managed, so Upgrade pauses the promoter for this snippet around the
	// swap and resumes after. Quiesce is a surgical stop (ignore-dependencies), so the
	// VIP/data stay up and no target re-raise is needed. Empty = no promoter
	// coordination (unit tests / non-promoter payloads). DESIGN §7.4 (quiesce note).
	ReactorSnippet string
	// ReadinessAssessor, if set, layers the differential S1 health-gate above the
	// HTTP-200 floor (§7.4): Upgrade/UpgradePayload capture its Baseline before quiesce
	// and consult its verdict after the floor passes. nil = floor-only (the default).
	ReadinessAssessor ReadinessAssessor
	// Logf, if set, receives one line per upgrade step (progress/observability).
	Logf func(format string, args ...any)
	// SnapshotRetention bounds accumulating pre-upgrade snapshots (V1.2b): after a
	// successful upgrade, keep this many most-recent snapshots per service and prune the
	// rest. 0 = no GC (unbounded, the pre-V1.2b behaviour).
	SnapshotRetention int
	// RollbackTimeout bounds recovery (B.9). Rollback runs on a detached context (a
	// tripped upgrade deadline must not cancel recovery — M3.2), so it was unbounded: a
	// wedged guest hung recovery forever, silently. This caps it, so a stuck rollback
	// returns a deadline error the caller can escalate (the notifier, V1.3) instead of
	// hanging. Zero defaults; the detached context still means the upgrade deadline
	// itself never shortens recovery.
	RollbackTimeout time.Duration
	// idFn generates the per-snapshot id; nil defaults to a timestamp.
	idFn func() string
}

// Manager is the real GuestManager: it maps the seam onto guest control-channel
// verbs (guestagent) plus a host-side readiness probe.
type Manager struct {
	ctl control
	cfg Config
}

// NewManager wires a Manager to the guest control channel.
func NewManager(ctl control, cfg Config) *Manager {
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{Timeout: 5 * time.Second}
	}
	if cfg.gateInterval == 0 {
		cfg.gateInterval = 2 * time.Second
	}
	if cfg.healthPollTimeout == 0 {
		cfg.healthPollTimeout = 15 * time.Second // B.13: bound each detached health poll (> the 5s probe)
	}
	if cfg.Logf == nil {
		cfg.Logf = func(string, ...any) {}
	}
	if cfg.idFn == nil {
		cfg.idFn = func() string { return strconv.FormatInt(time.Now().UnixNano(), 10) }
	}
	if cfg.RollbackTimeout == 0 {
		cfg.RollbackTimeout = 5 * time.Minute // B.9: bound recovery so a wedged guest can't hang it forever
	}
	return &Manager{ctl: ctl, cfg: cfg}
}

// unitOf is the systemd unit that answers "is this service up?".
//
// A runtime-installed service (V3.16d) names it explicitly, because its units come from the
// quadlet renderer and there are several — the SERVING container is the one whose state is the
// service's state. An empty Unit means the baked slot, whose unit has always been derived from
// the name, so nothing on the pre-V3.16 path changes.
func unitOf(spec model.ServiceSpec) string {
	if spec.Unit != "" {
		return spec.Unit
	}
	return "podman-" + spec.Name + ".service"
}

// hasService reports whether this node runs a workload at all. ZERO SERVICES IS THE SHIPPED
// STATE (V3.15) -- a fresh node serves the front door's own landing page and nothing else --
// so every payload-shaped step in an upgrade has to be a no-op there rather than an error.
//
// It exists because the opposite assumption was left behind (B.57): unitOf on an empty spec
// yields the nonexistent `podman-.service`, and asking systemd about it answered "inactive",
// which the health gate read as "not ready" forever. The node was simultaneously reporting
// Healthy: true to the cloud (cfg.snapshot probes the front door and takes its answer, with
// no such conjunct) and refusing every OS upgrade to itself.
func hasService(spec model.ServiceSpec) bool { return spec.Name != "" || spec.Unit != "" }

func (m *Manager) Start(ctx context.Context, spec model.ServiceSpec) error {
	if !hasService(spec) {
		return nil // nothing to raise; the front door rides briard-vip, not this call
	}
	return m.ctl.PayloadStart(ctx, unitOf(spec))
}

func (m *Manager) Stop(ctx context.Context, spec model.ServiceSpec) error {
	if !hasService(spec) {
		return nil // nothing to quiesce
	}
	return m.ctl.PayloadStop(ctx, unitOf(spec))
}

// Health is the upgrade gate's floor. With a service it means what it always did: the payload
// unit is active AND the probe passes. With NO service the probe alone decides, because the
// front door answers /healthz itself in that state -- 200, "no service installed" -- which is
// exactly what reverse-proxy was widened to do (V3.15) so that "a node with nothing installed
// is ready, not sick". Running is vacuously true there: there is no payload that could be down.
func (m *Manager) Health(ctx context.Context, spec model.ServiceSpec) (Health, error) {
	if !hasService(spec) {
		return Health{Running: true, Ready: m.cfg.HealthURL != "" && m.probeReady(ctx)}, nil
	}
	running, err := m.ctl.PayloadActive(ctx, unitOf(spec))
	if err != nil {
		return Health{}, err
	}
	ready := running && m.cfg.HealthURL != "" && m.probeReady(ctx)
	return Health{Running: running, Ready: ready}, nil
}

func (m *Manager) SystemPath(ctx context.Context) (string, error) { return m.ctl.SystemPath(ctx) }

// WriteCert lands a renewed cert/key on the guest's DRBD volume (V1.6b): the terminator
// hot-reloads it, so a cloud-scheduled renewal applies with no restart, and it replicates
// so a failover serves the same cert.
func (m *Manager) WriteCert(ctx context.Context, cert, key string) error {
	return m.ctl.WriteCert(ctx, cert, key)
}

func (m *Manager) Switch(ctx context.Context, closure string) error {
	return m.ctl.Switch(ctx, closure)
}

// Stage pulls closure into the guest's store before anything needs it there (V3.17b,
// DESIGN §8.5). It is separate from Switch — rather than folded into it — because the two
// have opposite network contracts: staging is the one step that may fetch, and switching
// (like rollback, and like a promoting peer's converge) must work with no network at all.
// Keeping them apart is what lets every node hold the code warm and a failover stay local.
//
// src is the zero StageSource in production. Errors are the caller's to interpret: the
// upgrade path treats a stage failure as "do not proceed", which leaves the node running
// what it ran before — a refusal, not a rollback, since nothing was touched yet.
func (m *Manager) Stage(ctx context.Context, closure string, src guestagent.StageSource) error {
	return m.ctl.Stage(ctx, closure, src)
}

// StageBoot makes a staged closure BOOTABLE without making it the default (V3.17c2): it
// registers the closure in a `staging` system profile and reinstalls the bootloader from
// the *running* system, so grub gains an entry while its default entry does not move.
//
// This is the reboot path's counterpart to Switch, and the asymmetry is the safety: after
// StageBoot the disk still boots what it booted before, and which generation actually comes
// up is decided per-launch by the host (QEMUSpec.BootStaging). So the rollback is to not
// pass a flag, and nothing armed on disk can survive into a snapshot restore.
func (m *Manager) StageBoot(ctx context.Context, closure string) error {
	return m.ctl.StageBoot(ctx, closure)
}

// CollectGarbage drops old profile generations and collects the guest store (V3.17d).
//
// Its trigger is COMMIT -- the end of a health-green upgrade -- and that placement is the
// whole safety argument, not a scheduling preference (V3.17c2 phase C). An upgrade is the
// only thing that adds a closure, so collecting where one was just committed is exactly
// proportional; and because commit IS the bracket closing, "never inside a maintenance
// bracket" holds by construction. It also means a GC can never run while a rollback is
// possible: by the time it fires, the gate has passed and the way back is spent.
func (m *Manager) CollectGarbage(ctx context.Context) error {
	return m.ctl.CollectGarbage(ctx)
}

// Activation is how a staged generation must be brought into service (V3.17c1).
type Activation string

const (
	// ActivateSwitch: `switch-to-configuration switch`, in band, no downtime.
	ActivateSwitch Activation = "switch"
	// ActivateReboot: install as boot default and reboot. The guest keeps serving until
	// the reboot, so this is not "worse" -- it is a different, heavier shape, and on an HA
	// pair it is a failover rather than an outage.
	ActivateReboot Activation = "reboot"
)

// ActivationFor decides how a target must be activated by diffing it against the BOOTED
// generation, and returns the component names that forced a reboot (empty for a switch) so
// the decision explains itself in a log rather than being a bare verdict.
//
// The rule this implements is "commit to ONE method before activating, never
// switch-then-maybe-reboot" (§7 flow 3). A switch that discovers halfway through that it
// needed a boot has already replaced the running system's services; there is no honest
// rollback point left, and the health-gate would be judging a state that is neither
// generation. Deciding first means rollback robustness scales with the change: a cheap
// change gets an in-band switch-back, a kernel change gets a real prior boot.
//
// The reference is the BOOTED generation, not the current one: after a switch-only update
// they differ, and it is the booted kernel that is actually running. (Our own policy keeps
// them consistent -- a switch-only update never changes the kernel -- so today the two
// agree; comparing against booted is right for the reason, not just the result.)
//
// systemd counts. NixOS itself re-execs PID 1 rather than demanding a boot, and we are
// deliberately stricter: a re-exec'd init is a third state, neither generation as-booted,
// and the health-gate's verdict is only meaningful about a state we can return to.
func ActivationFor(booted, target guestagent.SystemComponents) (Activation, []string) {
	var reasons []string
	for _, d := range []struct {
		name          string
		before, after string
	}{
		{"kernel", booted.Kernel, target.Kernel},
		{"initrd", booted.Initrd, target.Initrd},
		{"kernel-modules", booted.KernelModules, target.KernelModules},
		{"systemd", booted.Systemd, target.Systemd},
		{"kernel-params", booted.KernelParams, target.KernelParams},
	} {
		if d.before != d.after {
			reasons = append(reasons, d.name)
		}
	}
	if len(reasons) > 0 {
		return ActivateReboot, reasons
	}
	return ActivateSwitch, nil
}

// ActivationMethod reads both sides over the control channel and applies ActivationFor:
// the target's components against the booted generation's.
func (m *Manager) ActivationMethod(ctx context.Context, target string) (Activation, []string, error) {
	booted, err := m.ctl.Components(ctx, "") // "" = the booted generation
	if err != nil {
		return "", nil, fmt.Errorf("read booted components: %w", err)
	}
	want, err := m.ctl.Components(ctx, target)
	if err != nil {
		return "", nil, fmt.Errorf("read target components %s: %w", target, err)
	}
	method, reasons := ActivationFor(booted, want)
	if method != ActivateSwitch {
		// Say what the verdict was READ FROM, not merely which field disagreed. A reboot is a
		// failover on a serving node, so "why did this node reboot?" has to stay answerable from
		// the log afterwards, and a reason NAME cannot distinguish a genuine kernel bump from a
		// misread. [B.65] is exactly that case: this decision was seen flipping to reboot for a
		// pair whose closures have byte-identical kernel-params.
		m.cfg.Logf("activation: reboot forced by %v; booted %+v; target %+v", reasons, booted, want)
	}
	return method, reasons, nil
}

// probeReady reports whether the payload's health endpoint answers 200. It prefers the in-guest
// probe (payload.health over the control channel) so the readiness gate survives a networking
// substrate where the host can't reach the VIP (macvtap); it falls back to a direct host-side GET
// only when that verb errors — an old guest built before it existed, which is always tap-based, so
// the LAN GET still works there. Any error/non-200 is "not ready" — the health-gate treats a
// non-answering payload as a rollback trigger (§7.4).
func (m *Manager) probeReady(ctx context.Context) bool {
	if ready, err := m.ctl.PayloadHealth(ctx, m.cfg.HealthURL); err == nil {
		return ready
	}
	return m.hostProbeReady(ctx)
}

// hostProbeReady is the legacy host-side GET of the VIP, kept as the fallback for a guest that
// predates the payload.health verb.
func (m *Manager) hostProbeReady(ctx context.Context) bool {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, m.cfg.HealthURL, nil)
	if err != nil {
		return false
	}
	resp, err := m.cfg.HTTPClient.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

func (m *Manager) Snapshot(ctx context.Context, spec model.ServiceSpec) (SnapshotRef, error) {
	system, err := m.ctl.SystemPath(ctx)
	if err != nil {
		return SnapshotRef{}, err
	}
	// With no service there is no data to snapshot, and the rollback point is the code
	// identity alone -- which is the whole of an OS upgrade on a zero-service node (B.57).
	// Returning it rather than erroring is what makes ref.System a usable rollback target.
	if !hasService(spec) {
		return SnapshotRef{System: system}, nil
	}
	// Snapshots are siblings of the data subvolume under the btrfs root (path.Dir),
	// never inside it — DataDir is itself the subvolume that restore deletes (§5/§7.4).
	dest := path.Join(path.Dir(spec.DataDir), ".snapshots", spec.Name+"-"+m.cfg.idFn())
	if err := m.ctl.Snapshot(ctx, spec.DataDir, dest); err != nil {
		return SnapshotRef{}, err
	}
	return SnapshotRef{Service: spec.Name, DataDir: spec.DataDir, Subvolume: dest, System: system}, nil
}

func (m *Manager) Restore(ctx context.Context, ref SnapshotRef) error {
	if ref.Subvolume == "" {
		return nil // a code-only rollback point (no service): nothing to put back
	}
	return m.ctl.Restore(ctx, ref.DataDir, ref.Subvolume)
}

// gcSnapshots prunes old pre-upgrade snapshots after a kept upgrade, to Config's
// SnapshotRetention (V1.2b). No-op when retention is 0. Best-effort: a GC failure is
// logged, not fatal -- the upgrade already succeeded, snapshots are only disk hygiene.
func (m *Manager) gcSnapshots(ctx context.Context, spec model.ServiceSpec) {
	if m.cfg.SnapshotRetention <= 0 || !hasService(spec) {
		return // no retention configured, or no service ever wrote a snapshot to prune
	}
	dir := path.Join(path.Dir(spec.DataDir), ".snapshots")
	if err := m.ctl.GCSnapshots(ctx, dir, spec.Name+"-", m.cfg.SnapshotRetention); err != nil {
		m.cfg.Logf("gc snapshots %s: %v (non-fatal)", spec.Name, err)
	}
}

// THE OS UPGRADE USED TO LIVE HERE, and where it went is worth a sentence (V3.17c2-v).
//
// Manager.Upgrade ran the whole switch-only sequence in the guest: quiesce the payload,
// snapshot its data, switch, restart it, gate, and on failure switch back and restore the
// data. Two things retired it. [B.59]: an OS upgrade must not touch services, which removes
// the payload stop/start and the data snapshot/restore -- everything that made the sequence
// service-shaped. And (c2)'s one-rollback-for-both-methods: the point an OS upgrade rolls
// back to is the OS DISK, which only the host can snapshot or restore, so the sequence has to
// be owned by the side that owns the disk (agent/host/osupgrade.go).
//
// What is left here is what the guest genuinely owns -- Switch, StageBoot, AwaitReady,
// CaptureBaseline/Assess, EnterMaintenance/ExitMaintenance -- called by the host in order, on
// both paths, rather than composed into a second sequence. UpgradePayload below is unmoved and
// unchanged: that one IS a service operation, and {image + data} rolling back together is the
// whole point of it (§7.4/§7.7).

// CollectStore drops the generation this upgrade displaced, at commit (V3.17c2 phase C).
// Best-effort and deliberately last: the node is healthy on the new code either way, and a
// store that is one generation fuller is not worth failing a good upgrade over.
//
// Only the OS path calls it. A payload upgrade re-pins an OCI image and adds nothing to the
// nix store, so there is nothing there for it to collect.
func (m *Manager) CollectStore(ctx context.Context) {
	if err := m.ctl.CollectGarbage(ctx); err != nil {
		m.cfg.Logf("store gc after commit failed (harmless, retried next upgrade): %v", err)
	}
}

// UpgradePayload runs the single-node *payload* upgrade (§7.7): the payload writes the
// service data, so a payload version change is an OCI image re-pin, not an OS switch.
// Same bracketing as Upgrade (maintenance → quiesce → snapshot → apply → start →
// health-gate → auto-rollback), but the code half is `pin(newImage)` instead of
// `switch(closure)`. Crucially the pin lands on the replicated volume, so a failover
// mid-window safely converges to the same image (converge-at-promotion). newImage /
// oldImage must be pre-staged on this node (warm-standby); the pin is a selector.
func (m *Manager) UpgradePayload(ctx context.Context, spec model.ServiceSpec, oldImage, newImage string) (ref SnapshotRef, err error) {
	rd := m.CaptureBaseline(ctx) // pre-upgrade readiness signal, old payload still serving (§7.4)
	m.cfg.Logf("upgrade %s -> %s: enter maintenance", spec.Name, newImage)
	if e := m.EnterMaintenance(ctx); e != nil {
		return SnapshotRef{}, fmt.Errorf("enter maintenance: %w", e)
	}
	defer func() {
		if e := m.ExitMaintenance(ctx); e != nil {
			err = errors.Join(err, fmt.Errorf("exit maintenance: %w", e))
		}
	}()

	m.cfg.Logf("upgrade %s: quiesce", spec.Name)
	if e := m.Stop(ctx, spec); e != nil {
		return SnapshotRef{}, fmt.Errorf("quiesce: %w", e)
	}
	ref, e := m.Snapshot(ctx, spec)
	if e != nil {
		return SnapshotRef{}, fmt.Errorf("snapshot: %w", e)
	}
	ref.Image = oldImage // the rollback pin
	m.cfg.Logf("upgrade %s: pin image %s (from %s)", spec.Name, newImage, oldImage)
	if e := m.ctl.PayloadPin(ctx, newImage); e != nil {
		return ref, m.rollbackPayload(ctx, spec, ref, fmt.Errorf("pin %s: %w", newImage, e))
	}
	m.cfg.Logf("upgrade %s: start + health-gate", spec.Name)
	if e := m.Start(ctx, spec); e != nil {
		return ref, m.rollbackPayload(ctx, spec, ref, fmt.Errorf("start: %w", e))
	}
	if e := m.AwaitReady(ctx, spec); e != nil {
		m.cfg.Logf("upgrade %s: health-gate tripped (%v) -> rollback", spec.Name, e)
		return ref, m.rollbackPayload(ctx, spec, ref, e)
	}
	if e := m.Assess(ctx, rd); e != nil { // differential S1 gate above the floor (§7.4)
		m.cfg.Logf("upgrade %s: readiness gate tripped (%v) -> rollback", spec.Name, e)
		return ref, m.rollbackPayload(ctx, spec, ref, e)
	}
	m.cfg.Logf("upgrade %s: healthy, kept", spec.Name)
	m.gcSnapshots(ctx, spec) // V1.2b: bound accumulated snapshots (best-effort)
	return ref, nil
}

// rollbackPayload reverts {image + data} together to ref (§7.4), detached-context like
// rollback: re-pin the old image, restore the data snapshot, re-raise the payload.
func (m *Manager) rollbackPayload(ctx context.Context, spec model.ServiceSpec, ref SnapshotRef, cause error) error {
	// Detached from the upgrade deadline (recovery must outlive it) but bounded by its
	// own RollbackTimeout (B.9), so a wedged guest returns a deadline error to escalate
	// rather than hanging recovery forever.
	rb, cancel := context.WithTimeout(context.WithoutCancel(ctx), m.cfg.RollbackTimeout)
	defer cancel()
	m.cfg.Logf("rollback %s: re-pin %s + restore %s", spec.Name, ref.Image, ref.Subvolume)
	errs := []error{cause}
	if err := m.ctl.PayloadPin(rb, ref.Image); err != nil { // revert code (image)
		errs = append(errs, fmt.Errorf("rollback pin: %w", err))
	}
	if err := m.Stop(rb, spec); err != nil {
		errs = append(errs, fmt.Errorf("rollback stop: %w", err))
	}
	if err := m.Restore(rb, ref); err != nil { // revert data (per-subvolume)
		errs = append(errs, fmt.Errorf("rollback restore: %w", err))
	}
	if err := m.Start(rb, spec); err != nil {
		errs = append(errs, fmt.Errorf("rollback start: %w", err))
	}
	return fmt.Errorf("payload upgrade rolled back: %w", errors.Join(errs...))
}

// enterMaintenance holds the promoter for the payload's resource, if configured.
func (m *Manager) EnterMaintenance(ctx context.Context) error {
	if m.cfg.ReactorSnippet == "" {
		return nil
	}
	return m.ctl.ReactorPause(ctx, m.cfg.ReactorSnippet)
}

// exitMaintenance resumes the promoter, on a detached context (recovery-critical: it
// must run even when the upgrade context is already cancelled).
func (m *Manager) ExitMaintenance(ctx context.Context) error {
	if m.cfg.ReactorSnippet == "" {
		return nil
	}
	return m.ctl.ReactorResume(context.WithoutCancel(ctx), m.cfg.ReactorSnippet)
}

// awaitReady polls health until Ready, or returns when ctx expires (the health-gate
// trip). Transient control errors are treated as not-ready until the deadline.
//
// The health poll runs on a context *detached* from ctx (B.13): were it on the upgrade
// ctx, a deadline landing *inside* a control-channel call would close the channel
// mid-call, and the rollback that reuses that channel would then fail to restore. By
// detaching, the upgrade deadline is observed only in the select below — between polls,
// never during one — so the channel handed to rollback is always live. The detached
// poll is itself bounded (healthPollTimeout) so a wedged guest can't stall it.
func (m *Manager) AwaitReady(ctx context.Context, spec model.ServiceSpec) error {
	return m.await(ctx, func(c context.Context) bool {
		h, err := m.Health(c, spec)
		return err == nil && h.Ready
	})
}

// AwaitOSReady is the gate an OS UPGRADE waits on ([B.68]). It is a different question from
// AwaitReady's and must not be answered by it: see OSReady.
func (m *Manager) AwaitOSReady(ctx context.Context) error {
	return m.await(ctx, func(c context.Context) bool {
		ok, err := m.OSReady(c)
		return err == nil && ok
	})
}

// await is the shared poll loop. Both gates use it so the B.13 detachment above is stated and
// enforced once; the only thing that varies is the question being asked.
func (m *Manager) await(ctx context.Context, ready func(context.Context) bool) error {
	for {
		hctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), m.cfg.healthPollTimeout)
		ok := ready(hctx)
		cancel()
		if ok {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("health-gate: not ready before deadline: %w", ctx.Err())
		case <-time.After(m.cfg.gateInterval):
		}
	}
}

// OSReady answers "is this node healthy WITH RESPECT TO AN OS UPGRADE?" — three implications,
// each asking the node about the job it actually holds right now ([B.68], [B.69]):
//
//	configured-anchor ⇒ Diskful      (my storage came back at all)
//	diskful ∧ quorate ⇒ UpToDate     (…and it is a viable failover target)
//	Primary           ⇒ /healthz     (…and if I am serving, I am serving)
//
// WHY IT IS NOT AwaitReady's QUESTION. The old OS gate probed HealthURL — the VIP — which a
// SECONDARY does not own: its peer answers. So a Secondary health-gated its own upgrade against
// another machine's front door and committed a broken generation (measured; the front door is
// `wantedBy`/`partOf` briard-vip, so the node still promotes and then serves nothing). The fix is
// not a better probe, it is a node-local question: a Secondary's job is to be a viable failover
// target, so that is what its gate measures.
//
// WHY IMPLICATIONS, AND WHY VACUITY IS CORRECT HERE. A node that is neither serving nor a viable
// failover target has no PRESENT obligation it can fail, so it passes — deliberately. OS updates
// must reach non-quorate nodes (the free tier, every pre-pairing node, and a degraded pair that
// may need the update to RECOVER — gating on quorum would deadlock exactly the case that needs
// fixing). What such a node cannot be certified for is deferred to when it takes the job, which
// is the rolling procedure's to check (V3.17c2-iv): a Secondary's upgrade is not fully verified
// until it has served, so a rolling HA upgrade must END with handover-and-verify.
//
// Quorum is deliberately NOT a rollback trigger, even differentially. Reverting does not restore
// quorum — after a reboot the node is stranded on either generation ([V3.18]) — and a rollback is
// itself a guest restart ([B.62]). A trigger should name something reverting repairs.
func (m *Manager) OSReady(ctx context.Context) (bool, error) {
	if m.cfg.Resource == "" {
		// No cluster to consult: nothing node-local to certify, so the front door alone
		// answers. This is the standalone/test shape, not a field one.
		return m.cfg.HealthURL != "" && m.probeReady(ctx), nil
	}
	cl, err := m.ctl.Cluster(ctx, m.cfg.Resource)
	if err != nil {
		return false, err
	}
	// An anchor must not come back SILENTLY DISKLESS ([B.69]). DRBD reports disk-state per
	// volume; a device that fails to attach — incompatible metadata after a version bump, a
	// backing device that moved — leaves the resource up and "Diskless". That node then looks
	// entirely well: quorate, connected, reporting healthy, and (DRBD permits a diskless
	// primary) able to serve by reading through its peers. What it no longer has is the user's
	// data, or any ability to survive losing those peers.
	//
	// It is checked FIRST and unconditionally because the implication below cannot see it: with
	// Diskful false that antecedent goes false, so the gate's own structure was hiding the
	// failure that matters most. Our own captured fixture shows the state is reachable while
	// fully quorate (status-witness.json: quorum true, disk-state Diskless) — which is exactly
	// why an anchor that lost its disk is indistinguishable from a witness without the config.
	//
	// Boot transients do not trip it: attach passes through Attaching/Negotiating/Inconsistent,
	// none of which is Diskless, and this gate polls to its deadline. A genuine DISK FAILURE
	// does trip it, and that is an accepted false positive — reverting will not fix dead
	// hardware, but reverting and alerting a human is the conservative answer.
	if !m.cfg.Diskless && !cl.Diskful {
		return false, nil
	}
	if cl.Diskful && cl.Quorate && !cl.UpToDate {
		return false, nil
	}
	if cl.Primary && !(m.cfg.HealthURL != "" && m.probeReady(ctx)) {
		return false, nil
	}
	return true, nil
}

// readiness carries the pre-upgrade baseline from capture (before quiesce) to the
// post-floor assessment. The zero value (no assessor, or a baseline that couldn't be
// captured) makes assess a no-op — the floor + rollback window stand alone.
type Readiness struct {
	base Baseline
	on   bool
}

// captureBaseline samples the assessor's pre-upgrade signal while the old payload still
// serves. A missing assessor or a capture failure degrades to the floor-only gate (S1
// never blocks an upgrade because its own telemetry failed — the safe direction).
func (m *Manager) CaptureBaseline(ctx context.Context) Readiness {
	if m.cfg.ReadinessAssessor == nil {
		return Readiness{}
	}
	base, err := m.cfg.ReadinessAssessor.Baseline(ctx)
	if err != nil {
		m.cfg.Logf("readiness: baseline capture failed (%v) -> floor-only gate", err)
		return Readiness{}
	}
	return Readiness{base: base, on: true}
}

// assess runs the differential S1 gate above the liveness floor (§7.4). It returns a
// non-nil error only on a Rollback verdict (the caller trips {code+data} rollback); a
// Hold keeps the upgrade but is surfaced loudly (freeze/notify delivery is V3.5), and a
// Pass keeps it silently. A nil assessor, uncaptured baseline, or an assess failure is a
// no-op — never an auto-rollback on our own signal breaking.
func (m *Manager) Assess(ctx context.Context, r Readiness) error {
	if !r.on {
		return nil
	}
	verdict, reason, err := m.cfg.ReadinessAssessor.Assess(ctx, r.base)
	if err != nil {
		m.cfg.Logf("readiness: assess failed (%v) -> keep (floor stood)", err)
		return nil
	}
	switch verdict {
	case VerdictRollback:
		return fmt.Errorf("readiness gate: %s", reason)
	case VerdictHold:
		m.cfg.Logf("readiness: HOLD -- %s (kept; awaiting review)", reason)
	}
	return nil
}

// Stub is a no-op GuestManager for core tests and v0 wiring.
type Stub struct{}

func (Stub) Start(context.Context, model.ServiceSpec) error { return nil }
func (Stub) Stop(context.Context, model.ServiceSpec) error  { return nil }
func (Stub) Health(context.Context, model.ServiceSpec) (Health, error) {
	return Health{Running: true, Ready: true}, nil
}
func (Stub) Snapshot(_ context.Context, spec model.ServiceSpec) (SnapshotRef, error) {
	return SnapshotRef{Service: spec.Name, DataDir: spec.DataDir, Subvolume: "stub", System: "stub"}, nil
}
func (Stub) Restore(context.Context, SnapshotRef) error { return nil }
func (Stub) SystemPath(context.Context) (string, error) { return "stub", nil }
func (Stub) Switch(context.Context, string) error       { return nil }

var (
	_ GuestManager = Stub{}
	_ GuestManager = (*Manager)(nil)
)
