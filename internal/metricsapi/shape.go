package metricsapi

import (
	"sort"
	"time"

	"github.com/AindriuB/rig-hq/internal/store/postgres"
)

// bucketKey is the layout of FlowRow keys of the bucket aggregate.
const bucketKey = "2006-01-02T15:04:05Z"

func groupKeys(rows []postgres.FlowRow) []string {
	seen := map[string]bool{}
	var keys []string
	for _, r := range rows {
		if !seen[r.Key] {
			seen[r.Key] = true
			keys = append(keys, r.Key)
		}
	}
	sort.Strings(keys)
	return keys
}

func rowsOf(rows []postgres.FlowRow, key string) []postgres.FlowRow {
	var out []postgres.FlowRow
	for _, r := range rows {
		if r.Key == key {
			out = append(out, r)
		}
	}
	return out
}

// stats is {count, p50, p85, p95, mean}; with no observations the rest are null.
func stats(r *postgres.FlowRow) map[string]any {
	if r == nil || r.Count == 0 {
		return map[string]any{"count": 0, "p50": nil, "p85": nil, "p95": nil, "mean": nil}
	}
	return map[string]any{"count": r.Count, "p50": r.P50, "p85": r.P85, "p95": r.P95, "mean": r.Mean}
}

// members renders the metrics of one scope's rows; withStates adds timeInState.
func members(rows []postgres.FlowRow, withStates bool) map[string]any {
	var thr, cyc, lead *postgres.FlowRow
	states := map[string]any{}
	for i := range rows {
		r := &rows[i]
		switch r.Metric {
		case postgres.FlowThroughput:
			thr = r
		case postgres.FlowCycle:
			cyc = r
		case postgres.FlowLead:
			lead = r
		case postgres.FlowState:
			states[r.State] = map[string]any{"p50": r.P50, "total": r.Sum}
		}
	}
	var n int64
	if thr != nil {
		n = thr.Count
	}
	m := map[string]any{"throughput": n, "cycleTime": stats(cyc), "leadTime": stats(lead)}
	if withStates {
		m["timeInState"] = states
	}
	return m
}

type span struct{ start, end, key time.Time }

// bucketSpans lists every UTC day or Monday-based week that meets [from, to),
// clipped to it. The start is the aggregate key before clipping.
func bucketSpans(from, to time.Time, kind string) []span {
	b := time.Date(from.Year(), from.Month(), from.Day(), 0, 0, 0, 0, time.UTC)
	step := 24 * time.Hour
	if kind == "week" {
		b = b.AddDate(0, 0, -((int(b.Weekday()) + 6) % 7))
		step = 7 * 24 * time.Hour
	}
	var out []span
	for ; b.Before(to); b = b.Add(step) {
		s, e := b, b.Add(step)
		if s.Before(from) {
			s = from
		}
		if e.After(to) {
			e = to
		}
		out = append(out, span{start: s, end: e, key: b})
	}
	return out
}
