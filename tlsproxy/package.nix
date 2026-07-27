# Briard TLS terminator (V1.6a), built from the repo's Go module. Pure stdlib (crypto/tls
# + net/http/httputil), but buildGoModule vendors the whole module -- which since M2.2
# pulls in lego -- so this shares the agent's vendorHash. Regenerate together on
# go.mod/go.sum changes. Runs in the guest, promoter-owned, terminating :443 at the VIP.
{ buildGoModule }:
buildGoModule {
  pname = "briard-tlsproxy";
  version = "0.0.0";
  src = ../.;
  vendorHash = "sha256-SsBD5njFPafXWpR34Qx02gCzMp/LihFhWT6VB7Vi5FA=";
  subPackages = [ "tlsproxy" ];
  meta.description = "Briard TLS terminator (serves the cert at the VIP, hot-reloads on renewal)";
}
