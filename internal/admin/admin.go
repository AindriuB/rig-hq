// Package admin implements the builtin-token management behind `rig-hq admin
// token` and the adapter that lets the builtin authenticator read tokens from
// Postgres.
package admin

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/AindriuB/rig-hq/internal/auth"
	"github.com/AindriuB/rig-hq/internal/auth/builtin"
	"github.com/AindriuB/rig-hq/internal/store/postgres"
)

// Store is the part of the Postgres store that token management needs.
type Store interface {
	TokenByHash(ctx context.Context, hash string) (postgres.Token, error)
	CreateToken(ctx context.Context, t postgres.Token) error
	ListTokens(ctx context.Context, realmID int64) ([]postgres.Token, error)
	RevokeToken(ctx context.Context, realmID int64, id string, at time.Time) error
}

// ErrUnknownToken is returned by Revoke for an id that does not exist.
var ErrUnknownToken = errors.New("unknown token id")

type lookup struct{ s Store }

// Lookup adapts s to builtin.Lookup, mapping postgres.ErrNotFound to
// builtin.ErrTokenNotFound.
func Lookup(s Store) builtin.Lookup { return lookup{s} }

func (l lookup) TokenByHash(ctx context.Context, hash string) (builtin.Token, error) {
	t, err := l.s.TokenByHash(ctx, hash)
	if errors.Is(err, postgres.ErrNotFound) {
		return builtin.Token{}, builtin.ErrTokenNotFound
	}
	if err != nil {
		return builtin.Token{}, err
	}
	return builtin.Token{
		ID: t.ID, RealmID: t.RealmID, Subject: t.Subject, Name: t.Name, Scopes: t.Scopes,
		CreatedAt: t.CreatedAt, ExpiresAt: t.ExpiresAt, RevokedAt: t.RevokedAt,
		RepoKey: t.RepoKey,
	}, nil
}

// ParseTTL accepts "<n>d" (days) or a Go duration. An empty string means
// builtin.DefaultTTL.
func ParseTTL(s string) (time.Duration, error) {
	if s == "" {
		return builtin.DefaultTTL, nil
	}
	if days, ok := strings.CutSuffix(s, "d"); ok {
		n, err := strconv.ParseInt(days, 10, 32)
		if err != nil {
			return 0, fmt.Errorf("invalid ttl %q", s)
		}
		if n > int64(builtin.MaxTTL/(24*time.Hour)) {
			return 0, fmt.Errorf("ttl exceeds maximum of %s", builtin.MaxTTL)
		}
		return time.Duration(n) * 24 * time.Hour, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, fmt.Errorf("invalid ttl %q", s)
	}
	return d, nil
}

// Created is the result of CreateToken.
type Created struct {
	Plaintext string
	ID        string
	ExpiresAt time.Time
}

// CreateToken validates the request and stores a new token in the default realm.
// Nothing is written unless every input is valid.
func CreateToken(ctx context.Context, s Store, now time.Time, subject, name string, scopes []string, ttl time.Duration) (Created, error) {
	if subject == "" {
		return Created{}, errors.New("subject is required")
	}
	if err := builtin.ValidateScopes(scopes); err != nil {
		return Created{}, err
	}
	exp, err := builtin.ExpiryFor(now, ttl)
	if err != nil {
		return Created{}, err
	}
	plain, hash, err := builtin.Generate()
	if err != nil {
		return Created{}, err
	}
	id := builtin.NewID()
	err = s.CreateToken(ctx, postgres.Token{
		ID: id, RealmID: auth.DefaultRealmID, Subject: subject, Name: name, Scopes: scopes,
		Hash: hash, CreatedAt: now, ExpiresAt: exp,
	})
	if err != nil {
		return Created{}, err
	}
	return Created{Plaintext: plain, ID: id, ExpiresAt: exp}, nil
}

// Row is one listed token. It carries no hash.
type Row struct {
	ID, Subject, Name    string
	Scopes               []string
	CreatedAt, ExpiresAt time.Time
	Status               string
}

// Status is "revoked", "expired" or "active" as of now.
func Status(t postgres.Token, now time.Time) string {
	switch {
	case t.RevokedAt != nil:
		return "revoked"
	case !now.Before(t.ExpiresAt):
		return "expired"
	}
	return "active"
}

// ListTokens returns the default realm's tokens with their status.
func ListTokens(ctx context.Context, s Store, now time.Time) ([]Row, error) {
	ts, err := s.ListTokens(ctx, auth.DefaultRealmID)
	if err != nil {
		return nil, err
	}
	rows := make([]Row, 0, len(ts))
	for _, t := range ts {
		rows = append(rows, Row{
			ID: t.ID, Subject: t.Subject, Name: t.Name, Scopes: t.Scopes,
			CreatedAt: t.CreatedAt, ExpiresAt: t.ExpiresAt, Status: Status(t, now),
		})
	}
	return rows, nil
}

// RevokeToken revokes the token with id in the default realm.
func RevokeToken(ctx context.Context, s Store, now time.Time, id string) error {
	err := s.RevokeToken(ctx, auth.DefaultRealmID, id, now)
	if errors.Is(err, postgres.ErrNotFound) {
		return fmt.Errorf("%w: %s", ErrUnknownToken, id)
	}
	return err
}
