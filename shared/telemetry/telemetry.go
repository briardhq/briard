// Package telemetry holds the node's resource-footprint telemetry -- the numeric input to
// the soak's *trend* oracle. It lives outside shared/api deliberately: this data does not
// cross the host↔cloud wire (shared/api is the closed, audited allowlist of what leaves the
// house -- privacy-as-schema). It rides only the internal paths: the host↔guest control
// channel (the guest returns it to the host) and the host→lab collector file the soak reads
// out-of-band. The cloud receives none of the agent/app RSS+FDs, log/store sizes or guest
// kernel errors; the product-health subset it does receive (volume used, load) is picked out
// field by field into shared/api's MetricsReport by the host's dashboardMetrics allowlist.
package telemetry

// NodeResources is the resource telemetry a node measures each observe cycle, for the trend
// oracle: a leak or unbounded growth shows as a rising post-warmup slope or a crossed ceiling
// across a run, on a build aged this way. It is a *signal*, never a gate: every field is
// best-effort (0 means unread this cycle, never a hard failure of the observe loop).
//
// Two scopes in one struct: the Agent* fields are the host-side product daemon's own
// footprint (measured in-process via /proc/self on every node, witness included -- the "does
// the agent leak over days" surface); the rest are the appliance (guest), read via the
// sys.resources verb (zero on a witness / app-less node, which has no app or volume).
type NodeResources struct {
	AgentRSSKB int64 `json:"agent_rss_kb,omitempty"` // host agent (product daemon) resident set
	AgentFDs   int   `json:"agent_fds,omitempty"`    // host agent open file descriptors

	// Payloads is one entry per app the node runs, in the node's own app order. Per app, never
	// summed: a node holds a set of apps and the three numbers are per-app facts, so a sum would
	// be a different measurement; a crash-loop in one of N dilutes into a small climb in the
	// total, which is exactly the signal NRestarts exists to make loud. Empty on a witness and on
	// the shipped zero-app node; the fields below are node-scoped and come back regardless.
	//
	// Widening here is cheap in a way NodeStatus is not: telemetry is the internal host->lab
	// channel, never the closed cloud allowlist. Only volume_used_kb and load1 cross to the cloud,
	// through dashboardMetrics' explicit two-entry allowlist.
	Payloads []AppResources `json:"payloads,omitempty"`

	Load1         float64 `json:"load1,omitempty"`           // 1-min load average = cpu-at-rest
	VolumeUsedKB  int64   `json:"volume_used_kb,omitempty"`  // used space on the DRBD data volume
	SnapshotCount int     `json:"snapshot_count,omitempty"`  // btrfs snapshots on the volume (one per in-flight upgrade)
	LogSizeKB     int64   `json:"log_size_kb,omitempty"`     // systemd journal on-disk size
	PodmanStoreKB int64   `json:"podman_store_kb,omitempty"` // container/code store size

	// The guest's memory as its kernel accounts it -- the inputs for sizing the guest, each read
	// for a reason the others cannot stand in for. MemAvailable counts reclaimable page cache as
	// available and knows nothing of swap. Anon is what only swap can reclaim. The zram pair is
	// what is parked there (uncompressed) and what parking it costs in RAM; neither appears in
	// /proc/meminfo, and SwapUsed would overstate the cost by the compression ratio. PswpIn/Out are
	// cumulative, and a climbing PswpIn is parked memory coming back -- a working set that does not
	// fit, which zram's own fill level barely shows. The PSI pair is the share of the last minute
	// tasks spent stalled on memory, the cost of all of the above in the one unit users feel.
	MemTotalKB     int64   `json:"mem_total_kb,omitempty"`
	MemAvailableKB int64   `json:"mem_available_kb,omitempty"`
	AnonKB         int64   `json:"anon_kb,omitempty"`
	ZramOrigKB     int64   `json:"zram_orig_kb,omitempty"` // uncompressed size of what is parked in zram
	ZramUsedKB     int64   `json:"zram_used_kb,omitempty"` // RAM the zram pool holds (mem_used_total)
	PswpIn         uint64  `json:"pswpin,omitempty"`       // pages swapped in since boot
	PswpOut        uint64  `json:"pswpout,omitempty"`      // pages swapped out since boot
	MemPSISome60   float64 `json:"mem_psi_some60,omitempty"`
	MemPSIFull60   float64 `json:"mem_psi_full60,omitempty"`

	// AppResources.Restarts + KernelErrors are guest-internal soak signals
	// (no-silent-restarts / no-bad-kernel-log) that ride the host↔guest channel because the L2
	// guest is reachable only over it -- not machinectl/journalctl, which hit the L1 container and
	// its shared host kernel. The guest reports mechanism (each app unit's NRestarts; recent
	// warning+ kernel lines, normally empty); the oracle applies policy (a climb; a bad-pattern
	// scan). Complements the soak's own probes of the host/L1 layer (qemu OOM, KVM).
	KernelErrors []string `json:"kernel_errors,omitempty"` // recent guest kernel warning+ lines

	// DMTargets is every device-mapper table line the guest holds, as `<name>: <table>`: the
	// input to the storage-seam invariant that the data LV must be exactly one `linear` segment
	// and nothing else may have appeared under it. A VG of linear LVs is free precisely because it
	// is dm-linear; the moment something turns it striped, cached or thin, or inserts a layer
	// nobody decided on, the seam stops being free and a `pvmove` conversion stops being a table
	// reload. That is invisible in every other signal here, which is why it is reported rather
	// than inferred. Mechanism only, like KernelErrors: the guest reports the tables, the oracle
	// applies the policy. Empty on a node whose data disk has no seam (a diskless witness).
	DMTargets []string `json:"dm_targets,omitempty"`

	// QuotaMode and Qgroups are the replicated volume's quota tree, the input to the invariant
	// that every subvolume is born into it: the mode as the kernel states it (`squota` is the
	// only one the product formats), and every group as `<id> <referenced> <exclusive>
	// <parents>`. A subvolume outside the tree is one no limit can see, and nothing else here
	// would show it. Mechanism only; reported by the node with the volume mounted, in a soak.
	QuotaMode string   `json:"quota_mode,omitempty"`
	Qgroups   []string `json:"qgroups,omitempty"`
}

// AppResources is one app's footprint inside the appliance. Name is the app's own
// name, so the oracle can say which app leaked or crash-looped rather than that something on
// the node did -- the reason these are per app rather than summed.
type AppResources struct {
	Name     string `json:"name"`
	RSSKB    int64  `json:"rss_kb,omitempty"`   // the app unit's cgroup anon memory (page cache excluded)
	SwapKB   int64  `json:"swap_kb,omitempty"`  // ...and what the cgroup has in swap: the part of its memory parked in zram
	FDs      int    `json:"fds,omitempty"`      // its unit MainPID's open fds: the supervisor's, not the container's
	Restarts uint64 `json:"restarts,omitempty"` // its unit NRestarts (crash-loop)
	// OOMKills is when the kernel's out-of-memory killer took a process of the app's unit, in
	// unix seconds: the newest OOMKillsKept records systemd wrote for it in the guest's journal,
	// oldest first. Empty when the journal holds none or was not read. The guest reports the
	// times; the host decides what is recent enough to tell the household, and how many is often.
	OOMKills []int64 `json:"oom_kills,omitempty"`
}

// OOMKillsKept bounds AppResources.OOMKills: enough to tell an app killed again and again from
// one killed once, and no more of the journal than that.
const OOMKillsKept = 20
