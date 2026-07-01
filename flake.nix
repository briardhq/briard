{
  description = "Briard — managed, highly-available home automation";

  inputs.nixpkgs.url = "github:NixOS/nixpkgs/nixos-26.05";

  outputs = { self, nixpkgs }:
    let
      systems = [ "x86_64-linux" "aarch64-linux" ];
      forAllSystems = f:
        nixpkgs.lib.genAttrs systems (system: f nixpkgs.legacyPackages.${system});
    in
    {
      # In-repo packages not in nixpkgs (DESIGN §8.2), surfaced as an overlay so
      # the unit image can reference them as pkgs.<name>.
      overlays.default = final: prev: {
        # nixpkgs builds drbd-utils but installs none of its systemd units
        # (systemd isn't a real build input, so configure can't detect the unit
        # dir). Enable them so drbd-reactor's promoter drives the *stock*
        # drbd-promote@ / drbd-services@ + bring-up (drbd@.target) units (DESIGN
        # §2). The units bake an absolute /lib/drbd/scripts shim path (so does
        # drbd-reactor), which the unit image provides via a tmpfiles symlink.
        drbd = prev.drbd.overrideAttrs (old: {
          configureFlags = (old.configureFlags or [ ]) ++ [ "--with-initscripttype=systemd" ];
          installFlags = (old.installFlags or [ ]) ++ [
            "systemdunitdir=/lib/systemd/system"
            "systemdpresetdir=/lib/systemd/system-preset"
          ];
        });
        drbd-reactor = final.callPackage ./guest-image/pkgs/drbd-reactor { };
        dummy-service = final.callPackage ./dummy-service/package.nix { };
      };

      packages = forAllSystems (pkgs: {
        drbd-reactor = pkgs.callPackage ./guest-image/pkgs/drbd-reactor { };
        dummy-service = pkgs.callPackage ./dummy-service/package.nix { };
      });

      # The guest VM image (S0.5): NixOS + DRBD 9 + drbd-reactor + payload slot.
      nixosConfigurations.guest = nixpkgs.lib.nixosSystem {
        system = "x86_64-linux";
        modules = [
          { nixpkgs.overlays = [ self.overlays.default ]; }
          ./guest-image/configuration.nix
        ];
      };

      # nixosTests (S0.6+). Linux-only; run on the x86_64 host. The test's pkgs
      # carries the overlay so the nodes get drbd-reactor (their nixpkgs.pkgs is
      # read-only under runNixOSTest).
      checks.x86_64-linux =
        let
          pkgs = import nixpkgs {
            system = "x86_64-linux";
            overlays = [ self.overlays.default ];
          };
          guestModule = ./guest-image/configuration.nix;
        in
        {
          guest-drbd9 = import ./test-harness/guest-drbd9.nix { inherit pkgs guestModule; };
          drbd-replicate = import ./test-harness/drbd-replicate.nix { inherit pkgs guestModule; };
          drbd-promote = import ./test-harness/drbd-promote.nix { inherit pkgs guestModule; };
          drbd-failover = import ./test-harness/drbd-failover.nix { inherit pkgs guestModule; };
          drbd-fence = import ./test-harness/drbd-fence.nix { inherit pkgs guestModule; };
          drbd-witness = import ./test-harness/drbd-witness.nix { inherit pkgs guestModule; };
        };

      # Integration: the real agent boots the real guest disk under nested QEMU and
      # drives bring-up. Heavy (nested VM + a multi-GB guest disk), so a *custom*
      # output, NOT a `check` -- `nix flake check` (CI) never runs it.
      #   nix build .#integration.guest-disk        (the bootable qcow2)
      #   nix build .#integration.agent-bringup -L  (the nested integration test)
      integration =
        let
          pkgs = import nixpkgs {
            system = "x86_64-linux";
            overlays = [ self.overlays.default ];
          };
          guestDisk = import ./guest-image/disk-image.nix {
            inherit nixpkgs pkgs;
            overlay = self.overlays.default;
          };
          driverPkg = pkgs.callPackage ./test-harness/driver/package.nix { };
        in
        {
          guest-disk = guestDisk;
          driver = driverPkg;
          agent-bringup = import ./test-harness/agent-bringup.nix { inherit pkgs guestDisk; driver = driverPkg; };
        };

      devShells = forAllSystems (pkgs: {
        # v0 dev shell: the Go toolchain + LSP/lint. Harness deps (qemu,
        # drbd-utils, nixosTest plumbing) get added with S0.5/S0.6.
        default = pkgs.mkShell {
          packages = with pkgs; [
            go
            gopls
            gotools # goimports, etc.
            go-tools # staticcheck
          ];
        };
      });
    };
}
