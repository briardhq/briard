# A standalone bootable qcow2 of the guest image, for the agent's QEMU to boot
# via -drive (M5.3b). The framework-boot guest (configuration.nix) has no
# bootloader/root device; here we add grub + a partitioned root + virtio drivers
# and bake it into a disk with make-disk-image. This is the *bootstrap* artifact;
# field updates are incremental NixOS generation switches, not re-imaging (§8.5).
#
# For M3.3 the disk also carries a second, deliberately-broken system generation
# (the payload runs with BRIARD_BROKEN=1): its closure is baked in via
# system.extraDependencies so `os.switch` can activate it offline, and its store
# path is exposed as `.brokenSystem` for the managed-upgrade test to target.
#
# stageImages (default none) bakes extra payload image tarballs into the disk and warms
# them into podman at boot (briard.payload.stagedImages) — warm-standby upgrade targets a
# rolling update can pin without a pull on the failover path (V1.2/§7.7). Used by the
# fleet upgrade demo to pre-stage a v1 payload.
{ nixpkgs, pkgs, overlay, stageImages ? [ ] }:
let
  lib = nixpkgs.lib;
  briardAgent = pkgs.callPackage ../agent/package.nix { };

  # Common bootable-guest modules, shared by the good and broken generations so the
  # broken one is a minimal, honest delta (only the payload env differs).
  bootModule =
    { lib, modulesPath, ... }:
    {
      imports = [ "${modulesPath}/profiles/qemu-guest.nix" ]; # virtio_blk/pci/console in initrd
      networking.hostName = "guest"; # DRBD .res on-block name (matches the driver's NODE)
      boot.loader.grub = {
        enable = lib.mkForce true;
        device = "/dev/vda";
      };
      fileSystems."/" = lib.mkForce {
        device = "/dev/disk/by-label/nixos";
        fsType = "ext4";
      };
      boot.kernelParams = [
        "console=ttyS0" # serial console for debugging
        "net.ifnames=0" # predictable eth0/eth1 (the tapped service NIC -> eth1, the VIP)
      ];
      # Forward the journal to ttyS0 so the captured serial log shows systemd +
      # drbd-reactor activity during an upgrade (debugging M3.3).
      services.journald.extraConfig = "ForwardToConsole=yes\nMaxLevelConsole=info";

      # drbd.conf includes the .res files the agent drops at runtime into a
      # writable /etc/drbd.d (the framework drbd-* tests bake these via lib.nix).
      environment.etc."drbd.conf".text = ''include "/etc/drbd.d/*.res";'';
      systemd.tmpfiles.rules = [ "d /etc/drbd.d 0755 root root -" ];

      # The in-guest control agent: opens the virtio-serial port and serves the
      # host's bring-up/observe/upgrade verbs. PATH carries the tools those verbs shell
      # out to. (reactor.pause/resume use `systemctl` on drbd-reactor.service; the
      # daemon itself runs from its own unit, so drbd-reactor isn't needed here.)
      systemd.services.briard-guest-agent = {
        description = "Briard in-guest control agent (serves the host over virtio-serial)";
        wantedBy = [ "multi-user.target" ];
        after = [ "systemd-tmpfiles-setup.service" ];
        path = [
          pkgs.drbd # drbdadm/drbdsetup, for the drbd.* verbs
          pkgs.systemd # systemctl, for payload.* / reactor.* / os.switch
          pkgs.nix # nix-env, for os.switch
          pkgs.coreutils # readlink, for os.system
          pkgs.btrfs-progs # btrfs, for data.snapshot/restore
          pkgs.iproute2 # ip, for net.configure (the system/DRBD NIC)
          pkgs.podman # podman, for payload.pin (retag the serve image — §7.7)
        ];
        serviceConfig = {
          ExecStart = "${briardAgent}/bin/agent --guest";
          Restart = "on-failure";
          RestartSec = 1;
        };
      };
    };

  mkGuest =
    extraModules:
    lib.nixosSystem {
      system = "x86_64-linux";
      modules = [
        { nixpkgs.overlays = [ overlay ]; }
        ./configuration.nix
        bootModule
      ] ++ extraModules;
    };

  # The broken generation: identical, except the payload container runs with
  # BRIARD_BROKEN=1 (poisons its state + never healthy) — the M3.3 bad upgrade.
  brokenSys = mkGuest [
    { virtualisation.oci-containers.containers.briard-payload.environment.BRIARD_BROKEN = "1"; }
  ];
  brokenSystem = brokenSys.config.system.build.toplevel;

  # The good (running) generation, with the broken closure kept in its closure so it
  # is present on the disk for an offline `os.switch` (no substituter in the guest), and
  # any pre-staged upgrade-target payload images baked in + warmed at boot (V1.2).
  sys = mkGuest [
    {
      system.extraDependencies = [ brokenSystem ];
      briard.payload.stagedImages = stageImages;
    }
  ];

  image = import "${nixpkgs}/nixos/lib/make-disk-image.nix" {
    inherit lib pkgs;
    config = sys.config;
    format = "qcow2";
    partitionTableType = "legacy";
    diskSize = "auto";
    label = "nixos";
  };
in
# Surface the broken generation's store path alongside the image (a passthru attr on
# the derivation, via //, so `${guestDisk}/nixos.qcow2` and `nix build` still work)
# for the managed-upgrade test to pass as os.switch's target.
image // { inherit brokenSystem; }
