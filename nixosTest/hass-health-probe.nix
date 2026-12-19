# Which signal says Home Assistant is broken? A discovery probe, run by hand.
#
# The history marks an event red when the app is unhealthy after it, and the signal, the per-app
# probe (`/manifest.json`), is in doubt: recovery mode keeps the frontend serving. This rig breaks
# Home Assistant one way at a time and records every candidate signal, so the choice rests on
# evidence:
#   - the HTTP endpoint, `/manifest.json` (the healthPath): status and latency;
#   - `/api/config`: `state`, `recovery_mode`, `safe_mode`, and its status code;
#   - config entries by state (`loaded`, `setup_error`, `setup_retry`, ...);
#   - ERROR lines in `/api/error_log`, and the live `.corrupt.` files;
#   - the container unit: active state and restart count.
# The faults include a config-entry integration that fails or is not ready, and a real event-loop
# spin during setup and after the start.
#
# Each fault starts from the same known-good copy (a btrfs snapshot of the data once Home
# Assistant is up), is injected, then gets a converge-shaped restart and a 3-minute window.
# health-probe.py does the work; this file stands Home Assistant up, takes the copy, prints the
# matrix, and asserts the baseline is healthy on every signal (a probe whose control is broken
# measures nothing) and that a crash is restarted.
{ pkgs, guestModule, fixture }:

let
  h = import ./lib.nix { inherit pkgs guestModule; };
  # HA's address and readiness path come from its fixture's manifest, never restated here.
  ha = "http://127.0.0.1:${toString fixture.port}";
  driver = ./health-probe.py;

  node = h.mkNode {
    fixtures = [ fixture ];
    resource = h.mkResource [ { name = "node1"; id = 0; } ];
  };
in
pkgs.testers.runNixOSTest {
  name = "hass-health-probe";

  nodes.node1 =
    { ... }:
    {
      imports = [ node ];
      environment.systemPackages = [ pkgs.python3 ];
      virtualisation.memorySize = 3072;
      virtualisation.diskSize = 10240;
    };

  skipTypeCheck = true;

  testScript = ''
    ${h.fixtureHelpers}
    import json

    node1.start()
    node1.wait_for_unit("multi-user.target")
    node1.wait_for_unit("briard-test-fixture-install.service", timeout=600)
    node1.succeed("modprobe drbd")
    node1.succeed("briard-test-storage --seed")
    name_the_flock(node1)
    node1.succeed("systemctl start drbd-reactor.service")
    node1.wait_until_succeeds("drbdadm role r0 | grep -q Primary", timeout=60)
    node1.wait_until_succeeds("systemctl is-active briard-primary-storage.service", timeout=120)
    node1.wait_until_succeeds("test -S /run/briard/agent.sock", timeout=60)

    dataroot = install_fixture(node1)
    node1.wait_until_succeeds("curl -fsS -o /dev/null ${ha}${fixture.healthPath}", timeout=300)

    # Up means the briard integration is set up too -- its view exists only then, which is later
    # than the HTTP endpoint answering (hass-payload records the trap).
    token = node1.succeed("cat /run/briard/home-assistant/token").strip()
    node1.wait_until_succeeds(
        "curl -fsS -X POST ${ha}/auth/token "
        f"-d grant_type=refresh_token -d refresh_token={token} "
        "| sed 's/.*\"access_token\":\"\\([^\"]*\\)\".*/\\1/' "
        "| xargs -I{} curl -fsS -o /dev/null -X POST -H 'Authorization: Bearer {}' "
        "-H 'Content-Type: application/json' -d '{\"hold\":false}' ${ha}/api/briard/quiesce",
        timeout=300,
    )

    # The known-good copy, taken with Home Assistant stopped so every fault starts from the same
    # flushed state. Stopping the container releases the subvolume's bind; the pod stays up.
    units = fixture_units(node1)
    # Home Assistant's own container, wherever the entry lists the units of its others.
    app_unit = "briard-${fixture.appName}-${fixture.container}.service"
    node1.succeed(f"systemctl stop {app_unit}")
    node1.succeed(f"btrfs subvolume snapshot {dataroot} /var/lib/briard/.probe-pristine")

    out = node1.succeed("python3 ${driver} 2>/tmp/health-probe.log", timeout=5400)
    print(node1.succeed("cat /tmp/health-probe.log"))
    matrix = json.loads(out.strip().splitlines()[-1])

    print("fault                      http 1st200  http%60s  restarts  unit        auth  api  state     recovery safe  errors  corrupt  entries")
    for fault, r in matrix.items():
        last = r["last"]
        print(
            f"{fault:<26} {str(r['http_first_200_s']):>9}  {r['http_200_share_last_60s']:>8}  {r['restarts']:>8}  "
            f"{last.get('unit', '?'):<10}  {str(last.get('auth')):<5} {str(last.get('api_status')):<4} {str(last.get('state')):<9} "
            f"{str(last.get('recovery')):<8} {str(last.get('safe')):<5} {str(last.get('errors')):>6}  {len(last.get('corrupt') or []):>7}  "
            f"{last.get('entries')}"
        )

    base = matrix["baseline"]["last"]
    assert matrix["baseline"]["http_200_share_last_60s"] == 1 and base.get("auth") and str(base.get("state")).upper() == "RUNNING" \
        and not base.get("recovery"), f"the control is not healthy, so nothing above means anything: {matrix['baseline']}"

    # A crashed Home Assistant is restarted: the one product claim this probe carries. Under the
    # default exit policy of quadlet the pod goes down with its container, systemd stops the unit
    # as its dependent, and Restart=always never fires; the pod's ExitPolicy=continue prevents it.
    crash = matrix["custom-crash"]
    assert crash["restarts"] > 0, f"a crashed Home Assistant was not restarted: {crash}"
  '';
}
