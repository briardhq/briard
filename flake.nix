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
      # V3.7b: the cloud-coupled tests + the cloud operator apps, layered in ONLY when the
      # private half is present. The public tree (extracted per V3.7a) simply does not carry
      # `outputs-private.nix`, so `.#store`, `.#witness-*` and `nix run .#regen-schema` cease
      # to exist rather than break — the whole point of the delete-and-build assertion.
      private =
        if builtins.pathExists ./nixosTest/outputs-private.nix
        then import ./nixosTest/outputs-private.nix { pkgs = pkgsX; }
        else { tags = { }; apps = { }; };
      lib = nixpkgs.lib;
      # Tags merge member-wise, not attr-wise: `drbd` and `debug` exist on both sides and must
      # gain members rather than be replaced, while `store` appears only on the private side.
      tags = tests.tags // lib.mapAttrs
        (n: g: (tests.tags.${n} or { }) // g)
        private.tags;
      # Every tag but `debug` is a real test group; flatten them into the full set. Derived
      # rather than hand-listed so a tag appearing or vanishing with the private half needs no
      # edit here (it also drops the old union's risk of silently forgetting a new tag).
      testTags = removeAttrs tags [ "debug" ];
      allTests = lib.foldl' (a: b: a // b) { } (lib.attrValues testTags);
      mkTag = name: group:
        pkgsX.linkFarm "briard-tests-${name}"
          (lib.mapAttrsToList (n: p: { name = n; path = p; }) group);
      # V1.1a(iv): the declarative container fleet, built from the flake's pinned
      # agent + guest disk + qemu (so L1/L2 are version-locked to the repo).
      fleetArgs = {
        agent = tests.artifacts.agent;
        guestDisk = tests.artifacts.guest-disk;
        qemu = pkgsX.qemu;
        # B.39: the fleet runs on the product macvtap substrate, so it needs the same
        # fd-passing launch wrapper the installer ships (V3.6d).
        netWrap = tests.artifacts.net-wrap;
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
      # V2.4b: a deliberately-BAD payload image for the soak's rollback probe (V2.4b-3) — the same
      # dummy service with BRIARD_BROKEN=1, so it starts but never passes /healthz (and poisons its
      # tick counter), tripping the health-gate so a managed payload upgrade must auto-roll-back to
      # the prior image + snapshot. Staged as a warm target like :v1 so the probe pins it without a
      # pull.
      demoBadImage = pkgsX.dockerTools.buildImage {
        name = "briard-dummy";
        tag = "bad";
        config = {
          Cmd = [ "${pkgsX.dummy-service}/bin/dummy-service" ];
          Env = [ "BRIARD_BROKEN=1" ];
        };
      };
      demoGuestDisk = import ./guest-image/disk-image.nix {
        inherit nixpkgs;
        pkgs = pkgsX;
        overlay = self.overlays.default;
        stageImages = [ demoV1Image ];
      };
      # V2.4b: the soak's upgrade guest disk stages BOTH the good :v1 target (the aging rotation)
      # and the :bad image (the rollback probe), so one fleet drives every upgrade mode.
      soakGuestDisk = import ./guest-image/disk-image.nix {
        inherit nixpkgs;
        pkgs = pkgsX;
        overlay = self.overlays.default;
        stageImages = [ demoV1Image demoBadImage ];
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
            # The cloud is a routed WAN address, not localhost (V2.4c two-zone topology):
            # the nodes live in a `home` netns and reach the cloud over the WAN link. L0 owns
            # 10.99.0.1 so the single-netns demos (nodes share L0's netns) still resolve it;
            # soak-demo puts the controller in a `datacenter` netns at the same address.
            briard.fleet.controllerUrl = "http://10.99.0.1:9099";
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
          (import ./lab/container.nix fleetArgs (
            node
            // {
              peers = fleetNodes.peers;
              # B.39: the same per-node LAN identity fleet.nix derives, so the standalone
              # closure evaluates the way it is actually deployed.
              lanAddr = "192.168.1.${toString (10 + node.suffix)}";
              lanGateway = "192.168.1.1";
            }
          ))
        ];
      }).config.system.build.toplevel;
    in
    # One `.#<tag>` aggregate per test group, generated from the merged tags so a group that
    # arrives or departs with the private half (`.#store`, V3.7b) needs no edit below. Spliced
    # first, so anything named explicitly in the main attrset would win — nothing does.
    lib.mapAttrs mkTag testTags //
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
        # V3.2a — the upgrade-pair fixture: {from = 2025.11.0 (schema 51); to =
        # 2025.12.0 (schema 53)}, straddling the recorder v52 `unit_class` migration.
        home-assistant-upgrade-pair = final.callPackage ./guest-image/pkgs/home-assistant-image-pair { };
      };

      packages = forAllSystems (pkgs: {
        drbd-reactor = pkgs.callPackage ./guest-image/pkgs/drbd-reactor { };
        dummy-service = pkgs.callPackage ./dummy-service/package.nix { };
        home-assistant-image = pkgs.callPackage ./guest-image/pkgs/home-assistant-image { };
        # V3.2a upgrade-pair, surfaced flat + by name so the FOD sha256 can be
        # filled with `nix build .#home-assistant-image-2025_11` (see the pair's
        # refresh procedure) and V3.2b can build each end directly.
        home-assistant-image-2025_11 = (pkgs.callPackage ./guest-image/pkgs/home-assistant-image-pair { }).from;
        home-assistant-image-2025_12 = (pkgs.callPackage ./guest-image/pkgs/home-assistant-image-pair { }).to;
        # The nixpkgs-pinned Postgres, surfaced by name so the lab soak (soak-demo.sh, a
        # host script — not a nixosTest) provisions an ephemeral PG from the SAME pin the
        # store nixosTest + schema.sql drift-gate use (B.24: real PG in the soak).
        postgresql = pkgs.postgresql;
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

      # Hermetic nixosTest mechanism tests (nixosTest/outputs.nix), exposed as tags you
      # build on demand:
      #   nix build .#drbd | .#upgrade | .#ha | .#integration   (a slice)
      #   nix build .#all                                        (every test — the nightly, B.16)
      #   nix build .#tests.<name> -L                            (one test, e.g. drbd-fence)
      # `nix flake check` stays light: it evaluates the flake + builds the config
      # closures, but boots no VM tests — use a tag for that. These are Tier-1 hermetic
      # tests, NOT the lab/ soak fleet (cmd/soak, never `nix build`). DESIGN §9.2.
      # The per-tag aggregates themselves are generated above the attrset (V3.7b); `.#store`
      # is there only when the private half is.
      all = mkTag "all" allTests;
      # Flat `.#tests.<name>` includes debug harnesses (reactor-pause-deadlock); `.#all`
      # above deliberately does not, so the nightly never runs them.
      tests = allTests // (tags.debug or { });

      # The cloud operator apps (`nix run .#regen-schema` / `.#backup-store` / `.#migrate-store`
      # / `.#provision-tenant`) — all four drive cloud/store, so they arrive with the private
      # half and are absent from the public tree (V3.7b). x86_64-linux only, like the tests.
      apps.x86_64-linux = private.apps;
      # Build artifacts + the V1.2 demo guest disks (payload v1 pre-staged; a v1 system
      # staged) — consumed by the fleet + lab/scripts demos, reachable by name.
      artifacts = tests.artifacts // {
        guest-disk-upgrade-demo = demoGuestDisk;
        guest-disk-os-demo = osDemoGuestDisk;
      };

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
      # V2.4b: the soak fleet on the v1+bad disk — drives the aging rotation + the rollback probe.
      nixosConfigurations.fleet-demo-soak-upgrade = mkFleetDemoHost (import ./lab/fleet.nix (fleetArgs // { guestDisk = soakGuestDisk; }));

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
