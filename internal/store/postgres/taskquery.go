package postgres

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/AindriuB/rig-hq/internal/config"
	"github.com/jackc/pgx/v5"
)

// pgxQuerier is the pool or a transaction.
type pgxQuerier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// TaskCursor is the keyset position of the task list: the last row returned
// in (updated desc, repo asc, id asc) order.
type TaskCursor struct {
	Updated time.Time `json:"u"`
	Repo    string    `json:"r"`
	ID      string    `json:"i"`
}

// TaskFilter selects tasks. Teams nil means unrestricted; non-nil restricts
// to tasks whose repo maps to one of the teams (empty matches nothing).
type TaskFilter struct {
	WithChecks   bool
	Teams        []string
	Team         string
	Developer    string
	Repo         string
	Environment  string
	Address      string
	External     string
	States       []string
	UpdatedSince time.Time
	After        *TaskCursor
	Limit        int

	// Status filters classify before pagination. WithStatus alone classifies
	// the page. Workflow, Repos and Developers add SQL predicates.
	Statuses, Reasons, WaitingOn []string
	Workflow                     string
	Repos, Developers            []string
	WithStatus                   bool
	// Viewer and FinalStates feed the classification.
	Viewer      string
	FinalStates config.FinalStates
}

const taskQueryCols = `t.repo_key, t.task_id, t.short, t.slug, t.title, t.state, t.previous, t.workflow_name,
	t.workflow_version, t.parent, coalesce(t.external,''), t.pr, t.open_findings, t.open_blocking, t.rounds,
	t.event_count, t.last_pos, t.developers, t.created, t.updated, t.ingested_at, t.doc, wc.observation, coalesce(h.request_id,''),coalesce(h.sha,''),h.observed_at,
	(select case when tr.to_state = t.state then tr.at end from task_transitions tr
		where tr.realm_id = t.realm_id and tr.repo_key = t.repo_key and tr.task_id = t.task_id
		order by tr.seq desc, tr.event_id collate "C" desc limit 1),
	coalesce(c.dev,''), c.env,
	array(select x.env from (select s.environment as env, min(e.pos) as p from events e
		join sources s on s.realm_id = e.realm_id and s.repo_key = e.repo_key and s.clone_id = e.clone_id
		where e.realm_id = t.realm_id and e.repo_key = t.repo_key and e.task_id = t.task_id
		  and e.clone_id <> '' and s.environment is not null
		group by s.environment) x order by x.p)`

// taskQueryFrom reads a task's coordinates at query time: the developer of
// its latest event and the label of that event's clone. The lateral's
// `order by e.pos desc limit 1` relies on events_task_pos_idx (migration 0009)
// to read one index entry backward instead of sorting every event of the task.
const taskQueryFrom = ` from tasks t
 left join workflow_checks wc on wc.realm_id=t.realm_id and wc.repo_key=t.repo_key and wc.task_id=t.task_id and wc.last_pos=t.last_pos
 left join review_heads h on h.realm_id=t.realm_id and h.repo_key=t.repo_key and h.task_id=t.task_id
 left join lateral (
		select e.developer as dev, s.environment as env from events e
		left join sources s on s.realm_id = e.realm_id and s.repo_key = e.repo_key
		  and s.clone_id = e.clone_id and e.clone_id <> ''
		where e.realm_id = t.realm_id and e.repo_key = t.repo_key and e.task_id = t.task_id
		order by e.pos desc limit 1) c on true`

// taskQueryVisible is the visibility predicate on alias t; $2 says whether
// the team restriction applies and $3 holds the teams.
const taskQueryVisible = `($2::boolean = false or exists (select 1 from team_repos tr
		where tr.realm_id = t.realm_id and tr.repo_key = t.repo_key and tr.team = any($3::text[])))`

func taskQueryScan(rows pgx.Rows) ([]TaskRow, error) {
	defer rows.Close()
	var out []TaskRow
	for rows.Next() {
		var r TaskRow
		if err := rows.Scan(&r.RepoKey, &r.TaskID, &r.Short, &r.Slug, &r.Title, &r.State, &r.Previous,
			&r.WorkflowName, &r.WorkflowVersion, &r.Parent, &r.External, &r.PR, &r.OpenFindings,
			&r.OpenBlocking, &r.Rounds, &r.EventCount, &r.LastPos, &r.Developers, &r.Created, &r.Updated,
			&r.IngestedAt, &r.Doc, &r.WorkflowCheck, &r.ReviewEventID, &r.ReviewHead, &r.ReviewObservedAt, &r.StateEnteredAt, &r.CoordDeveloper, &r.CoordEnvironment, &r.Environments); err != nil {
			return nil, fmt.Errorf("task query: %w", err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("task query: %w", err)
	}
	return out, nil
}

func taskQueryTeams(teams []string) (bool, []string) {
	if teams == nil {
		return false, []string{}
	}
	return true, teams
}

// ListTasks returns tasks matching f ordered by updated desc, repo, id.
func (s *Store) ListTasks(ctx context.Context, realm int64, f TaskFilter) ([]TaskRow, error) {
	restrict, teams := taskQueryTeams(f.Teams)
	if restrict && f.Team != "" && !slices.Contains(teams, f.Team) {
		return []TaskRow{}, nil
	}
	states := f.States
	if states == nil {
		states = []string{}
	}
	var afterU any
	var afterR, afterI string
	if f.After != nil {
		afterU, afterR, afterI = f.After.Updated, f.After.Repo, f.After.ID
	}
	var since any
	if !f.UpdatedSince.IsZero() {
		since = f.UpdatedSince
	}
	limit := f.Limit
	if limit <= 0 {
		limit = 50
	}
	args := []any{realm, restrict, teams, f.Team, f.Developer, f.Repo, f.External, states, since,
		afterU, afterR, afterI, limit, f.Environment, f.Address, f.WithChecks}
	// Each new field adds a clause, so that without one the query is unchanged.
	var extra string
	add := func(clause string, values ...any) {
		n := make([]any, len(values))
		for i, v := range values {
			args = append(args, v)
			n[i] = len(args)
		}
		extra += fmt.Sprintf(clause, n...)
	}
	if f.Workflow != "" {
		add(` and t.workflow_name||' v'||t.workflow_version = $%d`, f.Workflow)
	}
	if len(f.Repos) > 0 {
		add(` and t.repo_key = any($%d::text[])`, f.Repos)
	}
	if len(f.Developers) > 0 {
		add(` and t.developers && $%d::text[]`, f.Developers)
	}

	q := pgxQuerier(s.pool)
	var classified map[[2]string]flowTask
	var page *flowRead
	filterStatus := len(f.Statuses) > 0 || len(f.Reasons) > 0 || len(f.WaitingOn) > 0
	if f.WithStatus || filterStatus {
		r, err := s.beginFlow(ctx, realm, FlowReadFilter{Teams: f.Teams, Team: f.Team, Workflow: f.Workflow,
			Repos: f.Repos, Developers: f.Developers, States: f.States, FinalStates: f.FinalStates})
		if err != nil {
			return nil, err
		}
		defer r.tx.Rollback(ctx)
		q = r.tx
		if !filterStatus {
			page = r
		} else {
			tasks, err := r.open(ctx)
			if err != nil {
				return nil, err
			}
			if f.WithStatus {
				classified = map[[2]string]flowTask{}
			}
			repos, ids := []string{}, []string{}
			for _, t := range tasks {
				if f.selects(t) {
					if f.WithStatus {
						classified[[2]string{t.repo, t.id}] = t
					}
					repos, ids = append(repos, t.repo), append(ids, t.id)
				}
			}
			add(` and (t.repo_key, t.task_id) in (select * from unnest($%d::text[], $%d::text[]))`, repos, ids)
		}
	}
	rows, err := q.Query(ctx, `select `+taskQueryCols+taskQueryFrom+`
		where t.realm_id = $1 and `+taskQueryVisible+`
		  and ($4 = '' or exists (select 1 from team_repos tf
		        where tf.realm_id = t.realm_id and tf.repo_key = t.repo_key and tf.team = $4))
		  and ($5 = '' or $5 = any(t.developers))
		  and ($6 = '' or t.repo_key = $6)
		  and ($14 = '' or exists (select 1 from sources se
		        where se.realm_id = t.realm_id and se.repo_key = t.repo_key and se.environment = $14
		          and se.clone_id <> '' and exists (select 1 from events ee
		            where ee.realm_id = se.realm_id and ee.repo_key = se.repo_key
		              and ee.clone_id = se.clone_id and ee.task_id = t.task_id)))
		  and (not $16::boolean or wc.observed_at>now()-interval '90 seconds')
		  and ($15 = '' or (c.env is not null
		        and c.dev || '@' || c.env || ':' || t.repo_key || '/' || t.slug = $15))
		  and ($7 = '' or t.external = $7)
		  and (cardinality($8::text[]) = 0 or t.state = any($8::text[]))
		  and ($9::timestamptz is null or t.updated >= $9)
		  and ($10::timestamptz is null or t.updated < $10
		       or (t.updated = $10 and (t.repo_key, t.task_id) > ($11, $12)))
`+extra+`
		order by t.updated desc, t.repo_key, t.task_id
		limit $13`, args...)
	if err != nil {
		return nil, fmt.Errorf("list tasks: %w", err)
	}
	out, err := taskQueryScan(rows)
	if err != nil || !f.WithStatus {
		return out, err
	}
	if page != nil && len(out) > 0 {
		repos, ids := make([]string, len(out)), make([]string, len(out))
		for i, t := range out {
			repos[i], ids[i] = t.RepoKey, t.TaskID
		}
		tasks, err := page.openPage(ctx, repos, ids)
		if err != nil {
			return nil, err
		}
		classified = make(map[[2]string]flowTask, len(tasks))
		for _, t := range tasks {
			classified[[2]string{t.repo, t.id}] = t
		}
	}
	for i := range out {
		// A task with no classification is finished.
		out[i].Reasons = []TaskReason{}
		if t, ok := classified[[2]string{out[i].RepoKey, out[i].TaskID}]; ok {
			out[i].Status, out[i].Reasons = t.status(f.Viewer), t.reasons()
		}
	}
	return out, nil
}

// selects reports whether an open task passes the status, reason and waiting-on
// filters. A reason is a key or a bare kind.
func (f TaskFilter) selects(t flowTask) bool {
	if len(f.Statuses) > 0 && !slices.Contains(f.Statuses, t.status(f.Viewer)) {
		return false
	}
	if len(f.WaitingOn) > 0 && (t.subject == "" || !slices.Contains(f.WaitingOn, t.subject)) {
		return false
	}
	return len(f.Reasons) == 0 || slices.ContainsFunc(t.keys, func(key string) bool {
		kind, _, _ := strings.Cut(key, ":")
		return slices.Contains(f.Reasons, key) || slices.Contains(f.Reasons, kind)
	})
}

// TasksByID returns the visible tasks with id, optionally only in repo, by repo.
func (s *Store) TasksByID(ctx context.Context, realm int64, teams []string, id, repo string) ([]TaskRow, error) {
	restrict, ts := taskQueryTeams(teams)
	rows, err := s.pool.Query(ctx, `select `+taskQueryCols+taskQueryFrom+`
		where t.realm_id = $1 and `+taskQueryVisible+` and t.task_id = $4 and ($5 = '' or t.repo_key = $5)
		order by t.repo_key`, realm, restrict, ts, id, repo)
	if err != nil {
		return nil, fmt.Errorf("tasks by id: %w", err)
	}
	return taskQueryScan(rows)
}

// ChildTasks returns the visible tasks of repo whose parent is parent, by id.
func (s *Store) ChildTasks(ctx context.Context, realm int64, teams []string, repo, parent string) ([]TaskRow, error) {
	restrict, ts := taskQueryTeams(teams)
	rows, err := s.pool.Query(ctx, `select `+taskQueryCols+taskQueryFrom+`
		where t.realm_id = $1 and `+taskQueryVisible+` and t.repo_key = $4 and t.parent = $5
		order by t.task_id`, realm, restrict, ts, repo, parent)
	if err != nil {
		return nil, fmt.Errorf("child tasks: %w", err)
	}
	return taskQueryScan(rows)
}

// TaskEventsRaw returns up to limit stored events of one task log, verbatim,
// in (seq, id) order strictly after (afterSeq, afterID). Pass afterSeq -1 and
// an empty afterID to start at the beginning.
func (s *Store) TaskEventsRaw(ctx context.Context, realm int64, repo, task string, afterSeq int, afterID string, limit int) ([]json.RawMessage, error) {
	rows, err := s.pool.Query(ctx, `select raw from events
		where realm_id=$1 and repo_key=$2 and task_id=$3 and (seq, id) > ($4::int, $5::text)
		order by seq, id limit $6`, realm, repo, task, afterSeq, afterID, limit)
	if err != nil {
		return nil, fmt.Errorf("task events: %w", err)
	}
	defer rows.Close()
	out := []json.RawMessage{}
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return nil, fmt.Errorf("task events: %w", err)
		}
		out = append(out, json.RawMessage(raw))
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("task events: %w", err)
	}
	return out, nil
}
