package postgres_test

import (
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/AindriuB/rig-hq/internal/config"
	"github.com/AindriuB/rig-hq/internal/projection"
	"github.com/AindriuB/rig-hq/internal/store/postgres"
	"github.com/AindriuB/rig-hq/internal/store/postgres/pgtest"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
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

// bulkClosed inserts n closed tasks with a created and a closing transition each.
func bulkClosed(t *testing.T, s *postgres.Store, dsn string, n int) {
	t.Helper()
	c, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(ctx)
	if _, err := c.Exec(ctx, `insert into tasks (realm_id, repo_key, task_id, state, workflow_name, created, updated, doc, started_at, closed_at)
		select 1, 'r', 'B' || g, 'merged', 'kit-loop', '2026-11-01', '2026-11-20', ''::bytea,
		       '2026-11-02'::timestamptz + g * interval '1 minute', '2026-11-10'::timestamptz + g * interval '1 minute'
		from generate_series(1, $1) g`, n); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Exec(ctx, `insert into task_transitions (realm_id, repo_key, task_id, seq, event_id, at, from_state, to_state, developer)
		select 1, 'r', 'B' || g, 1, 'B' || g || '-1', '2026-11-01'::timestamptz + g * interval '1 minute', '', 'planned', 'ann' from generate_series(1, $1) g
		union all
		select 1, 'r', 'B' || g, 2, 'B' || g || '-2', '2026-11-10'::timestamptz + g * interval '1 minute', 'planned', 'merged', 'bob' from generate_series(1, $1) g`, n); err != nil {
		t.Fatal(err)
	}
}

func isTimeout(err error) bool {
	var pe *pgconn.PgError
	return errors.As(err, &pe) && pe.Code == "57014"
}

func TestMetricsStatementTimeout(t *testing.T) {
	dsn := pgtest.DSN(t)
	s := pgtest.Open(t, dsn)
	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	bulkClosed(t, s, dsn, 2500)

	restore := postgres.SetMetricsTimeout(time.Millisecond)
	f := postgres.FlowFilter{From: time.Date(2025, 11, 30, 0, 0, 0, 0, time.UTC), To: time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC),
		GroupBy: "team", Bucket: "day"}
	if _, err := s.FlowMetrics(ctx, 1, f); !isTimeout(err) {
		t.Fatalf("FlowMetrics: %v", err)
	}
	now := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
	if _, err := s.OpenStateAges(ctx, 1, postgres.StateFilter{}, now, func(string, string) bool { return false }); !isTimeout(err) {
		t.Fatalf("OpenStateAges: %v", err)
	}
	restore()

	// with the default the same calls succeed
	if res, err := s.FlowMetrics(ctx, 1, f); err != nil || rowOf(res.Total, postgres.FlowThroughput, "") == nil {
		t.Fatalf("default timeout: %v", err)
	}
}

func TestMetricsTimeoutDoesNotLeakToPool(t *testing.T) {
	dsn := pgtest.DSN(t) + "&pool_max_conns=1"
	s := pgtest.Open(t, dsn)
	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	before, err := s.PooledStatementTimeout(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.FlowMetrics(ctx, 1, metricsWindow()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.OpenStateAges(ctx, 1, postgres.StateFilter{}, time.Now(), func(string, string) bool { return false }); err != nil {
		t.Fatal(err)
	}
	after, err := s.PooledStatementTimeout(ctx)
	if err != nil || after != before || after == "10s" {
		t.Fatalf("before %q after %q: %v", before, after, err)
	}
}
