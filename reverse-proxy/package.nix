# Briard's reverse proxy at the VIP, built from the repo's Go module.
# Pure stdlib (crypto/tls + net/http/httputil), but buildGoModule vendors the whole module --
# every dependency go.mod names -- so this shares the module-wide vendorHash (one
# definition, vendor-hash.nix). Runs in the guest, promoter-owned, serving :80 + :443 at the VIP.
{ buildGoModule }:
buildGoModule {
  pname = "briard-reverse-proxy";
  version = "0.0.0";
  src = ../.;
  vendorHash = import ../vendor-hash.nix;
  env.CGO_ENABLED = 0; # static: pushed into guests of other images (nixosTest/outputs.nix, guestBundle)
  subPackages = [ "reverse-proxy" ];
  meta.description = "Briard reverse proxy (serves the VIP, terminates TLS, hot-reloads on renewal)";
}
