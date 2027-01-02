package postgres_test

import (
	"fmt"
	"reflect"
	"testing"

	"github.com/AindriuB/rig-hq/internal/store/postgres"
	"github.com/AindriuB/rig-hq/internal/store/postgres/pgtest"
)

func TestGaps(t *testing.T) {
	s := pgtest.New(t)
	put := func(repo, task string, seqs ...int) {
		t.Helper()
		var recs []postgres.EventRecord
		for _, q := range seqs {
			e := projEv(q, repo+task+string(rune('a'+q)), "note", `{}`)
			recs = append(recs, postgres.EventRecord{RepoKey: repo, TaskID: task, CloneID: "c", Developer: "d", Event: e})
		}
		if _, _, err := s.AppendEvents(ctx, 1, recs); err != nil {
			t.Fatal(err)
		}
	}
	put("r", "T1", 2, 3, 6, 9)
	put("r", "", 1, 2)
	put("r", "T3", 1, 2, 3)
	cases := []struct {
		name, repo, task string
		realm            int64
		want             []postgres.SeqRange
	}{
		{"leading and inner", "r", "T1", 1, []postgres.SeqRange{{1, 1}, {4, 5}, {7, 8}}},
		{"repo notes complete", "r", "", 1, []postgres.SeqRange{}},
		{"complete", "r", "T3", 1, []postgres.SeqRange{}},
		{"no events", "r", "nope", 1, []postgres.SeqRange{}},
		{"other realm", "r", "T1", 2, []postgres.SeqRange{}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := s.Gaps(ctx, c.realm, c.repo, c.task)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, c.want) {
				t.Fatalf("got %v want %v", got, c.want)
			}
		})
	}
}

func BenchmarkGroupedGaps(b *testing.B) {
	s := pgtest.New(b)
	var tasks []string
	var recs []postgres.EventRecord
	for i := range 256 {
		task := fmt.Sprintf("T%03d", 255-i)
		if i == 0 {
			task = ""
		}
		tasks = append(tasks, task)
		for j, seq := range []int{2, 2, 4} {
			id := fmt.Sprintf("E%d-%d", i, j)
			recs = append(recs, ibRec(task, projEv(seq, id, "note", `{}`)))
		}
	}
	if _, _, err := s.AppendEvents(ctx, 1, recs); err != nil {
		b.Fatal(err)
	}
	for _, n := range []int{1, 16, 256} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			for b.Loop() {
				groups, err := s.GapsForLogs(ctx, 1, "r", tasks[:n], 4097)
				if err != nil || len(groups) != n || groups[n-1].Task != tasks[n-1] || len(groups[n-1].Missing) != 2 {
					b.Fatal(n, err)
				}
			}
		})
	}
}

func TestGroupedGapsKeepRequestOrderAndLimit(t *testing.T) {
	s := pgtest.New(t)
	var recs []postgres.EventRecord
	for i, task := range []string{"A", "", "B"} {
		for j, seq := range []int{2, 2, 4} {
			id := fmt.Sprintf("E%d-%d", i, j)
			recs = append(recs, ibRec(task, projEv(seq, id, "note", `{}`)))
		}
	}
	if _, _, err := s.AppendEvents(ctx, 1, recs); err != nil {
		t.Fatal(err)
	}
	got, err := s.GapsForLogs(ctx, 1, "r", []string{"B", "", "A"}, 3)
	want := []postgres.LogGaps{{Task: "B", Missing: []postgres.SeqRange{{1, 1}, {3, 3}}}, {Task: "", Missing: []postgres.SeqRange{{1, 1}}}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatal(got, err)
	}
}
