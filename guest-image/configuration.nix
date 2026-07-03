# Briard VM unit image.
#
# The workload + DRBD 9 + drbd-reactor run *inside* this VM; the host agent runs
# outside it (the host/payload boundary, PROTOTYPE §5). drbd-reactor's promoter
# drives the ordered failover unit {DRBD-primary → data mount → payload → VIP}
# on whichever node holds the DRBD primary role (DESIGN §2). The per-resource
# promoter rules are supplied per-deployment as a snippet in /etc/drbd-reactor.d
# (the agent writes them in prod, PROTOTYPE §6; the harness writes them in tests),
# so this image stays generic and the daemon is idle until one appears.
{ config, pkgs, lib, ... }:
let
  btrfsRoot = "/var/lib/briard"; # the DRBD btrfs volume mount
  dataDir = "${btrfsRoot}/dummy"; # the dummy's data == a subvolume under the root (§5)
  snapDir = "${btrfsRoot}/.snapshots"; # pre-upgrade snapshots, siblings of the data subvolume (§7.4)
  vip = "192.168.1.100"; # v0 fixed service VIP (baked, not a knob — AGENTS §3)
  # v0 bake: eth1 is the nixosTest L2 segment. In production the VIP rides the
  # real bridged interface (name differs; the agent determines it) — DESIGN §3.
  vipDev = "eth1";

  # The payload as a pinned OCI image (§8.5): production runs services as
  # containers in the unit, not native processes. The dummy is the first to use
  # the slot; HA and others follow the same model. Built locally (no registry).
  dummyImage = pkgs.dockerTools.buildImage {
    name = "briard-dummy";
    tag = "v0";
    config.Cmd = [ "${pkgs.dummy-service}/bin/dummy-service" ];
  };
in
{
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
        btrfs subvolume show ${dataDir} >/dev/null 2>&1 || btrfs subvolume create ${dataDir}
        mkdir -p ${snapDir}
      '';
      ExecStop = "${pkgs.util-linux}/bin/umount ${btrfsRoot}";
    };
  };

  # 2. payload — the dummy as a pinned OCI container (§8.5), Podman-managed, its
  #    data dir bind-mounted from the DRBD mount and host-networked so it answers
  #    at the VIP. Promoter-driven (podman-briard-payload.service) → runs only on
  #    the primary. HA slots into this same container model later.
  virtualisation.oci-containers = {
    backend = "podman";
    containers.briard-payload = {
      image = "briard-dummy:v0";
      imageFile = dummyImage;
      volumes = [ "${dataDir}:${dataDir}" ];
      extraOptions = [ "--network=host" ];
    };
  };
  systemd.services.podman-briard-payload.wantedBy = lib.mkForce [ ];

  # 3. vip — claim the service address and gratuitous-ARP it so the L2 segment
  #    learns its (new) home. v0 uses a fixed VIP; the agent supplies it in prod.
  systemd.services.briard-vip = {
    description = "Briard service VIP";
    wantedBy = [ ];
    path = [ pkgs.iproute2 pkgs.iputils ];
    serviceConfig = {
      Type = "oneshot";
      RemainAfterExit = true;
      # Bring the service NIC up first (the framework brings eth1 up for the
      # nixosTests; a disk-image guest's NIC may still be down). Idempotent.
      ExecStartPre = "${pkgs.iproute2}/bin/ip link set dev ${vipDev} up";
      ExecStart = "${pkgs.iproute2}/bin/ip addr add ${vip}/24 dev ${vipDev}";
      ExecStartPost = "-${pkgs.iputils}/bin/arping -A -c 1 -I ${vipDev} ${vip}";
      ExecStop = "${pkgs.iproute2}/bin/ip addr del ${vip}/24 dev ${vipDev}";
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
}
