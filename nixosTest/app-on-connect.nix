# A container started on connect: the second container of an app, installed with it and not
# running, started by the first connection to its port, which it answers.
#
#   1 converge starts the app and not the second container: the node holds its port, nothing
#     runs in its unit, and nothing reads as down, the app's health being its primary's
#   2 the first connection starts it and is answered, by the image's own user, through the
#     directory the node made for its socket
#   3 the app's stop stops it, cleanly, with its socket and its proxy, and the port is free
#   4 the next converge holds the port again and starts nothing behind it
#   5 the machine shuts down promptly, the app stopped by its chain, a client still connecting
#
# Failable both ways: 1 fails if the pod's start brings the container (StartWithPod), 2 if the
# socket's directory is not the image user's (`:U`) or the proxy connects before the socket is
# there, 3 if a stop of the socket leaves the container running, 5 if the socket is ordered before
# the unit that stops it (its default ordering).
{ pkgs, guestModule }:

let
  h = import ./lib.nix { inherit pkgs guestModule; };
  app = "door";
  port = 5599;
  # Answers each connection with who it runs as, on the socket the entry names, as a user of the
  # image's own; a stop is a clean exit.
  door = pkgs.dockerTools.buildImage {
    name = "briard-${app}-door";
    tag = "v0";
    config = {
      User = "1000:1000";
      Entrypoint = [
        "${pkgs.bash}/bin/bash"
        "-c"
        "trap 'exit 0' TERM; ${pkgs.socat}/bin/socat UNIX-LISTEN:$1,fork EXEC:${pkgs.coreutils}/bin/id & wait"
        "door"
      ];
    };
  };
  fixture = import ./fixture-app.nix {
    inherit pkgs;
    name = app;
    extraContainers = [
      {
        name = "door";
        imageFile = door;
        imageName = "localhost/briard-${app}-door";
        start = "on-connect";
        inherit port;
        command = [ "/run/briard-socket/socket" ];
      }
    ];
  };
  node = h.mkNode {
    inherit fixture;
    replicated = false;
    resource = h.mkResource [ { name = "node1"; id = 0; } ];
  };
in
pkgs.testers.runNixOSTest {
  name = "app-on-connect";
  skipTypeCheck = true;
  nodes.node1 =
    { ... }:
    {
      imports = [ node ];
      environment.systemPackages = [ pkgs.socat ];
    };

  testScript = ''
    import json
    import time
    ${h.fixtureHelpers}
    unit = "briard-${app}-door"
    VIP = "192.168.1.100"

    node1.start()
    node1.wait_for_unit("multi-user.target")
    node1.wait_for_unit("briard-test-fixture-install.service", timeout=600)
    node1.succeed("briard-test-storage --seed")
    node1.succeed("systemctl start briard-chain.target")
    node1.wait_until_succeeds(f"curl -fsS http://{VIP}/healthz", timeout=180)

    def state(u):
        return node1.execute(f"systemctl is-active {u}")[1].strip()

    def holder():
        return node1.succeed("ss -Hltnp 'sport = :${toString port}'").strip()

    # === 1 Installed, and not running ====================================================
    install_fixture(node1)
    node1.wait_until_succeeds("curl -fsS http://127.0.0.1:${toString fixture.port}${fixture.healthPath}", timeout=120)
    assert state(f"{unit}.proxy.socket") == "active", f"the socket is {state(f'{unit}.proxy.socket')}"
    assert state(f"{unit}.service") == "inactive", f"converge started the container: {state(f'{unit}.service')}"
    assert "systemd" in holder(), f"the port is not systemd's: {holder()}"
    node1.fail(f"podman container exists {unit}")
    health = [s for s in json.loads(node1.succeed("cat /run/briard/routes.json"))["apps"] if s["name"] == "${app}"][0]
    assert ":${toString fixture.port}${fixture.healthPath}" in health.get("health", ""), f"the app's health is not its primary's: {health}"
    assert node1.succeed("systemctl is-system-running || true").strip() == "running", \
        node1.succeed("systemctl list-units --failed --no-legend || true")
    print("### 1 installed: the port held, the container not running, the app healthy")

    # === 2 The first connection starts it and is answered =================================
    answer = node1.succeed("timeout 120 socat -u TCP:127.0.0.1:${toString port} STDOUT").strip()
    assert answer.startswith("uid=1000"), f"the first connection was answered {answer!r}"
    assert state(f"{unit}.service") == "active", f"the container is {state(f'{unit}.service')}"
    print(f"### 2 the first connection started it and was answered: {answer}")

    # === 3 It stops with the app ==========================================================
    node1.succeed("briard-guest-agent --converge-stop")
    for u in [f"{unit}.proxy.socket", f"{unit}.proxy.service", f"{unit}.service"]:
        assert state(u) == "inactive", f"{u} is {state(u)} after the app's stop"
    result = node1.succeed(f"systemctl show -p Result --value {unit}.service").strip()
    assert result == "success", f"the container stopped with result {result}"
    assert holder() == "", f"the port is still held: {holder()}"
    node1.fail(f"test -e /run/{unit}")
    print("### 3 the app's stop stopped it, cleanly, and freed the port")

    # === 4 The next converge holds the port again =========================================
    node1.succeed("briard-guest-agent --converge")
    node1.wait_until_succeeds(f"systemctl is-active {unit}.proxy.socket", timeout=60)
    assert state(f"{unit}.service") == "inactive", f"converge started the container: {state(f'{unit}.service')}"
    print("### 4 converged again: the port held, the container not running")

    # === 5 The machine's shutdown does not wait on the socket ==============================
    # Every unit has a stop queued then, and `briard-apps` stops the app from its own ExecStop:
    # a socket ordered before it would wait for it while it waits for the socket, until its 90 s
    # stop timeout. A client is connected throughout, as Home Assistant is to its Matter Server.
    node1.succeed("timeout 120 socat -u TCP:127.0.0.1:${toString port} STDOUT")
    node1.succeed("systemd-run -p DefaultDependencies=no -- bash -c 'while :; do socat -u TCP:127.0.0.1:${toString port} STDOUT; sleep 0.2; done'")
    began = time.monotonic()
    node1.shutdown()
    took = time.monotonic() - began
    assert took < 45, f"the shutdown took {took:.0f} s"
    node1.start()
    node1.wait_for_unit("multi-user.target")
    late = node1.succeed("journalctl -b -1 --no-pager | grep -E 'Stopping timed out|proxy.socket: Failed' || true").strip()
    assert late == "", f"the shutdown left: {late}"
    print(f"### 5 the machine shut down in {took:.0f} s with a client connecting")
  '';
}
