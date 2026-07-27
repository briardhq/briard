package dns

import (
	"context"
	"net/netip"
)

// DNSProvider is the seam to the public DNS + ACME provider (Cloudflare now).
// Real impls live in subpackages (e.g. dns/cloudflare); this package holds only
// the interface + a stub.
type DNSProvider interface {
	SetRecord(ctx context.Context, name string, ip netip.Addr) error // name → VIP
	DeleteRecord(ctx context.Context, name string) error
	// SignCSR solves the ACME DNS-01 challenge for name and finalizes the order with the
	// caller's DER-encoded CSR, returning the signed certificate chain (PEM). The private
	// key never reaches the provider — it stays home with the requesting node (V2.2b,
	// [[cloud-issues-certs-not-node]]).
	SignCSR(ctx context.Context, name string, csrDER []byte) (certPEM []byte, err error)
}

// Stub is a no-op DNSProvider for core tests and v0 wiring.
type Stub struct{}

func (Stub) SetRecord(context.Context, string, netip.Addr) error     { return nil }
func (Stub) DeleteRecord(context.Context, string) error              { return nil }
func (Stub) SignCSR(context.Context, string, []byte) ([]byte, error) { return nil, nil }

var _ DNSProvider = Stub{}
