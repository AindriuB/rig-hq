// Package builtin implements rig-hq's builtin auth mode: random, scoped,
// expiring personal access tokens stored only as a hash.
package builtin

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base32"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"time"

	"github.com/AindriuB/rig-hq/internal/auth"
)

const (
	// Prefix starts every token.
	Prefix = "righq_pat_"
	// DefaultTTL is the token lifetime when none is requested.
	DefaultTTL = 90 * 24 * time.Hour
	// MaxTTL is the longest permitted token lifetime.
	MaxTTL = 366 * 24 * time.Hour
)

var tokenRE = regexp.MustCompile(`^righq_pat_[A-Za-z0-9_-]{43}$`)

// Token is a stored token record, without its hash.
type Token struct {
	ID        string
	RealmID   int64
	Subject   string
	Name      string
	Scopes    []string
	CreatedAt time.Time
	ExpiresAt time.Time
	RevokedAt *time.Time
	RepoKey   string
}

// ErrTokenNotFound is returned by a Lookup when no token has the hash.
var ErrTokenNotFound = errors.New("token not found")

// Lookup finds a token by the hash of its plaintext.
type Lookup interface {
	TokenByHash(ctx context.Context, hash string) (Token, error)
}

// Hash returns the lowercase hex SHA-256 of plaintext.
func Hash(plaintext string) string {
	sum := sha256.Sum256([]byte(plaintext))
	return hex.EncodeToString(sum[:])
}

// Generate returns a new random token and its hash.
func Generate() (plaintext, hash string, err error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", "", fmt.Errorf("generate token: %w", err)
	}
	plaintext = Prefix + base64.RawURLEncoding.EncodeToString(b)
	return plaintext, Hash(plaintext), nil
}

// InvitePrefix starts every invite code.
const InvitePrefix = "rhqi_"

var inviteRE = regexp.MustCompile(`^rhqi_[A-Z2-7]{26,}$`)

// NewInviteCode returns a new invite code and its hash.
func NewInviteCode() (code, hash string, err error) {
	b := make([]byte, 20)
	if _, err := rand.Read(b); err != nil {
		return "", "", fmt.Errorf("generate invite code: %w", err)
	}
	code = InvitePrefix + base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(b)
	return code, Hash(code), nil
}

// ValidInviteCode reports whether s has the invite code shape.
func ValidInviteCode(s string) bool { return inviteRE.MatchString(s) }

// NewID returns a token record id: 16 random bytes as lowercase hex.
func NewID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		panic(fmt.Sprintf("builtin: crypto/rand: %v", err))
	}
	return hex.EncodeToString(b)
}

// ValidateScopes accepts only a non-empty set of known scopes without duplicates.
func ValidateScopes(scopes []string) error {
	if len(scopes) == 0 {
		return errors.New("at least one scope is required")
	}
	known := []string{auth.ScopeEventsWrite, auth.ScopeRead, auth.ScopeAdmin, auth.ScopeReadOrg, auth.ScopeCostRead, auth.ScopeReposRegister, auth.ScopeTeamsJoin, auth.ScopeNoticesWrite}
	seen := map[string]bool{}
	for _, s := range scopes {
		if !slices.Contains(known, s) {
			return fmt.Errorf("unknown scope %q", s)
		}
		if seen[s] {
			return fmt.Errorf("duplicate scope %q", s)
		}
		seen[s] = true
	}
	return nil
}

// ExpiryFor returns now+ttl, rejecting a ttl of 0 or less or above MaxTTL.
func ExpiryFor(now time.Time, ttl time.Duration) (time.Time, error) {
	if ttl <= 0 {
		return time.Time{}, errors.New("ttl must be positive")
	}
	if ttl > MaxTTL {
		return time.Time{}, fmt.Errorf("ttl exceeds maximum of %s", MaxTTL)
	}
	return now.Add(ttl), nil
}

// Authenticator verifies builtin tokens against a Lookup.
type Authenticator struct {
	lookup Lookup
	now    func() time.Time
}

// New returns an Authenticator reading time from now.
func New(l Lookup, now func() time.Time) *Authenticator {
	return &Authenticator{lookup: l, now: now}
}

var _ auth.Authenticator = (*Authenticator)(nil)

// Authenticate implements auth.Authenticator.
func (a *Authenticator) Authenticate(ctx context.Context, token string) (auth.Principal, error) {
	if !tokenRE.MatchString(token) {
		return auth.Principal{}, auth.ErrInvalidToken
	}
	t, err := a.lookup.TokenByHash(ctx, Hash(token))
	if errors.Is(err, ErrTokenNotFound) {
		return auth.Principal{}, auth.ErrInvalidToken
	}
	if err != nil {
		return auth.Principal{}, err
	}
	if t.RevokedAt != nil || !a.now().Before(t.ExpiresAt) {
		return auth.Principal{}, auth.ErrInvalidToken
	}
	return auth.Principal{
		Subject: t.Subject,
		RealmID: t.RealmID,
		Scopes:  slices.Clone(t.Scopes),
		Mode:    "builtin",
		TokenID: t.ID,
		RepoKey: t.RepoKey,
	}, nil
}
