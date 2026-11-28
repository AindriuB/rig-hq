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
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	gooidc "github.com/coreos/go-oidc/v3/oidc"
	"github.com/go-jose/go-jose/v4"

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
}

var _ auth.Authenticator = (*Authenticator)(nil)

var algs = []jose.SignatureAlgorithm{jose.RS256, jose.ES256}

// slot records, for one Authenticate call, why the keys were not available.
type slot struct {
	mu          sync.Mutex
	fetchFailed bool
	ctxErr      error
}

type slotKey struct{}

func (s *slot) setFetchFailed() {
	s.mu.Lock()
	s.fetchFailed = true
	s.mu.Unlock()
}

func (s *slot) setCtxEnded(err error) {
	s.mu.Lock()
	s.ctxErr = err
	s.mu.Unlock()
}

// fetch is one in-flight JWKS request shared by every caller that misses.
type fetch struct {
	done chan struct{}
	keys []jose.JSONWebKey
	err  error
}

// keySet is a gooidc.KeySet over a key cache and at most one in-flight fetch.
type keySet struct {
	client   *http.Client
	uri      string
	mu       sync.Mutex
	keys     []jose.JSONWebKey
	inflight *fetch
}

func (k *keySet) VerifySignature(ctx context.Context, raw string) ([]byte, error) {
	jws, err := jose.ParseSigned(raw, algs)
	if err != nil || len(jws.Signatures) != 1 {
		return nil, errors.New("malformed token")
	}
	kid := jws.Signatures[0].Header.KeyID
	k.mu.Lock()
	cached := k.keys
	cachedKid := kid != "" && slices.ContainsFunc(cached, func(j jose.JSONWebKey) bool { return j.KeyID == kid })
	if cachedKid || kid == "" {
		if p, ok := verifyWith(jws, cached, kid); ok {
			k.mu.Unlock()
			return p, nil
		}
	}
	if cachedKid {
		k.mu.Unlock()
		return nil, errors.New("signature does not verify")
	}
	f := k.inflight
	if f == nil {
		f = &fetch{done: make(chan struct{})}
		k.inflight = f
		go k.run(f)
	}
	k.mu.Unlock()

	sl, _ := ctx.Value(slotKey{}).(*slot)
	select {
	case <-f.done:
	case <-ctx.Done():
		if sl != nil {
			sl.setCtxEnded(ctx.Err())
		}
		return nil, ctx.Err()
	}
	if f.err != nil {
		if sl != nil {
			sl.setFetchFailed()
		}
		return nil, f.err
	}
	if p, ok := verifyWith(jws, f.keys, kid); ok {
		return p, nil
	}
	return nil, errors.New("no key verifies the signature")
}

func verifyWith(jws *jose.JSONWebSignature, keys []jose.JSONWebKey, kid string) ([]byte, bool) {
	for i := range keys {
		if kid != "" && keys[i].KeyID != kid {
			continue
		}
		if p, err := jws.Verify(&keys[i]); err == nil {
			return p, true
		}
	}
	return nil, false
}

// run performs the fetch on a context detached from every caller; the client
// Timeout bounds it.
func (k *keySet) run(f *fetch) {
	keys, err := k.get()
	k.mu.Lock()
	if err == nil {
		k.keys = keys
	}
	f.keys, f.err = keys, err
	k.inflight = nil
	k.mu.Unlock()
	close(f.done)
}

func (k *keySet) get() ([]jose.JSONWebKey, error) {
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, k.uri, nil)
	if err != nil {
		return nil, err
	}
	resp, err := k.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, fmt.Errorf("fetching keys: status %s", resp.Status)
	}
	var set struct {
		Keys []json.RawMessage `json:"keys"`
	}
	if err := json.Unmarshal(body, &set); err != nil {
		return nil, fmt.Errorf("fetching keys: %w", err)
	}
	if set.Keys == nil {
		return nil, errors.New("fetching keys: no keys array")
	}
	var jwks jose.JSONWebKeySet
	if err := json.Unmarshal(body, &jwks); err != nil {
		return nil, fmt.Errorf("fetching keys: %w", err)
	}
	return jwks.Keys, nil
}

// checkJWKSURI requires an absolute https URL, or http on a loopback host.
func checkJWKSURI(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return fmt.Errorf("jwks_uri %q is not an absolute URL", raw)
	}
	switch u.Scheme {
	case "https":
	case "http":
		if h := u.Hostname(); h != "localhost" && h != "127.0.0.1" && h != "::1" {
			return fmt.Errorf("jwks_uri %q uses http on a non-loopback host", raw)
		}
	default:
		return fmt.Errorf("jwks_uri %q must be http(s)", raw)
	}
	return nil
}

// withRedirectRule returns a shallow copy of c whose CheckRedirect refuses a
// hop that breaks the jwks_uri rule and stops after 10 requests. c is not
// modified.
func withRedirectRule(c *http.Client) *http.Client {
	cp := *c
	cp.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if err := checkJWKSURI(req.URL.String()); err != nil {
			return fmt.Errorf("redirect refused: %w", err)
		}
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		return nil
	}
	return &cp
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
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: defaultTimeout}
	}
	p, err := gooidc.NewProvider(gooidc.ClientContext(ctx, withRedirectRule(client)), cfg.Issuer)
	if err != nil {
		return nil, fmt.Errorf("oidc discovery for issuer %s: %w", cfg.Issuer, err)
	}
	var meta struct {
		JWKSURI string `json:"jwks_uri"`
	}
	if err := p.Claims(&meta); err != nil {
		return nil, fmt.Errorf("oidc discovery for issuer %s: %w", cfg.Issuer, err)
	}
	if err := checkJWKSURI(meta.JWKSURI); err != nil {
		return nil, fmt.Errorf("oidc discovery for issuer %s: %w", cfg.Issuer, err)
	}
	ks := &keySet{client: withRedirectRule(client), uri: meta.JWKSURI}
	v := gooidc.NewVerifier(cfg.Issuer, ks, &gooidc.Config{
		SkipClientIDCheck:    true,
		SupportedSigningAlgs: []string{"RS256", "ES256"},
		Now:                  now,
	})
	return &Authenticator{cfg: cfg, verifier: v, now: now}, nil
}

// scopesOf reads the scope claim: "scope" if the key is present (even as
// null), else "scp". Each is a space-separated string or an array of
// non-empty strings.
func scopesOf(claims map[string]json.RawMessage) ([]string, error) {
	name := "scope"
	v, ok := claims[name]
	if !ok {
		name = "scp"
		if v, ok = claims[name]; !ok {
			return nil, nil
		}
	}
	switch bytes.TrimSpace(v)[0] {
	case '"':
		var s string
		if err := json.Unmarshal(v, &s); err != nil {
			return nil, invalid("%s: %v", name, err)
		}
		return strings.Fields(s), nil
	case '[':
		var arr []any
		if err := json.Unmarshal(v, &arr); err != nil {
			return nil, invalid("%s: %v", name, err)
		}
		var out []string
		for _, e := range arr {
			str, ok := e.(string)
			if !ok || str == "" {
				return nil, invalid("%s: array element is not a non-empty string", name)
			}
			out = append(out, str)
		}
		return out, nil
	}
	return nil, invalid("%s is not a string or array of strings", name)
}

func invalid(format string, args ...any) error {
	return fmt.Errorf("%w: %s", auth.ErrInvalidToken, fmt.Sprintf(format, args...))
}

// precheck rejects, before any key lookup, a token that is malformed, has a
// wrong alg or issuer, or is expired or not yet valid by a.now with no leeway.
func (a *Authenticator) precheck(token string) error {
	jws, err := jose.ParseSigned(token, algs)
	if err != nil || len(jws.Signatures) != 1 {
		return invalid("malformed token or unsupported alg")
	}
	var c struct {
		Iss string   `json:"iss"`
		Exp *float64 `json:"exp"`
		NBF *float64 `json:"nbf"`
	}
	if err := json.Unmarshal(jws.UnsafePayloadWithoutVerification(), &c); err != nil {
		return invalid("claims: %v", err)
	}
	if c.Iss != a.cfg.Issuer {
		return invalid("issuer not accepted")
	}
	now := a.now()
	if c.Exp == nil || now.After(time.Unix(int64(*c.Exp), 0)) {
		return invalid("token expired")
	}
	if c.NBF != nil && now.Before(time.Unix(int64(*c.NBF), 0)) {
		return invalid("token not yet valid")
	}
	return nil
}

// Authenticate verifies token and returns its principal.
func (a *Authenticator) Authenticate(ctx context.Context, token string) (auth.Principal, error) {
	if err := a.precheck(token); err != nil {
		return auth.Principal{}, err
	}
	sl := &slot{}
	t, err := a.verifier.Verify(context.WithValue(ctx, slotKey{}, sl), token)
	if err != nil {
		sl.mu.Lock()
		failed, cerr := sl.fetchFailed, sl.ctxErr
		sl.mu.Unlock()
		switch {
		case cerr != nil:
			return auth.Principal{}, fmt.Errorf("%w: %w: %v", ErrUnavailable, cerr, err)
		case failed:
			return auth.Principal{}, fmt.Errorf("%w: %v", ErrUnavailable, err)
		}
		return auth.Principal{}, fmt.Errorf("%w: %v", auth.ErrInvalidToken, err)
	}
	var c struct {
		Sub      string `json:"sub"`
		AZP      string `json:"azp"`
		ClientID string `json:"client_id"`
	}
	if err := t.Claims(&c); err != nil {
		return auth.Principal{}, invalid("claims: %v", err)
	}
	var raw map[string]json.RawMessage
	if err := t.Claims(&raw); err != nil {
		return auth.Principal{}, invalid("claims: %v", err)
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
	scopes, err := scopesOf(raw)
	if err != nil {
		return auth.Principal{}, err
	}
	return auth.Principal{Subject: c.Sub, RealmID: a.cfg.RealmID, Scopes: scopes, Mode: "oidc"}, nil
}
