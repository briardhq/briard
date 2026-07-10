# M0.2b — partition the minority → self-fence (3-node majority).
#
# From a healthy 3-node cluster, isolate the elected primary (block its network).
# It becomes a minority of 1, loses DRBD quorum, and must self-fence: with
# on-no-quorum=io-error its writes fail fast (no uninterruptible-I/O wedge), so
# drbd-reactor stops the ordered unit — VIP first (ip addr del is instant and
# doesn't wait on the payload), then payload, then mount — and demotes. The
# majority (2 of 3) keeps quorum, promotes a survivor, and serves the VIP intact.
#
# The on-no-quorum decision (DESIGN §2/§13) is io-error, not suspend-io: the
# self-fence is drbd-reactor *stopping* the unit and suspend-io would wedge that
# stop in D-state. Both bar minority writes, so safety (Principle 3) holds.
{ pkgs, guestModule }:

let
  h = import ./lib.nix { inherit pkgs guestModule; };
  node = h.mkNode {
    resource = h.mkResource [
      { name = "node1"; id = 0; }
      { name = "node2"; id = 1; }
      { name = "node3"; id = 2; }
    ];
  };
in
pkgs.testers.runNixOSTest {
  name = "drbd-fence";

  # block() is QemuMachine-only + dynamic primary selection — see drbd-failover.
  skipTypeCheck = true;

  nodes = {
    node1 = node;
    node2 = node;
    node3 = node;
  };

  testScript = ''
    import json

    machines = [node1, node2, node3]
    start_all()
    for m in machines:
        m.wait_for_unit("multi-user.target")
        m.succeed("modprobe drbd")
        m.succeed("drbdadm create-md --force r0")
        m.succeed("systemctl start drbd@r0.target")

    # Offline failover (§2): sever any default route and assert it's gone, so the
    # self-fence + survivor takeover are proven to need zero internet — a local
    # routing fact, not a curl to a public IP (vacuous in the WAN-less test sandbox).
    # DRBD + VIP are directly-connected (LAN), so isolation/promotion are unaffected.
    for m in machines:
        m.succeed("ip route del default 2>/dev/null || true")
        m.fail("ip route show default | grep -q .")

    node1.wait_until_succeeds("test $(drbdadm cstate r0 | grep -c Connected) -ge 2")
    node1.succeed("drbdadm new-current-uuid --clear-bitmap r0/0")

    for m in machines:
        m.succeed("systemctl start drbd-reactor.service")

    node1.wait_until_succeeds("curl -fsS http://192.168.1.100:8080/healthz")

    def role(m):
        return m.execute("drbdadm role r0")[1].strip()

    primary = next(m for m in machines if role(m) == "Primary")
    primary.wait_until_succeeds("[ $(grep -oE '[0-9]+' /var/lib/briard/dummy/state.json) -ge 3 ]")
    t1 = int(json.loads(primary.succeed("curl -fsS http://192.168.1.100:8080/state"))["ticks"])
    print(f"primary={primary.name} tick={t1}")

    # Isolate the primary: it drops to a minority of 1 and must self-fence.
    primary.block()
    survivors = [m for m in machines if m != primary]

    # Self-fence on the isolated node: drbd-reactor stops the ordered unit (VIP
    # first) and demotes. VIP gone, payload stopped, DRBD no longer Primary.
    primary.wait_until_fails("ip -4 addr show dev eth1 | grep -q 192.168.1.100")
    primary.wait_until_fails("systemctl is-active podman-briard-payload.service")
    primary.wait_until_succeeds("drbdadm role r0 | grep -q Secondary")

    # The majority keeps quorum, promotes a survivor, and serves the VIP intact.
    surv = survivors[0]
    surv.wait_until_succeeds("curl -fsS http://192.168.1.100:8080/healthz")
    t2 = int(json.loads(surv.succeed("curl -fsS http://192.168.1.100:8080/state"))["ticks"])
    assert t2 >= t1 - 2, f"data lost across self-fence failover: t1={t1} t2={t2}"

    primaries = [m.name for m in survivors if role(m) == "Primary"]
    assert len(primaries) == 1, f"expected one primary among survivors, got {primaries}"
  '';
}
