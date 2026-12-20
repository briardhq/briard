# A catalogued app's fixture, read from the version the catalog's list names: the `catalog` flake
# input's catalog/<app>/<version>.json, as catalog/main.json names it, is the one place an
# app's name, version, networking, container, mounts, port, health path, memory and sizes are
# written, so a test runs what the catalog holds and a version bump touches nothing here.
#
# The edge (`edge = true`): the fixture is the app's published version (the one named by
# catalog/latest.json, the catalog's copy of the list nodes are served), with the listed one as
# its variant `next`, so a test can install one and upgrade to the other (app-edge.nix). The two
# files may differ only where an upstream release moves them (version, a container's version and
# image, size, installedSize, and minBriard); anything else is a change somebody made, and evaluation refuses it.
#
# The image is pulled by the entry's own digest. The catalog pins the multi-arch index; pullImage
# copies with `--override-arch`, so the amd64 image under it is resolved, never stored. The hash
# nix demands of the fetch cannot be derived (pullImage repacks into a docker-archive whose hash
# no registry knows), so it lives in the catalog's catalog-images.json, keyed on the image ref,
# one per arch. Not a manifest field: a node never needs it, and it moves with nixpkgs' skopeo,
# which as identity would offer every household an update to the same app. A missing entry
# builds with the fake hash and fails printing the real one, which is what goes in the file.
#
# The fixture names the archive's digest, not the registry's (fixture-app.nix says why), so a
# test proves the entry's fields, not its exact bytes. A variant carries its own version, env and
# images but the base's sizes.
{
  pkgs,
  # The catalog (the flake input) and the app in it.
  catalog,
  app,
  # Further versions of the same app, as fixture-app.nix takes them.
  variants ? { },
  edge ? false,
}:
let
  inherit (pkgs) lib;
  line = lib.findFirst (a: a.name == app && a.available or false)
    (throw "catalog-fixture: the catalog lists no installable version of ${app}")
    (lib.importJSON "${catalog}/catalog/main.json").apps;
  # A file as the list names it: its version is that name, which a file naming its containers'
  # versions does not carry (`2026.12.1.017e12b`, the first container's and its hash's), and
  # which the test's own list serves it under.
  entry = v: lib.importJSON "${catalog}/catalog/${app}/${v}.json" // { version = v; };
  current = entry line.version;
  # The published version: what a household upgrading to the listed version runs now. Not the
  # next lower version file: an app whose listed version waits to be published has two lines of
  # versions in its directory, and the next lower file can be the other line's.
  previous =
    let
      was = lib.findFirst (a: a.name == app && a.available or false) null
        (lib.importJSON "${catalog}/catalog/latest.json").apps;
    in
    if was == null || was.version == line.version then
      throw "catalog-fixture: ${app} ${line.version} is the published version, or the app has none; its edge needs one to upgrade from"
    else
      entry was.version;
  m = if edge then previous else current;
  # The primary, wherever the entry lists it: an entry lists first the container that holds the
  # start (the first that mounts the data), which need not be the one the reverse proxy reaches.
  primaryAt = e: lib.lists.findFirstIndex (k: k.primary or false) null e.containers;
  primaryOf = e: lib.elemAt e.containers (primaryAt e);
  c = primaryOf m;
  hashes = lib.importJSON "${catalog}/catalog-images.json";
  repoOfC = k: lib.head (lib.splitString "@" k.image);
  repoOf = e: repoOfC (primaryOf e);
  # Each container's version, in their order: its own, or in a file that names none, one part of
  # the version per container, joined by `-` (`2.0.2-4.25.1` is Files 2.0.2 with Samba 4.25.1).
  # Each image is tagged with its own part and not the whole version: the archive's hash covers
  # the tag, and an image two versions share (the other part moved) must keep the one hash its
  # ref is recorded under.
  partsOf =
    e:
    if (lib.head e.containers) ? version then
      map (k: k.version) e.containers
    else
      lib.splitString "-" e.version;
  # A part's release, its first three numbers, is the tag: a fourth is a change made by hand under
  # the same upstreams (a rebuild, or how the entry runs), and where it shares the image it must
  # keep that image's one hash.
  releaseOf = p: lib.concatStringsSep "." (lib.take 3 (lib.splitString "." p));
  # Container `i`'s image, of version `e`.
  pullC =
    e: i: k:
    pkgs.dockerTools.pullImage {
      imageName = repoOfC k;
      imageDigest = lib.last (lib.splitString "@" k.image);
      sha256 = hashes.${k.image}.amd64 or lib.fakeHash;
      finalImageName = repoOfC k;
      finalImageTag = releaseOf (lib.elemAt (partsOf e) i);
      os = "linux";
      arch = "amd64";
    };
  pull = e: pullC e (primaryAt e) (primaryOf e);
  # The other containers, as fixture-app.nix takes them, those before the primary and those after
  # it: each pulled by its own digest, its other fields as the entry says them.
  othersOf =
    keep: e:
    lib.filter (k: k != null) (
      lib.imap0 (
        i: k:
        if keep i (primaryAt e) then
          removeAttrs k [ "image" ]
          // {
            imageFile = pullC e i k;
            imageName = repoOfC k;
          }
        else
          null
      ) e.containers
    );
  leadingOf = othersOf (i: p: i < p);
  extraOf = othersOf (i: p: i > p);
  onePartEach = e: lib.length (partsOf e) == lib.length e.containers;
  # What an upstream release may move, and the oldest briard that runs the new file (a file that
  # names its containers' versions needs one that reads them); the rest of the two files must
  # be equal.
  upstreamless = e: removeAttrs e [ "version" "size" "installedSize" "minBriard" ] // {
    containers = map (k: removeAttrs k [ "image" "version" ]) e.containers;
  };
in
assert lib.assertMsg (primaryAt m != null) "catalog-fixture: ${m.name} has no primary container";
assert lib.assertMsg (lib.all (k: lib.length (lib.splitString "@" k.image) == 2) m.containers)
  "catalog-fixture: ${m.name} has a container not pinned by digest";
assert lib.assertMsg (onePartEach m && (!edge || onePartEach current))
  "catalog-fixture: ${app}'s containers must each name a version, or its version one part per container, joined by -";
assert lib.assertMsg (!edge || upstreamless previous == upstreamless current)
  "catalog-fixture: ${app} ${previous.version} -> ${current.version} differs in more than version, image, size and installedSize";
assert lib.assertMsg (!edge || map repoOfC previous.containers == map repoOfC current.containers)
  "catalog-fixture: ${app} ${current.version} pulls from ${toString (map repoOfC current.containers)}, where ${previous.version} pulled from ${toString (map repoOfC previous.containers)}";
import ./fixture-app.nix {
  inherit pkgs;
  inherit (m) name version;
  container = c.name;
  inherit (c) mounts port healthPath;
  env = c.env or { };
  command = c.command or [ ];
  # The schema's default: silence means private.
  network = m.network or "private";
  ports = m.ports or [ ];
  minMemoryMB = m.minMemoryMB or 0;
  peakMemoryMB = m.peakMemoryMB or 0;
  size = m.size or 0;
  installedSize = m.installedSize or 0;
  imageName = repoOf m;
  imageFile = pull m;
  leadingContainers = leadingOf m;
  extraContainers = extraOf m;
  variants =
    variants
    // lib.optionalAttrs edge {
      next = {
        inherit (current) version;
        env = (primaryOf current).env or { };
        imageFile = pull current;
        imageName = repoOf current;
        leadingContainers = leadingOf current;
        extraContainers = extraOf current;
      };
    };
}
