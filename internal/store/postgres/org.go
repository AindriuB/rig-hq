package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/AindriuB/rig-hq/internal/reviewhead"
	"github.com/AindriuB/rig-hq/internal/workflowcheck"
	"github.com/jackc/pgx/v5/pgconn"
)

// ErrExists is returned when a record to create already exists.
var ErrExists = errors.New("postgres: already exists")

const (
	orgUniqueViolation = "23505"
	orgFKViolation     = "23503"
)

func orgCode(err error) string {
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		return pe.Code
	}
	return ""
}

// CreateTeam adds a team. A duplicate is ErrExists.
func (s *Store) CreateTeam(ctx context.Context, realm int64, name string) error {
	_, err := s.pool.Exec(ctx, `insert into teams (realm_id, name) values ($1,$2)`, realm, name)
	if orgCode(err) == orgUniqueViolation {
		return ErrExists
	}
	if err != nil {
		return fmt.Errorf("create team: %w", err)
	}
	return nil
}

// DeleteTeam removes a team with its members and repo mappings.
func (s *Store) DeleteTeam(ctx context.Context, realm int64, name string) error {
	tag, err := s.pool.Exec(ctx, `delete from teams where realm_id=$1 and name=$2`, realm, name)
	if err != nil {
		return fmt.Errorf("delete team: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) orgAdd(ctx context.Context, what, sql string, realm int64, team, val string) error {
	_, err := s.pool.Exec(ctx, sql, realm, team, val)
	if orgCode(err) == orgFKViolation {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	return nil
}

func (s *Store) orgRemove(ctx context.Context, what, sql string, realm int64, team, val string) error {
	tag, err := s.pool.Exec(ctx, sql, realm, team, val)
	if err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// AddMember adds subject to team. An unknown team is ErrNotFound; a repeat is a no-op.
func (s *Store) AddMember(ctx context.Context, realm int64, team, subject string) error {
	return s.orgAdd(ctx, "add member", `insert into team_members (realm_id, team, subject)
		values ($1,$2,$3) on conflict do nothing`, realm, team, subject)
}

// RemoveMember removes subject from team. An absent row is ErrNotFound.
func (s *Store) RemoveMember(ctx context.Context, realm int64, team, subject string) error {
	return s.orgRemove(ctx, "remove member", `delete from team_members
		where realm_id=$1 and team=$2 and subject=$3`, realm, team, subject)
}

// MapRepo maps repoKey to team. An unknown team is ErrNotFound; a repeat is a no-op.
func (s *Store) MapRepo(ctx context.Context, realm int64, team, repoKey string) error {
	return s.orgAdd(ctx, "map repo", `insert into team_repos (realm_id, team, repo_key)
		values ($1,$2,$3) on conflict do nothing`, realm, team, repoKey)
}

// UnmapRepo removes the mapping. An absent row is ErrNotFound.
func (s *Store) UnmapRepo(ctx context.Context, realm int64, team, repoKey string) error {
	return s.orgRemove(ctx, "unmap repo", `delete from team_repos
		where realm_id=$1 and team=$2 and repo_key=$3`, realm, team, repoKey)
}

// Team is a team with its sorted members and repo keys.
type Team struct {
	Name      string
	Members   []string
	Repos     []string
	CreatedAt time.Time
}

// ListTeams returns teams sorted by name. only == nil is every team;
// otherwise only the named ones (an empty non-nil slice gives none).
func (s *Store) ListTeams(ctx context.Context, realm int64, only []string) ([]Team, error) {
	rows, err := s.pool.Query(ctx, `select name, created_at,
		coalesce((select array_agg(m.subject order by m.subject) from team_members m
			where m.realm_id=t.realm_id and m.team=t.name), '{}'),
		coalesce((select array_agg(r.repo_key order by r.repo_key) from team_repos r
			where r.realm_id=t.realm_id and r.team=t.name), '{}')
		from teams t where t.realm_id=$1 and ($2::text[] is null or t.name = any($2))
		order by t.name`, realm, only)
	if err != nil {
		return nil, fmt.Errorf("list teams: %w", err)
	}
	defer rows.Close()
	out := []Team{}
	for rows.Next() {
		var t Team
		if err := rows.Scan(&t.Name, &t.CreatedAt, &t.Members, &t.Repos); err != nil {
			return nil, fmt.Errorf("list teams: %w", err)
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// TeamsOf returns the sorted names of the teams subject belongs to.
func (s *Store) TeamsOf(ctx context.Context, realm int64, subject string) ([]string, error) {
	rows, err := s.pool.Query(ctx, `select team from team_members
		where realm_id=$1 and subject=$2 order by team`, realm, subject)
	if err != nil {
		return nil, fmt.Errorf("teams of: %w", err)
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, fmt.Errorf("teams of: %w", err)
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// Source is a clone seen by ingest.
type Source struct {
	WorkflowChecks                            []workflowcheck.Observation
	ReviewHeads                               []reviewhead.Observation
	RepoKey, CloneID, Developer, WorkflowName string
	WorkflowVersion                           int
	// LastEventAt is the newest event time in the batch; nil for an empty
	// batch, which leaves developers.last_event_at unchanged.
	LastEventAt *time.Time
	// Environment labels the clone; nil means not given and never clears one.
	Environment *string
}

// TouchSource records the developer, repo and source seen at at, in one
// transaction. first_seen keeps the first value and last_seen the greatest;
// the source row takes the developer and workflow of the latest sighting.
func (s *Store) TouchSource(ctx context.Context, realm int64, src Source, at time.Time) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("touch source: %w", err)
	}
	defer tx.Rollback(context.WithoutCancel(ctx))
	stmts := []struct {
		sql  string
		args []any
	}{
		{`insert into developers (realm_id, subject, first_seen, last_seen, last_event_at) values ($1,$2,$3,$3,$4)
			on conflict (realm_id, subject) do update set
			first_seen = least(developers.first_seen, excluded.first_seen),
			last_seen = greatest(developers.last_seen, excluded.last_seen),
			last_event_at = greatest(developers.last_event_at, excluded.last_event_at)`,
			[]any{realm, src.Developer, at, src.LastEventAt}},
		{`insert into repos (realm_id, repo_key, first_seen, last_seen) values ($1,$2,$3,$3)
			on conflict (realm_id, repo_key) do update set
			first_seen = least(repos.first_seen, excluded.first_seen),
			last_seen = greatest(repos.last_seen, excluded.last_seen)`,
			[]any{realm, src.RepoKey, at}},
		{`insert into sources (realm_id, repo_key, clone_id, developer, workflow_name, workflow_version, environment, first_seen, last_seen)
			values ($1,$2,$3,$4,$5,$6,$8,$7,$7)
			on conflict (realm_id, repo_key, clone_id) do update set
			developer = case when excluded.last_seen >= sources.last_seen then excluded.developer else sources.developer end,
			workflow_name = case when excluded.last_seen >= sources.last_seen then excluded.workflow_name else sources.workflow_name end,
			workflow_version = case when excluded.last_seen >= sources.last_seen then excluded.workflow_version else sources.workflow_version end,
			environment = case when excluded.environment is not null and (sources.environment is null or excluded.last_seen >= sources.last_seen) then excluded.environment else sources.environment end,
			first_seen = least(sources.first_seen, excluded.first_seen),
			last_seen = greatest(sources.last_seen, excluded.last_seen)`,
			[]any{realm, src.RepoKey, src.CloneID, src.Developer, src.WorkflowName, int64(src.WorkflowVersion), at, src.Environment}},
	}
	for _, st := range stmts {
		if _, err := tx.Exec(ctx, st.sql, st.args...); err != nil {
			return fmt.Errorf("touch source: %w", err)
		}
	}
	// Only the writer and clone of the latest task event can report.
	// A new event invalidates the observation by changing last_pos.
	for _, o := range src.WorkflowChecks {
		if !o.Valid(at) {
			continue
		}
		if o.ObservedAt.After(at) {
			o.ObservedAt = at
		}
		raw, err := json.Marshal(o)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `insert into workflow_checks (realm_id,repo_key,task_id,last_pos,observed_at,observation)
 select t.realm_id,t.repo_key,t.task_id,t.last_pos,$9,$10::jsonb
 from tasks t join events e on e.realm_id=t.realm_id and e.pos=t.last_pos
 where t.realm_id=$1 and t.repo_key=$2 and t.task_id=$3 and t.state=$4
 and t.workflow_name=$5 and t.workflow_version=$6 and e.clone_id=$7 and e.developer=$8
 and e.received_at <= $9
 on conflict(realm_id,repo_key,task_id) do update set
 last_pos=excluded.last_pos,observed_at=excluded.observed_at,observation=excluded.observation
 where excluded.observed_at>workflow_checks.observed_at`,
			realm, src.RepoKey, o.Task, o.State, src.WorkflowName, src.WorkflowVersion, src.CloneID, src.Developer, o.ObservedAt, raw)
		if err != nil {
			return fmt.Errorf("record workflow check: %w", err)
		}
	}
	// Bind observations to the latest request's exact bytes, clone and
	// authenticated author. An old request or another clone cannot refresh it.
	for _, o := range src.ReviewHeads {
		if !o.Valid(at) {
			continue
		}
		_, err := tx.Exec(ctx, `insert into review_heads (realm_id,repo_key,task_id,request_id,sha,observed_at)
 select $1,$2,$3,r.id,$4,least($5::timestamptz,$6::timestamptz)
 from (select id,clone_id,developer,data,received_at from events
 where realm_id=$1 and repo_key=$2 and task_id=$3 and kind='field' and data->>'name'='reviewRequest'
 order by seq desc,id collate "C" desc limit 1) r
 where r.received_at <= $5 and r.clone_id=$7 and r.developer=$8 and encode(sha256(convert_to(r.data->>'value','UTF8')),'hex')=$9
 on conflict (realm_id,repo_key,task_id) do update set
 request_id=excluded.request_id,sha=excluded.sha,observed_at=excluded.observed_at
 where excluded.request_id<>review_heads.request_id or excluded.observed_at>review_heads.observed_at`,
			realm, src.RepoKey, o.Task, o.SHA, o.ObservedAt, at, src.CloneID, src.Developer, o.RequestHash)
		if err != nil {
			return fmt.Errorf("record review head: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("touch source: %w", err)
	}
	return nil
}
