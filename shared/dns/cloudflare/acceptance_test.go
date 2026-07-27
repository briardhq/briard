package cloudflare

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"net/netip"
	"os"
	"testing"
	"time"

	"github.com/go-acme/lego/v4/lego"
)

// TestAcceptanceRealLE is the M2.3 operator acceptance: against REAL Cloudflare +
// Let's Encrypt it sets an A record and issues a real cert for a test.briard.casa
// name via ACME DNS-01, then verifies the issued chain. It exercises the actual
// M2.1 (SetRecord/DeleteRecord) + M2.2 (EnsureCert) plumbing end-to-end -- the one
// thing hermetic tests can't prove.
//
// Skipped unless BRIARD_ACCEPTANCE=1 so `go test ./...` stays hermetic. Defaults to
// LE *staging* (untrusted chain, generous limits); set BRIARD_ACME_PROD=1 for a
// browser-trusted production cert.
//
//	set -a; . ./.env; set +a   # load CLOUDFLARE_DNS_API_TOKEN
//	BRIARD_ACCEPTANCE=1 go test ./shared/dns/cloudflare -run TestAcceptanceRealLE -v -count=1 -timeout 6m
func TestAcceptanceRealLE(t *testing.T) {
	if os.Getenv("BRIARD_ACCEPTANCE") != "1" {
		t.Skip("operator acceptance (hits real Cloudflare + LE); set BRIARD_ACCEPTANCE=1")
	}
	token, err := LoadToken("")
	if err != nil {
		t.Fatal(err)
	}
	name := os.Getenv("BRIARD_ACCEPTANCE_NAME")
	if name == "" {
		name = "acme-acceptance.test.briard.casa"
	}
	// LE only uses this for expiry notices. Env-overridable like the name above, and the
	// default is a project address rather than an operator's personal one -- this file is
	// public (V3.7c leak audit).
	email := os.Getenv("BRIARD_ACCEPTANCE_EMAIL")
	if email == "" {
		email = "acme@briard.io"
	}
	dir := lego.LEDirectoryStaging
	if os.Getenv("BRIARD_ACME_PROD") == "1" {
		dir = lego.LEDirectoryProduction
	}

	p, err := New(Config{
		Token:         token,
		ZoneName:      "briard.casa",
		ACMEEmail:     email,
		ACMEDirectory: dir,
		CertDir:       t.TempDir(),
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	// M2.1 -- name -> VIP (grey cloud, private IP; DNS-01 ignores the A value).
	vip := netip.MustParseAddr("192.168.1.100")
	if err := p.SetRecord(ctx, name, vip); err != nil {
		t.Fatalf("SetRecord: %v", err)
	}
	t.Cleanup(func() { _ = p.DeleteRecord(context.Background(), name) })
	t.Logf("A %s -> %s (proxied=false)", name, vip)

	// M2.2 -- generate a keypair + CSR at home (V2.2b: the key never leaves), then have the
	// cloud solve ACME DNS-01 and sign the CSR.
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	csrDER, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{
		Subject:  pkix.Name{CommonName: name},
		DNSNames: []string{name},
	}, key)
	if err != nil {
		t.Fatal(err)
	}
	certPEM, err := p.SignCSR(ctx, name, csrDER)
	if err != nil {
		t.Fatalf("SignCSR: %v", err)
	}

	// Verify: the returned leaf covers the name (and, implicitly, was signed for our CSR's key).
	block, _ := pem.Decode(certPEM)
	if block == nil {
		t.Fatal("no PEM block in the signed cert")
	}
	leaf, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatalf("parse leaf: %v", err)
	}
	if err := leaf.VerifyHostname(name); err != nil {
		t.Fatalf("cert does not cover %s: %v", name, err)
	}
	t.Logf("OK: issuer=%q valid %s .. %s", leaf.Issuer.CommonName,
		leaf.NotBefore.Format(time.RFC3339), leaf.NotAfter.Format(time.RFC3339))
}
