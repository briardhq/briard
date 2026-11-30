# With the machine out of memory, the host agent restarts the app that holds the most over its
# peak, and leaves alone an app that is within it.
#
# The decision is unit-tested against readings somebody typed. This proves the readings and the
# act on a booted guest with the real agent: what an app holds is read from its unit's real
# cgroup and reaches the host, the host reads its own memory from the machine it runs on, and
# the restart goes through the guest's verbs to a unit that stops and starts.
#
# The app declares 16 MB as what it typically holds and a peak of 32, so its limit is 64 MB. The
# rig makes the machine run out the way that cannot be argued with: incompressible data in a
# tmpfs on the host, until it is under its floor, and the same in the guest, until it is under
# its growth floor. The guest then asks for a DIMM and is refused. For two and a half minutes,
# with the app within its peak, nothing must be restarted. Then a process in the app's cgroup
# takes 44 MB, over the peak and under the limit, and the agent must say so, restart the app and
# tell the household, once.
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
    host.succeed("truncate -s 3G /tmp/data.img")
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

    # ...then the guest: all but 200 MB of what it has available, under its growth floor of 256.
    out = guest('mkdir -p /run/hog && mount -t tmpfs -o size=2G hog /run/hog; a=$(awk "/^MemAvailable:/{print int(\\$2/1024)}" /proc/meminfo); head -c $((a - 200))M /dev/urandom > /run/hog/f; echo H""OG=$a', 25, r"HOG=\d+")
    print("the guest had", re.search(r"HOG=(\d+)", out).group(1), "MB available")
    wait_log("memory: the guest needs more memory at 768 MB and the host has none to give", 150)
    wait_log("alert open memory: Briard: out of memory to give", 30)
    # Two resources readings, a minute apart, and half of one more: the app holds a few MB, far
    # within its peak of 32, so with the machine out all that time nothing may be restarted.
    time.sleep(150)
    log = agent_log()
    assert "memory: restarting" not in log, "an app within its peak was restarted:\n" + "\n".join(l for l in log.splitlines() if "memory: " in l)
    assert f"memory: {svc} holds" not in log, "the app was read as over its peak before anything leaked"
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
    alert = re.search(rf"alert open app-memory:{svc}: (.*)", log)
    assert alert and "so Briard restarted it" in alert.group(1), f"the household was not told of the restart: {alert and alert.group(0)}"
    print(alert.group(0))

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
