# Briard's front door at the VIP (V1.6a, widened in V3.15), built from the repo's Go module.
# Pure stdlib (crypto/tls + net/http/httputil), but buildGoModule vendors the whole module --
# which since M2.2 pulls in lego -- so this shares the agent's vendorHash. Regenerate together
# on go.mod/go.sum changes. Runs in the guest, promoter-owned, serving :80 + :443 at the VIP.
{ buildGoModule }:
buildGoModule {
  pname = "briard-reverse-proxy";
  version = "0.0.0";
  src = ../.;
  vendorHash = "sha256-5qbgoM8+XGR9gxMHkq+WqNO9EqTTk+1s9bZ6poMBYQc=";
  subPackages = [ "reverse-proxy" ];
  meta.description = "Briard reverse proxy (serves the VIP, terminates TLS, hot-reloads on renewal)";
}
