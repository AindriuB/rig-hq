// Package auth holds the principal model and the bearer middleware that the
// builtin and OIDC authenticators plug into.
package auth

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/AindriuB/rig-hq/internal/httpx"
)

const (
	ScopeEventsWrite = "rig.events:write"
	ScopeRead        = "rig.read"
	ScopeAdmin       = "rig.admin"
	ScopeReadOrg     = "rig.read:org"
	ScopeCostRead    = "rig.cost:read"

	ScopeReposRegister = "rig.repos:register"
	ScopeTeamsJoin     = "rig.teams:join"
	ScopeNoticesWrite  = "rig.notices:write"
)

// DefaultRealmID is the single realm used until multi-realm support lands.
const DefaultRealmID int64 = 1

// Principal is the authenticated caller. TokenID is set for builtin principals only.
type Principal struct {
	Subject string
	RealmID int64
	Scopes  []string
	Teams   []string
	Mode    string
	TokenID string
	// RepoKey confines a repo-bound principal; empty means unrestricted.
	RepoKey string
}

// HasScope reports whether the principal holds exactly scope.
func (p Principal) HasScope(scope string) bool {
	return slices.Contains(p.Scopes, scope)
}

// ErrInvalidToken is wrapped by an Authenticator to reject a presented token.
var ErrInvalidToken = errors.New("invalid token")

// Authenticator turns a bearer token into a Principal.
type Authenticator interface {
	Authenticate(ctx context.Context, token string) (Principal, error)
}

type ctxKey struct{}

// FromContext returns the principal stored by Middleware.
func FromContext(ctx context.Context) (Principal, bool) {
	p, ok := ctx.Value(ctxKey{}).(Principal)
	return p, ok
}

func writeError(w http.ResponseWriter, status int, challenge, code, message string) {
	if challenge != "" {
		w.Header().Set("WWW-Authenticate", challenge)
	}
	httpx.Problem(w, status, code, message, nil)
}

// RetryAfterSeconds is the delay-seconds value of the Retry-After header sent
// with every 503 AUTH_UNAVAILABLE.
const RetryAfterSeconds = httpx.RetryAfterSeconds

const challengeBase = `Bearer realm="righq"`

// Middleware authenticates the Authorization bearer token with a. The query
// string is never consulted.
func Middleware(a Authenticator) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			scheme, token, _ := strings.Cut(strings.TrimSpace(r.Header.Get("Authorization")), " ")
			token = strings.TrimSpace(token)
			if !strings.EqualFold(scheme, "Bearer") || token == "" {
				writeError(w, http.StatusUnauthorized, challengeBase, "UNAUTHENTICATED", "authentication required")
				return
			}
			p, err := a.Authenticate(r.Context(), token)
			switch {
			case errors.Is(err, ErrInvalidToken):
				writeError(w, http.StatusUnauthorized, challengeBase+`, error="invalid_token"`, "INVALID_TOKEN", "invalid token")
				return
			case err != nil:
				w.Header().Set("Retry-After", RetryAfterSeconds)
				writeError(w, http.StatusServiceUnavailable, "", "AUTH_UNAVAILABLE", "authentication unavailable")
				return
			}
			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), ctxKey{}, p)))
		})
	}
}

// RequireScope rejects requests whose principal lacks scope. It must run
// behind Middleware.
func RequireScope(scope string, h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, ok := FromContext(r.Context())
		if !ok {
			writeError(w, http.StatusUnauthorized, challengeBase, "UNAUTHENTICATED", "authentication required")
			return
		}
		if !p.HasScope(scope) {
			writeError(w, http.StatusForbidden, challengeBase+`, error="insufficient_scope", scope="`+scope+`"`, "INSUFFICIENT_SCOPE", "insufficient scope")
			return
		}
		h.ServeHTTP(w, r)
	})
}

// RepoGuard confines a repo-bound principal to POST /v1/events and the
// revocation of its own token. pattern is the matched route pattern. It must
// run behind Middleware; with no principal or an unbound one it calls next.
func RepoGuard(pattern string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, ok := FromContext(r.Context())
		if !ok || p.RepoKey == "" {
			next.ServeHTTP(w, r)
			return
		}
		switch {
		case pattern == "POST /v1/events":
		case pattern == "DELETE /v1/relay-tokens/{id}" && r.PathValue("id") == p.TokenID:
		default:
			writeError(w, http.StatusForbidden, "", "REPO_TOKEN_RESTRICTED", "repo-bound token cannot call this endpoint")
			return
		}
		next.ServeHTTP(w, r)
	})
}
