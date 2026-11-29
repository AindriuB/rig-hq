package postgres_test

import (
	"reflect"
	"testing"

	"github.com/AindriuB/rig-hq/internal/store/postgres"
	"github.com/AindriuB/rig-hq/internal/store/postgres/pgtest"
)

func TestTaskLogs(t *testing.T) {
	s := pgtest.New(t)
	var recs []postgres.EventRecord
	add := func(repo, task, id string, seq int) {
		recs = append(recs, postgres.EventRecord{RepoKey: repo, TaskID: task, CloneID: "c", Developer: "d",
			Event: projEv(seq, id, "note", `{"text":"x"}`)})
	}
	add("b", "T2", "e1", 1)
	add("b", "T2", "e2", 2)
	add("b", "T1", "e3", 1)
	add("a", "T9", "e4", 1)
	add("a", "", "e5", 1)
	if _, _, err := s.AppendEvents(ctx, 1, recs); err != nil {
		t.Fatal(err)
	}
	all, err := s.TaskLogs(ctx, 1, "")
	if err != nil {
		t.Fatal(err)
	}
	want := []postgres.TaskLog{{"a", "T9"}, {"b", "T1"}, {"b", "T2"}}
	if !reflect.DeepEqual(all, want) {
		t.Fatalf("%v", all)
	}
	one, _ := s.TaskLogs(ctx, 1, "b")
	if !reflect.DeepEqual(one, want[1:]) {
		t.Fatalf("%v", one)
	}
	none, err := s.TaskLogs(ctx, 1, "zz")
	if err != nil || len(none) != 0 {
		t.Fatalf("%v %v", none, err)
	}
}
