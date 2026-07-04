{
  description = "Briard — managed, highly-available home automation";

  inputs.nixpkgs.url = "github:NixOS/nixpkgs/nixos-26.05";

  outputs = { self, nixpkgs }:
    let
      systems = [ "x86_64-linux" "aarch64-linux" ];
      forAllSystems = f:
        nixpkgs.lib.genAttrs systems (system: f nixpkgs.legacyPackages.${system});
      # x86_64 pkgs with our overlay (drbd/drbd-reactor/dummy), shared by the tests.
      pkgsX = import nixpkgs {
        system = "x86_64-linux";
        overlays = [ self.overlays.default ];
      };
      tests = import ./test-harness/outputs.nix {
        inherit nixpkgs;
        pkgs = pkgsX;
        overlay = self.overlays.default;
      };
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
        # HA as a digest-pinned upstream OCI image — the real payload (M1.1).
        home-assistant-image = final.callPackage ./guest-image/pkgs/home-assistant-image { };
      };

      packages = forAllSystems (pkgs: {
        drbd-reactor = pkgs.callPackage ./guest-image/pkgs/drbd-reactor { };
        dummy-service = pkgs.callPackage ./dummy-service/package.nix { };
        home-assistant-image = pkgs.callPackage ./guest-image/pkgs/home-assistant-image { };
      });

      # The guest VM image (S0.5): NixOS + DRBD 9 + drbd-reactor + payload slot.
      # `guest` runs the default (dummy) payload; `guest-ha` selects HA (M1.1).
      nixosConfigurations.guest = nixpkgs.lib.nixosSystem {
        system = "x86_64-linux";
        modules = [
          { nixpkgs.overlays = [ self.overlays.default ]; }
          ./guest-image/configuration.nix
        ];
      };
      nixosConfigurations.guest-ha = nixpkgs.lib.nixosSystem {
        system = "x86_64-linux";
        modules = [
          { nixpkgs.overlays = [ self.overlays.default ]; }
          ./guest-image/ha-guest.nix
        ];
      };

      # nixosTests + the nested integration harness live in test-harness/outputs.nix.
      # checks = the DRBD net (nightly + local pre-merge gate). haChecks + integration
      # are heavy custom outputs, aggregated into `heavy` — the manual/dev-machine tier
      # (`nix build .#heavy`) kept off GitHub nightly. See that file / DESIGN §9.2.
      checks.x86_64-linux = tests.checks;
      haChecks.x86_64-linux = tests.haChecks;
      integration = tests.integration;
      heavy = tests.heavy;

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
