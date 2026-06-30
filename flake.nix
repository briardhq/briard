{
  description = "Briard — managed, highly-available home automation";

  inputs.nixpkgs.url = "github:NixOS/nixpkgs/nixos-unstable";

  outputs = { self, nixpkgs }:
    let
      systems = [ "x86_64-linux" "aarch64-linux" ];
      forAllSystems = f:
        nixpkgs.lib.genAttrs systems (system: f nixpkgs.legacyPackages.${system});
    in
    {
      # In-repo packages (things not in nixpkgs). See DESIGN §8.2.
      packages = forAllSystems (pkgs: {
        drbd-reactor = pkgs.callPackage ./unit-image/pkgs/drbd-reactor { };
      });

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
