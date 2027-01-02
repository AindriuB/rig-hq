package postgres_test

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/AindriuB/rig-eventlog"
	"github.com/AindriuB/rig-hq/internal/store/postgres"
	"github.com/AindriuB/rig-hq/internal/store/postgres/pgtest"
	"github.com/jackc/pgx/v5"
)

var tqBase = time.Date(2026, 11, 28, 10, 0, 0, 0, time.UTC)

func tqSeed(t *testing.T, s *postgres.Store, repo, id, parent string, updated time.Time) {
	t.Helper()
	ev := eventlog.Event{V: 1, ID: id, Seq: 1, Actor: "a", Kind: "created", Time: tqBase, Data: json.RawMessage(`{}`)}
	if _, _, err := s.AppendEvents(ctx, 1, []postgres.EventRecord{{RepoKey: repo, TaskID: id, CloneID: "c", Developer: "d", Event: ev}}); err != nil {
		t.Fatal(err)
	}
	fold := func(_ []eventlog.Event, devs []string) (postgres.TaskRow, bool, error) {
		return postgres.TaskRow{RepoKey: repo, TaskID: id, Parent: parent, Developers: devs, Created: tqBase,
			Updated: updated, Doc: []byte(`{}`)}, true, nil
	}
	if err := s.RefreshTask(ctx, 1, repo, id, fold); err != nil {
		t.Fatal(err)
	}
}

func tqIDs(rows []postgres.TaskRow) []string {
	out := []string{}
	for _, r := range rows {
		out = append(out, r.TaskID)
	}
	return out
}

func tqStore(t *testing.T) *postgres.Store {
	s := pgtest.New(t)
	for _, team := range []string{"a", "b"} {
		if err := s.CreateTeam(ctx, 1, team); err != nil {
			t.Fatal(err)
		}
		if err := s.MapRepo(ctx, 1, team, "r-"+team); err != nil {
			t.Fatal(err)
		}
	}
	tqSeed(t, s, "r-a", "A1", "", tqBase)
	tqSeed(t, s, "r-b", "B1", "", tqBase)
	tqSeed(t, s, "r-x", "X1", "", tqBase)
	return s
}

func TestListTasksTeams(t *testing.T) {
	s := tqStore(t)
	for _, c := range []struct {
		name  string
		teams []string
		want  []string
	}{
		{"nil is everything", nil, []string{"A1", "B1", "X1"}},
		{"team a", []string{"a"}, []string{"A1"}},
		{"both", []string{"a", "b"}, []string{"A1", "B1"}},
		{"empty is nothing", []string{}, []string{}},
		{"unknown team", []string{"zz"}, []string{}},
	} {
		t.Run(c.name, func(t *testing.T) {
			rows, err := s.ListTasks(ctx, 1, postgres.TaskFilter{Teams: c.teams, Limit: 10})
			if err != nil {
				t.Fatal(err)
			}
			if got := tqIDs(rows); !reflect.DeepEqual(got, c.want) {
				t.Fatalf("got %v want %v", got, c.want)
			}
		})
	}
	t.Run("team filter within scope", func(t *testing.T) {
		rows, _ := s.ListTasks(ctx, 1, postgres.TaskFilter{Teams: []string{"a"}, Team: "b", Limit: 10})
		if len(rows) != 0 {
			t.Fatalf("got %v", tqIDs(rows))
		}
	})
	t.Run("other realm", func(t *testing.T) {
		rows, _ := s.ListTasks(ctx, 2, postgres.TaskFilter{Limit: 10})
		if len(rows) != 0 {
			t.Fatalf("got %v", tqIDs(rows))
		}
	})
}

func TestListTasksCursor(t *testing.T) {
	s := tqStore(t)
	tqSeed(t, s, "r-a", "A0", "", tqBase.Add(time.Hour))
	tqSeed(t, s, "r-a", "A2", "", tqBase)
	all, err := s.ListTasks(ctx, 1, postgres.TaskFilter{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"A0", "A1", "A2", "B1", "X1"}
	if !reflect.DeepEqual(tqIDs(all), want) {
		t.Fatalf("order %v", tqIDs(all))
	}
	for i := range all {
		c := &postgres.TaskCursor{Updated: all[i].Updated, Repo: all[i].RepoKey, ID: all[i].TaskID}
		rows, err := s.ListTasks(ctx, 1, postgres.TaskFilter{After: c, Limit: 10})
		if err != nil {
			t.Fatal(err)
		}
		if got := tqIDs(rows); !reflect.DeepEqual(got, want[i+1:]) && !(len(got) == 0 && i == len(all)-1) {
			t.Fatalf("after %s: %v", c.ID, got)
		}
	}
}

func TestTasksByIDAndChildren(t *testing.T) {
	s := tqStore(t)
	tqSeed(t, s, "r-a", "K2", "A1", tqBase)
	tqSeed(t, s, "r-a", "K1", "A1", tqBase)
	tqSeed(t, s, "r-b", "K3", "A1", tqBase)
	kids, err := s.ChildTasks(ctx, 1, []string{"a"}, "r-a", "A1")
	if err != nil || !reflect.DeepEqual(tqIDs(kids), []string{"K1", "K2"}) {
		t.Fatalf("kids %v %v", tqIDs(kids), err)
	}
	if kids, _ = s.ChildTasks(ctx, 1, []string{"b"}, "r-a", "A1"); len(kids) != 0 {
		t.Fatalf("hidden kids %v", tqIDs(kids))
	}
	if rows, _ := s.TasksByID(ctx, 1, []string{"b"}, "A1", ""); len(rows) != 0 {
		t.Fatal("hidden task returned")
	}
	if rows, _ := s.TasksByID(ctx, 1, nil, "A1", "r-b"); len(rows) != 0 {
		t.Fatal("repo filter ignored")
	}
	if rows, _ := s.TasksByID(ctx, 1, nil, "A1", "r-a"); len(rows) != 1 {
		t.Fatal("task missing")
	}
}

func TestTaskEventsRaw(t *testing.T) {
	s := tqStore(t)
	raws := []string{`{"v":1,"id":"A1b","seq":2,"actor":"a","kind":"note","time":"2026-11-28T10:00:00Z","data":null}`,
		`{"v":1,"id":"A1c","seq":3,"actor":"a","kind":"note","time":"2026-11-28T10:00:00Z","data":{}}`}
	for i, r := range raws {
		ev := eventlog.Event{V: 1, ID: []string{"A1b", "A1c"}[i], Seq: i + 2, Actor: "a", Kind: "note", Time: tqBase}
		if _, _, err := s.AppendEvents(ctx, 1, []postgres.EventRecord{{RepoKey: "r-a", TaskID: "A1", CloneID: "c", Developer: "d", Event: ev, Raw: json.RawMessage(r)}}); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.TaskEventsRaw(ctx, 1, "r-a", "A1", -1, "", 10)
	if err != nil || len(got) != 3 || string(got[1]) != raws[0] || string(got[2]) != raws[1] {
		t.Fatalf("got %q %v", got, err)
	}
	got, _ = s.TaskEventsRaw(ctx, 1, "r-a", "A1", 2, "A1b", 10)
	if len(got) != 1 || string(got[0]) != raws[1] {
		t.Fatalf("after %q", got)
	}
	got, _ = s.TaskEventsRaw(ctx, 1, "r-a", "A1", -1, "", 1)
	if len(got) != 1 {
		t.Fatalf("limit %q", got)
	}
	if got, _ = s.TaskEventsRaw(ctx, 1, "r-b", "A1", -1, "", 10); got == nil || len(got) != 0 {
		t.Fatalf("other repo %v", got)
	}
}

func TestListTasksCoordinates(t *testing.T) {
	s := tqStore(t) // tasks A1, B1, X1: one event each from clone "c", developer "d"
	lab := "lab"
	if err := s.TouchSource(ctx, 1, postgres.Source{RepoKey: "r-a", CloneID: "c", Developer: "d", WorkflowName: "w",
		WorkflowVersion: 1, Environment: &lab}, tqBase); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name string
		f    postgres.TaskFilter
		want []string
	}{
		{"environment trail", postgres.TaskFilter{Environment: "lab"}, []string{"A1"}},
		{"environment none", postgres.TaskFilter{Environment: "nope"}, []string{}},
		{"environment in scope", postgres.TaskFilter{Teams: []string{"b"}, Environment: "lab"}, []string{}},
		{"address", postgres.TaskFilter{Address: "d@lab:r-a/"}, []string{"A1"}},
		{"address null env never matches", postgres.TaskFilter{Address: "d@:r-b/"}, []string{}},
		{"address with environment filter", postgres.TaskFilter{Address: "d@lab:r-a/", Environment: "x"}, []string{}},
	} {
		t.Run(c.name, func(t *testing.T) {
			c.f.Limit = 10
			rows, err := s.ListTasks(ctx, 1, c.f)
			if err != nil {
				t.Fatal(err)
			}
			if got := tqIDs(rows); !reflect.DeepEqual(got, c.want) {
				t.Fatalf("got %v want %v", got, c.want)
			}
		})
	}
	rows, _ := s.ListTasks(ctx, 1, postgres.TaskFilter{Limit: 10})
	for _, r := range rows {
		isA := r.TaskID == "A1"
		if r.CoordDeveloper != "d" || (r.CoordEnvironment != nil) != isA || (len(r.Environments) == 1) != isA {
			t.Fatalf("%s: %+v", r.TaskID, r)
		}
	}
	got, err := s.TasksByID(ctx, 1, nil, "A1", "")
	if err != nil || len(got) != 1 || got[0].CoordEnvironment == nil || *got[0].CoordEnvironment != "lab" {
		t.Fatalf("TasksByID %v %+v", err, got)
	}
}

func TestMigration0009(t *testing.T) {
	dsn := pgtest.DSN(t)
	s := pgtest.Open(t, dsn)
	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	c, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(ctx)
	cols := func() string {
		var def string
		if err := c.QueryRow(ctx, `select coalesce((select indexdef from pg_indexes where indexname='events_task_pos_idx'),'')`).Scan(&def); err != nil {
			t.Fatal(err)
		}
		return def
	}
	const want = "(realm_id, repo_key, task_id, pos)"
	if d := cols(); !strings.HasSuffix(d, want) {
		t.Fatalf("index def %q", d)
	}
	for _, q := range []string{`drop index events_task_pos_idx`, `delete from schema_migrations where version=9`} {
		if _, err := c.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if d := cols(); !strings.HasSuffix(d, want) {
		t.Fatalf("index def after re-migrate %q", d)
	}
}

// planNodes walks an EXPLAIN (FORMAT JSON) document and returns every node.
func planNodes(t *testing.T, plan string) []map[string]any {
	t.Helper()
	var doc []map[string]any
	if err := json.Unmarshal([]byte(plan), &doc); err != nil {
		t.Fatal(err)
	}
	var out []map[string]any
	var walk func(n map[string]any)
	walk = func(n map[string]any) {
		out = append(out, n)
		if kids, ok := n["Plans"].([]any); ok {
			for _, k := range kids {
				walk(k.(map[string]any))
			}
		}
	}
	walk(doc[0]["Plan"].(map[string]any))
	return out
}

// planShape reports whether the plan uses events_task_pos_idx and whether it
// sorts on the lateral's e.pos (the environment trail sorts on min(e_1.pos)).
func planShape(t *testing.T, plan string) (usesIndex, sortsOnPos bool) {
	for _, n := range planNodes(t, plan) {
		if n["Index Name"] == "events_task_pos_idx" {
			usesIndex = true
		}
		if n["Node Type"] == "Sort" {
			if keys, ok := n["Sort Key"].([]any); ok {
				for _, k := range keys {
					if strings.Contains(k.(string), "e.pos") && !strings.Contains(k.(string), "min(") {
						sortsOnPos = true
					}
				}
			}
		}
	}
	return
}

func TestCoordinatesLatestEventUsesIndex(t *testing.T) {
	s := pgtest.New(t)
	for i := 1; i <= 25; i++ {
		ev := eventlog.Event{V: 1, ID: "T", Seq: i, Actor: "a", Kind: "note", Time: tqBase, Data: json.RawMessage(`{}`)}
		if _, _, err := s.AppendEvents(ctx, 1, []postgres.EventRecord{{RepoKey: "r", TaskID: "T", CloneID: "c", Developer: "d", Event: ev}}); err != nil {
			t.Fatal(err)
		}
	}
	fold := func(_ []eventlog.Event, devs []string) (postgres.TaskRow, bool, error) {
		return postgres.TaskRow{RepoKey: "r", TaskID: "T", Developers: devs, Created: tqBase, Updated: tqBase, Doc: []byte(`{}`)}, true, nil
	}
	if err := s.RefreshTask(ctx, 1, "r", "T", fold); err != nil {
		t.Fatal(err)
	}
	plan, err := s.ExplainTaskQuery(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	if idx, srt := planShape(t, plan); !idx || srt {
		t.Fatalf("with index: uses=%v sortOnPos=%v\n%s", idx, srt, plan)
	}
	plan, err = s.ExplainTaskQuery(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	if _, srt := planShape(t, plan); !srt {
		t.Fatalf("without index expected a Sort on pos\n%s", plan)
	}
}

func TestOverviewBeyondDashboardCap(t *testing.T) {
	dsn := pgtest.DSN(t)
	s := pgtest.Open(t, dsn)
	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	_, err = conn.Exec(ctx, `insert into tasks(realm_id,repo_key,task_id,created,updated,doc)
 select 1,'r',lpad(n::text,5,'0'),$1,$1,'{}'::bytea from generate_series(1,5001) n`, tqBase)
	if err != nil {
		t.Fatal(err)
	}
	result, err := s.ReadOverview(ctx, 1, postgres.OverviewFilter{Queue: "all", Limit: 200, After: &postgres.TaskCursor{Updated: tqBase, Repo: "r", ID: "05000"}})
	if err != nil || len(result.Groups) != 1 || result.Groups[0].All != 5001 || len(result.Rows) != 1 || result.Rows[0].TaskID != "05001" {
		t.Fatal(err, result.Groups, len(result.Rows))
	}
}
