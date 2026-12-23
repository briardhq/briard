# nixosTest — the tier-1 hermetic harness

nixosTest topologies (3-node majority, and 2-node + diskless witness) and the kill-primary
chaos test — the permanent regression net.

## The invariant checklist, tier-1 side

These tests are the **independent Python implementation** of the invariant checklist below —
the *same spec* our soak oracle implements over the seam, asserted here over a live guest. A
**shared checklist, not a cross-language module**: the two must agree on *what* holds and
share no code, the seam and the guest image being all they have in common.

| Invariant | Asserted by |
|---|---|
| reachable | `curl -fsS <VIP>/healthz` everywhere; `https://<name>` in `tls-serving.nix`; and with **no backend configured** in `zero-app.nix` — the shipped shape, where the reverse proxy itself is what answers |
| single-primary | `drbd-promote.nix` (promote unit on the primary and nowhere else) |
| minority-refuses | `drbd-fence.nix`, `drbd-witness-loss.nix` (isolated minority demotes, never promotes) |
| data-not-rewound | `drbd-failover.nix`, `drbd-fence.nix` (`t2 >= t1 - 2` ticks across the kill: the tail not yet flushed may go), `hass-failover.nix` (the sign-in records survive the kill) |
| settles-in-slo | `wait_until_succeeds(..., timeout=N)` bounds on the post-kill reconverge |
| alert-correctness | not here — needs a long-running fleet (red ⇒ alert ⇒ gate blocks; heal ⇒ recovered ⇒ green) |
| no-silent-restarts | not here — a hermetic run is too short for a crash loop to appear |
| no-bad-kernel-log | not here — needs sustained runtime |
| reconverges-after-heal | `drbd-fence.nix`, reunion half: unblock the partition → every node `Connected` + `UpToDate` |
| resync-integrity | `drbd-fence.nix`, reunion half: fail the survivor → the reunited node serves a tick `>=` the survivor's last |
| no-spurious-action-on-heal | `drbd-fence.nix`, reunion half: the ex-primary rejoins as Secondary, the survivor stays sole primary |
| rollback-is-clean | `hass-upgrade-rollback.nix` (a deliberately broken upgrade rolls code and data back together) |
| storage-seam-linear | `luks-convert.nix` (the data LV is one linear segment before and after an encryption round trip) |
| user-data-on-the-replicated-volume | `zero-app.nix` (an empty node's volume is where app data would land) — partial; the rest is a review invariant |
| quota-tree | `agent-install-undo.nix` (after a real install and a restore: the volume is in simple-quota mode and every subvolume that owns bytes sits under its app's group, so no limit is blind to it) |

Three of these are checked outside these tests: no-silent-restarts and no-bad-kernel-log by
our long-running soak, alert-correctness on a fleet of whole nodes; the rows are kept so the set stays complete and
the gaps are visible rather than implied.

When a test adds or changes an assertion here, update the table with it. The value of the
checklist is that it says what is actually covered — a stale row is worse than a missing one.
