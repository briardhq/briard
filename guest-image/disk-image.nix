# A standalone bootable qcow2 of the guest image, for the agent's QEMU to boot
# via -drive (M5.3b). The framework-boot guest (configuration.nix) has no
# bootloader/root device; here we add grub + a partitioned root + virtio drivers
# and bake it into a disk with make-disk-image. This is the *bootstrap* artifact;
# field updates are incremental NixOS generation switches, not re-imaging (§8.5).
{ nixpkgs, pkgs, overlay }:
let
  lib = nixpkgs.lib;
  sys = lib.nixosSystem {
    system = "x86_64-linux";
    modules = [
      { nixpkgs.overlays = [ overlay ]; }
      ./configuration.nix
      (
        { lib, pkgs, modulesPath, ... }:
        let
          briardAgent = pkgs.callPackage ../agent/package.nix { };
        in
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

          # drbd.conf includes the .res files the agent drops at runtime into a
          # writable /etc/drbd.d (the framework drbd-* tests bake these via lib.nix).
          environment.etc."drbd.conf".text = ''include "/etc/drbd.d/*.res";'';
          systemd.tmpfiles.rules = [ "d /etc/drbd.d 0755 root root -" ];

          # The in-guest control agent: opens the virtio-serial port and serves the
          # host's bring-up/observe verbs. This is what makes a real guest
          # controllable (the drbd-* framework tests drive DRBD directly instead).
          systemd.services.briard-guest-agent = {
            description = "Briard in-guest control agent (serves the host over virtio-serial)";
            wantedBy = [ "multi-user.target" ];
            after = [ "systemd-tmpfiles-setup.service" ];
            path = [ pkgs.drbd pkgs.systemd ]; # drbdadm/drbdsetup + systemctl for the agent's exec
            serviceConfig = {
              ExecStart = "${briardAgent}/bin/agent --guest";
              Restart = "on-failure";
              RestartSec = 1;
            };
          };
        }
      )
    ];
  };
in
import "${nixpkgs}/nixos/lib/make-disk-image.nix" {
  inherit lib pkgs;
  config = sys.config;
  format = "qcow2";
  partitionTableType = "legacy";
  diskSize = "auto";
  label = "nixos";
}
