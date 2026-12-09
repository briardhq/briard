# One start member per app: of two containers that mount an app's data, the first takes the
# app's member at its start and leaves the stop marker, and the other starts after it.
#
#   1 the app's start takes one member, in the first container's start, before the second runs:
#     the second writes the time it started into the data, and the member has the time of the
#     start before it, or none
#   2 a clean stop of the whole app makes the next start's member quiesced: the control for 3
#   3 the first container restarted alone, the same clean stop with the second still writing,
#     makes a crash-consistent member
#   4 the second container restarted alone takes no member
#
# Failable both ways: a take is counted in each unit's own journal, where the start hook writes
# it, so a member taken by the second container shows there even when the ring has replaced it;
# and 3 fails as quiesced unless the start sees the second container running, which 2 shows it
# would otherwise be.
{ pkgs, guestModule }:

let
  h = import ./lib.nix { inherit pkgs guestModule; };
  app = "twin";
  # The two containers on the data: each writes the time it starts into its own area of it, and
  # exits 0 when stopped, which is a clean stop. The dummy cannot be one: it ends a stop with
  # status 2, so its stop is never clean and 2 could not be quiesced. It stays the app's primary,
  # on no data, for the health the start's evaluation reads.
  waiter =
    dir:
    pkgs.dockerTools.buildImage {
      name = "briard-${app}-${dir}";
      tag = "v0";
      config.Cmd = [
        "${pkgs.bash}/bin/bash"
        "-c"
        "trap 'exit 0' TERM; ${pkgs.coreutils}/bin/date +%s%N > /${dir}/started; while :; do ${pkgs.coreutils}/bin/sleep 1 & wait $!; done"
      ];
    };
  onData = dir: {
    name = dir;
    imageFile = waiter dir;
    imageName = "localhost/briard-${app}-${dir}";
    mounts = [ { tier = "data"; inherit dir; path = "/${dir}"; } ];
  };
  fixture = import ./fixture-app.nix {
    inherit pkgs;
    name = app;
    mounts = [ ];
    extraContainers = [
      (onData "first")
      (onData "side")
    ];
  };
  node = h.mkNode {
    inherit fixture;
    resource = h.mkResource [ { name = "node1"; id = 0; } ];
  };
in
pkgs.testers.runNixOSTest {
  name = "app-start-member";
  skipTypeCheck = true;
  nodes.node1 = node;

  testScript = ''
    import json
    ${h.fixtureHelpers}
    holder = "briard-${app}-first.service"
    primary = "briard-${app}-${fixture.container}.service"
    second = "briard-${app}-side.service"
    snaps = "/var/lib/briard/data/.snapshots"

    node1.start()
    node1.wait_for_unit("multi-user.target")
    node1.wait_for_unit("briard-test-fixture-install.service", timeout=600)
    node1.succeed("modprobe drbd")
    node1.succeed("briard-test-storage --seed")
    node1.succeed("systemctl start drbd-reactor.service")
    node1.wait_until_succeeds("drbdadm role r0 | grep -q Primary", timeout=60)
    node1.wait_until_succeeds("systemctl is-active briard-primary-storage.service", timeout=120)

    def takes(unit):
        """The members this unit's start hook took, from the unit's own journal."""
        return int(node1.succeed(f"journalctl -q -u {unit} --no-pager | grep -c 'app-starting ${app}: took ' || true").strip())

    def newest():
        return node1.succeed(f"ls -1 {snaps} | grep '^${app}-start-' | grep -v '[.]json$' | tail -n1").strip()

    def settled(member):
        """Waits for the member's boot verdict, so the next start does not replace it (a start
        still pending is replaced by the next, and lends it its weaker consistency)."""
        node1.wait_until_succeeds(
            f"grep -q '\"health\":\"healthy\"' {snaps}/{member}.json && ! grep -q '\"pending\":true' {snaps}/{member}.json",
            timeout=120,
        )
        return json.loads(node1.succeed(f"cat {snaps}/{member}.json"))["consistency"]

    def running():
        for u in [holder, second, primary]:
            node1.wait_until_succeeds(f"systemctl is-active {u}", timeout=120)
        node1.wait_until_succeeds("curl -fsS http://127.0.0.1:${toString fixture.port}${fixture.healthPath}", timeout=120)

    def started_at(unit):
        return node1.succeed(f"systemctl show -p ActiveEnterTimestampMonotonic --value {unit}").strip()

    # === 1 One member, before the second runs ===========================================
    install_fixture(node1)
    running()
    assert (takes(holder), takes(second)) == (1, 0), f"takes at the install: {takes(holder)}, {takes(second)}"
    first = newest()
    node1.fail(f"test -e {snaps}/{first}/side/started")
    node1.succeed("test -s /var/lib/briard/data/${app}/side/started")
    settled(first)
    print(f"### 1 {first}, taken by the first container before the second wrote")

    # === 2 A clean stop of the app: quiesced ============================================
    # As converge stops an app: containers last to first, then the pod; the pod's start brings
    # its containers, in the order the units give them.
    before = node1.succeed("cat /var/lib/briard/data/${app}/side/started").strip()
    for u in [second, holder, primary, "briard-${app}-pod.service"]:
        node1.succeed(f"systemctl stop {u}")
    node1.succeed("systemctl start briard-${app}-pod.service")
    running()
    assert (takes(holder), takes(second)) == (2, 0), f"takes at the restart: {takes(holder)}, {takes(second)}"
    m = newest()
    assert m != first, f"no new member at the app's start: {m}"
    held = node1.succeed(f"cat {snaps}/{m}/side/started").strip()
    now = node1.succeed("cat /var/lib/briard/data/${app}/side/started").strip()
    assert held == before and now != before, f"the member holds {held}, the run before wrote {before}, this one {now}"
    assert settled(m) == "quiesced", f"a clean stop of the app gave a {settled(m)} member"
    print(f"### 2 {m}, quiesced, before the second wrote")

    # === 3 The first restarted alone: crash =============================================
    since = started_at(second)
    node1.succeed(f"systemctl restart {holder}")
    running()
    assert started_at(second) == since, "the second container restarted with the first"
    assert takes(holder) == 3, f"takes at the first's restart: {takes(holder)}"
    m3 = newest()
    assert m3 != m, f"no new member at the first's restart: {m3}"
    assert settled(m3) == "crash", f"the first restarted beside a running second gave a {settled(m3)} member"
    print(f"### 3 {m3}, crash-consistent, the second running beside it")

    # === 4 The second restarted alone: nothing ==========================================
    since = started_at(holder)
    node1.succeed(f"systemctl restart {second}")
    node1.wait_until_succeeds(f"systemctl is-active {second}", timeout=60)
    assert started_at(holder) == since, "the first container restarted with the second"
    assert (takes(holder), takes(second)) == (3, 0), f"takes at the second's restart: {takes(holder)}, {takes(second)}"
    assert newest() == m3, f"a member at the second's restart: {newest()}"
    print("### 4 the second restarted alone, and no member")
  '';
}
