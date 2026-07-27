package cloudflare

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"

	"github.com/go-acme/lego/v4/lego"
)

// writeResult wraps a JSON result in the Cloudflare success envelope.
func writeResult(w http.ResponseWriter, resultJSON string) {
	w.Header().Set("Content-Type", "application/json")
	io.WriteString(w, `{"success":true,"errors":[],"result":`+resultJSON+`}`)
}

// newProvider returns a Provider pointed at srv with the zone id pre-set (record
// tests don't exercise the name->id lookup; that has its own test).
func newProvider(t *testing.T, srv *httptest.Server) *Provider {
	t.Helper()
	p, err := New(Config{Token: "tok", ZoneID: "ZID", APIBase: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestSetRecordCreates(t *testing.T) {
	var gotMethod, gotPath, gotAuth string
	var gotBody dnsRecord
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/zones/ZID/dns_records":
			writeResult(w, `[]`) // no existing record
		case r.Method == http.MethodPost && r.URL.Path == "/zones/ZID/dns_records":
			gotMethod, gotPath, gotAuth = r.Method, r.URL.Path, r.Header.Get("Authorization")
			_ = json.NewDecoder(r.Body).Decode(&gotBody)
			writeResult(w, `{"id":"REC1"}`)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL)
			http.Error(w, "unexpected", http.StatusBadRequest)
		}
	}))
	defer srv.Close()

	p := newProvider(t, srv)
	if err := p.SetRecord(context.Background(), "x.test.briard.casa", netip.MustParseAddr("192.168.1.50")); err != nil {
		t.Fatal(err)
	}
	if gotMethod != http.MethodPost || gotPath != "/zones/ZID/dns_records" {
		t.Fatalf("want POST create, got %s %s", gotMethod, gotPath)
	}
	if gotAuth != "Bearer tok" {
		t.Fatalf("auth = %q, want %q", gotAuth, "Bearer tok")
	}
	if gotBody.Type != "A" || gotBody.Name != "x.test.briard.casa" || gotBody.Content != "192.168.1.50" {
		t.Fatalf("bad body: %+v", gotBody)
	}
	if gotBody.Proxied {
		t.Fatal("record must be proxied=false (grey cloud; the target is a private VIP)")
	}
	if gotBody.TTL != recordTTL {
		t.Fatalf("ttl = %d, want %d", gotBody.TTL, recordTTL)
	}
}

func TestSetRecordUpdatesExisting(t *testing.T) {
	var putPath string
	var putBody dnsRecord
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/zones/ZID/dns_records":
			writeResult(w, `[{"id":"REC1","type":"A","name":"x.test.briard.casa","content":"192.168.1.9"}]`)
		case r.Method == http.MethodPut && r.URL.Path == "/zones/ZID/dns_records/REC1":
			putPath = r.URL.Path
			_ = json.NewDecoder(r.Body).Decode(&putBody)
			writeResult(w, `{"id":"REC1"}`)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL)
			http.Error(w, "unexpected", http.StatusBadRequest)
		}
	}))
	defer srv.Close()

	p := newProvider(t, srv)
	if err := p.SetRecord(context.Background(), "x.test.briard.casa", netip.MustParseAddr("192.168.1.50")); err != nil {
		t.Fatal(err)
	}
	if putPath != "/zones/ZID/dns_records/REC1" {
		t.Fatalf("want PUT to existing record, got path %q", putPath)
	}
	if putBody.Content != "192.168.1.50" {
		t.Fatalf("update content = %q, want new VIP", putBody.Content)
	}
}

func TestDeleteRecordDeletesAllMatches(t *testing.T) {
	deleted := map[string]bool{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/zones/ZID/dns_records":
			writeResult(w, `[{"id":"REC1"},{"id":"REC2"}]`)
		case r.Method == http.MethodDelete:
			deleted[r.URL.Path] = true
			writeResult(w, `{"id":"gone"}`)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL)
			http.Error(w, "unexpected", http.StatusBadRequest)
		}
	}))
	defer srv.Close()

	p := newProvider(t, srv)
	if err := p.DeleteRecord(context.Background(), "x.test.briard.casa"); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"/zones/ZID/dns_records/REC1", "/zones/ZID/dns_records/REC2"} {
		if !deleted[want] {
			t.Fatalf("expected DELETE %s; deleted=%v", want, deleted)
		}
	}
}

func TestResolveZoneIDByName(t *testing.T) {
	var zoneQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/zones":
			zoneQuery = r.URL.Query().Get("name")
			writeResult(w, `[{"id":"ZFOUND","name":"briard.casa"}]`)
		case r.Method == http.MethodGet && r.URL.Path == "/zones/ZFOUND/dns_records":
			writeResult(w, `[]`)
		case r.Method == http.MethodPost && r.URL.Path == "/zones/ZFOUND/dns_records":
			writeResult(w, `{"id":"REC1"}`)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL)
			http.Error(w, "unexpected", http.StatusBadRequest)
		}
	}))
	defer srv.Close()

	p, err := New(Config{Token: "tok", ZoneName: "briard.casa", APIBase: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.SetRecord(context.Background(), "x.test.briard.casa", netip.MustParseAddr("192.168.1.50")); err != nil {
		t.Fatal(err)
	}
	if zoneQuery != "briard.casa" {
		t.Fatalf("zone lookup name = %q, want briard.casa", zoneQuery)
	}
	if p.zoneID != "ZFOUND" {
		t.Fatalf("zoneID not cached: %q", p.zoneID)
	}
}

func TestAPIErrorEnvelopeSurfaces(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		io.WriteString(w, `{"success":false,"errors":[{"code":9109,"message":"Unauthorized"}],"result":null}`)
	}))
	defer srv.Close()

	p := newProvider(t, srv)
	err := p.SetRecord(context.Background(), "x.test.briard.casa", netip.MustParseAddr("192.168.1.50"))
	if err == nil {
		t.Fatal("expected error from success:false envelope")
	}
}

func TestNewValidates(t *testing.T) {
	if _, err := New(Config{ZoneID: "Z"}); err == nil {
		t.Fatal("want error on empty token")
	}
	if _, err := New(Config{Token: "t"}); err == nil {
		t.Fatal("want error when neither ZoneID nor ZoneName set")
	}
}

func TestACMEDefaultsToStaging(t *testing.T) {
	p, err := New(Config{Token: "t", ZoneID: "Z"})
	if err != nil {
		t.Fatal(err)
	}
	if p.acmeDir != lego.LEDirectoryStaging {
		t.Fatalf("acmeDir = %q, want LE staging (safe default)", p.acmeDir)
	}
}

// SignCSR must fail fast (before any network/ACME) when its config is missing.
func TestSignCSRRequiresACMEConfig(t *testing.T) {
	p, err := New(Config{Token: "t", ZoneID: "Z"}) // no ACMEEmail / CertDir
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.SignCSR(context.Background(), "x.test.briard.casa", nil); err == nil {
		t.Fatal("want error when ACMEEmail/CertDir unset")
	}
}
