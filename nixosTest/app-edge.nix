# An app's edge: its previous version to the candidate, through the real agent, as a household
# takes the update. One test per catalogued app, from two of its version files (catalog-fixture.nix
# `edge`): install the previous version, mark its data, upgrade through the real health gate,
# check the marker, then `briard app undo` to the point the upgrade took and check the data is
# from before it. An app that keeps no data of its own (Files shows other apps') has nowhere for
# a marker: its edge is the same install, upgrade and undo, read from the version that runs.
#
# It proves the release, not Briard (the platform's upgrade and undo are proven elsewhere:
# agent-install-undo, hass-upgrade): does this upstream version come up healthy over that one's
# data, and does going back still work. A household that skipped releases takes an untested jump;
# upstream migrations are built for that, and the free catalog accepts it.
#
# Failable both ways: the running version is read from the agent's status line (the accepted
# manifest's identity, no `!unhealthy` after it), never from what the test asked for; the marker
# written after the upgrade must be gone after the undo, so an undo that put nothing back fails.
# `app-edge-dummy-bad` runs this over the dummy's poisoning version: red by design, the proof the
# gate's verdict reaches the test.
{
  pkgs,
  guestDisk,
  agent,
  netWrap,
  dressBase,
  # A fixture whose base is the previous version and whose variant `next` is the candidate.
  fixture,
}:
let
  # Room for the guest's image store, from what the entry says it holds: the guest loads both
  # versions' images into its state disk at boot, before the agent grows that disk for an
  # install, so the rig makes it that size up front (the agent keeps a disk that exists), and the
  # host disk holds it.
  stateMB = 2048 + 4 * (fixture.installedSize / 1048576);
  diskMB = 10240 + stateMB;
in
pkgs.testers.runNixOSTest {
  name = "app-edge-${fixture.appName}";
  skipTypeCheck = true;

  nodes.host =
    { ... }:
    {
      virtualisation.memorySize = 6144;
      virtualisation.cores = 4;
      virtualisation.diskSize = diskMB;
      virtualisation.vlans = [ ];
      virtualisation.qemu.options = [ "-cpu" "host" ];
      environment.systemPackages = [ pkgs.qemu agent pkgs.iproute2 pkgs.curl pkgs.darkhttpd pkgs.socat ];

      systemd.services.briard-agent = {
        description = "Briard host agent (an app's edge)";
        wantedBy = [ ];
        path = [ pkgs.qemu pkgs.iproute2 pkgs.systemd ];
        serviceConfig = {
          ExecStart = "${agent}/bin/briard-agent run";
          Restart = "on-failure";
          RestartSec = 2;
        };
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
          # The rig pins its addresses rather than letting the agent draw them, so it pins the
          # pod pool too: an app on a private network installs nowhere without one.
          POD_SUBNET = "10.12.7";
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

    svc = "${fixture.appName}"
    # Where the app keeps its data, or None for an app that keeps none.
    data = ${if fixture.dataDir == null then "None" else "f\"/var/lib/briard/data/{svc}/${fixture.dataDir}\""}
    prev_id = open("${fixture}/catalog/${fixture.appName}.identity").read().strip()
    next_id = open("${fixture}/variants/next/catalog/${fixture.appName}.identity").read().strip()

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
    host.succeed("fallocate -l ${toString stateMB}M /tmp/state.img")
    host.succeed("mkdir -p /opt/briard/agent && cp -r ${dressBase}/. /opt/briard/agent/ && chmod -R u+w /opt/briard/agent")

    def publish(src):
        host.succeed(f"mkdir -p /srv/catalog && cp -rf {src}/. /srv/catalog/ && chmod -R u+w /srv/catalog")
    publish("${fixture}/catalog")
    host.succeed("systemd-run --unit=catalog --collect darkhttpd /srv/catalog --addr 127.0.0.1 --port 8098")
    host.wait_until_succeeds("curl -fsS http://127.0.0.1:8098/latest.json -o /dev/null", timeout=30)

    host.succeed("systemctl start briard-agent")
    try:
        host.wait_until_succeeds("journalctl -u briard-agent | grep -q CONVERGED", timeout=900)
        host.wait_until_succeeds("curl -fsS http://192.168.1.100/healthz", timeout=90)
    except Exception:
        print(host.succeed("tr -d '\\r' < /tmp/guest-serial.log | tail -80 || true"))
        raise

    def guest(line, wait=5):
        """One command line in the guest's root shell; its output, as the console relayed it."""
        host.succeed(f"(printf '\\n'; sleep 2; printf '%s\\n' '{line}'; sleep {wait}; printf '\\035') | briard-agent debug shell > /tmp/g.out 2>&1")
        return host.succeed("tr -d '\\r' < /tmp/g.out")

    def running(identity, timeout=300):
        """The agent's newest status line names this app at this identity, not unhealthy. The
        journal is read whole before it is searched (a `| grep -q` pipe fails under pipefail)."""
        host.wait_until_succeeds(
            "journalctl -u briard-agent -o cat > /tmp/j.txt && grep 'status node=' /tmp/j.txt | tail -1 > /tmp/s.txt "
            f"&& grep -qE ' apps=([^ ]*,)?{svc}@{identity}[, ]' /tmp/s.txt",
            timeout=timeout,
        )

    def markers():
        """Which of the two markers the app's data holds, read in one shell."""
        out = guest(f"echo B\"\"EFORE=$(cat {data}/.briard-edge-before 2>/dev/null) A\"\"FTER=$(cat {data}/.briard-edge-after 2>/dev/null) E\"\"ND")
        m = re.search(r"BEFORE=(\S*) AFTER=(\S*) END", out)
        assert m, f"no answer from the guest:\n{out}"
        return m.group(1), m.group(2)

    def counters(when):
        """The guest's cumulative CPU and pressure counters, before and after every install, pass
        or fail: steal tells a descheduled guest, PSI an I/O or CPU stall, and a passing install's
        delta is the baseline a failing one's is read against."""
        print(f"counters {when}:\n" + guest("cat /proc/uptime; head -1 /proc/stat; grep -H . /proc/pressure/cpu /proc/pressure/io /proc/pressure/memory"))

    def install():
        counters("before the install")
        # The guest's console from this install on: a guest that restarts mid-install takes its
        # journal with it, and the serial log is the one record that outlives the restart.
        mark = int(host.succeed("wc -c < /tmp/guest-serial.log").strip())
        rc, out = host.execute(f"briard-agent app install {svc} 2>&1")
        print(f"app install {svc}: rc={rc}\n{out}")
        counters(f"after the install (rc={rc})")
        if rc != 0:
            # Less the health polls, which are most of it and say nothing a status line does not.
            print(host.succeed(
                f"tail -c +{mark + 1} /tmp/guest-serial.log | tr -d '\\r' "
                "| grep -v -e 'GET /api/app/about' -e 'container health_status' -e 'status node=' | tail -1500"
            ))
            print(guest(f"dmesg | tail -40; free -m; systemctl status briard-stage --no-pager | head -5; journalctl -b --no-pager -u briard-stage -u briard-{svc}-app-image | tail -30", wait=10))
        return rc

    # Both versions' images are staged, loaded by the guest at boot beside everything else: an
    # install before the load is done finds no image and, with no registry here, cannot pull one.
    # Seconds for the dummy, minutes for two real images.
    for _ in range(120):
        if re.search(r"STAGED=yes", guest("echo S\"\"TAGED=$(test -s /run/briard/staged-images && echo yes)")):
            break
    else:
        print(guest("systemctl status briard-stage --no-pager | head -8; df -h / /var/tmp /var/lib/containers; free -m; dmesg | grep -i -E \"oom|killed\" | tail -5; journalctl -b --no-pager -u briard-stage | tail -15", wait=15))
        raise Exception("the guest never finished loading the staged images")

    # === The previous version, installed and healthy, with data of its own. ===
    assert install() == 0, "installing the previous version failed"
    running(prev_id)
    if data:
        guest(f"echo before > {data}/.briard-edge-before; sync -f /var/lib/briard; echo D\"\"ONE")
        assert markers() == ("before", ""), f"the marker did not land in the app's data: {markers()}"
    print(f"{svc}: the previous version runs ({prev_id})")

    # === The candidate, through the real health gate. ===
    publish("${fixture}/variants/next/catalog")
    assert install() == 0, "the upgrade to the candidate did not pass its health gate"
    running(next_id)
    if data:
        # The upgrade stopped the previous version cleanly, and the stop hook recorded it: the member
        # taken as the candidate started reads quiesced. A hook that cannot run leaves it crash.
        out = guest(f"echo C=$(ls -t /var/lib/briard/data/.snapshots/{svc}-start-*.json | head -1 | xargs grep -o \"consistency[^,]*\")")
        m = re.search(r"C=consistency\W+(\w+)", out)
        assert m and m.group(1) == "quiesced", f"the candidate's start member is not quiesced -- the stop hook did not record the clean stop:\n{out}"
        assert markers() == ("before", ""), f"the upgrade lost the previous version's data: {markers()}"
        guest(f"echo after > {data}/.briard-edge-after; sync -f /var/lib/briard; echo D\"\"ONE")
        assert markers() == ("before", "after"), f"the candidate's marker did not land: {markers()}"
    print(f"{svc}: the candidate runs over the previous version ({next_id})")

    # === And back: the point the upgrade took, restored. ===
    history = host.succeed(f"briard-agent app history {svc}")
    print(history)
    points = re.findall(r"^\s+(\S*app-update-before\S*)\s*$", history, re.M)
    assert points, f"the upgrade left no point to undo to:\n{history}"
    rc, out = host.execute(f"briard-agent app undo {points[-1]} 2>&1")
    print(f"app undo {points[-1]}: rc={rc}\n{out}")
    assert rc == 0, "the undo failed"
    running(prev_id)
    if data:
        assert markers() == ("before", ""), f"the undo did not put the previous data back: {markers()}"
    print(f"{svc}: undone to the previous version")
  '';
}
