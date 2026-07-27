# Test outputs, factored out of flake.nix to keep the top-level flake lean. Given
# the overlaid pkgs (so the nodes get our drbd/drbd-reactor), nixpkgs, and the
# overlay, returns { tags; artifacts; }.
#
# These are the Tier-1 **hermetic nixosTests** (DESIGN §9.2; the `integration` pair
# is §9.3 — a nixosTest node driving a *nested* guest). They boot throwaway QEMU VMs,
# assert convergence, and vanish — no external state. They are NOT the lab/ soak fleet
# (Tier 2, driven by cmd/soak, never `nix build`).
#
# `tags` groups the tests so flake.nix can expose one buildable aggregate per tag:
#   nix build .#drbd | .#upgrade | .#ha | .#integration   (a slice)
#   nix build .#all                                        (every test — the nightly)
#   nix build .#tests.<name> -L                            (one test, e.g. drbd-fence)
# `nix flake check` stays light — it evaluates the flake + builds the config closures,
# but boots no VM tests; use a tag for that.
{ nixpkgs, pkgs, overlay }:
let
  guestModule = ../guest-image/configuration.nix; # default guest: the deterministic dummy payload
  haGuestModule = ../guest-image/ha-guest.nix; # same guest, HA in the payload slot (M1.1)
  haUpgradeGuestModule = ../guest-image/ha-upgrade-guest.nix; # HA on the V3.2a from-image, to warm-staged

  # HA in the slot: real Home Assistant boots and serves at the VIP, its recorder
  # SQLite + .storage landing on the DRBD subvolume (M1.1, §5/§7.5).
  haPayload = import ./ha-payload.nix { inherit pkgs; guestModule = haGuestModule; };

  # Kill the primary → HA fails over with config intact at the same VIP (M1.2).
  haFailover = import ./ha-failover.nix { inherit pkgs; guestModule = haGuestModule; };

  # V3.2b: a real HA upgrade (2025.11.0 → 2025.12.0) carrying a real recorder schema
  # migration (v52 unit_class) through the pipeline, its data intact (FableReport C7).
  haUpgrade = import ./ha-upgrade.nix { inherit pkgs; guestModule = haUpgradeGuestModule; };

  # V3.2d: the forced-failure half — a real regressed migration (briard_canary) trips
  # the S1 health-gate (entrygate-eval judges HA's real config-entry states) and the
  # {code + data} rollback restores HA to `from` with its recorder history intact.
  entrygateEval = pkgs.callPackage ./entrygate-eval-pkg.nix { };
  haUpgradeRollback = import ./ha-upgrade-rollback.nix {
    inherit pkgs entrygateEval;
    guestModule = haUpgradeGuestModule;
  };

  # V3.3: off-site encrypted `.storage` backup — the sacred config sealed client-side
  # (age) to an off-box target and restored byte-faithfully (the cheap DR half, §7.6).
  briardBackup = pkgs.callPackage ./briard-backup-pkg.nix { };
  haBackup = import ./ha-backup.nix {
    inherit pkgs briardBackup;
    guestModule = haGuestModule;
  };

  # The agent boots the real guest disk under nested QEMU and drives bring-up /
  # managed upgrade. Heavy (nested VM + a multi-GB guest disk). The disk also bakes a
  # second, distinct-but-good generation (`.v1System`, via stageSystemModule) as a
  # warm-standby whole-OS converge target for the V2.0c converge-system test — one shared
  # disk build carries both it and the broken generation, so no second multi-GB image.
  guestDisk = import ../guest-image/disk-image.nix {
    inherit nixpkgs pkgs overlay;
    stageSystemModule = { environment.etc."briard-generation".text = "v1"; };
  };
  driverPkg = pkgs.callPackage ./driver/package.nix { };
  agentPkg = pkgs.callPackage ../agent/package.nix { }; # the product agent binary (host + --guest)

  # V3.6d: the macvtap fd-passing launch wrapper, installed +x (a bare store source file is 0444,
  # which systemd-run can't exec). Shared by every agent/driver-launched integration test that runs
  # on the macvtap substrate (the default since V3.6d).
  netWrap = pkgs.runCommand "briard-net-wrap" { } ''
    install -Dm0755 ${../scripts/briard-net-wrap.sh} $out/bin/briard-net-wrap
  '';
  agentBringup = import ./agent-bringup.nix { inherit pkgs guestDisk netWrap; agent = agentPkg; };
  agentReadopt = import ./agent-readopt.nix { inherit pkgs guestDisk netWrap; agent = agentPkg; }; # V3.4a: restart transparent to guest

  # V3.4d: the host-agent deadman on a lone node must HOLD, never self-outage. Needs a guest with
  # a SHORT T_deadman so the reflex fires in seconds (baked into the guest-agent unit's env).
  deadmanGuestDisk = import ../guest-image/disk-image.nix {
    inherit nixpkgs pkgs overlay;
    guestAgentEnv = {
      BRIARD_DEADMAN = "8s";
      BRIARD_DEADMAN_JITTER = "1s";
      BRIARD_DEADMAN_TICK = "2s";
    };
  };
  agentDeadman = import ./agent-deadman.nix {
    inherit pkgs netWrap;
    agent = agentPkg;
    guestDisk = deadmanGuestDisk;
  };
  managedUpgrade = import ./managed-upgrade.nix { inherit pkgs guestDisk netWrap; driver = driverPkg; }; # V3.6d/B.37: macvtap default, client-based VIP reach

  # V3.4b: the host-agent self-update PIVOT — the frozen, agent-independent commit/revert
  # mechanism (Type=notify gate). Hermetic (a single VM, no nested guest): the stub stands in
  # for the trial binary that decides whether to signal READY. Rides `.#all`.
  selfupdateStub = pkgs.callPackage ./selfupdate-stub.nix { };
  agentSelfupdate = import ./agent-selfupdate.nix {
    inherit pkgs;
    stub = selfupdateStub;
  };
  convergeSystem = import ./converge-system.nix { inherit pkgs guestDisk netWrap; driver = driverPkg; };

  # B.30: the maintenance-mode contract suite. Same nested-guest harness (PAUSE_ONLY driver
  # hook) as the reactor-pause-deadlock gate, but asserts the FULL pause/poke/resume contract
  # (non-destructive, promoter-inert-while-paused, clean resume) -- promoted to the nightly.
  maintenanceContract = import ./maintenance-contract.nix { inherit pkgs guestDisk netWrap; driver = driverPkg; };

  # B.28 regression: the isolated, deterministic promote-vs-stop deadlock gate (bring up, promote,
  # time a BARE reactor.pause -- no upgrade / snapshot / btrfs race). Reds at ~90s on the deadlock
  # (drbd-services@r0.target Before=drbd-reactor.service serializes the dying reactor's own promote
  # behind its stop), greens in ms once reactor.pause defuses that override. Debug tag; NOT nightly.
  reactorPauseDeadlock = import ./reactor-pause-deadlock.nix {
    inherit pkgs guestDisk netWrap;
    driver = driverPkg;
  };

  # V3.1d: the cloud witness reached only through the mTLS auth proxy, on the loopback-label
  # addressing scheme. Real DRBD across separate kernels (so a nixosTest, not a netns rig); the
  # quorum-through-the-relay proof went durably green (5/5, ~56s) 2026-07-23 -> promoted to nightly.
  witnessProxy = import ./witness-proxy.nix { inherit pkgs guestModule; };

  # V3.1b(1)+(2): quorum stability under GRAY failure + reconnect stampede -- the V3.1d relay + full
  # HA stack (promoter/VIP) + tc-netem on the witness WAN leg. Debug tag (slow >=60s holds + flaps);
  # asserts the 2-anchor cluster is immune to witness-hop degradation/flap and records the degradation
  # point + reconnect time. Shared relay topology in witness-proxy-topology.nix.
  witnessProxyGray = import ./witness-proxy-gray.nix { inherit pkgs guestModule; };

  # V3.1b(3): the B.15 refuse-to-promote fail-safe over a DEGRADED-THEN-LOST witness (netem ramp
  # through the relay, not a clean block) -- kill an anchor with the witness gone, assert the lone
  # survivor at 1/3 refuses to promote (break-only). Debug tag.
  witnessProxyFence = import ./witness-proxy-fence.nix { inherit pkgs guestModule; };

  # V3.6c (vi): the cloud witness reached over the HOST-SIDE forwarder across a private guest↔host
  # link (the eth3 tap), not the V3.1d fully-loopback scheme -- the routing proof the host-side
  # placement (iii-c) rests on: DRBD binding a non-loopback on-link tap source reaches the forwarder
  # through the mTLS relay with no martian drop. Three plain nodes + a private vlan (no nested KVM --
  # the fact is pure routing + source-bind). Went green first run (2m2s, 2026-07-26) -> nightly drbd tag.
  witnessTapLink = import ./witness-tap-link.nix { inherit pkgs guestModule; };

  # V1.2/V1.6 upgrade + TLS-serving mechanism tests. Hermetic nixosTests on the
  # dummy guest (like the DRBD net), but each boots a multi-node cluster with
  # pre-staged images — converge-payload alone runs ~6 min.
  convergeAtPromotion = import ./converge-at-promotion.nix { inherit pkgs guestModule; };
  convergePayload = import ./converge-payload.nix { inherit pkgs guestModule; };
  rollingUpdate = import ./rolling-update.nix { inherit pkgs guestModule; };
  tlsServing = import ./tls-serving.nix { inherit pkgs guestModule; };

  # V2.0k: the cloud store's real-PG test + schema-drift gate, and the shared
  # regen-schema mechanism (also surfaced as the `nix run .#regen-schema` app).
  storeBits = import ./store.nix { inherit pkgs; };

  # V3.6a de-risk: the relocatable qemu bundle (runs on a host with no /nix/store) + its proof.
  qemuBundle = import ./qemu-bundle.nix { inherit pkgs; };

  # B.29 de-risk: a whole self-hosted NetBird control plane (management + signal, no IdP
  # software, our cloud signing the JWTs) with the product's real overlay seam enrolling
  # against it. Answers "what does it take to run one" + proves per-home account isolation.
  netbirdSelfhost = import ./netbird-selfhost.nix { inherit pkgs; };

  # V3.6a (c): the machine report card on a real host (the free-local install gate).
  reportCard = import ./report-card.nix { inherit pkgs; agent = agentPkg; };

  # The bridge FALLBACK substrate -- a pure DELTA over installMacvtap since B.40: the NIC enslave,
  # the host-IP move, and a clean abort at that irreversible step. Nothing mode-independent lives
  # here, so it is a clean delete whenever the fallback goes.
  installBridge = import ./install-bridge.nix {
    inherit pkgs guestDisk;
    agent = agentPkg;
    qemuBundle = qemuBundle.bundle;
  };

  # V3.6a (b) + (d), on the DEFAULT macvtap substrate (§5): the whole free-local `curl | sh` install
  # -> green, proven by an OFF-BOX LAN client reaching the payload at the VIP, using the bundled
  # qemu (no distro qemu) + a nested guest; plus the cattle/pet reinstall (B.22b). B.40 moved that
  # mode-independent chain here from the bridge test, so the default substrate carries it.
  installMacvtap = import ./install-macvtap.nix {
    inherit pkgs guestDisk;
    agent = agentPkg;
    qemuBundle = qemuBundle.bundle;
  };
in
{
  # The hermetic mechanism tests, grouped into tags. flake.nix turns each group into
  # a buildable aggregate (`.#drbd` … `.#all`) + a flat `.#tests.<name>`.
  tags = {
    # The DRBD failover net (7 topologies): bring-up, promote, failover, fence,
    # witness, and minority-refuses-to-promote (quorum). The fast mechanism core.
    drbd = {
      guest-drbd9 = import ./guest-drbd9.nix { inherit pkgs guestModule; };
      drbd-replicate = import ./drbd-replicate.nix { inherit pkgs guestModule; };
      drbd-promote = import ./drbd-promote.nix { inherit pkgs guestModule; };
      drbd-failover = import ./drbd-failover.nix { inherit pkgs guestModule; };
      drbd-fence = import ./drbd-fence.nix { inherit pkgs guestModule; };
      drbd-witness = import ./drbd-witness.nix { inherit pkgs guestModule; };
      drbd-witness-loss = import ./drbd-witness-loss.nix { inherit pkgs guestModule; };
      single-node-promoter = import ./single-node-promoter.nix { inherit pkgs guestModule; }; # V2.0a: peer-less mode
      runtime-join = import ./runtime-join.nix { inherit pkgs guestModule; }; # V3.6b: grow single-node -> 3-node mesh at runtime
      drbd-loopback-path = import ./drbd-loopback-path.nix { inherit pkgs guestModule; }; # V3.1d gating experiment
      witness-proxy = witnessProxy; # V3.1d: DRBD quorum through the mTLS cloud-witness relay
      witness-tap-link = witnessTapLink; # V3.6c(vi): host-side forwarder over the guest↔host tap link
    };

    # V1.2/V1.6 OS/payload rolling upgrade + TLS-serving (multi-node, staged images).
    upgrade = {
      converge-at-promotion = convergeAtPromotion;
      converge-payload = convergePayload;
      rolling-update = rollingUpdate;
      tls-serving = tlsServing;
    };

    # Real Home Assistant in the payload slot (2.4 GB image boot).
    ha = {
      ha-payload = haPayload;
      ha-failover = haFailover;
      ha-upgrade = haUpgrade; # V3.2b: real recorder schema migration through the upgrade
      ha-upgrade-rollback = haUpgradeRollback; # V3.2d: real regression trips the gate → {code+data} rollback
      ha-backup = haBackup; # V3.3: off-site encrypted .storage backup + restore
    };

    # Agent-in-the-loop (DESIGN §9.3): the agent drives a real guest under *nested*
    # QEMU over the virtio-serial channel. Needs nested KVM.
    integration = {
      agent-bringup = agentBringup;
      agent-readopt = agentReadopt; # V3.4a: an agent restart re-adopts the running guest (DESIGN §8.8)
      agent-deadman = agentDeadman; # V3.4d: a lone node holds (never self-outages) when its agent dies
      managed-upgrade = managedUpgrade;
      converge-system = convergeSystem;
      maintenance-contract = maintenanceContract;
    };

    # V2.0k: cloud/store vs a live single-node PG + the schema-drift gate. Light
    # (~one PG-service VM boot), so it rides `.#all` as its own tag.
    store = {
      store = storeBits.test;
    };

    # V3.4b: the frozen host-agent self-update pivot (Type=notify commit/revert gate).
    # Hermetic — one VM, no nested guest, so it rides `.#all`.
    selfupdate = {
      agent-selfupdate = agentSelfupdate;
    };

    # V3.6a: the free-local install path. qemu-bundle proves the relocatable qemu bundle runs
    # with /nix/store masked (the stock-host condition). Hermetic — one VM, rides `.#all`.
    install = {
      qemu-bundle = qemuBundle.test;
      report-card = reportCard;
      install-macvtap = installMacvtap; # DEFAULT substrate: curl|sh -> green, off-box VIP reach, cattle/pet reinstall
      install-bridge = installBridge; # the bridge FALLBACK delta: NIC enslave + host-IP move (B.40 rename)
    };

    # Debug harnesses — deliberately EXCLUDED from allTests / the nightly `.#all` (flake.nix
    # merges this into the flat `.#tests.*` only). Run by hand in a repro loop.
    debug = {
      # B.29: the self-hosted overlay control plane. A de-risk spike, not yet a guard --
      # it stays out of the nightly until it has been durably green (the witness-proxy
      # precedent), and its subject is a decision we have not built on yet.
      netbird-selfhost = netbirdSelfhost;
      reactor-pause-deadlock = reactorPauseDeadlock;
      witness-proxy-gray = witnessProxyGray; # V3.1b(1)+(2): gray-failure sweep + reconnect stampede
      witness-proxy-fence = witnessProxyFence; # V3.1b(3): B.15 refuse-to-promote over a degraded link
    };
  };

  # Build artifacts (NOT tests): the product agent binary, the bootable guest qcow2,
  # and the nested-test driver. Consumed by the fleet (flake fleetArgs) + demo scripts,
  # so they stay reachable by name (`.#artifacts.<name>`).
  artifacts = {
    guest-disk = guestDisk;
    agent = agentPkg;
    driver = driverPkg;
    qemu-bundle = qemuBundle.bundle; # V3.6a: the relocatable qemu the free-local installer ships
    net-wrap = netWrap; # V3.6d macvtap launch wrapper; the fleet (B.39) runs on it too
  };

  # The regen-schema mechanism, surfaced so flake.nix can expose `nix run .#regen-schema`.
  regenSchema = storeBits.regenSchema;

  # The V2.5b backup app, surfaced so flake.nix can expose `nix run .#backup-store`.
  backupStore = storeBits.backupStore;

  # The migration runner, surfaced so flake.nix can expose `nix run .#migrate-store` -- the
  # V2.5d deploy's separate, controlled migration step (decoupled from controller boot).
  migrateStore = storeBits.migrate;

  # The V3.5a hand-provisioning tool, surfaced so flake.nix can expose `nix run .#provision-tenant`.
  provisionTenant = storeBits.provisionTenant;
}
