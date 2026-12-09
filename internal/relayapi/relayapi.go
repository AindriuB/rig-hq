// Package relayapi serves POST /v1/invites/redeem, POST /v1/relay-tokens and
// DELETE /v1/relay-tokens/{id}: invite redemption and per-clone service tokens.
package relayapi

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"regexp"
	"sync"
	"time"

	"github.com/AindriuB/rig-hq/internal/api"
	"github.com/AindriuB/rig-hq/internal/auth"
	"github.com/AindriuB/rig-hq/internal/auth/builtin"
	"github.com/AindriuB/rig-hq/internal/httpx"
	"github.com/AindriuB/rig-hq/internal/repokey"
	"github.com/AindriuB/rig-hq/internal/store/postgres"
)

// MaxBody is the largest accepted request body.
const MaxBody = 4 << 10

const (
	devTTL     = 90 * 24 * time.Hour
	serviceTTL = 366 * 24 * time.Hour
)

var cloneIDRE = regexp.MustCompile(`^c-[a-z2-7]{26}$`)

// Store is the part of the Postgres store the handlers need.
type Store interface {
	RedeemInvite(ctx context.Context, codeHash string, now time.Time, dev postgres.Token) (postgres.Invite, error)
	CanWriteRepo(ctx context.Context, realm int64, subject, repoKey string) (bool, error)
	MintRelayToken(ctx context.Context, realm int64, t postgres.Token) error
	RelayToken(ctx context.Context, realm int64, id string) (postgres.Token, error)
	RevokeToken(ctx context.Context, realm int64, id string, at time.Time) error
}

// Deps are the handlers' dependencies.
type Deps struct {
	Store     Store
	Log       *slog.Logger
	Mode      string
	PublicURL string
	Now       func() time.Time
}

// Routes returns the three routes. Each call has its own failed-redeem limiter.
func Routes(d Deps) []api.Route {
	if d.Now == nil {
		d.Now = time.Now
	}
	h := &handler{d: d, lim: &limiter{tokens: burst}}
	return []api.Route{
		{Pattern: "POST /v1/invites/redeem", Handler: http.HandlerFunc(h.redeem), Public: true},
		{Pattern: "POST /v1/relay-tokens", Handler: auth.RequireScope(auth.ScopeReposRegister, http.HandlerFunc(h.mint))},
		{Pattern: "DELETE /v1/relay-tokens/{id}", Handler: http.HandlerFunc(h.revoke)},
	}
}

type handler struct {
	d   Deps
	lim *limiter
}

const (
	rate  = 10.0 // tokens per second
	burst = 20.0
)

// limiter is a token bucket charged only by failed redeems.
type limiter struct {
	mu     sync.Mutex
	tokens float64
	at     time.Time // last refill
	charge time.Time // last charge
}

func (l *limiter) refill(now time.Time) {
	if !l.at.IsZero() && now.After(l.at) {
		l.tokens = min(burst, l.tokens+now.Sub(l.at).Seconds()*rate)
	}
	l.at = now
}

// blocked reports whether the bucket is empty and was charged within 1 s.
func (l *limiter) blocked(now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.refill(now)
	return l.tokens < 1 && now.Sub(l.charge) <= time.Second
}

func (l *limiter) chargeOne(now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.refill(now)
	l.tokens = max(0, l.tokens-1)
	l.charge = now
}

func (h *handler) unsupported(w http.ResponseWriter) bool {
	if h.d.Mode == "builtin" {
		return false
	}
	httpx.Problem(w, http.StatusConflict, "MODE_UNSUPPORTED", "not available in this auth mode", nil)
	return true
}

func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	const shape = "body must be a JSON object with only the documented fields, at most 4 KiB"
	err := httpx.DecodeBody(w, r, MaxBody, false, v)
	if err == nil {
		return true
	}
	field := "body"
	if k, ok := httpx.UnknownKey(err); ok {
		field = k
	}
	httpx.Problem(w, http.StatusUnprocessableEntity, "INVALID_REQUEST", shape, map[string]any{"field": field})
	return false
}

func (h *handler) redeem(w http.ResponseWriter, r *http.Request) {
	if h.unsupported(w) {
		return
	}
	now := h.d.Now()
	if h.lim.blocked(now) {
		w.Header().Set("Retry-After", "1")
		httpx.Problem(w, http.StatusTooManyRequests, "RATE_LIMITED", "too many failed redemptions, retry shortly", nil)
		return
	}
	var b struct {
		Code string `json:"code"`
	}
	if !decode(w, r, &b) {
		return
	}
	fail := func(status int, code, detail string) {
		h.lim.chargeOne(now)
		httpx.Problem(w, status, code, detail, nil)
	}
	if !builtin.ValidInviteCode(b.Code) {
		fail(http.StatusNotFound, "INVITE_NOT_FOUND", "invite not found")
		return
	}
	tok, hash, err := builtin.Generate()
	if err != nil {
		httpx.StoreError(w, h.d.Log, errors.New("generate token"))
		return
	}
	// The invite id is not known before redemption, so the name cannot carry it.
	dev := postgres.Token{
		ID: builtin.NewID(), Name: "invite", Hash: hash,
		Scopes:    []string{auth.ScopeRead, auth.ScopeReposRegister, auth.ScopeTeamsJoin},
		CreatedAt: now, ExpiresAt: now.Add(devTTL),
	}
	inv, err := h.d.Store.RedeemInvite(r.Context(), builtin.Hash(b.Code), now, dev)
	switch {
	case err == nil:
	case errors.Is(err, postgres.ErrInviteNotFound):
		fail(http.StatusNotFound, "INVITE_NOT_FOUND", "invite not found")
		return
	case errors.Is(err, postgres.ErrInviteUsed):
		fail(http.StatusGone, "INVITE_USED", "invite already used")
		return
	case errors.Is(err, postgres.ErrInviteExpired):
		fail(http.StatusGone, "INVITE_EXPIRED", "invite expired")
		return
	case errors.Is(err, postgres.ErrInviteRevoked):
		fail(http.StatusGone, "INVITE_REVOKED", "invite revoked")
		return
	default:
		httpx.StoreError(w, h.d.Log, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{
		"token": tok, "subject": inv.Subject, "team": inv.Team,
		"server_url": h.d.PublicURL, "expires_at": dev.ExpiresAt,
	})
}

func (h *handler) mint(w http.ResponseWriter, r *http.Request) {
	if h.unsupported(w) {
		return
	}
	p, _ := auth.FromContext(r.Context())
	if p.RepoKey != "" {
		httpx.Problem(w, http.StatusForbidden, "REPO_TOKEN_RESTRICTED", "a repo-bound token cannot mint tokens", nil)
		return
	}
	var b struct {
		Repo    string `json:"repo"`
		CloneID string `json:"clone_id"`
	}
	if !decode(w, r, &b) {
		return
	}
	invalid := func(field, detail string) {
		httpx.Problem(w, http.StatusUnprocessableEntity, "INVALID_REQUEST", detail, map[string]any{"field": field})
	}
	if err := repokey.Valid(b.Repo); err != nil {
		invalid("repo", err.Error())
		return
	}
	if !cloneIDRE.MatchString(b.CloneID) {
		invalid("clone_id", "clone_id must match c- followed by 26 base32 characters")
		return
	}
	ok, err := h.d.Store.CanWriteRepo(r.Context(), p.RealmID, p.Subject, b.Repo)
	if err != nil {
		httpx.StoreError(w, h.d.Log, err)
		return
	}
	if !ok {
		httpx.Problem(w, http.StatusForbidden, "REPO_NOT_REGISTERED", "repo is not registered for this caller", nil)
		return
	}
	tok, hash, err := builtin.Generate()
	if err != nil {
		httpx.StoreError(w, h.d.Log, errors.New("generate token"))
		return
	}
	now := h.d.Now()
	t := postgres.Token{
		ID: builtin.NewID(), Subject: p.Subject, Name: "relay:" + b.Repo + ":" + b.CloneID,
		Scopes: []string{auth.ScopeEventsWrite}, Hash: hash, RepoKey: b.Repo, ParentTokenID: p.TokenID,
		CreatedAt: now, ExpiresAt: now.Add(serviceTTL),
	}
	err = h.d.Store.MintRelayToken(r.Context(), p.RealmID, t)
	if errors.Is(err, postgres.ErrParentRevoked) {
		httpx.Problem(w, http.StatusUnauthorized, "INVALID_TOKEN", "invalid token", nil)
		return
	}
	if err != nil {
		httpx.StoreError(w, h.d.Log, err)
		return
	}
	httpx.JSON(w, http.StatusCreated, map[string]any{"id": t.ID, "token": tok, "expires_at": t.ExpiresAt})
}

func (h *handler) revoke(w http.ResponseWriter, r *http.Request) {
	p, ok := auth.FromContext(r.Context())
	if !ok {
		httpx.Problem(w, http.StatusUnauthorized, "UNAUTHENTICATED", "authentication required", nil)
		return
	}
	id := r.PathValue("id")
	notFound := func() { httpx.Problem(w, http.StatusNotFound, "NOT_FOUND", "not found", nil) }
	t, err := h.d.Store.RelayToken(r.Context(), p.RealmID, id)
	if errors.Is(err, postgres.ErrNotFound) {
		notFound()
		return
	}
	if err != nil {
		httpx.StoreError(w, h.d.Log, err)
		return
	}
	allowed := p.TokenID == id ||
		(p.Subject == t.Subject && p.HasScope(auth.ScopeReposRegister)) ||
		p.HasScope(auth.ScopeAdmin)
	if !allowed {
		notFound()
		return
	}
	if err := h.d.Store.RevokeToken(r.Context(), p.RealmID, id, h.d.Now()); err != nil {
		if errors.Is(err, postgres.ErrNotFound) {
			notFound()
			return
		}
		httpx.StoreError(w, h.d.Log, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
