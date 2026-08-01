# V3.17(b) — a guest receives a system closure it does not have.
#
# This is the gap V3.17 was filed for. Every closure a guest could ever switch to had
# arrived BAKED ONTO ITS DISK at image-build time (system.extraDependencies), so the
# upgrade machinery — announce, snapshot, os.switch, health-gate, roll back — was real and
# tested while the delivery half underneath it did not exist. A field node could only ever
# switch to the one generation it shipped with. This test is the other half: a closure the
# guest genuinely lacks is fetched over a binary cache and activated.
#
# WHAT MAKES IT A REAL PROOF. The target is the booted guest plus one marker file, and it
# is baked into no disk — note it is deliberately NOT the disk's own `.v1System`, which IS
# baked and would be satisfied from the local store. The driver then proves the absence
# rather than assuming it, using a read that cannot answer for an absent closure: `os.components`
# resolves paths INSIDE it. Reading BEFORE staging must fail; reading AFTER must succeed. Drop
# the fetch and the test fails at the second read — it cannot pass vacuously against a disk that
# had the closure all along ([[verification-assertions-must-fail]]).
#
# THE CACHE IS REAL, AND SIGNED. nix-serve on the L1 host serves the target from the L1
# store, signing narinfos with a keypair generated inside the test — so the guest does a
# genuine signature-checked substitution with `require-sigs` at its production default.
# Relaxing that would have skipped the integrity binding that makes a fetched closure
# trustworthy at all. nix-serve rather than a static file cache because a `nix copy` into a
# file:// cache must write the WHOLE closure (nix refuses to write a cache whose references
# it does not hold — the same rule that shaped V3.17a's publish model), which here would
# mean ~1.6 GB of copying to deliver a few kilobytes of delta. nix-serve synthesises
# narinfos from the store on demand, so the test pays for the delta only. The guest speaks
# the identical protocol either way.
#
# The guest is pointed at that cache by the host, per call (os.stage's StageSource), NOT by
# rebuilding the image with different substituters — a test-only disk variant is a
# multi-GB build, and killing exactly those is what V3.17(e) is for.
#
# Heavy (nested VM), so it rides the `integration` tag; `nix flake check` skips it. Run:
#   nix build .#tests.os-stage -L
{
  pkgs,
  guestDisk,
  stagedSystem,
  driver,
  netWrap,
}:
pkgs.testers.runNixOSTest {
  name = "os-stage";
  skipTypeCheck = true;

  nodes.host =
    { ... }:
    {
      virtualisation.memorySize = 4096;
      virtualisation.cores = 4;
      virtualisation.diskSize = 12288;
      virtualisation.vlans = [ ];
      virtualisation.qemu.options = [ "-cpu" "host" ]; # expose vmx -> nested KVM in L1
      # The target closure must be in THIS store for nix-serve to have anything to serve —
      # it is the stand-in for cache.briard.io holding a freshly published release.
      virtualisation.additionalPaths = [ stagedSystem ];
      environment.systemPackages = [
        pkgs.qemu
        driver
        pkgs.iproute2
        pkgs.curl
      ];

      # The fake cache.briard.io. Started by hand from the testScript, once its signing key
      # exists — the key is generated at run time so nothing secret-shaped is committed and
      # the real cache key is never involved.
      services.nix-serve = {
        enable = true;
        bindAddress = "0.0.0.0"; # reachable from the nested guest at 192.168.1.1
        port = 8080;
        secretKeyFile = "/run/briard-cache.key";
      };
      systemd.services.nix-serve.wantedBy = pkgs.lib.mkForce [ ];

      # The nested guest reaches the cache on the L1 host's shim address; nothing here
      # faces a real network (B.27 — the same reason the fleet's L1 launchers do this).
      networking.firewall.enable = false;
    };

  testScript = ''
    host.wait_for_unit("multi-user.target")
    host.succeed("ls -l /dev/kvm")

    # Sign with a keypair minted here. The guest is told this public key for this one
    # os.stage call, which swaps WHICH key it trusts without ever weakening require-sigs.
    host.succeed("nix-store --generate-binary-cache-key briard-test-1 /run/briard-cache.key /run/briard-cache.pub")
    pubkey = host.succeed("cat /run/briard-cache.pub").strip()
    host.succeed("systemctl start nix-serve")
    host.wait_for_open_port(8080)

    # The cache really serves the target: its narinfo exists and is signed by our key.
    # Checked from the L1 side first, so a later guest-side failure is unambiguously the
    # guest's fetch and not a broken fixture.
    store_hash = "${stagedSystem}".split("/")[3].split("-")[0]
    narinfo = host.succeed(f"curl -sf http://127.0.0.1:8080/{store_hash}.narinfo")
    assert "briard-test-1:" in narinfo, f"target narinfo is not signed by the test key:\n{narinfo}"

    host.succeed(
        "ip link add parent type veth peer name parent_peer && ip link set parent_peer up && ip link set parent up && "
        "ip link add link parent name shim0 type macvlan mode bridge && ip addr add 192.168.1.1/24 dev shim0 && ip link set shim0 up && "
        "ip link add link parent name svc0 type macvtap mode bridge && ip link set svc0 up"
    )

    host.succeed("qemu-img create -f qcow2 -b ${guestDisk}/nixos.qcow2 -F qcow2 /tmp/guest.qcow2")
    host.succeed("truncate -s 512M /tmp/data.img")

    # Boot + bring up (M5.3b), then drive the staging run (STAGE_SYSTEM set).
    host.succeed(
        "systemd-run --unit=briard-driver --collect "
        "--setenv=QEMU=${pkgs.qemu}/bin/qemu-system-x86_64 --setenv=ACCEL=kvm:tcg "
        "--setenv=GUEST_DISK=/tmp/guest.qcow2 --setenv=DATA_DISK=/tmp/data.img "
        "--setenv=CONTROL_SOCK=/run/briard-ctl.sock --setenv=NODE=guest "
        "--setenv=SERVICE_TAP=svc0 --setenv=SERVICE_MAC=52:54:00:aa:bb:cc --setenv=NET_MODE=macvtap --setenv=NET_WRAP_BIN=${netWrap}/bin/briard-net-wrap "
        "--setenv=STAGE_SYSTEM=${stagedSystem} "
        "--setenv=STAGE_FROM=http://192.168.1.1:8080 "
        f"--setenv=STAGE_FROM_KEY={pubkey} "
        "--setenv=GUEST_SERIAL=/tmp/guest-console.log "
        "${driver}/bin/driver"
    )

    # CONVERGED = booted + brought up; then the staging sequence.
    host.wait_until_succeeds("journalctl -u briard-driver | grep -q CONVERGED", timeout=600)
    # STAGED = os.components could not read the closure, the fetch ran, and then it could — so
    # bytes crossed the wire into a store that did not have them. Anchored at end-of-line
    # only: journalctl prefixes every line with a timestamp/unit, so '^STAGED$' would never
    # match, and an unanchored 'STAGED' would be satisfied by STAGED_SYSTEM.
    host.wait_until_succeeds("journalctl -u briard-driver | grep -qE 'STAGED$'", timeout=900)
    # V3.17c1: the activation method was decided from a REAL toplevel's boot components,
    # before activating. A userland-only delta must read as `switch`; `reboot` here would
    # mean every routine update costs a boot.
    host.wait_until_succeeds("journalctl -u briard-driver | grep -q 'ACTIVATION method=switch'", timeout=900)
    # STAGED_SYSTEM = the fetched closure is not just present but activated and running.
    host.wait_until_succeeds("journalctl -u briard-driver | grep -q STAGED_SYSTEM", timeout=900)

    line = host.succeed("journalctl -u briard-driver | grep STAGED_SYSTEM | tail -1")
    assert "${stagedSystem}" in line, f"guest runs the wrong system: {line}"
    print("V3.17b: guest fetched a closure it did not have, and is running it —", line.strip())
  '';
}
