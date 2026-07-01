# The Briard agent binary, built from the repo's Go module. External deps are
# kept minimal (AGENTS.md §3); currently lego (ACME DNS-01, M2.2) + its tree,
# vendored via vendorHash. Runs host-side on the machine, or `--guest` inside the
# guest VM to serve the host over the virtio-serial channel (§8.7).
#
# vendorHash: regenerate on go.mod/go.sum changes (set to lib.fakeHash, build,
# copy the reported "got:" hash). Not on a live build path yet -- the flake
# doesn't wire the agent package, so nothing rebuilds this until it does.
{ buildGoModule }:
buildGoModule {
  pname = "briard-agent";
  version = "0.0.0";
  src = ../.;
  vendorHash = "sha256-y3RmvSGSujH3EuZrXM+b0ErDjLeU8dsqmtvf8/pTsMM=";
  subPackages = [ "agent/cmd/agent" ];
  meta.description = "Briard host/guest agent";
}
