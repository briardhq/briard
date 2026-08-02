# B.28 — the SIMPLEST deterministic reproduction of the promote-vs-stop systemd deadlock,
# stripped of everything downstream (no broken payload, no snapshot/restore, no btrfs race).
#
# It boots one guest, lets drbd-reactor promote r0 (so drbd-services@r0.target is active and
# the `Before=drbd-reactor.service` drop-in is written), then times a BARE `reactor.pause`
# (`systemctl stop drbd-reactor`). On the buggy config the reactor, as it stops, tears down
# its own `drbdsetup events2` feed, restarts it, re-emits exists-events, and fires one last
# `systemctl start drbd-services@r0.target` — which systemd sequences BEHIND the reactor's own
# stop (the Before= ordering), so neither can proceed → ~90s SIGKILL. Fixed config → a few ms.
#
# Unlike an upgrade test this asserts on the DEADLOCK itself (pause duration), which is
# deterministic (the 90s hang was 16/16 across earlier runs; only the downstream unmount was
# the flaky 1-in-8). So this test is a clean red/green gate for the fix. Debug tag; NOT nightly.
{ pkgs, guestDisk, driver, netWrap }:
pkgs.testers.runNixOSTest {
  name = "reactor-pause-deadlock";
  skipTypeCheck = true;

  nodes.host =
    { ... }:
    {
      virtualisation.memorySize = 4096;
      virtualisation.cores = 4;
      virtualisation.diskSize = 12288;
      virtualisation.vlans = [ ];
      virtualisation.qemu.options = [ "-cpu" "host" ]; # nested KVM in L1 (the slow env the deadlock needs)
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
    host.succeed(
        "systemd-run --unit=briard-driver --collect "
        "--setenv=QEMU=${pkgs.qemu}/bin/qemu-system-x86_64 --setenv=ACCEL=kvm:tcg "
        "--setenv=GUEST_DISK=/tmp/guest.qcow2 --setenv=DATA_DISK=/tmp/data.img "
        "--setenv=CONTROL_SOCK=/run/briard-ctl.sock --setenv=NODE=guest "
        "--setenv=SERVICE_TAP=svc0 --setenv=SERVICE_MAC=52:54:00:aa:bb:cc --setenv=NET_MODE=macvtap --setenv=NET_WRAP_BIN=${netWrap}/bin/briard-net-wrap --setenv=PAUSE_ONLY=1 "
        "--setenv=GUEST_SERIAL=/tmp/guest-console.log "
        "${driver}/bin/driver"
    )

    host.wait_until_succeeds("journalctl -u briard-driver | grep -q CONVERGED", timeout=900)
    # The driver times the bare reactor.pause and prints REACTOR_PAUSE_MS=<n>.
    host.wait_until_succeeds("journalctl -u briard-driver | grep -q REACTOR_PAUSE_MS", timeout=180)
    line = host.succeed("journalctl -u briard-driver | grep REACTOR_PAUSE_MS | tail -1")
    print("pause timing:", line.strip())
    import re
    ms = int(re.search(r'REACTOR_PAUSE_MS=(\d+)', line).group(1))
    # A clean stop is milliseconds; the deadlock is the full ~90s TimeoutStopSec. 10s splits them
    # with a huge margin either way. This asserts the deadlock is GONE.
    assert ms < 10000, f"reactor.pause took {ms}ms — the promote-vs-stop deadlock is present (expect <10s)"
    print(f"OK: reactor.pause completed in {ms}ms (no deadlock)")
  '';
}
