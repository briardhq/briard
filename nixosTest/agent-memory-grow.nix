# The host agent grows its guest's memory on its own when the guest runs short, and takes the
# memory back once the guest has had room to spare.
#
# The real agent boots the real guest disk at 1 GB under nested QEMU, with room to grow
# (-m 1024,slots=…,maxmem=…). The test makes the guest short the one way that cannot be argued
# with (incompressible data in a tmpfs: neither page cache nor anything zram can shrink), twice,
# and does nothing else. The agent must decide on its own: MemAvailable below the floor on one
# reading, taken at every cycle, a DIMM of 256 MB hot-added over QMP each time, and the guest
# kernel counting it (MemTotal, as the host's status line reports it). With the second DIMM the
# guest holds a pair, and with a pair one more zram device.
#
# Then the test frees the data and again does nothing else. The agent must decide that too: room
# for a DIMM to go, for the whole of its window, then the DIMM asked for by name, the guest's
# kernel letting go of it, and the RAM behind it handed back to the host, which is read where the
# household would read it, in QEMU's own resident memory. The first DIMM to go breaks the pair,
# so the pair's zram device goes before it. That the guest could let go is the other half under
# test: the host named the zone before it plugged each DIMM, and the guest's kernel onlined all
# of it movable.
#
# The window is three minutes here (BRIARD_MEMORY_SHRINK_WINDOW) and thirty as shipped, which
# would be three quarters of this test spent idle. What is asserted is that the agent waited the
# window it was given, counted from its first reading with room: not sooner, and not a sample
# later. That the shipped window outlasts growth's is a unit test's to hold.
{ pkgs, guestDisk, agent, netWrap, dressBase }:
let
  # Typed into the guest's root shell (the debug console), one line at a time. It leaves ~200 MB
  # available -- under the 256 MB floor and over half of it, so one DIMM is the answer -- and
  # prints what it found, as HOG=<MB available before>.
  hog = pkgs.writeText "hog.sh" ''
    mkdir -p /run/hog && mount -t tmpfs -o size=2G hog /run/hog
    a=$(awk '/^MemAvailable:/{print int($2/1024)}' /proc/meminfo); head -c $((a - 200))M /dev/urandom > /run/hog/f; echo HOG=$a
  '';
  # Typed the same way once the guest has grown: as much again as the DIMM brought, so the guest
  # is short by the same amount a second time.
  hog2 = pkgs.writeText "hog2.sh" ''
    head -c 250M /dev/urandom > /run/hog/h; echo HOG2
  '';
  # Typed once the guest holds two DIMMs. It says how many zram devices the guest swaps to, frees
  # both hogs and runs the guest's memory through the DIMMs (the kernel fills its movable zone
  # first, and with the hogs gone the guest stays above its floor, so it is not grown again), so
  # QEMU holds the DIMMs' pages for real, says how much of the guest is movable, and frees it.
  churn = pkgs.writeText "churn.sh" ''
    echo SWAPS=$(grep -c zram /proc/swaps)
    rm -f /run/hog/f /run/hog/h; head -c 450M /dev/urandom > /run/hog/g; awk '/^Node/{z=$4} /present /{if (z == "Movable") print "MOVABLE_PAGES=" $2}' /proc/zoneinfo
    rm -f /run/hog/g; echo FREED
  '';
  # Typed after the first DIMM has gone back.
  swaps = pkgs.writeText "swaps.sh" ''
    echo SWAPS=$(grep -c zram /proc/swaps)
  '';
in
pkgs.testers.runNixOSTest {
  name = "agent-memory-grow";
  skipTypeCheck = true;

  nodes.host =
    { ... }:
    {
      # 4 GB of host: its floor is 15%, so with the guest at 1 GB it has a step to give and
      # keeps its floor after it.
      virtualisation.memorySize = 4096;
      virtualisation.cores = 4;
      virtualisation.diskSize = 10240;
      virtualisation.vlans = [ ];
      virtualisation.qemu.options = [ "-cpu" "host" ];
      environment.systemPackages = [ pkgs.qemu agent pkgs.iproute2 pkgs.curl ];
    };

  testScript = ''
    import re
    import time

    # Lines typed into the guest's root shell, and what came back. A session opened right after
    # another closed can find the console not yet ready and have its lines lost; nothing ran then,
    # so it is opened again, until the output carries the marker. No pattern here is anchored to a
    # line's start: the shell puts a control sequence before what a command prints.
    def guest_shell(script, wait, marker):
        out = ""
        for _ in range(4):
            host.succeed(f"(printf '\\n'; sleep 4; cat {script}; sleep {wait}; printf '\\035') | briard-agent debug shell > /tmp/shell.out 2>&1")
            out = host.succeed("cat /tmp/shell.out")
            if re.search(marker, out, re.M):
                return out
            time.sleep(10)
        return out
    from datetime import datetime

    host.wait_for_unit("multi-user.target")
    # The shipped NIC contract, as agent-bringup lays it down (see there for why all three).
    host.succeed(
        "ip link add parent type veth peer name parent_peer && ip link set parent_peer up && ip link set parent up && "
        "ip link add link parent name sys0 type macvtap mode bridge && ip link set sys0 up && "
        "ip link add link parent name svc0 type macvtap mode bridge && ip link set svc0 up && "
        "ip tuntap add briard-priv0 mode tap && ip addr add 10.11.9.1/24 dev briard-priv0 && ip addr add 10.0.0.129/32 dev briard-priv0 && ip link set briard-priv0 up"
    )
    host.succeed("ln -s ${guestDisk}/nixos.qcow2 /tmp/guest.qcow2")
    # The size a node makes its data volume at: a smaller one is grown by the node itself.
    host.succeed("truncate -s 4G /tmp/data.img")
    # The state disk at the size an install makes it: a start never makes a disk.
    host.succeed("fallocate -l 1024M /tmp/state.img")
    host.succeed("mkdir -p /opt/briard/agent && cp -r ${dressBase}/. /opt/briard/agent/ && chmod -R u+w /opt/briard/agent")
    host.succeed(
        "systemd-run --unit=briard-agent --collect "
        "--setenv=PATH=/usr/sbin:/usr/bin:/sbin:/bin:/run/current-system/sw/bin:/run/wrappers/bin "
        "--setenv=QEMU=${pkgs.qemu}/bin/qemu-system-x86_64 --setenv=ACCEL=kvm:tcg "
        "--setenv=UPDATE_BASE=/opt/briard/agent "
        "--setenv=GUEST_IMAGE=/tmp/guest.qcow2 --setenv=DATA_DISK=/tmp/data.img --setenv=STATE_DISK=/tmp/state.img "
        "--setenv=CONTROL_SOCK=/run/briard-ctl.sock --setenv=NODE=guest --setenv=GUEST_SERIAL=/tmp/guest-console.log "
        "--setenv=SYSTEM_TAP=sys0 --setenv=SYSTEM_DEV=eth1 --setenv=SYSTEM_CIDR=10.0.0.1/24 --setenv=SYSTEM_HOST_CIDR=10.0.0.129/32 --setenv=WITNESS_CIDR=10.11.9.2/24 --setenv=SERVICE_TAP=svc0 --setenv=WITNESS_TAP=briard-priv0 "
        "--setenv=STATUS_EVERY=2s "
        "--setenv=VIP_DEV=eth2 --setenv=VIP_ADDR=192.168.1.100/24 "
        "--setenv=NET_MODE=macvtap --setenv=NET_WRAP_BIN=${netWrap}/bin/briard-net-wrap "
        "--setenv=MEMORY_MB=1024 "
        # The removal's window, three minutes here and thirty as shipped: see the head of this file.
        "--setenv=BRIARD_MEMORY_SHRINK_WINDOW=3m "
        "${agent}/bin/briard-agent run"
    )
    try:
        host.wait_until_succeeds("journalctl -u briard-agent | grep -q CONVERGED", timeout=900)
    except Exception:
        print(host.succeed("tr -d '\\r' < /tmp/guest-console.log | tail -80 || true"))
        raise

    # Launched with room to grow: the boot size, then slots and the address space above it.
    argv = host.succeed("tr '\\0' ' ' < /proc/$(pgrep -f guest.qcow2 | head -1)/cmdline")
    m = re.search(r"-m (\S+)", argv)
    assert m and re.fullmatch(r"1024,slots=\d+,maxmem=\d+M", m.group(1)), f"-m is {m and m.group(1)!r}: no room to grow"
    print(f"launched with -m {m.group(1)}")

    # The newest status line's ` mem=<avail>/<total>k`: the guest's own numbers, via the verb.
    last_mem = "journalctl -u briard-agent -o cat | grep -o ' mem=[0-9]*/[0-9]*' | tail -1 | cut -d= -f2"
    def mem_mb():
        avail, total = host.succeed(last_mem).strip().split("/")
        return int(avail) >> 10, int(total) >> 10

    host.wait_until_succeeds(f"test -n \"$({last_mem})\" && test \"$({last_mem} | cut -d/ -f2)\" -gt 0", timeout=60)
    avail0, total0 = mem_mb()
    print(f"before: available {avail0} MB of {total0} MB")

    host.succeed("(printf '\\n'; sleep 2; cat ${hog}; sleep 40; printf '\\035') | briard-agent debug shell > /tmp/hog.out 2>&1")
    hog_out = host.succeed("cat /tmp/hog.out")
    assert re.search(r"HOG=\d+", hog_out), f"the guest was not made short of memory:\n{hog_out}"
    # The agent's own decision, on the reading that shows the guest short: one step, logged, its
    # size read off the VM, and the reading it grew on under the 256 MB floor.
    host.wait_until_succeeds("journalctl -u briard-agent -o cat | grep -q 'memory: grew the guest to 1280 MB'", timeout=120)
    print(host.succeed("journalctl -u briard-agent -o cat | grep 'memory: '"))
    def stamp(line):
        return datetime.strptime(line[:19], "%Y/%m/%d %H:%M:%S")
    lines = host.succeed("journalctl -u briard-agent -o cat").splitlines()
    grew = [l for l in lines if "memory: grew the guest to" in l]
    assert len(grew) == 1, f"the guest was grown {len(grew)} times for one shortage: {grew}"
    m = re.search(r"available was (\d+) MB of", grew[0])
    assert m and int(m.group(1)) < 256, f"the guest was grown on a reading that was not short: {grew[0]}"
    # ...and it did not wait: the status line carries each cycle's reading (every 2 s here), so the
    # first one under the floor is when the agent could first know, and the step is in that cycle
    # or the next.
    short = next(l for l in lines if (s := re.search(r" mem=(\d+)/", l)) and 0 < int(s.group(1)) < 256 << 10)
    late = (stamp(grew[0]) - stamp(short)).total_seconds()
    print(f"short from {short[:19]}, grown at {grew[0][:19]}: {late:.0f} s")
    assert late <= 5, f"the agent grew the guest {late:.0f} s after its first reading under the floor, more than two cycles"

    # ...and the guest's kernel counts it: MemTotal up by (nearly exactly) one step.
    host.wait_until_succeeds(f"test \"$({last_mem} | cut -d/ -f2)\" -ge {(total0 + 245) << 10}", timeout=120)
    avail1, total1 = mem_mb()
    print(f"after: available {avail1} MB of {total1} MB (was {avail0} of {total0})")

    # Short again by as much: a second DIMM, and with it a pair.
    assert "HOG2" in guest_shell("${hog2}", 30, r"HOG2"), "the guest was not made short a second time"
    host.wait_until_succeeds("journalctl -u briard-agent -o cat | grep -q 'memory: grew the guest to 1536 MB'", timeout=120)
    host.wait_until_succeeds(f"test \"$({last_mem} | cut -d/ -f2)\" -ge {(total0 + 490) << 10}", timeout=120)
    print(host.succeed("journalctl -u briard-agent -o cat | grep 'memory: '"))
    assert "zram did not follow" not in host.succeed("journalctl -u briard-agent -o cat"), "the guest's zram did not follow its DIMMs"

    # ---- ...and the memory goes back ----
    # A pair of DIMMs is one more zram device; both DIMMs are the guest's movable zone (512 MB of
    # 4 KB pages), and nothing else is.
    churn_out = guest_shell("${churn}", 60, r"FREED")
    m = re.search(r"SWAPS=(\d+)", churn_out)
    assert m and int(m.group(1)) == 2, f"the guest with a pair of DIMMs does not swap to two zram devices:\n{churn_out}"
    m = re.search(r"MOVABLE_PAGES=(\d+)", churn_out)
    assert m and int(m.group(1)) == 512 * 256, f"the DIMMs were not onlined movable:\n{churn_out}"
    assert "FREED" in churn_out, f"the guest's memory was not freed:\n{churn_out}"

    # QEMU's resident memory, on the host: the largest process of the launch is QEMU itself.
    qemu_rss = "for p in $(pgrep -f guest.qcow2); do awk '/^VmRSS:/{print int($2/1024)}' /proc/$p/status; done | sort -n | tail -1"
    rss1 = int(host.succeed(qemu_rss))
    # Room for the newest DIMM to go, by the agent's own reading: what is available, less the
    # DIMM, is twice the 256 MB floor.
    host.wait_until_succeeds(f"test \"$({last_mem} | cut -d/ -f1)\" -ge {(256 + 2 * 256) << 10}", timeout=180)
    print(f"freed: available {mem_mb()[0]} MB of {mem_mb()[1]} MB, QEMU resident {rss1} MB")

    # The agent's own decision, after its window: the newest DIMM asked for by the name that says
    # it is movable, gone, and the RAM behind it freed -- the size read off the VM.
    host.wait_until_succeeds("journalctl -u briard-agent -o cat | grep -q 'memory: the guest gave back 256 MB and is at 1280 MB'", timeout=600)
    print(host.succeed("journalctl -u briard-agent -o cat | grep 'memory: '"))

    # ...and it waited the window: from the first reading with room for the DIMM to go, to the
    # asking. A status line carries each cycle's reading, so the first one with room is when the
    # room appeared, to within 2 s. A removal's clocks run on the resources sample, once a minute:
    # the window starts on the next sample after that and the asking falls on the sample that
    # completes it, so the wait is the window and at most two samples more.
    lines = host.succeed("journalctl -u briard-agent -o cat").splitlines()
    asked = [l for l in lines if "memory: asking the guest for briard-movable-dimm1 back" in l]
    assert len(asked) == 1 and "for 3m0s" in asked[0], f"the newest DIMM was not asked for once, after the 3-minute window: {asked}"
    grown = next(i for i, l in enumerate(lines) if "memory: grew the guest to 1536 MB" in l)
    room = next(l for l in lines[grown:] if (m := re.search(r" mem=(\d+)/", l)) and int(m.group(1)) >= (256 + 2 * 256) << 10)
    waited = (stamp(asked[0]) - stamp(room)).total_seconds()
    print(f"room from {room[:19]}, asked at {asked[0][:19]}: waited {waited:.0f} s")
    assert 178 <= waited <= 310, f"the agent waited {waited:.0f} s for a 180 s window"
    # The pair was broken, so its zram device went first: the guest swaps to the one it booted with.
    assert "stays for now" not in host.succeed("journalctl -u briard-agent -o cat"), "the guest kept the pair's zram device"
    m = re.search(r"SWAPS=(\d+)", guest_shell("${swaps}", 5, r"SWAPS=\d"))
    assert m and int(m.group(1)) == 1, f"the pair's zram device did not go with the DIMM that broke the pair: {m and m.group(0)}"

    # The other DIMM follows, on its own clock: at the same window's end if it had room for both
    # to go all along, a window later if not.
    host.wait_until_succeeds("journalctl -u briard-agent -o cat | grep -q 'memory: the guest gave back 256 MB and is at 1024 MB'", timeout=480)
    print(host.succeed("journalctl -u briard-agent -o cat | grep 'memory: '"))

    # The guest's kernel counts them gone, the host has the memory, and the guest is still served:
    # its status lines keep coming, with the size it booted at.
    host.wait_until_succeeds(f"test \"$({last_mem} | cut -d/ -f2)\" -le {(total0 + 20) << 10}", timeout=180)
    rss2 = int(host.succeed(qemu_rss))
    avail2, total2 = mem_mb()
    print(f"back: available {avail2} MB of {total2} MB, QEMU resident {rss2} MB (was {rss1})")
    assert rss1 - rss2 >= 300, f"QEMU's resident memory fell {rss1} -> {rss2} MB: the host did not get the DIMMs' memory back"
    assert avail2 >= 256, f"the guest was left with {avail2} MB available, under its growth floor"
  '';
}
