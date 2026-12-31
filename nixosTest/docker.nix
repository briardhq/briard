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
#      the volumes in the data tier, its networks carved from the range the node leaves it, and
#      with no memory limit, the entry declaring no ceiling (its swap capped all the same);
#   3. a container's published port is reached from a machine on the household's LAN at the
#      node's address;
#   4. the binds Compose files commonly ask for succeed (the time zone files, the Docker socket)
#      and a bind of any other path fails at once rather than landing in the engine's root;
#   5. a project's relative bind lands beside its Compose file, in the data tier, and its named
#      volume in the data tier too;
#   6. a stop of the app is clean: the engine and Arcane both end with success, so the start
#      member that follows says quiesced;
#   7. the dashboard is Arcane's provider: the open writes the provider into Arcane's settings
#      with the admin's key, restarting nothing; the admin Arcane made at its start under the
#      user's username is given four words and the address the provider gives the user, and the
#      browser's sign-in, its code traded from the guest's network, lands on that admin and no
#      second account; the settings the entry sets are refused to the household, the merging it
#      may change the next open puts back, and the provider outlives Arcane's restart; "On your
#      phone" shows the admin and the words;
#   8. after an undo the engine is made to match what it ran at the sample: its own start of its
#      containers is held, the tag a project names is put back on the sample's image (fetched
#      again by digest from a registry, the store having lost it), the containers made since are
#      removed, the projects that were up come up on the files put back with Arcane's global
#      variables, the other containers that ran start, and a project that cannot come back is
#      raised to the household, in the guest's outbox for the host to deliver; the record
#      follows what the engine runs up to its stop, and the start after the reconcile is
#      Docker's own;
#   9. an uninstall of the stopped app keeps the data area with the projects and the record a
#      reinstall reconciles to, deletes the image store with the rest, and leaves no process,
#      no container, no published port answering and no container's name;
#  10. a night of the backup, put back on an engine whose store is empty as a new machine's is,
#      brings the projects back running on images fetched again by digest, a volume's files
#      with their owners and modes, and names to the household what could not come back;
#  11. a container labelled with a name answers at it through the reverse proxy, at the names
#      an app gets, and the household's machine resolves the `.local` one over mDNS; an app's
#      name stays the app's; the record has the container seconds after it starts; the name
#      goes when the container stops; and the engine's follower, killed, comes back.
{ pkgs, guestModule, dockerFixture }:

let
  h = import ./lib.nix { inherit pkgs guestModule; };
  # The backup's store, as backup.nix serves it, for the night 10 restores.
  store = pkgs.callPackage ./backup-store-pkg.nix { };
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
  # The same server under other names and pages, for the undo (8): two builds of one site, pushed
  # in turn under one tag, and an image with no registry behind it.
  page = name: tag: text: pkgs.dockerTools.buildImage {
    inherit name tag;
    fromImage = web; # its layer shared, so the engine stores busybox once
    extraCommands = "mkdir -p www && echo ${text} > www/index.html";
    config.Cmd = [ "httpd" "-f" "-p" "80" "-h" "/www" ];
  };
  # A project that serves the site and says the greeting Arcane's global variables give it, and
  # pulls its tag at every deploy, as many Compose files ask.
  siteCompose = pkgs.writeText "site.yaml" ''
    services:
      site:
        image: 127.0.0.1:5000/site:live
        pull_policy: always
        ports: ["18081:80"]
        environment:
          GREETING: ''${GREETING}
        command: sh -c 'echo $$GREETING > /www/greeting && exec httpd -f -p 80 -h /www'
  '';
  lostCompose = pkgs.writeText "lost.yaml" ''
    services:
      lost:
        image: briard-test-lost:1
  '';
in
pkgs.testers.runNixOSTest {
  name = "docker";

  nodes.node1 =
    { ... }:
    {
      imports = [ node ];
      virtualisation.memorySize = 2048;
      environment.systemPackages = [ store pkgs.restic ];
      users.users.ana.isNormalUser = true; # whose folder the backup goes to
      environment.etc."briard-test/web.tar".source = web;
      environment.etc."briard-test/site-one.tar".source = page "briard-test-site" "one" "one";
      environment.etc."briard-test/site-two.tar".source = page "briard-test-site" "two" "two";
      environment.etc."briard-test/lost.tar".source = page "briard-test-lost" "1" "lost";
      environment.etc."briard-test/site.yaml".source = siteCompose;
      environment.etc."briard-test/lost.yaml".source = lostCompose;
      # A registry the engine reaches on the loopback, which Docker takes without TLS.
      services.dockerRegistry = {
        enable = true;
        listenAddress = "127.0.0.1";
        port = 5000;
      };
    };
  # A household machine on the LAN, with nothing of briard's. Named to sort after node1, whose
  # node number lib.nix ties to its address.
  nodes.pc =
    { ... }:
    {
      environment.systemPackages = [ pkgs.curl pkgs.avahi ];
      # A machine that speaks mDNS, for the containers' `.local` names (11): avahi-resolve is a
      # client of this daemon, and nssmdns4 is how curl resolves one.
      services.avahi = { enable = true; nssmdns4 = true; };
      # openresolv sends this daemon a HUP as soon as its pid file exists; one that lands before its
      # handler does ends it, which systemd counts as a clean exit and leaves. Killed so, it leaves the
      # file too, which its next start may not remove and will not start over.
      systemd.services.avahi-daemon.serviceConfig.Restart = "always";
      systemd.services.avahi-daemon.serviceConfig.ExecStartPre = "+${pkgs.coreutils}/bin/rm -f /run/avahi-daemon/pid";
    };

  testScript = ''
    ${h.fixtureHelpers}
    import json, re, shlex, urllib.parse
    VIP = "192.168.1.100"
    APP = "briard-docker.local"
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

    def through_proxy(path, cookie="", extra="", host=APP):
        """One request through the reverse proxy, following nothing: (status, headers, body)."""
        c = f"-H 'Cookie: {cookie}'" if cookie else ""
        out = node1.succeed(f"curl -sS -D /tmp/h -o /tmp/b -H 'Host: {host}' {c} {extra} {shlex.quote('http://' + VIP + path)}; cat /tmp/h; echo ===; cat /tmp/b")
        headers, _, body = out.partition("===\n")
        return int(headers.splitlines()[0].split()[1]), headers, body

    def header(headers, name):
        return next(l.split(":", 1)[1].strip() for l in headers.splitlines() if l.lower().startswith(name.lower() + ":"))

    def cookies(headers):
        """Every cookie a response set, as the browser would send them back."""
        return "; ".join(l.split(":", 1)[1].strip().split(";")[0] for l in headers.splitlines() if l.lower().startswith("set-cookie:"))

    # The dashboard's session, as `briard open` leaves one, before the install: the open writes
    # the user's record, and Arcane's first admin takes its name from it.
    node1.wait_until_succeeds(f"test $(curl -s -o /dev/null -w '%{{http_code}}' -H 'Host: briard.local' http://{VIP}/) = 401", timeout=120)
    issued = node1.succeed("date -u +%Y-%m-%dT%H:%M:%SZ").strip()
    hand = json.dumps({"code": "c0ffee" * 10 + "0123", "name": "Kostas", "username": "kostas", "language": "en", "issued": issued})
    node1.succeed("mkdir -p -m 0700 /run/briard/dashboard")
    node1.succeed(f"printf %s {shlex.quote(hand)} > /run/briard/dashboard/handoff.json && chmod 0600 /run/briard/dashboard/handoff.json")
    code, hd, _ = through_proxy("/?code=" + "c0ffee" * 10 + "0123", host="briard.local")
    session = header(hd, "Set-Cookie").split(";")[0]
    assert code == 303 and session.startswith("briard_session="), hd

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
        # No ceiling: the household's containers are the engine's, so no limit; its swap capped.
        for u in ("briard-docker-engine.service", "briard-docker-arcane.service"):
            mem = node1.succeed(f"systemctl show -p MemoryMax -p MemorySwapMax {u}")
            assert "MemoryMax=infinity" in mem and f"MemorySwapMax={256 << 20}" in mem, f"{u}: {mem}"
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

    with subtest("7. Signed in by the dashboard, as the admin a phone signs in with"):
        admin_file = f"{DATA}/arcane/initial-admin-password"
        arcane_run = lambda: node1.succeed("systemctl show -p InvocationID --value briard-docker-arcane.service").strip()
        # Arcane made its first admin at its start, under the user's username, with a password it drew.
        node1.succeed(f"test -s {admin_file}")
        code, _, _ = through_proxy("/open/docker", host="briard.local")
        assert code == 401, f"a stranger's open answered {code}"
        node1.succeed(f"test -s {admin_file}")
        run = arcane_run()
        code, hd, body = through_proxy("/open/docker", session, host="briard.local")
        opened = urllib.parse.urlparse(header(hd, "Location"))
        assert code == 303 and (opened.scheme, opened.netloc, opened.path) == ("http", APP, "/oidc/login"), f"open = {code} {hd} {body}"
        # The open wrote the provider into Arcane's settings with the admin's key, restarting
        # nothing, and claimed its admin: four words kept beside its database, the drawn password
        # gone, the user's address at the provider.
        assert arcane_run() == run, "the open restarted Arcane"
        for f in ("oidc-secret", "api-key"):
            assert node1.succeed(f"stat -c %u:%a /run/briard/docker/{f}").strip() == "65532:400", f"{f} is not Arcane's alone"
        key = node1.succeed("cat /run/briard/docker/api-key").strip()
        assert key.startswith("arc_"), "the key is not in Arcane's form"
        with_key = f"-H 'X-Api-Key: {key}'"
        def settings():
            code, _, body = through_proxy("/api/settings/authentication", extra=with_key)
            assert code == 200, f"Arcane's sign-in settings: {code} {body}"
            return {s["key"]: s for s in json.loads(body)["settings"]}
        now = settings()
        assert now["oidcAuthorizationEndpoint"]["value"] == "http://briard.local/oidc/docker/authorize", now["oidcAuthorizationEndpoint"]
        assert now["oidcMergeAccounts"]["value"] == "true", "the merging is not on for the first sign-in"
        for k in ("oidcScopes", "authLocalEnabled", "oidcClientSecret"):
            assert now[k]["source"] == "env", f"{k} is not the entry's: {now[k]}"
        # A new project starts as ours, and the household can change what it starts as.
        def templates():
            code, _, body = through_proxy("/api/templates/default", extra=with_key)
            assert code == 200, f"Arcane's templates: {code} {body}"
            j = json.loads(body)
            return j.get("data", j)
        t = templates()
        assert "image: caddy:2-alpine" in t["composeTemplate"] and t["envTemplate"] == "", f"a new project is not ours: {t}"
        mine = {"composeContent": "services:\n  mine:\n    image: busybox\n", "envContent": "A=1\n"}
        code, _, body = through_proxy("/api/templates/default", extra=with_key + " -X POST -H 'Content-Type: application/json' --data " + shlex.quote(json.dumps(mine)))
        assert code == 200, f"Arcane could not keep the household's template: {code} {body}"
        t = templates()
        assert (t["composeTemplate"], t["envTemplate"]) == (mine["composeContent"], mine["envContent"]), f"the household's template: {t}"
        node1.succeed(f"test ! -e {admin_file}")
        words = node1.succeed(f"cat {DATA}/arcane/briard-phone")
        assert re.fullmatch(r"[a-z-]+( [a-z-]+){3}", words), f"the password is not four words: {words!r}"
        login = lambda pw: through_proxy("/api/auth/login", extra="-X POST -H 'Content-Type: application/json' --data " + shlex.quote(json.dumps({"username": "kostas", "password": pw})))
        code, _, body = login(words)
        assert code == 200, f"the kept words did not sign in: {code} {body}"
        admin = json.loads(body)["data"]["user"]
        assert admin["email"] == "kostas@briard.invalid" and not admin.get("requiresPasswordChange"), f"the admin after the open: {admin}"
        assert login("wrong words here too")[0] == 401

        # The browser's sign-in, as Arcane's page makes it: Arcane sends it to authorize on the
        # dashboard's name, the session gets a code, and Arcane trades it from the guest's network
        # and lands on its admin, found by the address and linked.
        json_post = lambda path, cookie, body: through_proxy(path, cookie, f"-X POST -H 'Origin: http://{APP}' -H 'Content-Type: application/json' --data " + shlex.quote(json.dumps(body)))
        code, hd, body = json_post("/api/oidc/url", "", {"redirectUri": ""})
        assert code == 200, f"Arcane's provider address: {code} {body}"
        at = urllib.parse.urlparse(json.loads(body)["authUrl"])
        assert (at.scheme, at.netloc, at.path) == ("http", "briard.local", "/oidc/docker/authorize"), f"sent to {at.geturl()}"
        state = cookies(hd)
        code, hd2, body = through_proxy(at.path + "?" + at.query, session, host="briard.local")
        assert code == 302, f"authorize answered {code}: {body}"
        back = urllib.parse.urlparse(header(hd2, "Location"))
        assert (back.netloc, back.path) == (APP, "/auth/oidc/callback"), f"the code was sent to {back.geturl()}"
        got = urllib.parse.parse_qs(back.query)
        code, _, body = json_post("/api/oidc/callback", state, {"code": got["code"][0], "state": got["state"][0]})
        assert code == 200, f"the callback answered {code}: {body}"
        signed = json.loads(body)
        assert signed["user"]["id"] == admin["id"], f"signed in as {signed['user']}, not the admin {admin}"
        users = json.loads(through_proxy("/api/users", extra=f"-H 'Authorization: Bearer {signed['token']}'")[2])["data"]
        assert [u["id"] for u in users] == [admin["id"]], f"a second account: {users}"

        # The household's settings page is open, beyond what the entry sets: what the product
        # relies on is refused, and so is a provider's address without the client's secret, which
        # only the product holds. The merging, which it can change, the next open puts back.
        bearer = f"-H 'Authorization: Bearer {signed['token']}'"
        patch = lambda body: through_proxy("/api/settings/authentication", extra=f"{bearer} -X PATCH -H 'Origin: http://{APP}' -H 'Content-Type: application/json' --data " + shlex.quote(json.dumps(body)))
        for body in ({"authLocalEnabled": "false"}, {"oidcAuthorizationEndpoint": "http://elsewhere/authorize"}):
            code, _, answer = patch(body)
            assert code == 400, f"the household's {body} answered {code}: {answer}"
        code, _, answer = patch({"oidcMergeAccounts": "false"})
        assert code == 200, f"the household's merging answered {code}: {answer}"
        assert through_proxy("/open/docker", session, host="briard.local")[0] == 303
        assert settings()["oidcMergeAccounts"]["value"] == "true", "the open did not put the merging back"

        # Arcane keeps the provider in its database: after its restart, as after a boot, a
        # browser that comes to it straight is sent to the provider, no open first.
        node1.succeed("systemctl restart briard-docker-arcane.service")
        node1.wait_until_succeeds("curl -fsS http://127.0.0.1:3552/api/health", timeout=120)
        code, _, body = json_post("/api/oidc/url", "", {"redirectUri": ""})
        assert code == 200 and urllib.parse.urlparse(json.loads(body)["authUrl"]).path == "/oidc/docker/authorize", f"after a restart: {code} {body}"

        # "On your phone" shows the admin and the words.
        code, _, body = through_proxy("/phone/docker", session, "-X POST -H 'HX-Request: true'", host="briard.local")
        shown = re.findall(r'<p class="key"[^>]*>([^<]*)</p>', body)
        assert code == 200 and shown == ["http://" + APP, "kostas", words], f"On your phone answered {code}: {shown} {body}"

    with subtest("11. A container answers at the name its label asks for"):
        NAMES = "/run/briard/routes.docker.json"
        RECORD = f"{DATA}/record.json"
        named = lambda: [a["name"] for a in json.loads(node1.succeed(f"cat {NAMES}"))["apps"]]
        # Ports: the image exposes none, so the label says which.
        docker("run -d --name named --label briard.name=named --label briard.port=80 briard-test-web:1")
        # And one asking for the app's own name, which stays the app's.
        docker("run -d --name thief --label briard.name=docker --label briard.port=80 briard-test-web:1")
        # Both: the follower writes once the engine's events settle, so two starts a second apart
        # can land in two writes.
        node1.wait_until_succeeds(f"grep -q '\"named\"' {NAMES} && grep -q '\"docker\"' {NAMES}", timeout=30)
        assert named() == ["docker", "named"], f"the names: {named()}"
        # The record has it within seconds, with no sample to write it.
        node1.wait_until_succeeds(f"grep -q '\"name\":\"named\"' {RECORD}", timeout=15)
        node1.succeed(f"cmp {RECORD} /var/lib/briard/unversioned/docker/record.json")

        for host in ("briard-brave-elf-named.local", "briard-named.local", "named.brave-elf.briard.casa"):
            code, _, body = through_proxy("/", host=host)
            assert code == 200 and body.strip() == "from-docker", f"{host}: {code} {body}"
        code, _, body = through_proxy("/api/health")
        assert code == 200 and "from-docker" not in body, f"the app's own name reached the container: {code} {body}"
        # From the household's machine, by its name alone.
        pc.wait_until_succeeds(f"avahi-resolve -n briard-brave-elf-named.local | grep -q {VIP}", timeout=60)
        pc.succeed("curl -fsS http://briard-brave-elf-named.local/ | grep -qx from-docker")

        # Stopped, the name goes.
        docker("rm -f named thief")
        node1.wait_until_succeeds(f"! grep -q '\"named\"' {NAMES}", timeout=30)
        code, _, body = through_proxy("/", host="briard-brave-elf-named.local")
        assert "from-docker" not in body, f"a stopped container's name still answers: {code} {body}"

        # The follower killed comes back.
        FOLLOWER = "briard-docker-engine-started.service"
        pid = node1.succeed(f"systemctl show -p MainPID --value {FOLLOWER}").strip()
        node1.succeed(f"systemctl kill --signal=KILL {FOLLOWER}")
        node1.wait_until_succeeds(f"test \"$(systemctl show -p MainPID --value {FOLLOWER})\" != {pid} && systemctl is-active {FOLLOWER}", timeout=30)
        node1.wait_until_succeeds(f"test -s {NAMES}", timeout=30)

    with subtest("8. After an undo, the engine is made to match what it ran"):
        REG = "127.0.0.1:5000"
        OUTBOX = "/var/lib/briard-outbox"
        PROJECTS = f"{DATA}/projects"
        engine_log = lambda: node1.succeed("journalctl -o cat -u briard-docker-engine.service -u briard-docker-engine-started.service")
        started_log = lambda: node1.succeed("journalctl -o cat -u briard-docker-engine-started.service")
        names = lambda: docker("ps --format '{{.Names}}'").split()
        image_id = lambda ref: docker("image inspect --format '{{.Id}}' " + ref).strip()
        node1.wait_for_unit("docker-registry.service")
        for n in ("site-one", "site-two", "lost"):
            node1.succeed(f"cp /etc/briard-test/{n}.tar {FILES}/{n}.tar")
            docker(f"load -i /files/{n}.tar")
            node1.succeed(f"rm {FILES}/{n}.tar")
        for n in ("site", "lost"):
            node1.succeed(f"mkdir -p {PROJECTS}/{n} && cp /etc/briard-test/{n}.yaml {PROJECTS}/{n}/compose.yaml")
        # The sample's engine: the site's first build under its tag, a project on it with
        # Arcane's greeting, a project on an image no registry has, a container made by hand
        # with a restart policy, and those of 3 and 5 still running.
        docker(f"tag briard-test-site:one {REG}/site:live")
        docker(f"push {REG}/site:live")
        one = image_id(f"{REG}/site:live")
        node1.succeed(f"printf 'GREETING=hello\\n' > {PROJECTS}/.env.global")
        deploy = lambda p: docker(f"compose --project-directory /app/data/projects/{p} --env-file /app/data/projects/.env.global up -d")
        deploy("site")
        deploy("lost")
        docker("run -d --name hand --restart always briard-test-web:1")
        pc.wait_until_succeeds(f"curl -fsS http://{VIP}:18081/ | grep -qx one", timeout=60)
        pc.succeed(f"curl -fsS http://{VIP}:18081/greeting | grep -qx hello")
        # The record follows the engine a second behind, and the sample takes it as it is.
        node1.wait_until_succeeds(f"grep -q '\"name\":\"hand\"' {DATA}/record.json && grep -q '\"name\":\"lost\"' {DATA}/record.json", timeout=30)
        took = node1.succeed("briard-guest-agent --harness-clock=docker 2>&1")
        found = re.search(r"took (\S+)", took)
        assert found, f"the clock sample said: {took}"
        member = "/var/lib/briard/data/.snapshots/" + found.group(1)
        record = json.loads(node1.succeed(f"cat {DATA}/record.json"))
        node1.succeed(f"cmp {DATA}/record.json /var/lib/briard/unversioned/docker/record.json")
        assert {p["name"] for p in record["projects"]} >= {"site", "lost", "demo"}, record["projects"]

        # Since: the site's second build pushed under the same tag and deployed (its pull policy
        # fetches it), the greeting changed, the first build gone from the store, the lost
        # project's image gone with its project, and a container made.
        docker(f"tag briard-test-site:two {REG}/site:live")
        docker(f"push {REG}/site:live")
        node1.succeed(f"printf 'GREETING=later\\n' > {PROJECTS}/.env.global")
        deploy("site")
        pc.wait_until_succeeds(f"curl -fsS http://{VIP}:18081/ | grep -qx two", timeout=60)
        docker(f"rmi -f briard-test-site:one {one}")
        docker("compose --project-directory /app/data/projects/lost down")
        docker("rmi briard-test-lost:1")
        docker("run -d --name since --restart always briard-test-web:1")

        # The undo: a clean stop at once, the container made a moment ago still pending in the
        # follower, which writes it as it is stopped, before the engine; then the member put in
        # place of the data, as the product swaps an area, and the start.
        node1.succeed("systemctl stop briard-docker-pod.service")
        node1.succeed(f"grep -q '\"since\"' {DATA}/record.json")
        node1.succeed(f"cmp {DATA}/record.json /var/lib/briard/unversioned/docker/record.json")
        node1.succeed(f"btrfs subvolume snapshot {member} {DATA}.restoring")
        node1.succeed(f"btrfs subvolume delete {DATA} && mv {DATA}.restoring {DATA}")
        node1.succeed("systemctl start " + " ".join(units))
        assert node1.succeed("cat /run/briard/docker/daemon.json").strip() == '{"restart": false}', "the engine's start was not held"
        # What did not come back is raised before the copy is written, so the copy says it ended.
        node1.wait_until_succeeds(f"cmp {DATA}/record.json /var/lib/briard/unversioned/docker/record.json", timeout=600)
        print(engine_log())
        spooled = node1.succeed(f"ls {OUTBOX}").split()
        assert len(spooled) == 1, f"the outbox holds {spooled}"
        raised = json.loads(node1.succeed(f"cat {OUTBOX}/{spooled[0]}"))
        alert = raised["payload"]
        assert raised["kind"] == "alert" and alert["key"] == "docker-reconcile" and alert["kind"] == "event", raised
        assert "machine node1," in alert["body"] and "bring back: lost." in alert["body"], alert["body"]

        assert image_id(f"{REG}/site:live") == one, "the tag does not name the sample's build"
        running = names()
        assert "since" not in docker("ps -a --format '{{.Names}}'").split(), "a container made since the sample is still there"
        for n in ("hand", "web", "demo-app-1", "site-site-1"):
            assert n in running, f"{n} is not running after the reconcile: {running}"
        pc.wait_until_succeeds(f"curl -fsS http://{VIP}:18081/ | grep -qx one", timeout=60)
        pc.succeed(f"curl -fsS http://{VIP}:18081/greeting | grep -qx hello")

        # The next start is Docker's own: nothing held, no reconcile, the policies honoured.
        node1.succeed(f"rm {OUTBOX}/*.json")  # the host's take, acknowledged
        node1.succeed("systemctl stop briard-docker-pod.service")
        node1.succeed("systemctl start " + " ".join(units))
        assert node1.succeed("cat /run/briard/docker/daemon.json").strip() == "{}", "an ordinary start was held"
        node1.wait_until_succeeds("podman exec briard-docker-engine docker ps --format '{{.Names}}' | grep -qx hand", timeout=120)
        assert node1.succeed(f"ls {OUTBOX}").split() == [], "an ordinary start raised something"
        assert started_log().count("reconciled with the record") == 1, "a reconcile ran at an ordinary start"
        # Up before 6 stops it: Arcane stopped before it has started fails.
        node1.wait_until_succeeds("curl -fsS http://127.0.0.1:3552/api/health", timeout=120)

    with subtest("10. A night of the backup brings the projects back running, on an empty store"):
        # The night: the site up on the registry's build of today, and a volume's file that is
        # not root's and only its owner's, as a database's is.
        URL = "http://briard:rig@127.0.0.1:7791/"
        deploy("site")
        served = pc.wait_until_succeeds(f"curl -fsS http://{VIP}:18081/", timeout=60).strip()
        docker("volume create owned")
        owned = f"{DATA}/volumes/owned/_data/db"
        node1.succeed(f"echo kept > {owned} && chown 999:999 {owned} && chmod 0600 {owned}")
        node1.succeed("sleep 1")  # a member's name carries its second: later than 8's
        # The record follows the engine a second behind: the night takes it with the site up.
        node1.wait_until_succeeds(f"grep -q '\"name\":\"site\",\"dir\"' {DATA}/record.json", timeout=30)
        node1.succeed("briard-guest-agent --harness-clock=docker")
        node1.succeed("su ana -c 'mkdir -p \"/home/ana/Briard Backup\"'")
        node1.succeed("systemd-run --unit=backup-store backup-store '/home/ana/Briard Backup' 127.0.0.1 rig")
        node1.wait_for_open_port(7791)
        rep = json.loads(node1.succeed(f"briard-guest-agent --harness-backup={URL}").strip().splitlines()[-1])
        assert rep.get("snapshot") and not rep.get("error") and rep.get("apps") == ["docker"], f"the backup: {rep}"

        # A new machine: the engine's store empty and its copy of the record gone, the data area
        # changed since the night; then the night put in place of the data, as the host's
        # restore swaps a member in, and the start.
        node1.succeed("systemctl stop briard-docker-pod.service")
        node1.succeed(f"find {STORE} -mindepth 1 -delete && rm /var/lib/briard/unversioned/docker/record.json")
        node1.succeed(f"rm {owned}")
        member = node1.succeed(f"briard-guest-agent --harness-backup-restore={URL} -app docker -snapshot latest").strip()
        node1.succeed(f"btrfs subvolume snapshot {member} {DATA}.restoring")
        node1.succeed(f"btrfs subvolume delete {DATA} && mv {DATA}.restoring {DATA}")
        node1.succeed("systemctl start " + " ".join(units))
        assert node1.succeed("cat /run/briard/docker/daemon.json").strip() == '{"restart": false}', "the engine's start was not held"
        node1.wait_until_succeeds(f"cmp {DATA}/record.json /var/lib/briard/unversioned/docker/record.json", timeout=600)
        print(started_log())

        # The site serves the night's build, fetched by digest into the empty store; the file is
        # its owner's alone, as it was; and the container made by hand, whose image no registry
        # has, is what the household is told did not come back.
        pc.wait_until_succeeds(f"curl -fsS http://{VIP}:18081/ | grep -qx {served}", timeout=60)
        assert node1.succeed(f"stat -c '%u:%g %a' {owned}").strip() == "999:999 600", node1.succeed(f"stat {owned}")
        assert node1.succeed(f"cat {owned}").strip() == "kept"
        spooled = node1.succeed(f"ls {OUTBOX}").split()
        assert len(spooled) == 1, f"the outbox holds {spooled}"
        body = json.loads(node1.succeed(f"cat {OUTBOX}/{spooled[0]}"))["payload"]["body"]
        assert "bring back: hand." in body, body
        node1.succeed(f"rm {OUTBOX}/*.json")
        # Arcane keeps its own registration in its database while it runs, and a sample taken
        # then carries it: started on that database, Arcane waits until the registration is
        # 150 seconds old, which this night, taken seconds ago, is not yet.
        node1.wait_until_succeeds("curl -fsS http://127.0.0.1:3552/api/health", timeout=240)

    with subtest("6. A clean stop"):
        node1.succeed("systemctl stop briard-docker-pod.service")
        for u in units:
            if u.endswith("-pod.service"):
                continue
            result = node1.succeed(f"systemctl show -p Result --value {u}").strip()
            assert result == "success", f"{u} stopped with {result}"

    with subtest("9. An uninstall keeps the projects and the record, and the store goes"):
        # Stopped by 6, as the host stops an app before it asks for the uninstall; the record is
        # what ran up to that stop: the site, which 10's reconcile brought back. And the follower
        # took the containers' names with it.
        at_stop = node1.succeed(f"cat {DATA}/record.json")
        assert [p["name"] for p in json.loads(at_stop)["projects"]] == ["site"], f"the stop's record: {at_stop}"
        node1.fail("test -e /run/briard/routes.docker.json")
        node1.succeed("briard-guest-agent --harness-app-uninstall=docker")
        node1.fail("test -e /var/lib/briard/.apps/docker.json")
        for area in (DATA, "/var/lib/briard/unversioned/docker", "/var/lib/briard/files/docker"):
            node1.fail(f"test -e {area}")
        kept = node1.succeed("ls -d /var/lib/briard/data/.snapshots/docker-uninstall-*[0-9]Z").split()
        assert len(kept) == 1, f"kept {kept}"
        node1.succeed(f"test -e /var/lib/briard/files/.snapshots/{kept[0].rsplit('/', 1)[1]}")
        assert node1.succeed(f"cat {kept[0]}/record.json") == at_stop, "the kept record is not the stop's"
        node1.succeed(f"test -s {kept[0]}/projects/site/compose.yaml")
        node1.fail("pgrep -x dockerd || pgrep -x containerd")
        assert node1.succeed("podman ps -aq").strip() == "", "a container of Docker's is left"
        pc.fail(f"curl -fsS --max-time 5 http://{VIP}:18081/")
        # What the engine leaves in the guest until its next start: harmless, and printed to keep
        # the record of it true.
        print(node1.succeed("ip -br link show docker0 || true; ${pkgs.nftables}/bin/nft list tables"))
  '';
}
