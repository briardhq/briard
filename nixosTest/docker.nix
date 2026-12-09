# Docker: the engine nested in a podman container, with Arcane beside it, on a lone node, with a
# plain machine on the household's LAN beside it.
#
# What this catches, none of which a unit test can see, each being a property of the real
# engine, the real Arcane or the guest:
#
#   1. Arcane answers on the guest's loopback, where the reverse proxy is told it is, and
#      nothing of the engine's or Arcane's listens on any other address, by TCP or UDP, at the
#      start or once projects have run: the pod shares the node's address, and the image's own
#      entrypoint would put the Docker API on the LAN;
#   2. the engine runs as the product starts it: the overlay2 store under the unversioned tier,
#      the volumes in the data tier, its networks carved from the range the node leaves it;
#   3. a container's published port is reached from a machine on the household's LAN at the
#      node's address;
#   4. the binds Compose files commonly ask for succeed (the time zone files, the Docker socket)
#      and a bind of any other path fails at once rather than landing in the engine's root;
#   5. a project's relative bind lands beside its Compose file, in the data tier, and its named
#      volume in the data tier too;
#   6. a stop of the app is clean: the engine and Arcane both end with success, so the start
#      member that follows says quiesced.
{ pkgs, guestModule, dockerFixture }:

let
  h = import ./lib.nix { inherit pkgs guestModule; };
  node = h.mkNode {
    fixtures = [ dockerFixture ];
    replicated = false;
    resource = h.mkResource [ { name = "node1"; id = 0; } ];
  };
  # An image to run in the engine, which has no registry to pull from here: busybox's httpd
  # serving one page, loaded into the engine from the app's files area.
  web = pkgs.dockerTools.buildImage {
    name = "briard-test-web";
    tag = "1";
    copyToRoot = pkgs.buildEnv { name = "web-root"; paths = [ pkgs.busybox ]; };
    extraCommands = "mkdir -p www && echo from-docker > www/index.html";
    config.Cmd = [ "httpd" "-f" "-p" "80" "-h" "/www" ];
  };
in
pkgs.testers.runNixOSTest {
  name = "docker";

  nodes.node1 =
    { ... }:
    {
      imports = [ node ];
      virtualisation.memorySize = 2048;
      environment.etc."briard-test/web.tar".source = web;
    };
  # A household machine on the LAN, with nothing of briard's. Named to sort after node1, whose
  # node number lib.nix ties to its address.
  nodes.pc =
    { ... }:
    {
      environment.systemPackages = [ pkgs.curl ];
    };

  testScript = ''
    ${h.fixtureHelpers}
    import json, shlex
    VIP = "192.168.1.100"
    DATA = "/var/lib/briard/data/docker"
    STORE = "/var/lib/briard/unversioned/docker/store"
    FILES = "/var/lib/briard/files/docker/files"

    def docker(cmd):
        return node1.succeed("podman exec briard-docker-engine docker " + cmd)

    def only_on_the_loopback():
        """Every socket, TCP and UDP, that Arcane, the engine or its containerd listens on is on the
        guest's loopback; a published port is docker-proxy's, which is meant to be reached."""
        listening = node1.succeed("ss -Hltunp")
        print(listening)
        for line in listening.splitlines():
            local = line.split()[4]
            if any(f'"{p}"' in line for p in ("arcane", "dockerd", "containerd")):
                assert local.startswith("127.0.0.1:") or local.startswith("[::1]:"), f"Docker's app listens beyond the loopback: {line}"
        assert not any(p in listening for p in (":2375 ", ":2376 ")), f"the Docker API is on a port:\n{listening}"

    start_all()
    node1.wait_for_unit("multi-user.target")
    node1.wait_for_unit("briard-test-fixture-install.service", timeout=600)
    name_the_flock(node1)
    node1.succeed("briard-test-storage --seed")
    node1.succeed("systemctl start briard-chain.target")
    node1.wait_until_succeeds(f"curl -fsS http://{VIP}/healthz", timeout=180)

    install_fixture(node1, app="docker")
    units = fixture_units(node1, app="docker")
    for unit in units:
        node1.wait_for_unit(unit, timeout=300)

    with subtest("1. Arcane on the guest's loopback, and nothing beyond it"):
        table = json.loads(node1.succeed("cat /run/briard/routes.json"))
        route = next(a for a in table["apps"] if a["name"] == "docker")
        assert route["address"] == "127.0.0.1" and route["routes"][0]["to"].endswith(":3552"), f"Arcane is not routed on the loopback: {route}"
        node1.wait_until_succeeds("curl -fsS http://127.0.0.1:3552/api/health", timeout=300)
        node1.wait_until_succeeds("test -S /run/briard/docker/docker.sock", timeout=120)
        only_on_the_loopback()
        node1.fail(f"curl -fsS --max-time 5 http://{VIP}:3552/api/health")

    with subtest("2. The engine as the product starts it"):
        info = json.loads(docker("info --format '{{json .}}'"))
        assert info["Driver"] == "overlay2", f"the store is {info['Driver']}"
        assert info["DockerRootDir"] == "/var/lib/docker", info["DockerRootDir"]
        node1.succeed(f"test -d {STORE}/overlay2")
        node1.succeed(f"test -f {DATA}/volumes/metadata.db")
        # The key Arcane's database is encrypted with, beside it, root's alone.
        assert node1.succeed(f"stat -c %a {DATA}/arcane/.encryption-key").strip() == "600"

    with subtest("3. A published port, from the household's LAN"):
        node1.succeed(f"cp /etc/briard-test/web.tar {FILES}/web.tar")
        docker("load -i /files/web.tar")
        docker("run -d --name web -p 18080:80 briard-test-web:1")
        subnet = docker("network inspect bridge --format '{{(index .IPAM.Config 0).Subnet}}'").strip()
        assert subnet.startswith("172.") and subnet.endswith("/24"), f"the engine's bridge is on {subnet}"
        pc.wait_until_succeeds(f"curl -fsS http://{VIP}:18080/ | grep -qx from-docker", timeout=60)

    with subtest("4. The common binds succeed, any other path fails"):
        docker("run --rm -v /etc/localtime:/etc/localtime:ro -v /etc/timezone:/etc/timezone:ro briard-test-web:1 cat /etc/timezone")
        docker("run --rm -v /var/run/docker.sock:/var/run/docker.sock briard-test-web:1 test -S /var/run/docker.sock")
        out = node1.fail("podman exec briard-docker-engine docker run --rm -v /opt/appdata/x:/x briard-test-web:1 true 2>&1")
        assert "read-only file system" in out, out

    with subtest("5. A project's relative bind and its volume, in the data tier"):
        compose = "services:\n  app:\n    image: briard-test-web:1\n    volumes:\n      - ./config:/config\n      - kept:/kept\n    command: sh -c 'echo here > /config/x && echo there > /kept/y && sleep 3600'\nvolumes:\n  kept: {}\n"
        node1.succeed(f"mkdir -p {DATA}/projects/demo && printf %s {shlex.quote(compose)} > {DATA}/projects/demo/compose.yaml")
        docker("compose --project-directory /app/data/projects/demo up -d")
        node1.wait_until_succeeds(f"grep -qx here {DATA}/projects/demo/config/x", timeout=60)
        node1.wait_until_succeeds(f"grep -qx there {DATA}/volumes/demo_kept/_data/y", timeout=60)

    with subtest("1, again: nothing beyond the loopback once projects have run"):
        only_on_the_loopback()

    with subtest("6. A clean stop"):
        node1.succeed("systemctl stop briard-docker-pod.service")
        for u in units:
            if u.endswith("-pod.service"):
                continue
            result = node1.succeed(f"systemctl show -p Result --value {u}").strip()
            assert result == "success", f"{u} stopped with {result}"
  '';
}
