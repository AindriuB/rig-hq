package postgres_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/AindriuB/rig-eventlog"
	"github.com/AindriuB/rig-hq/internal/projection"
	"github.com/AindriuB/rig-hq/internal/store/postgres"
	"github.com/AindriuB/rig-hq/internal/store/postgres/pgtest"
	"github.com/jackc/pgx/v5"
)

func ibRec(task string, ev eventlog.Event) postgres.EventRecord {
	return postgres.EventRecord{RepoKey: "r", TaskID: task, CloneID: "c", Developer: "d", Event: ev}
}

func ibTrans(seq int, id, from, to string) eventlog.Event {
	return projEv(seq, id, "transition", projTr(from, to))
}

func TestIngestBatchRollsBackOnFoldFailure(t *testing.T) {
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
	if _, err := c.Exec(ctx, `listen righq_events`); err != nil {
		t.Fatal(err)
	}
	calls := 0
	fold := func(evs []eventlog.Event, devs []string) (postgres.TaskRow, bool, error) {
		calls++
		if calls == 2 {
			// A timestamp Postgres cannot store makes the upsert fail for this task.
			row, _, foldErr := projection.Fold(evs, devs)
			if foldErr != nil {
				t.Fatal(foldErr)
			}
			row.Created = time.Date(300000, 1, 1, 0, 0, 0, 0, time.UTC)
			return row, true, nil
		}
		return projection.Fold(evs, devs)
	}
	recs := []postgres.EventRecord{
		ibRec("A", projEv(1, "A", "created", projCreatedKit)),
		ibRec("B", projEv(1, "B", "created", projCreatedKit)),
	}
	if _, _, err := s.IngestBatch(ctx, 1, recs, fold); err == nil {
		t.Fatal("want error")
	}
	var n, tasks int
	if err := c.QueryRow(ctx, `select (select count(*) from events), (select count(*) from tasks)`).Scan(&n, &tasks); err != nil {
		t.Fatal(err)
	}
	if n != 0 || tasks != 0 {
		t.Fatalf("events %d tasks %d", n, tasks)
	}
	tctx, tcancel := context.WithTimeout(ctx, 300*time.Millisecond)
	defer tcancel()
	if _, err := c.WaitForNotification(tctx); err == nil {
		t.Fatal("notification delivered")
	}
	// A clean call afterwards still works and notifies.
	if a, _, err := s.IngestBatch(ctx, 1, recs, projection.Fold); err != nil || a != 2 {
		t.Fatalf("accepted %d err %v", a, err)
	}
}

func TestIngestBatchConcurrentSameLog(t *testing.T) {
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
	rc, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close(ctx)

	states := []string{"planned", "implementing", "reviewing", "merged"}
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	done := make(chan struct{})
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for b := 0; b < 10; b++ {
				recs := []postgres.EventRecord{ibRec("T1", projEv(1, "T1", "created", projCreatedKit))}
				for k := 0; k < 4; k++ {
					n := 2 + (g+b*3+k*7)%30
					recs = append(recs, ibRec("T1", ibTrans(n, fmt.Sprintf("E%d", n), states[n%3], states[n%3+1])))
				}
				if _, _, err := s.IngestBatch(ctx, 1, recs, projection.Fold); err != nil {
					errs <- err
					return
				}
			}
		}()
	}

	samples := make(chan int, 1)
	go func() {
		n := 0
		defer func() { samples <- n }()
		for {
			select {
			case <-done:
				return
			default:
			}
			tx, err := rc.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
			if err != nil {
				errs <- err
				return
			}
			var ev, tc int
			err = tx.QueryRow(ctx, `select (select count(*) from events where repo_key='r' and task_id='T1'),
				(select event_count from tasks where repo_key='r' and task_id='T1')`).Scan(&ev, &tc)
			tx.Rollback(ctx)
			if errors.Is(err, pgx.ErrNoRows) {
				continue
			}
			if err != nil {
				// event_count is NULL while the task row does not exist yet
				if ev == 0 {
					continue
				}
				errs <- err
				return
			}
			n++
			if ev != tc {
				errs <- fmt.Errorf("reader saw %d events, event_count %d", ev, tc)
				return
			}
			time.Sleep(time.Millisecond)
		}
	}()

	wg.Wait()
	close(done)
	if got := <-samples; got < 50 {
		t.Fatalf("reader took %d samples, want at least 50", got)
	}
	select {
	case err := <-errs:
		t.Fatal(err)
	default:
	}

	var stored, distinct int
	var maxPos int64
	if err := c.QueryRow(ctx, `select count(*), count(distinct id), max(pos) from events where repo_key='r' and task_id='T1'`).
		Scan(&stored, &distinct, &maxPos); err != nil {
		t.Fatal(err)
	}
	if stored != distinct {
		t.Fatalf("stored %d distinct %d", stored, distinct)
	}
	row, err := s.TaskRowByKey(ctx, 1, "r", "T1")
	if err != nil {
		t.Fatal(err)
	}
	if row.EventCount != stored || row.LastPos != maxPos {
		t.Fatalf("event_count %d last_pos %d, stored %d max pos %d", row.EventCount, row.LastPos, stored, maxPos)
	}
	evs, err := s.TaskEvents(ctx, 1, "r", "T1")
	if err != nil {
		t.Fatal(err)
	}
	want, _, foldErr := projection.Fold(evs, []string{"d"})
	if foldErr != nil {
		t.Fatal(foldErr)
	}
	got := projTrans(t, c)
	if len(got) != len(want.Transitions) {
		t.Fatalf("transitions %d, fold %d", len(got), len(want.Transitions))
	}
	for i := range got {
		if got[i].ID != want.Transitions[i].EventID {
			t.Fatalf("transition %d: %s vs %s", i, got[i].ID, want.Transitions[i].EventID)
		}
	}
}

func TestIngestBatchOppositeOrderNoDeadlock(t *testing.T) {
	dsn := pgtest.DSN(t)
	s := pgtest.Open(t, dsn)
	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	tctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	batch := func(i int, first, second string) []postgres.EventRecord {
		recs := []postgres.EventRecord{
			ibRec(first, projEv(1, first, "created", projCreatedKit)),
			ibRec(second, projEv(1, second, "created", projCreatedKit)),
		}
		if i > 0 {
			recs = append(recs,
				ibRec(first, ibTrans(1+i, fmt.Sprintf("%s-%d-%s", first, i, first), "planned", "implementing")),
				ibRec(second, ibTrans(1+i, fmt.Sprintf("%s-%d-%s", first, i, second), "planned", "implementing")))
		}
		return recs
	}
	for i := 0; i < 50; i++ {
		var wg sync.WaitGroup
		errs := make(chan error, 2)
		for _, o := range [][2]string{{"T1", "T2"}, {"T2", "T1"}} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if _, _, err := s.IngestBatch(tctx, 1, batch(i, o[0], o[1]), projection.Fold); err != nil {
					errs <- err
				}
			}()
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Fatalf("iteration %d: %v", i, err)
		}
	}
	for _, id := range []string{"T1", "T2"} {
		before, err := s.TaskRowByKey(ctx, 1, "r", id)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.RefreshTask(ctx, 1, "r", id, projection.Fold); err != nil {
			t.Fatal(err)
		}
		after, err := s.TaskRowByKey(ctx, 1, "r", id)
		if err != nil {
			t.Fatal(err)
		}
		if before.EventCount != after.EventCount || before.LastPos != after.LastPos ||
			before.State != after.State || !before.Updated.Equal(after.Updated) || len(before.Transitions) != len(after.Transitions) {
			t.Fatalf("%s: row differs from a final refresh: %+v vs %+v", id, before, after)
		}
	}
}

func TestFoldErrorPreservesProjection(t *testing.T) {
	s := pgtest.New(t)
	a := ibRec("T1", projEv(1, "T1", "created", projCreatedKit))
	b := ibRec("T1", projEv(2, "E2", "transition", projTr("planned", "implementing")))
	if _, _, err := s.IngestBatch(ctx, 1, []postgres.EventRecord{a}, projection.Fold); err != nil {
		t.Fatal(err)
	}
	fail := errors.New("document encoding failed")
	broken := func([]eventlog.Event, []string) (postgres.TaskRow, bool, error) {
		return postgres.TaskRow{}, false, fail
	}
	if _, _, err := s.IngestBatch(ctx, 1, []postgres.EventRecord{a, b}, broken); !errors.Is(err, fail) || !strings.Contains(err.Error(), `realm 1 repo "r" task "T1"`) {
		t.Fatal(err)
	}
	row, err := s.TaskRowByKey(ctx, 1, "r", "T1")
	if err != nil || row.State != "planned" {
		t.Fatal(row.State, err)
	}
	if n, d, err := s.IngestBatch(ctx, 1, []postgres.EventRecord{a, b}, projection.Fold); err != nil || n != 1 || d != 1 {
		t.Fatal(n, d, err)
	}
}
