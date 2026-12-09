package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// ErrParentRevoked is returned by MintRelayToken when the parent token is
// revoked or expired.
var ErrParentRevoked = errors.New("postgres: parent token revoked or expired")

// Token is a builtin PAT record. Hash is the stored digest, never the secret.
type Token struct {
	ID                   string
	RealmID              int64
	Subject, Name        string
	Scopes               []string
	Hash                 string
	CreatedAt, ExpiresAt time.Time
	RevokedAt            *time.Time
	// RepoKey binds a service token to one repo; ParentTokenID names the token
	// that minted it. "" is stored as NULL.
	RepoKey, ParentTokenID string
}

const tokenCols = `id, realm_id, subject, name, scopes, hash, created_at, expires_at, revoked_at, repo_key, parent_token_id`

func scanToken(row pgx.Row) (Token, error) {
	var t Token
	var repo, parent *string
	err := row.Scan(&t.ID, &t.RealmID, &t.Subject, &t.Name, &t.Scopes, &t.Hash,
		&t.CreatedAt, &t.ExpiresAt, &t.RevokedAt, &repo, &parent)
	if repo != nil {
		t.RepoKey = *repo
	}
	if parent != nil {
		t.ParentTokenID = *parent
	}
	return t, err
}

// CreateToken stores t.
func (s *Store) CreateToken(ctx context.Context, t Token) error {
	if err := insertToken(ctx, s.pool, t); err != nil {
		return fmt.Errorf("create token: %w", err)
	}
	return nil
}

type execer interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

func insertToken(ctx context.Context, db execer, t Token) error {
	if t.Scopes == nil {
		t.Scopes = []string{}
	}
	_, err := db.Exec(ctx, `insert into tokens (`+tokenCols+`) values ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)`,
		t.ID, t.RealmID, t.Subject, t.Name, t.Scopes, t.Hash, t.CreatedAt, t.ExpiresAt, t.RevokedAt,
		nullIfEmpty(t.RepoKey), nullIfEmpty(t.ParentTokenID))
	return err
}

func nullIfEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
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

// RevokeToken marks a token revoked at at, and in the same transaction every
// unrevoked token it is the parent of. A second revoke keeps the first time.
func (s *Store) RevokeToken(ctx context.Context, realmID int64, id string, at time.Time) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("revoke token: %w", err)
	}
	defer tx.Rollback(ctx)
	// The row lock keeps a concurrent MintRelayToken under this parent from
	// interleaving with the cascade.
	var locked string
	err = tx.QueryRow(ctx, `select id from tokens where realm_id=$1 and id=$2 for update`, realmID, id).Scan(&locked)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("revoke token: %w", err)
	}
	if _, err := tx.Exec(ctx, `update tokens set revoked_at = coalesce(revoked_at, $3)
		where realm_id=$1 and id=$2`, realmID, id, at); err != nil {
		return fmt.Errorf("revoke token: %w", err)
	}
	if _, err := tx.Exec(ctx, `update tokens set revoked_at = $3
		where realm_id=$1 and parent_token_id=$2 and revoked_at is null`, realmID, id, at); err != nil {
		return fmt.Errorf("revoke token: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("revoke token: %w", err)
	}
	return nil
}

// MintRelayToken locks t's parent row, revokes the live repo-bound tokens with
// t's realm, subject and name, then stores t, in one transaction. A revoked or
// expired parent (at t.CreatedAt) is ErrParentRevoked and changes nothing. A
// race on the live-token unique index retries once.
func (s *Store) MintRelayToken(ctx context.Context, realm int64, t Token) error {
	if t.ParentTokenID == "" {
		return errors.New("mint relay token: parent token id required")
	}
	t.RealmID = realm
	err := s.mintRelay(ctx, t)
	var pe *pgconn.PgError
	if errors.As(err, &pe) && pe.Code == "23505" {
		err = s.mintRelay(ctx, t)
	}
	if err != nil {
		return fmt.Errorf("mint relay token: %w", err)
	}
	return nil
}

func (s *Store) mintRelay(ctx context.Context, t Token) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	var revoked *time.Time
	var expires time.Time
	err = tx.QueryRow(ctx, `select revoked_at, expires_at from tokens where realm_id=$1 and id=$2 for update`,
		t.RealmID, t.ParentTokenID).Scan(&revoked, &expires)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if revoked != nil || !expires.After(t.CreatedAt) {
		return ErrParentRevoked
	}
	// Serialise mints of one subject and name so concurrent calls queue
	// instead of colliding on the unique index; the retry above is the backstop.
	if _, err := tx.Exec(ctx, `select pg_advisory_xact_lock(hashtextextended($1, 0))`,
		fmt.Sprintf("relay-mint/%d/%s/%s", t.RealmID, t.Subject, t.Name)); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `update tokens set revoked_at = $4
		where realm_id=$1 and subject=$2 and name=$3 and revoked_at is null and repo_key is not null`,
		t.RealmID, t.Subject, t.Name, t.CreatedAt); err != nil {
		return err
	}
	if err := insertToken(ctx, tx, t); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// RelayToken returns the repo-bound relay token with that id, as stored.
func (s *Store) RelayToken(ctx context.Context, realm int64, id string) (Token, error) {
	t, err := scanToken(s.pool.QueryRow(ctx, `select `+tokenCols+` from tokens
		where realm_id=$1 and id=$2 and repo_key is not null and name like 'relay:%'`, realm, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return Token{}, ErrNotFound
	}
	if err != nil {
		return Token{}, fmt.Errorf("relay token: %w", err)
	}
	return t, nil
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
