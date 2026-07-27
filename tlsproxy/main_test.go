package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"testing"
	"time"
)

// genCert writes a self-signed cert/key (with the given serial, to tell reloads apart) to
// the paths, stamped with mtime mt so the reloader's mtime check is deterministic.
func genCert(t *testing.T, certPath, keyPath string, serial int64, mt time.Time) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(serial),
		Subject:      pkix.Name{CommonName: "briard-test"},
		DNSNames:     []string{"briard-test.local"},
		NotBefore:    mt.Add(-time.Hour),
		NotAfter:     mt.Add(24 * time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	if err := os.WriteFile(certPath, certPEM, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, keyPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	// Force a deterministic mtime so changed() is not at the mercy of fs timestamp resolution.
	if err := os.Chtimes(certPath, mt, mt); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(keyPath, mt, mt); err != nil {
		t.Fatal(err)
	}
}

// servedSerial dials TLS to addr and returns the serial of the leaf cert the server served.
func servedSerial(t *testing.T, addr string) int64 {
	t.Helper()
	conn, err := tls.Dial("tcp", addr, &tls.Config{InsecureSkipVerify: true})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	return conn.ConnectionState().PeerCertificates[0].SerialNumber.Int64()
}

// The proxy terminates TLS and forwards to the backend, and HOT-RELOADS the cert when it
// changes on disk (no restart) -- the property that makes renewal (V1.6b) gap-free. A
// failed reload keeps serving the last good cert.
func TestCertHotReloadAndProxy(t *testing.T) {
	dir := t.TempDir()
	certPath, keyPath := dir+"/fullchain.pem", dir+"/key.pem"
	t0 := time.Now()
	genCert(t, certPath, keyPath, 1, t0)

	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, "payload-ok")
	}))
	defer backend.Close()
	bu, _ := url.Parse(backend.URL)

	r := &certReloader{certPath: certPath, keyPath: keyPath}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: httputil.NewSingleHostReverseProxy(bu), TLSConfig: &tls.Config{GetCertificate: r.getCertificate}}
	go srv.ServeTLS(ln, "", "")
	defer srv.Close()
	addr := ln.Addr().String()

	// Handshake 1: serves cert serial 1, and proxies to the backend over TLS.
	if got := servedSerial(t, addr); got != 1 {
		t.Fatalf("initial served serial = %d, want 1", got)
	}
	resp, err := (&http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}}).Get("https://" + addr + "/")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(body) != "payload-ok" {
		t.Errorf("proxied body = %q, want payload-ok", body)
	}

	// Renewal: drop a new cert (serial 2) with a later mtime -> next handshake serves it.
	genCert(t, certPath, keyPath, 2, t0.Add(2*time.Second))
	if got := servedSerial(t, addr); got != 2 {
		t.Fatalf("after renewal served serial = %d, want the hot-reloaded 2", got)
	}

	// A half-written (garbage) cert must NOT drop TLS: keep serving the last good one.
	if err := os.WriteFile(certPath, []byte("not a pem"), 0o644); err != nil {
		t.Fatal(err)
	}
	os.Chtimes(certPath, t0.Add(4*time.Second), t0.Add(4*time.Second))
	if got := servedSerial(t, addr); got != 2 {
		t.Errorf("on a bad cert write, served serial = %d, want the last good 2", got)
	}
}
