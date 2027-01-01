# Test outputs, factored out of flake.nix to keep it lean. Given the overlaid pkgs (so the nodes
# get our drbd/drbd-reactor), nixpkgs and the overlay, returns { tags; artifacts; }.
#
# These are the Tier-1 hermetic nixosTests (the `integration` tag drives a nested guest): they
# boot throwaway QEMU VMs, assert convergence and vanish, with no external state. Not the lab/
# soak fleet (Tier 2, driven by cmd/soak, never `nix build`).
#
# `tags` groups the tests. A group is data, never a build target: flake.nix turns these into
# `.#test-manifest` (name lists + per-test cost), and you build one test at a time.
#   nix build .#tests.<name> -L                            (one test, e.g. drbd-fence)
#   cat $(nix build --no-link --print-out-paths .#test-manifest)/tags/drbd
# A whole tag runs under an explicit `--max-jobs` cap (CONTRIBUTING.md has the recipe; the
# tier scheduler of the private sibling repo admits by measured cost).
# `nix flake check` stays light: it evaluates the flake and builds the config closures, but boots
# no VM tests.
#
# This is the public half. Every test that builds a `cloud/` package lives in
# `outputs-private.nix`, which flake.nix merges in tag-wise when present, so this file must stay
# buildable with `cloud/` and `lab/` absent from the tree.
{ nixpkgs, pkgs, overlay
  # The release id stamped into the shipped agent + guest disk. Defaulted so a direct
  # import (no flake) still evaluates; flake.nix passes the real one, derived from `self`.
, agentVersion ? "0.0.0-dev"
# The guest image's own version and inputs hash (flake.nix): what the product image is
# stamped with and what `.#artifacts.guest-disk.inputs` reports to the publish script.
, guestVersion ? agentVersion, guestInputs ? ""
# The app catalog (the flake input): the fixtures of the catalogued apps are its entries.
, catalog }:
let
  # The guest as shipped, the only one the framework tests boot. It has no build-time payload
  # slot, so a test that needs a workload installs one, as a shipped node does, and the guest
  # under test is the guest that ships.
  guestModule = ../guest-image/configuration.nix;
  # The dummy fixture as a catalogued app: a digest-pinned manifest plus the tarball it names,
  # delivered onto a node the way a shipped node gets a workload.
  fixture = import ./fixture-app.nix { inherit pkgs; };
  # Home Assistant as a catalogued app: a signed manifest naming a digest-pinned image, installed
  # onto the volume after promotion, exactly as a user's app is. Read from its catalog entry (its
  # mounts, :8123, /manifest.json as the readiness path because HA has no /healthz and `/`
  # redirects into onboarding), so the tests run the version the catalog ships.
  hassFixture = import ./catalog-fixture.nix { inherit pkgs catalog; app = "home-assistant"; };
  # The upgrade pair, two published versions of one app: 2025.11.0 (recorder schema 51) with
  # 2025.12.0 (schema 53) as a variant. Installing the variant is the upgrade (same name, new
  # manifest, converge bounces the container onto it), the shape a household's HA update has.
  hassPairFixture = import ./fixture-app.nix {
    inherit pkgs;
    name = "home-assistant";
    # As the catalog entry mounts them: its config in its data, its own backups apart.
    mounts = [
      {
        tier = "data";
        dir = "config";
        path = "/config";
      }
      {
        tier = "unversioned";
        dir = "backups";
        path = "/config/backups";
      }
    ];
    port = 8123;
    healthPath = "/manifest.json";
    version = "2025.11.0";
    imageFile = pkgs.home-assistant-upgrade-pair.from;
    imageName = "ghcr.io/home-assistant/home-assistant";
    variants.to = {
      version = "2025.12.0";
      imageFile = pkgs.home-assistant-upgrade-pair.to;
      imageName = "ghcr.io/home-assistant/home-assistant";
    };
  };


  # The broker as a catalogued app: a second real entry, proving "N apps" rather than "one app,
  # twice". Its manifest differs from HA's where it matters: `port` is the broker's HTTP
  # management endpoint (the only thing the liveness floor can probe; MQTT is not HTTP), kept off
  # the LAN by the config the product renders (agent/mosquitto: inside its private pod, never
  # published), while households use 1883. Read from its catalog entry, so the tests run the
  # private, MQTT-only pod households run.
  mosquittoFixture = import ./catalog-fixture.nix { inherit pkgs catalog; app = "mosquitto"; };
  # The same app published twice, 2.1.1 with 2.1.2 as a variant: installing the variant is the
  # upgrade. Both ends serve the same management API under Briard's config (measured before the
  # pair was pinned, guest-image/pkgs/mosquitto-image), so a failed upgrade here reports on the
  # pipeline, not on a broker that changed its API mid-pair.
  mosquittoPairFixture = import ./fixture-app.nix {
    inherit pkgs;
    name = "mosquitto";
    container = "broker";
    mounts = [
      {
        tier = "data";
        dir = "data";
        path = "/mosquitto/data";
      }
    ];
    port = 9883;
    healthPath = "/api/v1/listeners";
    # Private, publishing only MQTT, as the real catalog entry does, or the tests prove a
    # deployment no household runs: the manifest port is the management API, which stays inside
    # the pod, and 1883 is all that is reachable.
    network = "private";
    ports = [ 1883 ];
    version = "2.1.1";
    imageFile = pkgs.mosquitto-upgrade-pair.from;
    imageName = "docker.io/library/eclipse-mosquitto";
    variants.to = {
      version = "2.1.2";
      imageFile = pkgs.mosquitto-upgrade-pair.to;
      imageName = "docker.io/library/eclipse-mosquitto";
    };
  };

  # The broker's own lifecycle: Briard's config in effect, its management API dark from the LAN,
  # MQTT open on it, and retained state that survives a restart on the replicated volume.
  mosquittoTest = import ./mosquitto.nix {
    inherit pkgs guestModule;
    fixture = mosquittoFixture;
  };
  # Files as a catalogued app, read from its entry, beside the app with a mount in every tier
  # (undoFixture): the view, its modes, a restore underneath, a Version, and the way in.
  filesFixture = import ./catalog-fixture.nix { inherit pkgs catalog; app = "files"; };
  filesTest = import ./files.nix {
    inherit pkgs guestModule filesFixture navidromeFixture;
    fixture = undoFixture;
  };
  # Mealie as a catalogued app, on a lone node: its settings from files, its first account taken
  # over at the first open, the user signed in by header on both names, and its data still an
  # ordinary Mealie.
  mealieFixture = import ./catalog-fixture.nix { inherit pkgs catalog; app = "mealie"; };
  mealieTest = import ./mealie.nix { inherit pkgs guestModule mealieFixture; };
  # Actual Budget as a catalogued app, on a lone node: its settings from a bound file, told
  # its provider at the first open, the user signed in on the casa name alone, and a phone by the
  # window its code opens.
  actualBudgetFixture = import ./catalog-fixture.nix { inherit pkgs catalog; app = "actual-budget"; };
  actualBudgetTest = import ./actual-budget.nix { inherit pkgs guestModule actualBudgetFixture; };
  # Navidrome as a catalogued app, on a lone node with a LAN host beside it: its settings from its
  # own directory, the user signed in by header from the reverse proxy's address alone, its
  # Subsonic API open to its own password, and its library filled from outside the container.
  navidromeFixture = import ./catalog-fixture.nix { inherit pkgs catalog; app = "navidrome"; };
  navidromeTest = import ./navidrome.nix { inherit pkgs guestModule navidromeFixture; };
  # Docker as a catalogued app, on a lone node with a LAN host beside it: the engine as the product
  # starts it, Arcane on the loopback, a published port from the LAN, the binds a Compose file asks
  # for, a project in the data tier, and a clean stop.
  dockerFixture = import ./catalog-fixture.nix { inherit pkgs catalog; app = "docker"; };
  dockerTest = import ./docker.nix { inherit pkgs guestModule dockerFixture; };
  # ESPHome as a catalogued app, on a lone node with a LAN host beside it: Device Builder's trusted
  # site alone on the loopback, reached through the reverse proxy gated by address, its state in
  # the data tier and its cache recorded for its release.
  esphomeFixture = import ./catalog-fixture.nix { inherit pkgs catalog; app = "esphome"; };
  esphomeTest = import ./esphome.nix { inherit pkgs guestModule esphomeFixture; };
  # FreshRSS as a catalogued app, on a lone node with a LAN host beside it: its Apache file over the
  # image's hook, the user signed in by header from the reverse proxy's address alone, and its
  # Google Reader API open to the API password "On your phone" keeps.
  freshrssFixture = import ./catalog-fixture.nix { inherit pkgs catalog; app = "freshrss"; };
  freshrssTest = import ./freshrss.nix { inherit pkgs guestModule freshrssFixture; };
  # Audiobookshelf as a catalogued app, on a lone node: the dashboard's provider reached from its
  # pod, its first user and libraries made at the first open, the whole sign-in a browser makes,
  # and its own password for a phone's app.
  audiobookshelfFixture = import ./catalog-fixture.nix { inherit pkgs catalog; app = "audiobookshelf"; };
  audiobookshelfTest = import ./audiobookshelf.nix { inherit pkgs guestModule audiobookshelfFixture; };
  # Two apps on one node: both converge, upgrading one leaves the other alone, the rollback
  # point restores only what moved, and a failover carries both.
  appsPair = import ./apps-pair.nix {
    inherit pkgs guestModule fixture;
    mosquitto = mosquittoPairFixture;
  };
  # HA installed as an app: real Home Assistant boots and serves, its recorder
  # SQLite + .storage landing on the DRBD subvolume.
  hassPayload = import ./hass-payload.nix {
    inherit pkgs guestModule;
    fixture = hassFixture;
    mosquitto = mosquittoFixture;
  };

  # Kill the primary → HA fails over with config intact at the same VIP.
  hassFailover = import ./hass-failover.nix { inherit pkgs guestModule; fixture = hassFixture; };
  # Latent damage in the recorder database found before Home Assistant finds it, and the
  # newest copy that checks clean swapped back in; an unchecked copy resets on the full read.
  hassRecorderCheck = import ./hass-recorder-check.nix { inherit pkgs guestModule; fixture = hassFixture; };

  # The encryption conversion: the DRBD backing moves between a plaintext and an encrypted PV,
  # live, both ways, with an app writing throughout. The dummy, because the claim is about the
  # storage stack, not any one app.
  luksConvert = import ./luks-convert.nix { inherit pkgs guestModule fixture; };

  # A real HA upgrade (2025.11.0 → 2025.12.0) carrying a real recorder schema migration
  # (51 → 53) through the pipeline, its data intact.
  hassUpgrade = import ./hass-upgrade.nix { inherit pkgs guestModule; fixture = hassPairFixture; };

  # The forced-failure half — a real regressed migration (briard_canary) trips
  # the S1 health-gate (entrygate-eval judges HA's real config-entry states) and the
  # {code + data} rollback restores HA to `from` with its recorder history intact.
  entrygateEval = pkgs.callPackage ./entrygate-eval-pkg.nix { };
  hassUpgradeRollback = import ./hass-upgrade-rollback.nix {
    inherit pkgs entrygateEval;
    inherit guestModule;
    fixture = hassPairFixture;
  };

  # The shipped artifact: the bootable disk `install.sh` lays down, running no app. `.#artifacts.
  # guest-disk` publishes it and the agent-driven bring-up tests boot it, so the shape a stranger
  # installs is the shape CI exercises.
  guestDisk = (import ../guest-image/disk-image.nix { inherit nixpkgs pkgs overlay; agentVersion = guestVersion; }) // { inputs = guestInputs; };

  agentPkg = pkgs.callPackage ../agent/package.nix { version = agentVersion; }; # the product agent binary (the host agent)
  # The guest bundle: every briard binary the guest runs, built with the host release's version
  # because it ships in the briard chain and the host pushes it at every bring-up. The image bakes
  # one binary, briard-guest-firmware (the push protocol alone, which receives the first push); the
  # agent, the reverse proxy and the dashboard exist in the guest only once pushed. One directory,
  # `bin/<name>`, the names the guest's pivot and the push verbs agree on
  # (agent/guestfirmware/bin.go BinNames).
  #
  # Every one of them must be static. The bundle moves without the image: an updated host pushes it
  # into a guest still running the previous one, and a cgo build names its loader by the exact
  # store path of the glibc it was built with, which an image of any other nixpkgs revision does
  # not hold. The guest then refuses the push and the update never finishes. The rigs build both
  # halves from one nixpkgs, so none of them can see it; the interpreter is read here instead.
  guestAgentPkg = pkgs.callPackage ../agent/package.nix { subPackage = "agent/cmd/briard-guest-agent"; version = agentVersion; };
  guestBundle = pkgs.runCommand "briard-guest-bundle-${agentVersion}" { nativeBuildInputs = [ pkgs.patchelf ]; } ''
    mkdir -p $out/bin
    install -m0755 ${guestAgentPkg}/bin/briard-guest-agent $out/bin/briard-guest-agent
    install -m0755 ${pkgs.reverse-proxy}/bin/reverse-proxy $out/bin/briard-reverse-proxy
    install -m0755 ${pkgs.dashboard}/bin/dashboard $out/bin/briard-dashboard
    for b in $out/bin/*; do
      if interp=$(patchelf --print-interpreter "$b" 2>/dev/null) && [ -n "$interp" ]; then
        echo "$(basename "$b") has an ELF interpreter ($interp): it must be static, or a guest on another image cannot run it" >&2
        exit 1
      fi
    done
  '';

  # The layout a rig's host dresses from. install.sh lays it on every install, so a host without
  # it is not a product state, and since the image bakes no reverse proxy, a guest launched by a
  # host with no bundle tree can never serve. Every rig here that launches a real guest under a
  # host agent (the `integration` tag and the app edge tests) copies this to UPDATE_BASE and lets
  # the host dress the guest as the product does. Copied, not linked: the host writes
  # `guest.good` beside the tree.
  rigGuestRelease = "v3.20260908.rig00000";
  dressBase = pkgs.runCommand "briard-rig-dress-base" { } ''
    mkdir -p $out/guest-${rigGuestRelease}
    cp -r ${guestBundle}/bin $out/guest-${rigGuestRelease}/bin
    ln -s guest-${rigGuestRelease} $out/guest
  '';

  # The macvtap fd-passing launch wrapper, installed +x (a bare store source file is 0444,
  # which systemd-run can't exec). Shared by every agent/driver-launched integration test that runs
  # on the macvtap substrate (the default).
  netWrap = pkgs.runCommand "briard-net-wrap" { } ''
    install -Dm0755 ${../scripts/briard-net-wrap.sh} $out/bin/briard-net-wrap
  '';
  agentBringup = import ./agent-bringup.nix { inherit pkgs guestDisk netWrap dressBase; agent = agentPkg; };
  agentMemoryGrow = import ./agent-memory-grow.nix { inherit pkgs guestDisk netWrap dressBase; agent = agentPkg; }; # the host grows a guest that runs short, and takes the memory back
  agentStorageMove = import ./agent-storage-move.nix { inherit pkgs guestDisk netWrap dressBase; agent = agentPkg; }; # the disks moved to another drive under the running guest, cancelled and finished
  agentVolumeResize = import ./agent-volume-resize.nix { inherit pkgs guestDisk netWrap dressBase; agent = agentPkg; }; # the data volume grown and shrunk online, by the command and by the node itself, and resumed across a restart
  # The disk's sibling: an install that needs more than a fresh state disk holds grows it first,
  # and an upgrade that commits drops the image it moved off. The fixture declares sizes no 1 GiB
  # disk fits; v0's image is staged (baked: kept when superseded), v1's ships in the image as a
  # plain file the rig loads at runtime (removable). Nothing pulls; the host reads the sizes.
  growFixture = import ./fixture-app.nix {
    inherit pkgs; size = 500000000; installedSize = 2000000000;
    variants.v1 = { version = "1.0.0"; };
  };
  agentDiskGrow = import ./agent-disk-grow.nix {
    inherit pkgs netWrap dressBase;
    agent = agentPkg;
    fixture = growFixture;
    guestDisk = import ../guest-image/disk-image.nix {
      inherit nixpkgs pkgs overlay; agentVersion = guestVersion;
      stageImages = [ growFixture.image ];
      commonModules = [ { environment.etc."briard-test/v1.tar".source = growFixture.variants.v1.image; } ];
    };
  };
  # An install killed inside its health gate is undone at the next start, from the volume alone.
  # The broken variant poisons the app's data and never answers, so the undo has data to put
  # back; both images are staged, so nothing pulls.
  undoFixture = import ./fixture-app.nix {
    inherit pkgs;
    # A mount in every tier, so the rig's quota tree, the undo, the Storage card and its Clear meet
    # each area the real agent makes.
    mounts = [
      { tier = "data"; dir = "app"; path = "/var/lib/briard/dummy"; }
      { tier = "files"; dir = "media"; path = "/media"; }
      { tier = "cache"; dir = "cache"; path = "/cache"; }
      { tier = "unversioned"; dir = "keep"; path = "/keep"; }
    ];
    variants.bad = { version = "0.0.0-bad"; env = { BRIARD_BROKEN = "1"; }; };
  };
  # An app's edge, its published version to the listed one (app-edge.nix): one test per catalogued
  # app whose edge fixture evaluates, so an app gains its edge when its listed version moves past
  # the published one by what an upstream release moves, and needs nothing here. A listed version
  # that differs by more (a container somebody added) has none. Run per app by the catalog run,
  # never by the nightly: it tests an upstream release, which the night's verdict must not
  # depend on.
  edgeTest = fixture: import ./app-edge.nix {
    inherit pkgs netWrap dressBase fixture;
    agent = agentPkg;
    guestDisk = import ../guest-image/disk-image.nix {
      inherit nixpkgs pkgs overlay; agentVersion = guestVersion;
      stageImages = [ fixture.image fixture.variants.next.image ] ++ fixture.extraImages;
    };
  };
  edgeFixture = a: import ./catalog-fixture.nix { inherit pkgs catalog; app = a.name; edge = true; };
  edgeApps = pkgs.lib.filter
    (a: a.available or false && (builtins.tryEval (builtins.seq (edgeFixture a) true)).success)
    (pkgs.lib.importJSON "${catalog}/catalog/main.json").apps;
  agentInstallUndo = import ./agent-install-undo.nix {
    inherit pkgs netWrap dressBase;
    agent = agentPkg;
    fixture = undoFixture;
    guestDisk = import ../guest-image/disk-image.nix {
      inherit nixpkgs pkgs overlay; agentVersion = guestVersion;
      stageImages = [ undoFixture.image undoFixture.variants.bad.image ];
    };
  };
  # An app's memory is plugged before it starts; one over its peak on a machine out of memory is
  # restarted, and one within it is not
  # (agent-app-memory.nix): a fixture whose first version declares far more memory than it holds,
  # to be plugged at a launch and given back, and whose second has a peak small enough to pass.
  memFixture = import ./fixture-app.nix {
    inherit pkgs;
    minMemoryMB = 1100;
    variants.lean = { version = "0.0.1"; minMemoryMB = 16; peakMemoryMB = 32; };
  };
  agentAppMemory = import ./agent-app-memory.nix {
    inherit pkgs netWrap dressBase;
    agent = agentPkg;
    fixture = memFixture;
    guestDisk = import ../guest-image/disk-image.nix {
      inherit nixpkgs pkgs overlay; agentVersion = guestVersion;
      stageImages = [ memFixture.image memFixture.variants.lean.image ];
    };
  };
  agentReadopt = import ./agent-readopt.nix { inherit pkgs guestDisk netWrap dressBase; agent = agentPkg; }; # restart transparent to guest
  agentRecover = import ./agent-recover.nix { inherit pkgs guestDisk netWrap dressBase; agent = agentPkg; }; # host restarts a wedged guest
  agentWatchdog = import ./agent-watchdog.nix { inherit pkgs guestDisk netWrap dressBase; agent = agentPkg; }; # init restarts a wedged AGENT
  # The image the guest chain moves a node to: the shipped disk plus one /etc file, so its
  # toplevel (what the manifest names and the booted guest must report) differs while everything
  # else is identical.
  nextGuestDisk = import ../guest-image/disk-image.nix {
    inherit nixpkgs pkgs overlay; agentVersion = guestVersion;
    commonModules = [ { environment.etc."briard-os-version".text = "next\n"; } ];
  };
  # A vm-chain channel holding both releases, laid out as publish-release.sh lays it (manifests by
  # the real writer, naming each image's closure and this briard as min_briard), signed at runtime
  # by the rig like install-macvtap's. zstd -3, not the release's -19: the format is under test,
  # not the ratio, and two 1.2 GB images at -19 would cost the rig minutes for nothing.
  guestChannel = pkgs.runCommand "briard-test-guest-channel" { nativeBuildInputs = [ pkgs.zstd ]; } ''
    V=${agentVersion}; GV="vm.''${V#*.}"; GV2="vm.99123000.next0000"
    A="$out/vm/$GV/amd64"; B="$out/vm/$GV2/amd64"; mkdir -p "$A" "$B"
    zstd -3 -q ${guestDisk}/nixos.qcow2     -o "$A/nixos.qcow2.zst"
    zstd -3 -q ${nextGuestDisk}/nixos.qcow2 -o "$B/nixos.qcow2.zst"
    chmod 0644 "$A"/*.zst "$B"/*.zst
    ${agentPkg}/bin/briard-agent --stage-manifest "$A" --chain vm --platform amd64 --release "$GV"  --system ${guestDisk.system}     --min-briard "$V"
    ${agentPkg}/bin/briard-agent --stage-manifest "$B" --chain vm --platform amd64 --release "$GV2" --system ${nextGuestDisk.system} --min-briard "$V"
  '';
  guestRescue = import ./guest-rescue.nix { inherit pkgs guestDisk netWrap dressBase; agent = agentPkg; stub = selfupdateStub; channel = guestChannel; nextSystem = nextGuestDisk.system; }; # rebuild the guest from its image, keep the data; and move it to a new image

  # The host-agent deadman on a lone node must hold, never self-outage. Needs a guest with a short
  # T_deadman so the reflex fires in seconds (baked into the guest-agent unit's env).
  deadmanGuestDisk = import ../guest-image/disk-image.nix {
    inherit nixpkgs pkgs overlay; agentVersion = guestVersion;
    guestAgentEnv = {
      BRIARD_DEADMAN = "8s";
      BRIARD_DEADMAN_JITTER = "1s";
      BRIARD_DEADMAN_TICK = "2s";
    };
  };
  agentDeadman = import ./agent-deadman.nix {
    inherit pkgs netWrap dressBase;
    agent = agentPkg;
    guestDisk = deadmanGuestDisk;
  };

  # The host-agent self-update pivot — the frozen, agent-independent commit/revert
  # mechanism (Type=notify gate). Hermetic (a single VM, no nested guest): the stub stands in
  # for the trial binary that decides whether to signal READY. Rides the tier.
  selfupdateStub = pkgs.callPackage ./selfupdate-stub.nix { };
  agentSelfupdate = import ./agent-selfupdate.nix {
    inherit pkgs;
    stub = selfupdateStub;
    agent = agentPkg; # the real agent: the bootstrap the update unit pulls, and `briard update`
  };


  # The maintenance-mode contract suite, the full pause/poke/resume contract (non-destructive,
  # promoter-inert-while-paused, mount survives, clean resume). Nightly. Hermetic: it drives the
  # lifecycle from the test shell on a lib.nix node, not through the agent's verbs on a nested
  # guest (see the file's header).
  maintenanceContract = import ./maintenance-contract.nix { inherit pkgs fixture guestModule; };

  # ⚠️ A hermetic node does not reproduce the shutdown deadlock. Measured: a lib.nix node
  # converged the same way (DRBD Primary, volume mounted, app serving, VIP up, the reactor's
  # `Before=` drop-in present) powered off in 1.5s while the shipped guest sat in that deadlock
  # for 90s. So no lib.nix rig gates it (a harness green against a broken product is the most
  # expensive test to leave lying around); guest-rescue does, on the real artifact: it asserts the
  # agent route was taken and no unit held the guest's shutdown, and its `integration` tag is in
  # the nightly. Nor can a bare stop timed on a lib.nix node: with the whole ExecStop defusal
  # deleted and the `Before=` drop-in verified armed it stopped in 28ms, under any bound such a
  # test would assert, so it cannot tell a defused reactor from an armed one. A guard that cannot
  # fail when its subject is removed is not a guard.

  # A whole cluster running nothing, the state of every node until something is installed. Every
  # other test boots the same guest, so this one owns the assertion that a node with no apps is a
  # working node: volume mounted, chain complete, VIP up, reverse proxy answering for itself.
  zeroApp = import ./zero-app.nix { inherit pkgs guestModule; };

  # Put an app onto the shipped (zero-app) node at runtime — a real digest-pinned
  # TLS pull from a registry the test runs, our real renderer's quadlet output, and the static
  # promoter chain whose briard-apps converges the app up behind the reverse proxy.
  quadletRenderPkg = pkgs.callPackage ./quadlet-render-pkg.nix { };
  appInstall = import ./app-install.nix {
    inherit pkgs;
    inherit guestModule;
    quadletRender = quadletRenderPkg;
  };
  # The failure half — upgrade to a broken manifest, the health gate would trip (the host-side
  # gate itself does not run here), {code+data} rollback to the prior app. Reuses the whole
  # hermetic scaffolding above (registry, CA, renderer, DRBD).
  appInstallBroken = import ./app-install.nix {
    inherit pkgs;
    inherit guestModule;
    quadletRender = quadletRenderPkg;
    broken = true;
  };

  tlsServing = import ./tls-serving.nix { inherit pkgs guestModule; };

  # The relocatable qemu bundle (runs on a host with no /nix/store) + its proof.
  qemuBundle = import ./qemu-bundle.nix { inherit pkgs; };
  qemuBundleWindows = import ./qemu-bundle-windows.nix { inherit pkgs; };

  # The machine report card on a real host (the free-local install gate).
  reportCard = import ./report-card.nix { inherit pkgs; agent = agentPkg; };

  # tether, which serves a Zigbee stick in the machine to the VM: its own project's release,
  # pinned by hash and shipped in ours, so an install touches one origin and a tether bump is a
  # release. Its Windows binary arrives signed.
  tetherRelease = file: hash: pkgs.fetchurl {
    url = "https://github.com/briardhq/tether/releases/download/v0.4.1/${file}";
    inherit hash;
  };
  tether = tetherRelease "briard-tether-linux-amd64" "sha256-7ThKCU3kq4VV/3rwDq5poR8B1137tUzYmmdCzDTodQg=";

  # Bridge mode (Windows' official L2 shape, and its Linux testing clone), a pure delta over
  # installMacvtap: the substrate derived from the user bridge, joined with one tap and left
  # untouched, and a clean refusal that leaves it as found. Nothing mode-independent lives here;
  # that chain is installMacvtap's.
  installBridge = import ./install-bridge.nix {
    inherit pkgs guestDisk guestBundle;
    agent = agentPkg;
    qemuBundle = qemuBundle.bundle;
    inherit tether;
  };

  # A wireless station -- the ipvtap substrate, single-anchor -- over real 802.11 framing
  # (mac80211_hwsim + hostapd + wpa_supplicant), another delta over installMacvtap.
  installWifi = import ./install-wifi.nix {
    inherit pkgs guestDisk guestBundle;
    agent = agentPkg;
    qemuBundle = qemuBundle.bundle;
  };
  # ...and the same station on a router that leases only machines it knows: it leases the flock
  # nothing, the agent refuses, and the named remedy serves.
  installWifiRefuse = import ./install-wifi.nix {
    inherit pkgs guestDisk guestBundle;
    agent = agentPkg;
    qemuBundle = qemuBundle.bundle;
    refuse = true;
  };

  # On the default macvtap substrate: the whole free-local `curl | sh` install -> green, proven by
  # an off-box LAN client reaching the app at the VIP, using the bundled qemu (no distro qemu) + a
  # nested guest; plus the cattle/pet reinstall. It carries the mode-independent chain, so the
  # default substrate is the one that proves it.
  installMacvtap = import ./install-macvtap.nix {
    # selfupdateStub serves the signed release channel over HTTP so the install runs the real
    # network path (fetch + verify + expand) rather than the BRIARD_ARTIFACTS escape hatch.
    inherit pkgs guestDisk selfupdateStub guestBundle catalog tether;
    agent = agentPkg;
    qemuBundle = qemuBundle.bundle;
  };
in
{
  # The hermetic mechanism tests, grouped into tags. flake.nix turns each group into a name list
  # in `.#test-manifest` + a flat `.#tests.<name>`; a tag is not itself buildable.
  tags = {
    # The fast mechanism core: the DRBD failover net (bring-up, promote, failover, fence, witness,
    # minority-refuses-to-promote) with the other promoter and storage mechanisms on lib.nix nodes.
    drbd = {
      guest-drbd9 = import ./guest-drbd9.nix { inherit pkgs guestModule; };
      guest-router-advert = import ./guest-router-advert.nix { inherit pkgs guestModule; }; # the service NIC takes a border router's route, the DRBD NIC no advertisement
      drbd-replicate = import ./drbd-replicate.nix { inherit pkgs guestModule; };
      drbd-promote = import ./drbd-promote.nix { inherit pkgs fixture guestModule; };
      drbd-failover = import ./drbd-failover.nix { inherit pkgs fixture guestModule; };
      reactor-evict = import ./reactor-evict.nix { inherit pkgs fixture guestModule; }; # a planned handover
      drbd-fence = import ./drbd-fence.nix { inherit pkgs fixture guestModule; };
      drbd-witness = import ./drbd-witness.nix { inherit pkgs fixture guestModule; };
      drbd-witness-loss = import ./drbd-witness-loss.nix { inherit pkgs fixture guestModule; };
      # Can the last diskful node restart while its peer is still absent? Act 1 (crash the
      # primary, the survivor promotes) is the control; act 2 restarts the survivor, cleanly and
      # then by a crash. A diskless witness can keep quorum but never grant it, so the node comes
      # back on the quorum its own meta data recorded: a property of the pinned DRBD (9.2.19
      # leaves the crashed node without quorum), which is why a pin change has to pass here.
      # Vanilla DRBD: no agent, no nesting, config baked into the image.
      drbd-survivor-restart = import ./drbd-survivor-restart.nix { inherit pkgs fixture guestModule; };
      single-node-chain = import ./single-node-chain.nix { inherit pkgs fixture guestModule; }; # a lone node runs no DRBD
      app-memory-limit = import ./app-memory-limit.nix { inherit pkgs guestModule; }; # a leak is OOM-killed inside its own app
      app-user-name = import ./app-user-name.nix { inherit pkgs guestModule; }; # an app named after the user takes the name at start, and never starts without one
      backup = import ./backup.nix { inherit pkgs fixture guestModule; }; # a ring member, through the real store, into a folder a person owns
      app-start-member = import ./app-start-member.nix { inherit pkgs guestModule; }; # of two containers on the data, the first takes the start member
      app-on-connect = import ./app-on-connect.nix { inherit pkgs guestModule; }; # a second container, started by the first connection to its port
      # The exit assertion of the lone node running no DRBD: one bad sector under a data file
      # costs one file, and the node keeps serving (under DRBD on a lone node it measured as a
      # whole-volume outage). The flock's companion spike is in `debug` below.
      media-error-lone = import ./media-error-lone.nix { inherit pkgs fixture guestModule; };
      runtime-join = import ./runtime-join.nix { inherit pkgs fixture guestModule; }; # a lone node converts to a 3-node mesh, and the survivor back to alone
      drbd-loopback-path = import ./drbd-loopback-path.nix { inherit pkgs guestModule; }; # loopback-path gating experiment
      # The maintenance-mode contract (pause → poke → resume). Hermetic, so it belongs with the
      # other one-node promoter mechanisms. Nightly.
      maintenance-contract = maintenanceContract;
      # The chain-member contract: what a unit in the promoter start-list may and may not do to
      # the promotion. Two nodes, because rule 2 needs a race loser and rule 5's consequence is a
      # handover: on one node the demote is followed 40ms later by the same node re-promoting,
      # which is what masked the severity of a rule-5 violation.
      chain-member-contract = import ./chain-member-contract.nix { inherit pkgs fixture guestModule; };
      luks-convert = luksConvert;
      # `witness-proxy` + `witness-tap-link` join this tag from outputs-private.nix —
      # both build the cloud witness. The tests above mention the cloud only in prose.
    };

    # Version-change + TLS-serving mechanisms. The version change is `app-install`'s (in
    # `install`): its upgrade half the in-place change, its broken half the health-gated rollback,
    # its reboot half converge-at-promotion (a node rendering from the volume, told nothing).
    upgrade = {
      tls-serving = tlsServing;
    };


    # The catalogued apps themselves. Everything else tests a mechanism with an app standing in;
    # these test the apps, and the properties that exist only once there is more than one.
    apps = {
      mosquitto = mosquittoTest; # the broker: its config in effect, its data on the volume
      apps-pair = appsPair; # two apps: upgrade one, the other keeps serving
      files = filesTest; # every app's directories, through the reverse proxy, signed in by the dashboard
      mealie = mealieTest; # recipes, signed in by the reverse proxy by header, never locked in
      actual-budget = actualBudgetTest; # the budget, signed in by the dashboard's provider, in a browser and by a phone's window, over https alone
      navidrome = navidromeTest; # music, signed in by the reverse proxy's address, its API open to phones
      freshrss = freshrssTest; # feeds, signed in by the reverse proxy's address, its Google Reader API open to phones
      audiobookshelf = audiobookshelfTest; # audiobooks, signed in by the dashboard's provider, its own password for phones
      docker = dockerTest; # any container, the engine nested with Arcane beside it, a published port from the LAN
      esphome = esphomeTest; # device firmware, its trusted site on the loopback, signed in by the reverse proxy's address
    };
    # Each app's contract: the tests of Briard's own code for one catalogued app (agent/hass,
    # agent/mosquitto, its agent/apps entry), on the entry the catalog ships. The tier runs them
    # nightly, because a change to Briard can break them; an update to the app runs
    # `@app-<name>` against the new entry. A test sits here and in its subject's group alike.
    app-home-assistant = {
      hass-payload = hassPayload;
      hass-recorder-check = hassRecorderCheck;
    };
    app-mosquitto = {
      mosquitto = mosquittoTest;
    };
    app-files = {
      files = filesTest;
    };
    app-freshrss = {
      freshrss = freshrssTest;
    };
    app-audiobookshelf = {
      audiobookshelf = audiobookshelfTest;
    };
    app-navidrome = {
      navidrome = navidromeTest;
    };
    app-mealie = {
      mealie = mealieTest;
    };
    app-actual-budget = {
      actual-budget = actualBudgetTest;
    };
    app-docker = {
      docker = dockerTest;
    };
    app-esphome = {
      esphome = esphomeTest;
    };
    # Real Home Assistant as an installed app (2.4 GB image boot).
    ha = {
      hass-payload = hassPayload;
      hass-failover = hassFailover;
      hass-upgrade = hassUpgrade; # real recorder schema migration through the upgrade
      hass-upgrade-rollback = hassUpgradeRollback; # real regression trips the gate → {code+data} rollback
      hass-recorder-check = hassRecorderCheck;
    };

    # Agent-in-the-loop: the agent drives a real guest under *nested*
    # QEMU over the virtio-serial channel. Needs nested KVM.
    integration = {
      agent-bringup = agentBringup;
      agent-memory-grow = agentMemoryGrow; # a guest short of memory is grown a DIMM by its host, and gives it back once it has room
      agent-disk-grow = agentDiskGrow; # an install the state disk cannot hold grows it first, or is refused when the host cannot pay
      agent-storage-move = agentStorageMove; # the disks moved to another drive by `briard storage move` under the running, writing guest: a cancel, the move, a fresh start on them
      agent-volume-resize = agentVolumeResize; # the data volume grown and shrunk through every real layer under the running guest: by `briard storage resize`, and by the node itself
      agent-readopt = agentReadopt; # an agent restart re-adopts the running guest
      agent-install-undo = agentInstallUndo; # an install killed inside its gate is undone at the next start
      agent-app-memory = agentAppMemory; # with the machine out of memory the app furthest over its peak is restarted, and one within it is not
      agent-deadman = agentDeadman; # a lone node holds (never self-outages) when its agent dies
      # The mirror of agent-deadman (host silent, guest reboots itself): here the guest goes
      # silent and the host restarts its VM. Minutes long by construction: it measures the wait,
      # because a ladder that acts too soon is worse than one that waits.
      agent-recover = agentRecover;
      # The third of the trio, the rung the other two cannot reach: here the agent fails while
      # alive, so nothing in the product can see it, which is why this is init's job, not ours.
      agent-watchdog = agentWatchdog;
      guest-rescue = guestRescue;
    };

    # The frozen host-agent self-update pivot (Type=notify commit/revert gate).
    # Hermetic — one VM, no nested guest, so it rides the tier.
    selfupdate = {
      agent-selfupdate = agentSelfupdate;
    };

    # The free-local install path. qemu-bundle proves the relocatable qemu bundle runs
    # with /nix/store masked (the stock-host condition). Hermetic — one VM, rides the tier.
    install = {
      zero-app = zeroApp; # what a fresh install actually gives you — no app
      app-install = appInstall; # and putting something on it at runtime
      app-install-broken = appInstallBroken; # broken upgrade -> gate would trip -> {code+data} rollback
      qemu-bundle = qemuBundle.test;
      report-card = reportCard;
      install-macvtap = installMacvtap; # default substrate: curl|sh -> green, off-box VIP reach, cattle/pet reinstall
      install-bridge = installBridge; # bridge mode (Windows' shape): joins the user bridge, one tap
      install-wifi = installWifi; # a wireless station: ipvtap, single-anchor, over a real access point
      install-wifi-refuse = installWifiRefuse; # ...whose router leases the flock nothing: refused, then the remedy
    };

    # Each app's edge, previous version to candidate: out of the nightly like `debug`
    # (manifest.nix), run by name by the catalog run for the apps it proposes.
    edge = builtins.listToAttrs (map (a: {
      name = "app-edge-${a.name}";
      value = edgeTest (edgeFixture a);
    }) edgeApps);

    # Debug harnesses, deliberately excluded from the curated set the nightly runs (the manifest
    # marks them uncurated; flake.nix merges them into the flat `.#tests.*` only; `tags/debug`
    # lists them). Run by hand in a repro loop.
    debug = {
      # Red by design: the edge test over the dummy's poisoning version, which never passes its
      # health gate. The proof that the gate's verdict reaches app-edge.nix.
      app-edge-dummy-bad = edgeTest (import ./fixture-app.nix {
        inherit pkgs;
        variants.next = { version = "0.0.0-bad"; env = { BRIARD_BROKEN = "1"; }; };
      });
      # The mirror of `drbd-survivor-restart` in the `drbd` tag. That is the gain side of the
      # tiebreaker guard (a restarted survivor has no runtime `quorum[NOW]`, so it can never gain
      # quorum from a diskless node); this is the keep side: a broken link between the two
      # anchors leaves `quorum[NOW]` true on both, so both keep quorum (by design), and a demote
      # landing during the split leaves the stale survivor UpToDate. Green on the pinned DRBD,
      # where the tiebreaker refuses that node's promotion; in `debug` as a probe of the DRBD
      # release, run by hand when the pin moves. The one fault shape `block()`/`crash()` cannot
      # express: nothing leaves the cluster, only the edge between the data nodes fails, and the
      # witness stays reachable from both.
      drbd-link-split = import ./drbd-link-split.nix { inherit pkgs guestModule; };
      # The companion spike (acts (a)+(b)): the same bad sector on a node that has a peer. (a)
      # proves the silent fallback in its purest form (the read of the broken sector succeeds,
      # served over the network, so nothing above DRBD can tell) and measures the re-attach
      # resync, the partial-vs-full question still open. (b) does it under `pass_on` and drives
      # the reconnect, the only thing that starts a resync while Established. The alert half of
      # (a) is not here and cannot be: the redundancy alerter is host-agent code, and a hermetic
      # node has no host.
      media-error-flock = import ./media-error-flock.nix { inherit pkgs guestModule; };
      # A stopwatch with a verdict: what an hourly history sample costs a Home Assistant with
      # synthetic history under write load (the recorder lock's acquire and hold, whether it holds,
      # whether an automation notices, the space a member pins). L0 is nested and contended, so
      # its numbers are an upper bound and move with the box: not a nightly shape.
      hass-quiesce-cost = import ./hass-quiesce-cost.nix { inherit pkgs guestModule; fixture = hassFixture; };
      # A discovery probe: breaks Home Assistant one way at a time (bad YAML,
      # corrupt .storage, broken custom integrations, a corrupt recorder) and records what each
      # candidate health signal says, so the history's health signal is chosen from evidence.
      hass-health-probe = import ./hass-health-probe.nix { inherit pkgs guestModule; fixture = hassFixture; };
      # A measurement: Home Assistant in a 1 GB guest with zram: a timeline of available
      # memory, anon, what zram holds and costs, swap-ins and memory pressure, through install,
      # start and ten idle minutes. Asserts only that the guest is 1 GB and zram is really swap.
      hass-lowmem = import ./hass-lowmem.nix { inherit pkgs guestModule; fixture = hassFixture; };
      # A stopwatch, not an assertion: how long a cold converge holds the promotion when its pull
      # is throttled to a crawl. Converge-at-promotion put a fetch on the promotion path, and every
      # chain rule we have was measured with an instant failure. It runs its full observation
      # window on purpose and prints a timeline, which is not a nightly shape.
      cold-converge-pull = import ./cold-converge-pull.nix {
        inherit pkgs guestModule;
        quadletRender = quadletRenderPkg;
      };
      # The other half of the same question: a bound on the pull buys a retry, worth having only
      # if a retry keeps the bytes already fetched. Counts the registry's transmitted bytes across
      # an uninterrupted pull and an interrupted-then-completed one; the two totals differ by a
      # third or they do not. No product assertion, a measurement.
      image-pull-resume = import ./image-pull-resume.nix { inherit pkgs; };
      # `netbird-selfhost`, `witness-proxy-gray` and `witness-proxy-fence` join this tag from
      # outputs-private.nix.
    };
  };

  # Build artifacts, not tests: the product agent binary, the bootable guest qcow2 and the
  # Windows arms. Consumed by the fleet of the private sibling repo
  # + demo scripts, so they stay reachable by name (`.#artifacts.<name>`).
  artifacts = {
    guest-disk = guestDisk;
    agent = agentPkg;
    # The Windows host agent, cross-compiled; staged into the release's windows-amd64 arm.
    agent-windows = pkgs.callPackage ../agent/package.nix { version = agentVersion; goos = "windows"; winres = "agent/cmd/briard-agent/briard-agent.rc"; };
    # The notification-area icon beside it, a GUI program: no console window opens at logon.
    tray-windows = pkgs.callPackage ../agent/package.nix { subPackage = "agent/cmd/briard-tray"; version = agentVersion; goos = "windows"; gui = true; winres = "agent/cmd/briard-tray/briard-tray.rc"; };
    # The guest's network on Windows over WinpkFilter's driver, a Windows service beside the agent.
    ndis-windows = pkgs.callPackage ../agent/package.nix { subPackage = "agent/cmd/briard-ndis"; version = agentVersion; goos = "windows"; winres = "agent/cmd/briard-ndis/briard-ndis.rc"; };
    # The Store's installer stub, a GUI program too: `publish-release.sh setup` appends a published
    # windows arm to it.
    setup-windows = pkgs.callPackage ../agent/package.nix { subPackage = "agent/cmd/briard-setup"; version = agentVersion; goos = "windows"; gui = true; winres = "agent/cmd/briard-setup/briard-setup.rc"; };
    qemu-bundle = qemuBundle.bundle; # the relocatable qemu the free-local installer ships
    # The Windows arm of the same thing: QEMU cross-built here from a pinned release over MSYS2's
    # libraries (qemu-bundle-windows.nix says how). Its proof is a boot on a Windows machine, not
    # CI -- a Linux runner cannot run it.
    qemu-bundle-windows = qemuBundleWindows.bundle;
    # The TAP driver of a Windows node on briard's network bridge: OpenVPN's signed tap-windows6
    # installer, pinned by hash and served from our channel. New installs have no use for it. A kernel
    # driver is signed by whoever Microsoft attests, so these bytes are never rebuilt here. 9.24.7 is
    # the newest standalone installer; later builds ship only as merge modules for someone else's MSI.
    tap-windows = pkgs.fetchurl {
      url = "https://build.openvpn.net/downloads/releases/tap-windows-9.24.7-I601-Win10.exe";
      hash = "sha256-HETnerFI3fsXTegEEQDvw4xPI1ABg/r/iPm62sV4Ljw=";
    };
    # WinpkFilter's driver, which briard-ndis works over: NT Kernel's signed package, pinned by hash and
    # served from our channel, byte for byte, as its license asks (third-party/WinpkFilter-EULA.txt, which a
    # release carries beside it). The agent runs its installer.
    winpkfilter = pkgs.fetchurl {
      url = "https://github.com/wiresock/ndisapi/releases/download/v3.6.2/Windows.Packet.Filter.3.6.2.1.x64.msi";
      hash = "sha256-nDiMC38Yn3+phyC64srs99ZPMJEIOLgLQ47PiVa4UCw=";
    };
    inherit tether;
    tether-windows = tetherRelease "briard-tether-windows-amd64.exe" "sha256-KA4fuJ3N8W0uA5Mg5rKl3mG6VXXCjUWtXDhBsNhVuls=";
    net-wrap = netWrap; # macvtap launch wrapper; the fleet runs on it too
    guest-bundle = guestBundle; # the guest's briard binaries, shipped in the host chain
  };
}
