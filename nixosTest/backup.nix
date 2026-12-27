# The nightly backup, end to end on one node: the guest's own backup reads a real ring member off
# the replicated volume and writes it, through the real store, into a folder a person owns.
#
# The parts are unit-tested (the guest's command lines against a fake executor, the store against
# the real restic client, in a Go test). Only a real node can say that a read-only btrfs member
# bind-mounts at its stable path; the snapshot holds the data beside its manifest and the volume's
# facts, with HA's own tarballs out; a root process leaves every file the folder's owner's; the
# folder opens on its own as a standard repository; the second night adds only what changed and
# restores it; an earlier household's nights in the repository survive this one's retention; a
# night comes back as a read-only ring member holding its data, labelled with its manifest, which
# the host's restore puts back exactly as any member; a folder under another key is named as such
# rather than written, and is ours to write once that key has added ours; and the household's
# files go in as a snapshot of their own, tagged and on their own path, which a "latest" app
# restore passes over and the next night builds on.
#
# Agent-less, as every lib.nix mkNode rig is: `briard-guest-agent --harness-backup` runs the
# backup in line (the product starts it in the background through the host's verb), and `backup-store` serves
# agent/host's store on loopback with no agent around it. The 02:00 schedule, the key's rules and
# the host's facts are unit-tested.
{ pkgs, guestModule, fixture }:

let
  h = import ./lib.nix { inherit pkgs guestModule; };
  store = pkgs.callPackage ./backup-store-pkg.nix { };
  node = h.mkNode {
    fixtures = [ fixture ];
    resource = h.mkResource [ { name = "node1"; id = 0; } ];
  };
  live = "/var/lib/briard/data/${fixture.name}/${fixture.dataDir}";
  folder = "/home/ana/Briard Backup";
  folder2 = "/home/ana/Earlier Backup";
  url = "http://127.0.0.1:7791/";
in
pkgs.testers.runNixOSTest {
  name = "backup";

  nodes.node1 =
    { ... }:
    {
      imports = [ node ];
      environment.systemPackages = [ pkgs.restic store pkgs.jq ];
      users.users.ana = { isNormalUser = true; };
    };

  skipTypeCheck = true;

  testScript = ''
    ${h.fixtureHelpers}
    import json
    import time

    node1.start()
    node1.wait_for_unit("multi-user.target")
    node1.wait_for_unit("briard-test-fixture-install.service", timeout=600)
    node1.succeed("modprobe drbd")
    node1.succeed("briard-test-storage --seed")
    name_the_flock(node1)
    node1.succeed("systemctl start drbd-reactor.service")
    node1.wait_until_succeeds("drbdadm role r0 | grep -q Primary", timeout=60)
    node1.wait_until_succeeds("systemctl is-active briard-primary-storage.service", timeout=120)
    # The mount minted the key before anything asked for it: the page only reads it, from here.
    minted = node1.succeed("cat /var/lib/briard/.backup-key").strip()
    assert minted, "the mount minted no key"
    install_fixture(node1)

    # The person's folder, made as them -- what the installer does -- and the store serving it.
    node1.succeed("su ana -c 'mkdir -p \"${folder}\"'")
    node1.succeed("systemd-run --unit=backup-store backup-store '${folder}' 127.0.0.1 127.0.0.1")
    node1.wait_for_open_port(7791)

    def sample(payload):
        # What the app wrote, and a member of the ring taken after it.
        node1.succeed(f"echo {payload} > ${live}/payload.txt")
        # A member's name carries its second, and two in one second are unordered. The app's start
        # took one an instant ago, empty; the product's clock never lands beside it (it waits an
        # hour from the newest member), but this in-line take can, and the backup would then read
        # "the newest member" off the alphabet. A full second later is a later second.
        time.sleep(1)
        node1.succeed("briard-guest-agent --harness-clock=${fixture.name}")

    def backup(ok=True):
        out = node1.succeed("briard-guest-agent --harness-backup=${url} 2>/tmp/backup.log")
        print(node1.succeed("tail -5 /tmp/backup.log"))
        rep = json.loads(out.strip().splitlines()[-1])
        print(f"backup: {rep}")
        if not ok:
            return rep
        assert rep.get("snapshot") and not rep.get("error"), f"the backup did not complete: {rep}"
        assert rep.get("apps") == ["${fixture.name}"], f"backed up {rep.get('apps')}"
        return rep

    def plain(cmd, repo="'${folder}'"):
        # The exit guarantee: the folder opens with nothing but restic and the key the volume
        # holds, which the dashboard shows the household.
        return node1.succeed(f"RESTIC_PASSWORD=\"$(cat /var/lib/briard/.backup-key)\" restic --no-cache -r {repo} {cmd}")

    # ---- the first night ----
    # Weight, so the sizes below mean something: 4 MiB of app data (random: no compression or
    # dedup) and 8 MiB of tarball in its unversioned area, where Home Assistant keeps its own
    # backups -- never in a member, so never in the backup.
    node1.succeed("head -c 4M /dev/urandom > ${live}/big.bin")
    unversioned = "/var/lib/briard/unversioned/${fixture.name}"
    node1.succeed(f"mkdir -p $(dirname {unversioned}) && btrfs subvolume create {unversioned} && mkdir {unversioned}/backups")
    node1.succeed(f"head -c 8M /dev/urandom > {unversioned}/backups/ha.tar")
    sample("first")
    first = backup()
    # The run used the key the mount minted, which is for the household alone.
    assert node1.succeed("cat /var/lib/briard/.backup-key").strip() == minted, "the run minted a second key"
    assert node1.succeed("stat -c %a /var/lib/briard/.backup-key").strip() == "600", "the key is not 0600"
    # Between the two: the app's data went in, and the tarball did not.
    assert 4 << 20 < first["bytesAdded"] < 8 << 20, f"the first night added {first['bytesAdded']} bytes"

    files = plain("ls latest").split()
    for want in [
        "/run/briard/backup/data/${fixture.name}/${fixture.dataDir}/payload.txt",
        "/run/briard/backup/briard/members/${fixture.name}.json",
        "/run/briard/backup/briard/volume/.apps/${fixture.name}.json",
    ]:
        assert want in files, f"{want} is not in the snapshot: {files}"
    assert not any("ha.tar" in f or "unversioned" in f for f in files), "an app's unversioned area was backed up"
    assert not any("backup-key" in f for f in files), "the key went into the repository it opens"
    side = json.loads(plain("dump latest /run/briard/backup/briard/members/${fixture.name}.json"))
    assert side.get("manifest"), f"the member's sidecar carries no manifest: {side}"

    # A root process wrote all of it; the person owns all of it.
    strangers = node1.succeed("find '${folder}' ! -user ana -o ! -group users").strip()
    assert strangers == "", f"files the folder's owner does not own:\n{strangers}"
    assert int(node1.succeed("find '${folder}' -type f | wc -l")) > 0, "the folder is empty"
    # Whoever finds the folder is told what it is and how to restore it; the README beside the
    # repository did not stop plain restic opening it (the `ls` and `dump` above).
    node1.succeed("grep -q 'restic -r' '${folder}/README.txt'")

    # Nothing of the run is left behind: no mount, no copies (the host's secrets ride those), no password.
    node1.fail("findmnt /run/briard/backup/data/${fixture.name}")
    node1.fail("test -e /run/briard/backup/briard")
    node1.fail("test -e /run/briard/backup.password")

    # ---- the second night: only what changed, and it restores ----
    sample("second")
    second = backup()
    # The stable path is what lets restic find last night's snapshot as the parent: the 4 MiB is
    # neither re-read as new nor re-sent.
    assert second["bytesAdded"] < 1 << 20, f"the second night re-sent the unchanged data: {first} then {second}"
    assert len(json.loads(plain("snapshots --json"))) == 2, "two nights, not two snapshots"
    plain("restore latest --target /tmp/restored")
    got = node1.succeed("cat /tmp/restored/run/briard/backup/data/${fixture.name}/${fixture.dataDir}/payload.txt").strip()
    assert got == "second", f"restored {got!r}, want the second night's"
    plain("check --read-data")

    # ---- an earlier household's nights are not this one's to prune ----
    # Three snapshots under another group, as a previous install of this folder would leave them,
    # then one more night here: the policy keeps its nights of our group only and touches
    # nothing of theirs.
    for n in range(3):
        node1.succeed(f"echo earlier-{n} > /tmp/earlier.txt")
        plain("backup --host earlier-house /tmp/earlier.txt", repo="rest:${url}")
    sample("third")
    backup()
    groups = {s["hostname"] for s in json.loads(plain("snapshots --json"))}
    assert groups == {"briard", "earlier-house"}, f"groups {groups}"
    earlier = json.loads(plain("snapshots --host earlier-house --json"))
    assert len(earlier) == 3, f"the earlier household kept {len(earlier)} of its 3 nights"
    ours = json.loads(plain("snapshots --host briard --json"))
    assert len(ours) == 2, f"our group holds {len(ours)}, want 2: three nights on one day, the policy applied to us"

    # ---- a night comes back as a ring member ----
    # The first night, by id (the next the retention would prune, so a stale id must still name
    # it while it is there): a read-only subvolume in the ring with that night's payload and the
    # sidecar naming its manifest, beside the members the ring took itself.
    member = node1.succeed(f"briard-guest-agent --harness-backup-restore=${url} -app ${fixture.name} -snapshot {first['snapshot']}").strip()
    assert member.startswith("/var/lib/briard/data/.snapshots/${fixture.name}-from-backup-"), f"member {member}"
    got = node1.succeed(f"cat {member}/${fixture.dataDir}/payload.txt").strip()
    assert got == "first", f"the member holds {got!r}, want the first night's"
    node1.succeed(f"btrfs subvolume show {member} | grep -q 'readonly'")
    node1.fail(f"touch {member}/x")
    side = json.loads(node1.succeed(f"cat {member}.json"))
    assert side["trigger"] == "from-backup" and side["app"] == "${fixture.name}" and side["manifest"], f"sidecar {side}"
    assert not side.get("pending"), "a member from the backup is pending nothing"
    # The night that is not there is a refusal, and the ring is as it was.
    before = node1.succeed("ls /var/lib/briard/data/.snapshots").split()
    node1.fail(f"briard-guest-agent --harness-backup-restore=${url} -app nothing-installed -snapshot {first['snapshot']}")
    assert node1.succeed("ls /var/lib/briard/data/.snapshots").split() == before, "a refused night changed the ring"
    node1.fail("test -e /run/briard/backup.password")

    # ---- three weeks of nights: the last two, and the last of each of the two weeks before ----
    # The past is planted: one snapshot a night under our group and the run's own paths, which is
    # what the policy groups by. The run that follows prunes. The two weeks' last nights are the last
    # two Sundays: on a Monday the nearer one is also yesterday, on a Sunday it is a week old.
    node1.succeed("mkdir -p /run/briard/backup/data /run/briard/backup/briard")
    for n in range(21, 0, -1):
        plain(f"backup --host briard --tag data --time \"$(date -d '{n} days ago' '+%F %T')\" /run/briard/backup/briard /run/briard/backup/data", repo="rest:${url}")
    backup()
    today, sunday = [int(x) for x in node1.succeed("date '+%s %u'").split()]
    kept = [s["time"][:10] for s in json.loads(plain("snapshots --host briard --json"))]
    want = [node1.succeed(f"date -d '@{today - n * 86400}' +%F").strip() for n in sorted({0, 1, sunday, sunday + 7}, reverse=True)]
    assert sorted(kept) == want, f"three weeks of nights left {kept}, want {want}"
    print(f"the retention kept {kept}")

    # ---- a folder under another key: named, not written; then adopted ----
    # An earlier install's folder, as a reinstall finds it: a repository plain restic made under
    # a key this volume does not hold, served by the same store.
    node1.succeed("systemctl stop backup-store")
    node1.succeed("su ana -c 'mkdir -p \"${folder2}\"'")
    node1.succeed("su ana -c 'RESTIC_PASSWORD=earlier-key restic -q -r \"${folder2}\" init'")
    node1.succeed("systemd-run --unit=backup-store2 backup-store '${folder2}' 127.0.0.1 127.0.0.1")
    node1.wait_for_open_port(7791)
    refused = backup(ok=False)
    assert refused.get("wrongKey") and not refused.get("snapshot"), f"a foreign repository was not named: {refused}"
    assert len(node1.succeed("ls '${folder2}/snapshots' 2>/dev/null || true").split()) == 0, "a foreign repository was written"
    node1.fail("briard-guest-agent --harness-backup-adopt=${url} -key not-the-key")
    node1.succeed("briard-guest-agent --harness-backup-adopt=${url} -key earlier-key")
    node1.fail("test -e /run/briard/backup.adopt")
    adopted = backup()
    # Both keys open it now: ours (the night above wrote under it) and the earlier household's.
    assert len(json.loads(node1.succeed("RESTIC_PASSWORD=earlier-key restic --no-cache -r '${folder2}' snapshots --json"))) == 1, "the earlier key no longer opens the adopted folder"
    assert len(json.loads(plain("snapshots --json", repo="'${folder2}'"))) == 1, "the volume's key does not open the adopted folder"

    # ---- the household's files: a snapshot of their own, after the apps' ----
    # The files area a product install makes (this rig installs by hand, without one), born into
    # the app's files group with 3 MiB of the household's own in it, and a version as the hourly
    # tick takes one: read-only, into the same group.
    import hashlib
    app, area = "${fixture.name}", "/var/lib/briard/files/${fixture.name}"
    ugroup = f"1/{2 << 40 | int.from_bytes(hashlib.sha256(app.encode()).digest()[:5], 'big')}"
    node1.succeed(f"btrfs qgroup create {ugroup} /var/lib/briard && mkdir -p /var/lib/briard/files && btrfs subvolume create -i {ugroup} {area}")
    node1.succeed(f"head -c 3M /dev/urandom > {area}/photo.jpg && echo mine > {area}/note.txt && sync -f {area}")
    def take_version():
        time.sleep(1)  # a member's name carries its second
        stamp = node1.succeed("date -u +%Y%m%dT%H%M%SZ").strip()
        node1.succeed(f"mkdir -p /var/lib/briard/files/.snapshots && btrfs subvolume snapshot -r -i {ugroup} {area} /var/lib/briard/files/.snapshots/{app}-clock-{stamp} && sync -f /var/lib/briard")
    take_version()
    files = backup()
    assert files.get("filesSnapshot") and files.get("filesAreas") == [app], f"the files were not backed up: {files}"
    snaps = json.loads(plain("snapshots --json", repo="'${folder2}'"))
    usnap = next(s for s in snaps if s["id"].startswith(files["filesSnapshot"]))
    assert usnap.get("tags") == ["files"] and usnap["paths"] == ["/run/briard/backup/files"], f"the files' snapshot: {usnap}"
    listed = plain(f"ls {usnap['id']}", repo="'${folder2}'").split()
    assert f"/run/briard/backup/files/{app}/photo.jpg" in listed, f"the files' snapshot holds {listed}"
    asnap = next(s for s in snaps if s["id"].startswith(files["snapshot"]))
    assert asnap.get("tags") == ["data"] and asnap["paths"] == ["/run/briard/backup/briard", "/run/briard/backup/data"], f"the data's snapshot: {asnap}"
    node1.fail(f"findmnt /run/briard/backup/files/{app}")
    # The folder's README, followed by hand: one command brings back the apps' data, the other the files.
    plain("restore latest --tag data --target /tmp/readme-apps", repo="'${folder2}'")
    node1.succeed(f"test -s /tmp/readme-apps/run/briard/backup/data/{app}/${fixture.dataDir}/payload.txt")
    plain("restore latest --tag files --target /tmp/readme-files", repo="'${folder2}'")
    node1.succeed(f"cmp {area}/photo.jpg /tmp/readme-files/run/briard/backup/files/{app}/photo.jpg")
    # "latest" is the newest data snapshot, though the files one is newer: the restore gets the
    # app data as that snapshot holds it.
    member = node1.succeed(f"briard-guest-agent --harness-backup-restore=${url} -app {app} -snapshot latest").strip()
    got = node1.succeed(f"cat {member}/${fixture.dataDir}/payload.txt").strip()
    want = plain(f"dump {asnap['id']} /run/briard/backup/data/{app}/${fixture.dataDir}/payload.txt", repo="'${folder2}'").strip()
    assert got == want, f"a latest restore holds {got!r}, the newest app night {want!r}"
    # The next night finds last night's files as its parent, on their own path: nothing re-sent.
    take_version()
    again = backup()
    assert again.get("filesSnapshot") and again["bytesAdded"] < 1 << 20, f"the second night re-sent the files: {files} then {again}"
  '';
}
