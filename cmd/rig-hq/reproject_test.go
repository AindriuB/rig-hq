package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/AindriuB/rig-eventlog"
	"github.com/AindriuB/rig-hq/internal/projection"
	"github.com/AindriuB/rig-hq/internal/store/postgres"
	"github.com/AindriuB/rig-hq/internal/store/postgres/pgtest"
	"github.com/jackc/pgx/v5"
)

func rpSeed(t *testing.T, dsn string) *postgres.Store {
	t.Helper()
	ctx := context.Background()
	s := pgtest.Open(t, dsn)
	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	var recs []postgres.EventRecord
	for _, id := range []string{"T1", "T2"} {
		mk := func(seq int, eid, kind, data string) postgres.EventRecord {
			return postgres.EventRecord{RepoKey: "h.io/x/y", TaskID: id, CloneID: "c", Developer: "d",
				Event: eventlog.Event{V: 1, ID: eid, Seq: seq, Actor: "a", Kind: kind, Data: json.RawMessage(data),
					Time: time.Date(2026, 11, 28, 10, seq, 0, 0, time.UTC)}}
		}
		recs = append(recs,
			mk(1, id, "created", `{"short":"`+id+`","slug":"s","title":"T","state":"new","workflow":{"name":"basic","version":1}}`),
			mk(2, id+"e2", "transition", `{"from":"new","to":"doing"}`))
	}
	if _, _, err := s.AppendEvents(ctx, 1, recs); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"T1", "T2"} {
		if err := s.RefreshTask(ctx, 1, "h.io/x/y", id, projection.Fold); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

func rpExec(t *testing.T, dsn, sql string) {
	t.Helper()
	ctx := context.Background()
	c, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(ctx)
	if _, err := c.Exec(ctx, sql); err != nil {
		t.Fatal(err)
	}
}

func TestAdminReproject(t *testing.T) {
	dsn := pgtest.DSN(t)
	s := rpSeed(t, dsn)
	ctx := context.Background()
	want1, _ := s.TaskRowByKey(ctx, 1, "h.io/x/y", "T1")
	want2, _ := s.TaskRowByKey(ctx, 1, "h.io/x/y", "T2")
	rpExec(t, dsn, `update tasks set state='bogus' where task_id='T1'`)
	rpExec(t, dsn, `delete from tasks where task_id='T2'`)
	orgWant(t, dsn, 0, "reprojected 2 tasks\n", "reproject")
	got1, err := s.TaskRowByKey(ctx, 1, "h.io/x/y", "T1")
	if err != nil || got1.State != want1.State || got1.State != "doing" {
		t.Fatalf("%+v %v", got1, err)
	}
	got2, err := s.TaskRowByKey(ctx, 1, "h.io/x/y", "T2")
	if err != nil || got2.State != want2.State || got2.Title != want2.Title || got2.EventCount != want2.EventCount {
		t.Fatalf("%+v %v", got2, err)
	}
	orgWant(t, dsn, 0, "reprojected 2 tasks\n", "reproject", "--repo", "h.io/x/y")
}

func TestAdminReprojectRefusals(t *testing.T) {
	dsn := pgtest.DSN(t)
	rpSeed(t, dsn)
	if c, _, e := orgRun(t, dsn, "reproject", "--repo", ""); c != 2 || e == "" {
		t.Fatalf("empty repo: %d %q", c, e)
	}
	if c, _, e := orgRun(t, dsn, "reproject", "extra"); c != 2 {
		t.Fatalf("positional: %d %q", c, e)
	}
	c, o, e := orgRun(t, dsn, "reproject", "--repo", "nosuch/repo")
	if c != 1 || o != "" || !strings.Contains(e, `no task logs for repo "nosuch/repo"`) {
		t.Fatalf("%d %q %q", c, o, e)
	}
	rpExec(t, dsn, `drop table tasks cascade`)
	c, o, e = orgRun(t, dsn, "reproject")
	if c != 1 || !strings.Contains(e, "h.io/x/y task T1") || strings.Contains(o+e, dsn) {
		t.Fatalf("%d %q %q", c, o, e)
	}
}
