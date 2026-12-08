# `briard storage move <folder>` moves the node's two disks to a folder on another drive under a
# running guest: QEMU copies each disk into the new file while the guest writes, switches the drive
# onto it in a pause, and the old file is deleted.
#
# What only the real stack can say, and this asserts:
#   - a cancel while QEMU copies ends the copy and leaves nothing behind: the copy's file deleted,
#     config.env unchanged, and no copy job or block node left in QEMU -- which the next move
#     proves, since a job left under the same name would refuse it. The copy is held to 8 MB/s by
#     the guest unit's I/O limit on the target drive, so the cancel lands while it runs (the
#     cancel's own answer says so, or the row proved nothing);
#   - a move under a guest that keeps writing finishes: the copy catches up and stays caught up
#     under write-blocking, the switch takes the same QEMU process (no relaunch: its PID is the
#     one before), whose open files are then the new disks and neither old one, and the guest's
#     writer counts on across both pauses;
#   - config.env names the new files, and a node started afresh from it (the guest powered off
#     and launched again) comes up on them: the probe file reads back the same and a scrub of the
#     volume finds nothing, so no block was torn by the copy or the switch;
#   - a start whose drive is unmounted waits, saying which disk and where, and makes nothing in
#     the empty mount point it finds; mounted again, the node comes up on its disks.
#
# The target drive is a second disk with a filesystem of its own, as a household's other drive
# is, and holds a lost+found: a folder with things of its own, so the move makes Briard in it.
{ pkgs, guestDisk, agent, netWrap, dressBase }:
pkgs.testers.runNixOSTest {
  name = "agent-storage-move";
  skipTypeCheck = true;

  nodes.host =
    { ... }:
    {
      virtualisation.memorySize = 4096;
      virtualisation.cores = 4;
      virtualisation.diskSize = 8192; # the disks as an install makes them: 4 GiB + 1 GiB, thick
      virtualisation.emptyDiskImages = [ 8192 ]; # the household's other drive
      virtualisation.vlans = [ ];
      virtualisation.qemu.options = [ "-cpu" "host" ];
      environment.systemPackages = [ pkgs.qemu agent pkgs.iproute2 pkgs.curl pkgs.e2fsprogs ];
    };

  testScript = ''
    import re

    state = "/var/lib/briard-test"
    big = "/mnt/big"
    to = f"{big}/Briard"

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
    host.succeed(f"mkfs.ext4 -q /dev/vdb && mkdir -p {big} && mount /dev/vdb {big}")
    # The disks as a first install makes them, thick, in the state directory, and the config.env
    # that names them: what the move rewrites, so the agent reads them from there and nowhere else.
    host.succeed(f"mkdir -p {state} && fallocate -l 4G {state}/data.img && fallocate -l 1024M {state}/state.img")
    host.succeed(f"printf 'DATA_DISK={state}/data.img\\nSTATE_DISK={state}/state.img\\n' > /tmp/config.env")

    def start_agent():
        host.succeed(
            "systemd-run --unit=briard-agent --collect "
            "--setenv=PATH=/usr/sbin:/usr/bin:/sbin:/bin:/run/current-system/sw/bin:/run/wrappers/bin "
            "--setenv=QEMU=${pkgs.qemu}/bin/qemu-system-x86_64 --setenv=ACCEL=kvm:tcg "
            "--setenv=UPDATE_BASE=/opt/briard/agent --setenv=BRIARD_CONFIG=/tmp/config.env "
            "--setenv=GUEST_IMAGE=/tmp/guest.qcow2 --setenv=DATA_SIZE=4G "
            f"--setenv=ASSIGNMENT_CACHE={state}/assignment.json "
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

    def guest(line, wait=5):
        """One command line in the guest's root shell; its output, as the console relayed it."""
        host.succeed(f"(printf '\\n'; sleep 2; printf '%s\\n' '{line}'; sleep {wait}; printf '\\035') | briard-agent debug shell > /tmp/g.out 2>&1")
        return host.succeed("tr -d '\\r' < /tmp/g.out")

    btrfs = "$(ls /nix/store/*-btrfs-progs-*/bin/btrfs | head -1)"

    def guest_job(script, timeout=900):
        """A long command in the guest, run in its background; its output, once it has ended,
        with every run of blanks and newlines an underscore."""
        guest(f"rm -f /run/job.out /run/job.done; (sh -c \"{script}\" > /run/job.out 2>&1; touch /run/job.done) &", wait=1)
        for _ in range(timeout // 5):
            out = guest("test -e /run/job.done && echo JOB=$(tr -s \" \\n\" \"__\" < /run/job.out) END", wait=2)
            done = re.findall(r"JOB=(\S*) END", out)
            if done:
                return done[-1]
        raise Exception(f"the guest did not finish in {timeout}s: {script}")

    def ticks():
        """How far the guest's writer has counted."""
        out = guest("echo TICK=$(cat /var/lib/briard/tick) END", wait=3)
        m = re.findall(r"TICK=(\d+) END", out)
        assert m, f"no count from the guest's writer:\n{out}"
        return int(m[-1])

    def qemu_pid():
        pid = host.succeed("systemctl show -p MainPID --value briard-guest.service").strip()
        assert pid not in ("", "0"), "the guest unit has no process"
        return pid

    def open_files(pid):
        return host.succeed(f"ls -l /proc/{pid}/fd | sed 's/.*-> //'")

    def config():
        return host.succeed("cat /tmp/config.env")

    def move_in_background(args):
        """The command, in a unit of its own: its output and exit code land in /tmp/move.out."""
        host.succeed(
            "rm -f /tmp/move.out; systemd-run --unit=move-cmd --collect --setenv=PATH=/run/current-system/sw/bin "
            f"sh -c 'briard-agent storage move {args} > /tmp/move.out 2>&1; echo RC=$? >> /tmp/move.out'"
        )

    def move_result(timeout):
        host.wait_until_succeeds("grep -q RC= /tmp/move.out", timeout=timeout)
        return host.succeed("cat /tmp/move.out")

    since = now()
    start_agent()
    wait_serving(since)

    out = guest("head -c 536870912 /dev/urandom > /var/lib/briard/move-probe; sync -f /var/lib/briard; echo SUM=$(sha256sum /var/lib/briard/move-probe | cut -c1-64)", wait=30)
    m = re.search(r"SUM=([0-9a-f]{64})", out)
    assert m, f"the probe file was not written:\n{out}"
    probe = m.group(1)
    header = host.succeed(f"test -e {state}/data-header.img && echo yes || echo no").strip() == "yes"
    pid = qemu_pid()

    # === Without -yes it says what it would do, and does nothing. ===
    out = host.fail(f"briard-agent storage move {big} 2>&1")
    assert f"this would move the data disk and the state disk to {to}" in out, f"the move without -yes said:\n{out}"
    host.fail(f"test -e {to}")

    # === A cancel while QEMU copies. ===
    target = host.succeed(f"findmnt -no MAJ:MIN {big}").strip()
    host.succeed(f"systemctl set-property --runtime briard-guest.service 'IOWriteBandwidthMax=/dev/block/{target} 8M'")
    since = now()
    move_in_background(f"{big} -yes")
    host.wait_until_succeeds(f"journalctl -u briard-agent --since='{since}' | grep -q 'move: copying the data disk'", timeout=60)
    host.sleep(10)
    out = host.succeed("briard-agent storage move cancel 2>&1")
    assert "is cancelled" in out, f"the cancel did not land while the copy ran:\n{out}"
    out = move_result(120)
    assert "RC=1" in out and "cancelled" in out, f"a cancelled move answered:\n{out}"
    host.fail(f"test -e {to}/data.img")
    host.fail(f"test -e {to}/data-header.img")
    assert f"DATA_DISK={state}/data.img" in config(), f"a cancelled move changed config.env:\n{config()}"
    assert qemu_pid() == pid, "a cancel relaunched QEMU"
    assert f"{to}/data.img" not in open_files(pid), "QEMU still holds the cancelled copy open"
    host.succeed(f"test -e {state}/data.img && test -e {state}/state.img")
    host.succeed("systemctl set-property --runtime briard-guest.service IOWriteBandwidthMax=")

    # === The move, under a guest that keeps writing. ===
    # A write every quarter second is still many across each pause; unpaced, the loop wrote about
    # 170 MB/s, two thirds of the test's writes to the build machine's disk, and proved nothing more.
    guest(
        "(i=0; while [ ! -e /run/stop-writer ]; do i=$((i+1)); "
        "dd if=/dev/urandom of=/var/lib/briard/churn bs=1M count=4 conv=fsync status=none; "
        "echo $i > /var/lib/briard/tick; sync -f /var/lib/briard; sleep 0.25; done) > /dev/null 2>&1 &",
        wait=1,
    )
    host.sleep(5)
    before = ticks()
    assert before > 0, "the guest's writer did not start"
    since = now()
    move_in_background(f"{big} -yes")
    out = move_result(900)
    print(out)
    assert "RC=0" in out, f"the move failed:\n{out}\n{journal(since)}"
    assert f"the data disk is moved to {to}/data.img" in out and f"the state disk is moved to {to}/state.img" in out, out
    after = ticks()
    assert after > before, f"the guest's writer stopped across the move: {before} then {after}"
    assert qemu_pid() == pid, "the move relaunched QEMU: the switch was not taken live"
    files = open_files(pid)
    for disk in ("data.img", "state.img"):
        assert f"{to}/{disk}" in files, f"QEMU does not hold the new {disk} open:\n{files}"
        assert f"{state}/{disk}" not in files, f"QEMU still holds the old {disk} open:\n{files}"
        host.fail(f"test -e {state}/{disk}")
    cfg = config()
    assert f"DATA_DISK={to}/data.img" in cfg and f"STATE_DISK={to}/state.img" in cfg, f"config.env after the move:\n{cfg}"
    if header:
        host.succeed(f"test -s {to}/data-header.img")
        host.fail(f"test -e {state}/data-header.img")
    host.fail(f"test -e {state}/move.json")
    assert host.succeed(f"stat -c %a {to}").strip() == "700", "the folder the move made is open to others"
    host.succeed("curl -fsS http://192.168.1.100/healthz")
    print(host.succeed(f"journalctl -u briard-agent --since='{since}' -o cat | grep 'paused for'"))
    guest("touch /run/stop-writer", wait=10)

    # === A node started afresh from config.env comes up on the moved disks, whole. ===
    # An ordinary stop leaves the guest for the next agent to adopt: the VM is stopped too, so the
    # next start launches it from what config.env names.
    host.succeed("systemctl stop briard-agent")
    host.succeed("systemctl stop briard-guest.service")
    host.wait_until_fails("systemctl is-active briard-guest.service", timeout=300)
    since = now()
    start_agent()
    wait_serving(since)
    files = open_files(qemu_pid())
    assert f"{to}/data.img" in files and f"{to}/state.img" in files, f"the restarted VM is not on the moved disks:\n{files}"
    out = guest_job(
        "sha256sum /var/lib/briard/move-probe; "
        f"{btrfs} scrub start -B /var/lib/briard > /dev/null 2>&1; echo SCRUB=\\$?; "
        f"echo ERRS=\\$({btrfs} device stats /var/lib/briard | grep -vc \\\" 0\\$\\\")"
    )
    print(out)
    assert f"{probe}_/var/lib/briard/move-probe" in out, f"the probe file changed across the move (was {probe}):\n{out}"
    assert "SCRUB=0_ERRS=0_" in out, f"the scrub or the device's error counters:\n{out}"

    # === A drive not there at a start: the start waits and makes nothing, and goes on once it is
    # back. Unmounted, the drive leaves its empty mount point: a start that made the disk it did
    # not find would make it there, and the guest would format it while the real one waits on the
    # unmounted drive. ===
    host.succeed("systemctl stop briard-agent")
    host.succeed("systemctl stop briard-guest.service")
    host.wait_until_fails("systemctl is-active briard-guest.service", timeout=300)
    host.succeed(f"umount {big}")
    since = now()
    start_agent()
    host.wait_until_succeeds(f"journalctl -u briard-agent --since='{since}' | grep -q 'cannot find its data disk at {to}/data.img'", timeout=120)
    host.sleep(15)
    host.fail(f"test -e {to}")
    host.fail("systemctl is-active briard-guest.service")
    host.succeed(f"mount /dev/vdb {big}")
    host.wait_until_succeeds(f"journalctl -u briard-agent --since='{since}' | grep -q 'the data disk is back at {to}/data.img'", timeout=60)
    wait_serving(since)
    out = guest("echo SUM=$(sha256sum /var/lib/briard/move-probe | cut -c1-64)", wait=15)
    assert f"SUM={probe}" in out, f"the probe file after the drive came back:\n{out}"
  '';
}
