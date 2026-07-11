# Test outputs, factored out of flake.nix to keep the top-level flake lean. Given
# the overlaid pkgs (so the nodes get our drbd/drbd-reactor), nixpkgs, and the
# overlay, returns { checks; haChecks; upgradeChecks; integration; heavy; }.
#
# Tiers (DESIGN §9.2):
#   checks        — the fast DRBD net (7 topologies); GitHub nightly + local gate.
#   upgradeChecks — V1.2/V1.6 upgrade + TLS-serving nixosTests; hermetic but heavy
#                   (multi-node, staged images) — too heavy for GitHub nightly's
#                   shared runner (B.16), so off `checks`, in `heavy`.
#   haChecks      — HA in the payload slot; heavy (2.4 GB image boot).
#   integration   — the agent driving a nested QEMU guest; heavy + needs nested KVM.
# upgradeChecks + haChecks + integration are aggregated into `heavy` — the manual/
# dev-machine tier (`nix build .#heavy`) kept off GitHub nightly (which only grows).
# A proper scheduled dev-nightly for `heavy` on a warm box is tracked (V2, B.16).
{ nixpkgs, pkgs, overlay }:
let
  guestModule = ../guest-image/configuration.nix; # default guest: the deterministic dummy payload
  haGuestModule = ../guest-image/ha-guest.nix; # same guest, HA in the payload slot (M1.1)

  # HA in the slot: real Home Assistant boots and serves at the VIP, its recorder
  # SQLite + .storage landing on the DRBD subvolume (M1.1, §5/§7.5).
  #   nix build .#haChecks.x86_64-linux.ha-payload -L
  haPayload = import ./ha-payload.nix { inherit pkgs; guestModule = haGuestModule; };

  # Kill the primary → HA fails over with config intact at the same VIP (M1.2).
  #   nix build .#haChecks.x86_64-linux.ha-failover -L
  haFailover = import ./ha-failover.nix { inherit pkgs; guestModule = haGuestModule; };

  # The agent boots the real guest disk under nested QEMU and drives bring-up /
  # managed upgrade. Heavy (nested VM + a multi-GB guest disk).
  #   nix build .#integration.guest-disk        (the bootable qcow2)
  #   nix build .#integration.agent-bringup -L  (the nested integration test)
  guestDisk = import ../guest-image/disk-image.nix { inherit nixpkgs pkgs overlay; };
  driverPkg = pkgs.callPackage ./driver/package.nix { };
  agentPkg = pkgs.callPackage ../agent/package.nix { }; # the product agent binary (host + --guest)
  agentBringup = import ./agent-bringup.nix { inherit pkgs guestDisk; agent = agentPkg; };
  managedUpgrade = import ./managed-upgrade.nix { inherit pkgs guestDisk; driver = driverPkg; };

  # V1.2/V1.6 upgrade + TLS-serving mechanism tests. Hermetic nixosTests on the
  # dummy guest (like the DRBD net), but each boots a multi-node cluster with
  # pre-staged images — converge-payload alone runs ~6 min. Building all four on
  # top of the DRBD net serially killed GitHub nightly's shared runner (mid-build,
  # 2026-07-11 — B.16), so they live in `heavy`, not `checks`.
  #   nix build .#upgradeChecks.x86_64-linux.rolling-update -L
  convergeAtPromotion = import ./converge-at-promotion.nix { inherit pkgs guestModule; };
  convergePayload = import ./converge-payload.nix { inherit pkgs guestModule; };
  rollingUpdate = import ./rolling-update.nix { inherit pkgs guestModule; };
  tlsServing = import ./tls-serving.nix { inherit pkgs guestModule; };
in
{
  # nixosTests (S0.6+): boot the real guest stack, drive DRBD chaos, assert
  # convergence. Linux-only; run on the x86_64 host. `nix flake check` runs these,
  # and they're the local pre-merge gate — so this tier stays on the deterministic
  # dummy and light enough to run per-*.nix-change (the DRBD/upgrade *mechanism* is
  # what they exercise, not the payload).
  checks = {
    guest-drbd9 = import ./guest-drbd9.nix { inherit pkgs guestModule; };
    drbd-replicate = import ./drbd-replicate.nix { inherit pkgs guestModule; };
    drbd-promote = import ./drbd-promote.nix { inherit pkgs guestModule; };
    drbd-failover = import ./drbd-failover.nix { inherit pkgs guestModule; };
    drbd-fence = import ./drbd-fence.nix { inherit pkgs guestModule; };
    drbd-witness = import ./drbd-witness.nix { inherit pkgs guestModule; };
    drbd-witness-loss = import ./drbd-witness-loss.nix { inherit pkgs guestModule; };
  };

  # V1.2/V1.6 upgrade + TLS-serving tests. Custom output (not `check`s) so
  # `nix flake check` / GitHub nightly never build them — run via `heavy`, or one
  # at a time by name. Off the fast tier because they're multi-node + staged-image
  # heavy (B.16); still hermetic on the dummy guest.
  upgradeChecks = {
    converge-at-promotion = convergeAtPromotion;
    converge-payload = convergePayload;
    rolling-update = rollingUpdate;
    tls-serving = tlsServing;
  };

  # Real HA in the slot. Custom outputs (not `check`s) so the heavy image boot
  # stays off `nix flake check` / the local pre-merge gate; run via `heavy`.
  haChecks = {
    ha-payload = haPayload;
    ha-failover = haFailover;
  };

  # Nested-KVM agent-in-the-loop tests + their build artifacts. Custom output —
  # `nix flake check` never builds it.
  integration = {
    guest-disk = guestDisk;
    agent = agentPkg;
    driver = driverPkg;
    agent-bringup = agentBringup;
    managed-upgrade = managedUpgrade;
  };

  # The heavy tier as one buildable aggregate: a dev machine (KVM + a warm store,
  # so the 2.4 GB HA image and the nested guest disk are cheap after the first run)
  # runs them all daily via `nix build .#heavy`, e.g. from cron — deliberately off
  # GitHub nightly. Building the linkFarm forces each nixosTest to run. (Per-commit
  # CI is parse-only now — ci.yml — so it no longer eval-guards this tree; the local
  # `nix flake check` + this build are the guard. A scheduled dev-nightly is B.16.)
  heavy = pkgs.linkFarm "briard-heavy-tests" [
    { name = "ha-payload"; path = haPayload; }
    { name = "ha-failover"; path = haFailover; }
    { name = "converge-at-promotion"; path = convergeAtPromotion; }
    { name = "converge-payload"; path = convergePayload; }
    { name = "rolling-update"; path = rollingUpdate; }
    { name = "tls-serving"; path = tlsServing; }
    { name = "agent-bringup"; path = agentBringup; }
    { name = "managed-upgrade"; path = managedUpgrade; }
  ];
}
