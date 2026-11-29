package postgres_test

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/AindriuB/rig-hq/internal/config"
	"github.com/AindriuB/rig-hq/internal/projection"
	"github.com/AindriuB/rig-hq/internal/store/postgres"
	"github.com/AindriuB/rig-hq/internal/store/postgres/pgtest"
)

func TestMetricsSourceShape(t *testing.T) {
	b, err := os.ReadFile("metrics.go")
	if err != nil {
		t.Fatal(err)
	}
	src := string(b)
	if !strings.Contains(src, "percentile_cont") || !strings.Contains(src, "team_repos") {
		t.Fatal("metrics.go must use percentile_cont and the team_repos visibility predicate")
	}
	if strings.Contains(src, "task_counters") || strings.Contains(src, "usage.") {
		t.Fatal("metrics.go must not read task_counters or usage counters")
	}
}

func metricsTask(t *testing.T) *postgres.Store {
	t.Helper()
	s := pgtest.New(t)
	projAppend(t, s, "ann", projEv(1, "T1", "created", projCreatedKit))
	projAppend(t, s, "ann", projEv(2, "E2", "transition", projTr("planned", "implementing")))
	projAppend(t, s, "bob", projEv(4, "E3", "transition", projTr("implementing", "merged")))
	if err := s.RefreshTask(ctx, 1, "r", "T1", projection.Fold); err != nil {
		t.Fatal(err)
	}
	return s
}

func metricsWindow() postgres.FlowFilter {
	return postgres.FlowFilter{From: time.Date(2026, 11, 28, 0, 0, 0, 0, time.UTC), To: time.Date(2026, 11, 29, 0, 0, 0, 0, time.UTC)}
}

func rowOf(rows []postgres.FlowRow, metric, state string) *postgres.FlowRow {
	for i := range rows {
		if rows[i].Metric == metric && rows[i].State == state {
			return &rows[i]
		}
	}
	return nil
}

func TestFlowMetricsTotals(t *testing.T) {
	s := metricsTask(t)
	res, err := s.FlowMetrics(ctx, 1, metricsWindow())
	if err != nil {
		t.Fatal(err)
	}
	// events are at 10:01, 10:02 and 10:04: cycle 2m, lead 3m, planned 1m, implementing 2m
	cases := []struct {
		metric, state string
		count         int64
		p50           float64
	}{{postgres.FlowThroughput, "", 1, 1}, {postgres.FlowCycle, "", 1, 120}, {postgres.FlowLead, "", 1, 180},
		{postgres.FlowState, "planned", 1, 60}, {postgres.FlowState, "implementing", 1, 120}}
	for _, c := range cases {
		r := rowOf(res.Total, c.metric, c.state)
		if r == nil || r.Count != c.count || r.P50 == nil || *r.P50 != c.p50 || r.Sum != c.p50*float64(c.count) {
			t.Errorf("%s/%s: %+v", c.metric, c.state, r)
		}
	}
	if len(res.Total) != 5 || res.Groups != nil || res.Buckets != nil {
		t.Errorf("rows %+v", res)
	}
}

func TestFlowMetricsDeveloperGroups(t *testing.T) {
	s := metricsTask(t)
	f := metricsWindow()
	f.GroupBy = "developer"
	res, err := s.FlowMetrics(ctx, 1, f)
	if err != nil {
		t.Fatal(err)
	}
	var ann, bob []postgres.FlowRow
	for _, r := range res.Groups {
		switch r.Key {
		case "ann":
			ann = append(ann, r)
		case "bob":
			bob = append(bob, r)
		}
	}
	if len(ann) != 4 || len(bob) != 1 || rowOf(bob, postgres.FlowThroughput, "") == nil {
		t.Fatalf("ann %+v bob %+v", ann, bob)
	}
}

func TestFlowMetricsEmptyTeamsSeeNothing(t *testing.T) {
	s := metricsTask(t)
	f := metricsWindow()
	f.Teams = []string{}
	res, err := s.FlowMetrics(ctx, 1, f)
	if err != nil || len(res.Total) != 0 {
		t.Fatalf("%v %+v", err, res)
	}
}

func TestFlowMetricsBucketKeys(t *testing.T) {
	s := metricsTask(t)
	f := metricsWindow()
	f.Bucket = "week"
	res, err := s.FlowMetrics(ctx, 1, f)
	if err != nil {
		t.Fatal(err)
	}
	// 2026-11-28 is a Saturday: its week starts Monday 2026-11-23
	if len(res.Buckets) != 3 || res.Buckets[0].Key != "2026-11-23T00:00:00Z" || rowOf(res.Buckets, postgres.FlowState, "planned") != nil {
		t.Fatalf("%+v", res.Buckets)
	}
}

func TestOpenStateAgesFinalAndDeveloper(t *testing.T) {
	s := pgtest.New(t)
	projAppend(t, s, "ann", projEv(1, "T1", "created", projCreatedKit))
	projAppend(t, s, "bob", projEv(2, "E2", "transition", projTr("planned", "implementing")))
	if err := s.RefreshTask(ctx, 1, "r", "T1", projection.Fold); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 11, 28, 10, 12, 0, 0, time.UTC) // 10 minutes after the implementing event
	fs := config.FinalStates{}
	got, err := s.OpenStateAges(ctx, 1, postgres.StateFilter{}, now, fs.IsFinal)
	if err != nil || len(got) != 1 || got[0].State != "implementing" || got[0].Count != 1 || got[0].P50 != 600 || got[0].Max != 600 {
		t.Fatalf("%v %+v", err, got)
	}
	got, _ = s.OpenStateAges(ctx, 1, postgres.StateFilter{Developer: "ann"}, now, fs.IsFinal)
	if len(got) != 1 {
		t.Fatalf("created-row developer %+v", got)
	}
	got, _ = s.OpenStateAges(ctx, 1, postgres.StateFilter{Developer: "bob"}, now, fs.IsFinal)
	if len(got) != 0 {
		t.Fatalf("bob %+v", got)
	}
	all := func(string, string) bool { return true }
	got, _ = s.OpenStateAges(ctx, 1, postgres.StateFilter{}, now, all)
	if len(got) != 0 {
		t.Fatalf("all final %+v", got)
	}
	got, _ = s.OpenStateAges(ctx, 1, postgres.StateFilter{Teams: []string{}}, now, fs.IsFinal)
	if len(got) != 0 {
		t.Fatalf("empty teams %+v", got)
	}
}
