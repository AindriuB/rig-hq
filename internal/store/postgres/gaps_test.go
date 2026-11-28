package postgres_test

import (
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
