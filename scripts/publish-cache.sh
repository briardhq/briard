#!/bin/sh
# publish-cache.sh — V3.17(a): publish the guest OS closure *diff* to our nix
# binary cache, so a field guest can receive a new system closure.
#
# The guest's nix fetches stock nixpkgs from cache.nixos.org and ONLY our
# overlaid paths + the guest `toplevel` from cache.briard.io (the closure-diff
# delivery model, DESIGN §8.5 — not a re-image). This computes that diff — the
# closure minus whatever cache.nixos.org already serves — and `nix copy`s just
# those paths, signed with our cache key. That key is a trust root DISTINCT from
# the V3.4c release keyring: nix's own per-path narinfo signatures, not a
# detached signature over a manifest. It runs at release time; the cache is
# static files on the same host family as the signed channel (cache.briard.io
# is a CNAME to it), so there is no new service to run.
#
# Subcommands:
#   keygen  [KEYNAME]     generate the signing keypair (KEYNAME default cache.briard.io-1)
#   check   [FLAKE_ATTR]  dry run: list the diff + approx size — the "split holds" assertion
#   publish [FLAKE_ATTR]  sign + copy the diff to $CACHE_URL
#
# Env:
#   CACHE_URL       the substituter baked into configuration.nix (default https://cache.briard.io)
#   UPSTREAM        the public cache we do NOT re-host       (default https://cache.nixos.org)
#   CACHE_SIGN_KEY  path to the private signing key          (publish mode; release secret store)
#
# Run from the briard repo root (nix resolves the flake from the cwd). The
# default attr is the free (dummy-payload) guest; pass another to publish HA.
set -eu

CACHE_URL="${CACHE_URL:-https://cache.briard.io}"
UPSTREAM="${UPSTREAM:-https://cache.nixos.org}"
DEFAULT_ATTR=".#nixosConfigurations.guest.config.system.build.toplevel"

say() { printf '>>> %s\n' "$*" >&2; }
die() { printf 'publish-cache: %s\n' "$*" >&2; exit 1; }
need() { command -v "$1" >/dev/null 2>&1 || die "need $1 on PATH"; }

# Store paths of the closure of a flake attr (builds/substitutes it first).
closure() {
	out=$(nix build --no-link --print-out-paths "$1") || die "could not build $1"
	nix-store --query --requisites "$out"
}

# Filter stdin store paths to those UPSTREAM does NOT already serve — one
# narinfo HEAD per path, parallelised. This is what keeps our cache ~tens of MB
# per release instead of re-hosting the ~1.45 GB stock base.
not_upstream() {
	xargs -r -P8 -I@ sh -c '
		h=${1#/nix/store/}; h=${h%%-*}
		curl -sfI -o /dev/null "$2/$h.narinfo" || printf "%s\n" "$1"
	' _ @ "$UPSTREAM"
}

need nix
need nix-store
need curl
need xargs

sub="${1:-}"
[ "$#" -gt 0 ] && shift || true
case "$sub" in
keygen)
	name="${1:-cache.briard.io-1}"
	priv="${CACHE_SIGN_KEY:-cache-priv-key.pem}"
	pub="$priv.pub"
	[ -e "$priv" ] && die "$priv exists; refusing to overwrite a signing key"
	nix-store --generate-binary-cache-key "$name" "$priv" "$pub"
	say "private key -> $priv  (SECRET — release store, NEVER commit)"
	say "public  key -> $pub   (bake into configuration.nix trusted-public-keys)"
	cat "$pub"
	;;
check)
	diff=$(closure "${1:-$DEFAULT_ATTR}" | not_upstream)
	n=$(printf '%s' "$diff" | grep -c . || true)
	say "$n paths not on $UPSTREAM — what cache.briard.io must hold:"
	printf '%s\n' "$diff"
	[ "$n" -gt 0 ] && say "approx on-disk size: $(du -shc $diff 2>/dev/null | tail -1 | cut -f1) (NAR download is smaller)"
	;;
publish)
	[ -n "${CACHE_SIGN_KEY:-}" ] || die "set CACHE_SIGN_KEY to the private signing key"
	[ -e "$CACHE_SIGN_KEY" ] || die "no signing key at $CACHE_SIGN_KEY"
	diff=$(closure "${1:-$DEFAULT_ATTR}" | not_upstream)
	[ -n "$diff" ] || { say "nothing to publish ($UPSTREAM already serves the whole closure)"; exit 0; }
	say "signing + copying $(printf '%s' "$diff" | grep -c .) paths to $CACHE_URL"
	printf '%s\n' "$diff" | xargs -r nix copy --to "$CACHE_URL?secret-key=$CACHE_SIGN_KEY"
	say "done"
	;;
*)
	die "usage: publish-cache.sh {keygen|check|publish} [FLAKE_ATTR]  (see header)"
	;;
esac
