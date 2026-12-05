# `briard storage resize +<n>G` grows the data volume under a running guest, through every real
# layer: the host's thick file, QEMU's block_resize, LUKS, the physical volume, the two logical
# volumes and btrfs.
#
# What only a real stack can say, and this asserts after every grow:
#   - the encrypted device is resized with the passphrase the guest reads from its own header
#     (the rig's volume is LUKS, asserted, or the path is not covered);
#   - the grown volume is laid out as one installed at that size: the data LV one segment from
#     extent 0, the metadata LV one segment at the very end, its size the one a fresh volume of
#     that size gets (computed here independently, and checked against the fresh 1 GiB volume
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
# Last, a grow past the size where the metadata LV's share steps up (24 GiB of volume), which
# extends that LV as well as moving it.
{ pkgs, guestDisk, agent, netWrap, dressBase }:
pkgs.testers.runNixOSTest {
  name = "agent-volume-grow";
  skipTypeCheck = true;

  nodes.host =
    { ... }:
    {
      virtualisation.memorySize = 4096;
      virtualisation.cores = 4;
      virtualisation.diskSize = 40960; # the data disk is thick and ends at 26 GiB; reserved, never written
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

    def start_agent():
        # The agent makes the data disk itself, thick, at DATA_SIZE: 1 GiB, so every grow is cheap.
        host.succeed(
            "systemd-run --unit=briard-agent --collect "
            "--setenv=PATH=/usr/sbin:/usr/bin:/sbin:/bin:/run/current-system/sw/bin:/run/wrappers/bin "
            "--setenv=QEMU=${pkgs.qemu}/bin/qemu-system-x86_64 --setenv=ACCEL=kvm:tcg "
            "--setenv=UPDATE_BASE=/opt/briard/agent "
            "--setenv=GUEST_IMAGE=/tmp/guest.qcow2 --setenv=DATA_DISK=/tmp/data.img --setenv=DATA_SIZE=1G --setenv=STATE_DISK=/tmp/state.img "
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

    since = now()
    start_agent()
    wait_serving(since)

    # === Before: a fresh 1 GiB volume, which is also the check of this test's own arithmetic. ===
    assert size() == gib and allocated() >= gib, f"the data disk was made {size()} bytes, {allocated()} allocated"
    assert assert_laid_out_as_fresh(gib, "fresh, 1 GiB") == 2
    out = guest("head -c 67108864 /dev/urandom > /var/lib/briard/grow-probe; sync -f /var/lib/briard; echo SUM=$(sha256sum /var/lib/briard/grow-probe | cut -c1-64)", wait=10)
    m = re.search(r"SUM=([0-9a-f]{64})", out)
    assert m, f"the probe file was not written:\n{out}"
    probe = m.group(1)

    # === The controls: each leaves the disk exactly as it was. ===
    rc, out = host.execute("briard-agent storage resize +2G 2>&1")
    print(f"unconfirmed: rc={rc}\n{out}")
    assert rc == 2 and "Nothing was changed" in out and "-yes" in out, f"an unconfirmed resize (rc={rc}):\n{out}"
    assert size() == gib, f"an unconfirmed resize grew the disk to {size()}"

    # The host filled to 3 GiB free (Bfree, what the agent reads): this grow needs 2 GiB beside
    # the 2 GB the host keeps for itself.
    f, s = host.succeed("stat -f -c '%f %S' /tmp").split()
    host.succeed(f"fallocate -l {int(f) * int(s) - 3 * gib} /tmp/filler")
    rc, out = host.execute("briard-agent storage resize +2G -yes 2>&1")
    print(f"with a full host: rc={rc}\n{out}")
    assert rc == 1 and "not enough free space on this computer" in out, f"a grow the host could not pay for (rc={rc}):\n{out}"
    assert size() == gib, f"a refused resize grew the disk to {size()}"
    host.fail(f"test -e {record}")
    host.succeed("rm /tmp/filler")

    rc, out = host.execute("briard-agent storage resize cancel 2>&1")
    assert rc == 1 and "no resize" in out, f"a cancel with nothing in flight (rc={rc}):\n{out}"

    # === The grow, 1 GiB to 3: every layer, under the running guest. ===
    since = now()
    rc, out = host.execute("briard-agent storage resize +2G -yes 2>&1")
    print(f"grow: rc={rc}\n{out}\n{journal(since)}")
    assert rc == 0, f"the grow failed (rc={rc}):\n{out}"
    assert_grown(since, gib, 3 * gib)
    assert_laid_out_as_fresh(3 * gib, "grown to 3 GiB")

    # === A fill a restart cut short, the guest down: cut back before the launch, then grown. ===
    # The record of a grow from 3 GiB to 5 and a file at 4, as a power cut part-way leaves them.
    host.succeed("systemctl stop briard-agent.service")
    host.succeed("systemctl stop briard-guest.service")
    leave(3 * gib, 5 * gib, at=4 * gib)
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
    assert_grown(since, 3 * gib, 5 * gib)
    assert_laid_out_as_fresh(5 * gib, "resumed to 5 GiB after a cut-back")

    # === A grow interrupted after its fill, the guest still running: carried on, nothing cut. ===
    host.succeed("systemctl stop briard-agent.service")
    host.succeed("systemctl is-active briard-guest.service")
    leave(5 * gib, 6 * gib, at=6 * gib)
    since = now()
    start_agent()
    host.wait_until_succeeds(f"journalctl -u briard-agent --since='{since}' | grep -q 're-adopting running guest'", timeout=120)
    host.wait_until_succeeds(f"journalctl -u briard-agent -o cat --since='{since}' | grep -q 'the data volume grew from'", timeout=300)
    log = journal(since)
    assert "cut back" not in log, f"a file at its new size was cut:\n{log}"
    assert_grown(since, 5 * gib, 6 * gib)
    assert_laid_out_as_fresh(6 * gib, "resumed to 6 GiB under a guest that kept running")

    # === Past 24 GiB the metadata LV's share steps up: it is extended as well as moved. ===
    since = now()
    rc, out = host.execute("briard-agent storage resize +20G -yes 2>&1")
    print(f"grow past the step: rc={rc}\n{out}")
    assert rc == 0, f"the grow to 26 GiB failed (rc={rc}):\n{out}\n{journal(since)}"
    assert_grown(since, 6 * gib, 26 * gib)
    meta = assert_laid_out_as_fresh(26 * gib, "grown to 26 GiB")
    assert meta == 3, f"the metadata LV is {meta} extents at 26 GiB: this grow no longer crosses the step it is here for"

    # === The data is the data: the probe reads back the same, and a scrub finds nothing. ===
    out = guest(f"echo SUM=$(sha256sum /var/lib/briard/grow-probe | cut -c1-64); {btrfs} scrub start -B /var/lib/briard > /dev/null 2>&1; echo SCRUB=$? ERRS=$({btrfs} device stats /var/lib/briard | grep -vc \" 0$\")", wait=30)
    print(out)
    m = re.search(r"SUM=([0-9a-f]{64})", out)
    assert m and m.group(1) == probe, f"the probe file changed across the grows (was {probe}):\n{out}"
    assert re.search(r"SCRUB=0 ERRS=0\b", out), f"the scrub or the device's error counters:\n{out}"
  '';
}
