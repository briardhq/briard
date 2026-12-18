# The guest's NICs and the household's router advertisements, on the shape macvtap gives a node:
# the DRBD NIC (eth1) and the service NIC (eth2) on one LAN, a router advertising the LAN's
# prefix and, as a Thread border router does, a route to a mesh behind it. The service NIC has a
# fixed address, so no dhcpcd reads the advertisement: the kernel does.
#
#   1 eth2 holds the route the advertisement's route option names
#   2 eth1 holds no address of the LAN's prefix, and traffic to it leaves by eth2
#
# Failable both ways: 1 fails at the kernel's default for route options (none taken), 2 at its
# default for advertisements on eth1 (taken).
{ pkgs, guestModule }:

let
  lan = "2001:db8:1::/64";
  mesh = "fd00:2::/64";
in
pkgs.testers.runNixOSTest {
  name = "guest-router-advert";

  nodes = {
    router = {
      virtualisation.vlans = [ 1 ];
      boot.kernel.sysctl."net.ipv6.conf.all.forwarding" = 1;
      services.radvd = {
        enable = true;
        config = ''
          interface eth1 {
            AdvSendAdvert on;
            MinRtrAdvInterval 3;
            MaxRtrAdvInterval 5;
            prefix ${lan} { };
            route ${mesh} { };
          };
        '';
      };
    };
    guest = {
      imports = [ guestModule ];
      # Both on the router's LAN, with no address of the framework's: the guest's own, by role.
      virtualisation.interfaces = {
        eth1.vlan = 1;
        eth2.vlan = 1;
      };
      networking.interfaces.eth1.ipv4.addresses = [ { address = "10.99.0.1"; prefixLength = 24; } ];
      networking.interfaces.eth2.ipv4.addresses = [ { address = "192.168.1.10"; prefixLength = 24; } ];
    };
  };

  testScript =
    { nodes, ... }:
    let
      routerAddr = nodes.router.networking.primaryIPv6Address;
    in
    ''
    start_all()
    router.wait_for_unit("radvd.service")
    guest.wait_for_unit("multi-user.target")
    # The image's settings reached the NICs, which appear after the boot's sysctl pass.
    guest.succeed("grep -qx 64 /proc/sys/net/ipv6/conf/eth2/accept_ra_rt_info_max_plen")
    guest.succeed("grep -qx 0 /proc/sys/net/ipv6/conf/eth1/accept_ra")
    guest.fail("systemctl is-failed --quiet systemd-sysctl.service")

    # An advertisement has reached the LAN's NICs: eth2 made its address of the prefix, and has
    # finished checking it is its own (a tentative address is never a source).
    guest.wait_until_succeeds("ip -6 addr show dev eth2 -tentative | grep -q 'inet6 2001:db8:1:'", timeout=60)

    print("### 1 eth2 holds the mesh's route from the advertisement's route option")
    guest.wait_until_succeeds("ip -6 route show ${mesh} | grep -q 'dev eth2'", timeout=30)
    print(guest.succeed("ip -6 route show ${mesh}"))

    print("### 2 eth1 holds no address of the LAN's prefix, and traffic to the LAN leaves by eth2")
    out = guest.succeed("ip -6 addr show dev eth1")
    assert "2001:db8:1:" not in out, f"eth1 took an address of the LAN's prefix:\n{out}"
    out = guest.succeed("ip -6 route get ${routerAddr}")
    assert " dev eth2 " in out, f"traffic to the LAN does not leave by eth2:\n{out}"
    print(out)
    guest.succeed("ping -c1 -W5 ${routerAddr}")
  '';
}
