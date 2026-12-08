# What an installed app is expected to hold is plugged into the guest before the app starts and
# goes back when it is not used; and with the machine out of memory, the host agent restarts the
# app that holds the most over its peak and leaves alone an app that is within it.
#
# The decisions are unit-tested against readings somebody typed. This proves the readings and
# the acts on a booted guest with the real agent: the DIMMs plugged at a launch, before the chain
# starts the app; what an app holds read from its unit's real cgroup and reaching the host; the
# host reading its own memory from the machine it runs on; and the restart going through the
# guest's verbs to a unit that stops and starts.
#
# One app, in two versions. The first declares that it typically holds 1100 MB and holds a few:
# a figure far too high. A fresh launch must boot at 768 MB as every launch does, hold 1536 MB
# (the system's share and the figure, in whole DIMMs) before the app starts, and give the newest
# DIMM back once the release's window has passed, three minutes here
# (BRIARD_MEMORY_SHRINK_WINDOW) and thirty as shipped.
#
# The second version declares 16 MB and a peak of 32, so its limit is 64 MB. The rig makes the
# machine run out the way that cannot be argued with: incompressible data in a tmpfs on the
# host, until it is under its floor, and the same in the guest, until it is under its growth
# floor. The guest then asks for a DIMM and is refused. For two and a half minutes, with the app
# within its peak, nothing must be restarted. Then a process in the app's cgroup takes 44 MB,
# over the peak and under the limit, and the agent must say so, restart the app and tell the
# household, once.
{ pkgs, guestDisk, agent, netWrap, dressBase, fixture }:
pkgs.testers.runNixOSTest {
  name = "agent-app-memory";
  skipTypeCheck = true;

  nodes.host =
    { ... }:
    {
      # 4 GB of host: its floor is 15%, about 585 MB.
      virtualisation.memorySize = 4096;
      virtualisation.cores = 4;
      virtualisation.diskSize = 10240;
      virtualisation.vlans = [ ];
      virtualisation.qemu.options = [ "-cpu" "host" ];
      environment.systemPackages = [ pkgs.qemu agent pkgs.iproute2 pkgs.curl pkgs.darkhttpd ];

      systemd.services.briard-agent = {
        description = "Briard host agent (app memory proof)";
        wantedBy = [ ];
        path = [ pkgs.qemu pkgs.iproute2 pkgs.systemd ];
        serviceConfig.ExecStart = "${agent}/bin/briard-agent run";
        environment = {
          QEMU = "${pkgs.qemu}/bin/qemu-system-x86_64";
          ACCEL = "kvm:tcg";
          GUEST_IMAGE = "/tmp/guest.qcow2";
          UPDATE_BASE = "/opt/briard/agent";
          DATA_DISK = "/tmp/data.img";
          STATE_DISK = "/tmp/state.img";
          CONTROL_SOCK = "/run/briard-ctl.sock";
          NODE = "guest";
          SYSTEM_TAP = "sys0";
          SYSTEM_DEV = "eth1";
          SYSTEM_CIDR = "10.0.0.1/24";
          SYSTEM_HOST_CIDR = "10.0.0.129/32";
          WITNESS_CIDR = "10.11.9.2/24";
          SERVICE_TAP = "svc0";
          WITNESS_TAP = "briard-priv0";
          VIP_DEV = "eth2";
          VIP_ADDR = "192.168.1.100/24";
          NET_MODE = "macvtap";
          NET_WRAP_BIN = "${netWrap}/bin/briard-net-wrap";
          STATUS_EVERY = "2s";
          GUEST_SERIAL = "/tmp/guest-serial.log";
          CATALOG_URL = "http://127.0.0.1:8098/latest.json";
          UPDATE_KEYRING = "/srv/catalog/keyring.pem";
          # The removal's window, three minutes here and thirty as shipped: see the head of this file.
          BRIARD_MEMORY_SHRINK_WINDOW = "3m";
        };
      };
    };

  testScript = ''
    import re
    import time

    svc = "${fixture.appName}"
    unit = f"briard-{svc}-${fixture.container}.service"

    def agent_log():
        return host.succeed("journalctl -u briard-agent -o cat")

    def wait_log(pattern, timeout):
        try:
            host.wait_until_succeeds(f"journalctl -u briard-agent -o cat | grep -qE '{pattern}'", timeout=timeout)
        except Exception:
            print(host.succeed("journalctl -u briard-agent -o cat | grep -E 'memory: |alert ' | tail -30 || true"))
            raise

    # One command line in the guest's root shell, and what came back. A session opened right after
    # another closed can find the console not yet ready and have its line lost; nothing ran then,
    # so it is typed again, until the output carries the marker. The console echoes the typed
    # line, so a marker is split by a "" there and whole only in the output.
    def guest(line, wait, marker):
        out = ""
        for _ in range(4):
            host.succeed(f"(printf '\\n'; sleep 3; printf '%s\\n' '{line}'; sleep {wait}; printf '\\035') | briard-agent debug shell > /tmp/g.out 2>&1")
            out = host.succeed("tr -d '\\r' < /tmp/g.out")
            if re.search(marker, out):
                return out
            time.sleep(10)
        raise Exception(f"no answer from the guest:\n{out}")

    host.wait_for_unit("multi-user.target")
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
    host.succeed("mkdir -p /srv/catalog && cp -rf ${fixture}/catalog/. /srv/catalog/ && chmod -R u+w /srv/catalog")
    host.succeed("systemd-run --unit=catalog --collect darkhttpd /srv/catalog --addr 127.0.0.1 --port 8098")
    host.wait_until_succeeds("curl -fsS http://127.0.0.1:8098/latest.json -o /dev/null", timeout=30)

    host.succeed("systemctl start briard-agent")
    try:
        host.wait_until_succeeds("journalctl -u briard-agent | grep -q CONVERGED", timeout=900)
        host.wait_until_succeeds("curl -fsS http://192.168.1.100/healthz", timeout=90)
    except Exception:
        print(host.succeed("tr -d '\\r' < /tmp/guest-serial.log | tail -80 || true"))
        raise

    rc, out = host.execute(f"briard-agent app install {svc} 2>&1")
    print(f"install: rc={rc}\n{out}")
    assert rc == 0, f"installing the app failed (rc={rc}):\n{out}"
    host.wait_until_succeeds("curl -fsS http://192.168.1.100/healthz", timeout=90)

    # === A fresh launch: 768 MB at boot, the app's figure plugged before the app starts. ===
    # The agent stopped and then the guest, so the agent's next start launches one.
    host.succeed("systemctl stop briard-agent.service")
    host.succeed("systemctl stop briard-guest.service")
    cursor = host.succeed("journalctl -u briard-agent -n1 --show-cursor | sed -n 's/^-- cursor: //p'").strip()
    def since():
        return host.succeed(f"journalctl -u briard-agent -o cat --after-cursor='{cursor}'")
    host.succeed("systemctl start briard-agent")
    try:
        host.wait_until_succeeds(f"journalctl -u briard-agent -o cat --after-cursor='{cursor}' | grep -q CONVERGED", timeout=900)
    except Exception:
        print(host.succeed("tr -d '\\r' < /tmp/guest-serial.log | tail -80 || true"))
        raise
    argv = host.succeed("tr '\\0' ' ' < /proc/$(pgrep -f guest.qcow2 | head -1)/cmdline")
    assert re.search(r"-m 768,slots=\d+,maxmem=\d+M", argv), f"the guest was not launched at 768 MB with room to grow: {argv}"
    log = since()
    plugged = log.find("memory: the guest holds 1536 MB for its apps before they start (1484 MB expected)")
    assert 0 <= plugged < log.find("CONVERGED"), "the app's memory was not plugged before the chain started:\n" + "\n".join(l for l in log.splitlines() if "memory: " in l or "CONVERGED" in l)
    print("launched at 768 MB, and 1536 MB held before the app started")
    host.wait_until_succeeds("curl -fsS http://192.168.1.100/healthz", timeout=120)

    # === The figure was far too high: the newest DIMM goes back after the window. ===
    try:
        host.wait_until_succeeds(f"journalctl -u briard-agent -o cat --after-cursor='{cursor}' | grep -q 'memory: the guest gave back 256 MB and is at 1280 MB'", timeout=500)
    except Exception:
        print(host.succeed("journalctl -u briard-agent -o cat | grep -E 'memory: | mem=' | tail -12 || true"))
        raise
    asked = re.search(r"memory: asking the guest for (\S+) back: .* for (\S+),", since())
    assert asked and asked.group(1) == "briard-movable-dimm2" and asked.group(2) == "3m0s", f"not the newest DIMM after its window: {asked and asked.group(0)}"
    print(asked.group(0))

    # === The second version: 16 MB typical, a peak of 32. ===
    host.succeed("cp -rf ${fixture}/variants/lean/catalog/. /srv/catalog/ && chmod -R u+w /srv/catalog")
    rc, out = host.execute(f"briard-agent app install {svc} 2>&1")
    print(f"install of the second version: rc={rc}\n{out}")
    assert rc == 0, f"installing the second version failed (rc={rc}):\n{out}"
    host.wait_until_succeeds("curl -fsS http://192.168.1.100/healthz", timeout=90)

    # === The machine runs out, with the app within its peak: nobody is restarted. ===
    # The host first, so the guest that asks next is refused: all but 400 MB of what it has
    # available, under its floor of 15%.
    out = host.succeed(
        "mkdir -p /mnt/hog && mount -t tmpfs -o size=3800M hog /mnt/hog && "
        "a=$(awk '/^MemAvailable:/{print int($2/1024)}' /proc/meminfo) && head -c $((a - 400))M /dev/urandom > /mnt/hog/f && "
        "echo was=$a now=$(awk '/^MemAvailable:/{print int($2/1024)}' /proc/meminfo) total=$(awk '/^MemTotal:/{print int($2/1024)}' /proc/meminfo)"
    )
    print(f"the host: {out.strip()}")
    now, total = int(re.search(r"now=(\d+)", out).group(1)), int(re.search(r"total=(\d+)", out).group(1))
    assert now < max(512, total * 15 // 100), f"the host is not under its floor: {out}"

    # A host under its floor is given back at once what the guest has room for, a DIMM a
    # reading. That is left to finish before the guest is filled: a DIMM asked for while the
    # guest's memory is being taken has nowhere to put what it held.
    time.sleep(130)

    # ...then the guest: all but 200 MB of what it has available, under its growth floor of 256.
    out = guest('mkdir -p /run/hog && mount -t tmpfs -o size=2G hog /run/hog; a=$(awk "/^MemAvailable:/{print int(\\$2/1024)}" /proc/meminfo); head -c $((a - 200))M /dev/urandom > /run/hog/f; echo H""OG=$a', 25, r"HOG=\d+")
    print("the guest had", re.search(r"HOG=(\d+)", out).group(1), "MB available")
    wait_log("memory: the guest needs more memory at [0-9]+ MB and the host has none to give", 150)
    wait_log("alert open memory: Briard: out of memory to give", 30)
    # Two resources readings, a minute apart, and half of one more: the app holds a few MB, far
    # within its peak of 32, so with the machine out all that time nothing may be restarted.
    time.sleep(150)
    log = agent_log()
    assert "memory: restarting" not in log, "an app within its peak was restarted:\n" + "\n".join(l for l in log.splitlines() if "memory: " in l)
    assert f"memory: {svc} holds" not in log, "the app was read as over a peak before anything leaked"
    print("out of memory for 150 s with the app within its peak: nothing restarted")

    # === The app goes over its peak: it is said, the app is restarted, the household is told. ===
    # A process in a child of the unit's cgroup, where a leaking container's own would be, takes
    # 44 MB and keeps it: tail holds a line until it ends, and this one does not.
    started = guest(f'echo S""TART=$(systemctl show -p ActiveEnterTimestampMonotonic --value {unit})', 4, r"START=\d+")
    started = re.search(r"START=(\d+)", started).group(1)
    guest(
        f'cg=$(systemctl show -p ControlGroup --value {unit}); mkdir -p /sys/fs/cgroup$cg/leak; '
        'setsid sh -c "echo \\$\\$ > /sys/fs/cgroup$cg/leak/cgroup.procs && (head -c 44M /dev/zero; sleep 3600) | tail" </dev/null >/dev/null 2>&1 & '
        'sleep 3; echo L""EAK=$(cat /sys/fs/cgroup$cg/memory.stat | awk "/^anon /{print int(\\$2/1048576)}")',
        8, r"LEAK=\d+")
    wait_log(f"memory: restarting {svc}: this machine is out of memory", 200)
    wait_log(f"memory: restarted {svc}", 180)
    log = agent_log()
    m = re.search(rf"memory: {svc} holds (\d+) MB, over its peak of 32 MB", log)
    assert m and 40 <= int(m.group(1)) <= 64, f"the app's reading over its peak is not the leak's 44 MB and its own: {m and m.group(0)}"
    print(m.group(0))
    print(re.search(rf"memory: restarting {svc}: .*", log).group(0))
    # The household is told at the restart, not a reading later.
    wait_log(f"alert open app-memory:{svc}: ", 20)
    log = agent_log()
    alert = re.search(rf"alert open app-memory:{svc}: (.*)", log)
    assert alert and "so Briard restarted it" in alert.group(1), f"the household was not told of the restart: {alert and alert.group(0)}"
    print(alert.group(0))

    # ...and all the while the machine was out, the notice that it has no memory to give stood: a
    # guest still being refused is not back to normal for being small.
    out_of = log[log.index("alert open memory: Briard: out of memory to give"):log.index(f"memory: restarted {svc}")]
    assert "alert resolved memory" not in out_of, "the out-of-memory notice closed while the machine was still out"

    # The unit did start again, and what the leak held went with it.
    out = guest(f'echo S""TART=$(systemctl show -p ActiveEnterTimestampMonotonic --value {unit}); cg=$(systemctl show -p ControlGroup --value {unit}); [ -d /sys/fs/cgroup$cg/leak ] && echo L""EAK=there || echo L""EAK=gone', 5, r"START=\d+")
    assert re.search(r"START=(\d+)", out).group(1) != started, "the unit's start time did not change: it was not restarted"
    assert "LEAK=gone" in out, f"the leak outlived the restart:\n{out}"
    host.wait_until_succeeds("curl -fsS http://192.168.1.100/healthz", timeout=120)

    # Once: the app that was restarted is within its peak again, and nothing else was touched.
    assert agent_log().count("memory: restarting") == 1, "more than one restart"
    print(host.succeed("journalctl -u briard-agent -o cat | grep -E 'memory: |alert ' | tail -20"))
  '';
}
