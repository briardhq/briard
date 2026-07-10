# The M5.3b nixosTest host driver, built from the repo's Go module. Uses the
# same platform + guestagent code the agent uses; buildGoModule vendors the whole
# module (lego via agent/dns/cloudflare since M2.2), so it shares the agent's
# vendorHash. Regenerate together on go.mod/go.sum changes.
{ buildGoModule }:
buildGoModule {
  pname = "briard-test-driver";
  version = "0.0.0";
  src = ../../.;
  vendorHash = "sha256-y3RmvSGSujH3EuZrXM+b0ErDjLeU8dsqmtvf8/pTsMM=";
  subPackages = [ "nixosTest/driver" ];
  meta.description = "Briard nixosTest host driver";
}
