# Test-script helpers for the install rigs: tether as the agent installs it on the host, and what the
# VM reaches of its host, the same on every substrate. The tether binary is the release's own, pinned
# in outputs.nix. Spliced in after multicast-receive.nix, whose
# guest_shell it uses.
{ pkgs }:
''
    import base64, json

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

    # The backup store on the host, at its address on the system subnet, answers who has its password,
    # which the agent keeps: its 404 (the folder holds no repository yet), and a 401 to the same
    # question without it.
    def assert_vm_reaches_store(address):
        key = host.succeed("cat /var/lib/briard/backup-store-key").strip()
        auth = base64.b64encode(f"briard:{key}".encode()).decode()
        for header, want in ((f"Authorization: Basic {auth}", "404"), ("X-None: 0", "401")):
            said = guest_shell(f"exec 3<>/dev/tcp/{address}/7791; printf \"HEAD /config HTTP/1.0\\n{header}\\n\\n\" >&3; read -t 5 x <&3; echo GOT=$x=; exec 3>&-", wait=8)
            assert f"GOT=HTTP/1.0 {want}" in said, f"the host's backup store did not answer the VM {want}:\n{said}"
        print("the VM reaches the host's backup store, with its password alone")

    # A program of the household's that listens on every address. An app reaches it at the host's
    # address on the LAN, `lan`, and the program sees the VM's own LAN address, as it would
    # another machine's. It answers at the host's address on the system subnet too, and no app is to
    # reach it there. Both from the guest's own network and from a private one, for which a namespace
    # behind a NAT stands in. For the second, the same two with the guest's table out are the control;
    # for the first it is `apart`, the two with the guest's route out, where the substrate keeps the
    # guest from its host.
    def assert_vm_reaches_household(address, lan, apart):
        vip = host.succeed("cat /var/lib/briard/address-seen").strip()
        nft = "/etc/briard/tools/bin/nft"
        host.succeed("systemd-run --quiet --collect --expand-environment=no --unit=household ${pkgs.socat}/bin/socat TCP4-LISTEN:7999,fork,reuseaddr SYSTEM:'echo OPEN $SOCAT_PEERADDR'")
        host.wait_until_succeeds("ss -Hltn 'sport = :7999' | grep -q .", timeout=30)
        # Whatever firewall the host has is not what is asked about.
        host.succeed("iptables -I INPUT -p tcp --dport 7999 -j ACCEPT")
        # Encoded, because what is typed at the guest's console is quoted once already.
        def in_guest(script, wait=4):
            return guest_shell(f"echo {base64.b64encode(script.encode()).decode()} | base64 -d | bash", wait=wait)
        in_guest(
            "ip netns add pod; ip link add pod0 type veth peer name eth0 netns pod; ip addr add 10.99.9.1/24 dev pod0; ip link set pod0 up; "
            "ip -n pod addr add 10.99.9.2/24 dev eth0; ip -n pod link set eth0 up; ip -n pod route add default via 10.99.9.1; "
            f"echo 1 > /proc/sys/net/ipv4/ip_forward; {nft} 'table ip rig-pod {{ chain p {{ type nat hook postrouting priority srcnat; ip saddr 10.99.9.0/24 masquerade; }}; }}'"
        )
        def seen(at, peer=""):
            ask = f"timeout 5 bash -c 'read -t 4 x < /dev/tcp/{at}/7999; echo GOT=$x=' 2>&1 | grep -a GOT"
            said = in_guest(f"echo OWN $({ask}); echo POD $(ip netns exec pod {ask})", wait=14)
            return [f"{who} GOT=OPEN {peer}" in said for who in ("OWN", "POD")], said
        reached, lan_said = seen(lan, vip + "=")
        assert reached == [True, True], f"an app does not reach the household's program at {lan} as {vip}:\n{lan_said}"
        if apart:
            in_guest("ip route show proto 98 > /run/host.route; ip route del $(cat /run/host.route)")
            cut, cut_said = seen(lan)
            in_guest("ip route add $(cat /run/host.route) proto 98")
            assert cut == [False, False], f"the control: without its route the VM reaches the host at {lan} all the same:\n{cut_said}"
        kept, said = seen(address)
        in_guest(f"{nft} list table ip briard-host > /run/host.nft && {nft} delete table ip briard-host")
        control, control_said = seen(address)
        in_guest(f"{nft} -f /run/host.nft; {nft} delete table ip rig-pod; ip netns del pod")
        assert control == [True, True], f"the control: without the guest's table both reach the household's program:\n{control_said}"
        assert kept == [False, False], f"the VM reached a program of the household's at {address}:\n{said}"
        host.succeed("systemctl stop household && iptables -D INPUT -p tcp --dport 7999 -j ACCEPT")
        print(f"the VM reaches the household's program at {lan}, as {vip}, and nothing at {address} but what is served to it")
''
