# Audiobookshelf: audiobooks and podcasts, signed in by the dashboard's provider, on a lone node.
#
# What this catches, none of which a unit test can see, each being a property of the real app or
# the real network rather than of our code:
#
#   1. the provider is reached from the pod: the name the app is told for the token, the user and
#      the key set resolves in its container and arrives at the dashboard through the reverse
#      proxy;
#   2. Audiobookshelf is not gated: with no session its own pages and API answer, and a fresh one
#      says it has no user;
#   3. Open, from the dashboard's session, makes it ready through its own API: its first user
#      under the name the open gave the user's record, a library over each folder the household
#      fills, the provider on beside its own password, its own auto-launch off. The admin and
#      the secret briard signs its token with are read from its database, by the reader its
#      image runs on: the one release that moved a table, or the token's shape, fails here;
#   4. the whole sign-in, as a browser makes it through the reverse proxy: Audiobookshelf sends
#      it to authorize on the dashboard's name, which refuses a stranger and answers its session
#      with a code; Audiobookshelf trades the code from the pod, checks the ID token against the
#      key set and asks who the user is, and the browser comes back signed in as its admin;
#   5. the password "On your phone" shows (three words, kept beside its database) signs a phone's
#      app in through the reverse proxy, and a wrong one does not;
#   6. a rename inside it is followed: the provider names the account its own database calls its
#      root, and the sign-in still lands on it;
#   7. a phone, over https on the casa name: the sign-in as Audiobookshelf's own app and AudioBooth
#      make it, each handed back to by its own address, signed in from the address that opened the
#      QR code with no session, once, and from no other.
{ pkgs, guestModule, audiobookshelfFixture }:

let
  h = import ./lib.nix { inherit pkgs guestModule; };
  node = h.mkNode {
    fixtures = [ audiobookshelfFixture ];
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
  name = "audiobookshelf";

  nodes.node1 =
    { ... }:
    {
      imports = [ node ];
      virtualisation.memorySize = 1536;
      # Reads the code the dashboard draws for a phone.
      environment.systemPackages = [ pkgs.zbar ];
    };

  testScript = ''
    ${h.fixtureHelpers}
    import base64, hashlib, json, re, shlex, urllib.parse
    VIP = "192.168.1.100"
    ABS = "briard-audiobookshelf.local"
    CTR = "briard-audiobookshelf-app"
    CASA = "brave-elf.briard.casa"
    ABS_CASA = "audiobookshelf." + CASA
    PHONE, OTHER = "192.168.1.50", "192.168.1.51"

    start_all()
    node1.wait_for_unit("multi-user.target")
    node1.wait_for_unit("briard-test-fixture-install.service", timeout=600)
    name_the_flock(node1)
    node1.succeed("briard-test-storage --seed")
    node1.succeed("systemctl start briard-chain.target")
    node1.wait_until_succeeds(f"curl -fsS http://{VIP}/healthz", timeout=180)

    def through_proxy(path, cookie="", extra="", host=ABS):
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

    def as_json(body):
        return json.loads(body)

    # The dashboard's session, as `briard open` leaves one: the open writes the user's record,
    # and Audiobookshelf's first user takes its name from it.
    node1.wait_until_succeeds(f"test $(curl -s -o /dev/null -w '%{{http_code}}' -H 'Host: briard.local' http://{VIP}/) = 401", timeout=120)
    issued = node1.succeed("date -u +%Y-%m-%dT%H:%M:%SZ").strip()
    hand = json.dumps({"code": "c0ffee" * 10 + "0123", "name": "Kostas", "username": "kostas", "language": "en", "issued": issued})
    node1.succeed("mkdir -p -m 0700 /run/briard/dashboard")
    node1.succeed(f"printf %s {shlex.quote(hand)} > /run/briard/dashboard/handoff.json && chmod 0600 /run/briard/dashboard/handoff.json")
    code, hd, _ = through_proxy("/?code=" + "c0ffee" * 10 + "0123", host="briard.local")
    session = header(hd, "Set-Cookie").split(";")[0]
    assert code == 303 and session.startswith("briard_session="), hd

    install_fixture(node1, app="audiobookshelf")
    for unit in fixture_units(node1, app="audiobookshelf"):
        node1.wait_for_unit(unit, timeout=300)
    table = json.loads(node1.succeed("cat /run/briard/routes.json"))
    route = next(a for a in table["apps"] if a["name"] == "audiobookshelf")
    assert "gate" not in route and not route.get("gateByAddress"), f"Audiobookshelf is gated: {route}"
    pod = route["address"] + ":" + route["routes"][0]["to"].rsplit(":", 1)[1]
    node1.wait_until_succeeds(f"curl -fsS http://{pod}/healthcheck", timeout=300)

    # (1) The provider's key set, asked from inside the container by the name the app is told.
    keys = as_json(node1.succeed(f"podman exec {CTR} wget -qO- http://host.containers.internal/oidc/audiobookshelf/jwks"))
    assert [k["kty"] for k in keys["keys"]] == ["RSA"], f"the key set from the pod: {keys}"
    assert node1.succeed("stat -c %a /run/briard/audiobookshelf/oidc-secret").strip() == "400", "the client's secret is readable by others"

    # (2) No session: its own pages and API answer, and a fresh one has no user.
    code, _, body = through_proxy("/status")
    assert code == 200 and as_json(body)["isInit"] is False, f"a fresh Audiobookshelf's status: {code} {body}"
    # Its login page, the one the sign-in comes back to, followed as a browser follows it: a web
    # client may move it by a slash.
    code = node1.succeed(f"curl -sS -L --max-redirs 3 -o /dev/null -w '%{{http_code}}' -H 'Host: {ABS}' http://{VIP}/audiobookshelf/login")
    assert code == "200", f"its login page without a session answered {code}"

    # (3) Open: refused to a stranger, and for the session made ready and sent to where its
    # server starts the sign-in.
    code, _, _ = through_proxy("/open/audiobookshelf", host="briard.local")
    assert code == 401 and as_json(through_proxy("/status")[2])["isInit"] is False, f"a stranger's open answered {code}, or made a user"
    code, hd, body = through_proxy("/open/audiobookshelf", session, host="briard.local")
    opened = urllib.parse.urlparse(header(hd, "Location"))
    assert code == 303 and (opened.scheme, opened.netloc, opened.path, opened.query) == ("http", ABS, "/audiobookshelf/auth/openid", "callback=/audiobookshelf/login"), f"open = {code} {hd} {body}"
    status = as_json(through_proxy("/status")[2])
    assert status["isInit"] is True and sorted(status["authMethods"]) == ["local", "openid"], f"after the open: {status}"
    assert status["authFormData"]["authOpenIDAutoLaunch"] is False and status["authFormData"]["authOpenIDButtonText"] == "Sign in with OpenID", status["authFormData"]

    def sign_in():
        """The sign-in a browser makes from where the open sent it, by the dashboard's
        session: (the access token it lands with, the account it is)."""
        code, hd, body = through_proxy(opened.path + "?" + opened.query)
        assert code == 302, f"the sign-in did not start: {code} {body}"
        at = urllib.parse.urlparse(header(hd, "Location"))
        assert at.scheme == "http" and at.netloc == "briard.local" and at.path == "/oidc/audiobookshelf/authorize", f"sent to authorize at {at.geturl()}"
        own = cookies(hd)
        assert "connect.sid=" in own and "auth_cb=" in own, f"the sign-in's start set {own!r}"
        # A stranger at authorize: the refusal, and no code.
        code, hd2, _ = through_proxy(at.path + "?" + at.query, host="briard.local")
        assert code == 401 and "location:" not in hd2.lower(), f"a stranger at authorize: {code} {hd2}"
        code, hd2, body = through_proxy(at.path + "?" + at.query, session, host="briard.local")
        assert code == 302, f"authorize answered {code}: {body}"
        back = urllib.parse.urlparse(header(hd2, "Location"))
        assert back.netloc == ABS and back.path == "/auth/openid/callback", f"the code was sent to {back.geturl()}"
        code, hd3, body = through_proxy(back.path + "?" + back.query, own)
        assert code == 302, f"the callback answered {code}: {body}"
        landed = urllib.parse.urlparse(header(hd3, "Location"))
        got = urllib.parse.parse_qs(landed.query)
        assert landed.path == "/audiobookshelf/login" and "accessToken" in got, f"the sign-in ended at {landed.geturl()}"
        token = got["accessToken"][0]
        me = as_json(through_proxy("/api/me", extra=f"-H 'Authorization: Bearer {token}'")[2])
        return token, me

    # (4) The whole sign-in.
    token, me = sign_in()
    assert me["username"] == "kostas" and me["type"] == "root", f"signed in as {me.get('username')} ({me.get('type')}), want kostas, its root"

    # (3) What the open made, read as that admin: a library over each folder, and the folders there.
    libs = as_json(through_proxy("/api/libraries", extra=f"-H 'Authorization: Bearer {token}'")[2])["libraries"]
    assert sorted((l["name"], l["mediaType"], l["folders"][0]["fullPath"]) for l in libs) == [("Audiobooks", "book", "/audiobooks"), ("Podcasts", "podcast", "/podcasts")], f"libraries: {libs}"
    node1.succeed(f"podman exec {CTR} sh -c 'test -d /audiobooks && test -d /podcasts && test -f /config/absdatabase.sqlite'")

    # (5) The phone's password, as "On your phone" shows it: the address, the admin's username and
    # three words, kept beside its database and the same at the next press.
    press = lambda: through_proxy("/phone/audiobookshelf", session, "-X POST -H 'HX-Request: true'", host="briard.local")
    code, _, body = press()
    shown = re.findall(r'<p class="key"[^>]*>([^<]*)</p>', body)
    assert code == 200 and len(shown) == 3 and shown[:2] == ["http://" + ABS, "kostas"], f"On your phone answered {code}: {body}"
    words = shown[2]
    assert re.fullmatch(r"[a-z-]+ [a-z-]+ [a-z-]+", words), f"the password is not three words: {words!r}"
    assert re.findall(r'<p class="key"[^>]*>([^<]*)</p>', press()[2]) == shown, "a second press showed something else"
    assert node1.succeed(f"podman exec {CTR} cat /config/briard-phone") == words, "the words are not kept beside its database"
    login = lambda pw: through_proxy("/login", extra="-X POST -H 'Content-Type: application/json' --data " + shlex.quote(json.dumps({"username": "kostas", "password": pw})))
    code, _, body = login(words)
    assert code == 200 and as_json(body)["user"]["username"] == "kostas", f"the kept words did not sign in: {code} {body}"
    code, _, _ = login("wrong words here")
    assert code == 401, f"a wrong password answered {code}"

    # (6) A rename inside it: the next sign-in still lands on that account, under its new name.
    code, _, body = through_proxy("/api/users/" + me["id"], extra=f"-X PATCH -H 'Authorization: Bearer {token}' -H 'Content-Type: application/json' --data " + shlex.quote(json.dumps({"username": "renamed"})))
    assert code == 200, f"the rename answered {code}: {body}"
    _, me2 = sign_in()
    assert me2["id"] == me["id"] and me2["username"] == "renamed", f"after a rename, signed in as {me2.get('username')} ({me2.get('id')})"

    # (7) A phone. The casa name with its certificate, and two devices of the household by address.
    node1.succeed("mkdir -p /var/lib/briard/tls && cp ${casaCert}/fullchain.pem ${casaCert}/key.pem /var/lib/briard/tls/")
    node1.succeed("printf %s " + shlex.quote(json.dumps({"state": "registered", "name": CASA, "certUntil": "2099-01-01T00:00:00Z", "resolves": "yes"})) + " > /run/briard/dashboard/casa.json")
    for addr in (PHONE, OTHER):
        node1.succeed(f"ip addr add {addr}/32 dev lo")

    def secure(host, path, source="", cookie="", extra=""):
        """One request over https on the casa name, from an address: (status, headers, body)."""
        c = f"-H 'Cookie: {cookie}'" if cookie else ""
        s = f"--interface {source}" if source else ""
        out = node1.succeed(f"curl -sS -D /tmp/h -o /tmp/b --resolve {host}:443:{VIP} --cacert /var/lib/briard/tls/fullchain.pem {s} {c} {extra} {shlex.quote('https://' + host + path)}; cat /tmp/h; echo ===; cat /tmp/b")
        headers, _, body = out.partition("===\n")
        return int(headers.splitlines()[0].split()[1]), headers, body

    node1.wait_until_succeeds(f"curl -fsS -o /dev/null --resolve {ABS_CASA}:443:{VIP} --cacert /var/lib/briard/tls/fullchain.pem https://{ABS_CASA}/status", timeout=60)

    def open_code():
        """The QR code "On your phone" draws, read from its picture and opened from the phone."""
        code, _, body = secure(CASA, "/phone/audiobookshelf", cookie=session, extra="-X POST -H 'HX-Request: true'")
        shown = re.findall(r'<p class="key"[^>]*>([^<]*)</p>', body)
        assert code == 200 and shown == ["https://" + ABS_CASA], f"On your phone over https = {code} {shown}: {body}"
        png = re.findall(r'data:image/png;base64,([^"]+)"', body)[0].replace("&#43;", "+")
        node1.succeed(f"echo {png} | base64 -d > /tmp/qr.png")
        page = node1.succeed("zbarimg -q --raw /tmp/qr.png").strip()
        assert page.startswith(f"https://{CASA}/copy/"), page
        code, _, body = secure(CASA, page.removeprefix(f"https://{CASA}"), PHONE)
        assert code == 200 and "Sign in there with OpenID" in body, f"the phone's page = {code}: {body}"

    def phone_sign_in(app, refused=()):
        """The sign-in a phone's app makes, to be handed back at `app`: the account it is, or None
        when authorize refuses it. `refused` are the addresses it must refuse first."""
        verifier = "v" * 64
        challenge = base64.urlsafe_b64encode(hashlib.sha256(verifier.encode()).digest()).decode().rstrip("=")
        ask = urllib.parse.urlencode({"response_type": "code", "redirect_uri": app, "code_challenge": challenge, "code_challenge_method": "S256", "state": "of-the-app", "client_id": "Audiobookshelf-App"})
        code, hd, body = secure(ABS_CASA, "/auth/openid?" + ask, PHONE)
        assert code == 302, f"Audiobookshelf started no sign-in for {app}: {code} {body}"
        at, own = urllib.parse.urlparse(header(hd, "Location")), cookies(hd)
        assert at.scheme == "https" and at.netloc == CASA and at.path == "/oidc/audiobookshelf/authorize", f"sent to authorize at {at.geturl()}"
        for addr in refused:
            code, hd, _ = secure(CASA, at.path + "?" + at.query, addr)
            assert code == 401 and "location:" not in hd.lower(), f"authorize from {addr} = {code} {hd}"
        code, hd, _ = secure(CASA, at.path + "?" + at.query, PHONE)
        if code == 401:
            return None
        back = urllib.parse.urlparse(header(hd, "Location"))
        assert code == 302 and back.netloc == ABS_CASA and back.path == "/auth/openid/mobile-redirect", f"authorize = {code} {hd}"
        code, hd, body = secure(ABS_CASA, back.path + "?" + back.query, PHONE)
        assert code == 302 and header(hd, "Location").startswith(app + "?"), f"handed back = {code} {hd} {body}"
        got = urllib.parse.parse_qs(urllib.parse.urlparse(header(hd, "Location")).query)
        ask = urllib.parse.urlencode({"state": got["state"][0], "code": got["code"][0], "code_verifier": verifier})
        code, _, body = secure(ABS_CASA, "/auth/openid/callback?" + ask, PHONE, cookie=own)
        assert code == 200, f"the app's code was refused: {code} {body}"
        return as_json(body)["user"]["id"]

    for app in ("audiobookshelf://oauth", "audiobooth://oauth"):
        open_code()
        assert phone_sign_in(app, refused=[OTHER]) == me["id"], f"{app} is another user"
        assert phone_sign_in(app) is None, f"one code signed {app} in twice"
  '';
}
