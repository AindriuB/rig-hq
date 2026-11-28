// Package oidctest is a test OIDC issuer serving discovery and JWKS over httptest.
package oidctest

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
)

// Issuer is a fake issuer. Its key set changes only through RotateKey.
type Issuer struct {
	t         testing.TB
	srv       *httptest.Server
	mu        sync.Mutex
	seq       int
	rsaKey    *rsa.PrivateKey
	kid       string
	ecKey     *ecdsa.PrivateKey
	ecKid     string
	broken    string
	fix       chan struct{}
	slow      time.Duration
	hits      int
	redirect  bool
	awayTo    string
	awayHits  int
	done      chan struct{}
	closeOnce sync.Once
}

// NewIssuer starts an issuer that is closed when the test ends.
func NewIssuer(t testing.TB) *Issuer {
	t.Helper()
	i := &Issuer{t: t, done: make(chan struct{}), fix: make(chan struct{})}
	i.RotateKey()
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		i.mu.Lock()
		uri := i.URL() + "/jwks"
		if i.redirect {
			uri = i.URL() + "/certs"
		}
		if i.awayTo != "" {
			uri = i.URL() + "/away"
		}
		i.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer":                                i.URL(),
			"jwks_uri":                              uri,
			"authorization_endpoint":                i.URL() + "/authorize",
			"token_endpoint":                        i.URL() + "/token",
			"id_token_signing_alg_values_supported": []string{"RS256", "ES256"},
		})
	})
	mux.HandleFunc("/jwks", i.serveJWKS)
	mux.HandleFunc("/certs/", i.serveJWKS)
	mux.HandleFunc("/away", func(w http.ResponseWriter, r *http.Request) {
		i.mu.Lock()
		i.awayHits++
		to := i.awayTo
		i.mu.Unlock()
		http.Redirect(w, r, to, http.StatusFound)
	})
	mux.HandleFunc("/certs", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/certs/", http.StatusMovedPermanently)
	})
	i.srv = httptest.NewServer(mux)
	t.Cleanup(i.Close)
	return i
}

// wait sleeps d unless the request or the issuer ends first.
func (i *Issuer) wait(r *http.Request, d time.Duration) {
	if d <= 0 {
		return
	}
	tm := time.NewTimer(d)
	defer tm.Stop()
	select {
	case <-tm.C:
	case <-r.Context().Done():
	case <-i.done:
	}
}

func (i *Issuer) serveJWKS(w http.ResponseWriter, r *http.Request) {
	i.mu.Lock()
	i.hits++
	mode, slow, fix := i.broken, i.slow, i.fix
	i.mu.Unlock()
	flush := func() {
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
	}
	switch mode {
	case "drop":
		if hj, ok := w.(http.Hijacker); ok {
			if c, _, err := hj.Hijack(); err == nil {
				c.Close()
			}
		}
		return
	case "hang":
		select {
		case <-fix:
			// FixKeys: serve the current keys below.
		case <-r.Context().Done():
			return
		case <-i.done:
			return
		}
		mode = ""
	}
	var status int
	var body []byte
	switch mode {
	case "status":
		status, body = http.StatusServiceUnavailable, []byte("unavailable")
	case "garbage":
		status, body = http.StatusOK, []byte("not json")
	case "nokeys":
		status, body = http.StatusOK, []byte(`{"issuer":"x"}`)
	default:
		i.mu.Lock()
		set := jose.JSONWebKeySet{Keys: []jose.JSONWebKey{
			{Key: &i.rsaKey.PublicKey, KeyID: i.kid, Algorithm: "RS256", Use: "sig"},
			{Key: &i.ecKey.PublicKey, KeyID: i.ecKid, Algorithm: "ES256", Use: "sig"},
		}}
		i.mu.Unlock()
		body, _ = json.Marshal(set)
		status = http.StatusOK
		w.Header().Set("Content-Type", "application/json")
	}
	w.WriteHeader(status)
	if slow > 0 {
		flush()
		i.wait(r, slow)
	}
	_, _ = w.Write(body)
}

// JWKSHits is the number of requests the final JWKS handler has received. A
// redirect hop does not count.
func (i *Issuer) JWKSHits() int {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.hits
}

// SlowBody makes the JWKS handler send and flush its headers, then send the
// body after d. It applies to good keys and to the status, garbage and nokeys
// modes.
func (i *Issuer) SlowBody(d time.Duration) {
	i.mu.Lock()
	i.slow = d
	i.mu.Unlock()
}

// RedirectJWKS makes discovery's jwks_uri /certs, which answers 301 to
// /certs/, which serves the keys. Call it before the Authenticator's New.
func (i *Issuer) RedirectJWKS() {
	i.mu.Lock()
	i.redirect = true
	i.mu.Unlock()
}

// RedirectJWKSTo makes discovery's jwks_uri /away, which answers 302 with
// Location: location. Call it before the Authenticator's New.
func (i *Issuer) RedirectJWKSTo(location string) {
	i.mu.Lock()
	i.awayTo = location
	i.mu.Unlock()
}

// RedirectHits is the number of requests /away has received.
func (i *Issuer) RedirectHits() int {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.awayHits
}

// Close releases hanging JWKS handlers, then closes the server. It is
// idempotent.
func (i *Issuer) Close() {
	i.closeOnce.Do(func() {
		close(i.done)
		i.srv.Close()
	})
}

// URL is the issuer identifier.
func (i *Issuer) URL() string { return i.srv.URL }

// Client returns an HTTP client for the issuer.
func (i *Issuer) Client() *http.Client { return i.srv.Client() }

// BreakKeys makes /jwks fail until FixKeys. Modes: "status" (503), "garbage"
// (200, non-JSON body), "nokeys" (200, a JSON object without keys), "drop"
// (connection closed) and "hang" (no reply until FixKeys, Close or the end of
// the request context). Discovery is never broken.
//
// Issuer.Client() has no Timeout: a test that uses "hang" must give its
// client a Timeout (or end the request context), or the fetch never ends.
// Close releases a hanging handler, so cleanup does not block.
func (i *Issuer) BreakKeys(mode string) {
	switch mode {
	case "status", "garbage", "nokeys", "drop", "hang":
	default:
		i.t.Fatalf("oidctest: unknown BreakKeys mode %q", mode)
	}
	i.mu.Lock()
	i.broken = mode
	i.mu.Unlock()
}

// FixKeys ends BreakKeys.
func (i *Issuer) FixKeys() {
	i.mu.Lock()
	i.broken = ""
	close(i.fix)
	i.fix = make(chan struct{})
	i.mu.Unlock()
}

// RotateKey replaces the signing keys with new ones under new kids.
func (i *Issuer) RotateKey() {
	rk, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		i.t.Fatalf("oidctest: rsa key: %v", err)
	}
	ek, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		i.t.Fatalf("oidctest: ec key: %v", err)
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	i.seq++
	i.rsaKey, i.ecKey = rk, ek
	i.kid = fmt.Sprintf("rsa-%d", i.seq)
	i.ecKid = fmt.Sprintf("ec-%d", i.seq)
}

// Sign signs claims with the current RS256 key.
func (i *Issuer) Sign(claims map[string]any) string { return i.SignWith("RS256", claims) }

// SignWith signs claims with alg: RS256, ES256, HS256 or none.
func (i *Issuer) SignWith(alg string, claims map[string]any) string {
	i.t.Helper()
	payload, err := json.Marshal(claims)
	if err != nil {
		i.t.Fatalf("oidctest: claims: %v", err)
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	if alg == "none" {
		enc := base64.RawURLEncoding.EncodeToString
		hdr, _ := json.Marshal(map[string]string{"alg": "none", "typ": "JWT"})
		return enc(hdr) + "." + enc(payload) + "."
	}
	var key any
	opts := (&jose.SignerOptions{}).WithType("JWT")
	switch alg {
	case "RS256":
		key = jose.JSONWebKey{Key: i.rsaKey, KeyID: i.kid}
	case "ES256":
		key = jose.JSONWebKey{Key: i.ecKey, KeyID: i.ecKid}
	case "HS256":
		key = jose.JSONWebKey{Key: []byte("0123456789abcdef0123456789abcdef"), KeyID: i.kid}
	default:
		i.t.Fatalf("oidctest: unsupported alg %q", alg)
	}
	s, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.SignatureAlgorithm(alg), Key: key}, opts)
	if err != nil {
		i.t.Fatalf("oidctest: signer: %v", err)
	}
	obj, err := s.Sign(payload)
	if err != nil {
		i.t.Fatalf("oidctest: sign: %v", err)
	}
	out, err := obj.CompactSerialize()
	if err != nil {
		i.t.Fatalf("oidctest: serialize: %v", err)
	}
	return out
}
