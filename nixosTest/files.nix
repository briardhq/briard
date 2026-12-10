# Files: the household's window onto every app's directories, as a catalogued app.
#
# What this catches, none of which a unit test can see, each being a property of the kernel,
# podman or the real app rather than of our code:
#
#   1. the view reaches the running container: the guest agent binds an app's directories under
#      /run/briard/files-view after Files started, and slave propagation carries them in;
#   2. the tiers keep their modes: data is the household's to edit, files and its Versions
#      read-only -- refused by the kernel, through the real app -- and unversioned is not shown,
#      a folder of it that an earlier agent bound taken away by the next converge;
#   3. a restore underneath is seen at once, without Files restarting: the area is swapped as a
#      restore swaps it, converge binds the new one, and Files reads the restored copy (a stale
#      bind is where an edit would otherwise vanish);
#   4. a version appears under its absolute name;
#   5. the household gets in with the dashboard session and nothing else, from the other machine
#      through the reverse proxy: a stranger is sent to the dashboard, a trusted browser is signed
#      in with no login of the app's own, and a forged token is refused at the pod and the proxy;
#   6. the view lets go of the volume when the chain stops.
#   7. where this version of Files runs the drive, the same view is a share on the address the
#      household's machines reach: nobody is admitted before the host hands its password over,
#      the account the agent then writes admits a real client and nothing else does, a write
#      lands on the volume as Files' own do, a read-only tier refuses one, and the restored copy
#      is what the share reads.
#   8. owners in the files tier: what the drive and Files make there is open (a file 0666, a
#      folder 0777), as the app's folder is, so a container of the app running as uid 1000
#      changes it and writes beside it, and Files and the drive change what that container made.
#      Navidrome is the app, its library a files-tier folder the household fills.
#
# node2 is the household's other machine: every browser request is made from it, to the VIP.
{ pkgs, guestModule, fixture, filesFixture, navidromeFixture }:

let
  h = import ./lib.nix { inherit pkgs guestModule; };
  node = h.mkNode {
    fixtures = [ fixture filesFixture navidromeFixture ];
    resource = h.mkResource [
      { name = "node1"; id = 0; }
      { name = "node2"; id = 1; }
    ];
  };
  # The household's other machine reads the drive with Samba's own client.
  withClient = {
    imports = [ node ];
    environment.systemPackages = [ pkgs.samba ];
    # Three apps on the primary: room for Navidrome beside Files and the dummy.
    virtualisation.memorySize = 1536;
  };
in
pkgs.testers.runNixOSTest {
  name = "files";

  nodes = {
    node1 = withClient;
    node2 = withClient;
  };

  testScript = ''
    ${h.fixtureHelpers}
    import json, shlex, urllib.parse
    VIP = "192.168.1.100"
    VIEW = "/run/briard/files-view"

    start_all()
    for m in [node1, node2]:
        m.wait_for_unit("multi-user.target")
        m.wait_for_unit("briard-test-fixture-install.service", timeout=600)
        name_the_flock(m)
        m.succeed("modprobe drbd")
        m.succeed("briard-test-storage --seed" if m == node1 else "briard-test-storage")
    node1.wait_until_succeeds("test $(drbdadm cstate r0 | grep -c Connected) -ge 1")
    for m in [node1, node2]:
        m.succeed("systemctl start drbd-reactor.service")

    def role(m):
        return m.execute("drbdadm role r0")[1].strip()

    node1.wait_until_succeeds(f"curl -fsS http://{VIP}/healthz", timeout=300)
    primary = next(m for m in [node1, node2] if role(m) == "Primary")
    browser = node2 if primary == node1 else node1

    # The other app first, so its areas exist, then Files -- the order a household's would be.
    install_fixture(primary, app="dummy")
    install_fixture(primary, app="files")
    for unit in fixture_units(primary, app="files"):
        primary.wait_for_unit(unit, timeout=300)
    table = json.loads(primary.succeed("cat /run/briard/routes.json"))
    files_route = next(a for a in table["apps"] if a["name"] == "files")
    pod = files_route["address"]
    assert files_route.get("gate") == "/run/briard/files/gate.key", f"Files is not gated: {files_route}"
    primary.wait_until_succeeds(f"curl -fsS http://{pod}/health", timeout=180)
    files_started = primary.succeed("systemctl show -p ActiveEnterTimestampMonotonic briard-files-app.service").strip()

    # (1)+(2) The view, as the container sees it: a folder per app, its manifest's directories in
    # it, each tier in its mode -- read from inside the running container, where the claim lives.
    primary.succeed("echo hello > /var/lib/briard/data/dummy/app/hello.txt")
    primary.succeed("echo kept > /var/lib/briard/unversioned/dummy/keep/kept.txt")
    primary.succeed("echo media > /var/lib/briard/files/dummy/media/song.txt")
    primary.wait_until_succeeds("podman exec briard-files-app cat /srv/Dummy/app/hello.txt | grep -qx hello", timeout=60)
    listing = primary.succeed("podman exec briard-files-app ls -1 /srv/Dummy").split()
    assert sorted(listing) == ["app", "media"], f"the view of Dummy is {listing}, want its data and files directories, no unversioned and no cache"
    # A node updated from an agent that showed unversioned: its folder bound as that agent bound
    # it, seen in the running container, and gone from there after the converge an update runs.
    primary.succeed(f"mkdir -p {VIEW}/Dummy/keep && mount -o bind /var/lib/briard/unversioned/dummy/keep {VIEW}/Dummy/keep")
    primary.wait_until_succeeds("podman exec briard-files-app cat /srv/Dummy/keep/kept.txt | grep -qx kept", timeout=60)
    primary.succeed("briard-guest-agent --converge")
    primary.fail(f"grep -q ' {VIEW}/Dummy/keep ' /proc/self/mountinfo")
    listing = primary.succeed("podman exec briard-files-app ls -1 /srv/Dummy").split()
    assert sorted(listing) == ["app", "media"], f"after the converge the view of Dummy is {listing}"
    primary.succeed("podman exec briard-files-app touch /srv/Dummy/app/written-by-files")
    primary.succeed("test -e /var/lib/briard/data/dummy/app/written-by-files")
    primary.fail("podman exec briard-files-app touch /srv/Dummy/media/written-by-files")
    top = primary.succeed("podman exec briard-files-app ls -1 /srv").split()
    assert top == ["Dummy"], f"the view's top is {top}; Files shows every app but itself"

    # (5) The way in, from the other machine. A browser with no session for Files' name is sent to
    # the dashboard to open it, and nothing reaches the app.
    files_host = "briard-files.local"
    def curl(host, path, cookie="", extra=""):
        c = f"-H 'Cookie: {cookie}'" if cookie else ""
        return browser.succeed(f"curl -sS -D - -o /tmp/body -H 'Host: {host}' {c} {extra} {shlex.quote('http://' + VIP + path)}")
    def status(headers):
        return int(headers.splitlines()[0].split()[1])
    def header(headers, name):
        return next(l.split(":", 1)[1].strip() for l in headers.splitlines() if l.lower().startswith(name.lower() + ":"))
    hd = curl(files_host, "/files/Dummy")
    assert status(hd) == 303 and header(hd, "Location").startswith("http://briard.local/open/files?"), hd
    # A token the browser brings is not a way in either: the reverse proxy sends it to the
    # dashboard too.
    hd = curl(files_host, "/api/resources?source=Apps&path=/", extra="-H 'X-JWT-Assertion: eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiJob3VzZWhvbGQifQ.forged'")
    assert status(hd) == 303, hd
    # And at the pod itself, around the reverse proxy: no token is 401, a token not signed with
    # the key 403.
    assert primary.succeed(f"curl -s -o /dev/null -w '%{{http_code}}' http://{pod}/api/resources?source=Apps&path=/").strip() == "401"
    forged = "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiJob3VzZWhvbGQiLCJleHAiOjQxMDI0NDQ4MDB9.c2lnbmVkLWJ5LW5vYm9keQ"
    assert primary.succeed(f"curl -s -o /dev/null -w '%{{http_code}}' -H 'X-JWT-Assertion: {forged}' http://{pod}/api/resources?source=Apps&path=/").strip() == "403"

    # The dashboard's session, as `briard open` leaves one: the host's one-time code, redeemed.
    code0 = "c0ffee" * 10 + "0123"
    issued = primary.succeed("date -u +%Y-%m-%dT%H:%M:%SZ").strip()
    handoff = json.dumps({"code": code0, "name": "Kostas", "username": "kostas", "language": "en", "issued": issued})
    primary.succeed("mkdir -p -m 0700 /run/briard/dashboard")
    primary.succeed(f"printf %s {shlex.quote(handoff)} > /run/briard/dashboard/handoff.json && chmod 0600 /run/briard/dashboard/handoff.json")
    hd = curl("briard.local", f"/?code={code0}")
    session = header(hd, "Set-Cookie").split(";")[0]
    assert session.startswith("briard_session="), hd
    # The card opens it; opening sends the browser to Files' name with a one-time code ...
    browser.wait_until_succeeds(f"curl -fsS -H 'Host: briard.local' -H 'Cookie: {session}' http://{VIP}/apps | grep -q 'href=\"/open/files\"'", timeout=60)
    hd = curl("briard.local", "/open/files", session)
    loc = urllib.parse.urlparse(header(hd, "Location"))
    assert status(hd) == 303 and loc.netloc == files_host and "briard_hop=" in loc.query, hd
    # ... which becomes Files' own cookie, the device's same token ...
    hd = curl(files_host, loc.path + "?" + loc.query)
    files_cookie = header(hd, "Set-Cookie").split(";")[0]
    assert status(hd) == 303 and files_cookie == session, f"{hd}\nwant the dashboard's own token, {session}"
    # ... and the user is in, as themselves, with no login of the app's own.
    hd = curl(files_host, "/api/resources?source=Apps&path=/", files_cookie)
    assert status(hd) == 200, hd
    folders = [f["name"] for f in json.loads(browser.succeed("cat /tmp/body")).get("folders", [])]
    assert folders == ["Dummy"], f"Files shows {folders}"
    hd = curl(files_host, "/api/users?username=self", files_cookie)
    me = json.loads(browser.succeed("cat /tmp/body"))
    # Under the record's username, an account Files made at this sign-in, an admin by the group
    # the reverse proxy signs.
    assert me["username"] == "kostas" and me["permissions"]["admin"], me

    # (2) Through the app: an edit to the data lands on the volume; one to the files tier is refused.
    hd = curl(files_host, "/api/resources?source=Apps&path=/Dummy/app/hello.txt&override=true", files_cookie, "-X POST --data-binary edited")
    assert status(hd) == 200, hd
    primary.succeed("grep -qx edited /var/lib/briard/data/dummy/app/hello.txt")
    hd = curl(files_host, "/api/resources?source=Apps&path=/Dummy/media/song.txt&override=true", files_cookie, "-X POST --data-binary nope")
    assert status(hd) != 200, hd
    primary.succeed("grep -qx media /var/lib/briard/files/dummy/media/song.txt")

    # (3) A restore underneath, the way the product swaps an area: the restore point snapshotted
    # into place beside the live one, the live one deleted, the copy renamed over it -- then the
    # converge every restore ends with. Files reads the restored copy, and was never restarted.
    primary.succeed("mkdir -p /var/lib/briard/data/.snapshots")
    primary.succeed("btrfs subvolume snapshot -r /var/lib/briard/data/dummy /var/lib/briard/data/.snapshots/dummy-test-point")
    hd = curl(files_host, "/api/resources?source=Apps&path=/Dummy/app/hello.txt&override=true", files_cookie, "-X POST --data-binary after")
    assert status(hd) == 200, hd
    primary.succeed("btrfs subvolume snapshot /var/lib/briard/data/.snapshots/dummy-test-point /var/lib/briard/data/dummy.restoring")
    primary.succeed("btrfs subvolume delete /var/lib/briard/data/dummy && mv /var/lib/briard/data/dummy.restoring /var/lib/briard/data/dummy")
    primary.succeed("briard-guest-agent --converge")
    hd = curl(files_host, "/api/raw?source=Apps&file=/Dummy/app/hello.txt", files_cookie)
    got = browser.succeed("cat /tmp/body").strip()
    assert status(hd) == 200 and got == "edited", f"Files reads {got!r} after the restore, want the restored 'edited'"
    assert primary.succeed("systemctl show -p ActiveEnterTimestampMonotonic briard-files-app.service").strip() == files_started, \
        "Files was restarted to see the restore"

    # (4) A version, under the name a person reads: the member as the clock takes it, read-only.
    primary.succeed("mkdir -p /var/lib/briard/files/.snapshots")
    primary.succeed("btrfs subvolume snapshot -r /var/lib/briard/files/dummy /var/lib/briard/files/.snapshots/dummy-clock-20261105T130000Z")
    primary.succeed("briard-guest-agent --converge")
    name = primary.succeed("date -d 2026-11-05T13:00:00Z '+%Y-%m-%d %a %H.%M'").strip()
    primary.succeed(f"podman exec briard-files-app cat {shlex.quote('/srv/Dummy/Versions/' + name + '/media/song.txt')} | grep -qx media")
    primary.fail(f"podman exec briard-files-app touch {shlex.quote('/srv/Dummy/Versions/' + name + '/media/x')}")

    # (7) The drive, in a version of Files that runs one: the view as a share, on the address the
    # other machine reaches. The password is drawn here, as a host draws its own.
    drive = "briard-files-samba.service" in fixture_units(primary, app="files")
    if drive:
        pw = primary.succeed("head -c 24 /dev/urandom | base64 | tr -d '/+='").strip()
        def smb(cmd, password=None, proto="SMB3"):
            who = f"-U host%{password}" if password else "-N"
            return f"smbclient //{VIP}/Briard {who} -m {proto} -c {shlex.quote(cmd)} 2>&1"
        browser.wait_until_succeeds(f"timeout 5 bash -c '</dev/tcp/{VIP}/445'", timeout=120)
        # Before the host hands its password over there is no account, and nobody gets in.
        out = browser.fail(smb("ls", pw))
        assert "NT_STATUS_LOGON_FAILURE" in out, out
        # The account as the agent writes it admits a real client, with no restart of Samba.
        samba_started = primary.succeed("systemctl show -p ActiveEnterTimestampMonotonic briard-files-samba.service").strip()
        primary.succeed(f"briard-guest-agent --harness-drive-account {pw}")
        assert primary.succeed("stat -c %a /run/briard/files-drive/smbpasswd").strip() == "600"
        out = browser.succeed(smb("ls", pw))
        assert "Dummy" in out, f"the share's top is:\n{out}"
        # It reads what (3) restored, through a view bound after it started.
        browser.succeed(smb("get Dummy/app/hello.txt /tmp/hello.txt", pw))
        got = browser.succeed("cat /tmp/hello.txt").strip()
        assert got == "edited", f"the drive reads {got!r}, want the restored 'edited'"
        # A write lands on the volume as Files' own do; the read-only tier takes none.
        browser.succeed("echo from-the-drive > /tmp/up.txt")
        browser.succeed(smb("put /tmp/up.txt Dummy/app/from-the-drive.txt", pw))
        primary.succeed("grep -qx from-the-drive /var/lib/briard/data/dummy/app/from-the-drive.txt")
        mode = primary.succeed("stat -c '%U %a' /var/lib/briard/data/dummy/app/from-the-drive.txt").strip()
        assert mode == "root 666", f"a file written through the drive is {mode}"
        print(browser.execute(smb("put /tmp/up.txt Dummy/media/from-the-drive.txt", pw))[1])
        primary.fail("test -e /var/lib/briard/files/dummy/media/from-the-drive.txt")
        # Nothing else is a way in: another password, no password, a protocol below SMB 3.
        out = browser.fail(smb("ls", pw + "x"))
        assert "NT_STATUS_LOGON_FAILURE" in out, out
        for refused in [smb("ls"), smb("ls", pw, proto="SMB2_10")]:
            out = browser.fail(refused)
            print(out)
            assert "NT_STATUS_" in out, f"not refused by the server:\n{out}"
        assert primary.succeed("systemctl show -p ActiveEnterTimestampMonotonic briard-files-samba.service").strip() == samba_started, \
            "Samba was restarted to take the account"

    # (8) Owners in the files tier. The app's folder is made open, and so is what Files and the
    # drive make in it; a container of the app running as uid 1000 changes each and writes beside
    # it, and Files and the drive change what that container made. Navidrome's library is a
    # files-tier folder the household fills, at /music in its container.
    install_fixture(primary, app="navidrome")
    for unit in fixture_units(primary, app="navidrome"):
        primary.wait_for_unit(unit, timeout=300)
    music = "/var/lib/briard/files/navidrome/music"
    # PRECOND: made open by the rig's install, as the product's is (agent-install-undo).
    assert primary.succeed(f"stat -c '%U %a' {music}").strip() == "root 777", "the app's files-tier folder is not open"
    primary.wait_until_succeeds("podman exec briard-files-app test -d /srv/Navidrome/music", timeout=60)
    hd = curl(files_host, "/api/resources?source=Apps&path=/Navidrome/music/from-files.txt", files_cookie, "-X POST --data-binary from-files")
    assert status(hd) == 200, hd
    hd = curl(files_host, "/api/resources?source=Apps&path=/Navidrome/music/folder-from-files&isDir=true", files_cookie, "-X POST")
    assert status(hd) == 200, hd
    made = ["from-files.txt", "folder-from-files"]
    if drive:
        browser.succeed(smb("put /tmp/up.txt Navidrome/music/from-the-drive.txt; mkdir Navidrome/music/folder-from-the-drive", pw))
        made += ["from-the-drive.txt", "folder-from-the-drive"]
    for f in made:
        mode = primary.succeed(f"stat -c '%U %a' {music}/{f}").strip()
        want = "root 777" if f.startswith("folder-") else "root 666"
        assert mode == want, f"{f} was made {mode}, want {want}"

    def as_1000(cmd):
        return primary.succeed(f"podman exec --user 1000 briard-navidrome-app sh -c {shlex.quote(cmd)}")
    for f in made:
        as_1000(f"touch /music/{f}/by-1000" if f.startswith("folder-") else f"echo by-1000 >> /music/{f}")
    as_1000("echo by-1000 > /music/from-a-container.txt")
    assert primary.succeed(f"stat -c %u {music}/from-a-container.txt").strip() == "1000"

    # The reverse: Files and the drive write over what the container made.
    hd = curl(files_host, "/api/resources?source=Apps&path=/Navidrome/music/from-a-container.txt&override=true", files_cookie, "-X POST --data-binary edited-in-files")
    assert status(hd) == 200, hd
    primary.succeed(f"grep -qx edited-in-files {music}/from-a-container.txt")
    if drive:
        browser.succeed(smb("put /tmp/up.txt Navidrome/music/from-a-container.txt", pw))
        primary.succeed(f"grep -qx from-the-drive {music}/from-a-container.txt")
    print(f"### 8 open in the files tier: {made} changed by uid 1000, and its file by Files and the drive")

    # (6) The chain stops, and the view lets go: no bind under the view holds the volume.
    primary.succeed("systemctl stop briard-apps.service")
    primary.fail(f"grep -q ' {VIEW}/' /proc/self/mountinfo")
  '';
}
