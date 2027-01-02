package postgres

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/AindriuB/rig-hq/internal/config"
	"github.com/AindriuB/rig-hq/internal/workflowcheck"
	"github.com/AindriuB/rig-hq/internal/workflowdef"
	"github.com/jackc/pgx/v5"
)

// The thresholds of the flow rules, in days.
const (
	FlowInactiveDays = 5
	FlowOldDays      = 28
	FlowFinishedDays = 7
)

// The statuses of an open task.
const (
	StatusYours      = "yours"
	StatusStuck      = "stuck"
	StatusUnassessed = "unassessed"
	StatusOnTrack    = "on_track"
)

// The kinds of reason. flowOpenSQL emits them as literals and must match.
const (
	ReasonWaitingOn        = "waiting_on"
	ReasonHumanAction      = "human_action"
	ReasonLimitReached     = "limit_reached"
	ReasonBlockingFindings = "blocking_findings"
	ReasonInactive         = "inactive"
)

// KnownReasonKind reports whether kind is one of the reason kinds.
func KnownReasonKind(kind string) bool {
	switch kind {
	case ReasonWaitingOn, ReasonHumanAction, ReasonLimitReached, ReasonBlockingFindings, ReasonInactive:
		return true
	}
	return false
}

// TaskReason is one reason an open task is stuck.
type TaskReason struct {
	Key        string     `json:"key"`
	Kind       string     `json:"kind"`
	Text       string     `json:"text"`
	Since      *time.Time `json:"since"`
	SinceBasis string     `json:"sinceBasis"`
}

// FlowReadFilter selects the tasks of a flow read. Teams is as in TaskFilter.
type FlowReadFilter struct {
	Teams                     []string
	Viewer, Team, Workflow    string
	Repos, Developers, States []string
	FinalStates               config.FinalStates
}

type FlowCounts struct {
	Open       int `json:"open"`
	Yours      int `json:"yours"`
	Stuck      int `json:"stuck"`
	OnTrack    int `json:"onTrack"`
	Unassessed int `json:"unassessed"`
}

type FlowTotals struct {
	FlowCounts
	NeedsSomeone int `json:"needsSomeone"`
	Finished     int `json:"finished"`
}

type FlowStateCounts struct {
	Name     string `json:"name"`
	Declared bool   `json:"declared"`
	Final    bool   `json:"final"`
	FlowCounts
	Finished int `json:"finished"`
}

type FlowEdge struct {
	From     string `json:"from"`
	To       string `json:"to"`
	Declared bool   `json:"declared"`
}

type FlowWorkflow struct {
	Name       string            `json:"name"`
	Version    int               `json:"version"`
	Basis      string            `json:"basis"`
	Initial    *string           `json:"initial"`
	OldInitial int               `json:"oldInitial"`
	States     []FlowStateCounts `json:"states"`
	Edges      []FlowEdge        `json:"edges"`
}

type FlowPerson struct {
	Subject string `json:"subject"`
	FlowCounts
	WaitingFor   int        `json:"waitingFor"`
	WaitingSince *time.Time `json:"waitingSince"`
}

type FlowReason struct {
	TaskReason
	Count int `json:"count"`
}

// Flow is one consistent read of the open and recently finished tasks.
type Flow struct {
	AsOf       time.Time
	NextExpiry *time.Time
	Totals     FlowTotals
	Workflows  []FlowWorkflow
	People     []FlowPerson
	Reasons    []FlowReason
	Yours      []TaskRow
}

const flowYoursCap = 200

type flowKey struct {
	name    string
	version int
}

// flowDef is what the classification knows of one workflow version. A nil
// Final or Targets means no stored definition parses.
type flowDef struct {
	Name    string               `json:"n"`
	Version int                  `json:"v"`
	Initial *string              `json:"i,omitempty"`
	Final   *[]string            `json:"f,omitempty"`
	Targets *map[string][]string `json:"t,omitempty"`
	parsed  *workflowdef.Definition
}

// flowVisible lists the caller's tasks with what the workflow says of each.
// $1 realm, $2 and $3 visibility, $4 definitions, $5 configured final states,
// $6 to $10 the five filters.
const flowVisible = `with def as (
 select * from jsonb_to_recordset($4::jsonb) as d(n text, v bigint, i text, f jsonb, t jsonb)
), vis as (
 select t.realm_id,t.repo_key,t.task_id,t.state,t.workflow_name,t.workflow_version,t.developers,d.i as initial,d.t as targets,
 coalesce(d.f, ($5::jsonb->'w')->t.workflow_name, $5::jsonb->'d') ? t.state as final
 from tasks t left join def d on d.n=t.workflow_name and d.v=t.workflow_version
 where t.realm_id=$1 and ` + taskQueryVisible + `
), scoped as (
 select * from vis v where
 ($6='' or exists(select 1 from team_repos tf where tf.realm_id=v.realm_id and tf.repo_key=v.repo_key and tf.team=$6))
 and (coalesce(cardinality($7::text[]),0)=0 or v.repo_key=any($7))
 and (coalesce(cardinality($8::text[]),0)=0 or v.developers && $8)
 and (coalesce(cardinality($9::text[]),0)=0 or v.state=any($9))
 and ($10='' or v.workflow_name||' v'||v.workflow_version=$10)
) `

// flowEntered is stateEnteredAt, as taskQueryCols reads it, for alias v.
const flowEntered = `(select case when tr.to_state=v.state then tr.at end from task_transitions tr
 where tr.realm_id=v.realm_id and tr.repo_key=v.repo_key and tr.task_id=v.task_id
 order by tr.seq desc, tr.event_id collate "C" desc limit 1)`

// flowOpenSQL holds the one copy of the reason rules: it returns each open
// task in scope with its reason keys. Postgres rejects escaped NULs, so they
// are replaced in the query's copy of doc, as overview.go does.
const flowOpenSQL = flowVisible + `, docs as (
 select v.*,t.created,t.updated,t.open_findings,wc.observed_at,wc.observation,
 case when length(t.doc)>0 then (case when position('\\u0000'::bytea in t.doc)>0
  then regexp_replace(convert_from(t.doc,'UTF8'), '(?<!\\)((?:\\\\)*)\\u0000', '\1�', 'g')
  else convert_from(t.doc,'UTF8') end)::jsonb end as doc
 from scoped v join tasks t on t.realm_id=v.realm_id and t.repo_key=v.repo_key and t.task_id=v.task_id
 left join workflow_checks wc on wc.realm_id=v.realm_id and wc.repo_key=v.repo_key and wc.task_id=v.task_id
  and wc.last_pos=t.last_pos and wc.observed_at>now()-interval '90 seconds' and wc.observation->>'state'=v.state
 where not v.final and ($12::text[] is null or (v.repo_key,v.task_id) in
  (select * from unnest($12::text[], $13::text[]))) offset 0
), facts as (
 select d.*,
 d.doc#>>'{review,subject}' as subject,
 d.doc#>>'{review,since}' as requested,
 case when coalesce(d.doc#>>'{task,skipped}','0')='0' then d.observation end as checks,
 coalesce(jsonb_typeof(d.doc#>'{task,claim}'),'null')<>'null' as claimed,
 d.open_findings>0 and exists(select 1 from jsonb_array_elements(
   case when jsonb_typeof(d.doc->'findings')='array' then d.doc->'findings' else '[]' end) x
  where x->>'status'='open' and x->>'severity' in ('P1','P2','blocking')) as findings
 from docs d offset 0
), moves as (
 select f.*, coalesce((select jsonb_agg(x->'to') from jsonb_array_elements(
   case when jsonb_typeof(f.checks->'failures')='array' then f.checks->'failures' else '[]' end) x
  where x->>'gate' in ('counterBelow','budget')),'[]') as exhausted
 from facts f offset 0
)
select v.repo_key,v.task_id,v.workflow_name,v.workflow_version,v.state,v.developers,v.created,v.updated,
 coalesce(v.subject,''),v.requested,` + flowEntered + `,
 v.checks is not null, case when v.checks is not null then v.observed_at end,
 array_remove(array[
  'waiting_on:'||nullif(v.subject,''),
  case when v.checks->>'who'='human' and nullif(v.subject,'') is null and not v.claimed
   and v.state is distinct from v.initial then 'human_action:'||(v.checks->>'action') end,
  case when case when v.targets is null then jsonb_array_length(v.exhausted)>0
   else jsonb_array_length(coalesce(v.targets->v.state,'[]'))>0 and v.targets->v.state <@ v.exhausted end
   then 'limit_reached' end,
  case when v.findings then 'blocking_findings' end,
  case when v.updated<now()-make_interval(days=>$11) and v.state is distinct from v.initial then 'inactive' end
 ], null)
from moves v`

// flowRead is one read's transaction and its arguments.
type flowRead struct {
	tx    pgx.Tx
	f     FlowReadFilter
	now   time.Time
	defs  map[flowKey]*flowDef
	args  []any // $1 to $10 of flowVisible
	final config.FinalStates
}

// flowTask is one classified open task.
type flowTask struct {
	repo, id, state  string
	wf               flowKey
	developers       []string
	created, updated time.Time
	subject          string
	requested        *time.Time
	entered          *time.Time
	current          bool
	observed         *time.Time
	keys             []string
}

func (t flowTask) status(viewer string) string {
	switch {
	case viewer != "" && t.subject == viewer:
		return StatusYours
	case len(t.keys) > 0:
		return StatusStuck
	case !t.current:
		return StatusUnassessed
	}
	return StatusOnTrack
}

func (t flowTask) reasons() []TaskReason {
	out := []TaskReason{}
	for _, key := range t.keys {
		kind, text, _ := strings.Cut(key, ":")
		r := TaskReason{Key: key, Kind: kind, Text: text, Since: jsonTime(t.entered), SinceBasis: "state_entered"}
		switch kind {
		case ReasonWaitingOn:
			r.Since, r.SinceBasis = t.requested, "requested"
		case ReasonLimitReached:
			r.Text = "Retry limit reached"
		case ReasonBlockingFindings:
			r.Text = "Open blocking findings"
		case ReasonInactive:
			r.Text, r.Since, r.SinceBasis = fmt.Sprintf("No activity for %d days", FlowInactiveDays), jsonTime(&t.updated), "last_activity"
		}
		out = append(out, r)
	}
	return out
}

// beginFlow opens the snapshot every flow rule reads from. The caller must
// roll back r.tx.
func (s *Store) beginFlow(ctx context.Context, realm int64, f FlowReadFilter) (*flowRead, error) {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, fmt.Errorf("flow: %w", err)
	}
	r := &flowRead{tx: tx, f: f, final: f.FinalStates}
	if err := r.load(ctx, realm); err != nil {
		tx.Rollback(ctx)
		return nil, fmt.Errorf("flow: %w", err)
	}
	return r, nil
}

// load reads the definitions that parse, then the observed initial state of
// every other visible workflow version.
func (r *flowRead) load(ctx context.Context, realm int64) error {
	if err := r.tx.QueryRow(ctx, "select now()").Scan(&r.now); err != nil {
		return err
	}
	r.defs = map[flowKey]*flowDef{}
	rows, err := r.tx.Query(ctx, `select workflow_name, workflow_version, definition from workflow_definitions where realm_id=$1`, realm)
	if err != nil {
		return err
	}
	var name, raw string
	var version int
	if _, err := pgx.ForEachRow(rows, []any{&name, &version, &raw}, func() error {
		d, err := workflowdef.Parse([]byte(raw))
		if err != nil {
			return nil // counts as no definition
		}
		targets := map[string][]string{}
		for _, e := range d.Edges() {
			if e[0] != workflowdef.Wildcard && e[0] != e[1] {
				targets[e[0]] = append(targets[e[0]], e[1])
			}
		}
		initial, final := d.Initial, append([]string{}, d.Final...)
		r.defs[flowKey{name, version}] = &flowDef{Name: name, Version: version, Initial: &initial, Final: &final, Targets: &targets, parsed: &d}
		return nil
	}); err != nil {
		return err
	}

	finals, err := finalStatesJSON(r.final)
	if err != nil {
		return err
	}
	parsed, err := r.defsJSON()
	if err != nil {
		return err
	}
	restrict, teams := taskQueryTeams(r.f.Teams)
	r.args = []any{realm, restrict, teams, parsed, string(finals), r.f.Team, r.f.Repos, r.f.Developers, r.f.States, r.f.Workflow}

	// The most common created state of the visible tasks, ties by name. It
	// ignores the filters, so every read of a task agrees on it.
	rows, err = r.tx.Query(ctx, `select distinct on (t.workflow_name, t.workflow_version) t.workflow_name, t.workflow_version, tr.to_state
		from tasks t join task_transitions tr on tr.realm_id=t.realm_id and tr.repo_key=t.repo_key and tr.task_id=t.task_id and tr.from_state=''
		where t.realm_id=$1 and `+taskQueryVisible+`
		and not exists(select 1 from jsonb_to_recordset($4::jsonb) as d(n text, v bigint) where d.n=t.workflow_name and d.v=t.workflow_version)
		group by t.workflow_name, t.workflow_version, tr.to_state
		order by t.workflow_name, t.workflow_version, count(*) desc, tr.to_state collate "C"`, realm, restrict, teams, parsed)
	if err != nil {
		return err
	}
	var initial string
	if _, err := pgx.ForEachRow(rows, []any{&name, &version, &initial}, func() error {
		first := initial
		r.defs[flowKey{name, version}] = &flowDef{Name: name, Version: version, Initial: &first}
		return nil
	}); err != nil {
		return err
	}
	r.args[3], err = r.defsJSON()
	return err
}

func (r *flowRead) defsJSON() (string, error) {
	list := make([]*flowDef, 0, len(r.defs))
	for _, d := range r.defs {
		list = append(list, d)
	}
	b, err := json.Marshal(list)
	return string(b), err
}

// open classifies the open tasks in scope.
func (r *flowRead) open(ctx context.Context) ([]flowTask, error) {
	return r.openPage(ctx, nil, nil)
}

// openPage narrows document and transition work after visibility-wide inference.
// A nil key list selects all tasks for status filters and aggregate reads.
func (r *flowRead) openPage(ctx context.Context, repos, ids []string) ([]flowTask, error) {
	rows, err := r.tx.Query(ctx, flowOpenSQL, append(slices.Clip(r.args), FlowInactiveDays, repos, ids)...)
	if err != nil {
		return nil, fmt.Errorf("flow: classify: %w", err)
	}
	var t flowTask
	var since *string
	var out []flowTask
	_, err = pgx.ForEachRow(rows, []any{&t.repo, &t.id, &t.wf.name, &t.wf.version, &t.state, &t.developers,
		&t.created, &t.updated, &t.subject, &since, &t.entered, &t.current, &t.observed, &t.keys}, func() error {
		t.requested = requestTime(since)
		out = append(out, t)
		// Scan into fresh slices, not the ones just stored.
		t.developers, t.keys, since, t.entered, t.observed = nil, nil, nil, nil, nil
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("flow: classify: %w", err)
	}
	return out, nil
}

// requestTime reads a stored request time. It is parsed here because a cast in
// SQL would fail the whole read on one bad value, which is unknown instead.
func requestTime(since *string) *time.Time {
	if since == nil {
		return nil
	}
	t, err := time.Parse(time.RFC3339Nano, *since)
	// Year 0 would encode, but no request was made then: it is unknown too.
	if err != nil || t.UTC().Year() == 0 {
		return nil
	}
	return jsonTime(&t)
}

// jsonTime is t in UTC, or nil when it is outside years 0 to 9999, which JSON
// cannot carry.
func jsonTime(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	u := t.UTC()
	if u.Year() < 0 || u.Year() > 9999 {
		return nil
	}
	return &u
}

// compareWait orders request times, longest wait first and unknown ones last.
func compareWait(a, b *time.Time) int {
	switch {
	case a != nil && b != nil:
		return a.Compare(*b)
	case a != nil:
		return -1
	case b != nil:
		return 1
	}
	return 0
}

// flowGroups builds the workflow rows of one read.
type flowGroups struct {
	read   *flowRead
	groups map[flowKey]*FlowWorkflow
	states map[flowKey]map[string]*FlowStateCounts
}

func (g *flowGroups) group(k flowKey) *FlowWorkflow {
	if w := g.groups[k]; w != nil {
		return w
	}
	w := &FlowWorkflow{Name: k.name, Version: k.version, Basis: "observed", States: []FlowStateCounts{}, Edges: []FlowEdge{}}
	g.groups[k], g.states[k] = w, map[string]*FlowStateCounts{}
	d := g.read.defs[k]
	if d != nil {
		w.Initial = d.Initial
	}
	if d != nil && d.parsed != nil {
		w.Basis = "declared"
		for _, name := range d.parsed.States() {
			g.state(k, name).Declared = true
		}
		for _, e := range d.parsed.Edges() {
			w.Edges = append(w.Edges, FlowEdge{From: e[0], To: e[1], Declared: true})
		}
	}
	return w
}

func (g *flowGroups) state(k flowKey, name string) *FlowStateCounts {
	g.group(k)
	if s := g.states[k][name]; s != nil {
		return s
	}
	final := g.read.final.IsFinal(k.name, name)
	if d := g.read.defs[k]; d != nil && d.parsed != nil {
		final = slices.Contains(d.parsed.Final, name)
	}
	s := &FlowStateCounts{Name: name, Final: final}
	g.states[k][name] = s
	return s
}

// observe adds the states and edges the visible tasks of the observed groups
// have been through.
func (g *flowGroups) observe(ctx context.Context) error {
	var names []string
	var versions []int
	for k, w := range g.groups {
		if w.Basis == "observed" {
			names, versions = append(names, k.name), append(versions, k.version)
			if w.Initial != nil {
				g.state(k, *w.Initial)
			}
		}
	}
	if len(names) == 0 {
		return nil
	}
	restrict, teams := taskQueryTeams(g.read.f.Teams)
	rows, err := g.read.tx.Query(ctx, `select distinct t.workflow_name, t.workflow_version, tr.from_state, tr.to_state
		from tasks t join unnest($4::text[], $5::bigint[]) w(n, v) on w.n=t.workflow_name and w.v=t.workflow_version
		join task_transitions tr on tr.realm_id=t.realm_id and tr.repo_key=t.repo_key and tr.task_id=t.task_id
		where t.realm_id=$1 and `+taskQueryVisible, g.read.args[0], restrict, teams, names, versions)
	if err != nil {
		return err
	}
	var k flowKey
	var from, to string
	_, err = pgx.ForEachRow(rows, []any{&k.name, &k.version, &from, &to}, func() error {
		g.state(k, to)
		if from != "" {
			g.state(k, from)
			g.groups[k].Edges = append(g.groups[k].Edges, FlowEdge{From: from, To: to})
		}
		return nil
	})
	return err
}

func (g *flowGroups) list() []FlowWorkflow {
	out := []FlowWorkflow{}
	for k, w := range g.groups {
		for _, s := range g.states[k] {
			w.States = append(w.States, *s)
		}
		slices.SortFunc(w.States, func(a, b FlowStateCounts) int { return cmp.Compare(a.Name, b.Name) })
		slices.SortFunc(w.Edges, func(a, b FlowEdge) int {
			return cmp.Or(cmp.Compare(a.From, b.From), cmp.Compare(a.To, b.To))
		})
		out = append(out, *w)
	}
	slices.SortFunc(out, func(a, b FlowWorkflow) int {
		return cmp.Or(cmp.Compare(a.Name, b.Name), cmp.Compare(a.Version, b.Version))
	})
	return out
}

func (c *FlowCounts) add(status string) {
	c.Open++
	switch status {
	case StatusYours:
		c.Yours++
	case StatusStuck:
		c.Stuck++
	case StatusUnassessed:
		c.Unassessed++
	default:
		c.OnTrack++
	}
}

// earliest keeps the earlier of two times, ignoring unknown ones.
func earliest(a, b *time.Time) *time.Time {
	if a == nil || (b != nil && b.Before(*a)) {
		return b
	}
	return a
}

// ReadFlow classifies the caller's open tasks and totals them, with the
// recently finished ones, from one snapshot.
func (s *Store) ReadFlow(ctx context.Context, realm int64, f FlowReadFilter) (Flow, error) {
	out := Flow{Workflows: []FlowWorkflow{}, People: []FlowPerson{}, Reasons: []FlowReason{}, Yours: []TaskRow{}}
	r, err := s.beginFlow(ctx, realm, f)
	if err != nil {
		return out, err
	}
	defer r.tx.Rollback(ctx)
	out.AsOf = r.now
	if f.Teams != nil && f.Team != "" && !slices.Contains(f.Teams, f.Team) {
		return out, nil
	}
	tasks, err := r.open(ctx)
	if err != nil {
		return out, err
	}

	groups := &flowGroups{read: r, groups: map[flowKey]*FlowWorkflow{}, states: map[flowKey]map[string]*FlowStateCounts{}}
	people := map[string]*FlowPerson{}
	person := func(subject string) *FlowPerson {
		if people[subject] == nil {
			people[subject] = &FlowPerson{Subject: subject}
		}
		return people[subject]
	}
	reasons := map[string]*FlowReason{}
	var yours []flowTask
	oldBefore := r.now.AddDate(0, 0, -FlowOldDays)
	for _, t := range tasks {
		status := t.status(f.Viewer)
		out.Totals.add(status)
		w := groups.group(t.wf)
		groups.state(t.wf, t.state).add(status)
		if w.Initial != nil && t.state == *w.Initial && t.created.Before(oldBefore) {
			w.OldInitial++
		}
		if t.observed != nil {
			expiry := t.observed.Add(workflowcheck.TTL)
			out.NextExpiry = earliest(out.NextExpiry, &expiry)
		}
		for _, d := range t.developers {
			person(d).add(status)
		}
		if t.subject != "" {
			p := person(t.subject)
			p.WaitingFor++
			p.WaitingSince = earliest(p.WaitingSince, t.requested)
		}
		switch status {
		case StatusYours:
			yours = append(yours, t)
		case StatusStuck:
			someone := false
			for _, why := range t.reasons() {
				someone = someone || why.Kind == ReasonHumanAction
				if sum := reasons[why.Key]; sum != nil {
					sum.Count++
					sum.Since = earliest(sum.Since, why.Since)
				} else {
					reasons[why.Key] = &FlowReason{TaskReason: why, Count: 1}
				}
			}
			if someone {
				out.Totals.NeedsSomeone++
			}
		}
	}

	rows, err := r.tx.Query(ctx, flowVisible+`select v.workflow_name, v.workflow_version, v.state, count(*) from scoped v
		where v.final and `+flowEntered+`>=now()-make_interval(days=>$11) group by 1,2,3`,
		append(slices.Clip(r.args), FlowFinishedDays)...)
	if err != nil {
		return out, fmt.Errorf("flow: finished: %w", err)
	}
	var k flowKey
	var state string
	var n int
	if _, err := pgx.ForEachRow(rows, []any{&k.name, &k.version, &state, &n}, func() error {
		groups.state(k, state).Finished += n
		out.Totals.Finished += n
		return nil
	}); err != nil {
		return out, fmt.Errorf("flow: finished: %w", err)
	}
	if err := groups.observe(ctx); err != nil {
		return out, fmt.Errorf("flow: observed: %w", err)
	}
	out.Workflows = groups.list()

	for _, p := range people {
		out.People = append(out.People, *p)
	}
	slices.SortFunc(out.People, func(a, b FlowPerson) int {
		return cmp.Or(cmp.Compare(b.Open, a.Open), cmp.Compare(a.Subject, b.Subject))
	})
	for _, why := range reasons {
		out.Reasons = append(out.Reasons, *why)
	}
	slices.SortFunc(out.Reasons, func(a, b FlowReason) int {
		return cmp.Or(cmp.Compare(b.Count, a.Count), cmp.Compare(a.Key, b.Key))
	})
	if out.Yours, err = r.rows(ctx, yours); err != nil {
		return out, err
	}
	return out, r.tx.Commit(ctx)
}

// rows reads the task rows of the viewer's tasks, longest wait first, capped.
func (r *flowRead) rows(ctx context.Context, tasks []flowTask) ([]TaskRow, error) {
	slices.SortFunc(tasks, func(a, b flowTask) int {
		return cmp.Or(compareWait(a.requested, b.requested), cmp.Compare(a.repo, b.repo), cmp.Compare(a.id, b.id))
	})
	tasks = tasks[:min(len(tasks), flowYoursCap)]
	repos, ids := make([]string, len(tasks)), make([]string, len(tasks))
	for i, t := range tasks {
		repos[i], ids[i] = t.repo, t.id
	}
	rows, err := r.tx.Query(ctx, `select `+taskQueryCols+taskQueryFrom+`
		where t.realm_id=$1 and (t.repo_key,t.task_id) in (select * from unnest($2::text[],$3::text[]))`,
		r.args[0], repos, ids)
	if err != nil {
		return nil, fmt.Errorf("flow: yours: %w", err)
	}
	found, err := taskQueryScan(rows)
	if err != nil {
		return nil, err
	}
	byKey := map[[2]string]TaskRow{}
	for _, row := range found {
		byKey[[2]string{row.RepoKey, row.TaskID}] = row
	}
	out := make([]TaskRow, 0, len(tasks))
	for _, t := range tasks {
		row := byKey[[2]string{t.repo, t.id}]
		row.Status, row.Reasons = StatusYours, t.reasons()
		out = append(out, row)
	}
	return out, nil
}

func finalStatesJSON(fs config.FinalStates) ([]byte, error) {
	defaults := fs.Default
	if defaults == nil {
		defaults = config.DefaultFinalStates
	}
	workflows := fs.Workflows
	if workflows == nil {
		workflows = map[string][]string{}
	}
	return json.Marshal(map[string]any{"d": defaults, "w": workflows})
}
