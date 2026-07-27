package cloudflare

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"os"
	"path/filepath"

	"github.com/go-acme/lego/v4/certificate"
	"github.com/go-acme/lego/v4/lego"
	cfdns "github.com/go-acme/lego/v4/providers/dns/cloudflare"
	"github.com/go-acme/lego/v4/registration"
)

// acmeUser is the ACME account: a persistent key + its registration
// (lego's registration.User).
type acmeUser struct {
	email string
	key   crypto.PrivateKey
	reg   *registration.Resource
}

func (u *acmeUser) GetEmail() string                        { return u.email }
func (u *acmeUser) GetRegistration() *registration.Resource { return u.reg }
func (u *acmeUser) GetPrivateKey() crypto.PrivateKey        { return u.key }

// SignCSR solves the ACME DNS-01 challenge for name (with the same Cloudflare token used
// for records, DESIGN §3.1 Layer A) and finalizes the order with the caller's DER-encoded
// CSR, returning the signed certificate chain (PEM). The requester generated the keypair and
// keeps the private key, so no key is ever produced or written here (V2.2b,
// [[cloud-issues-certs-not-node]]). The ACME directory defaults to Let's Encrypt *staging*
// (Config.ACMEDirectory overrides) so dev runs don't burn production rate limits.
func (p *Provider) SignCSR(_ context.Context, name string, csrDER []byte) ([]byte, error) {
	if p.acmeEmail == "" || p.certDir == "" {
		return nil, fmt.Errorf("cloudflare: SignCSR needs ACMEEmail and CertDir")
	}
	csr, err := x509.ParseCertificateRequest(csrDER)
	if err != nil {
		return nil, fmt.Errorf("cloudflare: parse CSR for %s: %w", name, err)
	}
	if err := os.MkdirAll(p.certDir, 0o700); err != nil {
		return nil, fmt.Errorf("cloudflare: cert dir: %w", err)
	}

	key, err := p.accountKey()
	if err != nil {
		return nil, err
	}
	user := &acmeUser{email: p.acmeEmail, key: key}

	cfg := lego.NewConfig(user)
	cfg.CADirURL = p.acmeDir
	client, err := lego.NewClient(cfg)
	if err != nil {
		return nil, fmt.Errorf("cloudflare: acme client: %w", err)
	}

	dcfg := cfdns.NewDefaultConfig()
	dcfg.AuthToken = p.token
	solver, err := cfdns.NewDNSProviderConfig(dcfg)
	if err != nil {
		return nil, fmt.Errorf("cloudflare: dns-01 solver: %w", err)
	}
	if err := client.Challenge.SetDNS01Provider(solver); err != nil {
		return nil, fmt.Errorf("cloudflare: set dns-01: %w", err)
	}

	reg, err := client.Registration.Register(registration.RegisterOptions{TermsOfServiceAgreed: true})
	if err != nil {
		return nil, fmt.Errorf("cloudflare: acme register: %w", err)
	}
	user.reg = reg

	// ObtainForCSR finalizes with the node's CSR: the returned Resource carries the signed
	// certificate chain but no PrivateKey (the node holds it).
	res, err := client.Certificate.ObtainForCSR(certificate.ObtainForCSRRequest{CSR: csr, Bundle: true})
	if err != nil {
		return nil, fmt.Errorf("cloudflare: obtain %s: %w", name, err)
	}
	return res.Certificate, nil
}

// accountKey loads the persistent ACME account key from CertDir, generating and
// saving one on first use. A stable key means a stable ACME account (no
// re-registration churn) across restarts.
func (p *Provider) accountKey() (crypto.PrivateKey, error) {
	path := filepath.Join(p.certDir, "account.key")
	if b, err := os.ReadFile(path); err == nil {
		block, _ := pem.Decode(b)
		if block == nil {
			return nil, fmt.Errorf("cloudflare: bad account key PEM at %s", path)
		}
		return x509.ParseECPrivateKey(block.Bytes)
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("cloudflare: gen account key: %w", err)
	}
	der, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return nil, fmt.Errorf("cloudflare: marshal account key: %w", err)
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der})
	if err := os.WriteFile(path, pemBytes, 0o600); err != nil {
		return nil, fmt.Errorf("cloudflare: save account key: %w", err)
	}
	return key, nil
}
