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
        drbd-reactor = final.callPackage ./unit-image/pkgs/drbd-reactor { };
        dummy-service = final.callPackage ./dummy-service/package.nix { };
      };

      packages = forAllSystems (pkgs: {
        drbd-reactor = pkgs.callPackage ./unit-image/pkgs/drbd-reactor { };
        dummy-service = pkgs.callPackage ./dummy-service/package.nix { };
      });

      # The VM unit image (S0.5): NixOS + DRBD 9 + drbd-reactor + payload slot.
      nixosConfigurations.unit = nixpkgs.lib.nixosSystem {
        system = "x86_64-linux";
        modules = [
          { nixpkgs.overlays = [ self.overlays.default ]; }
          ./unit-image/configuration.nix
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
          unitModule = ./unit-image/configuration.nix;
        in
        {
          unit-drbd9 = import ./test-harness/unit-drbd9.nix { inherit pkgs unitModule; };
          drbd-replicate = import ./test-harness/drbd-replicate.nix { inherit pkgs unitModule; };
          drbd-promote = import ./test-harness/drbd-promote.nix { inherit pkgs unitModule; };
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
