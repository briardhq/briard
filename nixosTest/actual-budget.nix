# Actual Budget: the household budget, signed in by the dashboard's provider, on a lone node.
#
# What this catches, none of which a unit test can see, each being a property of the real app
# rather than of our code:
#
#   1. Actual takes what briard tells it from a file: the config.json agent/actualbudget writes,
#      bound read-only where Actual reads it, is in effect -- OpenID and no other sign-in;
#   2. the provider is told to Actual in its own database, by the image's own Node, and Actual
#      takes it with no restart; and what a stranger made of a fresh Actual before that, its
#      password and its session, is gone;
#   3. with no casa name ready, Open says why instead of opening an app that cannot run;
#   4. the whole sign-in, as a browser makes it through the reverse proxy over https: Actual sends
#      it to authorize on the dashboard's name, which refuses a stranger and answers its session
#      with a code; Actual trades the code from the pod and asks who the user is, and the browser
#      comes back signed in as Actual's owner, under the name the open gave the user's record;
#   5. a phone: the QR code "On your phone" draws, read back from its picture, opened from one
#      address, signs Actual's own app in from that address with no session, once, and from no
#      other -- which is also what says the dashboard sees a client's own address;
#   6. with no window, quick-connect: the refused page's code, approved on a trusted device, takes
#      the phone back to the sign-in it left and through it, and lets it into that app alone;
#   7. a secret that changed, as it does with every boot, is told to Actual by the sign-in itself.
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
      # Reads the code the dashboard draws for a phone.
      environment.systemPackages = [ pkgs.zbar ];
    };

  testScript = ''
    ${h.fixtureHelpers}
    import html, json, re, shlex, urllib.parse
    VIP = "192.168.1.100"
    CASA = "brave-elf.briard.casa"
    ACTUAL_CASA = "actual-budget." + CASA
    APP = "briard-actual-budget-app"
    SECRET = "/run/briard/actual-budget/oidc-secret"
    PHONE, OTHER = "192.168.1.50", "192.168.1.51"

    node1.start()
    node1.wait_for_unit("multi-user.target")
    node1.wait_for_unit("briard-test-fixture-install.service", timeout=600)
    name_the_flock(node1)
    node1.succeed("briard-test-storage --seed")
    node1.succeed("systemctl start briard-chain.target")
    node1.wait_until_succeeds(f"curl -fsS http://{VIP}/healthz", timeout=180)
    node1.succeed("mkdir -p /var/lib/briard/tls && cp ${casaCert}/fullchain.pem ${casaCert}/key.pem /var/lib/briard/tls/")
    # Two devices of the household, by address: what the reverse proxy sees them come from.
    for addr in (PHONE, OTHER):
        node1.succeed(f"ip addr add {addr}/32 dev lo")

    install_fixture(node1, app="actual-budget")
    for unit in fixture_units(node1, app="actual-budget"):
        node1.wait_for_unit(unit, timeout=300)
    table = json.loads(node1.succeed("cat /run/briard/routes.json"))
    route = next(a for a in table["apps"] if a["name"] == "actual-budget")
    assert not route.get("gate") and not route.get("gateHeader"), f"Actual is gated: {route}"
    pod = route["address"] + ":" + route["routes"][0]["to"].rsplit(":", 1)[1]
    node1.wait_until_succeeds(f"curl -fsS http://{pod}/health", timeout=300)

    def through_proxy(host, path, cookie="", extra="", https=True, source=""):
        """One request through the reverse proxy, following nothing: (status, headers, body)."""
        c = f"-H 'Cookie: {cookie}'" if cookie else ""
        s = f"--interface {source}" if source else ""
        if https:
            url = f"https://{host}{path}"
            how = f"--resolve {host}:443:{VIP} --cacert /var/lib/briard/tls/fullchain.pem"
        else:
            url = f"http://{VIP}{path}"
            how = f"-H 'Host: {host}'"
        out = node1.succeed(f"curl -sS -D /tmp/h -o /tmp/b {s} {how} {c} {extra} {shlex.quote(url)}; cat /tmp/h; echo ===; cat /tmp/b")
        headers, _, body = out.partition("===\n")
        return int(headers.splitlines()[0].split()[1]), headers, body

    def header(headers, name):
        return next(l.split(":", 1)[1].strip() for l in headers.splitlines() if l.lower().startswith(name.lower() + ":"))

    def post(body):
        return f"-X POST -H 'Content-Type: application/json' -d {shlex.quote(json.dumps(body))}"

    def account(path, body=None, token=""):
        """A request to Actual's account API on its casa name: (status, answer)."""
        extra = (post(body) if body is not None else "") + (f" -H 'X-Actual-Token: {token}'" if token else "")
        code, _, out = through_proxy(ACTUAL_CASA, "/account/" + path, extra=extra)
        return code, json.loads(out)

    # (1) The settings, from the file, as Actual reads them.
    conf = json.loads(node1.succeed(f"podman exec {APP} cat /app/config.json"))
    assert conf == {"loginMethod": "openid", "allowedLoginMethods": ["openid"], "enforceOpenId": True, "dataDir": "/data"}, conf
    rc, out = node1.execute(f"podman exec {APP} sh -c 'echo x > /app/config.json' 2>&1")
    assert rc != 0 and "Read-only" in out, f"the settings are writable from the container: {rc} {out}"

    # A stranger reaches the fresh Actual first, and gives it a password.
    code, taken = account("bootstrap", {"password": "a stranger's"})
    assert code == 200, f"the stranger's bootstrap = {code} {taken}"
    stranger = taken["data"]["token"]
    assert account("validate", token=stranger)[0] == 200

    # The dashboard's session, as `briard open` leaves one: the host's one-time code, redeemed.
    issued = node1.succeed("date -u +%Y-%m-%dT%H:%M:%SZ").strip()
    once = "c0ffee" * 10 + "0123"
    h = json.dumps({"code": once, "name": "Kostas", "username": "kostas", "language": "en", "issued": issued})
    node1.succeed("mkdir -p -m 0700 /run/briard/dashboard")
    node1.succeed(f"printf %s {shlex.quote(h)} > /run/briard/dashboard/handoff.json && chmod 0600 /run/briard/dashboard/handoff.json")
    code, hd, _ = through_proxy("briard.local", "/?code=" + once, https=False)
    session = header(hd, "Set-Cookie").split(";")[0]
    assert code == 303 and session.startswith("briard_session="), hd

    # (3) No casa name ready: Open is a page that says why and leads to Secure access.
    code, _, body = through_proxy("briard.local", "/open/actual-budget", session, https=False)
    assert code == 200 and 'href="/secure"' in body and "https" in body, f"Open with no casa name = {code}: {body}"
    # The host's word that the name is the household's, resolves, and has its certificate.
    node1.succeed("printf %s " + shlex.quote(json.dumps({"state": "registered", "name": CASA, "certUntil": "2099-01-01T00:00:00Z", "resolves": "yes"})) + " > /run/briard/dashboard/casa.json")

    # (2) The first open tells Actual its provider, with no restart, and ends what the stranger made.
    started = node1.succeed(f"podman inspect {APP} --format '{{{{.State.StartedAt}}}}'")
    code, hd, body = through_proxy("briard.local", "/open/actual-budget", session, https=False)
    assert code == 303 and header(hd, "Location") == f"https://{ACTUAL_CASA}/", f"open = {code} {hd} {body}"
    code, boot = account("needs-bootstrap")
    assert boot["data"]["bootstrapped"] and [m["method"] for m in boot["data"]["availableLoginMethods"]] == ["openid"], boot
    assert account("validate", token=stranger)[0] == 401, "the stranger's session outlived the first open"
    for body in ({"password": "a stranger's"}, {"loginMethod": "password", "password": "a stranger's"}):
        code, out = account("login", body)
        assert code == 400 and out["status"] == "error", f"the stranger's password signed in: {code} {out}"
    assert node1.succeed(f"podman inspect {APP} --format '{{{{.State.StartedAt}}}}'") == started, "Actual was restarted"

    def sign_in(back, cookie="", source="", refused=()):
        """The sign-in Actual's page or its app makes, to come back to `back`: the token it is given,
        or None when authorize refuses it. `refused` are the (cookie, source) it must refuse first."""
        code, out = account("login", {"loginMethod": "openid", "returnUrl": back})
        assert code == 200, f"Actual started no sign-in: {code} {out}"
        at = urllib.parse.urlparse(out["data"]["returnUrl"])
        assert at.scheme == "https" and at.netloc == CASA and at.path == "/oidc/actual-budget/authorize", f"sent to authorize at {at.geturl()}"
        for c, s in refused:
            code, hd, _ = through_proxy(CASA, at.path + "?" + at.query, c, source=s)
            assert code == 401 and "location:" not in hd.lower(), f"authorize for {c or 'no session'} from {s or 'anywhere'} = {code} {hd}"
        code, hd, _ = through_proxy(CASA, at.path + "?" + at.query, cookie, source=source)
        if code == 401:
            return None
        to = urllib.parse.urlparse(header(hd, "Location"))
        assert code == 302 and to.netloc == ACTUAL_CASA and to.path == "/openid/callback", f"authorize = {code} {hd}"
        code, hd, body = through_proxy(ACTUAL_CASA, to.path + "?" + to.query, source=source)
        assert code == 302 and header(hd, "Location").startswith(back + "/openid-cb?token="), f"the callback = {code} {hd} {body}"
        return header(hd, "Location").split("token=", 1)[1]

    def owner(token):
        code, out = account("validate", token=token)
        assert code == 200 and (out["data"]["userName"], out["data"]["permission"]) == ("kostas", "ADMIN"), f"signed in as {out}"
        return out["data"]["userId"]

    # (4) A browser with the dashboard's session, and never one without.
    first = owner(sign_in(f"https://{ACTUAL_CASA}", session, refused=[("", "")]))

    # (5) A phone: the code drawn for the signed-in person, opened from the phone's address.
    code, _, body = through_proxy(CASA, "/phone/actual-budget", session, extra="-X POST -H 'HX-Request: true'")
    assert code == 200 and f"https://{ACTUAL_CASA}" in body and "Password" not in body, f"On your phone = {code}: {body}"
    png = re.findall(r'data:image/png;base64,([^"]+)"', body)[0].replace("&#43;", "+")
    node1.succeed(f"echo {png} | base64 -d > /tmp/qr.png")
    page = node1.succeed("zbarimg -q --raw /tmp/qr.png").strip()
    assert page.startswith(f"https://{CASA}/copy/"), page
    app = "actualbudget://localhost"
    assert sign_in(app, source=PHONE) is None, "a phone signed in before its code was opened"
    code, _, body = through_proxy(CASA, page.removeprefix(f"https://{CASA}"), source=PHONE)
    assert code == 200 and "Sign in there with OpenID" in body, f"the phone's page = {code}: {body}"
    assert owner(sign_in(app, source=PHONE, refused=[("", OTHER)])) == first, "the phone is another user"
    assert sign_in(app, source=PHONE) is None, "one code signed a phone in twice"
    code, _, body = through_proxy(CASA, "/devices", session)
    assert "Phone sign-ins" in body and PHONE in body and OTHER in body and "refused" in body, f"Trusted devices = {code}: {body}"

    # (6) No window for this address: the page it is refused with, as a person goes through it.
    code, out = account("login", {"loginMethod": "openid", "returnUrl": app})
    left = out["data"]["returnUrl"].removeprefix(f"https://{CASA}")
    code, _, body = through_proxy(CASA, left, source=OTHER)
    to = html.unescape(re.findall(r'name="to" value="([^"]*)"', body)[0])
    assert code == 401 and to == left, f"the refusal = {code}, back to {to}: {body}"
    code, hd, _ = through_proxy(CASA, "/join", source=OTHER, extra="--data-urlencode " + shlex.quote("to=" + to))
    asking = header(hd, "Set-Cookie").split(";")[0]
    assert code == 303 and header(hd, "Location") == "/join", hd
    code, _, body = through_proxy(CASA, "/join", asking, source=OTHER)
    shown = re.findall(r'<p class="code">([0-9 ]+)</p>', body)
    assert code == 200 and len(shown) == 1, f"the waiting page = {code}: {body}"
    code, hd, _ = through_proxy(CASA, "/devices/approve", session, extra="--data-urlencode " + shlex.quote("code=" + shown[0]))
    assert code == 303, f"the approval = {code} {hd}"
    code, hd, _ = through_proxy(CASA, "/join", asking, source=OTHER)
    phone = next(l.split(":", 1)[1].strip().split(";")[0] for l in hd.splitlines() if "briard_session=" in l)
    assert code == 303 and header(hd, "Location") == left, f"let in, sent to {hd}"
    code, hd, _ = through_proxy(CASA, left, phone, source=OTHER)
    back = urllib.parse.urlparse(header(hd, "Location"))
    assert code == 302 and back.netloc == ACTUAL_CASA, f"authorize once let in = {code} {hd}"
    code, hd, _ = through_proxy(ACTUAL_CASA, back.path + "?" + back.query, source=OTHER)
    assert code == 302 and owner(header(hd, "Location").split("token=", 1)[1]) == first, f"the callback = {code} {hd}"
    code, _, _ = through_proxy(CASA, "/devices", phone, source=OTHER)
    assert code == 401, f"a phone let in for Actual opens the dashboard: {code}"

    # (7) Another secret, as after a boot: the sign-in tells Actual before Actual spends the code.
    node1.succeed(f"printf %s {'ab' * 32} > {SECRET}")
    assert owner(sign_in(f"https://{ACTUAL_CASA}", session)) == first
  '';
}
