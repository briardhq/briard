# B.30 — the maintenance-mode CONTRACT suite. "stop drbd-reactor == maintenance mode"
# (M3.4) is an abuse that rides on properties nothing enforced; B.28 was a violation of
# them caught only incidentally, through a flaky managed-upgrade. This asserts the contract
# DIRECTLY, so the next violation fails a named gate instead of hiding.
#
# It boots the real guest under nested QEMU, brings up + promotes r0 (M5.3b), then the driver
# (PAUSE_ONLY) drives one pause → poke → resume lifecycle, printing a marker per contract
# point (see runMaintenanceContract). We assert the full progression here, plus the external
# half the driver can't fully see: /healthz serving and the tick counter's continuity across
# the payload restart (the data mount was never torn down). Contract #1 (pause is prompt, no
# promote-vs-stop deadlock) is guarded separately by the deterministic reactor-pause-deadlock
# test; here REACTOR_PAUSE_MS is just the lifecycle's entry.
#
# Heavy (nested VM), so it rides the `integration` tag with the other agent-in-the-loop
# tests. Run: nix build .#tests.maintenance-contract -L  (or the tag: nix build .#integration)
{ pkgs, guestDisk, driver, netWrap }:
pkgs.testers.runNixOSTest {
  name = "maintenance-contract";
  skipTypeCheck = true;

  nodes.host =
    { ... }:
    {
      virtualisation.memorySize = 4096;
      virtualisation.cores = 4;
      virtualisation.diskSize = 12288;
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

    # Boot + bring up (M5.3b), then drive the maintenance-mode contract lifecycle (PAUSE_ONLY).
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

    # The whole lifecycle terminates in MAINTENANCE_CONTRACT_OK. Any contract violation is a
    # fatal in the driver, so the marker never prints and this times out -- the journal tail
    # (printed below) then carries the "CONTRACT VIOLATED" reason. Generous timeout: pause +
    # two 8s settle windows + the payload's ~3s slow-start restart.
    host.wait_until_succeeds("journalctl -u briard-driver | grep -q MAINTENANCE_CONTRACT_OK", timeout=300)

    # Assert the progression explicitly -- each contract point was reached in order, so a
    # future regression that skips (say) the promoter-inert stage can't pass on the OK alone.
    for marker in [
        "REACTOR_PAUSE_MS",             # #1 pause happened (duration gated by reactor-pause-deadlock)
        "CONTRACT_PAUSE_NONDESTRUCTIVE", # #2 Primary+quorate, payload not bounced by the pause
        "CONTRACT_PAUSED_PROMOTER_INERT",# #3 deliberate payload stop drew no demote/failover
        "CONTRACT_PAYLOAD_RESTARTED",    # #3 payload recovered with the mount intact
        "CONTRACT_RESUME_CLEAN",         # #4 resume re-adopted (no demote, no bounce)
    ]:
        host.succeed(f"journalctl -u briard-driver | grep -q {marker}")

    # External confirmation of the mount-survival proof (#3), independent of the driver's own
    # check: the tick counter reported after the restart is >= the pre-stop value. A torn-down
    # /var/lib/briard would reload from tick 0, so a fresh-mount regression shows up as a reset.
    import re
    log = host.succeed("journalctl -u briard-driver")
    pre = int(re.search(r'CONTRACT_PAUSE_NONDESTRUCTIVE ticks=(\d+)', log).group(1))
    post = int(re.search(r'CONTRACT_PAYLOAD_RESTARTED ticks=(\d+)', log).group(1))
    assert post >= pre, f"data mount lost across the paused restart: ticks {pre} -> {post}"

    # And the payload is serving again at the VIP after the whole lifecycle (belt-and-suspenders
    # to the driver's healthz wait): green here ⇒ the promoter resumed onto a live, mounted node.
    host.wait_until_succeeds("curl -fsS http://192.168.1.100:8080/healthz", timeout=30)
    print(f"maintenance contract held: ticks {pre} -> {post}, payload serving")
    print(host.succeed("journalctl -u briard-driver | tail -40"))
  '';
}
