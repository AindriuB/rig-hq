// Package oidcdev logs the relay in with the OIDC device-code flow (RFC 8628)
// and keeps its access token fresh. Errors and logs never carry token values.
package oidcdev

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
)

// ErrNoDeviceFlow means the issuer does not advertise a device endpoint.
var ErrNoDeviceFlow = errors.New("oidcdev: issuer offers no device authorization endpoint")

// Refresh failures a caller can tell apart with errors.Is.
var (
	// ErrNoRefreshToken means the stored tokens hold no refresh token.
	ErrNoRefreshToken = errors.New("oidcdev: no refresh token; run `rig-relay login` again")
	// ErrRefreshRejected means the issuer answered invalid_grant.
	ErrRefreshRejected = errors.New("oidcdev: refresh token rejected (invalid_grant); run `rig-relay login` again")
	// ErrIssuerUnreachable means discovery failed, or the token request got no
	// answer or a 5xx.
	ErrIssuerUnreachable = errors.New("oidcdev: issuer unreachable")
)

// Config names the issuer and client. Scopes default to defaultScopes.
type Config struct {
	Issuer, ClientID string
	Scopes           []string
	HTTP             *http.Client
}

// Tokens is a token set the caller persists.
type Tokens struct {
	Access, Refresh string
	Expiry          time.Time
}

// Prompt tells the user where to authorise the login.
type Prompt func(verificationURI, userCode, verificationURIComplete string)

var defaultScopes = []string{"rig.events:write", "offline_access"}

// intervalUnit scales the server's interval and the slow_down step; tests shrink it.
var intervalUnit = time.Second

const refreshWindow = 30 * time.Second

func (c Config) ctx(ctx context.Context) context.Context {
	if c.HTTP != nil {
		return oidc.ClientContext(ctx, c.HTTP)
	}
	return ctx
}

func (c Config) client() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return http.DefaultClient
}

func discover(ctx context.Context, cfg Config) (oauth2.Endpoint, error) {
	p, err := oidc.NewProvider(cfg.ctx(ctx), cfg.Issuer)
	if err != nil {
		return oauth2.Endpoint{}, fmt.Errorf("oidcdev: discover issuer: %w: %w", ErrIssuerUnreachable, err)
	}
	var claims struct {
		Device string `json:"device_authorization_endpoint"`
	}
	if err := p.Claims(&claims); err != nil {
		return oauth2.Endpoint{}, fmt.Errorf("oidcdev: read discovery: %w: %w", ErrIssuerUnreachable, err)
	}
	ep := p.Endpoint()
	ep.DeviceAuthURL = claims.Device
	return ep, nil
}

func (c Config) oauth(ep oauth2.Endpoint) *oauth2.Config {
	sc := c.Scopes
	if len(sc) == 0 {
		sc = defaultScopes
	}
	return &oauth2.Config{ClientID: c.ClientID, Endpoint: ep, Scopes: sc}
}

type tokenResp struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int64  `json:"expires_in"`
	Error        string `json:"error"`
}

// Login runs the device flow and returns the issued tokens.
func Login(ctx context.Context, cfg Config, prompt Prompt) (Tokens, error) {
	ep, err := discover(ctx, cfg)
	if err != nil {
		return Tokens{}, err
	}
	if ep.DeviceAuthURL == "" {
		return Tokens{}, ErrNoDeviceFlow
	}
	oc := cfg.oauth(ep)
	da, err := oc.DeviceAuth(cfg.ctx(ctx))
	if err != nil {
		return Tokens{}, fmt.Errorf("oidcdev: device authorization: %s", describe(err))
	}
	if prompt != nil {
		prompt(da.VerificationURI, da.UserCode, da.VerificationURIComplete)
	}
	interval := time.Duration(da.Interval) * intervalUnit
	if da.Interval <= 0 {
		interval = 5 * intervalUnit
	}
	deadline := time.Time{}
	if !da.Expiry.IsZero() {
		deadline = da.Expiry
	}
	for {
		t := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			t.Stop()
			return Tokens{}, ctx.Err()
		case <-t.C:
		}
		if !deadline.IsZero() && time.Now().After(deadline) {
			return Tokens{}, errors.New("oidcdev: device login failed: expired_token")
		}
		tr, err := post(ctx, cfg, ep.TokenURL, url.Values{
			"grant_type":  {"urn:ietf:params:oauth:grant-type:device_code"},
			"device_code": {da.DeviceCode},
			"client_id":   {cfg.ClientID},
		})
		if err != nil {
			return Tokens{}, err
		}
		switch tr.Error {
		case "":
			return toTokens(tr, ""), nil
		case "authorization_pending":
		case "slow_down":
			interval += 5 * intervalUnit
		default:
			return Tokens{}, fmt.Errorf("oidcdev: device login failed: %s", tr.Error)
		}
	}
}

// post sends a token-endpoint form and decodes the reply; never echoes the body.
func post(ctx context.Context, cfg Config, tokenURL string, form url.Values) (tokenResp, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return tokenResp{}, fmt.Errorf("oidcdev: token request: %w", urlErrOnly(err))
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := cfg.client().Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return tokenResp{}, ctx.Err()
		}
		return tokenResp{}, fmt.Errorf("oidcdev: token request: %w: %w", ErrIssuerUnreachable, urlErrOnly(err))
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 500 {
		return tokenResp{}, fmt.Errorf("oidcdev: token endpoint returned status %d: %w", resp.StatusCode, ErrIssuerUnreachable)
	}
	var tr tokenResp
	if err := json.NewDecoder(http.MaxBytesReader(nil, resp.Body, 1<<20)).Decode(&tr); err != nil {
		return tokenResp{}, fmt.Errorf("oidcdev: token endpoint returned status %d with an unreadable body", resp.StatusCode)
	}
	if tr.Error == "" && (resp.StatusCode != http.StatusOK || tr.AccessToken == "") {
		return tokenResp{}, fmt.Errorf("oidcdev: token endpoint returned status %d without a token", resp.StatusCode)
	}
	return tr, nil
}

// urlErrOnly drops the request URL query/body details from transport errors.
func urlErrOnly(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err
	}
	return err
}

// describe renders an oauth2 error by its code only, never its body.
func describe(err error) string {
	var re *oauth2.RetrieveError
	if errors.As(err, &re) {
		if re.ErrorCode != "" {
			return re.ErrorCode
		}
		return fmt.Sprintf("status %d", re.Response.StatusCode)
	}
	return urlErrOnly(err).Error()
}

func toTokens(tr tokenResp, oldRefresh string) Tokens {
	t := Tokens{Access: tr.AccessToken, Refresh: tr.RefreshToken}
	if t.Refresh == "" {
		t.Refresh = oldRefresh
	}
	if tr.ExpiresIn > 0 {
		t.Expiry = time.Now().Add(time.Duration(tr.ExpiresIn) * time.Second)
	}
	return t
}

// Source hands out a fresh access token, refreshing and persisting as needed.
type Source struct {
	cfg     Config
	persist func(context.Context, Tokens) error

	// sem is a one-slot lock that a waiter can abandon when its ctx ends.
	sem chan struct{}
	t   Tokens
	gen atomic.Uint64
	// dirty marks refreshed tokens not yet persisted; persist is retried until it succeeds.
	dirty bool
	ep    *oauth2.Endpoint

	// Log, when set, receives one warning per streak of failed saves and one
	// info line when a later save succeeds. Set it before first use.
	Log *slog.Logger
	// failing is true while the last save attempt failed.
	failing bool

	// Load and RenewLock share the login with other processes; see shared.go.
	// Set them, and the waits below, before first use.
	Load      func(context.Context) (Tokens, error)
	RenewLock func(context.Context) (release func(), err error)
	// LockWait limits the wait for the lock; 0 waits as long as the context.
	LockWait time.Duration
	// RefusedWait, RetryEvery and WarnAfter default to 3 s, 5 s and 10 s.
	RefusedWait, RetryEvery, WarnAfter time.Duration

	// base is the login last read from or written to the store.
	base       Tokens
	release    func()
	stopRetry  chan struct{}
	unlockable bool
	retired    bool // see Retire
	// dropped is set by Retire: an unread store is then neither renewed past nor
	// written over.
	dropped atomic.Bool

	// held is the login to hand out while the background save runs, which
	// keeps sem for as long as the store takes. mu guards it.
	mu   sync.Mutex
	held Tokens
}

// NewSource wraps t. persist receives every refreshed token set before it is used.
func NewSource(cfg Config, t Tokens, persist func(context.Context, Tokens) error) *Source {
	return &Source{cfg: cfg, t: t, base: t, persist: persist, sem: make(chan struct{}, 1)}
}

// lock takes the source lock, or gives up when ctx ends first.
func (s *Source) lock(ctx context.Context) error {
	select {
	case s.sem <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *Source) unlock() {
	s.mu.Lock()
	s.held = Tokens{}
	if s.stopRetry != nil {
		s.held = s.t
	}
	s.mu.Unlock()
	<-s.sem
}

// Held returns the access token of a login being saved in the background,
// while it is valid. It does not wait for the store.
func (s *Source) Held() (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.held.Access, s.held.valid()
}

// Token returns the access token, refreshing first when under 30 s remain.
func (s *Source) Token(ctx context.Context) (string, error) {
	if tok, ok := s.Held(); ok {
		return tok, nil
	}
	if err := s.lock(ctx); err != nil {
		return "", err
	}
	defer s.unlock()
	if s.t.valid() {
		if s.stopRetry == nil {
			_ = s.saveLocked(ctx) // a replaced login stops the next renewal
		}
		return s.t.Access, nil
	}
	if err := s.renewLocked(ctx); err != nil {
		return "", s.hide(err)
	}
	return s.t.Access, nil
}

// Refresh always refreshes, unless another caller's refresh finished while waiting.
func (s *Source) Refresh(ctx context.Context) error {
	return s.RefreshRefused(ctx, "")
}

// RefreshRefused is Refresh for a caller that knows which access token was
// refused: nothing is renewed if the source has another by now.
func (s *Source) RefreshRefused(ctx context.Context, access string) error {
	gen := s.gen.Load()
	if err := s.lock(ctx); err != nil {
		return err
	}
	defer s.unlock()
	if s.gen.Load() != gen || (access != "" && s.t.Access != access) {
		_ = s.saveLocked(ctx)
		return nil
	}
	if err := s.renewLocked(ctx); err != nil {
		return s.hide(err)
	}
	return nil
}

// Flush saves unsaved tokens, if any, and returns the save error. It ends the
// background save and releases the renewal lock, saved or not.
func (s *Source) Flush(ctx context.Context) error {
	if err := s.lock(ctx); err != nil {
		return err
	}
	defer s.unlock()
	err := s.persistLocked(ctx)
	s.settle()
	if errors.Is(err, ErrLoginReplaced) {
		return nil
	}
	return err
}

// saveLocked tries to save pending tokens. A failure never reaches the caller:
// the tokens stay pending and the save is retried. The one error returned is
// ErrLoginReplaced, when the pending tokens were dropped.
func (s *Source) saveLocked(ctx context.Context) error {
	if !s.dirty || !s.holdForSave(ctx) {
		return nil
	}
	err := s.persistLocked(ctx)
	switch {
	case errors.Is(err, ErrLoginReplaced):
		s.warn("discarding the renewed tokens", "err", err)
		s.failing = false
		s.settle()
		return err
	case err != nil:
		if !s.failing {
			s.failing = true
			s.warn("cannot save refreshed tokens; will retry", "err", err)
		}
		s.startRetry()
	default:
		if s.failing && s.Log != nil {
			s.Log.Info("saved refreshed tokens")
		}
		s.failing = false
		s.settle()
	}
	return nil
}

func (s *Source) refreshLocked(ctx context.Context) error {
	if s.t.Refresh == "" {
		return ErrNoRefreshToken
	}
	// Shared, a token request and its save outlive the caller: stopping between
	// them loses the login for every process.
	shared := s.Load != nil
	if s.ep == nil {
		dctx := ctx
		if shared {
			var cancel context.CancelFunc
			dctx, cancel = context.WithTimeout(ctx, discoverTimeout)
			defer cancel()
		}
		ep, err := discover(dctx, s.cfg)
		if err != nil {
			return err
		}
		s.ep = &ep
	}
	rctx := ctx
	if shared {
		var cancel context.CancelFunc
		rctx, cancel = context.WithTimeout(context.WithoutCancel(ctx), tokenTimeout)
		defer cancel()
	}
	tr, err := post(rctx, s.cfg, s.ep.TokenURL, url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {s.t.Refresh},
		"client_id":     {s.cfg.ClientID},
	})
	if err != nil {
		switch {
		case !shared:
			return err
		case ctx.Err() != nil:
			return ctx.Err()
		case rctx.Err() != nil:
			return fmt.Errorf("oidcdev: token request: %w: %w", ErrIssuerUnreachable, err)
		}
		return err
	}
	switch tr.Error {
	case "":
	case "invalid_grant":
		return ErrRefreshRejected
	default:
		return fmt.Errorf("oidcdev: refresh failed: %s", tr.Error)
	}
	nt := toTokens(tr, s.t.Refresh)
	s.t = nt
	s.gen.Add(1)
	s.dirty = true
	return s.saveLocked(ctx)
}

// persistLocked persists pending refreshed tokens; on failure they stay pending.
func (s *Source) persistLocked(ctx context.Context) error {
	if !s.dirty {
		return nil
	}
	if s.Load != nil {
		rctx := context.WithoutCancel(ctx)
		if s.dropped.Load() {
			rctx = ctx // nothing is written unread, so the wait can be given up
		}
		stored, err := s.load(rctx)
		switch {
		case errors.Is(err, ErrLoginReplaced):
			s.dirty = false
			return err
		case err != nil && s.dropped.Load():
			return fmt.Errorf("oidcdev: read saved login: %w", err)
		case err == nil && s.newer(stored) && !same(stored, s.t):
			s.adopt(stored) // written without the lock: it wins
			return nil
		}
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.WithoutCancel(ctx), saveTimeout)
		defer cancel()
	}
	if s.persist != nil {
		if err := s.persist(ctx, s.t); err != nil {
			return fmt.Errorf("oidcdev: persist refreshed tokens: %w", err)
		}
	}
	s.base = s.t
	s.dirty = false
	return nil
}
