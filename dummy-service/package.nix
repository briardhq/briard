# Briard dummy stateful service (M0 test fixture), built from the repo's Go
# module. The binary itself is pure stdlib, but buildGoModule vendors the whole
# module, so this
# shares the agent's vendorHash. Regenerate together on go.mod/go.sum changes.
{ buildGoModule }:
buildGoModule {
  pname = "briard-dummy-service";
  version = "0.0.0";
  src = ../.;
  vendorHash = "sha256-5qbgoM8+XGR9gxMHkq+WqNO9EqTTk+1s9bZ6poMBYQc=";
  subPackages = [ "dummy-service" ];
  meta.description = "Briard dummy stateful service (failover/upgrade fixture)";
}
