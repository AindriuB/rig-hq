package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// Registration outcomes and visibility states.
const (
	OutcomeMapped        = "mapped"
	OutcomePending       = "pending"
	OutcomeAlreadyMapped = "already_mapped"
	OutcomeRejected      = "rejected"

	VisVisible         = "visible"
	VisRegisteredEmpty = "registered_empty"
	VisPending         = "pending"
	VisNotRegistered   = "not_registered"
)

// RegisterInput is a request to map RepoKey to Team.
type RegisterInput struct {
	Team, RepoKey, Subject string
	TokenID                *string
}

// Registration is an audit row plus the outcome of the call that produced it.
type Registration struct {
	ID          int64
	Team        string
	RepoKey     string
	Status      string
	RequestedBy string
	RequestedAt time.Time
	DecidedBy   *string
	DecidedAt   *time.Time
	Outcome     string
}

const regCols = `id, team, repo_key, status, requested_by, requested_at, decided_by, decided_at`

func scanReg(row pgx.Row) (Registration, error) {
	var r Registration
	err := row.Scan(&r.ID, &r.Team, &r.RepoKey, &r.Status, &r.RequestedBy, &r.RequestedAt, &r.DecidedBy, &r.DecidedAt)
	return r, err
}

// RegisterRepo maps the repo when subject is a member of the team and no other
// team has it, otherwise records (or returns) a pending request. An unknown team is ErrNotFound.
func (s *Store) RegisterRepo(ctx context.Context, realm int64, in RegisterInput) (Registration, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Registration{}, fmt.Errorf("register repo: %w", err)
	}
	defer tx.Rollback(ctx)

	// Serialise registrations of one repo so the mapping checks and insert agree.
	if _, err := tx.Exec(ctx, `select pg_advisory_xact_lock(hashtextextended($1::bigint::text || ':' || $2, 0))`,
		realm, in.RepoKey); err != nil {
		return Registration{}, fmt.Errorf("register repo: %w", err)
	}

	var one int
	err = tx.QueryRow(ctx, `select 1 from teams where realm_id=$1 and name=$2`, realm, in.Team).Scan(&one)
	if errors.Is(err, pgx.ErrNoRows) {
		return Registration{}, ErrNotFound
	}
	if err != nil {
		return Registration{}, fmt.Errorf("register repo: %w", err)
	}

	var member bool
	if err := tx.QueryRow(ctx, `select exists (select 1 from team_members
		where realm_id=$1 and team=$2 and subject=$3)`, realm, in.Team, in.Subject).Scan(&member); err != nil {
		return Registration{}, fmt.Errorf("register repo: %w", err)
	}

	if member {
		err = tx.QueryRow(ctx, `select 1 from team_repos where realm_id=$1 and team=$2 and repo_key=$3`,
			realm, in.Team, in.RepoKey).Scan(&one)
		if err == nil {
			return Registration{Team: in.Team, RepoKey: in.RepoKey, Status: OutcomeMapped, Outcome: OutcomeAlreadyMapped}, nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return Registration{}, fmt.Errorf("register repo: %w", err)
		}
		// Mapped to another team: a member may not map it too; fall to pending.
		var elsewhere bool
		if err := tx.QueryRow(ctx, `select exists (select 1 from team_repos
			where realm_id=$1 and repo_key=$2)`, realm, in.RepoKey).Scan(&elsewhere); err != nil {
			return Registration{}, fmt.Errorf("register repo: %w", err)
		}
		member = !elsewhere
	}

	var reg Registration
	if member {
		var tag pgconn.CommandTag
		tag, err = tx.Exec(ctx, `insert into team_repos (realm_id, team, repo_key)
			values ($1,$2,$3) on conflict do nothing`, realm, in.Team, in.RepoKey)
		if err != nil {
			return Registration{}, fmt.Errorf("register repo: %w", err)
		}
		if tag.RowsAffected() == 0 {
			// A concurrent call mapped it first.
			return Registration{Team: in.Team, RepoKey: in.RepoKey, Status: OutcomeMapped, Outcome: OutcomeAlreadyMapped}, nil
		}
		reg, err = scanReg(tx.QueryRow(ctx, `update repo_registrations
			set status='mapped', decided_by=$4, decided_at=now()
			where realm_id=$1 and team=$2 and repo_key=$3 and status='pending'
			returning `+regCols, realm, in.Team, in.RepoKey, in.Subject))
		if errors.Is(err, pgx.ErrNoRows) {
			reg, err = scanReg(tx.QueryRow(ctx, `insert into repo_registrations
				(realm_id, repo_key, team, requested_by, token_id, status, decided_by, decided_at)
				values ($1,$2,$3,$4,$5,'mapped',$4,now()) returning `+regCols,
				realm, in.RepoKey, in.Team, in.Subject, in.TokenID))
		}
		reg.Outcome = OutcomeMapped
	} else {
		// If the conflicting pending row is decided between the insert and the
		// read, insert again: the pending slot is free, and the caller still
		// learns nothing about a mapping.
		for range 3 {
			reg, err = scanReg(tx.QueryRow(ctx, `insert into repo_registrations
				(realm_id, repo_key, team, requested_by, token_id, status)
				values ($1,$2,$3,$4,$5,'pending')
				on conflict (realm_id, team, repo_key) where status = 'pending' do nothing
				returning `+regCols, realm, in.RepoKey, in.Team, in.Subject, in.TokenID))
			if !errors.Is(err, pgx.ErrNoRows) {
				break
			}
			reg, err = scanReg(tx.QueryRow(ctx, `select `+regCols+` from repo_registrations
				where realm_id=$1 and team=$2 and repo_key=$3 and status='pending'`,
				realm, in.Team, in.RepoKey))
			if !errors.Is(err, pgx.ErrNoRows) {
				break
			}
		}
		reg.Outcome = OutcomePending
	}
	if err != nil {
		return Registration{}, fmt.Errorf("register repo: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return Registration{}, fmt.Errorf("register repo: %w", err)
	}
	return reg, nil
}

// CanWriteRepo reports whether subject may write events for repoKey: the repo
// is mapped to a team they belong to, or is unmapped and they have a pending
// registration for it.
func (s *Store) CanWriteRepo(ctx context.Context, realm int64, subject, repoKey string) (bool, error) {
	var ok bool
	err := s.pool.QueryRow(ctx, `select exists (
			select 1 from team_repos tr join team_members m
			  on m.realm_id=tr.realm_id and m.team=tr.team and m.subject=$2
			where tr.realm_id=$1 and tr.repo_key=$3)
		or (not exists (select 1 from team_repos where realm_id=$1 and repo_key=$3)
			and exists (select 1 from repo_registrations
			where realm_id=$1 and repo_key=$3 and requested_by=$2 and status='pending'))`,
		realm, subject, repoKey).Scan(&ok)
	if err != nil {
		return false, fmt.Errorf("can write repo: %w", err)
	}
	return ok, nil
}

// ApproveRegistration maps the repo of the pending (team, repoKey) request and
// marks it approved. No pending row is ErrNotFound.
func (s *Store) ApproveRegistration(ctx context.Context, realm int64, team, repoKey, actor string) (Registration, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Registration{}, fmt.Errorf("approve registration: %w", err)
	}
	defer tx.Rollback(ctx)

	reg, err := scanReg(tx.QueryRow(ctx, `update repo_registrations
		set status='approved', decided_by=$4, decided_at=now()
		where realm_id=$1 and team=$2 and repo_key=$3 and status='pending'
		returning `+regCols, realm, team, repoKey, actor))
	if errors.Is(err, pgx.ErrNoRows) {
		return Registration{}, ErrNotFound
	}
	if err != nil {
		return Registration{}, fmt.Errorf("approve registration: %w", err)
	}
	if _, err := tx.Exec(ctx, `insert into team_repos (realm_id, team, repo_key)
		values ($1,$2,$3) on conflict do nothing`, realm, team, repoKey); err != nil {
		return Registration{}, fmt.Errorf("approve registration: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return Registration{}, fmt.Errorf("approve registration: %w", err)
	}
	reg.Outcome = OutcomeMapped
	return reg, nil
}

// Visibility is a repo's state as seen by one caller.
type Visibility struct {
	State       string
	Teams       []string
	PendingTeam string
}

// RepoVisibility reports repoKey's state for a caller. teams == nil is
// org-wide; otherwise only mappings and requests in scope (or requested by
// subject) count.
func (s *Store) RepoVisibility(ctx context.Context, realm int64, repoKey, subject string, teams []string) (Visibility, error) {
	v := Visibility{State: VisNotRegistered, Teams: []string{}}
	rows, err := s.pool.Query(ctx, `select team from team_repos
		where realm_id=$1 and repo_key=$2 and ($3::text[] is null or team = any($3))
		order by team`, realm, repoKey, teams)
	if err != nil {
		return v, fmt.Errorf("repo visibility: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return v, fmt.Errorf("repo visibility: %w", err)
		}
		v.Teams = append(v.Teams, n)
	}
	if err := rows.Err(); err != nil {
		return v, fmt.Errorf("repo visibility: %w", err)
	}
	rows.Close()

	if len(v.Teams) > 0 {
		var has bool
		if err := s.pool.QueryRow(ctx, `select exists (select 1 from events
			where realm_id=$1 and repo_key=$2)`, realm, repoKey).Scan(&has); err != nil {
			return v, fmt.Errorf("repo visibility: %w", err)
		}
		v.State = VisRegisteredEmpty
		if has {
			v.State = VisVisible
		}
		return v, nil
	}

	err = s.pool.QueryRow(ctx, `select team from repo_registrations
		where realm_id=$1 and repo_key=$2 and status='pending'
		  and ($3::text[] is null or team = any($3) or requested_by=$4)
		order by requested_at, id limit 1`, realm, repoKey, teams, subject).Scan(&v.PendingTeam)
	if err == nil {
		v.State = VisPending
		return v, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return v, fmt.Errorf("repo visibility: %w", err)
	}
	return v, nil
}

// PendingRegistrations lists the realm's pending requests, oldest first.
func (s *Store) PendingRegistrations(ctx context.Context, realm int64) ([]Registration, error) {
	rows, err := s.pool.Query(ctx, `select `+regCols+` from repo_registrations
		where realm_id=$1 and status='pending' order by requested_at, id`, realm)
	if err != nil {
		return nil, fmt.Errorf("pending registrations: %w", err)
	}
	defer rows.Close()
	out := []Registration{}
	for rows.Next() {
		r, err := scanReg(rows)
		if err != nil {
			return nil, fmt.Errorf("pending registrations: %w", err)
		}
		r.Outcome = OutcomePending
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("pending registrations: %w", err)
	}
	return out, nil
}

// RejectRegistration marks the pending (team, repoKey) request rejected and
// maps nothing. No pending row is ErrNotFound.
func (s *Store) RejectRegistration(ctx context.Context, realm int64, team, repoKey, actor string) (Registration, error) {
	reg, err := scanReg(s.pool.QueryRow(ctx, `update repo_registrations
		set status='rejected', decided_by=$4, decided_at=now()
		where realm_id=$1 and team=$2 and repo_key=$3 and status='pending'
		returning `+regCols, realm, team, repoKey, actor))
	if errors.Is(err, pgx.ErrNoRows) {
		return Registration{}, ErrNotFound
	}
	if err != nil {
		return Registration{}, fmt.Errorf("reject registration: %w", err)
	}
	reg.Outcome = OutcomeRejected
	return reg, nil
}
