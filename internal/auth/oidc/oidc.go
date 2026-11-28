// Package oidc authenticates JWT access tokens from a standard OIDC issuer.
package oidc

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	gooidc "github.com/coreos/go-oidc/v3/oidc"

	"github.com/AindriuB/rig-hq/internal/auth"
)

// Config configures an Authenticator.
type Config struct {
	Issuer     string
	Audiences  []string
	ClientIDs  []string
	RealmID    int64
	HTTPClient *http.Client
	Now        func() time.Time
}

// ErrUnavailable means the issuer's keys could not be fetched, so the token
// could not be checked. It does not wrap auth.ErrInvalidToken.
var ErrUnavailable = errors.New("oidc: issuer keys unavailable")

// defaultTimeout is the timeout of the client New builds when HTTPClient is nil.
var defaultTimeout = 10 * time.Second

// Authenticator validates access tokens against one issuer.
type Authenticator struct {
	cfg      Config
	verifier *gooidc.IDTokenVerifier
	now      func() time.Time
	client   *http.Client
	rec      *recorder
}

var _ auth.Authenticator = (*Authenticator)(nil)

// recorder wraps a transport and counts failed JWKS fetches.
type recorder struct {
	base     http.RoundTripper
	mu       sync.RWMutex
	jwksURI  string
	failures atomic.Int64
}

func (r *recorder) setJWKS(u string) {
	r.mu.Lock()
	r.jwksURI = u
	r.mu.Unlock()
}

func (r *recorder) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := r.base.RoundTrip(req)
	r.mu.RLock()
	uri := r.jwksURI
	r.mu.RUnlock()
	if uri == "" || req.URL.String() != uri {
		return resp, err
	}
	if err != nil {
		r.failures.Add(1)
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		r.failures.Add(1)
		return resp, nil
	}
	body, rerr := io.ReadAll(resp.Body)
	resp.Body.Close()
	if rerr != nil {
		r.failures.Add(1)
		return nil, rerr
	}
	var set struct {
		Keys []json.RawMessage `json:"keys"`
	}
	if json.Unmarshal(body, &set) != nil || set.Keys == nil {
		r.failures.Add(1)
	}
	resp.Body = io.NopCloser(bytes.NewReader(body))
	return resp, nil
}

// New runs discovery against cfg.Issuer once.
func New(ctx context.Context, cfg Config) (*Authenticator, error) {
	if slices.Contains(cfg.Audiences, "") || slices.Contains(cfg.ClientIDs, "") {
		return nil, errors.New("oidc: empty entry in Audiences or ClientIDs")
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	var client http.Client
	if cfg.HTTPClient != nil {
		client = *cfg.HTTPClient
	} else {
		client.Timeout = defaultTimeout
	}
	base := client.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	rec := &recorder{base: base}
	client.Transport = rec
	dctx := gooidc.ClientContext(ctx, &client)
	p, err := gooidc.NewProvider(dctx, cfg.Issuer)
	if err != nil {
		return nil, fmt.Errorf("oidc discovery for issuer %s: %w", cfg.Issuer, err)
	}
	var meta struct {
		JWKSURI string `json:"jwks_uri"`
	}
	if err := p.Claims(&meta); err != nil {
		return nil, fmt.Errorf("oidc discovery for issuer %s: %w", cfg.Issuer, err)
	}
	rec.setJWKS(meta.JWKSURI)
	v := p.Verifier(&gooidc.Config{
		SkipClientIDCheck:    true,
		SupportedSigningAlgs: []string{"RS256", "ES256"},
		Now:                  now,
	})
	return &Authenticator{cfg: cfg, verifier: v, now: now, client: &client, rec: rec}, nil
}

func invalid(format string, args ...any) error {
	return fmt.Errorf("%w: %s", auth.ErrInvalidToken, fmt.Sprintf(format, args...))
}

// Authenticate verifies token and returns its principal.
func (a *Authenticator) Authenticate(ctx context.Context, token string) (auth.Principal, error) {
	ctx = gooidc.ClientContext(ctx, a.client)
	before := a.rec.failures.Load()
	t, err := a.verifier.Verify(ctx, token)
	if err != nil {
		if a.rec.failures.Load() > before {
			return auth.Principal{}, fmt.Errorf("%w: %v", ErrUnavailable, err)
		}
		return auth.Principal{}, fmt.Errorf("%w: %v", auth.ErrInvalidToken, err)
	}
	var c struct {
		Sub      string          `json:"sub"`
		NBF      *float64        `json:"nbf"`
		AZP      string          `json:"azp"`
		ClientID string          `json:"client_id"`
		Scope    json.RawMessage `json:"scope"`
	}
	if err := t.Claims(&c); err != nil {
		return auth.Principal{}, invalid("claims: %v", err)
	}
	if c.NBF != nil && a.now().Before(time.Unix(int64(*c.NBF), 0)) {
		return auth.Principal{}, invalid("token not yet valid")
	}
	if !slices.ContainsFunc(t.Audience, func(s string) bool { return slices.Contains(a.cfg.Audiences, s) }) {
		return auth.Principal{}, invalid("audience not accepted")
	}
	if len(a.cfg.ClientIDs) > 0 && !slices.Contains(a.cfg.ClientIDs, c.AZP) && !slices.Contains(a.cfg.ClientIDs, c.ClientID) {
		return auth.Principal{}, invalid("client not accepted")
	}
	if c.Sub == "" {
		return auth.Principal{}, invalid("empty sub")
	}
	var scopes []string
	if len(c.Scope) > 0 {
		var s string
		if bytes.Equal(bytes.TrimSpace(c.Scope), []byte("null")) {
			return auth.Principal{}, invalid("scope is not a string")
		}
		if err := json.Unmarshal(c.Scope, &s); err != nil {
			return auth.Principal{}, invalid("scope is not a string")
		}
		scopes = strings.Fields(s)
	}
	return auth.Principal{Subject: c.Sub, RealmID: a.cfg.RealmID, Scopes: scopes, Mode: "oidc"}, nil
}
