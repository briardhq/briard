{
  description = "Briard — managed, highly-available home automation";

  inputs.nixpkgs.url = "github:NixOS/nixpkgs/nixos-26.11";
  # The app catalog, its own repository: the version files, the list of each app's newest (main.json,
  # what the tests run), a copy of the list nodes are served (latest.json), and the
  # image hashes the test fixtures pull by. The tests read it from here (outputs.nix, `.#catalog-test`);
  # a node never does -- it fetches the published copy from get.briard.io. Moving this pin is
  # housekeeping: whoever tests what is about to ship overrides it with the catalog's `main`.
  inputs.catalog = {
    url = "github:briardhq/catalog";
    flake = false;
  };

  outputs = { self, nixpkgs, catalog }:
    let
      systems = [ "x86_64-linux" "aarch64-linux" ];
      forAllSystems = f:
        nixpkgs.lib.genAttrs systems (system: f nixpkgs.legacyPackages.${system});
      # X86_64 pkgs with our overlay (overlays.default below), shared by the tests.
      pkgsX = import nixpkgs {
        system = "x86_64-linux";
        overlays = [ self.overlays.default ];
      };
      # The release id, derived from the tree: `<epoch>.<commit-hour>.<short-rev>`, e.g.
      # `v6.26122409.abc1234`. The epoch carries the only high-level semantics we have (an epoch
      # scheme, not semver) and moves when one closes; nothing orders on it, so a bump is free. The
      # commit hour, YYMMDDHH in UTC, is quasi-incremental and readable at a glance (two commits in
      # one hour share it, which is fine); the short rev makes it unique and, unlike a commit count,
      # survives a history rewrite.
      #
      # YYMMDDHH, not YYYYMMDD: installed nodes order releases on this field alone, as a number,
      # so with a date alone two releases in one day would be one release and a same-day fix would
      # wait for midnight. Without the century the field stays eight digits, which every shipped
      # agent parses, and every YYMMDDHH id (26xxxxxx) is above every YYYYMMDD one (20xxxxxx), so
      # an agent stamped with a date-only id takes it as newer. It wraps in 2100.
      #
      # Deliberately not a build counter: the same commit must yield the same version and store
      # path, or a released artifact could never be re-derived from its tag, which is exactly the
      # release pipeline's acceptance test. A dirty tree has no rev, so it stamps `v<epoch>.dirty`,
      # which the publish script refuses (a build nobody can reproduce must not be publishable);
      # dev builds still work, labelled as what they are, which the startup banner reports.
      epoch = "6";
      agentVersion =
        if self ? shortRev
        then "v${epoch}.${builtins.substring 2 8 self.lastModifiedDate}.${self.shortRev}"
        else "v${epoch}.dirty";
      # The guest image version is a function of its inputs, not of the commit, and its inputs are
      # the push protocol. `publish-release.sh stage` re-stages the 400 MB guest chain only when
      # the live channel serves no image with these inputs; that is honest because the image bakes
      # one binary, briard-guest-firmware, whose graph is the protocol and nothing else. An edit to
      # the pushed agent (DRBD, apps, converge, telemetry, the deadman) does not reach the image,
      # so it does not reach this list.
      #
      # The inputs are the paths that reach the image: the image recipe, the packages built into
      # it, the Go packages the firmware links (listed by name; internal/arch asserts the list
      # against `go list -deps ./agent/cmd/briard-guest-firmware`, so a new import cannot silently
      # fall outside the hash), the module files and the nixpkgs pin, so a toolchain bump counts,
      # correctly (it can change the bytes the firmware runs). Each file is hashed under its path;
      # test files are excluded, since they never reach the image.
      #
      # A .nix or .go file is hashed without its comment-only and blank lines, so an edit to prose
      # alone republishes nothing: a 400 MB image and a guest reboot on every node is the price of
      # a new id, and a comment buys nothing with it. Kept: `#!` (an interpreter, not a comment) and
      # `//go:` (a build directive). Not seen, deliberately: a comment at the end of a code line or
      # in `/* */`, which still moves the image (conservative, harmless), and a blank or
      # comment-shaped line inside a multi-line string, which would not (no input has one where it
      # means anything; shell and unit text treat `#` as a comment too). Other files hash raw.
      guestInputPackages = [
        "agent/cmd/briard-guest-firmware" "agent/guestfirmware" "shared/sdnotify"
      ];
      guestInputDirs = [ "guest-image" ] ++ guestInputPackages; # every other briard binary is pushed, not baked
      prose = f: l:
        builtins.match "[[:space:]]*" l != null
        || (lib.hasSuffix ".nix" f && builtins.match "[[:space:]]*#.*" l != null && builtins.match "[[:space:]]*#!.*" l == null)
        || (lib.hasSuffix ".go" f && builtins.match "[[:space:]]*//.*" l != null && builtins.match "[[:space:]]*//go:.*" l == null);
      inputHash = rel:
        let text = builtins.readFile (./. + "/${rel}");
        in rel + " " + builtins.hashString "sha256" (
          if lib.hasSuffix ".nix" rel || lib.hasSuffix ".go" rel
          then lib.concatStringsSep "\n" (lib.filter (l: !(prose rel l)) (lib.splitString "\n" text))
          else text);
      inputFiles = dir: lib.sort lib.lessThan (map (f: lib.removePrefix (toString ./. + "/") (toString f))
        (lib.filter (f: !(lib.hasSuffix "_test.go" (toString f)) && !(lib.hasInfix "/testdata/" (toString f)))
          (lib.filesystem.listFilesRecursive (./. + "/${dir}"))));
      guestInputs = builtins.hashString "sha256" (lib.concatStringsSep "\n" (
        map inputHash (lib.concatMap inputFiles guestInputDirs ++ [ "go.mod" "go.sum" "vendor-hash.nix" "agent/package.nix" ])
        ++ [ (nixpkgs.rev or "dirty") ]
      ));
      guestVersion = "guest-build." + builtins.substring 0 12 guestInputs;
      tests = import ./nixosTest/outputs.nix {
        inherit nixpkgs agentVersion guestVersion guestInputs catalog;
        pkgs = pkgsX;
        overlay = self.overlays.default;
      };
      # The cloud-coupled tests + the cloud operator apps, layered in only when the private half's
      # outputs file (the path below) is present. This tree never carries it (the private sibling
      # imports it from its own flake, with this flake as an input), so here `private` is always
      # empty and the private tests and apps do not exist rather than break.
      private =
        if builtins.pathExists ./nixosTest/outputs-private.nix
        then import ./nixosTest/outputs-private.nix { pkgs = pkgsX; }
        else { tags = { }; apps = { }; };
      lib = nixpkgs.lib;
      # Tags merge member-wise, not attr-wise: a tag on both sides must gain members rather than
      # be replaced, while a tag on only one side is kept as it is.
      #
      # Wrapped in `run-here` where the merged set is formed: `allTests`, `.#tests.<name>` and
      # `.#test-manifest` all derive from `tags`, so marking here makes every name for a test the
      # derivation a build produces. Marking a later copy would leave a name pointing at
      # derivations nothing builds, an invalidation that deletes the wrong paths: the stale green
      # the tier exists to refuse.
      tags = import ./nixosTest/run-here.nix { inherit lib; } (tests.tags // lib.mapAttrs
        (n: g: (tests.tags.${n} or { }) // g)
        private.tags);
      # Every tag but `debug` and `edge` is a real test group; flatten them into the full set. Derived
      # rather than hand-listed so a tag appearing or vanishing with the private half needs no
      # edit here, and a new tag cannot be silently forgotten.
      allTests = lib.foldl' (a: b: a // b) { } (lib.attrValues (removeAttrs tags [ "debug" "edge" ]));
      # The lab rig's flake outputs (fleet module + containers, the demo/soak guest disks, the
      # self-hosted runner), layered in only when the lab outputs file (the path below) is present.
      # The lab runs on our own box, never in a user's home, so all of it is private and this tree
      # never carries it (the private sibling imports it from its own flake): here `labOutputs` is
      # empty, and this flake has no lab outputs rather than a broken reference.
      labOutputs =
        if builtins.pathExists ./lab/outputs.nix
        then import ./lab/outputs.nix {
          inherit nixpkgs self lib;
          pkgs = pkgsX;
          artifacts = tests.artifacts;
        }
        else { };
      # Spliced whole at the top level, except the two that merge onto public counterparts.
      labTopLevel = removeAttrs labOutputs [ "nixosConfigurations" "artifacts" ];
    in
    labTopLevel //
    {
      # In-repo packages not in nixpkgs, surfaced as an overlay so
      # the unit image can reference them as pkgs.<name>.
      overlays.default = final: prev: {
        # nixpkgs builds drbd-utils but installs none of its systemd units (systemd is not a real
        # build input, so configure cannot detect the unit dir). Enable them so drbd-reactor's
        # promoter drives the stock drbd-promote@ / drbd-services@ + bring-up (drbd@.target)
        # units. They call drbd-service-shim by its store path; drbd-reactor bakes the FHS
        # /lib/drbd/scripts path, which its package (guest-image/pkgs/drbd-reactor) rewrites to
        # the store path, so no /lib/drbd symlink exists or is needed.
        drbd = prev.drbd.overrideAttrs (old: {
          configureFlags = (old.configureFlags or [ ]) ++ [ "--with-initscripttype=systemd" ];
          installFlags = (old.installFlags or [ ]) ++ [
            "systemdunitdir=/lib/systemd/system"
            "systemdpresetdir=/lib/systemd/system-preset"
          ];
        });
        drbd-reactor = final.callPackage ./guest-image/pkgs/drbd-reactor { };
        dummy-app = final.callPackage ./nixosTest/dummy-app/package.nix { };
        reverse-proxy = final.callPackage ./reverse-proxy/package.nix { }; # reverse proxy at the VIP
        dashboard = final.callPackage ./dashboard/package.nix { }; # the household dashboard behind the reverse proxy
        # The upgrade-pair fixture: {from = 2025.11.0 (schema 51); to =
        # 2025.12.0 (schema 53)}, straddling the recorder v52 `unit_class` migration.
        home-assistant-upgrade-pair = final.callPackage ./guest-image/pkgs/home-assistant-image-pair { };
        # The broker, in the two versions the upgrade tests switch between.
        mosquitto-upgrade-pair = final.callPackage ./guest-image/pkgs/mosquitto-image { };
      };

      packages = forAllSystems (pkgs: {
        drbd-reactor = pkgs.callPackage ./guest-image/pkgs/drbd-reactor { };
        dummy-app = pkgs.callPackage ./nixosTest/dummy-app/package.nix { };
        # The upgrade-pair, surfaced by name so each end builds directly and its FOD sha256 can be
        # filled with `nix build .#home-assistant-image-2025_11` (see each pair's pin refresh
        # procedure, in its default.nix).
        home-assistant-image-2025_11 = (pkgs.callPackage ./guest-image/pkgs/home-assistant-image-pair { }).from;
        home-assistant-image-2025_12 = (pkgs.callPackage ./guest-image/pkgs/home-assistant-image-pair { }).to;
        # The mosquitto pair, surfaced by name for the same reason (see each pair's pin refresh
        # procedure, in its default.nix).
        mosquitto-image-2_1_1 = (pkgs.callPackage ./guest-image/pkgs/mosquitto-image { }).from;
        mosquitto-image-2_1_2 = (pkgs.callPackage ./guest-image/pkgs/mosquitto-image { }).to;
        # The nixpkgs-pinned Postgres, surfaced by name so the private sibling's soak (a host
        # script, not a nixosTest) runs a real, ephemeral PG from the same pin its cloud-store
        # tests use.
        postgresql = pkgs.postgresql_17;
        # The release pipeline's Authenticode signer (scripts/ssign.nix).
        ssign = pkgs.callPackage ./scripts/ssign.nix { };
        # The catalog check (catalog/package.nix): catalog/catalog_test.go over the `catalog` input.
        catalog-test = pkgs.callPackage ./catalog/package.nix { inherit catalog; };
        # The Samba image Files' pod runs (catalog/samba-image.nix): a script that writes the
        # image to stdout, for `skopeo copy docker-archive:/dev/stdin ...`. No CI builds it: it
        # compiles Samba.
        samba-image = pkgs.callPackage ./catalog/samba-image.nix { nixpkgsRev = nixpkgs.rev or "unknown"; };
      });

      # The guest VM image: NixOS + DRBD 9 + drbd-reactor and no workload (an app is installed at
      # runtime from a signed manifest, so there is nothing to select here). This is
      # configuration.nix alone, the framework-boot guest (no bootloader); the shipped disk is
      # guest-image/disk-image.nix. The lab hosts join these when the lab outputs file is present
      # (never in this tree).
      nixosConfigurations = {
        guest = nixpkgs.lib.nixosSystem {
          system = "x86_64-linux";
          modules = [
            { nixpkgs.overlays = [ self.overlays.default ]; }
            ./guest-image/configuration.nix
          ];
        };
      } // (labOutputs.nixosConfigurations or { });

      # Hermetic Tier-1 nixosTest mechanism tests (nixosTest/outputs.nix), not the private
      # sibling's soak fleet (never `nix build`). One test is one build:
      #   nix build .#tests.drbd-fence -L
      # `nix flake check` stays light: it evaluates the flake and the config closures but boots no
      # VM test.
      #
      # ⚠️ Deliberately no `.#all` and no `.#drbd`. An aggregate (a linkFarm) would start every
      # member at nix's default `--max-jobs`: ~40 nixosTests × 2–3 nested QEMU nodes at once,
      # which does not fail slowly, it takes the machine down. It cannot guard itself (its builder
      # runs after its members are realised) and a flake cannot read the machine at eval time, so
      # a group is not something you can type at nix. A group is still something you can run: see
      # `test-manifest` below and CONTRIBUTING's "run a whole tag" recipe, which spells the cap out
      # instead of hiding it behind an attribute that looks free.
      tests = allTests // (tags.debug or { }) // (tags.edge or { });

      # The tier as data: `tests.tsv` (name, tags, curated, nodes, memory) and `tags/<name>`
      # member lists, including `tags/all`, the curated set. The whole point is that it is cheap
      # to build (text files; it takes no test as an input and names no test path). The private
      # sibling's tier scheduler reads it to enumerate and cost the suite.
      test-manifest = import ./nixosTest/manifest.nix { pkgs = pkgsX; inherit tags; };

      # The cloud operator apps — they drive the cloud datastore, so they arrive with the private
      # half and are absent from this tree (`private.apps` is empty here). x86_64-linux only,
      # like the tests.
      apps.x86_64-linux = private.apps;
      # The product build artifacts, plus the demo guest disks when the lab outputs file is
      # present (never in this tree; they exist only to feed the lab fleet and its demos).
      artifacts = tests.artifacts // (labOutputs.artifacts or { });

      devShells = forAllSystems (pkgs: {
        # Dev shell: the Go toolchain + LSP/lint. Harness deps (qemu,
        # drbd-utils, nixosTest plumbing) are added as needed.
        default = pkgs.mkShell {
          packages = with pkgs; [
            bashInteractive # else stdenv's bash, built without readline, is first on PATH and breaks VS Code's terminal
            go
            gopls
            gotools # goimports, etc.
            go-tools # staticcheck
            restic # the backup store's tests drive the real client against it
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
