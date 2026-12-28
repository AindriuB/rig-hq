package postgres_test

import (
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/AindriuB/rig-hq/internal/config"
	"github.com/AindriuB/rig-hq/internal/store/postgres"
	"github.com/AindriuB/rig-hq/internal/store/postgres/pgtest"
)

const flowDef = `{"initial":"planned","final":["merged","dropped"],"transitions":[
 {"from":["planned"],"to":"doing"},{"from":["doing"],"to":"review"},{"from":["doing"],"to":"parked"},
 {"from":["review"],"to":"doing"},{"from":["review"],"to":"merged"},{"from":["*"],"to":"dropped"}]}`

const day = 24 * time.Hour

type flowFix struct {
	t *testing.T
	s *postgres.Store
	n int
}

// flowTask describes one stored task; the zero value is an open kit v1 task in
// "doing", updated just now, with a current agent assessment.
type flowTask struct {
	repo, id, wf, state string
	version             int
	devs                []string
	updated, created    time.Duration // ago
	entered             time.Duration // ago
	noHistory, claim    bool
	skipped             int
	reviewer            string
	reviewAgo           time.Duration
	since               string   // stored request time, verbatim, instead of reviewAgo
	findings            []string // "severity" or "severity:status"
	noCheck, staleEvent bool
	checkAge            time.Duration
	who, action         string
	fail                []string // "to:gate"
	partial             bool
}

func newFlow(t *testing.T) *flowFix {
	x := &flowFix{t: t, s: pgtest.New(t)}
	x.def("kit", 1, flowDef)
	return x
}

func (x *flowFix) def(name string, version int, def string) {
	x.t.Helper()
	if err := x.s.PutWorkflowDefinition(ctx, 1, name, version, []byte(def), time.Now()); err != nil {
		x.t.Fatal(err)
	}
}

func (x *flowFix) exec(sql string, args ...any) {
	x.t.Helper()
	if _, err := x.s.PoolExec(ctx, sql, args...); err != nil {
		x.t.Fatal(err)
	}
}

func (x *flowFix) add(k flowTask) {
	x.t.Helper()
	x.n++
	def := func(p *string, v string) {
		if *p == "" {
			*p = v
		}
	}
	def(&k.repo, "r")
	def(&k.wf, "kit")
	def(&k.state, "doing")
	def(&k.who, "agent")
	def(&k.action, "review")
	if k.version == 0 {
		k.version = 1
	}
	if k.devs == nil {
		k.devs = []string{"dev"}
	}
	now := time.Now()
	task := map[string]any{"id": k.id, "skipped": k.skipped}
	if k.claim {
		task["claim"] = map[string]any{"holder": "h", "since": now.Add(-30 * day)}
	}
	findings, open := []map[string]any{}, 0
	for _, f := range k.findings {
		sev, status, ok := strings.Cut(f, ":")
		if !ok {
			status = "open"
		}
		if status == "open" {
			open++
		}
		findings = append(findings, map[string]any{"severity": sev, "status": status})
	}
	doc := map[string]any{"task": task, "findings": findings, "notes": []any{}}
	if k.reviewer != "" {
		review := map[string]any{"subject": k.reviewer, "since": now.Add(-k.reviewAgo)}
		if k.since != "" {
			review["since"] = k.since
		}
		doc["review"] = review
	}
	raw, _ := json.Marshal(doc)
	x.exec(`insert into tasks (realm_id,repo_key,task_id,state,workflow_name,workflow_version,developers,
		open_findings,last_pos,created,updated,doc) values (1,$1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)`,
		k.repo, k.id, k.state, k.wf, k.version, k.devs, open, x.n, now.Add(-k.created-k.updated), now.Add(-k.updated), raw)
	if !k.noHistory {
		initial := "planned"
		x.move(k.repo, k.id, 1, "", initial, k.entered+time.Minute)
		if k.state != initial {
			x.move(k.repo, k.id, 2, initial, k.state, k.entered)
		}
	}
	if k.noCheck {
		return
	}
	fails := []map[string]string{} // overview.go rejects a null list
	for _, f := range k.fail {
		to, gate, _ := strings.Cut(f, ":")
		fails = append(fails, map[string]string{"to": to, "gate": gate})
	}
	at := now.Add(-k.checkAge)
	obs, _ := json.Marshal(map[string]any{"task": k.id, "state": k.state, "action": k.action, "who": k.who,
		"observedAt": at, "partial": k.partial, "failures": fails})
	pos := x.n
	if k.staleEvent {
		pos = -1
	}
	x.exec(`insert into workflow_checks (realm_id,repo_key,task_id,last_pos,observed_at,observation)
		values (1,$1,$2,$3,$4,$5)`, k.repo, k.id, pos, at, obs)
}

func (x *flowFix) move(repo, id string, seq int, from, to string, ago time.Duration) {
	x.t.Helper()
	x.exec(`insert into task_transitions (realm_id,repo_key,task_id,seq,event_id,at,from_state,to_state,developer)
		values (1,$1,$2,$3,$4,$5,$6,$7,'dev')`, repo, id, seq, fmt.Sprint("e", seq), time.Now().Add(-ago), from, to)
}

// born adds a task whose only history is its creation in state created.
func (x *flowFix) born(k flowTask, created string) {
	x.t.Helper()
	k.noHistory = true
	x.add(k)
	repo := k.repo
	if repo == "" {
		repo = "r"
	}
	x.move(repo, k.id, 1, "", created, 0)
}

// team maps each repo to the team, creating it.
func (x *flowFix) team(team string, repos ...string) {
	x.t.Helper()
	if err := x.s.CreateTeam(ctx, 1, team); err != nil {
		x.t.Fatal(err)
	}
	for _, repo := range repos {
		if err := x.s.MapRepo(ctx, 1, team, repo); err != nil {
			x.t.Fatal(err)
		}
	}
}

func (x *flowFix) flow(f postgres.FlowReadFilter) postgres.Flow {
	x.t.Helper()
	out, err := x.s.ReadFlow(ctx, 1, f)
	if err != nil {
		x.t.Fatal(err)
	}
	return out
}

func (x *flowFix) list(f postgres.TaskFilter) []postgres.TaskRow {
	x.t.Helper()
	if f.Limit == 0 {
		f.Limit = 200
	}
	rows, err := x.s.ListTasks(ctx, 1, f)
	if err != nil {
		x.t.Fatal(err)
	}
	return rows
}

// statuses maps each task to "status reason,reason".
func (x *flowFix) statuses(viewer string) map[string]string {
	x.t.Helper()
	out := map[string]string{}
	for _, r := range x.list(postgres.TaskFilter{WithStatus: true, Viewer: viewer}) {
		keys := []string{}
		for _, why := range r.Reasons {
			keys = append(keys, why.Key)
		}
		out[r.TaskID] = strings.TrimSpace(r.Status + " " + strings.Join(keys, ","))
	}
	return out
}

func (x *flowFix) want(viewer string, want map[string]string) {
	x.t.Helper()
	got := x.statuses(viewer)
	for id, w := range want {
		if got[id] != w {
			x.t.Errorf("%s: got %q want %q", id, got[id], w)
		}
	}
}

func flowGroup(t *testing.T, f postgres.Flow, name string, version int) postgres.FlowWorkflow {
	t.Helper()
	for _, g := range f.Workflows {
		if g.Name == name && g.Version == version {
			return g
		}
	}
	t.Fatalf("no group %s v%d in %+v", name, version, f.Workflows)
	return postgres.FlowWorkflow{}
}

func flowStateOf(t *testing.T, g postgres.FlowWorkflow, name string) postgres.FlowStateCounts {
	t.Helper()
	for _, s := range g.States {
		if s.Name == name {
			return s
		}
	}
	t.Fatalf("no state %s in %+v", name, g.States)
	return postgres.FlowStateCounts{}
}

func TestFlowStatusRulesAndPrecedence(t *testing.T) {
	x := newFlow(t)
	x.add(flowTask{id: "ok"})
	x.add(flowTask{id: "none", noCheck: true})
	x.add(flowTask{id: "wait", reviewer: "ann", reviewAgo: time.Hour, noCheck: true})
	x.add(flowTask{id: "human", who: "human", action: "merge"})
	x.add(flowTask{id: "limit", fail: []string{"review:budget", "parked:counterBelow"}})
	x.add(flowTask{id: "find", findings: []string{"P1"}})
	x.add(flowTask{id: "idle", updated: 6 * day, entered: 7 * day, noCheck: true})
	x.want("bob", map[string]string{
		"ok": "on_track", "none": "unassessed", "wait": "stuck waiting_on:ann",
		"human": "stuck human_action:merge", "limit": "stuck limit_reached",
		"find": "stuck blocking_findings", "idle": "stuck inactive",
	})
	x.want("ann", map[string]string{"wait": "yours waiting_on:ann"})
	got := x.flow(postgres.FlowReadFilter{Viewer: "ann"})
	want := postgres.FlowTotals{FlowCounts: postgres.FlowCounts{Open: 7, Yours: 1, Stuck: 4, OnTrack: 1, Unassessed: 1}, NeedsSomeone: 1}
	if got.Totals != want {
		t.Fatalf("totals %+v", got.Totals)
	}
	if len(got.Yours) != 1 || got.Yours[0].TaskID != "wait" || got.Yours[0].Status != "yours" || got.Yours[0].Reasons[0].SinceBasis != "requested" {
		t.Fatalf("yours %+v", got.Yours)
	}
	texts := map[string]string{}
	for _, r := range got.Reasons {
		texts[r.Key] = r.Kind + "|" + r.Text + "|" + r.SinceBasis
	}
	wantTexts := map[string]string{
		"human_action:merge": "human_action|merge|state_entered",
		"limit_reached":      "limit_reached|Retry limit reached|state_entered",
		"blocking_findings":  "blocking_findings|Open blocking findings|state_entered",
		"inactive":           "inactive|No activity for 5 days|last_activity",
	}
	if !reflect.DeepEqual(texts, wantTexts) {
		t.Fatalf("reasons %v", texts)
	}
	for _, r := range got.Reasons { // idle was updated 6 days ago and entered its state 7 days ago
		if r.Key == "inactive" && (r.Since == nil || time.Since(*r.Since) < 6*day || time.Since(*r.Since) > 6*day+time.Hour) {
			t.Fatalf("inactive since %v", r.Since)
		}
	}
	if got.NextExpiry == nil || got.NextExpiry.Sub(got.AsOf) > 90*time.Second || got.NextExpiry.Before(got.AsOf) {
		t.Fatalf("nextExpiry %v at %v", got.NextExpiry, got.AsOf)
	}
	// The viewer's own task is yours even with another reason.
	x.add(flowTask{id: "both", reviewer: "ann", findings: []string{"P1"}})
	x.want("ann", map[string]string{"both": "yours waiting_on:ann,blocking_findings"})
	x.want("bob", map[string]string{"both": "stuck waiting_on:ann,blocking_findings"})
}

func TestFlowExpiredSupersededAndSkippedAreUnassessed(t *testing.T) {
	x := newFlow(t)
	x.add(flowTask{id: "expired", checkAge: 91 * time.Second, who: "human"})
	x.add(flowTask{id: "superseded", staleEvent: true, who: "human"})
	x.add(flowTask{id: "skipped", skipped: 1, who: "human"})
	x.want("", map[string]string{"expired": "unassessed", "superseded": "unassessed", "skipped": "unassessed"})
	if f := x.flow(postgres.FlowReadFilter{}); f.Totals.Unassessed != 3 || f.Totals.OnTrack != 0 || f.NextExpiry != nil {
		t.Fatalf("%+v %v", f.Totals, f.NextExpiry)
	}
}

func TestFlowInactiveSkipsOnlyTheInitialState(t *testing.T) {
	x := newFlow(t)
	old := flowTask{updated: 6 * day, entered: 6 * day}
	add := func(id string, f func(*flowTask)) {
		k := old
		k.id, k.state = id, "planned"
		f(&k)
		x.add(k)
	}
	add("backlog", func(k *flowTask) {})
	add("started", func(k *flowTask) { k.state = "doing" })
	add("waiting", func(k *flowTask) { k.reviewer = "ann" })
	add("limited", func(k *flowTask) { k.fail = []string{"doing:budget"} })
	add("finding", func(k *flowTask) { k.findings = []string{"P2"} })
	x.want("", map[string]string{
		"backlog": "on_track", "started": "stuck inactive", "waiting": "stuck waiting_on:ann",
		"limited": "stuck limit_reached", "finding": "stuck blocking_findings",
	})
}

func TestFlowNextExpiryIsTheEarliest(t *testing.T) {
	x := newFlow(t)
	x.add(flowTask{id: "a", checkAge: 10 * time.Second})
	x.add(flowTask{id: "b", checkAge: 60 * time.Second})
	x.add(flowTask{id: "c", checkAge: 30 * time.Second})
	f := x.flow(postgres.FlowReadFilter{})
	if f.NextExpiry == nil || f.NextExpiry.Sub(f.AsOf) > 31*time.Second {
		t.Fatalf("nextExpiry %v at %v", f.NextExpiry, f.AsOf)
	}
}

func TestFlowOldInitialNeeds28Days(t *testing.T) {
	x := newFlow(t)
	for _, wf := range []string{"kit", "free"} {
		x.add(flowTask{id: wf + "-old", wf: wf, state: "planned", created: 29 * day})
		x.add(flowTask{id: wf + "-recent", wf: wf, state: "planned", created: 27 * day})
		x.add(flowTask{id: wf + "-moved", wf: wf, state: "doing", created: 29 * day})
	}
	f := x.flow(postgres.FlowReadFilter{})
	for _, wf := range []string{"kit", "free"} {
		if g := flowGroup(t, f, wf, 1); g.OldInitial != 1 {
			t.Fatalf("%s %+v", wf, g)
		}
	}
}

func TestFlowObservedInitialIsTheMostCommonCreatedState(t *testing.T) {
	x := newFlow(t)
	for i, created := range []string{"zeta", "alpha", "zeta"} {
		x.born(flowTask{id: fmt.Sprint("common", i), wf: "common"}, created)
	}
	for i, created := range []string{"beta", "alpha"} {
		x.born(flowTask{id: fmt.Sprint("tie", i), wf: "tie"}, created)
	}
	f := x.flow(postgres.FlowReadFilter{})
	for wf, want := range map[string]string{"common": "zeta", "tie": "alpha"} {
		if g := flowGroup(t, f, wf, 1); g.Initial == nil || *g.Initial != want {
			t.Fatalf("%s initial %v want %s", wf, g.Initial, want)
		}
	}
}

func TestFlowYoursIsLongestWaitFirstAndCapped(t *testing.T) {
	x := newFlow(t)
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	add := func(repo, id string, since time.Time) {
		x.add(flowTask{repo: repo, id: id, reviewer: "ann", since: since.Format(time.RFC3339), noHistory: true, noCheck: true})
	}
	// Three equal waits, the longest, fall back to repo then id.
	add("b", "a", base.Add(-500*time.Minute))
	add("a", "z", base.Add(-500*time.Minute))
	add("a", "y", base.Add(-500*time.Minute))
	want := []string{"a/y", "a/z", "b/a"}
	for i := range 198 {
		add("r", fmt.Sprintf("t%03d", i), base.Add(-time.Duration(i)*time.Minute))
	}
	for i := 197; i > 0; i-- { // t000, the shortest wait, is over the cap
		want = append(want, fmt.Sprintf("r/t%03d", i))
	}
	f := x.flow(postgres.FlowReadFilter{Viewer: "ann"})
	var got []string
	for _, r := range f.Yours {
		got = append(got, r.RepoKey+"/"+r.TaskID)
	}
	if f.Totals.Yours != 201 || !slices.Equal(got, want) {
		t.Fatalf("yours %d, rows %d: %v", f.Totals.Yours, len(got), got)
	}
}

func TestFlowRepoAndDeveloperFilters(t *testing.T) {
	x := newFlow(t)
	x.add(flowTask{repo: "r1", id: "a", devs: []string{"ann"}})
	x.add(flowTask{repo: "r2", id: "b", devs: []string{"bob"}})
	x.add(flowTask{repo: "r3", id: "c", devs: []string{"cat"}})
	for _, c := range []struct {
		repos, devs, want []string
	}{
		{repos: []string{"r2"}, want: []string{"b"}},
		{repos: []string{"r1", "r2"}, want: []string{"a", "b"}},
		{devs: []string{"bob"}, want: []string{"b"}},
		{devs: []string{"ann", "cat"}, want: []string{"a", "c"}},
	} {
		if n := x.flow(postgres.FlowReadFilter{Repos: c.repos, Developers: c.devs}).Totals.Open; n != len(c.want) {
			t.Errorf("flow %v %v: open %d", c.repos, c.devs, n)
		}
		for _, with := range []bool{false, true} {
			got := tqIDs(x.list(postgres.TaskFilter{Repos: c.repos, Developers: c.devs, WithStatus: with}))
			slices.Sort(got)
			if !slices.Equal(got, c.want) {
				t.Errorf("list %v %v with_status=%v: %v", c.repos, c.devs, with, got)
			}
		}
	}
}

func TestFlowVersionsUseTheirOwnDefinition(t *testing.T) {
	x := newFlow(t)
	x.def("kit", 2, `{"initial":"doing","final":["review"],"transitions":[{"from":["doing"],"to":"review"}]}`)
	x.add(flowTask{id: "v1", state: "review"})
	x.add(flowTask{id: "v2", state: "review", version: 2})
	x.add(flowTask{id: "stray", state: "odd"})
	f := x.flow(postgres.FlowReadFilter{})
	one, two := flowGroup(t, f, "kit", 1), flowGroup(t, f, "kit", 2)
	if s := flowStateOf(t, one, "review"); s.Final || s.Open != 1 || s.Finished != 0 || *one.Initial != "planned" || one.Basis != "declared" {
		t.Fatalf("v1 %+v", one)
	}
	if s := flowStateOf(t, two, "review"); !s.Final || s.Open != 0 || s.Finished != 1 || *two.Initial != "doing" {
		t.Fatalf("v2 %+v", two)
	}
	if !flowStateOf(t, one, "review").Declared || flowStateOf(t, one, "odd").Declared {
		t.Fatalf("declared %+v", one.States)
	}
	if !slices.Contains(one.Edges, postgres.FlowEdge{From: "*", To: "dropped", Declared: true}) || len(two.Edges) != 1 {
		t.Fatalf("edges %+v %+v", one.Edges, two.Edges)
	}
}

func TestFlowFinalStatesComeFromTheDefinition(t *testing.T) {
	x := newFlow(t)
	// Stored before the definition, as a task projected earlier would be.
	x.add(flowTask{id: "closed", wf: "late", state: "shipped"})
	x.add(flowTask{id: "kept", wf: "late", state: "merged"})
	x.def("late", 1, `{"initial":"planned","final":["shipped"],"transitions":[{"from":["planned"],"to":"merged"},{"from":["merged"],"to":"shipped"}]}`)
	x.want("", map[string]string{"closed": "", "kept": "on_track"})
	f := x.flow(postgres.FlowReadFilter{FinalStates: config.FinalStates{Default: []string{"merged"}}})
	if f.Totals.Open != 1 || f.Totals.Finished != 1 {
		t.Fatalf("totals %+v", f.Totals)
	}
	if rows := x.list(postgres.TaskFilter{Statuses: []string{"on_track", "stuck", "unassessed", "yours"}}); !slices.Equal(tqIDs(rows), []string{"kept"}) {
		t.Fatalf("open %v", tqIDs(rows))
	}
}

func TestFlowFinishedWithinSevenDays(t *testing.T) {
	x := newFlow(t)
	x.add(flowTask{id: "recent", state: "merged", entered: 6 * day, updated: 6 * day})
	x.add(flowTask{id: "old", state: "merged", entered: 8 * day}) // updated now: a later note
	f := x.flow(postgres.FlowReadFilter{})
	if f.Totals.Finished != 1 || f.Totals.Open != 0 || flowStateOf(t, flowGroup(t, f, "kit", 1), "merged").Finished != 1 {
		t.Fatalf("%+v", f)
	}
}

func TestFlowObservedGroup(t *testing.T) {
	x := newFlow(t)
	x.exec(`insert into workflow_definitions values (1,'broken',1,'not json',now())`)
	for _, wf := range []string{"free", "broken"} {
		x.add(flowTask{id: wf + "-a", wf: wf, state: "doing"})
		x.add(flowTask{id: wf + "-b", wf: wf, state: "planned", created: 29 * day})
		x.add(flowTask{id: wf + "-legacy", wf: wf, state: "odd", noHistory: true})
		x.add(flowTask{id: wf + "-done", wf: wf, state: "done"})
	}
	f := x.flow(postgres.FlowReadFilter{FinalStates: config.FinalStates{Default: []string{"done"}}})
	for _, wf := range []string{"free", "broken"} {
		g := flowGroup(t, f, wf, 1)
		var names []string
		open := 0
		for _, s := range g.States {
			names = append(names, s.Name)
			open += s.Open
			if s.Declared || s.Final != (s.Name == "done") {
				t.Fatalf("%s state %+v", wf, s)
			}
		}
		if g.Basis != "observed" || g.Initial == nil || *g.Initial != "planned" || g.OldInitial != 1 || open != 3 ||
			!slices.Equal(names, []string{"doing", "done", "odd", "planned"}) {
			t.Fatalf("%s: %+v", wf, g)
		}
		want := []postgres.FlowEdge{{From: "planned", To: "doing"}, {From: "planned", To: "done"}}
		if !reflect.DeepEqual(g.Edges, want) {
			t.Fatalf("%s edges %+v", wf, g.Edges)
		}
	}
	x.add(flowTask{id: "nohist", wf: "bare", noHistory: true})
	g := flowGroup(t, x.flow(postgres.FlowReadFilter{}), "bare", 1)
	if g.Initial != nil || g.OldInitial != 0 || len(g.States) != 1 || len(g.Edges) != 0 {
		t.Fatalf("bare %+v", g)
	}
}

func TestFlowOrdersWorkflowsAndEdges(t *testing.T) {
	x := newFlow(t)
	x.add(flowTask{id: "k"})
	x.add(flowTask{id: "f2", wf: "free", version: 2})
	x.add(flowTask{id: "f1", wf: "free"})
	f := x.flow(postgres.FlowReadFilter{})
	var order []string
	for _, g := range f.Workflows {
		order = append(order, fmt.Sprint(g.Name, " v", g.Version))
	}
	if !slices.Equal(order, []string{"free v1", "free v2", "kit v1"}) {
		t.Fatalf("workflows %v", order)
	}
	var edges []string
	for _, e := range flowGroup(t, f, "kit", 1).Edges {
		edges = append(edges, e.From+">"+e.To)
	}
	want := []string{"*>dropped", "doing>parked", "doing>review", "planned>doing", "review>doing", "review>merged"}
	if !slices.Equal(edges, want) {
		t.Fatalf("edges %v", edges)
	}
}

// Workflows with no definition take their final states from the setting.
func TestFlowConfiguredFinalStates(t *testing.T) {
	x := newFlow(t)
	states := []string{"closed", "done", "shipped"}
	for _, wf := range []string{"free", "other"} {
		for _, state := range states {
			x.add(flowTask{id: wf + "-" + state, wf: wf, state: state})
		}
	}
	for name, c := range map[string]struct {
		setting config.FinalStates
		final   map[string]string // workflow to its one final state
	}{
		"default": {config.FinalStates{Default: []string{"closed"}},
			map[string]string{"free": "closed", "other": "closed"}},
		"per workflow": {config.FinalStates{Default: []string{"closed"}, Workflows: map[string][]string{"free": {"shipped"}}},
			map[string]string{"free": "shipped", "other": "closed"}},
	} {
		f := x.flow(postgres.FlowReadFilter{FinalStates: c.setting})
		if f.Totals.Open != 4 || f.Totals.Finished != 2 {
			t.Errorf("%s totals %+v", name, f.Totals)
		}
		var open []string
		for _, wf := range []string{"free", "other"} {
			g := flowGroup(t, f, wf, 1)
			for _, state := range states {
				final, n := state == c.final[wf], 1
				if final {
					n = 0
				} else {
					open = append(open, wf+"-"+state)
				}
				if s := flowStateOf(t, g, state); s.Final != final || s.Open != n || s.Finished != 1-n {
					t.Errorf("%s %s %+v", name, wf, s)
				}
			}
		}
		got := tqIDs(x.list(postgres.TaskFilter{FinalStates: c.setting, Statuses: []string{"on_track"}}))
		slices.Sort(got)
		if !slices.Equal(got, open) {
			t.Errorf("%s list %v want %v", name, got, open)
		}
	}
}

func flowMixed(t *testing.T) *flowFix {
	x := newFlow(t)
	x.add(flowTask{id: "ok", devs: []string{"ann", "bob"}})
	x.add(flowTask{id: "none", devs: []string{"bob"}, noCheck: true})
	x.add(flowTask{id: "w1", devs: []string{"ann"}, reviewer: "ann", reviewAgo: 2 * time.Hour})
	// cat's longest wait is first by id and by insertion.
	x.add(flowTask{id: "w2", devs: []string{"bob"}, reviewer: "cat", reviewAgo: 3 * time.Hour})
	x.add(flowTask{id: "w3", devs: []string{"ann"}, reviewer: "cat", reviewAgo: time.Hour, updated: 6 * day})
	x.add(flowTask{id: "h1", state: "review", who: "human", action: "merge", findings: []string{"blocking"}})
	x.add(flowTask{id: "h2", state: "review", who: "human", action: "merge", updated: 9 * day})
	x.add(flowTask{id: "h3", wf: "free", who: "human", action: "sign off", entered: 2 * day})
	x.add(flowTask{id: "fin", state: "merged", devs: []string{"ann"}})
	return x
}

func TestFlowAgreesWithListFilters(t *testing.T) {
	x := flowMixed(t)
	f := x.flow(postgres.FlowReadFilter{Viewer: "ann"})
	sum := func(c postgres.FlowCounts) int { return c.Yours + c.Stuck + c.OnTrack + c.Unassessed }
	// h1 and h2 have a later reason after human_action.
	if f.Totals.Open != 8 || sum(f.Totals.FlowCounts) != 8 || f.Totals.NeedsSomeone != 3 {
		t.Fatalf("totals %+v", f.Totals)
	}
	for _, g := range f.Workflows {
		for _, s := range g.States {
			if s.Open != sum(s.FlowCounts) {
				t.Fatalf("state %+v", s)
			}
		}
	}
	for status, n := range map[string]int{"yours": f.Totals.Yours, "stuck": f.Totals.Stuck, "on_track": f.Totals.OnTrack, "unassessed": f.Totals.Unassessed} {
		if got := x.list(postgres.TaskFilter{Viewer: "ann", Statuses: []string{status}}); len(got) != n {
			t.Fatalf("%s: %v want %d", status, tqIDs(got), n)
		}
	}
	for _, r := range f.Reasons {
		got := x.list(postgres.TaskFilter{Viewer: "ann", Statuses: []string{"stuck"}, Reasons: []string{r.Key}})
		if len(got) != r.Count {
			t.Fatalf("%s: %v want %d", r.Key, tqIDs(got), r.Count)
		}
	}
	var order []string
	for _, r := range f.Reasons {
		order = append(order, fmt.Sprint(r.Key, " ", r.Count))
	}
	if !slices.Equal(order, []string{"human_action:merge 2", "inactive 2", "waiting_on:cat 2", "blocking_findings 1", "human_action:sign off 1"}) {
		t.Fatalf("order %v", order)
	}
	// A bare kind selects every key of it, whatever the status.
	if got := x.list(postgres.TaskFilter{Viewer: "ann", Reasons: []string{"waiting_on"}}); len(got) != 3 {
		t.Fatalf("kind %v", tqIDs(got))
	}
	people := map[string]postgres.FlowPerson{}
	for _, p := range f.People {
		people[p.Subject] = p
		if got := x.list(postgres.TaskFilter{WaitingOn: []string{p.Subject}}); len(got) != p.WaitingFor {
			t.Fatalf("%s waiting %v want %d", p.Subject, tqIDs(got), p.WaitingFor)
		}
		got := x.list(postgres.TaskFilter{Developers: []string{p.Subject}, Viewer: "ann",
			Statuses: []string{"yours", "stuck", "on_track", "unassessed"}})
		if len(got) != p.Open || p.Open != sum(p.FlowCounts) {
			t.Fatalf("%s open %v %+v", p.Subject, tqIDs(got), p)
		}
	}
	cat := people["cat"]
	if cat.Open != 0 || cat.WaitingFor != 2 || cat.WaitingSince == nil || time.Since(*cat.WaitingSince) < 2*time.Hour {
		t.Fatalf("cat %+v", cat)
	}
	var subjects []string
	for _, p := range f.People {
		subjects = append(subjects, p.Subject)
	}
	if !slices.Equal(subjects, []string{"ann", "bob", "dev", "cat"}) {
		t.Fatalf("order %v", subjects)
	}
	// The five filters narrow both reads alike.
	for _, c := range []struct {
		flow postgres.FlowReadFilter
		list postgres.TaskFilter
	}{
		{postgres.FlowReadFilter{Workflow: "free v1"}, postgres.TaskFilter{Workflow: "free v1"}},
		{postgres.FlowReadFilter{States: []string{"review"}}, postgres.TaskFilter{States: []string{"review"}}},
		{postgres.FlowReadFilter{Developers: []string{"bob", "nobody"}}, postgres.TaskFilter{Developers: []string{"bob", "nobody"}}},
		{postgres.FlowReadFilter{Repos: []string{"other"}}, postgres.TaskFilter{Repos: []string{"other"}}},
	} {
		c.list.Statuses = []string{"yours", "stuck", "on_track", "unassessed"}
		if n, got := x.flow(c.flow).Totals.Open, x.list(c.list); n != len(got) {
			t.Fatalf("%+v: %d vs %v", c.flow, n, tqIDs(got))
		}
	}
}

func TestFlowListWithStatus(t *testing.T) {
	x := flowMixed(t)
	for _, r := range x.list(postgres.TaskFilter{WithStatus: true}) {
		if r.Reasons == nil || (r.TaskID == "fin") != (r.Status == "") || (r.TaskID == "fin" && len(r.Reasons) != 0) {
			t.Fatalf("%+v", r)
		}
	}
	for _, f := range []postgres.TaskFilter{{}, {Workflow: "kit v1"}} {
		for _, r := range x.list(f) {
			if r.Status != "" || r.Reasons != nil {
				t.Fatalf("unrequested %+v", r)
			}
		}
	}
	if got := x.list(postgres.TaskFilter{Workflow: "kit v1"}); len(got) != 8 {
		t.Fatalf("workflow keeps finished tasks: %v", tqIDs(got))
	}
}

func TestFlowUnknownStateEntryHasNullSince(t *testing.T) {
	x := newFlow(t)
	x.add(flowTask{id: "unknown", who: "human", action: "merge", noHistory: true})
	f := x.flow(postgres.FlowReadFilter{})
	if len(f.Reasons) != 1 || f.Reasons[0].Since != nil {
		t.Fatalf("%+v", f.Reasons)
	}
	x.add(flowTask{id: "known", who: "human", action: "merge", entered: 3 * day})
	x.add(flowTask{id: "newer", who: "human", action: "merge", entered: day})
	x.add(flowTask{id: "over", state: "merged", who: "human", findings: []string{"P1"}})
	f = x.flow(postgres.FlowReadFilter{})
	if len(f.Reasons) != 1 || f.Reasons[0].Count != 3 || f.Reasons[0].Since == nil || time.Since(*f.Reasons[0].Since) < 2*day {
		t.Fatalf("earliest known %+v", f.Reasons)
	}
	for _, r := range x.list(postgres.TaskFilter{WithStatus: true}) {
		if r.TaskID == "over" && (r.Status != "" || len(r.Reasons) != 0) {
			t.Fatalf("finished %+v", r)
		}
	}
}

func TestFlowTeamVisibility(t *testing.T) {
	x := newFlow(t)
	for _, team := range []string{"a", "b"} {
		if err := x.s.CreateTeam(ctx, 1, team); err != nil {
			t.Fatal(err)
		}
		if err := x.s.MapRepo(ctx, 1, team, "r-"+team); err != nil {
			t.Fatal(err)
		}
	}
	x.add(flowTask{id: "mine", repo: "r-a", devs: []string{"ann"}})
	x.add(flowTask{id: "mine-free", repo: "r-a", wf: "free", devs: []string{"ann"}})
	x.add(flowTask{id: "theirs", repo: "r-b", devs: []string{"zed"}, reviewer: "viewer", findings: []string{"P1"}})
	x.add(flowTask{id: "theirs-free", repo: "r-b", wf: "free", state: "secret", devs: []string{"zed"}, who: "human"})
	x.add(flowTask{id: "theirs-done", repo: "r-b", state: "merged"})
	f := x.flow(postgres.FlowReadFilter{Teams: []string{"a"}, Viewer: "viewer"})
	if f.Totals.Open != 2 || f.Totals.Finished != 0 || len(f.Yours) != 0 || len(f.Reasons) != 0 ||
		len(f.People) != 1 || f.People[0].Subject != "ann" {
		t.Fatalf("%+v", f)
	}
	for _, e := range flowGroup(t, f, "free", 1).Edges {
		if e.To == "secret" {
			t.Fatalf("edge %+v", e)
		}
	}
	for _, filter := range []postgres.FlowReadFilter{{Teams: []string{"a"}, Team: "b"}, {Teams: []string{}}} {
		if got := x.flow(filter); got.Totals.Open != 0 || len(got.Workflows) != 0 {
			t.Fatalf("%+v: %+v", filter, got)
		}
	}
	if got := x.flow(postgres.FlowReadFilter{Team: "b"}); got.Totals.Open != 2 || got.Totals.Finished != 1 {
		t.Fatalf("team b %+v", got.Totals)
	}
	if got := x.list(postgres.TaskFilter{Teams: []string{"a"}, Viewer: "viewer", Statuses: []string{"yours", "stuck"}}); len(got) != 0 {
		t.Fatalf("list %v", tqIDs(got))
	}
}

// A repo two teams share passes the caller's scope under either team's name.
func TestFlowRefusesATeamOutsideTheScope(t *testing.T) {
	x := newFlow(t)
	x.team("a", "r")
	x.team("b", "r")
	x.add(flowTask{id: "shared"})
	if got := x.flow(postgres.FlowReadFilter{Teams: []string{"a"}, Team: "b"}); got.Totals.Open != 0 || len(got.Workflows) != 0 {
		t.Fatalf("%+v", got)
	}
}

func TestFlowObservedInitialIgnoresHiddenTasks(t *testing.T) {
	x := newFlow(t)
	x.team("a", "r-a")
	x.team("b", "r-b")
	x.born(flowTask{repo: "r-a", id: "mine", wf: "free", state: "planned", who: "human"}, "planned")
	for _, id := range []string{"theirs1", "theirs2"} {
		x.born(flowTask{repo: "r-b", id: id, wf: "free", state: "secret"}, "secret")
	}
	f := x.flow(postgres.FlowReadFilter{Teams: []string{"a"}})
	if g := flowGroup(t, f, "free", 1); g.Initial == nil || *g.Initial != "planned" || f.Totals.OnTrack != 1 {
		t.Fatalf("%+v %+v", f.Totals, g)
	}
}

func TestFlowStatusPagingReturnsEveryMatchOnce(t *testing.T) {
	x := newFlow(t)
	var want []string
	for i := range 11 {
		id := fmt.Sprintf("t%02d", i)
		x.add(flowTask{id: id, updated: time.Duration(i/3) * time.Hour, noCheck: i%2 == 0})
		if i%2 == 0 {
			want = append(want, id)
		}
	}
	var got []string
	f := postgres.TaskFilter{Statuses: []string{"unassessed"}, Limit: 2}
	for range 10 {
		rows := x.list(f)
		got = append(got, tqIDs(rows)...)
		if len(rows) < f.Limit {
			break
		}
		last := rows[len(rows)-1]
		f.After = &postgres.TaskCursor{Updated: last.Updated, Repo: last.RepoKey, ID: last.TaskID}
	}
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Fatalf("got %v want %v", got, want)
	}
}

func TestFlowRemainingWorkIsOnTrack(t *testing.T) {
	x := newFlow(t)
	x.add(flowTask{id: "eval", fail: []string{"review:evals"}})
	x.add(flowTask{id: "depends", fail: []string{"review:dependsIn", "parked:dependsIn"}})
	x.add(flowTask{id: "partial", partial: true})
	x.want("", map[string]string{"eval": "on_track", "depends": "on_track", "partial": "on_track"})
}

func TestFlowLimitReachedNeedsEveryDeclaredMove(t *testing.T) {
	x := newFlow(t)
	x.add(flowTask{id: "all", fail: []string{"review:counterBelow", "parked:budget"}}) // "*" to dropped stays open
	x.add(flowTask{id: "one", fail: []string{"review:counterBelow"}})
	x.add(flowTask{id: "other-gate", fail: []string{"review:counterBelow", "parked:evals"}})
	x.add(flowTask{id: "undeclared", wf: "free", fail: []string{"review:budget"}})
	x.add(flowTask{id: "no-moves", state: "parked", fail: []string{"dropped:budget"}})
	x.want("", map[string]string{
		"all": "stuck limit_reached", "one": "on_track", "other-gate": "on_track",
		"undeclared": "stuck limit_reached", "no-moves": "on_track",
	})
	// A move from a state to itself is not a way out of it.
	x.def("loop", 1, `{"initial":"planned","final":["merged"],"transitions":[
	 {"from":["planned"],"to":"doing"},{"from":["doing"],"to":"doing"},{"from":["doing"],"to":"merged"}]}`)
	x.add(flowTask{id: "self", wf: "loop", fail: []string{"merged:budget"}})
	x.want("", map[string]string{"self": "stuck limit_reached"})
}

func TestFlowHumanAction(t *testing.T) {
	x := newFlow(t)
	h := func(id string, f func(*flowTask)) {
		k := flowTask{id: id, who: "human", action: "merge"}
		f(&k)
		x.add(k)
	}
	h("free", func(k *flowTask) {})
	h("claimed", func(k *flowTask) { k.claim = true })
	h("review", func(k *flowTask) { k.reviewer = "ann" })
	h("backlog", func(k *flowTask) { k.state = "planned" })
	x.want("", map[string]string{
		"free": "stuck human_action:merge", "claimed": "on_track",
		"review": "stuck waiting_on:ann", "backlog": "on_track",
	})
	// Releasing the claim removes it from the folded task.
	x.exec(`update tasks set doc=convert_to('{"task":{}}','UTF8') where task_id='claimed'`)
	x.want("", map[string]string{"claimed": "stuck human_action:merge"})
}

func TestFlowBlockingFindings(t *testing.T) {
	x := newFlow(t)
	for _, sev := range []string{"blocking", "P1", "P2"} {
		x.add(flowTask{id: sev, findings: []string{sev}})
		x.add(flowTask{id: sev + "-bare", findings: []string{sev}, noCheck: true})
	}
	x.add(flowTask{id: "p3", findings: []string{"P3"}})
	x.add(flowTask{id: "resolved", findings: []string{"P1:fixed", "P3"}})
	x.exec(`update tasks set doc=convert_to(replace(convert_from(doc,'UTF8'),'"notes":[]','"notes":["\u0000"]'),'UTF8') where task_id='P1'`)
	want := map[string]string{"p3": "on_track", "resolved": "on_track"}
	for _, id := range []string{"blocking", "blocking-bare", "P1", "P1-bare", "P2", "P2-bare"} {
		want[id] = "stuck blocking_findings"
	}
	x.want("", want)
	for _, r := range x.list(postgres.TaskFilter{}) {
		if r.TaskID == "blocking" && r.OpenBlocking != 0 {
			t.Fatalf("open_blocking %d", r.OpenBlocking)
		}
	}
	o, err := x.s.ReadOverview(ctx, 1, postgres.OverviewFilter{Queue: "all", Limit: 10})
	if err != nil || len(o.Groups) != 1 || o.Groups[0].Blocking != 0 {
		t.Fatal(err, o.Groups)
	}
}

func TestFlowPerformance(t *testing.T) {
	x := newFlow(t)
	for _, name := range []string{"w1", "w2"} {
		x.def(name, 1, flowDef)
	}
	// 5,000 open then 20,000 finished tasks over kit, w1, w2 (declared) and
	// free (observed), with about 8 KB of text that does not compress.
	x.exec(`insert into tasks (realm_id,repo_key,task_id,state,workflow_name,workflow_version,developers,
			open_findings,last_pos,created,updated,doc)
		select 1,'r'||(n%10),'t'||n,
		case when n>5000 then 'merged' else (array['planned','doing','review'])[1+n%3] end,
		(array['kit','w1','w2','free'])[1+n%4],1,array['dev'||(n%20)],
		case when n%5=0 then 1 else 0 end,n,now()-interval '40 days',now()-(n%10)*interval '1 day',
		convert_to(jsonb_build_object(
			'task',jsonb_build_object('id','t'||n,'claim',case when n%3=0 then jsonb_build_object('holder','h') end),
			'findings',case when n%5=0 then jsonb_build_array(jsonb_build_object('severity','P'||(1+n%3),'status','open')) else '[]' end,
			'review',case when n%11=0 then jsonb_build_object('subject','dev'||(n%7),'since',now()) end,
			'notes',(select jsonb_agg(md5(n::text||':'||i)) from generate_series(1,230) i))::text,'UTF8')
		from generate_series(1,25000) n`)
	x.exec(`insert into task_transitions (realm_id,repo_key,task_id,seq,event_id,at,from_state,to_state,developer)
		select 1,t.repo_key,t.task_id,s,'e'||s,now()-(6-s)*interval '1 hour'-(t.last_pos%30)*interval '1 day',
		case when s=1 then '' else 'doing' end,case when s=1 then 'planned' when s=6 then t.state else 'doing' end,'dev'
		from tasks t, generate_series(1,6) s`)
	x.exec(`insert into workflow_checks (realm_id,repo_key,task_id,last_pos,observed_at,observation)
		select 1,repo_key,task_id,last_pos,now()+interval '10 minutes',jsonb_build_object('task',task_id,'state',state,
		'action','merge','who',case when last_pos%4=0 then 'human' else 'agent' end,
		'failures',jsonb_build_array(jsonb_build_object('to','review','gate','budget'),
			jsonb_build_object('to','parked','gate',case when last_pos%2=0 then 'budget' else 'evals' end)))
		from tasks where last_pos<=5000`)
	x.exec(`analyze`)

	median := func(name string, read func()) {
		var took []time.Duration
		for range 3 {
			start := time.Now()
			read()
			took = append(took, time.Since(start))
		}
		slices.Sort(took)
		t.Logf("%s: %v", name, took)
		if took[1] >= 2*time.Second {
			t.Errorf("%s median %v", name, took[1])
		}
	}
	median("ReadFlow", func() {
		f := x.flow(postgres.FlowReadFilter{Viewer: "dev1"})
		if f.Totals.Open != 5000 || f.Totals.Unassessed != 0 || f.Totals.Finished == 0 || len(f.Yours) == 0 || len(f.Reasons) == 0 {
			t.Fatalf("%+v", f.Totals)
		}
	})
	median("stuck page", func() {
		if rows := x.list(postgres.TaskFilter{Viewer: "dev1", Statuses: []string{"stuck"}, WithStatus: true, Limit: 51}); len(rows) != 51 {
			t.Fatal(len(rows))
		}
	})
}

// A client shows the first reason, so the order is the contract's table order.
func TestFlowReasonsFollowTheTableOrder(t *testing.T) {
	x := newFlow(t)
	k := flowTask{updated: 6 * day, entered: 6 * day, findings: []string{"P1"}, fail: []string{"review:budget", "parked:budget"}}
	k.id, k.reviewer = "waiting", "ann"
	x.add(k)
	k.id, k.reviewer, k.who, k.action = "human", "", "human", "merge"
	x.add(k)
	x.want("", map[string]string{
		"waiting": "stuck waiting_on:ann,limit_reached,blocking_findings,inactive",
		"human":   "stuck human_action:merge,limit_reached,blocking_findings,inactive",
	})
}

// Ingest does not bound an event's time, so a stored one may not cast in Postgres.
func TestFlowUnreadableRequestTimeIsUnknown(t *testing.T) {
	x := newFlow(t)
	x.add(flowTask{id: "fine", reviewer: "ann", reviewAgo: time.Hour})
	x.add(flowTask{id: "offset", reviewer: "ann", since: "2020-01-01T00:00:00+23:00"})
	x.add(flowTask{id: "year0", reviewer: "ann", since: "0000-01-01T00:00:00Z"})
	x.add(flowTask{id: "junk", reviewer: "bob", since: "soon"})
	f := x.flow(postgres.FlowReadFilter{Viewer: "ann"})
	// Go can read a 23 hour offset; unknown times sort after every known wait.
	var ids []string
	for _, r := range f.Yours {
		ids = append(ids, r.TaskID)
	}
	if !slices.Equal(ids, []string{"offset", "fine", "year0"}) || f.Yours[0].Reasons[0].Since == nil || f.Yours[2].Reasons[0].Since != nil {
		t.Fatalf("yours %v %+v", ids, f.Yours)
	}
	if len(f.Reasons) != 1 || f.Reasons[0].Key != "waiting_on:bob" || f.Reasons[0].Since != nil {
		t.Fatalf("reasons %+v", f.Reasons)
	}
	for _, p := range f.People {
		if p.Subject == "bob" && (p.WaitingFor != 1 || p.WaitingSince != nil) {
			t.Fatalf("bob %+v", p)
		}
	}
	if _, err := json.Marshal([]any{f.People, f.Reasons, f.Yours[0].Reasons}); err != nil {
		t.Fatal(err)
	}
	x.want("", map[string]string{"junk": "stuck waiting_on:bob", "year0": "stuck waiting_on:ann"})
}

func TestFlowStateEntryNeedsTheLatestMoveToMatch(t *testing.T) {
	x := newFlow(t)
	x.add(flowTask{id: "open", who: "human", action: "merge", entered: day})
	x.add(flowTask{id: "closed", state: "merged", entered: day})
	// The latest transition row names another state than the task holds.
	x.move("r", "open", 3, "doing", "review", 0)
	x.move("r", "closed", 3, "merged", "doing", 0)
	f := x.flow(postgres.FlowReadFilter{})
	if len(f.Reasons) != 1 || f.Reasons[0].Since != nil || f.Totals.Finished != 0 {
		t.Fatalf("%+v %+v", f.Totals, f.Reasons)
	}
}

func TestFlowIgnoresOtherRealms(t *testing.T) {
	x := newFlow(t)
	x.add(flowTask{id: "mine", wf: "free", state: "doing"})
	x.exec(`insert into realms (id,name) values (2,'other')`)
	if err := x.s.PutWorkflowDefinition(ctx, 2, "free", 1, []byte(flowDef), time.Now()); err != nil {
		t.Fatal(err)
	}
	x.exec(`insert into tasks (realm_id,repo_key,task_id,state,workflow_name,workflow_version,developers,created,updated,doc)
		values (2,'r','theirs','doing','free',1,array['zed'],now(),now(),'{}'::bytea)`)
	f := x.flow(postgres.FlowReadFilter{})
	if g := flowGroup(t, f, "free", 1); f.Totals.Open != 1 || g.Basis != "observed" {
		t.Fatalf("%+v %+v", f.Totals, g)
	}
}

// The longest wait is neither the first nor the last read.
func TestFlowPersonWaitsSinceTheEarliestRequest(t *testing.T) {
	x := newFlow(t)
	for i, ago := range []time.Duration{time.Hour, 3 * time.Hour, 2 * time.Hour} {
		x.add(flowTask{id: fmt.Sprint("w", i), reviewer: "cat", reviewAgo: ago})
	}
	for _, p := range x.flow(postgres.FlowReadFilter{}).People {
		if p.Subject == "cat" {
			if p.WaitingSince == nil || time.Since(*p.WaitingSince) < 3*time.Hour {
				t.Fatalf("cat %+v", p)
			}
			return
		}
	}
	t.Fatal("cat is missing")
}
