# `briard storage resize +<n>G` grows the data volume under a running guest, through every real
# layer: the host's thick file, QEMU's block_resize, LUKS, the physical volume, the two logical
# volumes and btrfs.
#
# What only a real stack can say, and this asserts after every grow:
#   - the encrypted device is resized with the passphrase the guest reads from its own header
#     (the rig's volume is LUKS, asserted, or the path is not covered);
#   - the grown volume is laid out as one installed at that size: the data LV one segment from
#     extent 0, the metadata LV one segment at the very end, its size the one a fresh volume of
#     that size gets (computed here independently, and checked against the fresh 4 GiB volume
#     first, so the arithmetic is tested before it is trusted);
#   - the filesystem fills the data LV, a file written before the first grow reads back the same
#     after the last, and a scrub finds nothing.
#
# The controls come first, each leaving the disk exactly as it was: a resize without -yes, a
# resize the host cannot pay for, a cancel with nothing to cancel.
#
# Then the two interruptions a restart can leave, set up as a restart leaves them (on Linux the
# fill is one instant reservation, so there is no "during" to interrupt): a file part-way to its
# new size under a guest that is not running must be cut back before the launch and the grow
# started again; a file at its new size under a guest that kept running must be carried on from,
# with nothing cut.
#
# Then a grow past the size where the metadata LV's share steps up (24 GiB of volume), which
# extends that LV as well as moving it.
#
# Last the shrink, `briard storage resize -<n>G`, back down across that step, with 6 GiB stored
# where the volume's new end cuts through it, so the filesystem has something to move. What only
# the real stack can say of it:
#   - a cancel while the filesystem moves ends the move in the guest (the kernel had begun to
#     relocate, asserted, or the row proved nothing) and leaves every layer as it was;
#   - an agent killed while the filesystem moves leaves a guest that finishes the move alone,
#     and the next agent carries the shrink on from its record: every layer cut, laid out as a
#     fresh volume of the new size, the metadata LV reduced to its smaller share, the file cut
#     and its room back on the host;
#   - the cut volume is one the guest can be launched over again: a layer cut a block too far
#     can go unnoticed under a running kernel and fail at the next activation.
#
# Then the resizes the node makes by itself, on the loop the agent really runs. What only that
# can say:
#   - the room the loop reads between two measures, off the filesystem's own free count, is the
#     room the volume has: a volume filled a quarter GiB at a time grows as its room passes
#     under 2 GiB and not before, by 2 GiB, and once -- a reading that was off would grow it at
#     the first fill, or again and again;
#   - the night's shrink waits for the night and for the real backup scheduler's word that
#     tonight's backup is behind the node, then gives back a quarter of the spare room, once;
#   - both are in the alert record the household reads.
# The rig's clock is set to noon before the agent starts and to five past two for the night: a
# run that happened to cross two in the morning would otherwise shrink the volume under the rows
# above. The volume is the 4 GiB an install makes: a smaller one is short of room from its first
# minute, and is grown before any row has looked at it.
{ pkgs, guestDisk, agent, netWrap, dressBase }:
pkgs.testers.runNixOSTest {
  name = "agent-volume-resize";
  skipTypeCheck = true;

  nodes.host =
    { ... }:
    {
      virtualisation.memorySize = 4096;
      virtualisation.cores = 4;
      virtualisation.diskSize = 44032; # the data disk is thick and reaches 29 GiB; reserved, never written
      virtualisation.vlans = [ ];
      virtualisation.qemu.options = [ "-cpu" "host" ];
      environment.systemPackages = [ pkgs.qemu agent pkgs.iproute2 pkgs.curl ];
    };

  testScript = ''
    import json
    import re

    gib = 1 << 30
    ext = 4 << 20          # LVM's extent
    luks = 16 << 20        # the LUKS header the volume is offset by
    record = "/var/lib/briard-test/resize.json"

    host.wait_for_unit("multi-user.target")
    # The shipped NIC contract, as agent-bringup lays it down (see there for why all three).
    host.succeed(
        "ip link add parent type veth peer name parent_peer && ip link set parent_peer up && ip link set parent up && "
        "ip link add link parent name sys0 type macvtap mode bridge && ip link set sys0 up && "
        "ip link add link parent name svc0 type macvtap mode bridge && ip link set svc0 up && "
        "ip tuntap add briard-priv0 mode tap && ip addr add 10.11.9.1/24 dev briard-priv0 && ip addr add 10.0.0.129/32 dev briard-priv0 && ip link set briard-priv0 up"
    )
    host.succeed("ln -s ${guestDisk}/nixos.qcow2 /tmp/guest.qcow2")
    host.succeed("mkdir -p /opt/briard/agent && cp -r ${dressBase}/. /opt/briard/agent/ && chmod -R u+w /opt/briard/agent")

    # Noon, a day on: nothing below runs into the night until it sets the clock there itself.
    host.succeed("date -s 'tomorrow 12:00'")

    def start_agent():
        host.succeed(
            "systemd-run --unit=briard-agent --collect "
            "--setenv=PATH=/usr/sbin:/usr/bin:/sbin:/bin:/run/current-system/sw/bin:/run/wrappers/bin "
            "--setenv=QEMU=${pkgs.qemu}/bin/qemu-system-x86_64 --setenv=ACCEL=kvm:tcg "
            "--setenv=UPDATE_BASE=/opt/briard/agent "
            "--setenv=GUEST_IMAGE=/tmp/guest.qcow2 --setenv=DATA_DISK=/tmp/data.img --setenv=DATA_SIZE=4G --setenv=STATE_DISK=/tmp/state.img "
            "--setenv=ASSIGNMENT_CACHE=/var/lib/briard-test/assignment.json "
            "--setenv=CONTROL_SOCK=/run/briard-ctl.sock --setenv=NODE=guest --setenv=GUEST_SERIAL=/tmp/guest-console.log "
            "--setenv=SYSTEM_TAP=sys0 --setenv=SYSTEM_DEV=eth1 --setenv=SYSTEM_CIDR=10.0.0.1/24 --setenv=SYSTEM_HOST_CIDR=10.0.0.129/32 --setenv=WITNESS_CIDR=10.11.9.2/24 --setenv=SERVICE_TAP=svc0 --setenv=WITNESS_TAP=briard-priv0 "
            "--setenv=STATUS_EVERY=2s "
            "--setenv=VIP_DEV=eth2 --setenv=VIP_ADDR=192.168.1.100/24 "
            "--setenv=NET_MODE=macvtap --setenv=NET_WRAP_BIN=${netWrap}/bin/briard-net-wrap "
            "${agent}/bin/briard-agent run"
        )

    def now():
        return host.succeed("date +'%Y-%m-%d %H:%M:%S'").strip()

    def journal(since):
        return host.succeed(f"journalctl -u briard-agent -o cat --since='{since}'")

    def wait_serving(since):
        try:
            host.wait_until_succeeds(f"journalctl -u briard-agent --since='{since}' | grep -q CONVERGED", timeout=900)
            host.wait_until_succeeds("curl -fsS http://192.168.1.100/healthz", timeout=90)
        except Exception:
            print(host.succeed("tr -d '\\r' < /tmp/guest-console.log | tail -80 || true"))
            print(journal(since))
            raise

    def size():
        return int(host.succeed("stat -c %s /tmp/data.img").strip())

    def allocated():
        b, unit = host.succeed("stat -c '%b %B' /tmp/data.img").split()
        return int(b) * int(unit)

    def guest(line, wait=5):
        """One command line in the guest's root shell; its output, as the console relayed it."""
        host.succeed(f"(printf '\\n'; sleep 2; printf '%s\\n' '{line}'; sleep {wait}; printf '\\035') | briard-agent debug shell > /tmp/g.out 2>&1")
        return host.succeed("tr -d '\\r' < /tmp/g.out")

    # The guest's root shell has neither tool on its PATH; the units that use them name them.
    btrfs = "$(ls /nix/store/*-btrfs-progs-*/bin/btrfs | head -1)"
    cryptsetup = "$(ls /nix/store/*-cryptsetup-*/bin/cryptsetup | head -1)"

    def guest_job(script, timeout=1500):
        """A long command in the guest, run in its background; its output, once it has ended,
        with every run of blanks and newlines an underscore."""
        guest(f"rm -f /run/job.out /run/job.done; (sh -c \"{script}\" > /run/job.out 2>&1; touch /run/job.done) &", wait=1)
        for _ in range(timeout // 5):
            out = guest("test -e /run/job.done && echo JOB=$(tr -s \" \\n\" \"__\" < /run/job.out) END", wait=2)
            done = re.findall(r"JOB=(\S*) END", out)
            if done:
                return done[-1]
        raise Exception(f"the guest did not finish in {timeout}s: {script}")

    def relocations():
        """How many block groups the guest's kernel has begun to relocate since it booted."""
        out = guest("echo RELOC=$(dmesg | grep -c \"relocating block group\") END", wait=3)
        m = re.findall(r"RELOC=(\d+) END", out)
        assert m, f"no relocation count from the guest:\n{out}"
        return int(m[-1])

    def host_free():
        f, s = host.succeed("stat -f -c '%f %S' /tmp").split()
        return int(f) * int(s)

    def resize_in_background(amount):
        """The command, in a unit of its own: its output and exit code land in /tmp/resize.out."""
        host.succeed(
            "rm -f /tmp/resize.out; systemd-run --unit=resize-cmd --collect --setenv=PATH=/run/current-system/sw/bin "
            f"sh -c 'briard-agent storage resize {amount} -yes > /tmp/resize.out 2>&1; echo RC=$? >> /tmp/resize.out'"
        )

    def meta_extents(total):
        """The metadata LV's extents on a volume of `total` extents: DRBD's bitmap for four peers,
        a bit per 4 KiB block in 4 KiB pages, a MiB beside it, rounded up to extents, plus one."""
        per_peer = -(-(total * ext) // (4096 * 8))
        per_peer = (per_peer + 4095) & ~4095
        return -(-(per_peer * 4 + (1 << 20)) // ext) + 1

    def stack():
        """The layers above the disk, as the guest's kernel and LVM report them."""
        out = guest(
            f"echo DISK=$(blockdev --getsize64 /dev/vdb) LUKS=$({cryptsetup} isLuks /dev/vdb; echo $?) "
            "CRYPT=$(blockdev --getsize64 /dev/mapper/briardvol-crypt) "
            "DATA=$(blockdev --getsize64 /dev/mapper/briardvol-data) "
            f"FS=$({btrfs} filesystem show --raw /var/lib/briard | grep -o \"size [0-9]*\" | cut -d\" \" -f2) "
            "TOTAL=$(vgs --noheadings -o vg_extent_count briardvol | tr -d \" \") "
            "LAYOUT=$(lvs --noheadings --segments -o lv_name,seg_pe_ranges briardvol | tr -s \" \\n\" \" \") END",
            wait=8,
        )
        s = {}
        for key in ("DISK", "LUKS", "CRYPT", "DATA", "FS", "TOTAL"):
            m = re.search(key + r"=(\d+)", out)
            assert m, f"no {key} from the guest:\n{out}"
            s[key] = int(m.group(1))
        # The last one: the first is the console's echo of the command line itself.
        layouts = re.findall(r"LAYOUT=(.*?) END", out)
        assert layouts, f"no layout from the guest:\n{out}"
        s["segments"] = re.findall(r"(\w+) \S+:(\d+)-(\d+)", layouts[-1])
        return s

    def assert_laid_out_as_fresh(disk, what):
        """The whole stack is what an install at `disk` bytes builds."""
        s = stack()
        print(f"{what}: {s}")
        assert s["LUKS"] == 0, f"{what}: the rig's data disk is not LUKS, so the encrypted layer is not covered"
        assert s["DISK"] == disk, f"{what}: the guest's kernel sees a disk of {s['DISK']} bytes, the file is {disk}"
        assert s["CRYPT"] == disk - luks, f"{what}: the encrypted device is {s['CRYPT']} bytes, want the disk less its header ({disk - luks})"
        total = s["TOTAL"]
        # The physical volume takes the encrypted device whole, less its own label: under an extent.
        assert 0 <= s["CRYPT"] - total * ext <= ext, f"{what}: the volume group is {total} extents on an encrypted device of {s['CRYPT']} bytes"
        meta = meta_extents(total)
        want = [("data", "0", str(total - meta - 1)), ("metadata", str(total - meta), str(total - 1))]
        assert s["segments"] == want, f"{what}: the logical volumes lie at {s['segments']}, a fresh volume of {total} extents has {want}"
        assert s["DATA"] == (total - meta) * ext, f"{what}: the data LV is {s['DATA']} bytes"
        assert 0 <= s["DATA"] - s["FS"] < (1 << 20), f"{what}: the filesystem is {s['FS']} bytes on a data LV of {s['DATA']}"
        host.succeed("curl -fsS http://192.168.1.100/healthz")
        return meta

    def assert_grown(since, frm, to):
        log = journal(since)
        assert "the data volume grew from" in log, f"the agent never said the volume grew:\n{log}"
        assert size() == to, f"the data disk is {size()} bytes, want {to}"
        assert allocated() >= to, f"the grown range is sparse: {allocated()} of {to} bytes allocated -- the host was not charged for it"
        host.fail(f"test -e {record}")

    def leave(frm, to, at):
        """The record of a grow and the file's length, as an interruption leaves them."""
        rec = json.dumps(dict(kind="grow", **{"from": frm, "to": to}))
        host.succeed(f"mkdir -p $(dirname {record}) && echo '{rec}' > {record}")
        host.succeed(f"fallocate -l {at} /tmp/data.img")

    # The disks as an install makes them, thick: a start never makes one.
    host.succeed("fallocate -l 4G /tmp/data.img && fallocate -l 1024M /tmp/state.img")
    since = now()
    start_agent()
    wait_serving(since)

    # === Before: a fresh 4 GiB volume, which is also the check of this test's own arithmetic. ===
    assert size() == 4 * gib and allocated() >= 4 * gib, f"the data disk was made {size()} bytes, {allocated()} allocated"
    assert assert_laid_out_as_fresh(4 * gib, "fresh, 4 GiB") == 2
    out = guest("head -c 67108864 /dev/urandom > /var/lib/briard/grow-probe; sync -f /var/lib/briard; echo SUM=$(sha256sum /var/lib/briard/grow-probe | cut -c1-64)", wait=10)
    m = re.search(r"SUM=([0-9a-f]{64})", out)
    assert m, f"the probe file was not written:\n{out}"
    probe = m.group(1)

    # === The controls: each leaves the disk exactly as it was. ===
    rc, out = host.execute("briard-agent storage resize +2G 2>&1")
    print(f"unconfirmed: rc={rc}\n{out}")
    assert rc == 2 and "Nothing was changed" in out and "-yes" in out, f"an unconfirmed resize (rc={rc}):\n{out}"
    assert size() == 4 * gib, f"an unconfirmed resize grew the disk to {size()}"

    # The host filled to 3 GiB free (Bfree, what the agent reads): this grow needs 2 GiB beside
    # the 2 GB the host keeps for itself.
    f, s = host.succeed("stat -f -c '%f %S' /tmp").split()
    host.succeed(f"fallocate -l {int(f) * int(s) - 3 * gib} /tmp/filler")
    rc, out = host.execute("briard-agent storage resize +2G -yes 2>&1")
    print(f"with a full host: rc={rc}\n{out}")
    assert rc == 1 and "not enough free space on this computer" in out, f"a grow the host could not pay for (rc={rc}):\n{out}"
    assert size() == 4 * gib, f"a refused resize grew the disk to {size()}"
    host.fail(f"test -e {record}")
    host.succeed("rm /tmp/filler")

    rc, out = host.execute("briard-agent storage resize cancel 2>&1")
    assert rc == 1 and "no resize" in out, f"a cancel with nothing in flight (rc={rc}):\n{out}"

    # === The grow, 4 GiB to 6: every layer, under the running guest. ===
    since = now()
    rc, out = host.execute("briard-agent storage resize +2G -yes 2>&1")
    print(f"grow: rc={rc}\n{out}\n{journal(since)}")
    assert rc == 0, f"the grow failed (rc={rc}):\n{out}"
    assert_grown(since, 4 * gib, 6 * gib)
    assert_laid_out_as_fresh(6 * gib, "grown to 6 GiB")

    # === A fill a restart cut short, the guest down: cut back before the launch, then grown. ===
    # The record of a grow from 6 GiB to 8 and a file at 7, as a power cut part-way leaves them.
    host.succeed("systemctl stop briard-agent.service")
    host.succeed("systemctl stop briard-guest.service")
    leave(6 * gib, 8 * gib, at=7 * gib)
    since = now()
    start_agent()
    wait_serving(since)
    host.wait_until_succeeds(f"journalctl -u briard-agent -o cat --since='{since}' | grep -q 'the data volume grew from'", timeout=300)
    log = journal(since).splitlines()
    print("\n".join(l for l in log if "resize:" in l or "launch" in l.lower()))
    cut = next((i for i, l in enumerate(log) if "cut back before the launch" in l), None)
    assert cut is not None, "a file part-way through a grow was not cut back before the guest was launched over it"
    resumed = next((i for i, l in enumerate(log) if "resuming the grow of the data volume" in l), None)
    assert resumed is not None and resumed > cut, "the grow was not started again after the cut-back"
    assert_grown(since, 6 * gib, 8 * gib)
    assert_laid_out_as_fresh(8 * gib, "resumed to 8 GiB after a cut-back")

    # === A grow interrupted after its fill, the guest still running: carried on, nothing cut. ===
    host.succeed("systemctl stop briard-agent.service")
    host.succeed("systemctl is-active briard-guest.service")
    leave(8 * gib, 9 * gib, at=9 * gib)
    since = now()
    start_agent()
    host.wait_until_succeeds(f"journalctl -u briard-agent --since='{since}' | grep -q 're-adopting running guest'", timeout=120)
    host.wait_until_succeeds(f"journalctl -u briard-agent -o cat --since='{since}' | grep -q 'the data volume grew from'", timeout=300)
    log = journal(since)
    assert "cut back" not in log, f"a file at its new size was cut:\n{log}"
    assert_grown(since, 8 * gib, 9 * gib)
    assert_laid_out_as_fresh(9 * gib, "resumed to 9 GiB under a guest that kept running")

    # === Past 24 GiB the metadata LV's share steps up: it is extended as well as moved. ===
    since = now()
    rc, out = host.execute("briard-agent storage resize +20G -yes 2>&1")
    print(f"grow past the step: rc={rc}\n{out}")
    assert rc == 0, f"the grow to 29 GiB failed (rc={rc}):\n{out}\n{journal(since)}"
    assert_grown(since, 9 * gib, 29 * gib)
    meta = assert_laid_out_as_fresh(29 * gib, "grown to 29 GiB")
    assert meta == 3, f"the metadata LV is {meta} extents at 29 GiB: this grow no longer crosses the step it is here for"

    # === The shrink. First something for it to move: 6 GiB written past 19 GiB of reserved ===
    # === room, which is then given back, so the data lies from 19 GiB up and a volume cut   ===
    # === to 21 GiB has most of it past its new end.                                         ===
    out = guest_job(
        "fallocate -l 19G /var/lib/briard/filler && head -c 6442450944 /dev/urandom > /var/lib/briard/shrink-probe && "
        "sync -f /var/lib/briard && rm /var/lib/briard/filler && sync -f /var/lib/briard && sha256sum /var/lib/briard/shrink-probe"
    )
    m = re.search(r"([0-9a-f]{64})_+/var/lib/briard/shrink-probe", out)
    assert m, f"the shrink's probe file was not written:\n{out}"
    shrink_probe = m.group(1)

    # The controls: each leaves the disk as it was.
    rc, out = host.execute("briard-agent storage resize -8G 2>&1")
    print(f"unconfirmed shrink: rc={rc}\n{out}")
    assert rc == 2 and "would shrink the data volume" in out and "Nothing was changed" in out, f"an unconfirmed shrink (rc={rc}):\n{out}"
    # Twice what goes must be free: 12 GiB off a volume with some 23 GiB free is refused.
    rc, out = host.execute("briard-agent storage resize -12G -yes 2>&1")
    print(f"a shrink without twice the room: rc={rc}\n{out}")
    assert rc == 1 and "not enough free space in the data volume" in out, f"a shrink of more than half the free space (rc={rc}):\n{out}"
    assert size() == 29 * gib, f"a refused shrink left the disk at {size()}"
    host.fail(f"test -e {record}")

    # === A cancel while the filesystem moves: the move is ended, every layer is as it was. ===
    before = relocations()
    since = now()
    resize_in_background("-8G")
    host.wait_until_succeeds(f"test -e {record}", timeout=60)
    host.succeed("sleep 2")
    rc, out = host.execute("briard-agent storage resize cancel 2>&1")
    print(f"cancel: rc={rc}\n{out}")
    assert rc == 0 and "cancelled" in out, f"the cancel of a shrink that was moving (rc={rc}):\n{out}\n{journal(since)}"
    host.wait_until_succeeds("grep -q RC= /tmp/resize.out", timeout=120)
    out = host.succeed("cat /tmp/resize.out")
    print(f"the cancelled shrink: {out}\n{journal(since)}")
    assert "RC=1" in out and "not shrunk (cancelled)" in out and "as it was" in out, f"the cancelled shrink's own answer:\n{out}"
    moved = relocations() - before
    assert moved > 0, "the cancel landed before the filesystem had begun to move anything: this row ended no move"
    assert size() == 29 * gib and allocated() >= 29 * gib, f"a cancelled shrink left the disk at {size()} bytes, {allocated()} allocated"
    host.fail(f"test -e {record}")
    out = guest("echo OP=$(cat /sys/fs/btrfs/*/exclusive_operation | tr -s \" \\n\" \"__\") END", wait=3)
    assert re.findall(r"OP=(\S*) END", out) and "resize" not in re.findall(r"OP=(\S*) END", out)[-1], f"the filesystem is still being resized after the cancel:\n{out}"
    assert assert_laid_out_as_fresh(29 * gib, "after a cancelled shrink") == 3

    # === The agent killed while the filesystem moves, the guest running on: the guest ends ===
    # === the move by itself, and the next agent carries the shrink on from its record.     ===
    before = relocations()
    free_before = host_free()
    resize_in_background("-8G")
    host.wait_until_succeeds(f"test -e {record}", timeout=60)
    host.succeed("sleep 1; systemctl kill -s KILL briard-agent.service")
    host.wait_until_fails("systemctl is-active briard-agent.service", timeout=60)
    host.succeed("systemctl reset-failed briard-agent.service 2>/dev/null || true")
    host.wait_until_succeeds("grep -q RC= /tmp/resize.out", timeout=60)
    print("the command whose agent was killed: " + host.succeed("cat /tmp/resize.out"))
    print("the record the killed agent left: " + host.succeed(f"cat {record}"))
    assert json.loads(host.succeed(f"cat {record}"))["kind"] == "shrink", "the agent was killed after its shrink had ended: this row resumed nothing"
    assert size() == 29 * gib, f"the disk was cut to {size()} before the agent was killed: this row resumed nothing"
    host.succeed("systemctl is-active briard-guest.service")
    since = now()
    start_agent()
    host.wait_until_succeeds(f"journalctl -u briard-agent --since='{since}' | grep -q 're-adopting running guest'", timeout=120)
    try:
        host.wait_until_succeeds(f"journalctl -u briard-agent -o cat --since='{since}' | grep -q 'the data volume shrank from'", timeout=900)
    except Exception:
        print(journal(since))
        raise
    log = journal(since)
    print("\n".join(l for l in log.splitlines() if "resize:" in l))
    assert "resuming the shrink of the data volume" in log, f"the shrink was not resumed from its record:\n{log}"
    assert "cut back" not in log, f"the launch's question cut the disk of a shrink:\n{log}"
    host.fail(f"test -e {record}")
    assert relocations() > before, "the filesystem moved nothing in this shrink: the probe file did not lie past the new end"
    assert size() == 21 * gib, f"the data disk is {size()} bytes after the shrink, want {21 * gib}"
    assert allocated() <= 21 * gib + (1 << 20), f"the cut file still has {allocated()} bytes allocated"
    got_back = host_free() - free_before
    assert got_back >= 7 * gib, f"the host has {got_back} bytes more free after an 8 GiB shrink: the room did not come back"
    meta = assert_laid_out_as_fresh(21 * gib, "shrunk to 21 GiB by a resumed shrink")
    assert meta == 2, f"the metadata LV is {meta} extents at 21 GiB: this shrink no longer crosses the step it is here for"

    # === The command's own answer, for a shrink nothing interrupts. ===
    since = now()
    rc, out = host.execute("briard-agent storage resize -1G -yes 2>&1")
    print(f"shrink: rc={rc}\n{out}\n{journal(since)}")
    assert rc == 0 and "the data volume shrank from" in out, f"the shrink failed (rc={rc}):\n{out}"
    assert size() == 20 * gib, f"the data disk is {size()} bytes, want {20 * gib}"
    host.fail(f"test -e {record}")
    assert_laid_out_as_fresh(20 * gib, "shrunk to 20 GiB")

    # === The cut volume is launched over again: every layer activates on the smaller disk. ===
    host.succeed("systemctl stop briard-agent.service")
    host.succeed("systemctl stop briard-guest.service")
    since = now()
    start_agent()
    wait_serving(since)
    assert size() == 20 * gib, f"the launch changed the data disk to {size()} bytes"
    assert_laid_out_as_fresh(20 * gib, "launched again over the shrunk volume")

    # === The node's own resizes. By day: a volume filled to under 2 GiB of room grows by ===
    # === 2 GiB with nobody asking, once.                                                  ===
    def guest_free():
        """The filesystem's own free count, as the guest's kernel answers statfs."""
        out = guest("echo FREE=$(stat -f -c %f:%S /var/lib/briard) END", wait=3)
        m = re.findall(r"FREE=(\d+):(\d+) END", out)
        assert m, f"no free count from the guest:\n{out}"
        return int(m[-1][0]) * int(m[-1][1])

    def alerts():
        return host.succeed("briard-agent alerts")

    # Down to 3.5 GiB free, which is more than 2 GiB of room by any measure: nothing grows.
    since = now()
    free = guest_free()
    guest(f"fallocate -l {free - 7 * gib // 2} /var/lib/briard/fill-0; sync -f /var/lib/briard", wait=8)
    host.succeed("sleep 20")
    assert size() == 20 * gib, f"the volume grew to {size()} bytes with {guest_free()} bytes free: the room the loop reads is far under what the volume has"
    # Then a quarter GiB at a time, until it does.
    steps = 0
    while size() == 20 * gib:
        steps += 1
        assert steps <= 12, f"the volume was filled to {guest_free()} bytes free and did not grow:\n{journal(since)}"
        guest(f"fallocate -l {gib // 4} /var/lib/briard/fill-{steps}; sync -f /var/lib/briard", wait=6)
    try:
        host.wait_until_succeeds(f"journalctl -u briard-agent -o cat --since='{since}' | grep -q 'the data volume grew from'", timeout=300)
    except Exception:
        print(journal(since))
        raise
    print("\n".join(l for l in journal(since).splitlines() if "resize:" in l or "alert" in l))
    print(f"the volume grew by itself after {steps} quarter GiB fills past 3.5 GiB free")
    assert "of room left; growing it from" in journal(since), "the grow was not the node's own"
    assert_grown(since, 20 * gib, 22 * gib)
    host.wait_until_succeeds("briard-agent alerts | grep -q 'the storage for your apps grew'", timeout=60)
    # Once: the room it reads after the grow is the grown volume's.
    host.succeed("sleep 30")
    assert size() == 22 * gib, f"the volume grew again by itself, to {size()} bytes"
    assert_laid_out_as_fresh(22 * gib, "grown to 22 GiB by itself")

    # === By night: the fills gone, the volume has some 15 GiB of room it does not use. It ===
    # === is left alone by day, and shrunk once the clock is in the backup's hour.         ===
    guest("rm -f /var/lib/briard/fill-*; sync -f /var/lib/briard", wait=8)
    host.succeed("sleep 30")
    assert size() == 22 * gib, f"the volume was shrunk by day, to {size()} bytes"
    host.succeed("date -s 'tomorrow 02:05'")
    since = now()
    try:
        host.wait_until_succeeds(f"journalctl -u briard-agent -o cat --since='{since}' | grep -q 'the data volume shrank from'", timeout=900)
    except Exception:
        print(journal(since))
        raise
    log = journal(since)
    print("\n".join(l for l in log.splitlines() if "resize:" in l or "alert" in l or "backup" in l))
    m = re.search(r"the data volume has ([0-9.]+) GB of room; shrinking it from", log)
    assert m, f"the shrink was not the node's own:\n{log}"
    # A quarter of the room past the 4 GiB a grow leaves, in whole GiB, rounded up.
    goes = int(-(-(float(m.group(1)) * gib - 4 * gib) // (4 * gib)))
    assert goes >= 2, f"the volume had {m.group(1)} GB of room: this row no longer has the room it is here for"
    night = (22 - goes) * gib
    assert size() == night, f"the data disk is {size()} bytes after a night's shrink of a volume with {m.group(1)} GB of room, want {night}"
    host.fail(f"test -e {record}")
    host.wait_until_succeeds("briard-agent alerts | grep -q 'the storage for your apps shrank'", timeout=60)
    # Once a night: it still has more than 8 GiB of room, and the hour is not over.
    host.succeed("sleep 30")
    assert size() == night, f"the volume was shrunk a second time in one night, to {size()} bytes"
    assert_laid_out_as_fresh(night, "shrunk by itself at night")
    host.succeed("date -s 'tomorrow 12:00'")

    # === The data is the data: both probes read back the same, and a scrub finds nothing. ===
    out = guest_job(
        "sha256sum /var/lib/briard/grow-probe /var/lib/briard/shrink-probe; "
        f"{btrfs} scrub start -B /var/lib/briard > /dev/null 2>&1; echo SCRUB=\\$?; "
        f"echo ERRS=\\$({btrfs} device stats /var/lib/briard | grep -vc \\\" 0\\$\\\")"
    )
    print(out)
    assert f"{probe}_/var/lib/briard/grow-probe" in out, f"the probe file changed across the resizes (was {probe}):\n{out}"
    assert f"{shrink_probe}_/var/lib/briard/shrink-probe" in out, f"the shrink's probe file changed (was {shrink_probe}):\n{out}"
    assert "SCRUB=0_ERRS=0_" in out, f"the scrub or the device's error counters:\n{out}"
  '';
}
