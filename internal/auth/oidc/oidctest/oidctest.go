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

	"github.com/go-jose/go-jose/v4"
)

// Issuer is a fake issuer. Its key set changes only through RotateKey.
type Issuer struct {
	t      testing.TB
	srv    *httptest.Server
	mu     sync.Mutex
	seq    int
	rsaKey *rsa.PrivateKey
	kid    string
	ecKey  *ecdsa.PrivateKey
	ecKid  string
	broken string
}

// NewIssuer starts an issuer that is closed when the test ends.
func NewIssuer(t testing.TB) *Issuer {
	t.Helper()
	i := &Issuer{t: t}
	i.RotateKey()
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer":                                i.URL(),
			"jwks_uri":                              i.URL() + "/jwks",
			"authorization_endpoint":                i.URL() + "/authorize",
			"token_endpoint":                        i.URL() + "/token",
			"id_token_signing_alg_values_supported": []string{"RS256", "ES256"},
		})
	})
	mux.HandleFunc("/jwks", func(w http.ResponseWriter, r *http.Request) {
		i.mu.Lock()
		mode := i.broken
		i.mu.Unlock()
		switch mode {
		case "status":
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		case "garbage":
			_, _ = w.Write([]byte("not json"))
			return
		case "drop":
			if hj, ok := w.(http.Hijacker); ok {
				if c, _, err := hj.Hijack(); err == nil {
					c.Close()
				}
			}
			return
		case "hang":
			<-r.Context().Done()
			return
		}
		i.mu.Lock()
		set := jose.JSONWebKeySet{Keys: []jose.JSONWebKey{
			{Key: &i.rsaKey.PublicKey, KeyID: i.kid, Algorithm: "RS256", Use: "sig"},
			{Key: &i.ecKey.PublicKey, KeyID: i.ecKid, Algorithm: "ES256", Use: "sig"},
		}}
		i.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(set)
	})
	i.srv = httptest.NewServer(mux)
	t.Cleanup(i.srv.Close)
	return i
}

// URL is the issuer identifier.
func (i *Issuer) URL() string { return i.srv.URL }

// Client returns an HTTP client for the issuer.
func (i *Issuer) Client() *http.Client { return i.srv.Client() }

// BreakKeys makes /jwks fail until FixKeys. Modes: "status" (503), "garbage"
// (200, non-JSON body), "drop" (connection closed) and "hang" (no reply until
// the request context ends). Discovery is never broken.
func (i *Issuer) BreakKeys(mode string) {
	switch mode {
	case "status", "garbage", "drop", "hang":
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
