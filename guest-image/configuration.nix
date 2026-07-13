# Briard VM unit image.
#
# The workload + DRBD 9 + drbd-reactor run *inside* this VM; the host agent runs
# outside it (the host/payload boundary, V0 §5). drbd-reactor's promoter
# drives the ordered failover unit {DRBD-primary → data mount → payload → VIP}
# on whichever node holds the DRBD primary role (DESIGN §2). The per-resource
# promoter rules are supplied per-deployment as a snippet in /etc/drbd-reactor.d
# (the agent writes them in prod, V0 §6; the harness writes them in tests),
# so this image stays generic and the daemon is idle until one appears.
{ config, pkgs, lib, ... }:
let
  btrfsRoot = "/var/lib/briard"; # the DRBD btrfs volume mount
  snapDir = "${btrfsRoot}/.snapshots"; # pre-upgrade snapshots, siblings of the data subvolume (§7.4)
  tlsDir = "${btrfsRoot}/tls"; # cert/key on the DRBD volume (replicated, survive failover — V1.6a)
  # The code identity the data was written by, stored on the replicated volume so it
  # travels with the data (§7.7). Two forms, both read by a promoting node before it
  # serves (converge-at-promotion):
  #   codeIdFile — the *system* closure store path (whole-VM OS; the rare, heavy case).
  #   imagePinFile — the *payload* OCI image ref (the PRIMARY case: the payload is what
  #     writes the service data, so its image is the data-format identity — §7.7's
  #     "per-service OCI digest". Converging it is re-creating the container from the
  #     pinned image, no OS switch; content-addressed, so it's node-independent).
  # Empty/absent => no pin (the pre-V1.2 path is unchanged).
  codeIdFile = "${btrfsRoot}/.code-system";
  imagePinFile = "${btrfsRoot}/.payload-image";
  # The local tag the payload container actually runs. Warm-load points it at the baked
  # default; converge re-points it at the data's pinned image (or refuses). So "which
  # image serves" is a promotion-time decision, not baked into the unit.
  serveImage = "briard-payload:serve";
  vip = "192.168.1.100"; # v0 fixed service VIP (baked, not a knob — AGENTS §3)
  # The VIP's *device* is agent-determined in prod (net.configure writes VIP_DEV
  # to vipEnvPath — DESIGN §3). This baked default is the fallback: the nixosTest
  # framework (VIP co-located with DRBD on eth1) and single-node/legacy guests
  # (their lone NIC is eth1) both use it; a data node's agent overrides to eth2.
  vipDev = "eth1";
  vipEnvPath = "/run/briard/vip.env";

  cfg = config.briard.payload;

  # The dummy as a pinned OCI image (§8.5): the default payload, built locally
  # (no registry). The real payload (Home Assistant, M1.1) is selected by
  # importing ./ha-payload.nix, which points briard.payload at the digest-pinned
  # upstream image — so the DRBD/upgrade mechanism tests keep running on the
  # deterministic dummy while HA rides the identical slot.
  dummyImage = pkgs.dockerTools.buildImage {
    name = "briard-dummy";
    tag = "v0";
    config.Cmd = [ "${pkgs.dummy-service}/bin/dummy-service" ];
  };
in
{
  # The payload slot as a NixOS option so the same guest image serves either the
  # dummy (default → every existing test unchanged) or HA, without forking the
  # DRBD/promoter/VIP scaffolding around it. Only the container image + where its
  # data subvolume lands and mounts differ; the unit name (briard-payload) stays
  # fixed so the promoter snippet and the host agent's ServiceSpec are payload-agnostic.
  options.briard.payload = {
    image = lib.mkOption {
      type = lib.types.str;
      default = "briard-dummy:v0";
      description = "OCI image ref the payload container runs (name:tag).";
    };
    imageFile = lib.mkOption {
      type = lib.types.package;
      default = dummyImage;
      description = "The image tarball loaded for `image` (a dockerTools derivation).";
    };
    dataDir = lib.mkOption {
      type = lib.types.str;
      default = "${btrfsRoot}/dummy";
      description = "The payload's data as a btrfs subvolume under the DRBD mount (§5); snapshot/restore target (§7.4).";
    };
    mountPath = lib.mkOption {
      type = lib.types.str;
      default = cfg.dataDir;
      description = "Where dataDir is bind-mounted inside the container (dummy: same path; HA: /config).";
    };
    stagedImages = lib.mkOption {
      type = lib.types.listOf lib.types.package;
      default = [ ];
      description = ''
        Extra payload image tarballs pre-staged into local podman storage at boot
        (V1.2/§7.7): warm-standby *upgrade targets* a rolling update can pin without a
        pull on the failover path. Each is a dockerTools image derivation; being
        referenced here bakes it into the disk closure. The serving image is unchanged
        (converge/warm still decide what :serve points at) — these are just resident and
        ready for `payload.pin`. Empty by default (the base image ships no upgrade target).
      '';
    };
  };

  config = {
    system.stateVersion = "26.05";

    # DRBD 9: the out-of-tree 9.2.16 module (the one with quorum — DESIGN §2/§8.2),
    # built against the default 6.18 LTS kernel and loaded at boot. /proc/drbd then
    # reports a 9.x module.
    boot.extraModulePackages = [ config.boot.kernelPackages.drbd ];
    boot.kernelModules = [ "drbd" ];

    # The DRBD kernel module shells out to a userland helper on some events; its
    # built-in default (/sbin/drbdadm) doesn't exist on NixOS, so point it at ours.
    # (We don't enable services.drbd — its boot-time `drbdadm up all` fights our
    # per-resource, agent-fired drbd@<res>.target bring-up — but adopt this bit.)
    boot.extraModprobeConfig = ''
      options drbd usermode_helper=${pkgs.drbd}/bin/drbdadm
    '';

    environment.systemPackages = [
      pkgs.drbd # userland: drbdadm, drbdsetup
      pkgs.drbd-reactor # failover orchestrator (in-repo package — DESIGN §8.2)
    ];

    # drbd-reactor daemon: runs from boot watching DRBD, idle until a promoter
    # snippet for some resource is dropped into /etc/drbd-reactor.d.
    environment.etc."drbd-reactor.toml".text = ''
      snippets = "/etc/drbd-reactor.d"
    '';
    systemd.tmpfiles.rules = [ "d /etc/drbd-reactor.d 0755 root root -" ];

    # DEBUG (B.20, temporary — REVERT): forward the journal to the serial console for
    # systemd's own job messages, plus a watchdog that dumps the state needed to see the
    # enter-maintenance hang: process wait-channels (what the reactor/systemctl block on),
    # pending systemd jobs, the reactor cgroup, and unit state. Each probe is `timeout`ed
    # so a wedged PID1 shows as TIMEOUT (a signal) instead of freezing the watchdog.
    services.journald.extraConfig = "ForwardToConsole=yes\nMaxLevelConsole=info";
    systemd.services.b20-watchdog = {
      wantedBy = [ "multi-user.target" ];
      path = [ pkgs.procps pkgs.coreutils pkgs.systemd pkgs.util-linux pkgs.drbd ];
      serviceConfig.Type = "simple";
      script = ''
        exec > /dev/console 2>&1
        while true; do
          echo "===B20=== $(date +%s.%N)"
          # Did reactor.pause even run? (its WriteFile marker) -- V2.0b paradox.
          if [ -e /run/briard-maintenance ]; then echo "MARKER=PRESENT"; else echo "MARKER=ABSENT"; fi
          # Is the reactor actually paused, and is the data mount's service up?
          printf 'IS-ACTIVE reactor=%s data=%s payload=%s vip=%s\n' \
            "$(systemctl is-active drbd-reactor.service 2>&1)" \
            "$(systemctl is-active briard-data.service 2>&1)" \
            "$(systemctl is-active podman-briard-payload.service 2>&1)" \
            "$(systemctl is-active briard-vip.service 2>&1)"
          # Is the DRBD volume mounted, did it demote, does the subvolume exist?
          if mount | grep -q ' /var/lib/briard '; then echo "MOUNT=yes"; else echo "MOUNT=NO"; fi
          echo "ROLE=$(timeout 5 drbdadm role r0 2>&1)"
          echo "LS=$(ls -1 /var/lib/briard 2>&1 | tr '\n' ',')"
          ps -eo pid,stat,wchan:24,args | grep -iE 'drbd-reactor|systemctl|drbdsetup' | grep -v grep || true
          sleep 2
        done
      '';
    };

    systemd.services.drbd-reactor = {
      description = "drbd-reactor — DRBD failover orchestrator";
      wantedBy = [ "multi-user.target" ];
      after = [ "network.target" ];
      path = [ pkgs.drbd pkgs.systemd ]; # drbdsetup/drbdadm + systemd management
      serviceConfig = {
        Type = "notify";
        ExecStart = "${pkgs.drbd-reactor}/bin/drbd-reactor";
        Restart = "on-failure";
      };
    };

    # Stock DRBD systemd integration: drbd-reactor's promoter drives drbd-utils'
    # own drbd-promote@ / drbd-services@ units and the drbd@.target bring-up chain
    # (DESIGN §2, §15) — the tested upstream units, not hand-rolled ones (the
    # overlay patches nixpkgs' drbd to install them; see flake.nix). NixOS loads
    # them but starts nothing until the agent (or, in tests, the harness) writes a
    # .res and fires drbd@<res>.target; promotion is then drbd-reactor's.
    systemd.packages = [ pkgs.drbd ];
    services.udev.packages = [ pkgs.drbd ]; # DRBD udev rules (/dev/drbd/by-res symlinks + perms)

    # The ordered failover unit. Each piece has wantedBy = [] so it never starts on
    # its own — drbd-reactor starts them, in this order, only after it has promoted
    # the resource, and stops them in reverse on demote. So they run on the primary
    # and nowhere else.

    # 1. data — mount the replicated DRBD device, formatting it on first use.
    systemd.services.briard-data = {
      description = "Briard data volume (DRBD device, mounted on the primary)";
      wantedBy = [ ];
      path = [ pkgs.util-linux pkgs.btrfs-progs ];
      serviceConfig = {
        Type = "oneshot";
        RemainAfterExit = true;
        ExecStart = pkgs.writeShellScript "briard-data-up" ''
          set -eu
          mkdir -p ${btrfsRoot}
          # Format on first use only: a blank DRBD device has no fs signature.
          # btrfs for CoW snapshots -- the atomic {data} half of rollback, and they
          # replicate with the volume (DESIGN §5 / §7.4).
          if ! blkid /dev/drbd0 >/dev/null 2>&1; then
            mkfs.btrfs -f /dev/drbd0
          fi
          mount /dev/drbd0 ${btrfsRoot}
          # First use: the payload's data as a real subvolume (so a pre-upgrade snapshot
          # can delete+re-create it, M3.1 data.restore) + a sibling snapshots dir. Both
          # replicate with the volume, so they survive failover. Idempotent.
          btrfs subvolume show ${cfg.dataDir} >/dev/null 2>&1 || btrfs subvolume create ${cfg.dataDir}
          mkdir -p ${snapDir}
        '';
        ExecStop = "${pkgs.util-linux}/bin/umount ${btrfsRoot}";
      };
    };

    # 2. payload — the workload as a pinned OCI container (§8.5), Podman-managed,
    #    its data dir bind-mounted from the DRBD mount and host-networked so it
    #    answers at the VIP. Promoter-driven (podman-briard-payload.service) → runs
    #    only on the primary. The dummy and HA share this slot; only briard.payload
    #    differs. No `cmd` override — each image carries its own entrypoint (the
    #    dummy's baked Cmd; HA's /init s6 supervisor).
    virtualisation.oci-containers = {
      backend = "podman";
      containers.briard-payload = {
        image = serveImage; # not cfg.image: converge/warm decide which image :serve points at
        imageFile = cfg.imageFile;
        volumes = [ "${cfg.dataDir}:${cfg.mountPath}" ];
        extraOptions = [ "--network=host" ];
      };
    };

    # Warm standby (§8.5): keep the pinned payload image resident in *every* node's
    # local podman storage, not just wherever the primary currently runs. A standby
    # is cold by default — the primary can hold the role for months — so without
    # this, promotion pays a cold multi-GB `podman load` *on the failover-critical
    # path*, defeating the point of synchronous HA (a fast takeover). This oneshot
    # runs at boot on all nodes (not promoter-gated), is idempotent, and re-fires
    # when a new generation pins a different image (restartTriggers). The image is
    # per-node *code* (§7.4), so it lives in node-local storage, never on the DRBD
    # volume. (v0 loads it from the closure-baked tar; the §13 registry-pull model
    # warms the same way — `podman pull` the digest on every node.)
    systemd.services.briard-payload-warm = {
      description = "Warm the pinned payload image into local podman storage (standby readiness)";
      wantedBy = [ "multi-user.target" ];
      restartTriggers = [ cfg.imageFile ];
      path = [ pkgs.podman ];
      serviceConfig = {
        Type = "oneshot";
        RemainAfterExit = true;
        ExecStart = pkgs.writeShellScript "briard-payload-warm" ''
          set -eu
          podman image exists ${cfg.image} || podman load -i ${cfg.imageFile}
          # Point the serve tag at the baked default; converge may re-point it (§7.7).
          podman tag ${cfg.image} ${serveImage}
        '';
      };
    };

    # Pre-stage upgrade-target images (V1.2/§7.7): a rolling update pins an image the
    # data was written by, and converge/UpgradePayload only ever *select* (retag) —
    # never build/pull — on the failover path. So the target must already be resident.
    # This oneshot warms every briard.payload.stagedImages tarball into local podman
    # storage at boot, the warm-standby that (in prod) a `podman pull` of the published
    # digest does before the rollout. Idempotent; independent of which image serves.
    systemd.services.briard-payload-stage = lib.mkIf (cfg.stagedImages != [ ]) {
      description = "Pre-stage upgrade-target payload images into local podman storage (V1.2)";
      wantedBy = [ "multi-user.target" ];
      after = [ "briard-payload-warm.service" ];
      path = [ pkgs.podman ];
      serviceConfig = {
        Type = "oneshot";
        RemainAfterExit = true;
        ExecStart = pkgs.writeShellScript "briard-payload-stage" ''
          set -eu
          ${lib.concatMapStringsSep "\n" (img: "podman load -i ${img}") cfg.stagedImages}
        '';
      };
    };

    # Converge-at-promotion (§7.7): before the payload serves, reconcile this node's
    # running code to the code identity the data carries (codeIdFile, replicated). The
    # data is ground truth for "what code should run here" — same reconcile-from-DRBD
    # pattern as the reactor reading role. Ordered after the volume mount (must read
    # the file) and required by the payload, so on a mismatch the payload can't serve
    # until this converges — or, if the required bits aren't staged, this REFUSES (exit
    # non-zero) so the node defers instead of serving old code against new-format data.
    # Empty/absent codeIdFile or an already-matching system => proceed (no-op) — the
    # single-node/pre-V1.2 path is unchanged.
    systemd.services.briard-converge = {
      description = "Converge code to the data's replicated code identity (DESIGN §7.7)";
      wantedBy = [ ];
      after = [ "briard-data.service" "briard-payload-warm.service" ];
      requires = [ "briard-data.service" ];
      path = [ pkgs.nix pkgs.coreutils pkgs.podman ];
      serviceConfig = {
        Type = "oneshot";
        RemainAfterExit = true;
        ExecStart = pkgs.writeShellScript "briard-converge" ''
          set -eu

          # 0. Defer while the host is running a managed op (upgrade/rollback). The host
          #    drives the generation switch itself (os.switch), so an autonomous converge
          #    here would race it on the nix profile lock and can tear down the data mount
          #    (V2.0b). The marker is node-local (/run), set/cleared by the host around the
          #    op via reactor pause/resume (guestagent maintenanceMarker). §7.7 "coordinate
          #    with the orchestrator, don't fight it" — the promoter already honours this.
          if [ -e /run/briard-maintenance ]; then
            echo "briard-converge: host-managed op in progress, deferring" >&2
            exit 0
          fi

          # 1. Payload image (§7.7 per-service OCI digest) — the PRIMARY data-format
          #    identity: the payload writes the service data, so a promoting node must
          #    run the image the data was written by. Content-addressed, pre-staged on
          #    every node by the warm-load, so this is a select (a local retag), never a
          #    build/pull on the failover path. Re-point the serve tag, or refuse.
          pin=$(cat ${imagePinFile} 2>/dev/null || true)
          if [ -n "$pin" ]; then
            if podman image exists "$pin"; then
              podman tag "$pin" ${serveImage}
            else
              echo "briard-converge: pinned payload image $pin not staged; refusing to promote" >&2
              exit 1 # fail-safe: defer rather than serve stale code against new-format data
            fi
          fi

          # 2. System closure (§7.7 global subvol) — the rare, heavy OS case. Switch to
          #    the pre-staged generation the data expects, or refuse. (The switch branch
          #    needs a hostname-independent image, so it's exercised on the fleet/disk
          #    tier, not the framework; the refuse branch is proven hermetically.)
          req=$(cat ${codeIdFile} 2>/dev/null || true)
          cur=$(readlink -f /run/current-system)
          if [ -n "$req" ] && [ "$req" != "$cur" ]; then
            if [ -e "$req" ]; then
              nix-env -p /nix/var/nix/profiles/system --set "$req"
              "$req"/bin/switch-to-configuration switch
            else
              echo "briard-converge: required system $req is not staged; refusing to promote" >&2
              exit 1
            fi
          fi
          exit 0 # code matches the data (or nothing pinned) -> serve
        '';
      };
    };

    # Promoter-driven (runs only on the primary), but ordered after the warm-load so
    # a promotion can't race it into a cold load — on an already-warm survivor this
    # is instant, so it costs nothing at failover; on a node's first-ever boot it
    # waits for the one load that has to happen sometime anyway. Also gated on
    # briard-converge: the payload must not serve until the code matches the data (§7.7).
    systemd.services.podman-briard-payload = {
      wantedBy = lib.mkForce [ ];
      after = [ "briard-payload-warm.service" "briard-converge.service" ];
      wants = [ "briard-payload-warm.service" ];
      requires = [ "briard-converge.service" ];
    };

    # 3. vip — claim the service address and gratuitous-ARP it so the L2 segment
    #    learns its (new) home. v0 uses a fixed VIP address; the *device* is
    #    agent-determined (net.configure writes VIP_DEV to ${vipEnvPath}), because
    #    the two-subnet layout (§3) puts the VIP on eth1 on a single-node/legacy
    #    guest but eth2 on a data node (DRBD takes eth1). VIP_DEV falls back to the
    #    baked default when the agent hasn't set it -- the file overrides Environment.
    systemd.services.briard-vip = {
      description = "Briard service VIP";
      wantedBy = [ ];
      path = [ pkgs.iproute2 pkgs.iputils ];
      serviceConfig = {
        Type = "oneshot";
        RemainAfterExit = true;
        Environment = "VIP_DEV=${vipDev}";
        EnvironmentFile = "-${vipEnvPath}";
        # Bring the service NIC up first (the framework brings the NIC up for the
        # nixosTests; a disk-image guest's NIC may still be down). Idempotent.
        ExecStartPre = "${pkgs.iproute2}/bin/ip link set dev $VIP_DEV up";
        ExecStart = "${pkgs.iproute2}/bin/ip addr add ${vip}/24 dev $VIP_DEV";
        ExecStartPost = "-${pkgs.iputils}/bin/arping -A -c 1 -I $VIP_DEV ${vip}";
        ExecStop = "${pkgs.iproute2}/bin/ip addr del ${vip}/24 dev $VIP_DEV";
      };
    };

    # 4. tls — terminate HTTPS at the VIP and reverse-proxy to the payload (V1.6a). Woven
    #    into the promoter chain via briard-vip (wantedBy + partOf), NOT the drbd-reactor
    #    start-list — so it tracks the primary role (up on promote, down on demote) without
    #    touching the reactor snippet, leaving the six DRBD mechanism tests untouched (same
    #    trick as briard-converge). Cert/key live on the DRBD volume (${tlsDir}) so they
    #    replicate + survive failover; the proxy hot-reloads them, so a renewal (V1.6b) is
    #    gap-free. wantedBy (not requires) => a missing cert never fails the VIP: :443 just
    #    doesn't answer until a cert exists, while :8080 keeps serving.
    systemd.services.briard-tls = {
      description = "Briard TLS terminator (HTTPS at the VIP -> payload)";
      wantedBy = [ "briard-vip.service" ];
      partOf = [ "briard-vip.service" ];
      after = [ "briard-vip.service" "podman-briard-payload.service" ];
      serviceConfig = {
        ExecStart = "${pkgs.tlsproxy}/bin/tlsproxy"
          + " -listen :443 -backend http://127.0.0.1:8080"
          + " -cert ${tlsDir}/fullchain.pem -key ${tlsDir}/key.pem";
        Restart = "on-failure";
        RestartSec = 2;
      };
    };

    # Lean, headless test image. The nixosTest / VM runner supplies the real boot
    # device + networking, so there is no bootloader/root device here.
    boot.loader.grub.enable = false;
    fileSystems."/" = {
      device = "/dev/vda";
      fsType = "ext4";
    };
    networking.firewall.enable = false;
  };
}
