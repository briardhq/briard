# Selects the dummy stateful fixture as the unit payload — the test-side sibling of
# guest-image/ha-payload.nix.
#
# Until V3.15 this was the payload slot's *default*, baked into product code, which meant the
# shipped guest disk carried a tick counter and a stranger's `curl | sh` installed one. The
# slot now defaults to nothing, so the fixture has to be selected — and being selected only
# from nixosTest/ is what makes "the shipped artifact runs no service" a property the tree
# enforces rather than a claim.
#
# The image is built locally (no registry) and baked into whatever disk imports this, which is
# how a cold standby avoids paying a `podman load` on the failover path (§8.5). V3.16 replaces
# that bake with a `podman pull` of a digest, at which point this module and the second guest
# disk it exists for both go away.
{ pkgs, ... }:
{
  briard.payload = {
    image = "briard-dummy:v0";
    imageFile = pkgs.dockerTools.buildImage {
      name = "briard-dummy";
      tag = "v0";
      config.Cmd = [ "${pkgs.dummy-service}/bin/dummy-service" ];
    };
    dataDir = "/var/lib/briard/dummy"; # the fixture's data subvolume on the DRBD volume
    # port + healthPath keep their defaults (:8080, /healthz) — the dummy is what they describe.
  };
}
