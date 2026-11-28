package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// Token is a builtin PAT record. Hash is the stored digest, never the secret.
type Token struct {
	ID                   string
	RealmID              int64
	Subject, Name        string
	Scopes               []string
	Hash                 string
	CreatedAt, ExpiresAt time.Time
	RevokedAt            *time.Time
}

const tokenCols = `id, realm_id, subject, name, scopes, hash, created_at, expires_at, revoked_at`

func scanToken(row pgx.Row) (Token, error) {
	var t Token
	err := row.Scan(&t.ID, &t.RealmID, &t.Subject, &t.Name, &t.Scopes, &t.Hash,
		&t.CreatedAt, &t.ExpiresAt, &t.RevokedAt)
	return t, err
}

// CreateToken stores t.
func (s *Store) CreateToken(ctx context.Context, t Token) error {
	if t.Scopes == nil {
		t.Scopes = []string{}
	}
	_, err := s.pool.Exec(ctx, `insert into tokens (`+tokenCols+`) values ($1,$2,$3,$4,$5,$6,$7,$8,$9)`,
		t.ID, t.RealmID, t.Subject, t.Name, t.Scopes, t.Hash, t.CreatedAt, t.ExpiresAt, t.RevokedAt)
	if err != nil {
		return fmt.Errorf("create token: %w", err)
	}
	return nil
}

// ListTokens returns the realm's tokens, oldest first, as stored.
func (s *Store) ListTokens(ctx context.Context, realmID int64) ([]Token, error) {
	rows, err := s.pool.Query(ctx, `select `+tokenCols+` from tokens where realm_id=$1 order by created_at, id`, realmID)
	if err != nil {
		return nil, fmt.Errorf("list tokens: %w", err)
	}
	defer rows.Close()
	var out []Token
	for rows.Next() {
		t, err := scanToken(rows)
		if err != nil {
			return nil, fmt.Errorf("list tokens: %w", err)
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// RevokeToken marks a token revoked at at. A second revoke keeps the first time.
func (s *Store) RevokeToken(ctx context.Context, realmID int64, id string, at time.Time) error {
	tag, err := s.pool.Exec(ctx, `update tokens set revoked_at = coalesce(revoked_at, $3)
		where realm_id=$1 and id=$2`, realmID, id, at)
	if err != nil {
		return fmt.Errorf("revoke token: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// TokenByHash returns the token with that hash, as stored.
func (s *Store) TokenByHash(ctx context.Context, hash string) (Token, error) {
	t, err := scanToken(s.pool.QueryRow(ctx, `select `+tokenCols+` from tokens where hash=$1`, hash))
	if errors.Is(err, pgx.ErrNoRows) {
		return Token{}, ErrNotFound
	}
	if err != nil {
		return Token{}, fmt.Errorf("token by hash: %w", err)
	}
	return t, nil
}
