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
      tests = import ./nixosTest/outputs.nix {
        inherit nixpkgs;
        pkgs = pkgsX;
        overlay = self.overlays.default;
      };
      # V1.1a(iv): the declarative container fleet, built from the flake's pinned
      # agent + guest disk + qemu (so L1/L2 are version-locked to the repo).
      fleetArgs = {
        agent = tests.integration.agent;
        guestDisk = tests.integration.guest-disk;
        qemu = pkgsX.qemu;
      };
      # V1.2 fleet upgrade demo: a distinct "v1" payload image (a label makes it a
      # different digest from the baked v0) + a guest disk that pre-stages it as a
      # warm-standby target, and fleetArgsDemo builds the L1 fleet on that disk. The
      # rollout CLI then pins v1 through the controller (lab/scripts/upgrade-demo.sh).
      demoV1Image = pkgsX.dockerTools.buildImage {
        name = "briard-dummy";
        tag = "v1";
        config = {
          Cmd = [ "${pkgsX.dummy-service}/bin/dummy-service" ];
          Labels."briard.version" = "1";
        };
      };
      demoGuestDisk = import ./guest-image/disk-image.nix {
        inherit nixpkgs;
        pkgs = pkgsX;
        overlay = self.overlays.default;
        stageImages = [ demoV1Image ];
      };
      fleetArgsDemo = fleetArgs // { guestDisk = demoGuestDisk; };
      # The whole-OS rolling-update demo: a guest disk that bakes a second, distinct system
      # generation (running system + a marker) as a warm-standby upgrade target. Its store
      # path is `.v1System`; `rollout -system <that>` pins it, the primary switches in place,
      # and a failover converges a survivor to the same closure (converge-at-promotion, §7.7).
      osDemoGuestDisk = import ./guest-image/disk-image.nix {
        inherit nixpkgs;
        pkgs = pkgsX;
        overlay = self.overlays.default;
        stageSystemModule = { environment.etc."briard-os-version".text = "v1\n"; };
      };
      # A minimal L0 host wrapping a fleet module (the default or the upgrade-demo
      # variant) — proves the module composes into a real host + is the reference wiring.
      mkFleetDemoHost = fleetModule: nixpkgs.lib.nixosSystem {
        system = "x86_64-linux";
        modules = [
          fleetModule
          { nixpkgs.overlays = [ self.overlays.default ]; }
          ({ ... }: {
            briard.fleet.enable = true;
            # Shared netns => nodes reach the L0 controller on localhost (V1.1d demo).
            briard.fleet.controllerUrl = "http://127.0.0.1:9099";
            boot.loader.grub.enable = false;
            fileSystems."/" = { device = "/dev/vda"; fsType = "ext4"; };
            system.stateVersion = "26.05";
          })
        ];
      };
      fleetNodes = import ./lab/nodes.nix;
      # A single container's L1 system closure, built standalone (boot.isContainer)
      # so it can be validated by nspawn without a full L0 host.
      mkFleetContainer = node: (nixpkgs.lib.nixosSystem {
        system = "x86_64-linux";
        modules = [
          { nixpkgs.overlays = [ self.overlays.default ]; }
          (import ./lab/container.nix fleetArgs (node // { peers = fleetNodes.peers; }))
        ];
      }).config.system.build.toplevel;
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
        tlsproxy = final.callPackage ./tlsproxy/package.nix { }; # V1.6a TLS terminator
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

      # nixosTests + the nested integration harness live in nixosTest/outputs.nix.
      # checks = the DRBD net (nightly + local pre-merge gate). upgradeChecks + haChecks
      # + integration are heavy custom outputs, aggregated into `heavy` — the manual/
      # dev-machine tier (`nix build .#heavy`) kept off GitHub nightly. See that file /
      # DESIGN §9.2; the scheduled dev-nightly for `heavy` is tracked as B.16.
      checks.x86_64-linux = tests.checks;
      upgradeChecks.x86_64-linux = tests.upgradeChecks;
      haChecks.x86_64-linux = tests.haChecks;
      # integration + the V1.2 demo guest disks (payload v1 pre-staged; a v1 system staged).
      integration = tests.integration // {
        guest-disk-upgrade-demo = demoGuestDisk;
        guest-disk-os-demo = osDemoGuestDisk;
      };
      heavy = tests.heavy;

      # V1.1a(iv): declarative L1 container fleet. `nixosModules.fleet` is imported by
      # the L0 host (see lab/README.md); `fleetContainers.<name>` are the L1 system
      # closures, buildable/nspawn-able standalone for validation.
      nixosModules.fleet = import ./lab/fleet.nix fleetArgs;
      fleetContainers = builtins.listToAttrs (
        map (n: { name = n.name; value = mkFleetContainer n; }) fleetNodes.nodes
      );
      # A minimal L0 host importing the fleet module -- proves the module composes into
      # a real host config (and is the reference for how a workstation wires it).
      # fleet-demo-upgrade is the same host on a guest disk with a v1 payload pre-staged,
      # so the V1.2 rolling-update demo can pin it end-to-end through the controller.
      nixosConfigurations.fleet-demo = mkFleetDemoHost self.nixosModules.fleet;
      nixosConfigurations.fleet-demo-upgrade = mkFleetDemoHost (import ./lab/fleet.nix fleetArgsDemo);
      nixosConfigurations.fleet-demo-os-upgrade = mkFleetDemoHost (import ./lab/fleet.nix (fleetArgs // { guestDisk = osDemoGuestDisk; }));

      # B.16: the self-hosted nightly runner as a NixOS module the L0 host imports +
      # `nixos-rebuild switch`es (no reboot). `runner-host` is the reference wiring --
      # a minimal host importing + enabling the module, so `nix flake check` build-
      # verifies it composes (the tokenFile is a placeholder; it's read at runtime).
      nixosModules.githubRunner = import ./lab/github-runner.nix;
      nixosConfigurations.runner-host = nixpkgs.lib.nixosSystem {
        system = "x86_64-linux";
        modules = [
          self.nixosModules.githubRunner
          ({ ... }: {
            briard.githubRunner.enable = true;
            briard.githubRunner.url = "https://github.com/owner/briard";
            # token read from GH_RUNNER_TOKEN in the repo .env at runtime (placeholder path)
            boot.loader.grub.enable = false;
            fileSystems."/" = { device = "/dev/vda"; fsType = "ext4"; };
            system.stateVersion = "26.05";
          })
        ];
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
          # Install the tracked git hooks on shell entry. Symlink (not copy)
          # so edits to scripts/hooks/ take effect without re-running install.
          # Skip if .git is absent (e.g. a nix build of the source tree).
          shellHook = ''
            if [ -d .git/hooks ] && [ ! -L .git/hooks/pre-commit ]; then
              ln -sf ../../scripts/hooks/pre-commit .git/hooks/pre-commit
            fi
          '';
        };
      });
    };
}
