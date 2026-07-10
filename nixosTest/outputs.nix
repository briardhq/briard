# Test outputs, factored out of flake.nix to keep the top-level flake lean. Given
# the overlaid pkgs (so the nodes get our drbd/drbd-reactor), nixpkgs, and the
# overlay, returns { checks; haChecks; integration; heavy; } for the flake.
#
# Three tiers (DESIGN §9.2):
#   checks       — the fast DRBD net; GitHub nightly + the local pre-merge gate.
#   haChecks     — HA in the payload slot; heavy (2.4 GB image boot).
#   integration  — the agent driving a nested QEMU guest; heavy + needs nested KVM.
# haChecks + integration are aggregated into `heavy` — the manual/dev-machine tier
# kept off GitHub nightly (which only grows); per-commit CI eval-guards them but
# never builds them.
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
    converge-at-promotion = import ./converge-at-promotion.nix { inherit pkgs guestModule; };
    converge-payload = import ./converge-payload.nix { inherit pkgs guestModule; };
    rolling-update = import ./rolling-update.nix { inherit pkgs guestModule; };
    tls-serving = import ./tls-serving.nix { inherit pkgs guestModule; };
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
  # GitHub nightly. Building the linkFarm forces each nixosTest to run. Per-commit
  # CI eval-guards this whole tree (`nix eval .#heavy.drvPath`) without building.
  heavy = pkgs.linkFarm "briard-heavy-tests" [
    { name = "ha-payload"; path = haPayload; }
    { name = "ha-failover"; path = haFailover; }
    { name = "agent-bringup"; path = agentBringup; }
    { name = "managed-upgrade"; path = managedUpgrade; }
  ];
}
