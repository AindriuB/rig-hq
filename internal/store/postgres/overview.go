package postgres

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
)

type OverviewFilter struct {
	Teams                         []string
	Team, Viewer, Queue, Workflow string
	Repos, Developers, States     []string
	After                         *TaskCursor
	Limit                         int
}

type WorkflowCounts struct {
	Name        string     `json:"name"`
	Version     int        `json:"version"`
	All         int        `json:"all"`
	Attention   int        `json:"attention"`
	Mine        int        `json:"mine"`
	Blocked     int        `json:"blocked"`
	Blocking    int        `json:"blocking"`
	Unknown     int        `json:"unknown"`
	Oldest      *time.Time `json:"oldest"`
	FirstRepo   string     `json:"firstRepo,omitempty"`
	FirstID     string     `json:"firstId,omitempty"`
	Fingerprint string     `json:"-"`
}

type Overview struct {
	At     time.Time
	Groups []WorkflowCounts
	Rows   []TaskRow
}

// Both reads share the same visibility, decision predicates and database
// snapshot. Only the cursor page needs the more expensive task summary joins.
// Postgres rejects escaped NULs even in unrelated JSON fields. Replace
// them only in the query copy, preserving literal escaped backslash pairs.
const overviewScope = `with visible as (
 select t.repo_key,t.task_id,t.last_pos,t.updated,t.workflow_name,t.workflow_version,
 t.open_blocking>0 as blocking, wc.observation,
 case when wc.observation is not null or position('"review"'::bytea in t.doc)>0
 then regexp_replace(convert_from(t.doc,'UTF8'), '(?<!\\)((?:\\\\)*)\\u0000', '\1�', 'g')::json end as doc
 from tasks t left join workflow_checks wc on wc.realm_id=t.realm_id and wc.repo_key=t.repo_key
 and wc.task_id=t.task_id and wc.last_pos=t.last_pos and wc.observed_at>now()-interval '90 seconds'
 where t.realm_id=$1 and ` + taskQueryVisible + `
 and ($4='' or exists(select 1 from team_repos tf where tf.realm_id=t.realm_id and tf.repo_key=t.repo_key and tf.team=$4
 and (not $2 or tf.team=any($3::text[]))))
 and (coalesce(cardinality($5::text[]),0)=0 or t.repo_key=any($5))
 and (coalesce(cardinality($6::text[]),0)=0 or t.developers && $6)
 and (coalesce(cardinality($7::text[]),0)=0 or t.state=any($7))
 and ($8='' or t.workflow_name||' v'||t.workflow_version=$8)
), decisions as (
 select *,doc->'review' as review,
 case when coalesce((doc#>'{task,skipped}')::text,'0')='0' then observation end as checks from visible
), classified as (
 select *,coalesce(jsonb_array_length(checks->'failures')>0,false) as blocked,
 coalesce(review->>'subject'=$9,false) as mine,
 review is null and checks is null as unknown from decisions
), scoped as (
 select *, (review is not null or blocked or coalesce(checks->>'who'='human',false)) as attention from classified
) `

func (s *Store) ReadOverview(ctx context.Context, realm int64, f OverviewFilter) (Overview, error) {
	out := Overview{Groups: []WorkflowCounts{}}
	restrict, teams := taskQueryTeams(f.Teams)
	args := []any{realm, restrict, teams, f.Team, f.Repos, f.Developers, f.States, f.Workflow, f.Viewer}
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return out, err
	}
	defer tx.Rollback(ctx)
	if err = tx.QueryRow(ctx, "select now()").Scan(&out.At); err != nil {
		return out, err
	}
	rows, err := tx.Query(ctx, overviewScope+`
 select workflow_name,workflow_version,count(*),count(*) filter(where attention),
 count(*) filter(where mine),count(*) filter(where blocked),count(*) filter(where blocking),
 count(*) filter(where unknown),min((review->>'since')::timestamptz),
 coalesce((array_agg(repo_key order by updated desc,repo_key,task_id) filter(where attention))[1],''),
 coalesce((array_agg(task_id order by updated desc,repo_key,task_id) filter(where attention))[1],''),
 md5(string_agg(jsonb_build_array(repo_key,task_id,last_pos,checks-'observedAt',mine)::text,',' order by repo_key,task_id))
 from scoped group by workflow_name,workflow_version order by workflow_name,workflow_version`, args...)
	if err != nil {
		return out, err
	}
	for rows.Next() {
		var g WorkflowCounts
		if err = rows.Scan(&g.Name, &g.Version, &g.All, &g.Attention, &g.Mine, &g.Blocked, &g.Blocking, &g.Unknown, &g.Oldest, &g.FirstRepo, &g.FirstID, &g.Fingerprint); err != nil {
			rows.Close()
			return out, err
		}
		out.Groups = append(out.Groups, g)
	}
	if err = rows.Err(); err != nil {
		return out, err
	}
	var at *time.Time
	var repo, id string
	if f.After != nil {
		at = &f.After.Updated
		repo = f.After.Repo
		id = f.After.ID
	}
	rows, err = tx.Query(ctx, overviewScope+`, page as (
 select repo_key,task_id from scoped where
 (case $10::text when 'all' then true when 'attention' then attention when 'mine' then mine when 'blocked' then blocked when 'blocking' then blocking when 'unknown' then unknown end)
 and ($11::timestamptz is null or updated<$11 or (updated=$11 and (repo_key,task_id)>($12,$13)))
 order by updated desc,repo_key,task_id limit $14)
 select `+taskQueryCols+taskQueryFrom+` join page p on p.repo_key=t.repo_key and p.task_id=t.task_id
 where t.realm_id=$1 order by t.updated desc,t.repo_key,t.task_id`, append(args, f.Queue, at, repo, id, f.Limit)...)
	if err != nil {
		return out, err
	}
	out.Rows, err = taskQueryScan(rows)
	if err != nil {
		return out, err
	}
	return out, tx.Commit(ctx)
}
