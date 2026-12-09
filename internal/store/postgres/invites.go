package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// Reasons RedeemInvite can refuse a code. A revoked invite reports revoked even
// if it is also used or expired.
var (
	ErrInviteUsed     = errors.New("postgres: invite already used")
	ErrInviteExpired  = errors.New("postgres: invite expired")
	ErrInviteRevoked  = errors.New("postgres: invite revoked")
	ErrInviteNotFound = errors.New("postgres: invite not found")
)

// Invite is one invites row. CodeHash is the stored digest, never the code.
type Invite struct {
	ID                      string
	RealmID                 int64
	Team, Subject, CodeHash string
	CreatedBy               string
	CreatedAt, ExpiresAt    time.Time
	UsedAt, RevokedAt       *time.Time
	UsedTokenID             *string
}

const inviteCols = `id, realm_id, team, subject, code_hash, created_by, created_at, expires_at, used_at, used_token_id, revoked_at`

func scanInvite(row pgx.Row) (Invite, error) {
	var i Invite
	err := row.Scan(&i.ID, &i.RealmID, &i.Team, &i.Subject, &i.CodeHash, &i.CreatedBy,
		&i.CreatedAt, &i.ExpiresAt, &i.UsedAt, &i.UsedTokenID, &i.RevokedAt)
	return i, err
}

// CreateInvite stores i. An unknown team is ErrNotFound.
func (s *Store) CreateInvite(ctx context.Context, i Invite) error {
	var one int
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("create invite: %w", err)
	}
	defer tx.Rollback(ctx)
	err = tx.QueryRow(ctx, `select 1 from teams where realm_id=$1 and name=$2`, i.RealmID, i.Team).Scan(&one)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("create invite: %w", err)
	}
	if _, err := tx.Exec(ctx, `insert into invites (`+inviteCols+`) values ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)`,
		i.ID, i.RealmID, i.Team, i.Subject, i.CodeHash, i.CreatedBy, i.CreatedAt, i.ExpiresAt,
		i.UsedAt, i.UsedTokenID, i.RevokedAt); err != nil {
		return fmt.Errorf("create invite: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("create invite: %w", err)
	}
	return nil
}

// ListInvites returns the realm's invites, oldest first.
func (s *Store) ListInvites(ctx context.Context, realm int64) ([]Invite, error) {
	rows, err := s.pool.Query(ctx, `select `+inviteCols+` from invites where realm_id=$1 order by created_at, id`, realm)
	if err != nil {
		return nil, fmt.Errorf("list invites: %w", err)
	}
	defer rows.Close()
	var out []Invite
	for rows.Next() {
		i, err := scanInvite(rows)
		if err != nil {
			return nil, fmt.Errorf("list invites: %w", err)
		}
		out = append(out, i)
	}
	return out, rows.Err()
}

// RevokeInvite marks an invite revoked at at. A second revoke keeps the first time.
func (s *Store) RevokeInvite(ctx context.Context, realm int64, id string, at time.Time) error {
	tag, err := s.pool.Exec(ctx, `update invites set revoked_at = coalesce(revoked_at, $3)
		where realm_id=$1 and id=$2`, realm, id, at)
	if err != nil {
		return fmt.Errorf("revoke invite: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// RedeemInvite consumes the live invite with codeHash in one transaction: it
// adds the subject to the team and stores dev, with realm and subject taken
// from the invite and the name invite:<invite id>. Otherwise it returns the
// invite error that applies.
func (s *Store) RedeemInvite(ctx context.Context, codeHash string, now time.Time, dev Token) (Invite, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Invite{}, fmt.Errorf("redeem invite: %w", err)
	}
	defer tx.Rollback(ctx)

	inv, err := scanInvite(tx.QueryRow(ctx, `update invites set used_at = $2
		where code_hash=$1 and used_at is null and revoked_at is null and expires_at > $2
		returning `+inviteCols, codeHash, now))
	if errors.Is(err, pgx.ErrNoRows) {
		return Invite{}, s.inviteFailure(ctx, tx, codeHash, now)
	}
	if err != nil {
		return Invite{}, fmt.Errorf("redeem invite: %w", err)
	}
	if _, err := tx.Exec(ctx, `insert into team_members (realm_id, team, subject) values ($1,$2,$3)
		on conflict do nothing`, inv.RealmID, inv.Team, inv.Subject); err != nil {
		return Invite{}, fmt.Errorf("redeem invite: %w", err)
	}
	dev.RealmID, dev.Subject, dev.Name = inv.RealmID, inv.Subject, "invite:"+inv.ID
	if err := insertToken(ctx, tx, dev); err != nil {
		return Invite{}, fmt.Errorf("redeem invite: %w", err)
	}
	if _, err := tx.Exec(ctx, `update invites set used_token_id=$2 where id=$1`, inv.ID, dev.ID); err != nil {
		return Invite{}, fmt.Errorf("redeem invite: %w", err)
	}
	inv.UsedTokenID = &dev.ID
	if err := tx.Commit(ctx); err != nil {
		return Invite{}, fmt.Errorf("redeem invite: %w", err)
	}
	return inv, nil
}

func (s *Store) inviteFailure(ctx context.Context, tx pgx.Tx, codeHash string, now time.Time) error {
	inv, err := scanInvite(tx.QueryRow(ctx, `select `+inviteCols+` from invites where code_hash=$1`, codeHash))
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrInviteNotFound
	}
	if err != nil {
		return fmt.Errorf("redeem invite: %w", err)
	}
	switch {
	case inv.RevokedAt != nil:
		return ErrInviteRevoked
	case inv.UsedAt != nil:
		return ErrInviteUsed
	case !inv.ExpiresAt.After(now):
		return ErrInviteExpired
	}
	return ErrInviteUsed
}
