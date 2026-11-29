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
	"github.com/AindriuB/rig-hq/internal/projection"
	"github.com/AindriuB/rig-hq/internal/store/postgres"
	"github.com/AindriuB/rig-hq/internal/store/postgres/pgtest"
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
	none := func([]eventlog.Event, []string) (postgres.TaskRow, bool) { return postgres.TaskRow{}, false }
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
	blocking := func(evs []eventlog.Event, devs []string) (postgres.TaskRow, bool) {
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

// BenchmarkRefreshTask refreshes one log of 1 created, 200 transitions and 299
// field events.
func BenchmarkRefreshTask(b *testing.B) {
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
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := s.RefreshTask(ctx, 1, "r", "T1", projection.Fold); err != nil {
			b.Fatal(err)
		}
	}
}
