# TEST-ONLY build of the V3.4b self-update trial stub (nixosTest/briard-selfupdate-stub/main.go),
# used by agent-selfupdate.nix to exercise the frozen commit/revert pivot hermetically —
# NOT part of the shipped agent (agent/package.nix builds only the product binary).
#
# vendorHash is module-wide (AGENTS.md §3, [[v3-2-real-ha-upgrade]]): same value as
# agent/package.nix; regenerate both together on go.mod/go.sum changes.
{ buildGoModule }:
buildGoModule {
  pname = "briard-selfupdate-stub";
  version = "0.0.0";
  src = ../.;
  vendorHash = "sha256-SsBD5njFPafXWpR34Qx02gCzMp/LihFhWT6VB7Vi5FA=";
  subPackages = [ "nixosTest/briard-selfupdate-stub" ];
  meta.description = "Test stand-in agent for the V3.4b self-update pivot proof";
}
