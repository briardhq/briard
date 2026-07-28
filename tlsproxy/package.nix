# Briard TLS terminator (V1.6a), built from the repo's Go module. Pure stdlib (crypto/tls
# + net/http/httputil), but buildGoModule vendors the whole module -- which since M2.2
# pulls in lego -- so this shares the agent's vendorHash. Regenerate together on
# go.mod/go.sum changes. Runs in the guest, promoter-owned, terminating :443 at the VIP.
{ buildGoModule }:
buildGoModule {
  pname = "briard-tlsproxy";
  version = "0.0.0";
  src = ../.;
  vendorHash = "sha256-5qbgoM8+XGR9gxMHkq+WqNO9EqTTk+1s9bZ6poMBYQc=";
  subPackages = [ "tlsproxy" ];
  meta.description = "Briard TLS terminator (serves the cert at the VIP, hot-reloads on renewal)";
}
