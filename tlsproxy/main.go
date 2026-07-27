// Command tlsproxy terminates TLS at the service VIP and reverse-proxies to the local
// payload (V1.6a) — the serving layer that makes `https://<name>` true, completing v0's
// deferred half of "reachable by name with TLS" (M2.3 proved issuance; nothing served it).
//
// It is promoter-owned (runs on the DRBD primary alongside the VIP), reads its cert/key
// from the DRBD volume — so they replicate and survive failover with the data — and
// HOT-RELOADS them when they change on disk. That last property is what lets the renewal
// loop (V1.6b) drop a fresh cert in with no restart and no handshake gap: the next TLS
// handshake picks it up. A reload that fails (a half-written cert) keeps serving the last
// good one, so renewal is crash-safe without needing atomic writes.
package main

import (
	"crypto/tls"
	"flag"
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"sync"
	"time"
)

func main() {
	listen := flag.String("listen", ":443", "TLS listen address (on the VIP)")
	backend := flag.String("backend", "http://127.0.0.1:8080", "plain-HTTP payload to proxy to")
	certPath := flag.String("cert", "/var/lib/briard/tls/fullchain.pem", "certificate chain PEM (on the DRBD volume)")
	keyPath := flag.String("key", "/var/lib/briard/tls/key.pem", "private key PEM (on the DRBD volume)")
	flag.Parse()

	backendURL, err := url.Parse(*backend)
	if err != nil {
		log.Fatalf("tlsproxy: bad -backend %q: %v", *backend, err)
	}
	r := &certReloader{certPath: *certPath, keyPath: *keyPath}
	if _, err := r.load(); err != nil {
		// Not fatal: the renewal loop (V1.6b) may issue the cert after we start. We come up
		// listening; getCertificate serves TLS once the cert appears (handshakes error
		// until then — nothing reaches :443 before a cert exists anyway).
		log.Printf("tlsproxy: no cert yet (%v); listening, will serve once it appears", err)
	}

	proxy := httputil.NewSingleHostReverseProxy(backendURL)
	srv := &http.Server{
		Addr:      *listen,
		Handler:   proxy,
		TLSConfig: &tls.Config{GetCertificate: r.getCertificate},
		// Sane timeout so a stuck client can't pin a connection forever.
		ReadHeaderTimeout: 10 * time.Second,
	}
	log.Printf("tlsproxy: terminating TLS on %s -> %s (cert %s)", *listen, *backend, *certPath)
	// Cert/key come from TLSConfig.GetCertificate, so ListenAndServeTLS takes empty paths.
	if err := srv.ListenAndServeTLS("", ""); err != nil {
		log.Fatalf("tlsproxy: %v", err)
	}
}

// certReloader serves the current cert, reloading from disk when the files change (mtime),
// and keeps the last good cert if a reload fails — so a renewal is picked up live without a
// restart, and a half-written cert never drops TLS.
type certReloader struct {
	certPath, keyPath string

	mu       sync.RWMutex
	cached   *tls.Certificate
	certTime time.Time // cert file mtime when cached
	keyTime  time.Time // key file mtime when cached
}

// getCertificate is the tls.Config.GetCertificate hook (called per handshake): it reloads
// from disk when the cert/key mtimes changed, otherwise serves the cached cert.
func (r *certReloader) getCertificate(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	if !r.changed() {
		r.mu.RLock()
		c := r.cached
		r.mu.RUnlock()
		if c != nil {
			return c, nil
		}
	}
	c, err := r.load()
	if err != nil {
		// A failed reload (e.g. a half-written cert mid-renewal) must not drop TLS: keep
		// serving the last good cert if we have one.
		r.mu.RLock()
		prev := r.cached
		r.mu.RUnlock()
		if prev != nil {
			log.Printf("tlsproxy: cert reload failed, keeping the current cert: %v", err)
			return prev, nil
		}
		return nil, err
	}
	return c, nil
}

// changed reports whether the cert or key file mtime differs from the cached load (or
// nothing is cached / the files can't be stat'd -> attempt a reload).
func (r *certReloader) changed() bool {
	ci, cerr := os.Stat(r.certPath)
	ki, kerr := os.Stat(r.keyPath)
	if cerr != nil || kerr != nil {
		return true
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.cached == nil || !ci.ModTime().Equal(r.certTime) || !ki.ModTime().Equal(r.keyTime)
}

// load reads the cert/key from disk and caches them with their mtimes.
func (r *certReloader) load() (*tls.Certificate, error) {
	cert, err := tls.LoadX509KeyPair(r.certPath, r.keyPath)
	if err != nil {
		return nil, err
	}
	ci, _ := os.Stat(r.certPath)
	ki, _ := os.Stat(r.keyPath)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.cached = &cert
	if ci != nil {
		r.certTime = ci.ModTime()
	}
	if ki != nil {
		r.keyTime = ki.ModTime()
	}
	return &cert, nil
}
