# ESPHome: Device Builder's trusted site, run as Home Assistant's add-on runs it, on a lone node
# with a plain machine on the household's LAN beside it.
#
# What this catches, none of which a unit test can see, each being a property of the real image
# under the real renderer:
#
#   1. the entry's command composes with the image's entrypoint: the dashboard comes up healthy,
#      and the one TCP listener it adds to the guest is the loopback at its port, so nothing
#      reaches it but the guest itself;
#   2. a machine on the LAN cannot reach it, by the node's address or any other;
#   3. the user gets in with the dashboard session and nothing else: a stranger is sent to the
#      dashboard, and a trusted browser reaches Device Builder through the reverse proxy, which
#      its trusted site admits by the loopback address it connects from;
#   4. its state lands where the entry says: Device Builder's own files in the data tier, and the
#      cache recorded for the release it runs, which the next month's release empties.
{ pkgs, guestModule, esphomeFixture }:

let
  h = import ./lib.nix { inherit pkgs guestModule; };
  node = h.mkNode {
    fixtures = [ esphomeFixture ];
    replicated = false;
    resource = h.mkResource [ { name = "node1"; id = 0; } ];
  };
  port = toString esphomeFixture.port;
in
pkgs.testers.runNixOSTest {
  name = "esphome";

  nodes.node1 =
    { ... }:
    {
      imports = [ node ];
      virtualisation.memorySize = 1024;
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
    import json, shlex, urllib.parse
    VIP = "192.168.1.100"
    EH = "briard-esphome.local"

    start_all()
    node1.wait_for_unit("multi-user.target")
    node1.wait_for_unit("briard-test-fixture-install.service", timeout=600)
    name_the_flock(node1)
    node1.succeed("briard-test-storage --seed")
    node1.succeed("systemctl start briard-chain.target")
    node1.wait_until_succeeds(f"curl -fsS http://{VIP}/healthz", timeout=180)

    listeners = lambda: set(node1.succeed("ss -Hltn | awk '{print $4}'").split())
    before = listeners()
    install_fixture(node1, app="esphome")
    for unit in fixture_units(node1, app="esphome"):
        node1.wait_for_unit(unit, timeout=300)
    table = json.loads(node1.succeed("cat /run/briard/routes.json"))
    route = next(a for a in table["apps"] if a["name"] == "esphome")
    assert route.get("gateByAddress") is True and "gate" not in route and not route.get("open"), f"ESPHome is not gated by address with nothing open: {route}"

    # (1) The dashboard answers on the loopback, and that is all it listens on.
    version = json.loads(node1.wait_until_succeeds("curl -fsS http://127.0.0.1:${port}/version", timeout=300))
    assert version.get("version", "").count(".") == 2, version
    added = listeners() - before
    assert added == {"127.0.0.1:${port}"}, f"ESPHome added the listeners {added}, want its loopback alone"

    # (2) Nothing on the LAN reaches it.
    pc.fail(f"curl -sS --max-time 10 http://{VIP}:${port}/version")
    node1.fail(f"curl -sS --max-time 10 http://{VIP}:${port}/version")

    def through_proxy(path, cookie="", host=EH):
        """One request through the reverse proxy, following nothing: (status, headers, body)."""
        c = f"-H 'Cookie: {cookie}'" if cookie else ""
        out = node1.succeed(f"curl -sS -D /tmp/h -o /tmp/b -H 'Host: {host}' {c} {shlex.quote('http://' + VIP + path)}; cat /tmp/h; echo ===; cat /tmp/b")
        headers, _, body = out.partition("===\n")
        return int(headers.splitlines()[0].split()[1]), headers, body

    def header(headers, name):
        return next(l.split(":", 1)[1].strip() for l in headers.splitlines() if l.lower().startswith(name.lower() + ":"))

    # (3) No session: the page goes to the dashboard.
    code, hd, _ = through_proxy("/")
    assert code == 303 and header(hd, "Location").startswith("http://briard.local/open/esphome?"), hd
    lan = pc.succeed(f"curl -sS --max-time 10 -o /dev/null -w '%{{http_code}}' -H 'Host: {EH}' http://{VIP}/version").strip()
    assert lan == "303", f"the LAN without a session got {lan} from ESPHome's name, want the dashboard's 303"

    # (3) The dashboard's session, as `briard open` leaves one, then ESPHome opened from it.
    issued = node1.succeed("date -u +%Y-%m-%dT%H:%M:%SZ").strip()
    hand = json.dumps({"code": "c0ffee" * 10 + "0123", "name": "Kostas", "username": "kostas", "language": "en", "issued": issued})
    node1.succeed("mkdir -p -m 0700 /run/briard/dashboard")
    node1.succeed(f"printf %s {shlex.quote(hand)} > /run/briard/dashboard/handoff.json && chmod 0600 /run/briard/dashboard/handoff.json")
    code, hd, _ = through_proxy("/?code=" + "c0ffee" * 10 + "0123", host="briard.local")
    session = header(hd, "Set-Cookie").split(";")[0]
    assert code == 303 and session.startswith("briard_session="), hd
    q = urllib.parse.urlencode({"host": EH, "to": "/"})
    code, hd, body = through_proxy(f"/open/esphome?{q}", session, host="briard.local")
    assert code == 303, f"open = {code}: {body}"
    loc = urllib.parse.urlparse(header(hd, "Location"))
    code, hd, _ = through_proxy(loc.path + "?" + loc.query)
    app_cookie = header(hd, "Set-Cookie").split(";")[0]
    assert code == 303 and app_cookie == session, hd
    code, _, page = through_proxy("/", app_cookie)
    assert code == 200 and page.lower().startswith("<!doctype html>"), f"Device Builder's page answered {code}: {page[:300]}"
    code, _, body = through_proxy("/version", app_cookie)
    assert code == 200 and json.loads(body) == version, f"/version through the reverse proxy: {code} {body}"

    # (4) Device Builder's own files in the data tier, and the cache recorded for its release.
    node1.succeed("test -s /var/lib/briard/data/esphome/config/.device-builder.json")
    # The image's own version is the entry's, so its month is the release recorded.
    release = ".".join(version["version"].split(".")[:2])
    assert node1.succeed("cat /var/lib/briard/cache/esphome/.release").strip() == release
    node1.succeed("test -d /var/lib/briard/cache/esphome/cache && test -d /var/lib/briard/cache/esphome/build")
  '';
}
