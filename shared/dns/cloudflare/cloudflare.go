package cloudflare

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"time"

	"briard.io/shared/dns"

	"github.com/go-acme/lego/v4/lego"
)

// defaultAPIBase is the Cloudflare API v4 root. Config.APIBase overrides it so
// tests point at an httptest server (DESIGN §9 provider-adapter tests).
const defaultAPIBase = "https://api.cloudflare.com/client/v4"

// recordTTL is a short, fixed TTL. TTL is not on the failover path -- a VIP
// migrates but its value never changes (DESIGN §3.1) -- so it only bounds how
// long a *newly created* name takes to resolve.
const recordTTL = 120

// tokenEnv is the env var the direnv dev flow sets (see .envrc / .env.example).
const tokenEnv = "CLOUDFLARE_DNS_API_TOKEN"

// Config configures a Cloudflare Provider. Token is a scoped API token
// (Zone:DNS:Edit + Zone:Read). Give ZoneID to skip the name->id lookup, else
// ZoneName is resolved via the API. The ACME* / CertDir fields are only needed
// for EnsureCert (M2.2).
type Config struct {
	Token    string
	ZoneName string // e.g. "briard.casa" (the user-name zone; briard.io is the cloud)
	ZoneID   string // optional; short-circuits the ZoneName lookup
	APIBase  string // optional; defaults to Cloudflare

	ACMEEmail     string // contact for the ACME account (EnsureCert)
	ACMEDirectory string // ACME directory URL; "" defaults to LE *staging*
	CertDir       string // where EnsureCert writes cert/key/account.key
}

// Provider implements dns.DNSProvider against the Cloudflare API.
type Provider struct {
	token    string
	zoneName string
	zoneID   string // resolved lazily, then cached
	api      string
	hc       *http.Client

	acmeEmail string
	acmeDir   string
	certDir   string
}

var _ dns.DNSProvider = (*Provider)(nil)

// New validates cfg and returns a Provider.
func New(cfg Config) (*Provider, error) {
	if cfg.Token == "" {
		return nil, fmt.Errorf("cloudflare: empty API token")
	}
	if cfg.ZoneID == "" && cfg.ZoneName == "" {
		return nil, fmt.Errorf("cloudflare: need ZoneID or ZoneName")
	}
	api := cfg.APIBase
	if api == "" {
		api = defaultAPIBase
	}
	acmeDir := cfg.ACMEDirectory
	if acmeDir == "" {
		acmeDir = lego.LEDirectoryStaging // safe default: don't burn LE prod limits
	}
	return &Provider{
		token:     cfg.Token,
		zoneName:  cfg.ZoneName,
		zoneID:    cfg.ZoneID,
		api:       api,
		hc:        &http.Client{Timeout: 15 * time.Second},
		acmeEmail: cfg.ACMEEmail,
		acmeDir:   acmeDir,
		certDir:   cfg.CertDir,
	}, nil
}

// LoadToken returns the Cloudflare token, preferring the CLOUDFLARE_DNS_API_TOKEN
// env var (dev convenience, set by direnv) and falling back to a 0600 file at
// path (the prod story: sops-nix/agenix materialize such a file). An empty path
// with no env var is an error.
func LoadToken(path string) (string, error) {
	if v := os.Getenv(tokenEnv); v != "" {
		return v, nil
	}
	if path == "" {
		return "", fmt.Errorf("cloudflare: no %s and no token file", tokenEnv)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("cloudflare: read token file: %w", err)
	}
	return strings.TrimSpace(string(b)), nil
}

// SetRecord upserts an A/AAAA record name -> ip, always proxied=false. Idempotent.
func (p *Provider) SetRecord(ctx context.Context, name string, ip netip.Addr) error {
	zid, err := p.resolveZoneID(ctx)
	if err != nil {
		return err
	}
	ip = ip.Unmap()
	rtype := "A"
	if !ip.Is4() {
		rtype = "AAAA"
	}
	existing, err := p.findRecord(ctx, zid, rtype, name)
	if err != nil {
		return err
	}
	rec := dnsRecord{Type: rtype, Name: name, Content: ip.String(), TTL: recordTTL, Proxied: false}
	if existing == nil {
		return p.do(ctx, http.MethodPost, "/zones/"+zid+"/dns_records", rec, nil)
	}
	return p.do(ctx, http.MethodPut, "/zones/"+zid+"/dns_records/"+existing.ID, rec, nil)
}

// DeleteRecord removes every A/AAAA record for name. Idempotent (no error if none).
func (p *Provider) DeleteRecord(ctx context.Context, name string) error {
	zid, err := p.resolveZoneID(ctx)
	if err != nil {
		return err
	}
	q := url.Values{"name": {name}}
	var recs []dnsRecord
	if err := p.do(ctx, http.MethodGet, "/zones/"+zid+"/dns_records?"+q.Encode(), nil, &recs); err != nil {
		return err
	}
	for _, r := range recs {
		if err := p.do(ctx, http.MethodDelete, "/zones/"+zid+"/dns_records/"+r.ID, nil, nil); err != nil {
			return err
		}
	}
	return nil
}

// EnsureCert (ACME DNS-01) lives in acme.go.

func (p *Provider) resolveZoneID(ctx context.Context) (string, error) {
	if p.zoneID != "" {
		return p.zoneID, nil
	}
	q := url.Values{"name": {p.zoneName}}
	var zones []struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	if err := p.do(ctx, http.MethodGet, "/zones?"+q.Encode(), nil, &zones); err != nil {
		return "", err
	}
	if len(zones) == 0 {
		return "", fmt.Errorf("cloudflare: zone %q not found", p.zoneName)
	}
	p.zoneID = zones[0].ID
	return p.zoneID, nil
}

func (p *Provider) findRecord(ctx context.Context, zoneID, rtype, name string) (*dnsRecord, error) {
	q := url.Values{"type": {rtype}, "name": {name}}
	var recs []dnsRecord
	if err := p.do(ctx, http.MethodGet, "/zones/"+zoneID+"/dns_records?"+q.Encode(), nil, &recs); err != nil {
		return nil, err
	}
	if len(recs) == 0 {
		return nil, nil
	}
	return &recs[0], nil
}

type dnsRecord struct {
	ID      string `json:"id,omitempty"`
	Type    string `json:"type"`
	Name    string `json:"name"`
	Content string `json:"content"`
	TTL     int    `json:"ttl"`
	Proxied bool   `json:"proxied"`
}

type apiResponse struct {
	Success bool            `json:"success"`
	Errors  []apiError      `json:"errors"`
	Result  json.RawMessage `json:"result"`
}

type apiError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e apiError) String() string { return fmt.Sprintf("%d %s", e.Code, e.Message) }

// do runs one API call: marshals body (if any), sets bearer auth, decodes the
// Cloudflare envelope, and unmarshals result into out (if non-nil).
func (p *Provider) do(ctx context.Context, method, path string, body, out any) error {
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("cloudflare: marshal body: %w", err)
		}
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, p.api+path, rdr)
	if err != nil {
		return fmt.Errorf("cloudflare: build request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+p.token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := p.hc.Do(req)
	if err != nil {
		return fmt.Errorf("cloudflare: %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()

	var env apiResponse
	if err := json.NewDecoder(resp.Body).Decode(&env); err != nil {
		return fmt.Errorf("cloudflare: decode %s %s (HTTP %d): %w", method, path, resp.StatusCode, err)
	}
	if !env.Success {
		return fmt.Errorf("cloudflare: %s %s failed (HTTP %d): %v", method, path, resp.StatusCode, env.Errors)
	}
	if out != nil && len(env.Result) > 0 {
		if err := json.Unmarshal(env.Result, out); err != nil {
			return fmt.Errorf("cloudflare: unmarshal result: %w", err)
		}
	}
	return nil
}
