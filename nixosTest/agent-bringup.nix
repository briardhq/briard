# M5.3b / V1.0: the real product `agent` (host mode) boots the real guest disk under
# NESTED QEMU and drives DRBD bring-up over the virtio-serial channel, converging to
# quorate Primary, then holds it in its observe loop. This is the integration test the
# net.Pipe unit tests stand in for, and (V1.0) the end-to-end proof that the host path
# promoted out of the driver actually works. Heavy (a nested VM + a multi-GB guest
# disk), so it is a custom `integration` flake output, NOT a `check` -- `nix flake
# check` (CI) never runs it. Run on demand:
#   nix build .#integration.agent-bringup -L
{ pkgs, guestDisk, agent }:
pkgs.testers.runNixOSTest {
  name = "agent-bringup";
  skipTypeCheck = true; # systemd-run + backgrounded driver, dynamic asserts

  nodes.host =
    { ... }:
    {
      virtualisation.memorySize = 4096; # room for L1 + the nested 2G guest
      virtualisation.cores = 4;
      virtualisation.diskSize = 10240; # the overlay + data disk live here
      virtualisation.vlans = [ ]; # no framework eth1 -- our br0 owns 192.168.1.0/24 (the VIP subnet)
      virtualisation.qemu.options = [ "-cpu" "host" ]; # expose vmx -> nested KVM in L1
      environment.systemPackages = [ pkgs.qemu agent pkgs.iproute2 pkgs.curl ];
    };

  testScript = ''
    host.wait_for_unit("multi-user.target")
    host.succeed("ls -l /dev/kvm")  # nested KVM present in L1

    # A service L2 for the guest's VIP: a bridge L1 owns (192.168.1.1) + a tap on it
    # the guest's eth1 attaches to, so L1 can reach the VIP (192.168.1.100).
    host.succeed(
        "ip link add br0 type bridge && ip addr add 192.168.1.1/24 dev br0 && ip link set br0 up && "
        "ip tuntap add tap0 mode tap && ip link set tap0 master br0 && ip link set tap0 up"
    )

    # Writable overlay of the read-only store qcow2 + a blank DRBD backing disk.
    host.succeed("qemu-img create -f qcow2 -b ${guestDisk}/nixos.qcow2 -F qcow2 /tmp/guest.qcow2")
    host.succeed("truncate -s 512M /tmp/data.img")

    # Run the product agent (host mode = no --guest): boots the guest, drives the
    # ordered bring-up (data -> payload -> VIP), then holds it in the observe loop so
    # systemd-run stays up. Same env contract the driver used (host.ConfigFromEnv).
    host.succeed(
        "systemd-run --unit=briard-agent --collect "
        "--setenv=QEMU=${pkgs.qemu}/bin/qemu-system-x86_64 --setenv=ACCEL=kvm:tcg "
        "--setenv=GUEST_DISK=/tmp/guest.qcow2 --setenv=DATA_DISK=/tmp/data.img "
        "--setenv=CONTROL_SOCK=/run/briard-ctl.sock --setenv=NODE=guest "
        "--setenv=SERVICE_TAP=tap0 --setenv=STATUS_EVERY=2s "
        "${agent}/bin/agent"
    )

    # The agent prints CONVERGED once the guest reports quorate Primary.
    host.wait_until_succeeds("journalctl -u briard-agent | grep -q CONVERGED", timeout=900)

    # The whole point: L1 reaches the payload's /healthz at the agent-claimed VIP.
    host.wait_until_succeeds("curl -fsS http://192.168.1.100:8080/healthz", timeout=90)
    # The V1.0 piece beyond the driver: the standing observe loop reports the *correct*
    # converged NodeStatus -- quorate primary AND payload healthy (a failable assertion:
    # health follows the real probe, so it only flips true once the payload actually serves).
    host.wait_until_succeeds(
        "journalctl -u briard-agent | grep -q 'status node=guest role=anchor primary=true quorate=true connected=0 healthy=true'",
        timeout=60,
    )
    print(host.succeed("journalctl -u briard-agent | tail -20"))
  '';
}
