// Package oidc authenticates JWT access tokens from a standard OIDC issuer.
package oidc

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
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

// Authenticator validates access tokens against one issuer.
type Authenticator struct {
	cfg      Config
	verifier *gooidc.IDTokenVerifier
	now      func() time.Time
}

var _ auth.Authenticator = (*Authenticator)(nil)

// New runs discovery against cfg.Issuer once.
func New(ctx context.Context, cfg Config) (*Authenticator, error) {
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	dctx := ctx
	if cfg.HTTPClient != nil {
		dctx = gooidc.ClientContext(ctx, cfg.HTTPClient)
	}
	p, err := gooidc.NewProvider(dctx, cfg.Issuer)
	if err != nil {
		return nil, fmt.Errorf("oidc discovery for issuer %s: %w", cfg.Issuer, err)
	}
	v := p.Verifier(&gooidc.Config{
		SkipClientIDCheck:    true,
		SupportedSigningAlgs: []string{"RS256", "ES256"},
		Now:                  now,
	})
	return &Authenticator{cfg: cfg, verifier: v, now: now}, nil
}

func invalid(format string, args ...any) error {
	return fmt.Errorf("%w: %s", auth.ErrInvalidToken, fmt.Sprintf(format, args...))
}

// Authenticate verifies token and returns its principal.
func (a *Authenticator) Authenticate(ctx context.Context, token string) (auth.Principal, error) {
	if a.cfg.HTTPClient != nil {
		ctx = gooidc.ClientContext(ctx, a.cfg.HTTPClient)
	}
	t, err := a.verifier.Verify(ctx, token)
	if err != nil {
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
		if err := json.Unmarshal(c.Scope, &s); err != nil {
			return auth.Principal{}, invalid("scope is not a string")
		}
		scopes = strings.Fields(s)
	}
	return auth.Principal{Subject: c.Sub, RealmID: a.cfg.RealmID, Scopes: scopes, Mode: "oidc"}, nil
}
