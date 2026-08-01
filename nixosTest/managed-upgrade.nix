# M3.3: the real agent drives a managed upgrade to a deliberately-broken generation,
# the health-gate trips, and it auto-rolls-back {code + data} together (DESIGN §7.4).
# Builds on the M5.3b nested-guest harness: same boot + bring-up, then the driver runs
# guest.Manager.Upgrade (promoter-coordinated, M3.4) against the baked broken system.
# Heavy (nested VM), so it rides the `integration` tag; `nix flake check` skips it. Run:
#   nix build .#tests.managed-upgrade -L   (or the whole tag: nix build .#integration)
#
# SUBSTRATE (V3.6d default = macvtap; B.37): the guest's service NIC is a macvtap child of a real
# VLAN NIC (eth1) and an OFF-BOX CLIENT reaches the VIP -- the real-deployment reach path. The
# rollback logic the test values (broken upgrade -> in-guest health-gate -> {code+data} snapshot
# rollback) is substrate-INDEPENDENT: it runs in-guest / over the virtio-serial control socket and
# never depends on host->VIP reach. The ONLY thing that ever was bridge-specific here was the host
# curling the VIP -- which macvtap forbids by design (macvtap isolates host<->guest), and which no
# real home uses (a LAN client reaches the VIP, never the host reaching its own guest). Moving that
# assert to a client node (like install-macvtap/install-bridge) makes the whole test substrate-
# agnostic; we run it on the macvtap default. Bridge stays a supported product fallback proven end
# to end by install-bridge.nix (its own off-box-client VIP reach), so no separate bridge upgrade
# test is needed -- it would re-prove only a reach path install-bridge already covers.
#
# (History: B.37 was the open question "is managed-upgrade's post-rollback VIP timeout on macvtap a
# real defect or a test artifact?" -- resolved a test-shim artifact: it was the single-node
# host-reaches-guest-via-macvlan-shim topology, never the substrate. This test is the client-based
# resolution folded back in.)
#
# V3.17(e): THE BROKEN GENERATION IS FETCHED, NOT BAKED. It used to ride the disk via
# system.extraDependencies — a whole second OS closure in the image, which is what made the
# fixture disk expensive. Now the L1 host serves it from a real signed binary cache
# (./test-cache.nix) and the driver stages it before upgrading, which is also the truer
# rehearsal: a field node receives every generation this way. The driver PROVES the guest
# lacks it first, so re-baking it by accident fails the run instead of quietly making it
# vacuous ([[verification-assertions-must-fail]]).
{ pkgs, guestDisk, driver, netWrap }:
#
# The cache lives on the CLIENT, not the host, and that is forced rather than chosen: macvtap
# isolates host from guest, which is the very property this test asserts elsewhere — so the
# guest cannot reach a cache on its own host. It reaches an off-box LAN peer instead, which is
# also what a real node does.
let
  cache = import ./test-cache.nix { inherit pkgs; } {
    paths = [ guestDisk.brokenSystem ];
    host = "192.168.1.2"; # the client
  };
in
pkgs.testers.runNixOSTest {
  name = "managed-upgrade";
  skipTypeCheck = true;

  nodes = {
    host =
      { ... }:
      {
        virtualisation.memorySize = 4096;
        virtualisation.cores = 4;
        virtualisation.diskSize = 12288; # the overlay + data disk + the served broken closure
        virtualisation.vlans = [ 1 ]; # eth1 on the shared 192.168.1.0/24 L2 (the LAN)
        virtualisation.qemu.options = [ "-cpu" "host" ]; # expose vmx -> nested KVM in L1
        networking.useDHCP = false;
        networking.interfaces.eth1.ipv4.addresses = [
          { address = "192.168.1.1"; prefixLength = 24; }
        ];
        environment.systemPackages = [ pkgs.qemu driver pkgs.iproute2 pkgs.curl ];
      };

    # The off-box client that reaches the VIP through the guest's macvtap -- the real-deployment
    # reach path (a LAN peer curls the VIP; the host never reaches its own guest under macvtap).
    client =
      { ... }:
      {
        imports = [ cache.module ]; # holds + serves the broken generation the guest must fetch
        virtualisation.vlans = [ 1 ];
        networking.useDHCP = false;
        networking.interfaces.eth1.ipv4.addresses = [
          { address = "192.168.1.2"; prefixLength = 24; }
        ];
        # The guest substitutes from this node, so the cache port must actually be reachable
        # (B.27 — nothing here faces a real network).
        networking.firewall.enable = false;
        environment.systemPackages = [ pkgs.curl pkgs.iputils ];
      };
  };

  testScript = ''
    start_all()
    host.wait_for_unit("multi-user.target")
    client.wait_for_unit("multi-user.target")
    host.succeed("ls -l /dev/kvm")
    client.wait_until_succeeds("ping -c1 -W2 192.168.1.1", timeout=30)

    # Stand up the stand-in cache.briard.io on the client and prove it serves the broken
    # generation signed, before the guest is asked to fetch it.
    ${cache.start "client"}

    # The guest's service NIC is a macvtap child of the real VLAN NIC (eth1) -- NO host-side bridge
    # or macvlan shim. The host keeps its IP on eth1 and cannot reach the guest over IP (macvtap
    # isolation); only the off-box client can.
    host.succeed(
        "ip link add link eth1 name svc0 type macvtap mode bridge && ip link set svc0 up"
    )
    host.succeed("ip -d link show svc0 | grep -q macvtap")

    host.succeed("qemu-img create -f qcow2 -b ${guestDisk}/nixos.qcow2 -F qcow2 /tmp/guest.qcow2")
    host.succeed("truncate -s 512M /tmp/data.img")

    # Boot + bring up (M5.3b), then drive the broken upgrade (BROKEN_SYSTEM set) on macvtap.
    # SERVICE_MAC is required under macvtap (the wrapper pins svc0 to it so qemu's mac= matches;
    # else inbound frames to the device's random MAC never reach the guest).
    host.succeed(
        "systemd-run --unit=briard-driver --collect "
        "--setenv=QEMU=${pkgs.qemu}/bin/qemu-system-x86_64 --setenv=ACCEL=kvm:tcg "
        "--setenv=GUEST_DISK=/tmp/guest.qcow2 --setenv=DATA_DISK=/tmp/data.img "
        "--setenv=CONTROL_SOCK=/run/briard-ctl.sock --setenv=NODE=guest "
        "--setenv=SERVICE_TAP=svc0 --setenv=SERVICE_MAC=52:54:00:aa:bb:cc "
        "--setenv=NET_MODE=macvtap --setenv=NET_WRAP_BIN=${netWrap}/bin/briard-net-wrap "
        "--setenv=BROKEN_SYSTEM=${guestDisk.brokenSystem} "
        f"--setenv=STAGE_FROM={cache_url} "
        f"--setenv=STAGE_FROM_KEY={cache_pubkey} "
        "--setenv=GUEST_SERIAL=/tmp/guest-console.log "
        "${driver}/bin/driver"
    )

    host.wait_until_succeeds("journalctl -u briard-driver | grep -q CONVERGED", timeout=900)

    # V3.17e: the guest did NOT hold the broken generation and fetched it over the cache. The
    # driver fatals if the closure was already present, so this marker cannot appear on a disk
    # that still bakes it -- which is what stops the deletion from silently going vacuous.
    host.wait_until_succeeds("journalctl -u briard-driver | grep -q STAGED_BROKEN", timeout=900)
    # NB: no pre-upgrade healthz check -- the driver quiesces (stops) the payload right after
    # CONVERGED, so it would race the upgrade. Bring-up health is proven by M5.3b.

    # The broken upgrade trips the (in-guest) health-gate and rolls back {code + data}. The driver
    # emits ROLLED_BACK only for a *real* rollback past the snapshot; a pre-snapshot failure emits
    # UPGRADE_FAILED_EARLY instead, so a no-op can't satisfy this. This whole path is driver<->guest
    # over the control socket + the guest's in-guest health probe -- no host->VIP reach involved.
    # (On a hang, `nix log` on this derivation has the full driver journal.)
    host.wait_until_succeeds("journalctl -u briard-driver | grep -q ROLLED_BACK", timeout=300)
    # Prove the upgrade actually progressed (switch -> start -> gate), not a no-op:
    host.succeed("journalctl -u briard-driver | grep -q 'health-gate tripped'")

    # Code rolled back: the OFF-BOX client sees /healthz green *again* -- only the pre-upgrade
    # (good) payload answers 200; the broken generation 503s forever, so green ⇒ back on the old
    # closure, reached over the macvtap.
    client.wait_until_succeeds("curl -fsS http://192.168.1.100:8080/healthz", timeout=180)

    # Data rolled back: ticks are back near the pre-upgrade snapshot, never the broken window's
    # poison (999999999) -- proving restore reverted the data, not the code alone.
    import json
    ticks = json.loads(client.succeed("curl -fsS http://192.168.1.100:8080/state"))["ticks"]
    assert ticks < 1000000, f"data NOT restored from snapshot: ticks={ticks}"
    print(f"managed upgrade rolled back to healthy payload at tick {ticks} "
          "(off-box client reached the macvtap VIP)")
    print(host.succeed("journalctl -u briard-driver | tail -40"))
  '';
}
