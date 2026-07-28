# nixosTest — the tier-1 hermetic harness

nixosTest topologies (M0a 3-node majority, M0b 2-node + diskless witness) and the
kill-primary chaos test — the permanent regression net. See V0 §4 / §6 and
DESIGN §9.

## The soak invariant checklist, tier-1 side

These tests are the **independent Python implementation** of the soak invariant checklist
([`docs/INVARIANTS.md`](../docs/INVARIANTS.md)) — the *same spec* the Go `lab/oracle`
implements over the seam, asserted here over a live guest. A **shared checklist, not a
cross-language module**: the two must agree on *what* holds, and share no code (the seam is
the only thing tier-1 and tier-2 have in common — plus the guest image).

| Invariant | Asserted by |
|---|---|
| reachable | `curl -fsS <VIP>/healthz` everywhere; `https://<name>` in `tls-serving.nix`; and with **no service installed** in `zero-service.nix` — the shipped shape, where the front door itself is what answers |
| single-primary | `drbd-promote.nix` (promote unit on the primary and nowhere else) |
| minority-refuses | `drbd-fence.nix`, `drbd-witness-loss.nix` (isolated minority demotes, never promotes) |
| data-not-rewound | `drbd-failover.nix`, `ha-failover.nix` (`t2 >= t1` ticks across the kill) |
| settles-in-slo | `wait_until_succeeds(..., timeout=N)` bounds on the post-kill reconverge |
| alert-correctness | `lab/scripts/discipline-demo.sh` (red ⇒ alert ⇒ gate blocks; heal ⇒ recovered ⇒ green) |
| no-silent-restarts | — (new with the soak; hermetic runs are too short for a crash loop) |
| no-bad-kernel-log | — (new with the soak) |

When a hermetic test adds or changes an assertion in this set, keep the checklist and its Go
twin in step — the point of the shared spec is that the two never quietly diverge.
