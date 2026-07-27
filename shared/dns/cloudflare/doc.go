// Package cloudflare implements the dns.DNSProvider seam against the Cloudflare
// API v4 (DESIGN §3.1 Layer A, V0 §7). It manages the tenant A record
// (name -> VIP) with a thin stdlib HTTP client -- no SDK, so the agent keeps its
// "nothing to vendor" build (agent/package.nix). Records are always created
// "DNS only" (proxied=false): the target is a private VIP the Cloudflare proxy
// can't and mustn't front.
//
// EnsureCert (ACME DNS-01) is M2.2 and stubbed here -- it will pull in an ACME
// client (the first external dependency).
package cloudflare
