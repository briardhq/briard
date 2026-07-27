# V2.0c — the converge-and-serve half of §7.7, host-driven. The refuse half (a node
# whose running code != its data's pinned code identity defers instead of serving stale
# code) is proven hermetically by converge-at-promotion.nix; this proves the *other* half:
# the host agent, the single owner of every OS-generation switch (DESIGN Principle 8),
# reads that pinned identity (os.reqsystem) and drives the switch itself so the node ends
# up running the pinned closure and serving.
#
# Builds on the M5.3b nested-guest harness (same boot + bring-up as managed-upgrade), then
# the driver stages the code identity an upgraded peer would have replicated and runs
# guest.Manager.Converge against the disk's baked second generation (guestDisk.v1System).
# Heavy (nested VM), so it rides the `integration` tag; `nix flake check` skips it. Run:
#   nix build .#tests.converge-system -L   (or the whole tag: nix build .#integration)
{ pkgs, guestDisk, driver, netWrap }:
pkgs.testers.runNixOSTest {
  name = "converge-system";
  skipTypeCheck = true;

  nodes.host =
    { ... }:
    {
      virtualisation.memorySize = 4096;
      virtualisation.cores = 4;
      virtualisation.diskSize = 12288; # the overlay + data disk + the baked second closure
      virtualisation.vlans = [ ];
      virtualisation.qemu.options = [ "-cpu" "host" ]; # expose vmx -> nested KVM in L1
      environment.systemPackages = [ pkgs.qemu driver pkgs.iproute2 pkgs.curl ];
    };

  testScript = ''
    host.wait_for_unit("multi-user.target")
    host.succeed("ls -l /dev/kvm")

    host.succeed(
        "ip link add parent type veth peer name parent_peer && ip link set parent_peer up && ip link set parent up && "
        "ip link add link parent name shim0 type macvlan mode bridge && ip addr add 192.168.1.1/24 dev shim0 && ip link set shim0 up && "
        "ip link add link parent name svc0 type macvtap mode bridge && ip link set svc0 up"
    )

    host.succeed("qemu-img create -f qcow2 -b ${guestDisk}/nixos.qcow2 -F qcow2 /tmp/guest.qcow2")
    host.succeed("truncate -s 512M /tmp/data.img")

    # Boot + bring up (M5.3b), then drive the host-owned converge (CONVERGE_SYSTEM set).
    host.succeed(
        "systemd-run --unit=briard-driver --collect "
        "--setenv=QEMU=${pkgs.qemu}/bin/qemu-system-x86_64 --setenv=ACCEL=kvm:tcg "
        "--setenv=GUEST_DISK=/tmp/guest.qcow2 --setenv=DATA_DISK=/tmp/data.img "
        "--setenv=CONTROL_SOCK=/run/briard-ctl.sock --setenv=NODE=guest "
        "--setenv=SERVICE_TAP=svc0 --setenv=SERVICE_MAC=52:54:00:aa:bb:cc --setenv=NET_MODE=macvtap --setenv=NET_WRAP_BIN=${netWrap}/bin/briard-net-wrap "
        "--setenv=CONVERGE_SYSTEM=${guestDisk.v1System} "
        "--setenv=GUEST_SERIAL=/tmp/guest-console.log "
        "${driver}/bin/driver"
    )

    host.wait_until_succeeds("journalctl -u briard-driver | grep -q CONVERGED", timeout=900)

    # The host reads the data's pinned code identity and drives os.switch to it; the driver
    # emits CONVERGED_SYSTEM only after a post-switch os.system read confirms the guest now
    # runs *exactly* the pinned closure (so a no-op can't satisfy this) -- and it aborts
    # (log.Fatalf) if the node was already on the pin, if the switch failed, or if the read
    # doesn't match. (On a hang, `nix log` on this derivation has the full driver journal.)
    host.wait_until_succeeds(
        "journalctl -u briard-driver | grep -qF 'CONVERGED_SYSTEM system=${guestDisk.v1System}'",
        timeout=300,
    )

    # And it still serves after the host-driven generation switch -- the converge-and-serve
    # payoff: the gate passes (code == data pin) and the payload answers at the VIP.
    host.wait_until_succeeds("curl -fsS http://192.168.1.100:8080/healthz", timeout=180)
    print("host drove the OS-generation switch to the data's pin; node runs it and serves")
    print(host.succeed("journalctl -u briard-driver | tail -30"))
  '';
}
