package ingest

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/AindriuB/rig-hq/internal/store/postgres"
)

func TestGapSummaryBoundaries(t *testing.T) {
	for _, n := range []int{4095, 4096, 4097} {
		r := result{Accepted: 1}
		r.summarize("r", []postgres.LogGaps{{Missing: make([]postgres.SeqRange, n)}})
		if len(r.Gaps[0].Missing) != min(n, 4096) || r.GapsTruncated != (n > 4096) {
			t.Fatal(n)
		}
	}
	var groups []postgres.LogGaps
	for i := range 256 {
		g := postgres.LogGaps{Task: strings.Repeat("<", 127) + string(rune(i)), Missing: make([]postgres.SeqRange, 16)}
		for j := range g.Missing {
			g.Missing[j] = postgres.SeqRange{From: 2000000000, To: 2000000001}
		}
		groups = append(groups, g)
	}
	r := result{Duplicates: 1}
	r.summarize(strings.Repeat("&", 512), groups)
	b, err := json.Marshal(r)
	if err != nil || len(b) >= 1<<20 || !r.GapsTruncated || len(r.Gaps) == 0 {
		t.Fatal(len(b), err)
	}
}
