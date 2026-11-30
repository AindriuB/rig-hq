package postgres

import (
	"context"
	"fmt"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"
)

// Flow metric names carried in FlowRow.Metric.
const (
	FlowThroughput = "throughput"
	FlowCycle      = "cycle"
	FlowLead       = "lead"
	FlowState      = "state"
)

// FlowFilter selects the closed tasks a flow query measures. Teams nil means
// unrestricted; non-nil restricts to tasks whose repo maps to one of the teams
// (empty matches nothing). Closed tasks belong when closed_at is in
// [From, To). GroupBy is "", "team", "repo" or "developer"; Bucket is "",
// "day" or "week".
type FlowFilter struct {
	Teams     []string
	Team      string
	Repo      string
	Developer string
	From, To  time.Time
	GroupBy   string
	Bucket    string
}

// FlowRow is one aggregate: Count observations of Metric (and State for the
// per-state metric) under Key, with percentiles over their values in seconds.
// The percentiles and mean are nil when Count is 0; throughput observations
// all carry the value 1, so only its Count matters.
type FlowRow struct {
	Key           string
	Metric, State string
	Count         int64
	P50, P85, P95 *float64
	Mean          *float64
	Sum           float64
}

// FlowResult is the answer of FlowMetrics. Groups is sorted by key and Buckets
// keys are the UTC start of each non-empty bucket, RFC 3339.
type FlowResult struct {
	Total, Groups, Buckets []FlowRow
}

// flowBase builds, per closed visible task in the window, its created row,
// the row that set closed_at and the observations each metric derives from it:
// throughput (developer of the closing row), cycle, lead and per-state time
// (developer of the created row). Parameters $1..$8 are realm, restrict,
// teams, team, repo, developer, from and to.
const flowBase = `with f as (
	select t.realm_id, t.repo_key, t.task_id, t.closed_at, t.started_at,
	       c.at as c_at, coalesce(c.developer, '') as cdev, coalesce(k.developer, '') as kdev
	from tasks t
	left join lateral (select x.at, x.developer from task_transitions x
		where x.realm_id = t.realm_id and x.repo_key = t.repo_key and x.task_id = t.task_id and x.from_state = ''
		order by x.seq, x.event_id limit 1) c on true
	left join lateral (select x.developer from task_transitions x
		where x.realm_id = t.realm_id and x.repo_key = t.repo_key and x.task_id = t.task_id and x.at = t.closed_at
		order by x.seq, x.event_id limit 1) k on true
	where t.realm_id = $1 and ` + taskQueryVisible + `
	  and t.closed_at >= $7 and t.closed_at < $8
	  and ($4 = '' or exists (select 1 from team_repos tf
	        where tf.realm_id = t.realm_id and tf.repo_key = t.repo_key and tf.team = $4))
	  and ($5 = '' or t.repo_key = $5)
), obs as (
	select repo_key, task_id, closed_at as ts, 'throughput' as metric, ''::text as state, kdev as dev, 1::float8 as val from f
	union all
	select repo_key, task_id, closed_at, 'cycle', '', cdev,
	       greatest(0, extract(epoch from closed_at - started_at))::float8 from f where started_at is not null
	union all
	select repo_key, task_id, closed_at, 'lead', '', cdev,
	       greatest(0, extract(epoch from closed_at - c_at))::float8 from f where c_at is not null
	union all
	select f.repo_key, f.task_id, f.closed_at, 'state', s.state, f.cdev, s.secs
	from f cross join lateral (
		select i.state, sum(i.secs)::float8 as secs from (
			select x.to_state as state,
			       greatest(0, extract(epoch from least(coalesce(lead(x.at) over (order by x.seq, x.event_id), f.closed_at), f.closed_at) - x.at)) as secs
			from task_transitions x
			where x.realm_id = f.realm_id and x.repo_key = f.repo_key and x.task_id = f.task_id
		) i group by i.state having sum(i.secs) > 0
	) s
)
`

const flowAgg = `count(*), percentile_cont(0.5) within group (order by o.val),
	percentile_cont(0.85) within group (order by o.val), percentile_cont(0.95) within group (order by o.val),
	avg(o.val), coalesce(sum(o.val), 0)::float8`

// metricsTimeout bounds every flow metrics statement; see SetMetricsTimeout.
var metricsTimeout = 10 * time.Second

// SetMetricsTimeout sets the statement timeout of the flow metrics queries
// (default 10 s, minimum 1 ms) and returns a function that restores the old
// value. It exists for tests and is not safe to call while queries run.
func SetMetricsTimeout(d time.Duration) (restore func()) {
	old := metricsTimeout
	metricsTimeout = d
	return func() { metricsTimeout = old }
}

// PooledStatementTimeout reports statement_timeout as a pooled connection sees
// it. It exists so tests can check that the metrics timeout does not leak.
func (s *Store) PooledStatementTimeout(ctx context.Context) (string, error) {
	var v string
	err := s.pool.QueryRow(ctx, `select current_setting('statement_timeout')`).Scan(&v)
	return v, err
}

// limitStatements scopes the metrics statement timeout to tx, so pooled
// connections keep the server default.
func limitStatements(ctx context.Context, tx pgx.Tx) error {
	ms := metricsTimeout.Milliseconds()
	if ms < 1 {
		ms = 1
	}
	_, err := tx.Exec(ctx, fmt.Sprintf("set local statement_timeout = %d", ms))
	return err
}

// FlowMetrics aggregates the flow observations of the closed tasks f selects,
// in total, per group and per bucket, on one snapshot.
func (s *Store) FlowMetrics(ctx context.Context, realm int64, f FlowFilter) (FlowResult, error) {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return FlowResult{}, fmt.Errorf("flow metrics: %w", err)
	}
	defer tx.Rollback(ctx)
	if err := limitStatements(ctx, tx); err != nil {
		return FlowResult{}, fmt.Errorf("flow metrics: %w", err)
	}
	restrict, teams := taskQueryTeams(f.Teams)
	args := []any{realm, restrict, teams, f.Team, f.Repo, f.Developer, f.From, f.To}
	const devOK = ` where ($6 = '' or o.dev = $6)`

	var res FlowResult
	if res.Total, err = flowQuery(ctx, tx, flowBase+`select ''::text, o.metric, o.state, `+flowAgg+`
		from obs o`+devOK+` group by o.metric, o.state`, args); err != nil {
		return FlowResult{}, err
	}
	var key string
	switch f.GroupBy {
	case "team":
		key = `join lateral (select tr.team as key from team_repos tr
			where tr.realm_id = $1 and tr.repo_key = o.repo_key and ($2::boolean = false or tr.team = any($3::text[]))
			  and ($4 = '' or tr.team = $4)) g on true`
	case "repo":
		key = `cross join lateral (select o.repo_key as key) g`
	case "developer":
		key = `cross join lateral (select o.dev as key) g`
	}
	if key != "" {
		if res.Groups, err = flowQuery(ctx, tx, flowBase+`select g.key, o.metric, o.state, `+flowAgg+`
			from obs o `+key+devOK+` group by g.key, o.metric, o.state`, args); err != nil {
			return FlowResult{}, err
		}
		sort.SliceStable(res.Groups, func(i, j int) bool { return res.Groups[i].Key < res.Groups[j].Key })
	}
	if f.Bucket == "day" || f.Bucket == "week" {
		if res.Buckets, err = flowQuery(ctx, tx, flowBase+`select to_char(date_trunc($9, o.ts at time zone 'UTC'),
				'YYYY-MM-DD"T"HH24:MI:SS"Z"'), o.metric, o.state, `+flowAgg+`
			from obs o`+devOK+` and o.metric <> 'state' group by 1, o.metric, o.state`,
			append(args, f.Bucket)); err != nil {
			return FlowResult{}, err
		}
	}
	return res, nil
}

func flowQuery(ctx context.Context, tx pgx.Tx, sql string, args []any) ([]FlowRow, error) {
	rows, err := tx.Query(ctx, sql, args...)
	if err != nil {
		return nil, fmt.Errorf("flow metrics: %w", err)
	}
	defer rows.Close()
	var out []FlowRow
	for rows.Next() {
		var r FlowRow
		if err := rows.Scan(&r.Key, &r.Metric, &r.State, &r.Count, &r.P50, &r.P85, &r.P95, &r.Mean, &r.Sum); err != nil {
			return nil, fmt.Errorf("flow metrics: %w", err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("flow metrics: %w", err)
	}
	return out, nil
}

// StateAge summarises the open tasks in one state. Ages are seconds from the
// row that entered the state to now.
type StateAge struct {
	State              string
	Count              int64
	P50, P85, P95, Max float64
}

// StateFilter selects the open tasks of OpenStateAges; Teams, Team, Repo and
// Developer mean what they do in FlowFilter.
type StateFilter struct {
	Teams     []string
	Team      string
	Repo      string
	Developer string
}

const stateWhere = `t.realm_id = $1 and ` + taskQueryVisible + `
	and ($4 = '' or exists (select 1 from team_repos tf
	      where tf.realm_id = t.realm_id and tf.repo_key = t.repo_key and tf.team = $4))
	and ($5 = '' or t.repo_key = $5)
	and ($6 = '' or c.developer = $6)`

const stateFrom = `from tasks t
	left join lateral (select x.developer from task_transitions x
		where x.realm_id = t.realm_id and x.repo_key = t.repo_key and x.task_id = t.task_id and x.from_state = ''
		order by x.seq, x.event_id limit 1) c on true`

// OpenStateAges groups the visible tasks whose current state is not final by
// that state, sorted by state. isFinal says, per workflow name and state,
// whether the state is final. Age is measured to now from the at of the row
// that entered the current state; the developer filter matches the developer
// of the created row.
func (s *Store) OpenStateAges(ctx context.Context, realm int64, f StateFilter, now time.Time,
	isFinal func(workflow, state string) bool) ([]StateAge, error) {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, fmt.Errorf("open state ages: %w", err)
	}
	defer tx.Rollback(ctx)
	if err := limitStatements(ctx, tx); err != nil {
		return nil, fmt.Errorf("open state ages: %w", err)
	}
	restrict, teams := taskQueryTeams(f.Teams)
	args := []any{realm, restrict, teams, f.Team, f.Repo, f.Developer}

	pairs, err := tx.Query(ctx, `select distinct t.workflow_name, t.state `+stateFrom+` where `+stateWhere, args...)
	if err != nil {
		return nil, fmt.Errorf("open state ages: %w", err)
	}
	finW, finS := []string{}, []string{}
	for pairs.Next() {
		var w, st string
		if err := pairs.Scan(&w, &st); err != nil {
			pairs.Close()
			return nil, fmt.Errorf("open state ages: %w", err)
		}
		if isFinal(w, st) {
			finW, finS = append(finW, w), append(finS, st)
		}
	}
	pairs.Close()
	if err := pairs.Err(); err != nil {
		return nil, fmt.Errorf("open state ages: %w", err)
	}

	rows, err := tx.Query(ctx, `select a.state, count(*), percentile_cont(0.5) within group (order by a.age),
			percentile_cont(0.85) within group (order by a.age), percentile_cont(0.95) within group (order by a.age),
			max(a.age)
		from (select t.state, greatest(0, extract(epoch from $9::timestamptz - e.at))::float8 as age `+stateFrom+`
			join lateral (select x.at from task_transitions x
				where x.realm_id = t.realm_id and x.repo_key = t.repo_key and x.task_id = t.task_id and x.to_state = t.state
				order by x.seq desc, x.event_id desc limit 1) e on true
			where `+stateWhere+`
			  and not exists (select 1 from unnest($7::text[], $8::text[]) fin(w, s)
			        where fin.w = t.workflow_name and fin.s = t.state)) a
		group by a.state`, append(args, finW, finS, now)...)
	if err != nil {
		return nil, fmt.Errorf("open state ages: %w", err)
	}
	defer rows.Close()
	out := []StateAge{}
	for rows.Next() {
		var a StateAge
		if err := rows.Scan(&a.State, &a.Count, &a.P50, &a.P85, &a.P95, &a.Max); err != nil {
			return nil, fmt.Errorf("open state ages: %w", err)
		}
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("open state ages: %w", err)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].State < out[j].State })
	return out, nil
}
