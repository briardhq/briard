# The M5.3b nixosTest host driver, built from the repo's Go module. Uses the
# same platform + guestagent code the agent uses; buildGoModule vendors the whole
# module (lego via shared/dns/cloudflare since M2.2), so it shares the agent's
# vendorHash. Regenerate together on go.mod/go.sum changes.
{ buildGoModule }:
buildGoModule {
  pname = "briard-test-driver";
  version = "0.0.0";
  src = ../../.;
  vendorHash = "sha256-9KuW6S5PAYEtvsvCe4uJoW3F6XHZEknxd/AFaU0e4ac=";
  subPackages = [ "nixosTest/driver" ];
  meta.description = "Briard nixosTest host driver";
}
