# The Briard agent binary, built from the repo's Go module (pure stdlib + in-repo
# packages, nothing to vendor). Runs host-side on the machine, or `--guest` inside
# the guest VM to serve the host over the virtio-serial channel (§8.7).
{ buildGoModule }:
buildGoModule {
  pname = "briard-agent";
  version = "0.0.0";
  src = ../.;
  vendorHash = null;
  subPackages = [ "agent/cmd/agent" ];
  meta.description = "Briard host/guest agent";
}
