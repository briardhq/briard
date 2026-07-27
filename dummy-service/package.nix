# Briard dummy stateful service (M0 test fixture), built from the repo's Go
# module. The binary itself is pure stdlib, but buildGoModule vendors the whole
# module -- which since M2.2 pulls in lego (via shared/dns/cloudflare) -- so this
# shares the agent's vendorHash. Regenerate together on go.mod/go.sum changes.
{ buildGoModule }:
buildGoModule {
  pname = "briard-dummy-service";
  version = "0.0.0";
  src = ../.;
  vendorHash = "sha256-SsBD5njFPafXWpR34Qx02gCzMp/LihFhWT6VB7Vi5FA=";
  subPackages = [ "dummy-service" ];
  meta.description = "Briard dummy stateful service (failover/upgrade fixture)";
}
