# Test-script helpers for the install rigs: tether as the agent installs it on the host. The binary
# is the release's own, pinned in outputs.nix. Spliced in after multicast-receive.nix, whose
# guest_shell it uses.
{ pkgs }:
''
    import json

    # A stock host's /etc/systemd/system and /etc/udev/rules.d are directories, and tether's own
    # install writes to both. NixOS links them into the store, so they are replaced by copies here;
    # briard's own units keep going where BRIARD_UNIT_DIR says.
    def stock_etc():
        for d in ("/etc/systemd/system", "/etc/udev/rules.d"):
            host.succeed(f"mkdir -p {d} && src=$(readlink -f {d}) && cp -a $src /root/stock-etc && chmod -R u+w /root/stock-etc && rm -rf {d} && mv /root/stock-etc {d}")
        host.succeed("systemctl daemon-reload")

    # What tether's install and the agent leave outside briard's own directories, for the residue
    # check of an uninstall.
    TETHER_FOOTPRINT = "find /etc/systemd/system /etc/udev/rules.d /etc/tether -name '*tether*' 2>/dev/null || true; "

    # The keys a household writes in tether's config, which the agent leaves as they are.
    STICK = {"device": "/run/stick", "radio": "ezsp"}

    # The agent installed the tether at `src` and it runs, on a config of exactly the agent's keys
    # and `theirs`. Returns its process.
    def assert_tether(src, interface, address, allow=None, theirs={}):
        want = host.succeed(f"sha256sum < {src} | cut -d' ' -f1").strip()
        host.wait_until_succeeds(f"grep -qx {want} /opt/briard/agent/tether.installed", timeout=120)
        host.succeed("systemctl is-active briard-tether.service && systemctl is-enabled briard-tether.service")
        pid = host.succeed("systemctl show -p MainPID --value briard-tether.service").strip()
        assert host.succeed(f"sha256sum < /proc/{pid}/exe | cut -d' ' -f1").strip() == want, "the tether that runs is not the one that was shipped"
        config = json.loads(host.succeed("cat /etc/tether/config.json"))
        keys = {"interface": interface, "advertise_address": address, **theirs}
        if allow:
            keys["allow"] = allow
        assert config == keys, f"tether's config is {config}, want {keys}"
        return pid

    # The path a stick's bytes take, without a stick: a pseudo-terminal that answers what it is told
    # stands in for it, named in the config as a household would name one of two. The VM reaches it
    # at the address the advert carries, over the one interface tether listens on.
    def assert_vm_reaches_stick(interface, address):
        host.succeed("systemd-run --quiet --collect --unit=stick ${pkgs.socat}/bin/socat pty,raw,echo=0,link=/run/stick exec:${pkgs.coreutils}/bin/cat")
        config = {**json.loads(host.succeed("cat /etc/tether/config.json")), **STICK}
        host.succeed(f"echo '{json.dumps(config)}' > /etc/tether/config.json && systemctl restart briard-tether.service")
        host.wait_until_succeeds("ss -Hltn 'sport = :6638' | grep -q .", timeout=30)
        listening = [l.split()[3] for l in host.succeed("ss -Hltn 'sport = :6638'").splitlines()]
        assert all(a.endswith(f"%{interface}:6638") for a in listening), f"tether listens on {listening}, want {interface} alone"
        said = guest_shell(f"exec 3<>/dev/tcp/{address}/6638; echo zigbee >&3; read -t 5 x <&3; echo GOT=$x=; exec 3>&-", wait=8)
        assert "GOT=zigbee=" in said, f"the VM did not reach the stick at {address}:6638:\n{said}"
        print(f"the VM reached the stand-in for a stick at {address}:6638, on {interface} alone")
''
