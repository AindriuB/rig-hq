package postgres

import (
	"context"
	"fmt"
	"time"
)

// SummaryTasks returns the summary columns of the tasks visible through
// teams (nil = every task, else tasks whose repo maps to one of them). A
// non-empty team narrows to tasks whose repo maps to that team, which must
// also be in teams when teams is non-nil. Only RepoKey, TaskID, Slug, State,
// OpenBlocking, Rounds, Developers, Updated and WorkflowName are set.
func (s *Store) SummaryTasks(ctx context.Context, realm int64, teams []string, team string) ([]TaskRow, error) {
	rows, err := s.pool.Query(ctx, `select t.repo_key, t.task_id, t.slug, t.state, t.open_blocking,
			t.rounds, t.developers, t.updated, t.workflow_name
		from tasks t where t.realm_id=$1
		and ($2::text[] is null or exists (select 1 from team_repos r where r.realm_id=t.realm_id
			and r.repo_key=t.repo_key and r.team = any($2)))
		and ($3 = '' or exists (select 1 from team_repos r where r.realm_id=t.realm_id
			and r.repo_key=t.repo_key and r.team = $3))
		order by t.repo_key, t.task_id`, realm, teams, team)
	if err != nil {
		return nil, fmt.Errorf("summary tasks: %w", err)
	}
	defer rows.Close()
	out := []TaskRow{}
	for rows.Next() {
		var r TaskRow
		var blocking, rounds int64
		if err := rows.Scan(&r.RepoKey, &r.TaskID, &r.Slug, &r.State, &blocking, &rounds, &r.Developers, &r.Updated, &r.WorkflowName); err != nil {
			return nil, fmt.Errorf("summary tasks: %w", err)
		}
		r.OpenBlocking, r.Rounds = int(blocking), int(rounds)
		out = append(out, r)
	}
	return out, rows.Err()
}

// TeamExists reports whether the team is defined.
func (s *Store) TeamExists(ctx context.Context, realm int64, name string) (bool, error) {
	var ok bool
	err := s.pool.QueryRow(ctx, `select exists (select 1 from teams where realm_id=$1 and name=$2)`,
		realm, name).Scan(&ok)
	if err != nil {
		return false, fmt.Errorf("team exists: %w", err)
	}
	return ok, nil
}

// OrgDeveloper is a developer with the teams listed in scope. FirstSeen and
// LastSeen are nil for a subject that never ingested; LastEventAt is also nil
// for a developer with no event.
type OrgDeveloper struct {
	Subject                          string
	Teams                            []string
	FirstSeen, LastSeen, LastEventAt *time.Time
}

// OrgRepo is a repo with the teams listed in scope. FirstSeen and LastSeen
// are nil for a repo that never ingested.
type OrgRepo struct {
	Key                 string
	Teams               []string
	FirstSeen, LastSeen *time.Time
}

// ListDevelopers returns developers sorted by subject. teams == nil is
// org-wide: every subject in developers or team_members. Otherwise only
// members of those teams, with Teams limited to them.
func (s *Store) ListDevelopers(ctx context.Context, realm int64, teams []string) ([]OrgDeveloper, error) {
	rows, err := s.pool.Query(ctx, `select s.subject,
			coalesce((select array_agg(m.team order by m.team collate "C") from team_members m
				where m.realm_id=$1 and m.subject=s.subject and ($2::text[] is null or m.team = any($2))), '{}'),
			d.first_seen, d.last_seen, d.last_event_at
		from (select subject from developers where realm_id=$1 and $2::text[] is null
			union select subject from team_members where realm_id=$1 and ($2::text[] is null or team = any($2))) s
		left join developers d on d.realm_id=$1 and d.subject=s.subject
		order by s.subject collate "C"`, realm, teams)
	if err != nil {
		return nil, fmt.Errorf("list developers: %w", err)
	}
	defer rows.Close()
	out := []OrgDeveloper{}
	for rows.Next() {
		var d OrgDeveloper
		if err := rows.Scan(&d.Subject, &d.Teams, &d.FirstSeen, &d.LastSeen, &d.LastEventAt); err != nil {
			return nil, fmt.Errorf("list developers: %w", err)
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// ListRepos returns repos sorted by key. teams == nil is org-wide: every repo
// in repos or team_repos. Otherwise only repos mapped to those teams, with
// Teams limited to them.
func (s *Store) ListRepos(ctx context.Context, realm int64, teams []string) ([]OrgRepo, error) {
	rows, err := s.pool.Query(ctx, `select s.repo_key,
			coalesce((select array_agg(m.team order by m.team collate "C") from team_repos m
				where m.realm_id=$1 and m.repo_key=s.repo_key and ($2::text[] is null or m.team = any($2))), '{}'),
			d.first_seen, d.last_seen
		from (select repo_key from repos where realm_id=$1 and $2::text[] is null
			union select repo_key from team_repos where realm_id=$1 and ($2::text[] is null or team = any($2))) s
		left join repos d on d.realm_id=$1 and d.repo_key=s.repo_key
		order by s.repo_key collate "C"`, realm, teams)
	if err != nil {
		return nil, fmt.Errorf("list repos: %w", err)
	}
	defer rows.Close()
	out := []OrgRepo{}
	for rows.Next() {
		var d OrgRepo
		if err := rows.Scan(&d.Key, &d.Teams, &d.FirstSeen, &d.LastSeen); err != nil {
			return nil, fmt.Errorf("list repos: %w", err)
		}
		out = append(out, d)
	}
	return out, rows.Err()
}
