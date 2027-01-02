package postgres_test

import (
	"fmt"
	"testing"

	"github.com/AindriuB/rig-hq/internal/projection"
	"github.com/AindriuB/rig-hq/internal/store/postgres"
	"github.com/AindriuB/rig-hq/internal/store/postgres/pgtest"
	"github.com/jackc/pgx/v5"
)

func BenchmarkTaskStatusPage(b *testing.B) {
	d := pgtest.DSN(b)
	s := pgtest.Open(b, d)
	if err := s.Migrate(ctx); err != nil {
		b.Fatal(err)
	}
	c, err := pgx.Connect(ctx, d)
	if err != nil {
		b.Fatal(err)
	}
	defer c.Close(ctx)
	for _, n := range []int{100, 1000, 5000} {
		_, err = c.Exec(ctx, `insert into tasks(realm_id,repo_key,task_id,created,updated,doc,state) select 1,'r',i::text,now(),now(),convert_to('{"task":{"skipped":0}}','UTF8'),'active' from generate_series(1,$1::integer) i on conflict do nothing`, n)
		if err != nil {
			b.Fatal(err)
		}
		if _, err = c.Exec(ctx, "analyze tasks"); err != nil {
			b.Fatal(err)
		}
		for _, status := range []bool{false, true} {
			b.Run(fmt.Sprintf("%d/status-%t", n, status), func(b *testing.B) {
				f := postgres.TaskFilter{WithStatus: status, Limit: 20}
				for b.Loop() {
					rows, err := s.ListTasks(ctx, 1, f)
					if err != nil || len(rows) != 20 {
						b.Fatal(len(rows), err)
					}
					if status && rows[0].Status == "" {
						b.Fatal("no status")
					}
				}
			})
		}
	}
}

func TestClosingTransitionTieAndDuplicateReplay(t *testing.T) {
	s := pgtest.New(t)
	a := projEv(1, "T1", "created", projCreatedKit)
	b := projEv(2, "E2", "transition", projTr("planned", "implementing"))
	c := projEv(3, "E3", "transition", projTr("implementing", "merged"))
	c.Time = b.Time
	projAppend(t, s, "ann", a, b)
	projAppend(t, s, "bob", c)
	reopen := projEv(4, "E4", "transition", projTr("merged", "planned"))
	reopen.Time = b.Time
	projAppend(t, s, "ann", reopen)
	if err := s.RefreshTask(ctx, 1, "r", "T1", projection.Fold); err != nil {
		t.Fatal(err)
	}
	f := metricsWindow()
	f.GroupBy = "developer"
	res, err := s.FlowMetrics(ctx, 1, f)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, g := range res.Groups {
		if g.Metric == "throughput" {
			found = true
			if g.Key != "bob" || g.Count != 1 {
				t.Fatal(g)
			}
		}
	}
	if !found {
		t.Fatal("missing throughput")
	}
	f.Developer = "ann"
	filtered, err := s.FlowMetrics(ctx, 1, f)
	if err != nil {
		t.Fatal(err)
	}
	for _, g := range filtered.Groups {
		if g.Metric == "throughput" {
			t.Fatal(g)
		}
	}
	before, err := s.TaskRowByKey(ctx, 1, "r", "T1")
	if err != nil {
		t.Fatal(err)
	}
	n, d, err := s.IngestBatch(ctx, 1, []postgres.EventRecord{{RepoKey: "r", TaskID: "T1", CloneID: "c", Developer: "bob", Event: c}}, projection.Fold)
	if err != nil {
		t.Fatal(err)
	}
	after, err := s.TaskRowByKey(ctx, 1, "r", "T1")
	if err != nil {
		t.Fatal(err)
	}
	if n != 0 || d != 1 || !after.IngestedAt.Equal(before.IngestedAt) || after.LastPos != before.LastPos {
		t.Fatal("accepted", n, "dups", d, "ingestedAt advanced", after.IngestedAt.After(before.IngestedAt), "lastPos same", after.LastPos == before.LastPos)
	}
}
