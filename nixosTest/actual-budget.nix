# Actual Budget: the household budget, signed in by the reverse proxy by header, on a lone node.
#
# What this catches, none of which a unit test can see, each being a property of the real app
# rather than of our code:
#
#   1. Actual takes what briard tells it from a file: the config.json agent/actualbudget writes,
#      bound read-only where Actual reads it, is in effect -- the header sign-in alone, taken from
#      the one address the reverse proxy reaches the pod from;
#   2. the first open makes Actual ready with Actual's own tools: its bootstrap given a password
#      kept in the data area, out of the container's sight, and the header listed as its way in by
#      a row the image's own Node writes into Actual's database;
#   3. the user gets in with the dashboard session and nothing else: a stranger is sent to the
#      dashboard; a browser is signed in on the casa name over https as Actual's page does it, by
#      header, with the password the reverse proxy adds; and the right password from any other
#      address is refused;
#   4. with no casa name ready, Open says why instead of opening an app that cannot run;
#   5. a password changed inside Actual is set back by the next check, with Actual's own reset run
#      in its container through no terminal -- the one thing here no fake can stand in for;
#   6. never locked in: the same data under a plain Actual with none of briard's settings opens
#      with the kept password on Actual's own password form.
{ pkgs, guestModule, actualBudgetFixture }:

let
  h = import ./lib.nix { inherit pkgs guestModule; };
  node = h.mkNode {
    fixtures = [ actualBudgetFixture ];
    replicated = false;
    resource = h.mkResource [ { name = "node1"; id = 0; } ];
  };
  # The casa name's certificate, self-signed and long-lived (a cert minted in a derivation is
  # reused from the store for as long as its inputs do not change).
  casaCert = pkgs.runCommand "briard-test-casa-cert" { nativeBuildInputs = [ pkgs.openssl ]; } ''
    mkdir -p $out
    openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes \
      -keyout $out/key.pem -out $out/fullchain.pem -days 36500 -subj "/CN=brave-elf.briard.casa" \
      -addext "subjectAltName=DNS:brave-elf.briard.casa,DNS:*.brave-elf.briard.casa"
  '';
in
pkgs.testers.runNixOSTest {
  name = "actual-budget";

  nodes.node1 =
    { ... }:
    {
      imports = [ node ];
      # Actual starts at about 230 MB for a minute and a half, then rests near 50 MB.
      virtualisation.memorySize = 1536;
      virtualisation.diskSize = 4096;
    };

  testScript = ''
    ${h.fixtureHelpers}
    import json, shlex, urllib.parse
    VIP = "192.168.1.100"
    CASA = "brave-elf.briard.casa"
    ACTUAL_CASA = "actual-budget." + CASA
    APP = "briard-actual-budget-app"
    KEY = "/var/lib/briard/data/actual-budget/.server-password"

    node1.start()
    node1.wait_for_unit("multi-user.target")
    node1.wait_for_unit("briard-test-fixture-install.service", timeout=600)
    name_the_flock(node1)
    node1.succeed("briard-test-storage --seed")
    node1.succeed("systemctl start briard-chain.target")
    node1.wait_until_succeeds(f"curl -fsS http://{VIP}/healthz", timeout=180)
    node1.succeed("mkdir -p /var/lib/briard/tls && cp ${casaCert}/fullchain.pem ${casaCert}/key.pem /var/lib/briard/tls/")

    install_fixture(node1, app="actual-budget")
    for unit in fixture_units(node1, app="actual-budget"):
        node1.wait_for_unit(unit, timeout=300)
    table = json.loads(node1.succeed("cat /run/briard/routes.json"))
    route = next(a for a in table["apps"] if a["name"] == "actual-budget")
    assert route.get("gate") == KEY and route.get("gateHeader") == "X-Actual-Password", f"Actual is not gated by its password: {route}"
    pod = route["address"] + ":" + route["routes"][0]["to"].rsplit(":", 1)[1]
    node1.wait_until_succeeds(f"curl -fsS http://{pod}/health", timeout=300)

    def at_pod(path, extra=""):
        """A request straight at the pod, around the reverse proxy: (status, body)."""
        out = node1.succeed(f"curl -sS -w '\\n%{{http_code}}' {extra} {shlex.quote('http://' + pod + path)}")
        body, _, code = out.rpartition("\n")
        return int(code), body

    def through_proxy(host, path, cookie="", extra="", https=False):
        """One browser request through the reverse proxy, following nothing: (status, headers, body)."""
        c = f"-H 'Cookie: {cookie}'" if cookie else ""
        if https:
            url = f"https://{host}{path}"
            how = f"--resolve {host}:443:{VIP} --cacert /var/lib/briard/tls/fullchain.pem"
        else:
            url = f"http://{VIP}{path}"
            how = f"-H 'Host: {host}'"
        out = node1.succeed(f"curl -sS -D /tmp/h -o /tmp/b {how} {c} {extra} {shlex.quote(url)}; cat /tmp/h; echo ===; cat /tmp/b")
        headers, _, body = out.partition("===\n")
        return int(headers.splitlines()[0].split()[1]), headers, body

    def header(headers, name):
        return next(l.split(":", 1)[1].strip() for l in headers.splitlines() if l.lower().startswith(name.lower() + ":"))

    def as_json(body):
        return shlex.quote(json.dumps(body))

    def header_login(password):
        """Actual's header sign-in at the pod, from the host: the reverse proxy's address."""
        return json.loads(at_pod("/account/login", f"-X POST -H 'Content-Type: application/json' -H 'X-Actual-Password: {password}' -d {as_json({'loginMethod': 'header'})}")[1])

    # (1) The settings, from the file, as Actual reads them: bound read-only, the header alone,
    # trusted from one address on the pod's network.
    conf = json.loads(node1.succeed(f"podman exec {APP} cat /app/config.json"))
    assert conf["loginMethod"] == "header" and conf["allowedLoginMethods"] == ["header"] and conf["dataDir"] == "/data", conf
    (trusted,) = conf["trustedAuthProxies"]
    assert trusted.endswith("/32") and trusted.rsplit(".", 1)[0] == route["address"].rsplit(".", 1)[0], f"{trusted} is not on the pod's network {route['address']}"
    rc, out = node1.execute(f"podman exec {APP} sh -c 'echo x > /app/config.json' 2>&1")
    assert rc != 0 and "Read-only" in out, f"the settings are writable from the container: {rc} {out}"
    # Nothing has made Actual ready before the first open.
    assert json.loads(at_pod("/account/needs-bootstrap")[1])["data"]["bootstrapped"] is False
    node1.fail(f"test -e {KEY}")

    # The dashboard's session, as `briard open` leaves one: the host's one-time code, redeemed.
    def handoff(code):
        issued = node1.succeed("date -u +%Y-%m-%dT%H:%M:%SZ").strip()
        h = json.dumps({"code": code, "name": "Kostas", "username": "kostas", "language": "en", "issued": issued})
        node1.succeed("mkdir -p -m 0700 /run/briard/dashboard")
        node1.succeed(f"printf %s {shlex.quote(h)} > /run/briard/dashboard/handoff.json && chmod 0600 /run/briard/dashboard/handoff.json")
    handoff("c0ffee" * 10 + "0123")
    code, hd, _ = through_proxy("briard.local", "/?code=" + "c0ffee" * 10 + "0123")
    session = header(hd, "Set-Cookie").split(";")[0]
    assert code == 303 and session.startswith("briard_session="), hd

    # (4) No casa name ready: Open is a page that says why and leads to Secure access.
    code, _, body = through_proxy("briard.local", "/open/actual-budget", session)
    assert code == 200 and 'href="/secure"' in body and "https" in body, f"Open with no casa name = {code}: {body}"
    # The host's word that the name is the household's, resolves, and has its certificate.
    node1.succeed("printf %s " + shlex.quote(json.dumps({"state": "registered", "name": CASA, "certUntil": "2099-01-01T00:00:00Z", "resolves": "yes"})) + " > /run/briard/dashboard/casa.json")

    def open_actual(cookie):
        """Open Actual from the dashboard on its plain name, and sign in as its page does: the token."""
        q = urllib.parse.urlencode({"host": "briard-actual-budget.local", "to": "/"})
        code, hd, body = through_proxy("briard.local", f"/open/actual-budget?{q}", cookie)
        assert code == 303, f"open = {code}: {body}"
        loc = urllib.parse.urlparse(header(hd, "Location"))
        assert loc.scheme == "https" and loc.netloc == ACTUAL_CASA and "briard_hop=" in loc.query, f"Actual opened elsewhere than its casa name: {hd}"
        code, hd, _ = through_proxy(ACTUAL_CASA, loc.path + "?" + loc.query, https=True)
        app_cookie = header(hd, "Set-Cookie").split(";")[0]
        assert code == 303 and app_cookie == cookie, f"{hd}\nwant the dashboard's own token"
        code, _, body = through_proxy(ACTUAL_CASA, "/account/login", app_cookie, f"-X POST -H 'Content-Type: application/json' -d {as_json({'loginMethod': 'header'})}", https=True)
        res = json.loads(body)
        assert code == 200 and res["status"] == "ok", f"the header sign-in answered {code}: {body}"
        tok = res["data"]["token"]
        code, _, body = through_proxy(ACTUAL_CASA, "/account/validate", app_cookie, f"-H 'X-Actual-Token: {tok}'", https=True)
        assert code == 200 and json.loads(body)["data"]["validated"] is True, body
        return tok, app_cookie

    # (2) + (3) The first open makes Actual ready, and signs the browser in.
    tok, app_cookie = open_actual(session)
    password = node1.succeed(f"cat {KEY}").strip()
    assert len(password) == 64, "the kept password is not briard's"
    node1.succeed(f"test $(stat -c %a {KEY}) = 600")
    rc, out = node1.execute(f"podman exec {APP} grep -rq {password} /data /app/config.json 2>&1")
    assert rc == 1, f"the kept password is in the container's sight, or the search failed: {rc} {out}"
    assert json.loads(at_pod("/account/needs-bootstrap")[1])["data"]["bootstrapped"] is True
    methods = {m["method"]: m["active"] for m in json.loads(at_pod("/account/login-methods")[1])["methods"]}
    assert methods == {"password": 0, "header": 1}, f"the header is not Actual's one way in: {methods}"

    # (3) A stranger is sent to the dashboard. The right password from an address other than the
    # reverse proxy's -- Actual's own loopback, inside its container -- is refused; and the
    # password form is not one of Actual's ways in here, even with the right password.
    code, hd, _ = through_proxy(ACTUAL_CASA, "/", https=True)
    assert code == 303 and "/open/actual-budget?" in header(hd, "Location"), hd
    login = "fetch('http://127.0.0.1:5006/account/login',{method:'POST',headers:{'content-type':'application/json','x-actual-password':process.argv[1]},body:JSON.stringify({loginMethod:'header'})}).then(r=>r.text()).then(t=>console.log(t))"
    out = node1.succeed(f"podman exec {APP} node -e {shlex.quote(login)} {password}")
    assert "proxy-not-trusted" in out, f"Actual took the header from its own loopback: {out}"
    out = at_pod("/account/login", f"-X POST -H 'Content-Type: application/json' -d {as_json({'loginMethod': 'password', 'password': password})}")[1]
    assert json.loads(out)["status"] == "error", f"Actual signed in by its password form: {out}"

    # (5) The password changed inside Actual (it asks for the current one, which only briard
    # holds). Every session goes with it, so the reverse proxy is refused until the next check,
    # which sets the kept one back with Actual's own reset.
    code, _, body = through_proxy(ACTUAL_CASA, "/account/change-password", app_cookie, f"-X POST -H 'X-Actual-Token: {tok}' -H 'Content-Type: application/json' -d {as_json({'currentPassword': password, 'password': 'changed-inside'})}", https=True)
    assert code == 200 and json.loads(body)["status"] == "ok", f"the change answered {code}: {body}"
    assert header_login(password)["reason"] == "invalid-password"
    token = session.split("=", 1)[1]
    node1.succeed(f"curl -fsS -H 'X-Briard-Session: {token}' 'http://127.0.0.1:8087/gate/check?app=actual-budget'")
    assert header_login(password)["status"] == "ok", "the next check did not set the kept password back"
    assert header_login("changed-inside")["reason"] == "invalid-password"
    assert node1.succeed(f"cat {KEY}").strip() == password, "the kept password moved"
    open_actual(session)

    # (6) Never locked in: briard's Actual stopped, the same image on the same data with nothing of
    # briard's, and Actual's own password form opens it with the kept password.
    image = node1.succeed("podman inspect " + APP + " --format '{{.ImageName}}'").strip()
    for unit in fixture_units(node1, app="actual-budget"):
        node1.succeed(f"systemctl stop {unit}")
    node1.succeed(f"podman run -d --name plain --network host -v /var/lib/briard/data/actual-budget/data:/data {image}")
    node1.wait_until_succeeds("curl -fsS http://127.0.0.1:5006/health", timeout=300)
    out = node1.succeed(f"curl -sS -X POST -H 'Content-Type: application/json' -d {as_json({'loginMethod': 'password', 'password': password})} http://127.0.0.1:5006/account/login")
    assert json.loads(out)["status"] == "ok", f"a plain Actual did not open with the kept password: {out}"
    node1.succeed("podman rm -f plain")
  '';
}
