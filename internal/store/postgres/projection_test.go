package postgres_test

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/AindriuB/rig-eventlog"
	"github.com/AindriuB/rig-hq/internal/config"
	"github.com/AindriuB/rig-hq/internal/projection"
	"github.com/AindriuB/rig-hq/internal/store/postgres"
	"github.com/AindriuB/rig-hq/internal/store/postgres/pgtest"
	"github.com/jackc/pgx/v5"
)

func projEv(seq int, id, kind, data string) eventlog.Event {
	return eventlog.Event{V: 1, ID: id, Seq: seq, Actor: "a", Kind: kind, Data: json.RawMessage(data),
		Time: time.Date(2026, 11, 28, 10, seq, 0, 0, time.UTC)}
}

func projAppend(t *testing.T, s *postgres.Store, dev string, evs ...eventlog.Event) {
	t.Helper()
	var recs []postgres.EventRecord
	for _, e := range evs {
		recs = append(recs, postgres.EventRecord{RepoKey: "r", TaskID: "T1", CloneID: "c", Developer: dev, Event: e})
	}
	if _, _, err := s.AppendEvents(context.Background(), 1, recs); err != nil {
		t.Fatal(err)
	}
}

const projCreated = `{"short":"t-1","slug":"s","title":"T","state":"new","workflow":{"name":"wf","version":1}}`

func TestRefreshTask(t *testing.T) {
	s := pgtest.New(t)
	projAppend(t, s, "zed", projEv(1, "T1", "created", projCreated))
	projAppend(t, s, "amy", projEv(2, "E2", "transition", `{"from":"new","to":"doing"}`))
	if err := s.RefreshTask(ctx, 1, "r", "T1", projection.Fold); err != nil {
		t.Fatal(err)
	}
	row, err := s.TaskRowByKey(ctx, 1, "r", "T1")
	if err != nil {
		t.Fatal(err)
	}
	if row.State != "doing" || row.EventCount != 2 || row.LastPos == 0 || row.IngestedAt.IsZero() ||
		row.RepoKey != "r" || row.TaskID != "T1" || row.Short != "t-1" {
		t.Fatalf("row %+v", row)
	}
	if !reflect.DeepEqual(row.Developers, []string{"amy", "zed"}) {
		t.Fatalf("developers %v", row.Developers)
	}
	first := row.LastPos
	projAppend(t, s, "amy", projEv(3, "E3", "field", `{"name":"title","value":"New"}`))
	if err := s.RefreshTask(ctx, 1, "r", "T1", projection.Fold); err != nil {
		t.Fatal(err)
	}
	row, _ = s.TaskRowByKey(ctx, 1, "r", "T1")
	if row.Title != "New" || row.EventCount != 3 || row.LastPos <= first {
		t.Fatalf("row %+v", row)
	}
}

func TestRefreshDeletes(t *testing.T) {
	s := pgtest.New(t)
	projAppend(t, s, "d", projEv(1, "T1", "created", projCreated))
	if err := s.RefreshTask(ctx, 1, "r", "T1", projection.Fold); err != nil {
		t.Fatal(err)
	}
	none := func([]eventlog.Event, []string) (postgres.TaskRow, bool, error) {
		return postgres.TaskRow{}, false, nil
	}
	if err := s.RefreshTask(ctx, 1, "r", "T1", none); err != nil {
		t.Fatal(err)
	}
	if _, err := s.TaskRowByKey(ctx, 1, "r", "T1"); err != postgres.ErrNotFound {
		t.Fatalf("err %v", err)
	}
}

func TestRefreshSanitises(t *testing.T) {
	s := pgtest.New(t)
	projAppend(t, s, "d",
		projEv(1, "T1", "created", `{"short":"t","slug":"s","state":"ne\u0000w","workflow":{"name":"wf","version":1}}`),
		projEv(2, "E2", "field", `{"name":"title","value":"a\u0000b"}`))
	if err := s.RefreshTask(ctx, 1, "r", "T1", projection.Fold); err != nil {
		t.Fatal(err)
	}
	row, err := s.TaskRowByKey(ctx, 1, "r", "T1")
	if err != nil {
		t.Fatal(err)
	}
	if row.State != "ne�w" || row.Title != "a�b" {
		t.Fatalf("state %q title %q", row.State, row.Title)
	}
	if !strings.Contains(string(row.Doc), `\u0000`) {
		t.Fatalf("doc lost escape: %s", row.Doc)
	}
}

func TestRefreshSerialises(t *testing.T) {
	s := pgtest.New(t)
	projAppend(t, s, "d", projEv(1, "T1", "created", projCreated))
	entered := make(chan struct{})
	release := make(chan struct{})
	blocking := func(evs []eventlog.Event, devs []string) (postgres.TaskRow, bool, error) {
		close(entered)
		<-release
		return projection.Fold(evs, devs)
	}
	errA := make(chan error, 1)
	go func() { errA <- s.RefreshTask(ctx, 1, "r", "T1", blocking) }()
	<-entered
	projAppend(t, s, "d", projEv(2, "E2", "transition", `{"from":"new","to":"doing"}`))
	errB := make(chan error, 1)
	go func() { errB <- s.RefreshTask(ctx, 1, "r", "T1", projection.Fold) }()
	var bErr error
	select {
	case bErr = <-errB:
		errB <- bErr
	case <-time.After(300 * time.Millisecond):
	}
	close(release)
	if err := <-errA; err != nil {
		t.Fatal(err)
	}
	if err := <-errB; err != nil {
		t.Fatal(err)
	}
	row, err := s.TaskRowByKey(ctx, 1, "r", "T1")
	if err != nil {
		t.Fatal(err)
	}
	if row.EventCount != 2 {
		t.Fatalf("event_count %d", row.EventCount)
	}
}

type trow struct {
	Seq               int
	ID, From, To, Dev string
	At                time.Time
}

func projDB(t *testing.T) (*postgres.Store, *pgx.Conn) {
	t.Helper()
	dsn := pgtest.DSN(t)
	s := pgtest.Open(t, dsn)
	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	c, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close(ctx) })
	return s, c
}

func projTrans(t *testing.T, c *pgx.Conn) []trow {
	t.Helper()
	rows, err := c.Query(ctx, `select seq, event_id, from_state, to_state, developer, at from task_transitions
		where realm_id=1 and repo_key='r' and task_id='T1' order by seq, event_id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []trow
	for rows.Next() {
		var r trow
		if err := rows.Scan(&r.Seq, &r.ID, &r.From, &r.To, &r.Dev, &r.At); err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func projStamps(t *testing.T, c *pgx.Conn) (started, closed *time.Time) {
	t.Helper()
	if err := c.QueryRow(ctx, `select started_at, closed_at from tasks where realm_id=1 and repo_key='r' and task_id='T1'`).
		Scan(&started, &closed); err != nil {
		t.Fatal(err)
	}
	return
}

func projTr(from, to string) string { return `{"from":"` + from + `","to":"` + to + `"}` }

func TestTransitionsSchema(t *testing.T) {
	s, c := projDB(t)
	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := c.QueryRow(ctx, `select count(*) from pg_indexes where tablename='task_transitions' and indexname in
		('task_transitions_state_idx','task_transitions_repo_idx')`).Scan(&n); err != nil || n != 2 {
		t.Fatalf("indexes %d %v", n, err)
	}
	var cols int
	if err := c.QueryRow(ctx, `select count(*) from information_schema.columns where table_name='tasks'
		and column_name in ('started_at','closed_at') and is_nullable='YES' and data_type='timestamp with time zone'`).
		Scan(&cols); err != nil || cols != 2 {
		t.Fatalf("columns %d %v", cols, err)
	}
	if err := c.QueryRow(ctx, `select count(*) from information_schema.columns where table_name='task_transitions'`).
		Scan(&n); err != nil || n != 9 {
		t.Fatalf("task_transitions columns %d %v", n, err)
	}
}

const projCreatedKit = `{"short":"t-1","slug":"s","title":"T","state":"planned","workflow":{"name":"kit-loop","version":1}}`

func TestTransitionsRows(t *testing.T) {
	s, c := projDB(t)
	projAppend(t, s, "d1", projEv(1, "T1", "created", projCreatedKit))
	projAppend(t, s, "d2", projEv(2, "E2", "transition", projTr("planned", "implementing")))
	projAppend(t, s, "d3", projEv(3, "E3", "transition", projTr("implementing", "reviewed")))
	projAppend(t, s, "d4", projEv(4, "E4", "transition", projTr("reviewed", "merged")))
	if err := s.RefreshTask(ctx, 1, "r", "T1", projection.Fold); err != nil {
		t.Fatal(err)
	}
	got := projTrans(t, c)
	want := []trow{
		{1, "T1", "", "planned", "d1", projEv(1, "", "", "").Time},
		{2, "E2", "planned", "implementing", "d2", projEv(2, "", "", "").Time},
		{3, "E3", "implementing", "reviewed", "d3", projEv(3, "", "", "").Time},
		{4, "E4", "reviewed", "merged", "d4", projEv(4, "", "", "").Time},
	}
	if len(got) != 4 {
		t.Fatalf("rows %+v", got)
	}
	for i := range want {
		if got[i].Seq != want[i].Seq || got[i].ID != want[i].ID || got[i].From != want[i].From ||
			got[i].To != want[i].To || got[i].Dev != want[i].Dev || !got[i].At.Equal(want[i].At) {
			t.Fatalf("row %d: %+v want %+v", i, got[i], want[i])
		}
	}
	started, closed := projStamps(t, c)
	if started == nil || !started.Equal(want[1].At) || closed == nil || !closed.Equal(want[3].At) {
		t.Fatalf("started %v closed %v", started, closed)
	}
}

func TestTransitionsSkipped(t *testing.T) {
	s, c := projDB(t)
	projAppend(t, s, "d", projEv(5, "T1", "created", projCreatedKit))
	bad := projEv(6, "B1", "transition", projTr("planned", "implementing"))
	bad.V = 2
	projAppend(t, s, "d", bad,
		projEv(2, "B2", "transition", projTr("planned", "implementing")),
		projEv(7, "B3", "transition", projTr("planned", "")),
		projEv(8, "B4", "transition", `"x"`),
		projEv(9, "B5", "created", projCreatedKit),
		projEv(10, "B6", "field", `{"name":"title","value":"x"}`))
	if err := s.RefreshTask(ctx, 1, "r", "T1", projection.Fold); err != nil {
		t.Fatal(err)
	}
	got := projTrans(t, c)
	if len(got) != 1 || got[0].ID != "T1" {
		t.Fatalf("rows %+v", got)
	}
	if st, cl := projStamps(t, c); st != nil || cl != nil {
		t.Fatalf("started %v closed %v", st, cl)
	}
}

// TestTransitionsMatchFold checks every row against eventlog.Fold of the log
// up to and including that row's event, with applied and skipped events mixed.
func TestTransitionsMatchFold(t *testing.T) {
	s, c := projDB(t)
	late := projEv(3, "L1", "transition", projTr("a", "late"))
	late.V = 2
	evs := []eventlog.Event{
		projEv(1, "T1", "created", projCreatedKit),
		projEv(2, "E2", "transition", projTr("planned", "implementing")),
		late,
		projEv(4, "E4", "transition", projTr("x", "")),
		projEv(5, "E5", "transition", projTr("implementing", "reviewed")),
		projEv(6, "E6", "created", projCreatedKit),
		projEv(7, "E7", "transition", `"x"`),
		projEv(8, "E8", "field", `{"name":"title","value":"x"}`),
		projEv(9, "E9", "transition", projTr("reviewed", "merged")),
	}
	projAppend(t, s, "d", evs...)
	if err := s.RefreshTask(ctx, 1, "r", "T1", projection.Fold); err != nil {
		t.Fatal(err)
	}
	got := projTrans(t, c)
	applied := 0
	for i, e := range evs {
		if e.Kind != "transition" {
			continue
		}
		before, _, _, _ := eventlog.Fold(evs[:i])
		after, _, _, _ := eventlog.Fold(evs[:i+1])
		if after.State != before.State || after.Previous != before.Previous {
			applied++
		}
	}
	if len(got) != 1+3 || applied != 3 {
		t.Fatalf("rows %d applied %d: %+v", len(got), applied, got)
	}
	for _, r := range got {
		var upto []eventlog.Event
		for _, e := range evs {
			if e.Seq <= r.Seq {
				upto = append(upto, e)
			}
		}
		task, _, _, _ := eventlog.Fold(upto)
		if task.State != r.To {
			t.Fatalf("row %s: fold state %q, row to %q", r.ID, task.State, r.To)
		}
	}
}

func TestTransitionsClamp(t *testing.T) {
	s, c := projDB(t)
	future := projEv(2, "E2", "transition", projTr("planned", "implementing"))
	future.Time = time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC)
	projAppend(t, s, "d", projEv(1, "T1", "created", projCreatedKit), future)
	if err := s.RefreshTask(ctx, 1, "r", "T1", projection.Fold); err != nil {
		t.Fatal(err)
	}
	got := projTrans(t, c)
	var received time.Time
	if err := c.QueryRow(ctx, `select received_at from events where id='E2'`).Scan(&received); err != nil {
		t.Fatal(err)
	}
	if !got[1].At.Equal(received) || got[1].At.Year() == 2099 {
		t.Fatalf("future at %v received %v", got[1].At, received)
	}
	if !got[0].At.Equal(projEv(1, "", "", "").Time) {
		t.Fatalf("past at %v", got[0].At)
	}
}

func TestTransitionsFinalStates(t *testing.T) {
	s, c := projDB(t)
	projAppend(t, s, "d", projEv(1, "T1", "created", projCreatedKit),
		projEv(2, "E2", "transition", projTr("planned", "merged")))
	custom := projection.Folder(config.FinalStates{Default: []string{"done"}})
	if err := s.RefreshTask(ctx, 1, "r", "T1", custom); err != nil {
		t.Fatal(err)
	}
	if _, cl := projStamps(t, c); cl != nil {
		t.Fatalf("closed %v with custom final states", cl)
	}
	if err := s.RefreshTask(ctx, 1, "r", "T1", projection.Fold); err != nil {
		t.Fatal(err)
	}
	if _, cl := projStamps(t, c); cl == nil || !cl.Equal(projEv(2, "", "", "").Time) {
		t.Fatalf("closed %v with default final states", cl)
	}
}

func TestTransitionsStartedReentry(t *testing.T) {
	s, c := projDB(t)
	basic := `{"short":"t-1","slug":"s","title":"T","state":"open","workflow":{"name":"basic","version":1}}`
	projAppend(t, s, "d", projEv(1, "T1", "created", basic),
		projEv(2, "E2", "transition", projTr("open", "stopped")),
		projEv(3, "E3", "transition", projTr("stopped", "open")),
		projEv(4, "E4", "transition", projTr("open", "done")))
	if err := s.RefreshTask(ctx, 1, "r", "T1", projection.Fold); err != nil {
		t.Fatal(err)
	}
	st, cl := projStamps(t, c)
	if st == nil || !st.Equal(projEv(2, "", "", "").Time) || cl == nil || !cl.Equal(projEv(4, "", "", "").Time) {
		t.Fatalf("started %v closed %v", st, cl)
	}
}

func TestTransitionsRepeatAndNotATask(t *testing.T) {
	s, c := projDB(t)
	projAppend(t, s, "d", projEv(1, "T1", "created", projCreatedKit),
		projEv(2, "E2", "transition", projTr("planned", "implementing")))
	for i := 0; i < 2; i++ {
		if err := s.RefreshTask(ctx, 1, "r", "T1", projection.Fold); err != nil {
			t.Fatal(err)
		}
	}
	if got := projTrans(t, c); len(got) != 2 {
		t.Fatalf("rows %+v", got)
	}
	none := func([]eventlog.Event, []string) (postgres.TaskRow, bool, error) {
		return postgres.TaskRow{}, false, nil
	}
	if err := s.RefreshTask(ctx, 1, "r", "T1", none); err != nil {
		t.Fatal(err)
	}
	if got := projTrans(t, c); len(got) != 0 {
		t.Fatalf("rows after not-a-task %+v", got)
	}
}

func TestTransitionsSetReplaced(t *testing.T) {
	s, c := projDB(t)
	projAppend(t, s, "d", projEv(1, "T1", "created", projCreatedKit),
		projEv(2, "E2", "transition", projTr("planned", "implementing")),
		projEv(3, "E3", "transition", projTr("implementing", "merged")))
	if err := s.RefreshTask(ctx, 1, "r", "T1", projection.Fold); err != nil {
		t.Fatal(err)
	}
	// A fold that drops E3, keeps E2 and changes its target replaces rows.
	edited := func(evs []eventlog.Event, devs []string) (postgres.TaskRow, bool, error) {
		r, ok, err := projection.Fold(evs, devs)
		r.Transitions = r.Transitions[:2]
		r.Transitions[1].To = "changed"
		return r, ok, err
	}
	if err := s.RefreshTask(ctx, 1, "r", "T1", edited); err != nil {
		t.Fatal(err)
	}
	got := projTrans(t, c)
	if len(got) != 2 || got[1].To != "changed" {
		t.Fatalf("rows %+v", got)
	}
	if err := s.RefreshTask(ctx, 1, "r", "T1", projection.Fold); err != nil {
		t.Fatal(err)
	}
	if got := projTrans(t, c); len(got) != 3 || got[1].To != "implementing" {
		t.Fatalf("rows %+v", got)
	}
}

func TestTransitionsConcurrent(t *testing.T) {
	s, c := projDB(t)
	projAppend(t, s, "d", projEv(1, "T1", "created", projCreatedKit),
		projEv(2, "E2", "transition", projTr("planned", "implementing")),
		projEv(3, "E3", "transition", projTr("implementing", "merged")))
	errs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		go func() { errs <- s.RefreshTask(ctx, 1, "r", "T1", projection.Fold) }()
	}
	for i := 0; i < 8; i++ {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	if got := projTrans(t, c); len(got) != 3 {
		t.Fatalf("rows %+v", got)
	}
}

// benchLog appends a log of 1 created, 200 transitions and 299 field events.
func benchLog(b *testing.B) *postgres.Store {
	s := pgtest.New(b)
	evs := []eventlog.Event{projEv(1, "T1", "created", projCreated)}
	for i := 0; i < 200; i++ {
		from, to := "new", "doing"
		if i%2 == 1 {
			from, to = to, from
		}
		evs = append(evs, projEv(2+i, fmt.Sprintf("E%04d", 2+i), "transition",
			fmt.Sprintf(`{"from":%q,"to":%q}`, from, to)))
	}
	for i := 0; i < 299; i++ {
		evs = append(evs, projEv(202+i, fmt.Sprintf("E%04d", 202+i), "field",
			fmt.Sprintf(`{"name":"f%d","value":"v"}`, i%7)))
	}
	var recs []postgres.EventRecord
	for _, e := range evs {
		recs = append(recs, postgres.EventRecord{RepoKey: "r", TaskID: "T1", CloneID: "c", Developer: "d", Event: e})
	}
	if _, _, err := s.AppendEvents(ctx, 1, recs); err != nil {
		b.Fatal(err)
	}
	return s
}

// BenchmarkRefreshTask refreshes one log of 1 created, 200 transitions and 299
// field events.
func BenchmarkRefreshTask(b *testing.B) {
	s := benchLog(b)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := s.RefreshTask(ctx, 1, "r", "T1", projection.Fold); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkRefreshTaskAppend appends one transition and one count event
// (untimed) before each timed refresh, so every refresh also writes new rows.
func BenchmarkRefreshTaskAppend(b *testing.B) {
	s := benchLog(b)
	if err := s.RefreshTask(ctx, 1, "r", "T1", projection.Fold); err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		from, to := "new", "doing"
		if i%2 == 1 {
			from, to = to, from
		}
		projAppendB(b, s,
			projEv(600+2*i, fmt.Sprintf("A%06d", 2*i), "transition", fmt.Sprintf(`{"from":%q,"to":%q}`, from, to)),
			projEv(601+2*i, fmt.Sprintf("A%06d", 2*i+1), "count", fmt.Sprintf(`{"counter":"c%d","by":1}`, i%5)))
		b.StartTimer()
		if err := s.RefreshTask(ctx, 1, "r", "T1", projection.Fold); err != nil {
			b.Fatal(err)
		}
	}
}

func projAppendB(b *testing.B, s *postgres.Store, evs ...eventlog.Event) {
	var recs []postgres.EventRecord
	for _, e := range evs {
		recs = append(recs, postgres.EventRecord{RepoKey: "r", TaskID: "T1", CloneID: "c", Developer: "d", Event: e})
	}
	if _, _, err := s.AppendEvents(ctx, 1, recs); err != nil {
		b.Fatal(err)
	}
}

func projCounters(t *testing.T, c *pgx.Conn) map[string]int64 {
	t.Helper()
	rows, err := c.Query(ctx, `select name, value from task_counters where realm_id=1 and repo_key='r' and task_id='T1'`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var n string
		var v int64
		if err := rows.Scan(&n, &v); err != nil {
			t.Fatal(err)
		}
		out[n] = v
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestCountersSchema(t *testing.T) {
	s, c := projDB(t)
	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := c.QueryRow(ctx, `select count(*) from pg_indexes where tablename='task_counters'
		and indexname='task_counters_name_idx' and indexdef like '%(realm_id, name)%'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("index %d %v", n, err)
	}
	if err := c.QueryRow(ctx, `select count(*) from information_schema.columns where table_name='task_counters'`).
		Scan(&n); err != nil || n != 5 {
		t.Fatalf("columns %d %v", n, err)
	}
}

func TestCountersRows(t *testing.T) {
	s, c := projDB(t)
	projAppend(t, s, "d", projEv(1, "T1", "created", projCreated),
		projEv(2, "C1", "count", `{"counter":"rounds","by":1}`),
		projEv(3, "C2", "count", `{"counter":"rounds","by":1}`),
		projEv(4, "C3", "count", `{"counter":"usage.claude-code.tokens.input","by":1200}`))
	for i := 0; i < 2; i++ {
		if err := s.RefreshTask(ctx, 1, "r", "T1", projection.Fold); err != nil {
			t.Fatal(err)
		}
		want := map[string]int64{"rounds": 2, "usage.claude-code.tokens.input": 1200}
		if got := projCounters(t, c); !reflect.DeepEqual(got, want) {
			t.Fatalf("refresh %d: %v", i, got)
		}
	}
	projAppend(t, s, "d", projEv(5, "C4", "count", `{"counter":"rounds","by":3}`))
	if err := s.RefreshTask(ctx, 1, "r", "T1", projection.Fold); err != nil {
		t.Fatal(err)
	}
	if got := projCounters(t, c); got["rounds"] != 5 || len(got) != 2 {
		t.Fatalf("after append %v", got)
	}
}

func TestCountersSkipped(t *testing.T) {
	s, c := projDB(t)
	projAppend(t, s, "d", projEv(5, "T1", "created", projCreated),
		projEv(6, "C1", "count", `{"counter":"","by":1}`),
		projEv(2, "C2", "count", `{"counter":"early","by":1}`),
		projEv(7, "C3", "count", `"x"`),
		projEv(8, "C4", "count", `{"counter":"ok","by":4}`))
	if err := s.RefreshTask(ctx, 1, "r", "T1", projection.Fold); err != nil {
		t.Fatal(err)
	}
	var evs []eventlog.Event
	for _, e := range []eventlog.Event{projEv(5, "T1", "created", projCreated),
		projEv(6, "C1", "count", `{"counter":"","by":1}`), projEv(2, "C2", "count", `{"counter":"early","by":1}`),
		projEv(7, "C3", "count", `"x"`), projEv(8, "C4", "count", `{"counter":"ok","by":4}`)} {
		evs = append(evs, e)
	}
	task, _, _, _ := eventlog.Fold(evs)
	want := map[string]int64{}
	for n, v := range task.Counters {
		want[n] = int64(v)
	}
	if got := projCounters(t, c); !reflect.DeepEqual(got, want) || len(got) != 1 || got["ok"] != 4 {
		t.Fatalf("rows %v fold %v", got, want)
	}
}

func TestCountersNotATaskAndConcurrent(t *testing.T) {
	s, c := projDB(t)
	projAppend(t, s, "d", projEv(1, "T1", "created", projCreated),
		projEv(2, "C1", "count", `{"counter":"rounds","by":1}`))
	errs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		go func() { errs <- s.RefreshTask(ctx, 1, "r", "T1", projection.Fold) }()
	}
	for i := 0; i < 8; i++ {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	if got := projCounters(t, c); !reflect.DeepEqual(got, map[string]int64{"rounds": 1}) {
		t.Fatalf("rows %v", got)
	}
	none := func([]eventlog.Event, []string) (postgres.TaskRow, bool, error) {
		return postgres.TaskRow{}, false, nil
	}
	if err := s.RefreshTask(ctx, 1, "r", "T1", none); err != nil {
		t.Fatal(err)
	}
	if got := projCounters(t, c); len(got) != 0 {
		t.Fatalf("rows after not-a-task %v", got)
	}
}

func TestCountersShareTransaction(t *testing.T) {
	s, c := projDB(t)
	projAppend(t, s, "d", projEv(1, "T1", "created", projCreatedKit),
		projEv(2, "C1", "count", `{"counter":"rounds","by":1}`))
	if err := s.RefreshTask(ctx, 1, "r", "T1", projection.Fold); err != nil {
		t.Fatal(err)
	}
	before := projTrans(t, c)
	if _, err := c.Exec(ctx, `create function task_counters_fail() returns trigger language plpgsql as
		$$ begin raise exception 'forced'; end $$`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Exec(ctx, `drop function if exists task_counters_fail() cascade`) })
	if _, err := c.Exec(ctx, `create trigger task_counters_fail before insert or update on task_counters
		for each row execute function task_counters_fail()`); err != nil {
		t.Fatal(err)
	}
	projAppend(t, s, "d", projEv(3, "E3", "transition", projTr("planned", "implementing")),
		projEv(4, "C2", "count", `{"counter":"rounds","by":1}`))
	if err := s.RefreshTask(ctx, 1, "r", "T1", projection.Fold); err == nil {
		t.Fatal("want error")
	}
	if got := projTrans(t, c); !reflect.DeepEqual(got, before) {
		t.Fatalf("transitions changed %+v", got)
	}
	if got := projCounters(t, c); !reflect.DeepEqual(got, map[string]int64{"rounds": 1}) {
		t.Fatalf("counters changed %v", got)
	}
}

// A 256-byte counter name and state (the ingest bound) must refresh cleanly.
func TestRefreshTaskLongNames(t *testing.T) {
	s, c := projDB(t)
	name := incompressible(256)
	state := incompressible(256)
	projAppend(t, s, "d",
		projEv(1, "T1", "created", projCreated),
		projEv(2, "E2", "transition", `{"from":"new","to":"`+state+`"}`),
		projEv(3, "E3", "transition", `{"from":"`+state+`","to":"doing"}`),
		projEv(4, "E4", "count", `{"counter":"`+name+`","by":3}`))
	if err := s.RefreshTask(ctx, 1, "r", "T1", projection.Fold); err != nil {
		t.Fatal(err)
	}
	row, err := s.TaskRowByKey(ctx, 1, "r", "T1")
	if err != nil || row.State != "doing" || projCounters(t, c)[name] != 3 {
		t.Fatalf("row %+v %v", row, err)
	}
}

// incompressible returns n bytes that TOAST compression cannot shrink, so an
// oversized index key really exceeds the btree row limit.
func incompressible(n int) string {
	var b strings.Builder
	for i := 0; b.Len() < n; i++ {
		fmt.Fprintf(&b, "%x", uint64(i+1)*0x9E3779B97F4A7C15)
	}
	return b.String()[:n]
}
