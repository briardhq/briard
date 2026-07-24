# The Briard agent binary, built from the repo's Go module. External deps are
# kept minimal (AGENTS.md §3); currently lego (ACME DNS-01, M2.2) + its tree,
# vendored via vendorHash. Runs host-side on the machine, or `--guest` inside the
# guest VM to serve the host over the virtio-serial channel (§8.7).
#
# vendorHash: regenerate on go.mod/go.sum changes (set to lib.fakeHash, build,
# copy the reported "got:" hash). vendorHash is module-wide, so it's unaffected by
# build tags (the vendor dir carries every dep; tags only change what the binary links).
#
# tags: pass [ "guest" ] to build the guest-only binary (B.8) -- it excludes the host
# subsystems (platform/QEMU launcher, net/http, crypto/tls), roughly halving the binary
# and shedding the TLS CVE surface the guest never uses. The guest VM runs `agent
# --guest`; the L1 host runs the untagged (full) binary.
{ buildGoModule, tags ? [ ] }:
buildGoModule {
  pname = "briard-agent" + (if tags == [ ] then "" else "-" + builtins.concatStringsSep "-" tags);
  version = "0.0.0";
  src = ../.;
  vendorHash = "sha256-SsBD5njFPafXWpR34Qx02gCzMp/LihFhWT6VB7Vi5FA=";
  subPackages = [ "agent/cmd/briard-agent" ];
  inherit tags;
  meta.description = "Briard host/guest agent";
}
