package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// Join request outcomes and statuses.
const (
	JoinOutcomeMember  = "member"
	JoinOutcomePending = "pending"
)

// JoinInput is a request to join a team. TokenID may be empty.
type JoinInput struct {
	Team    string
	Subject string
	TokenID string
}

// JoinRequest is one audit row. Outcome is "member" (already a member, no row;
// only Team and RequestedBy are set) or "pending".
type JoinRequest struct {
	ID          int64
	Team        string
	RequestedBy string
	Status      string
	RequestedAt time.Time
	DecidedBy   string
	DecidedAt   *time.Time
	Outcome     string
}

const joinCols = `id, team, requested_by, status, requested_at, coalesce(decided_by,''), decided_at`

func scanJoin(row pgx.Row) (JoinRequest, error) {
	var j JoinRequest
	err := row.Scan(&j.ID, &j.Team, &j.RequestedBy, &j.Status, &j.RequestedAt, &j.DecidedBy, &j.DecidedAt)
	j.Outcome = j.Status
	return j, err
}

// RequestJoin records a pending join request. It never writes team_members.
func (s *Store) RequestJoin(ctx context.Context, realm int64, in JoinInput) (JoinRequest, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return JoinRequest{}, fmt.Errorf("request join: %w", err)
	}
	defer tx.Rollback(ctx)
	var one int
	err = tx.QueryRow(ctx, `select 1 from teams where realm_id=$1 and name=$2`, realm, in.Team).Scan(&one)
	if errors.Is(err, pgx.ErrNoRows) {
		return JoinRequest{}, ErrNotFound
	}
	if err != nil {
		return JoinRequest{}, fmt.Errorf("request join: %w", err)
	}
	err = tx.QueryRow(ctx, `select 1 from team_members where realm_id=$1 and team=$2 and subject=$3`,
		realm, in.Team, in.Subject).Scan(&one)
	if err == nil {
		return JoinRequest{Team: in.Team, RequestedBy: in.Subject, Outcome: JoinOutcomeMember}, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return JoinRequest{}, fmt.Errorf("request join: %w", err)
	}
	var tok *string
	if in.TokenID != "" {
		tok = &in.TokenID
	}
	// The partial unique index makes a concurrent repeat return the existing
	// row. If that row is decided before we read it, check membership (approved)
	// or insert again (rejected).
	var j JoinRequest
	for range 3 {
		if _, err = tx.Exec(ctx, `insert into team_join_requests (realm_id, team, requested_by, token_id)
			values ($1,$2,$3,$4) on conflict (realm_id, team, requested_by) where status='pending' do nothing`,
			realm, in.Team, in.Subject, tok); err != nil {
			return JoinRequest{}, fmt.Errorf("request join: %w", err)
		}
		j, err = scanJoin(tx.QueryRow(ctx, `select `+joinCols+` from team_join_requests
			where realm_id=$1 and team=$2 and requested_by=$3 and status='pending'`, realm, in.Team, in.Subject))
		if !errors.Is(err, pgx.ErrNoRows) {
			break
		}
		err = tx.QueryRow(ctx, `select 1 from team_members where realm_id=$1 and team=$2 and subject=$3`,
			realm, in.Team, in.Subject).Scan(&one)
		if err == nil {
			return JoinRequest{Team: in.Team, RequestedBy: in.Subject, Outcome: JoinOutcomeMember}, nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			break
		}
	}
	if err != nil {
		return JoinRequest{}, fmt.Errorf("request join: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return JoinRequest{}, fmt.Errorf("request join: %w", err)
	}
	return j, nil
}

// PendingJoinRequests lists pending requests; subject "" means every subject.
func (s *Store) PendingJoinRequests(ctx context.Context, realm int64, subject string) ([]JoinRequest, error) {
	rows, err := s.pool.Query(ctx, `select `+joinCols+` from team_join_requests
		where realm_id=$1 and status='pending' and ($2='' or requested_by=$2)
		order by team, requested_at, id`, realm, subject)
	if err != nil {
		return nil, fmt.Errorf("pending join requests: %w", err)
	}
	defer rows.Close()
	out := []JoinRequest{}
	for rows.Next() {
		j, err := scanJoin(rows)
		if err != nil {
			return nil, fmt.Errorf("pending join requests: %w", err)
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

// ApproveJoinRequest adds subject to team and marks the pending request approved.
func (s *Store) ApproveJoinRequest(ctx context.Context, realm int64, team, subject, actor string) (JoinRequest, error) {
	return s.decideJoin(ctx, realm, team, subject, actor, "approved")
}

// RejectJoinRequest marks the pending request rejected; membership is untouched.
func (s *Store) RejectJoinRequest(ctx context.Context, realm int64, team, subject, actor string) (JoinRequest, error) {
	return s.decideJoin(ctx, realm, team, subject, actor, "rejected")
}

func (s *Store) decideJoin(ctx context.Context, realm int64, team, subject, actor, status string) (JoinRequest, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return JoinRequest{}, fmt.Errorf("decide join: %w", err)
	}
	defer tx.Rollback(ctx)
	j, err := scanJoin(tx.QueryRow(ctx, `update team_join_requests
		set status=$5, decided_by=$4, decided_at=now()
		where realm_id=$1 and team=$2 and requested_by=$3 and status='pending'
		returning `+joinCols, realm, team, subject, actor, status))
	if errors.Is(err, pgx.ErrNoRows) {
		return JoinRequest{}, ErrNotFound
	}
	if err != nil {
		return JoinRequest{}, fmt.Errorf("decide join: %w", err)
	}
	if status == "approved" {
		_, err = tx.Exec(ctx, `insert into team_members (realm_id, team, subject)
			values ($1,$2,$3) on conflict do nothing`, realm, team, subject)
		if orgCode(err) == orgFKViolation {
			return JoinRequest{}, ErrNotFound
		}
		if err != nil {
			return JoinRequest{}, fmt.Errorf("decide join: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return JoinRequest{}, fmt.Errorf("decide join: %w", err)
	}
	return j, nil
}
