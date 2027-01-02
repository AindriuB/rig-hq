package orgapi_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	"github.com/AindriuB/rig-eventlog"
	"github.com/AindriuB/rig-hq/internal/auth"
	"github.com/AindriuB/rig-hq/internal/config"
	"github.com/AindriuB/rig-hq/internal/orgapi"
	"github.com/AindriuB/rig-hq/internal/store/postgres"
	"github.com/AindriuB/rig-hq/internal/store/postgres/pgtest"
)

var (
	ctx = context.Background()
	now = time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
)

type authn struct{}

func (authn) Authenticate(_ context.Context, tok string) (auth.Principal, error) {
	switch tok {
	case "admin":
		return auth.Principal{Subject: "root", RealmID: 1, Scopes: []string{auth.ScopeRead, auth.ScopeAdmin}}, nil
	case "ann":
		return auth.Principal{Subject: "ann", RealmID: 1, Scopes: []string{auth.ScopeRead}}, nil
	case "cat":
		return auth.Principal{Subject: "cat", RealmID: 1, Scopes: []string{auth.ScopeRead}}, nil
	case "noscope":
		return auth.Principal{Subject: "ann", RealmID: 1}, nil
	}
	return auth.Principal{}, auth.ErrInvalidToken
}

func server(t *testing.T) (*postgres.Store, http.Handler) {
	t.Helper()
	return serverFS(t, config.FinalStates{})
}

func serverFS(t *testing.T, fs config.FinalStates) (*postgres.Store, http.Handler) {
	t.Helper()
	s := pgtest.New(t)
	mux := http.NewServeMux()
	for _, r := range orgapi.Routes(orgapi.Deps{Store: s, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Now: func() time.Time { return now }, FinalStates: fs}) {
		mux.Handle(r.Pattern, r.Handler)
	}
	return s, auth.Middleware(authn{})(mux)
}

func get(t *testing.T, h http.Handler, tok, path string) (int, map[string]any) {
	t.Helper()
	req := httptest.NewRequest("GET", path, nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var m map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		t.Fatalf("%s: %v: %s", path, err, rec.Body)
	}
	return rec.Code, m
}

type tk struct {
	repo, id, state string
	wf              string
	blocking, round int
	age             time.Duration
	devs            []string
}

func seed(t *testing.T, s *postgres.Store, tasks ...tk) {
	t.Helper()
	for _, k := range tasks {
		fold := func([]eventlog.Event, []string) (postgres.TaskRow, bool, error) {
			return postgres.TaskRow{Slug: k.id, State: k.state, WorkflowName: k.wf, OpenBlocking: k.blocking, Rounds: k.round,
				Developers: k.devs, Created: now.Add(-k.age), Updated: now.Add(-k.age)}, true, nil
		}
		if err := s.RefreshTask(ctx, 1, k.repo, k.id, fold); err != nil {
			t.Fatal(err)
		}
	}
}

func num(m map[string]any, k string) int { return int(m[k].(float64)) }

func TestSummaryCounts(t *testing.T) {
	s, h := server(t)
	seed(t, s,
		tk{repo: "r", id: "1", state: "doing", devs: []string{"amy", "bob"}},
		tk{repo: "r", id: "2", state: "doing", devs: []string{"amy"}},
		tk{repo: "r", id: "3", state: "review", devs: []string{"bob"}},
		tk{repo: "r", id: "4", state: "merged", devs: []string{"amy"}},
		tk{repo: "r", id: "5", state: "done", devs: []string{"amy"}},
		tk{repo: "r", id: "6", state: "stopped", devs: []string{"amy"}})
	code, m := get(t, h, "admin", "/v1/summary")
	if code != 200 || num(m, "total") != 6 || num(m, "inFlight") != 3 {
		t.Fatalf("%d %v", code, m)
	}
	if !reflect.DeepEqual(m["byState"], map[string]any{"doing": 2.0, "review": 1.0, "merged": 1.0, "done": 1.0, "stopped": 1.0}) {
		t.Fatalf("byState %v", m["byState"])
	}
	if !reflect.DeepEqual(m["inFlightByDeveloper"], map[string]any{"amy": 2.0, "bob": 2.0}) {
		t.Fatalf("byDev %v", m["inFlightByDeveloper"])
	}
	if m["team"] != nil {
		t.Fatalf("team %v", m["team"])
	}
}

func TestSummaryFinalStatesPerWorkflow(t *testing.T) {
	s, h := serverFS(t, config.FinalStates{Workflows: map[string][]string{"kit-loop": {"merged"}}})
	seed(t, s,
		tk{repo: "r", id: "1", state: "done", wf: "kit-loop"},
		tk{repo: "r", id: "2", state: "done", wf: "basic"},
		tk{repo: "r", id: "3", state: "merged", wf: "kit-loop"})
	code, m := get(t, h, "admin", "/v1/summary")
	if code != 200 || num(m, "total") != 3 || num(m, "inFlight") != 1 {
		t.Fatalf("%d %v", code, m)
	}
}

func TestSummaryFlags(t *testing.T) {
	h24 := time.Hour
	cases := []struct {
		name, key string
		yes, no   tk
	}{
		{"blocked", "blocked", tk{blocking: 1}, tk{blocking: 0}},
		{"stale", "stale", tk{age: 73 * h24}, tk{age: 71 * h24}},
		{"nearRoundLimit", "nearRoundLimit", tk{round: 3}, tk{round: 2}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s, h := server(t)
			c.yes.repo, c.yes.id, c.yes.state = "r", "yes", "doing"
			c.no.repo, c.no.id, c.no.state = "r", "no", "doing"
			seed(t, s, c.yes, c.no)
			_, m := get(t, h, "admin", "/v1/summary")
			f := m[c.key].(map[string]any)
			items := f["items"].([]any)
			if num(f, "count") != 1 || len(items) != 1 || items[0].(map[string]any)["id"] != "yes" {
				t.Fatalf("%v", f)
			}
			if href := items[0].(map[string]any)["href"]; href != "/v1/tasks/yes?repo=r" {
				t.Fatalf("href %v", href)
			}
		})
	}
	t.Run("merged none", func(t *testing.T) {
		s, h := server(t)
		seed(t, s, tk{repo: "r", id: "m", state: "merged", blocking: 1, round: 5, age: 100 * h24})
		_, m := get(t, h, "admin", "/v1/summary")
		for _, k := range []string{"blocked", "stale", "nearRoundLimit"} {
			if num(m[k].(map[string]any), "count") != 0 {
				t.Fatalf("%s: %v", k, m[k])
			}
		}
	})
}

func TestSummaryTeam(t *testing.T) {
	s, h := server(t)
	for _, n := range []string{"a", "b"} {
		_ = s.CreateTeam(ctx, 1, n)
	}
	_ = s.AddMember(ctx, 1, "a", "ann")
	_ = s.MapRepo(ctx, 1, "a", "ra")
	_ = s.MapRepo(ctx, 1, "b", "rb")
	seed(t, s, tk{repo: "ra", id: "1", state: "doing"}, tk{repo: "rb", id: "2", state: "doing"})
	_, m := get(t, h, "ann", "/v1/summary?team=a")
	if num(m, "total") != 1 || m["team"] != "a" {
		t.Fatalf("%v", m)
	}
	_, m = get(t, h, "ann", "/v1/summary")
	if num(m, "total") != 1 {
		t.Fatalf("ann all %v", m)
	}
	_, m = get(t, h, "admin", "/v1/summary")
	if num(m, "total") != 2 {
		t.Fatalf("admin all %v", m)
	}
	c1, b1 := get(t, h, "ann", "/v1/summary?team=b")
	c2, b2 := get(t, h, "ann", "/v1/summary?team=nope")
	if c1 != 404 || c2 != 404 || b1["code"] != "TEAM_NOT_FOUND" || b1["detail"] != b2["detail"] || !reflect.DeepEqual(b1, b2) {
		t.Fatalf("%d %v / %d %v", c1, b1, c2, b2)
	}
	if c, _ := get(t, h, "admin", "/v1/summary?team=nope"); c != 404 {
		t.Fatalf("admin unknown %d", c)
	}
}

func TestSummaryCap(t *testing.T) {
	s, h := server(t)
	var ts []tk
	for i := 0; i < 60; i++ {
		ts = append(ts, tk{repo: "r", id: fmt.Sprintf("t%02d", i), state: "doing", age: 80*time.Hour + time.Duration(i)*time.Minute})
	}
	seed(t, s, ts...)
	_, m := get(t, h, "admin", "/v1/summary")
	st := m["stale"].(map[string]any)
	items := st["items"].([]any)
	if num(st, "count") != 60 || len(items) != 50 || items[0].(map[string]any)["id"] != "t59" ||
		items[49].(map[string]any)["id"] != "t10" {
		t.Fatalf("count %v len %d first %v", st["count"], len(items), items[0])
	}
}

func setupOrg(t *testing.T) http.Handler {
	s, h := server(t)
	for _, n := range []string{"a", "b"} {
		_ = s.CreateTeam(ctx, 1, n)
	}
	_ = s.AddMember(ctx, 1, "a", "ann")
	_ = s.AddMember(ctx, 1, "b", "ann")
	_ = s.AddMember(ctx, 1, "b", "bob")
	_ = s.AddMember(ctx, 1, "a", "cat")
	_ = s.MapRepo(ctx, 1, "a", "ra")
	_ = s.MapRepo(ctx, 1, "b", "rb")
	_ = s.MapRepo(ctx, 1, "b", "ra")
	err := s.TouchSource(ctx, 1, postgres.Source{RepoKey: "loose", CloneID: "c", Developer: "solo"}, now)
	if err != nil {
		t.Fatal(err)
	}
	err = s.TouchSource(ctx, 1, postgres.Source{RepoKey: "ra", CloneID: "c", Developer: "ann"}, now)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func items(m map[string]any) []map[string]any {
	var out []map[string]any
	for _, i := range m["items"].([]any) {
		out = append(out, i.(map[string]any))
	}
	return out
}

func TestTeamsScope(t *testing.T) {
	h := setupOrg(t)
	_, m := get(t, h, "ann", "/v1/teams")
	if it := items(m); len(it) != 2 {
		t.Fatalf("ann (in a and b) %v", m)
	}
	_, m = get(t, h, "admin", "/v1/teams")
	it := items(m)
	if len(it) != 2 || it[0]["name"] != "a" || !reflect.DeepEqual(it[0]["members"], []any{"ann", "cat"}) ||
		!reflect.DeepEqual(it[0]["repos"], []any{"ra"}) {
		t.Fatalf("%v", m)
	}
}

func TestDevelopersScope(t *testing.T) {
	h := setupOrg(t)
	// cat is in a only; make a caller who is in a only.
	_, m := get(t, h, "admin", "/v1/developers")
	it := items(m)
	if len(it) != 4 || it[0]["subject"] != "ann" || it[3]["subject"] != "solo" || it[1]["firstSeen"] != nil ||
		it[0]["firstSeen"] == nil || !reflect.DeepEqual(it[0]["teams"], []any{"a", "b"}) {
		t.Fatalf("admin %v", m)
	}
	_, m = get(t, h, "ann", "/v1/developers")
	if len(items(m)) != 3 {
		t.Fatalf("ann %v", m)
	}
	for _, d := range items(m) {
		if d["subject"] == "solo" {
			t.Fatalf("ann sees solo")
		}
	}
}

func TestDevelopersScopeSingleTeam(t *testing.T) {
	s, h := server(t)
	_ = s.CreateTeam(ctx, 1, "a")
	_ = s.CreateTeam(ctx, 1, "b")
	_ = s.AddMember(ctx, 1, "a", "ann")
	_ = s.AddMember(ctx, 1, "b", "bob")
	_ = s.AddMember(ctx, 1, "b", "ann2")
	_, m := get(t, h, "ann", "/v1/developers")
	it := items(m)
	if len(it) != 1 || it[0]["subject"] != "ann" || !reflect.DeepEqual(it[0]["teams"], []any{"a"}) {
		t.Fatalf("%v", m)
	}
}

func TestReposScope(t *testing.T) {
	h := setupOrg(t)
	_, m := get(t, h, "admin", "/v1/repos")
	it := items(m)
	if len(it) != 3 || it[0]["key"] != "loose" || len(it[0]["teams"].([]any)) != 0 || it[0]["firstSeen"] == nil ||
		it[1]["key"] != "ra" || it[2]["firstSeen"] != nil {
		t.Fatalf("admin %v", m)
	}
	_, m = get(t, h, "ann", "/v1/repos")
	if len(items(m)) != 2 {
		t.Fatalf("ann %v", m)
	}
}

var routes = []string{"/v1/summary", "/v1/teams", "/v1/developers", "/v1/repos"}

func TestOrgUnknownParameter(t *testing.T) {
	_, h := server(t)
	for _, p := range routes {
		t.Run(p, func(t *testing.T) {
			code, m := get(t, h, "admin", p+"?bogus=1")
			if code != 400 || m["code"] != "UNKNOWN_PARAMETER" {
				t.Fatalf("%d %v", code, m)
			}
		})
	}
	if code, m := get(t, h, "admin", "/v1/teams?team=a"); code != 400 || m["code"] != "UNKNOWN_PARAMETER" {
		t.Fatalf("%d %v", code, m)
	}
}

func TestOrgScopeRequired(t *testing.T) {
	_, h := server(t)
	for _, p := range routes {
		t.Run(p, func(t *testing.T) {
			if code, m := get(t, h, "noscope", p); code != 403 || m["code"] != "INSUFFICIENT_SCOPE" {
				t.Fatalf("%d %v", code, m)
			}
		})
	}
}

func TestScopeSingleTeamTeamsAndRepos(t *testing.T) {
	h := setupOrg(t)
	// cat is in a only; ra is also mapped to b, which cat must not see.
	_, m := get(t, h, "cat", "/v1/teams")
	it := items(m)
	if len(it) != 1 || it[0]["name"] != "a" {
		t.Fatalf("teams %v", m)
	}
	_, m = get(t, h, "cat", "/v1/repos")
	for _, r := range items(m) {
		if r["key"] == "ra" && !reflect.DeepEqual(r["teams"], []any{"a"}) {
			t.Fatalf("ra teams %v", r["teams"])
		}
	}
}

func TestDevelopersLastEventAtDistinctFromLastSeen(t *testing.T) {
	s, h := server(t)
	_ = s.CreateTeam(ctx, 1, "a")
	_ = s.AddMember(ctx, 1, "a", "ann")
	_ = s.AddMember(ctx, 1, "a", "never")
	evAt := now.Add(-3 * time.Hour)
	err := s.TouchSource(ctx, 1, postgres.Source{RepoKey: "ra", CloneID: "c", Developer: "ann", LastEventAt: &evAt}, now)
	if err != nil {
		t.Fatal(err)
	}
	_, m := get(t, h, "admin", "/v1/developers")
	it := items(m)
	if len(it) != 2 || it[0]["subject"] != "ann" {
		t.Fatalf("%v", m)
	}
	if it[0]["lastEventAt"] != evAt.Format(time.RFC3339) || it[0]["lastSeen"] != now.Format(time.RFC3339) {
		t.Fatalf("ann %v", it[0])
	}
	if v, ok := it[1]["lastEventAt"]; !ok || v != nil || it[1]["lastSeen"] != nil {
		t.Fatalf("never %v", it[1])
	}
}

func TestDevelopersLastEventAtNullWithoutEvent(t *testing.T) {
	s, h := server(t)
	if err := s.TouchSource(ctx, 1, postgres.Source{RepoKey: "ra", CloneID: "c", Developer: "ann"}, now); err != nil {
		t.Fatal(err)
	}
	_, m := get(t, h, "admin", "/v1/developers")
	it := items(m)
	if v, ok := it[0]["lastEventAt"]; !ok || v != nil || it[0]["lastSeen"] == nil {
		t.Fatalf("%v", it[0])
	}
}
