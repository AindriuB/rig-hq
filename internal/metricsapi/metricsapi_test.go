package metricsapi_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/AindriuB/rig-eventlog"
	"github.com/AindriuB/rig-hq/internal/auth"
	"github.com/AindriuB/rig-hq/internal/config"
	"github.com/AindriuB/rig-hq/internal/metricsapi"
	"github.com/AindriuB/rig-hq/internal/projection"
	"github.com/AindriuB/rig-hq/internal/store/postgres"
	"github.com/AindriuB/rig-hq/internal/store/postgres/pgtest"
	"github.com/jackc/pgx/v5/pgconn"
)

var (
	ctx = context.Background()
	now = time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
)

func day(d int, hm ...int) time.Time {
	h, m := 0, 0
	if len(hm) > 0 {
		h = hm[0]
	}
	if len(hm) > 1 {
		m = hm[1]
	}
	return time.Date(2026, 11, d, h, m, 0, 0, time.UTC)
}

// fold is the projection the test server was built with.
var fold = projection.Fold

type authn struct{}

func (authn) Authenticate(_ context.Context, tok string) (auth.Principal, error) {
	switch tok {
	case "admin":
		return auth.Principal{Subject: "root", RealmID: 1, Scopes: []string{auth.ScopeRead, auth.ScopeAdmin}}, nil
	case "org":
		return auth.Principal{Subject: "ola", RealmID: 1, Scopes: []string{auth.ScopeRead, auth.ScopeReadOrg}}, nil
	case "t1":
		return auth.Principal{Subject: "tess", RealmID: 1, Scopes: []string{auth.ScopeRead}}, nil
	case "noscope":
		return auth.Principal{Subject: "tess", RealmID: 1}, nil
	}
	return auth.Principal{}, auth.ErrInvalidToken
}

func server(t *testing.T) (*postgres.Store, http.Handler) {
	return serverFS(t, config.FinalStates{})
}

func serverFS(t *testing.T, fs config.FinalStates) (*postgres.Store, http.Handler) {
	t.Helper()
	s := pgtest.New(t)
	fold = projection.Folder(fs)
	mux := http.NewServeMux()
	for _, r := range metricsapi.Routes(metricsapi.Deps{Store: s, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Now: func() time.Time { return now }, FinalStates: fs}) {
		mux.Handle(r.Pattern, r.Handler)
	}
	return s, auth.Middleware(authn{})(mux)
}

func do(t *testing.T, h http.Handler, tok, path string, hdr ...string) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	req := httptest.NewRequest("GET", path, nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var m map[string]any
	if rec.Code != http.StatusNotModified {
		if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
			t.Fatalf("%s: %v: %s", path, err, rec.Body)
		}
	}
	return rec, m
}

func get(t *testing.T, h http.Handler, tok, path string) (int, map[string]any) {
	t.Helper()
	rec, m := do(t, h, tok, path)
	return rec.Code, m
}

// step is one state a task enters, at a time, by a developer; the first is its creation.
type step struct {
	state string
	at    time.Time
	dev   string
}

func st(state string, at time.Time, dev string) step { return step{state, at, dev} }

func addTask(t *testing.T, s *postgres.Store, repo, id string, steps ...step) {
	t.Helper()
	for i, p := range steps {
		e := eventlog.Event{V: 1, ID: id + "-" + fmt.Sprint(i), Seq: i + 1, Actor: "a", Time: p.at}
		if i == 0 {
			e.ID, e.Kind = id, "created"
			e.Data = json.RawMessage(fmt.Sprintf(`{"short":"s","slug":"%s","title":"T","state":%q,"workflow":{"name":"kit-loop","version":1}}`, id, p.state))
		} else {
			e.Kind = "transition"
			e.Data = json.RawMessage(fmt.Sprintf(`{"from":%q,"to":%q}`, steps[i-1].state, p.state))
		}
		rec := postgres.EventRecord{RepoKey: repo, TaskID: id, CloneID: "c", Developer: p.dev, Event: e}
		if _, _, err := s.AppendEvents(ctx, 1, []postgres.EventRecord{rec}); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.RefreshTask(ctx, 1, repo, id, fold); err != nil {
		t.Fatal(err)
	}
}

// path digs into nested JSON objects.
func path(m map[string]any, keys ...string) any {
	var v any = m
	for _, k := range keys {
		mm, ok := v.(map[string]any)
		if !ok {
			return nil
		}
		v = mm[k]
	}
	return v
}

func win(from, to int) string {
	return fmt.Sprintf("from=2026-11-%02dT00:00:00Z&to=2026-11-%02dT00:00:00Z", from, to)
}

// fixtureA is the task of AC1: planned 11-01, implementing 11-02, merged 11-04.
func fixtureA(t *testing.T, s *postgres.Store) {
	addTask(t, s, "r", "A", st("planned", day(1), "ann"), st("implementing", day(2), "ann"), st("merged", day(4), "bob"))
}

func TestFlowFixture(t *testing.T) {
	s, h := server(t)
	fixtureA(t, s)
	code, m := get(t, h, "admin", "/v1/metrics/flow?"+win(1, 5))
	if code != 200 {
		t.Fatalf("%d %v", code, m)
	}
	if path(m, "total", "throughput") != 1.0 || path(m, "total", "cycleTime", "p50") != 172800.0 ||
		path(m, "total", "leadTime", "p50") != 259200.0 || path(m, "total", "cycleTime", "count") != 1.0 {
		t.Fatalf("total %v", m["total"])
	}
	tis := path(m, "total", "timeInState").(map[string]any)
	if path(tis, "planned", "total") != 86400.0 || path(tis, "implementing", "total") != 172800.0 {
		t.Fatalf("timeInState %v", tis)
	}
	if _, ok := tis["merged"]; ok || len(tis) != 2 {
		t.Fatalf("merged key %v", tis)
	}
	if path(m, "window", "from") != "2026-11-01T00:00:00Z" || path(m, "window", "to") != "2026-11-05T00:00:00Z" {
		t.Fatalf("window %v", m["window"])
	}
	if !reflect.DeepEqual(m["groups"], []any{}) || !reflect.DeepEqual(m["buckets"], []any{}) {
		t.Fatalf("groups/buckets %v %v", m["groups"], m["buckets"])
	}
}

func TestFlowEmptyStatsAreNull(t *testing.T) {
	_, h := server(t)
	_, m := get(t, h, "admin", "/v1/metrics/flow?"+win(1, 5))
	want := map[string]any{"count": 0.0, "p50": nil, "p85": nil, "p95": nil, "mean": nil}
	if !reflect.DeepEqual(path(m, "total", "cycleTime"), want) || path(m, "total", "throughput") != 0.0 {
		t.Fatalf("%v", m["total"])
	}
}

func TestFlowStatsPercentiles(t *testing.T) {
	s, h := server(t)
	for i, d := range []int{1, 2, 3, 4} { // cycle times of 1..4 days
		addTask(t, s, "r", fmt.Sprint("T", i), st("planned", day(1), "ann"), st("implementing", day(1), "ann"), st("merged", day(1+d), "ann"))
	}
	_, m := get(t, h, "admin", "/v1/metrics/flow?"+win(1, 10))
	c := path(m, "total", "cycleTime").(map[string]any)
	if c["count"] != 4.0 || c["p50"] != 2.5*86400 || c["mean"] != 2.5*86400 || c["p95"] != 3.85*86400 || c["p85"] != 3.55*86400 {
		t.Fatalf("%v", c)
	}
}

func TestFlowWindowEdges(t *testing.T) {
	s, h := server(t)
	addTask(t, s, "r", "atTo", st("planned", day(1), "a"), st("implementing", day(2), "a"), st("merged", day(5), "a"))
	addTask(t, s, "r", "atFrom", st("planned", day(1), "a"), st("implementing", day(2), "a"), st("merged", day(3), "a"))
	_, m := get(t, h, "admin", "/v1/metrics/flow?"+win(3, 5))
	if path(m, "total", "throughput") != 1.0 || path(m, "total", "cycleTime", "p50") != 86400.0 {
		t.Fatalf("%v", m["total"])
	}
}

func TestFlowStoppedInterval(t *testing.T) {
	s, h := server(t)
	addTask(t, s, "r", "S", st("planned", day(1), "a"), st("implementing", day(2), "a"),
		st("stopped", day(3), "a"), st("implementing", day(4), "a"), st("merged", day(5), "a"))
	_, m := get(t, h, "admin", "/v1/metrics/flow?"+win(1, 6))
	tis := path(m, "total", "timeInState")
	if path(m, "total", "cycleTime", "p50") != 3*86400.0 || path(tis.(map[string]any), "stopped", "total") != 86400.0 ||
		path(tis.(map[string]any), "implementing", "total") != 2*86400.0 {
		t.Fatalf("%v", m["total"])
	}
}

func seedTeams(t *testing.T, s *postgres.Store) {
	t.Helper()
	for _, n := range []string{"t1", "t2"} {
		if err := s.CreateTeam(ctx, 1, n); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.AddMember(ctx, 1, "t1", "tess"); err != nil {
		t.Fatal(err)
	}
	for _, tr := range [][2]string{{"t1", "r"}, {"t2", "r"}, {"t2", "r2"}} {
		if err := s.MapRepo(ctx, 1, tr[0], tr[1]); err != nil {
			t.Fatal(err)
		}
	}
}

func keys(m map[string]any, field string) []string {
	var out []string
	for _, g := range m[field].([]any) {
		out = append(out, g.(map[string]any)["key"].(string))
	}
	return out
}

func TestFlowGroupByTeam(t *testing.T) {
	s, h := server(t)
	seedTeams(t, s)
	fixtureA(t, s)
	addTask(t, s, "r2", "B", st("planned", day(1), "a"), st("implementing", day(2), "a"), st("merged", day(3), "a"))
	q := "/v1/metrics/flow?group_by=team&" + win(1, 5)
	_, m := get(t, h, "org", q)
	if !reflect.DeepEqual(keys(m, "groups"), []string{"t1", "t2"}) || path(m, "total", "throughput") != 2.0 {
		t.Fatalf("org %v", m)
	}
	g := m["groups"].([]any)
	if path(g[0].(map[string]any), "throughput") != 1.0 || path(g[1].(map[string]any), "throughput") != 2.0 {
		t.Fatalf("group counts %v", g)
	}
	_, m = get(t, h, "t1", q)
	if !reflect.DeepEqual(keys(m, "groups"), []string{"t1"}) || path(m, "total", "throughput") != 1.0 {
		t.Fatalf("t1 %v", m)
	}
	_, m = get(t, h, "admin", q)
	if !reflect.DeepEqual(keys(m, "groups"), []string{"t1", "t2"}) {
		t.Fatalf("admin %v", m)
	}
	_, m = get(t, h, "org", q+"&team=t2")
	if !reflect.DeepEqual(keys(m, "groups"), []string{"t2"}) || path(m, "total", "throughput") != 2.0 {
		t.Fatalf("team filter %v", m)
	}
}

func TestFlowScopedTotals(t *testing.T) {
	s, h := server(t)
	seedTeams(t, s)
	fixtureA(t, s)
	addTask(t, s, "hidden", "H", st("planned", day(1), "a"), st("implementing", day(2), "a"), st("merged", day(3), "a"))
	for tok, want := range map[string]float64{"t1": 1, "org": 2, "admin": 2} {
		_, m := get(t, h, tok, "/v1/metrics/flow?"+win(1, 5))
		if path(m, "total", "throughput") != want {
			t.Errorf("%s: %v", tok, m["total"])
		}
	}
}

func TestFlowDeveloperSplit(t *testing.T) {
	s, h := server(t)
	fixtureA(t, s) // created by ann, merged by bob
	_, m := get(t, h, "admin", "/v1/metrics/flow?group_by=developer&"+win(1, 5))
	if !reflect.DeepEqual(keys(m, "groups"), []string{"ann", "bob"}) {
		t.Fatalf("%v", m["groups"])
	}
	g := m["groups"].([]any)
	ann, bob := g[0].(map[string]any), g[1].(map[string]any)
	if ann["throughput"] != 0.0 || path(ann, "cycleTime", "count") != 1.0 || path(ann, "leadTime", "count") != 1.0 ||
		bob["throughput"] != 1.0 || path(bob, "cycleTime", "count") != 0.0 {
		t.Fatalf("ann %v bob %v", ann, bob)
	}
	if len(path(ann, "timeInState").(map[string]any)) != 2 || len(path(bob, "timeInState").(map[string]any)) != 0 {
		t.Fatalf("timeInState %v %v", ann, bob)
	}
	_, m = get(t, h, "admin", "/v1/metrics/flow?developer=ann&"+win(1, 5))
	if path(m, "total", "throughput") != 0.0 || path(m, "total", "cycleTime", "count") != 1.0 {
		t.Fatalf("developer=ann %v", m["total"])
	}
	_, m = get(t, h, "admin", "/v1/metrics/flow?developer=bob&"+win(1, 5))
	if path(m, "total", "throughput") != 1.0 || path(m, "total", "cycleTime", "count") != 0.0 {
		t.Fatalf("developer=bob %v", m["total"])
	}
	_, m = get(t, h, "admin", "/v1/metrics/flow?developer=nobody&group_by=developer&"+win(1, 5))
	if path(m, "total", "throughput") != 0.0 || len(m["groups"].([]any)) != 0 {
		t.Fatalf("developer=nobody %v", m)
	}
}

func TestFlowGroupByRepoAndRepoFilter(t *testing.T) {
	s, h := server(t)
	fixtureA(t, s)
	addTask(t, s, "r2", "B", st("planned", day(1), "a"), st("implementing", day(2), "a"), st("merged", day(3), "a"))
	_, m := get(t, h, "admin", "/v1/metrics/flow?group_by=repo&"+win(1, 5))
	if !reflect.DeepEqual(keys(m, "groups"), []string{"r", "r2"}) || path(m, "total", "throughput") != 2.0 {
		t.Fatalf("%v", m)
	}
	_, m = get(t, h, "admin", "/v1/metrics/flow?repo=r2&"+win(1, 5))
	if path(m, "total", "throughput") != 1.0 {
		t.Fatalf("repo filter %v", m["total"])
	}
	_, m = get(t, h, "admin", "/v1/metrics/flow?repo=nosuch&"+win(1, 5))
	if path(m, "total", "throughput") != 0.0 {
		t.Fatalf("unknown repo %v", m["total"])
	}
}

func TestFlowBuckets(t *testing.T) {
	s, h := server(t)
	addTask(t, s, "r", "A", st("planned", day(1), "a"), st("implementing", day(1), "a"), st("merged", day(2, 6), "a"))
	_, m := get(t, h, "admin", "/v1/metrics/flow?bucket=day&"+win(1, 4))
	b := m["buckets"].([]any)
	if len(b) != 3 {
		t.Fatalf("buckets %v", b)
	}
	var thr []float64
	for _, x := range b {
		thr = append(thr, x.(map[string]any)["throughput"].(float64))
	}
	if !reflect.DeepEqual(thr, []float64{0, 1, 0}) || path(b[1].(map[string]any), "cycleTime", "count") != 1.0 ||
		path(b[0].(map[string]any), "cycleTime", "p50") != nil {
		t.Fatalf("%v", b)
	}
	if b[1].(map[string]any)["start"] != "2026-11-02T00:00:00Z" || b[1].(map[string]any)["end"] != "2026-11-03T00:00:00Z" {
		t.Fatalf("span %v", b[1])
	}
}

func TestFlowWeekBuckets(t *testing.T) {
	s, h := server(t)
	addTask(t, s, "r", "A", st("planned", day(1), "a"), st("implementing", day(1), "a"), st("merged", day(10), "a"))
	_, m := get(t, h, "admin", "/v1/metrics/flow?bucket=week&from=2026-11-04T00:00:00Z&to=2026-11-12T00:00:00Z")
	b := m["buckets"].([]any)
	if len(b) != 2 {
		t.Fatalf("%v", b)
	}
	f, sec := b[0].(map[string]any), b[1].(map[string]any)
	if f["start"] != "2026-11-04T00:00:00Z" || f["end"] != "2026-11-09T00:00:00Z" ||
		sec["start"] != "2026-11-09T00:00:00Z" || sec["end"] != "2026-11-12T00:00:00Z" ||
		f["throughput"] != 0.0 || sec["throughput"] != 1.0 {
		t.Fatalf("%v", b)
	}
}

func TestFlowDefaultWindow(t *testing.T) {
	s, h := server(t)
	addTask(t, s, "r", "A", st("planned", day(1), "a"), st("implementing", day(2), "a"), st("merged", day(3), "a"))
	_, m := get(t, h, "admin", "/v1/metrics/flow")
	if path(m, "window", "to") != "2026-11-28T12:00:00Z" || path(m, "window", "from") != "2026-10-29T12:00:00Z" || path(m, "total", "throughput") != 1.0 {
		t.Fatalf("%v", m)
	}
	_, m = get(t, h, "admin", "/v1/metrics/flow?to=2026-11-20T00:00:00Z")
	if path(m, "window", "from") != "2026-10-21T00:00:00Z" {
		t.Fatalf("to only %v", m["window"])
	}
	_, m = get(t, h, "admin", "/v1/metrics/flow?from=2026-11-10T00:00:00Z")
	if path(m, "window", "to") != "2026-11-28T12:00:00Z" || path(m, "total", "throughput") != 0.0 {
		t.Fatalf("from only %v", m["window"])
	}
}

func TestFlowFinalStatesConfigured(t *testing.T) {
	s, h := serverFS(t, config.FinalStates{Default: []string{"done"}})
	addTask(t, s, "r", "A", st("planned", day(1), "a"), st("implementing", day(2), "a"), st("merged", day(3), "a"))
	_, m := get(t, h, "admin", "/v1/metrics/flow?"+win(1, 5))
	if path(m, "total", "throughput") != 0.0 {
		t.Fatalf("%v", m["total"])
	}
}

func TestFlowBadParameters(t *testing.T) {
	_, h := server(t)
	invalid := map[string]string{
		"from=2026-11-05T00:00:00Z&to=2026-11-01T00:00:00Z": "from",
		"from=2026-11-01T00:00:00Z&to=2026-11-01T00:00:00Z": "from",
		"from=2025-01-01T00:00:00Z&to=2026-01-03T00:00:00Z": "from",
		"from=2026-11-01T00:00:00%2B01:00":                  "from",
		"to=2026-11-01T00:00:00%2B00:00":                    "to",
		"from=2026-11-01":                                   "from",
		"from=yesterday":                                    "from",
		"group_by=team,repo":                                "group_by",
		"group_by=team&group_by=repo":                       "group_by",
		"group_by=":                                         "group_by",
		"group_by=state":                                    "group_by",
		"bucket=month":                                      "bucket",
		"bucket=":                                           "bucket",
		"team=":                                             "team",
		"repo=":                                             "repo",
		"developer=":                                        "developer",
		"from=":                                             "from",
		"to=":                                               "to",
		"repo=a&repo=b":                                     "repo",
	}
	for q, param := range invalid {
		t.Run(q, func(t *testing.T) {
			code, m := get(t, h, "admin", "/v1/metrics/flow?"+q)
			if code != 400 || m["code"] != "INVALID_PARAMETER" || m["param"] != param {
				t.Fatalf("%d %v", code, m)
			}
		})
	}
	t.Run("unknown", func(t *testing.T) {
		code, m := get(t, h, "admin", "/v1/metrics/flow?foo=1")
		if code != 400 || m["code"] != "UNKNOWN_PARAMETER" {
			t.Fatalf("%d %v", code, m)
		}
	})
	t.Run("unknown team", func(t *testing.T) {
		code, m := get(t, h, "admin", "/v1/metrics/flow?team=nosuch")
		if code != 404 || m["code"] != "TEAM_NOT_FOUND" {
			t.Fatalf("%d %v", code, m)
		}
	})
	t.Run("window at most 366 days", func(t *testing.T) {
		code, _ := get(t, h, "admin", "/v1/metrics/flow?from=2025-11-01T00:00:00Z&to=2026-11-02T00:00:00Z")
		if code != 200 {
			t.Fatalf("%d", code)
		}
	})
}

func TestFlowTeamOutOfScope(t *testing.T) {
	s, h := server(t)
	seedTeams(t, s)
	c1, b1 := get(t, h, "t1", "/v1/metrics/flow?team=t2")
	c2, b2 := get(t, h, "t1", "/v1/metrics/flow?team=nosuch")
	if c1 != 404 || c2 != 404 || !reflect.DeepEqual(b1, b2) {
		t.Fatalf("%d %v / %d %v", c1, b1, c2, b2)
	}
	if c, _ := get(t, h, "t1", "/v1/metrics/flow/states?team=t2"); c != 404 {
		t.Fatalf("states %d", c)
	}
}

func TestStatesSnapshot(t *testing.T) {
	s, h := server(t)
	addTask(t, s, "r", "open", st("planned", day(28, 8), "a"), st("implementing", now.Add(-2*time.Hour), "a"))
	addTask(t, s, "r", "done", st("planned", day(27), "a"), st("implementing", day(27, 1), "a"), st("merged", day(27, 2), "a"))
	code, m := get(t, h, "admin", "/v1/metrics/flow/states")
	if code != 200 {
		t.Fatalf("%d %v", code, m)
	}
	want := []any{map[string]any{"state": "implementing", "count": 1.0,
		"age": map[string]any{"p50": 7200.0, "p85": 7200.0, "p95": 7200.0, "max": 7200.0}}}
	if !reflect.DeepEqual(m["states"], want) || m["generatedAt"] != "2026-11-28T12:00:00Z" {
		t.Fatalf("%v", m)
	}
}

func TestStatesGroupingAndFilters(t *testing.T) {
	s, h := server(t)
	seedTeams(t, s)
	addTask(t, s, "r", "a", st("planned", day(28, 0), "ann"), st("implementing", day(28, 10), "ann")) // age 2h
	addTask(t, s, "r", "b", st("planned", day(28, 0), "bob"), st("implementing", day(28, 8), "bob"))  // age 4h
	addTask(t, s, "r2", "c", st("planned", day(28, 6), "ann"))                                        // planned, 6h
	addTask(t, s, "r2", "d", st("planned", day(27, 0), "ann"), st("stopped", day(28, 11), "ann"))     // stopped 1h
	_, m := get(t, h, "admin", "/v1/metrics/flow/states")
	var names []string
	for _, e := range m["states"].([]any) {
		names = append(names, e.(map[string]any)["state"].(string))
	}
	if !reflect.DeepEqual(names, []string{"implementing", "planned", "stopped"}) {
		t.Fatalf("%v", m)
	}
	imp := m["states"].([]any)[0].(map[string]any)
	if imp["count"] != 2.0 || path(imp, "age", "p50") != 10800.0 || path(imp, "age", "max") != 14400.0 {
		t.Fatalf("%v", imp)
	}
	_, m = get(t, h, "admin", "/v1/metrics/flow/states?repo=r")
	if len(m["states"].([]any)) != 1 {
		t.Fatalf("repo %v", m)
	}
	_, m = get(t, h, "admin", "/v1/metrics/flow/states?developer=bob")
	if len(m["states"].([]any)) != 1 {
		t.Fatalf("developer %v", m)
	}
	_, m = get(t, h, "t1", "/v1/metrics/flow/states")
	if len(m["states"].([]any)) != 1 { // t1 sees repo r only: implementing
		t.Fatalf("t1 %v", m)
	}
	_, m = get(t, h, "org", "/v1/metrics/flow/states?team=t2")
	if len(m["states"].([]any)) != 3 {
		t.Fatalf("team %v", m)
	}
	_, m = get(t, h, "admin", "/v1/metrics/flow/states?repo=nosuch")
	if !reflect.DeepEqual(m["states"], []any{}) {
		t.Fatalf("empty %v", m)
	}
}

func TestStatesFinalPerConfig(t *testing.T) {
	s, h := serverFS(t, config.FinalStates{Default: []string{"done"}})
	addTask(t, s, "r", "a", st("planned", day(27), "a"), st("merged", day(28), "a"))
	_, m := get(t, h, "admin", "/v1/metrics/flow/states")
	if len(m["states"].([]any)) != 1 {
		t.Fatalf("merged is not final here: %v", m)
	}
}

func TestStatesBadParameters(t *testing.T) {
	_, h := server(t)
	for _, q := range []string{"team=", "repo=", "developer=", "repo=a&repo=b"} {
		if code, m := get(t, h, "admin", "/v1/metrics/flow/states?"+q); code != 400 || m["code"] != "INVALID_PARAMETER" {
			t.Errorf("%s: %d %v", q, code, m)
		}
	}
	if code, m := get(t, h, "admin", "/v1/metrics/flow/states?from=2026-11-01T00:00:00Z"); code != 400 || m["code"] != "UNKNOWN_PARAMETER" {
		t.Errorf("window: %d %v", code, m)
	}
	if code, m := get(t, h, "admin", "/v1/metrics/flow/states?team=nosuch"); code != 404 || m["code"] != "TEAM_NOT_FOUND" {
		t.Errorf("team: %d %v", code, m)
	}
}

func TestNoUsageCounters(t *testing.T) {
	s, h := server(t)
	fixtureA(t, s)
	addTask(t, s, "r", "O", st("planned", day(27), "a"), st("implementing", day(28), "a"))
	ev := eventlog.Event{V: 1, ID: "c1", Seq: 4, Actor: "a", Kind: "count", Time: day(3, 1),
		Data: json.RawMessage(`{"counter":"usage.claude-code.tokens.input","delta":5}`)}
	if _, _, err := s.AppendEvents(ctx, 1, []postgres.EventRecord{{RepoKey: "r", TaskID: "A", CloneID: "c", Developer: "ann", Event: ev}}); err != nil {
		t.Fatal(err)
	}
	if err := s.RefreshTask(ctx, 1, "r", "A", projection.Fold); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"/v1/metrics/flow?group_by=repo&bucket=day&" + win(1, 5), "/v1/metrics/flow/states"} {
		rec, _ := do(t, h, "admin", p)
		if rec.Code != 200 || strings.Contains(rec.Body.String(), "usage.") {
			t.Errorf("%s: %d %s", p, rec.Code, rec.Body)
		}
	}
}

func TestCachingAndScope(t *testing.T) {
	s, h := server(t)
	fixtureA(t, s)
	for _, p := range []string{"/v1/metrics/flow?" + win(1, 5), "/v1/metrics/flow/states"} {
		t.Run(p, func(t *testing.T) {
			rec, _ := do(t, h, "admin", p)
			etag := rec.Header().Get("ETag")
			if rec.Code != 200 || etag == "" || rec.Header().Get("Cache-Control") != "private, no-cache" {
				t.Fatalf("%d %v", rec.Code, rec.Header())
			}
			again, _ := do(t, h, "admin", p, "If-None-Match", etag)
			if again.Code != http.StatusNotModified || again.Header().Get("ETag") != etag {
				t.Fatalf("revalidate %d", again.Code)
			}
			code, m := get(t, h, "noscope", p)
			if code != 403 {
				t.Fatalf("noscope %d %v", code, m)
			}
			if code, _ := get(t, h, "bad", p); code != 401 {
				t.Fatalf("bad token %d", code)
			}
		})
	}
}

// f-2638: ages are computed from a clock that moves within the second; the ETag must not.
func TestStatesETagStableWithinSecond(t *testing.T) {
	s := pgtest.New(t)
	fold = projection.Folder(config.FinalStates{})
	addTask(t, s, "r", "W", st("planned", day(1), "ann"), st("implementing", day(2), "ann"))
	ticks := []time.Time{now.Add(100 * time.Millisecond), now.Add(900 * time.Millisecond)}
	i := 0
	mux := http.NewServeMux()
	for _, r := range metricsapi.Routes(metricsapi.Deps{Store: s, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Now: func() time.Time { c := ticks[i%len(ticks)]; i++; return c }}) {
		mux.Handle(r.Pattern, r.Handler)
	}
	h := auth.Middleware(authn{})(mux)
	rec, _ := do(t, h, "admin", "/v1/metrics/flow/states")
	etag := rec.Header().Get("ETag")
	if rec.Code != 200 || etag == "" {
		t.Fatalf("%d %v", rec.Code, rec.Header())
	}
	again, _ := do(t, h, "admin", "/v1/metrics/flow/states", "If-None-Match", etag)
	if again.Code != http.StatusNotModified {
		t.Fatalf("revalidate %d", again.Code)
	}
}

// failStore answers every metrics query with err.
type failStore struct{ err error }

func (failStore) TeamsOf(context.Context, int64, string) ([]string, error) { return nil, nil }
func (failStore) TeamExists(context.Context, int64, string) (bool, error)  { return true, nil }
func (f failStore) FlowMetrics(context.Context, int64, postgres.FlowFilter) (postgres.FlowResult, error) {
	return postgres.FlowResult{}, f.err
}
func (f failStore) OpenStateAges(context.Context, int64, postgres.StateFilter, time.Time,
	func(string, string) bool) ([]postgres.StateAge, error) {
	return nil, f.err
}

func TestStatementTimeoutAnswers503(t *testing.T) {
	cases := []struct {
		err    error
		status int
		code   string
	}{
		{fmt.Errorf("flow metrics: %w", &pgconn.PgError{Code: "57014"}), 503, "STORE_UNAVAILABLE"},
		{errors.New("boom"), 500, "INTERNAL"},
	}
	for _, c := range cases {
		mux := http.NewServeMux()
		for _, r := range metricsapi.Routes(metricsapi.Deps{Store: failStore{c.err}, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
			Now: func() time.Time { return now }}) {
			mux.Handle(r.Pattern, r.Handler)
		}
		h := auth.Middleware(authn{})(mux)
		for _, path := range []string{"/v1/metrics/flow", "/v1/metrics/flow/states"} {
			t.Run(fmt.Sprintf("%d%s", c.status, path), func(t *testing.T) {
				rec, m := do(t, h, "admin", path)
				if rec.Code != c.status || m["code"] != c.code {
					t.Errorf("%s %v: %d %v", path, c.err, rec.Code, m)
				}
				if c.status == 503 && rec.Header().Get("Retry-After") == "" {
					t.Errorf("%s: no Retry-After", path)
				}
			})
		}
	}
}
