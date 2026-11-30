# A leak stays in its own app.
#
# An app declaring its memory gets a container limit of quadlet.MemoryLimitFactor times its peak
# (and what it typically holds in swap). The renderer's unit test proves the quadlet source says so; this
# proves the rest on a booted guest: quadlet passes the lines into the generated systemd unit, the
# kernel enforces them on that unit's whole cgroup, and a process growing past the limit is killed
# by a cgroup out-of-memory (the kernel names the two differently) while the app and everything
# beside it carry on. systemd writes the kill down for the unit, which is the record the guest agent
# reads to tell the household.
#
# The leak (`tail /dev/zero`: one endless line, buffered without bound) runs in a child cgroup of
# the unit, not in the container: the fixture image holds only its own binary, so there is nothing
# to `podman exec`. A container's own processes live under such a child too, and the unit limit
# covers its whole subtree, so the charge lands exactly where a leaking app's would.
{ pkgs, guestModule }:

let
  h = import ./lib.nix { inherit pkgs guestModule; };
  # 16 MB typical and a peak of 32 -> MemoryMax 64 MB, MemorySwapMax 16 MB: small enough that the leak meets the
  # app's limit long before it could meet the guest's.
  fixture = import ./fixture-app.nix { inherit pkgs; minMemoryMB = 16; peakMemoryMB = 32; };
  node = h.mkNode {
    inherit fixture;
    replicated = false;
    resource = h.mkResource [ { name = "node1"; id = 0; } ];
  };
  unit = "briard-dummy-app.service";
in
pkgs.testers.runNixOSTest {
  name = "app-memory-limit";
  nodes.node1 = {
    imports = [ node ];
    # The product's value, which the test framework overrides: nixpkgs' test instrumentation sets
    # vm.panic_on_oom = mkDefault 2 so a test dies loudly on any OOM, and mode 2 panics on a cgroup
    # OOM too, turning the containment under test into a guest crash (without this line, the leak
    # panics the kernel). The shipped guest sets nothing, so it runs the kernel default 0, where a
    # cgroup OOM kills inside the cgroup.
    boot.kernel.sysctl."vm.panic_on_oom" = 0;
  };

  testScript = ''
    ${h.fixtureHelpers}
    unit = "${unit}"

    node1.start()
    node1.wait_for_unit("multi-user.target")
    node1.wait_for_unit("briard-test-fixture-install.service")
    node1.succeed("briard-test-storage --seed")
    node1.succeed("systemctl start briard-chain.target")
    node1.wait_until_succeeds("curl -fsS http://192.168.1.100/healthz", timeout=120)
    install_fixture(node1)
    node1.wait_until_succeeds("curl -fsS http://192.168.1.100:8080/healthz", timeout=120)

    # 1. The generated unit carries the limits: quadlet passed the [Service] lines through.
    mem = node1.succeed(f"systemctl show -p MemoryMax --value {unit}").strip()
    swap = node1.succeed(f"systemctl show -p MemorySwapMax --value {unit}").strip()
    assert mem == str(64 << 20), f"{unit} MemoryMax={mem}, want 64 MB (twice the declared peak of 32)"
    assert swap == str(16 << 20), f"{unit} MemorySwapMax={swap}, want 16 MB (what the app typically holds)"
    cg = node1.succeed(f"systemctl show -p ControlGroup --value {unit}").strip()
    main_pid = node1.succeed(f"systemctl show -p MainPID --value {unit}").strip()
    print(f"{unit}: MemoryMax={mem} MemorySwapMax={swap} cgroup={cg} main={main_pid}")

    # 2. The leak, inside the unit's cgroup: a shell moves itself into a child of it, then becomes
    # the leak. Nothing below waits on it except its own death.
    pom = node1.succeed("sysctl -n vm.panic_on_oom").strip()
    assert pom == "0", f"vm.panic_on_oom={pom}: the rig is not the product's, and a cgroup OOM would panic the guest"
    node1.succeed(f"mkdir -p /sys/fs/cgroup{cg}/leak")
    node1.succeed(
        f"setsid sh -c 'echo $$ > /sys/fs/cgroup{cg}/leak/cgroup.procs && echo $$ > /tmp/leak.pid && exec tail /dev/zero' "
        "</dev/null >/dev/null 2>&1 &"
    )
    node1.wait_until_succeeds("test -s /tmp/leak.pid", timeout=10)
    leak = node1.succeed("cat /tmp/leak.pid").strip()
    node1.wait_until_fails(f"kill -0 {leak}", timeout=60)

    # 3. It was the app's limit that stopped it, not the guest running out: a cgroup OOM, and
    # the unit's own counter says so (memory.events counts its whole subtree).
    node1.succeed("journalctl -k --no-pager | grep -q 'Memory cgroup out of memory'")
    node1.fail("journalctl -k --no-pager | grep -v 'Memory cgroup' | grep -q 'Out of memory:'")
    ooms = int(node1.succeed(f"awk '/^oom_kill /{{print $2}}' /sys/fs/cgroup{cg}/memory.events").strip())
    assert ooms >= 1, f"{unit} records no OOM kill, yet the leak died"
    print(node1.succeed("journalctl -k --no-pager | grep -A1 'Memory cgroup out of memory' | tail -2"))

    # 3b. ...and it is on record for the unit: systemd writes one journal entry for a unit each
    # time the killer takes one of its processes, which is what the guest agent reads to tell the
    # household (lastOOMKill; the same match, so a field systemd names otherwise fails here).
    before = int(node1.succeed("date +%s").strip())
    node1.wait_until_succeeds(
        f"journalctl -q --no-pager -n 1 -o short-unix MESSAGE_ID=fe6faa94e7774663a0da52717891d8ef UNIT={unit} | grep -q .",
        timeout=30,
    )
    rec = node1.succeed(
        f"journalctl -q --no-pager -n 1 -o short-unix MESSAGE_ID=fe6faa94e7774663a0da52717891d8ef UNIT={unit}"
    ).strip()
    when = int(rec.split()[0].split(".")[0])
    assert before - 300 < when <= before + 30, f"the record's time {when} is not the kill's (now {before}): {rec}"
    # A unit nothing was killed in has none: the match is per unit, not "any kill in the guest".
    other = node1.succeed(
        "journalctl -q --no-pager -n 1 -o short-unix MESSAGE_ID=fe6faa94e7774663a0da52717891d8ef UNIT=briard-reverse-proxy.service"
    ).strip()
    assert other == "", f"a unit nothing was killed in has a record: {other}"
    print(f"systemd's record of the kill: {rec}")

    # 4. ...and only the leak paid: the app is up on the same main process and still serves,
    # and the guest beside it never noticed.
    node1.succeed(f"systemctl is-active {unit}")
    assert node1.succeed(f"systemctl show -p MainPID --value {unit}").strip() == main_pid, "the app's own process was killed"
    node1.succeed("curl -fsS http://192.168.1.100:8080/healthz")
    node1.succeed("curl -fsS http://192.168.1.100/healthz")
    print(f"the leak hit {unit}'s limit and was killed there ({ooms} OOM kill); the app and the guest carried on")
  '';
}
