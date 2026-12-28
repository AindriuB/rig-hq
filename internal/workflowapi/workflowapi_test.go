package workflowapi_test

import (
	"bytes"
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
	"github.com/AindriuB/rig-hq/internal/projection"
	"github.com/AindriuB/rig-hq/internal/store/postgres"
	"github.com/AindriuB/rig-hq/internal/store/postgres/pgtest"
	"github.com/AindriuB/rig-hq/internal/workflowapi"
)

var ctx = context.Background()

type authn struct{}

func (authn) Authenticate(_ context.Context, tok string) (auth.Principal, error) {
	switch tok {
	case "admin":
		return auth.Principal{Subject: "root", RealmID: 1, Scopes: []string{auth.ScopeRead, auth.ScopeAdmin}}, nil
	case "org":
		return auth.Principal{Subject: "ola", RealmID: 1, Scopes: []string{auth.ScopeRead, auth.ScopeReadOrg}}, nil
	case "t1":
		return auth.Principal{Subject: "tess", RealmID: 1, Scopes: []string{auth.ScopeRead}}, nil
	case "loner":
		return auth.Principal{Subject: "lou", RealmID: 1, Scopes: []string{auth.ScopeRead}}, nil
	case "noscope":
		return auth.Principal{Subject: "tess", RealmID: 1}, nil
	}
	return auth.Principal{}, auth.ErrInvalidToken
}

func server(t *testing.T, fs config.FinalStates) (*postgres.Store, http.Handler) {
	t.Helper()
	s := pgtest.New(t)
	mux := http.NewServeMux()
	for _, r := range workflowapi.Routes(workflowapi.Deps{Store: s, Log: slog.New(slog.NewTextHandler(io.Discard, nil)), FinalStates: fs}) {
		mux.Handle(r.Pattern, r.Handler)
	}
	return s, auth.Middleware(authn{})(mux)
}

// addTask creates a task in workflow wf (version ver) in states[0] and moves it through the rest.
func addTask(t *testing.T, s *postgres.Store, fs config.FinalStates, repo, id, wf string, ver int, states ...string) {
	t.Helper()
	base := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	for i, st := range states {
		e := eventlog.Event{V: 1, ID: id + "-" + fmt.Sprint(i), Seq: i + 1, Actor: "a", Time: base.Add(time.Duration(i) * time.Hour)}
		if i == 0 {
			e.ID, e.Kind = id, "created"
			wfj := ""
			if wf != "" {
				wfj = fmt.Sprintf(`,"workflow":{"name":%q,"version":%d}`, wf, ver)
			}
			e.Data = json.RawMessage(fmt.Sprintf(`{"short":"s","slug":%q,"title":"T","state":%q%s}`, id, st, wfj))
		} else {
			e.Kind = "transition"
			e.Data = json.RawMessage(fmt.Sprintf(`{"from":%q,"to":%q}`, states[i-1], st))
		}
		if _, _, err := s.AppendEvents(ctx, 1, []postgres.EventRecord{{RepoKey: repo, TaskID: id, CloneID: "c", Developer: "d", Event: e}}); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.RefreshTask(ctx, 1, repo, id, projection.Folder(fs)); err != nil {
		t.Fatal(err)
	}
}

func do(h http.Handler, tok, path string, hdr ...string) *httptest.ResponseRecorder {
	req := httptest.NewRequest("GET", path, nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// decode reads a 200 body strictly into the WorkflowGraph shape.
func decode(t *testing.T, rec *httptest.ResponseRecorder) workflowapi.List {
	t.Helper()
	if rec.Code != 200 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	var l workflowapi.List
	dec := json.NewDecoder(bytes.NewReader(rec.Body.Bytes()))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&l); err != nil {
		t.Fatalf("%v: %s", err, rec.Body)
	}
	return l
}

func ver(n int64) *int64 { return &n }

var kitLoopA = []string{"planned", "implementing", "reviewed", "implementing", "reviewed", "merged"}

func TestFixtureGraph(t *testing.T) {
	s, h := server(t, config.FinalStates{})
	addTask(t, s, config.FinalStates{}, "r", "A", "kit-loop", 1, kitLoopA...)
	addTask(t, s, config.FinalStates{}, "r", "B", "kit-loop", 1, "planned", "implementing")
	got := decode(t, do(h, "admin", "/v1/workflows"))
	want := workflowapi.List{Items: []workflowapi.Graph{{Name: "kit-loop", Version: ver(1),
		States: []workflowapi.State{{"implementing", false, 1}, {"merged", true, 1}, {"planned", false, 0}, {"reviewed", false, 0}},
		Edges:  []workflowapi.Edge{{"implementing", "reviewed", 2}, {"planned", "implementing", 2}, {"reviewed", "implementing", 1}, {"reviewed", "merged", 1}}}}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%+v", got)
	}
}

func TestFinalWithoutTransition(t *testing.T) {
	s, h := server(t, config.FinalStates{})
	addTask(t, s, config.FinalStates{}, "r", "D", "w", 1, "done")
	got := decode(t, do(h, "admin", "/v1/workflows"))
	if len(got.Items) != 1 || !reflect.DeepEqual(got.Items[0].States, []workflowapi.State{{"done", true, 1}}) || len(got.Items[0].Edges) != 0 || got.Items[0].Edges == nil {
		t.Fatalf("%+v", got)
	}
}

func TestFinalStatesConfig(t *testing.T) {
	var fs config.FinalStates
	if err := json.Unmarshal([]byte(`{"workflows":{"kit-loop":["verified"]}}`), &fs); err != nil {
		t.Fatal(err)
	}
	s, h := server(t, fs)
	addTask(t, s, fs, "r", "A", "kit-loop", 1, "planned", "verified", "merged")
	got := decode(t, do(h, "admin", "/v1/workflows"))
	fin := map[string]bool{}
	for _, st := range got.Items[0].States {
		fin[st.Name] = st.Final
	}
	if !reflect.DeepEqual(fin, map[string]bool{"planned": false, "verified": true, "merged": false}) {
		t.Fatalf("%v", fin)
	}
}

func TestSortVersionAndEmptyName(t *testing.T) {
	s, h := server(t, config.FinalStates{})
	fs := config.FinalStates{}
	addTask(t, s, fs, "r", "B1", "b", 0, "planned")
	addTask(t, s, fs, "r", "A1", "a", 1, "planned")
	addTask(t, s, fs, "r", "A3", "a", 3, "planned")
	addTask(t, s, fs, "r", "N", "", 0, "planned")
	got := decode(t, do(h, "admin", "/v1/workflows"))
	if len(got.Items) != 3 || got.Items[0].Name != "a" || got.Items[1].Name != "a" || got.Items[2].Name != "b" ||
		got.Items[0].Version == nil || *got.Items[0].Version != 3 ||
		got.Items[1].Version == nil || *got.Items[1].Version != 1 || got.Items[2].Version != nil {
		t.Fatalf("%+v", got)
	}
	rec := do(h, "admin", "/v1/workflows")
	if !bytes.Contains(rec.Body.Bytes(), []byte(`"version":null`)) {
		t.Fatalf("%s", rec.Body)
	}
}

func TestVisibility(t *testing.T) {
	s, h := server(t, config.FinalStates{})
	fs := config.FinalStates{}
	for _, n := range []string{"t1", "t2"} {
		if err := s.CreateTeam(ctx, 1, n); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.AddMember(ctx, 1, "t1", "tess"); err != nil {
		t.Fatal(err)
	}
	for _, tr := range [][2]string{{"t1", "r1"}, {"t2", "r2"}} {
		if err := s.MapRepo(ctx, 1, tr[0], tr[1]); err != nil {
			t.Fatal(err)
		}
	}
	addTask(t, s, fs, "r1", "A", "w", 1, "planned", "implementing")
	addTask(t, s, fs, "r2", "B", "w", 1, "planned", "implementing")
	addTask(t, s, fs, "r2", "C", "w", 1, "planned", "implementing")
	addTask(t, s, fs, "r2", "O", "only2", 1, "planned")

	one := decode(t, do(h, "t1", "/v1/workflows"))
	if len(one.Items) != 1 || one.Items[0].Edges[0].Count != 1 || one.Items[0].States[0].Count != 1 {
		t.Fatalf("t1 %+v", one)
	}
	for _, tok := range []string{"org", "admin"} {
		all := decode(t, do(h, tok, "/v1/workflows"))
		if len(all.Items) != 2 || all.Items[1].Name != "w" || all.Items[1].Edges[0].Count != 3 || all.Items[1].States[0].Count != 3 {
			t.Fatalf("%s %+v", tok, all)
		}
	}
	rec := do(h, "loner", "/v1/workflows")
	if rec.Body.String() != `{"items":[]}`+"\n" && rec.Body.String() != `{"items":[]}` {
		t.Fatalf("%q", rec.Body)
	}
}

func TestHTTPContract(t *testing.T) {
	_, h := server(t, config.FinalStates{})
	if c := do(h, "noscope", "/v1/workflows").Code; c != 403 {
		t.Fatalf("scope %d", c)
	}
	rec := do(h, "admin", "/v1/workflows?x=1")
	var p map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &p)
	if rec.Code != 400 || !bytes.Contains(rec.Body.Bytes(), []byte("UNKNOWN_PARAMETER")) {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	rec = do(h, "admin", "/v1/workflows")
	etag := rec.Header().Get("ETag")
	if rec.Code != 200 || etag == "" || rec.Header().Get("Cache-Control") != "private, no-cache" {
		t.Fatalf("%d %v", rec.Code, rec.Header())
	}
	if c := do(h, "admin", "/v1/workflows", "If-None-Match", etag).Code; c != 304 {
		t.Fatalf("etag %d", c)
	}
}

func TestUnauthenticated(t *testing.T) {
	_, h := server(t, config.FinalStates{})
	req := httptest.NewRequest("GET", "/v1/workflows", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 401 {
		t.Fatalf("%d", rec.Code)
	}
}

func TestNoWorkflowsIsEmptyList(t *testing.T) {
	_, h := server(t, config.FinalStates{})
	rec := do(h, "admin", "/v1/workflows")
	if got := decode(t, rec); got.Items == nil || len(got.Items) != 0 {
		t.Fatalf("%s", rec.Body)
	}
}

func TestSelfLoopKept(t *testing.T) {
	s, h := server(t, config.FinalStates{})
	addTask(t, s, config.FinalStates{}, "r", "A", "w", 1, "planned", "planned", "planned")
	got := decode(t, do(h, "admin", "/v1/workflows"))
	if !reflect.DeepEqual(got.Items[0].Edges, []workflowapi.Edge{{"planned", "planned", 2}}) {
		t.Fatalf("%+v", got)
	}
}

func TestEmptyArraysSerialiseAsBrackets(t *testing.T) {
	g := workflowapi.Graph{Name: "w", States: []workflowapi.State{}, Edges: []workflowapi.Edge{}}
	b, _ := json.Marshal(g)
	if string(b) != `{"name":"w","version":null,"states":[],"edges":[]}` {
		t.Fatalf("%s", b)
	}
}

func TestETagChangesWithData(t *testing.T) {
	s, h := server(t, config.FinalStates{})
	before := do(h, "admin", "/v1/workflows").Header().Get("ETag")
	addTask(t, s, config.FinalStates{}, "r", "A", "w", 1, "planned")
	if after := do(h, "admin", "/v1/workflows").Header().Get("ETag"); after == before {
		t.Fatal("etag unchanged")
	}
}

func TestWorkflowVersionsCountSeparately(t *testing.T) {
	fs := config.FinalStates{}
	s, h := server(t, fs)
	addTask(t, s, fs, "r", "A", "w", 1, "planned", "implementing")
	addTask(t, s, fs, "r", "B", "w", 2, "planned", "implementing")
	addTask(t, s, fs, "r", "C", "w", 2, "planned", "implementing")
	got := decode(t, do(h, "admin", "/v1/workflows"))
	item := func(v, n int64) workflowapi.Graph {
		return workflowapi.Graph{Name: "w", Version: ver(v),
			States: []workflowapi.State{{"implementing", false, n}, {"planned", false, 0}},
			Edges:  []workflowapi.Edge{{"planned", "implementing", n}}}
	}
	want := workflowapi.List{Items: []workflowapi.Graph{item(2, 2), item(1, 1)}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%+v", got)
	}
}

func TestWorkflowVersionsOrder(t *testing.T) {
	fs := config.FinalStates{}
	s, h := server(t, fs)
	addTask(t, s, fs, "r", "B", "b", 1, "planned")
	for _, v := range []int{9, 0, 10} {
		addTask(t, s, fs, "r", fmt.Sprint("A", v), "a", v, "planned")
	}
	var got []string
	for _, g := range decode(t, do(h, "admin", "/v1/workflows")).Items {
		v := "null"
		if g.Version != nil {
			v = fmt.Sprint(*g.Version)
		}
		got = append(got, g.Name+" "+v)
	}
	if want := []string{"a 10", "a 9", "a null", "b 1"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("%q", got)
	}
}

func TestWorkflowVersionsTeamScope(t *testing.T) {
	fs := config.FinalStates{}
	s, h := server(t, fs)
	for _, tr := range [][2]string{{"t1", "r1"}, {"t2", "r2"}} {
		if err := s.CreateTeam(ctx, 1, tr[0]); err != nil {
			t.Fatal(err)
		}
		if err := s.MapRepo(ctx, 1, tr[0], tr[1]); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.AddMember(ctx, 1, "t1", "tess"); err != nil {
		t.Fatal(err)
	}
	addTask(t, s, fs, "r1", "A", "w", 1, "planned", "implementing")
	addTask(t, s, fs, "r2", "B", "w", 1, "planned", "implementing")
	addTask(t, s, fs, "r2", "C", "w", 2, "planned", "implementing")
	putDef(t, s, 1, "w", 2, kitDef(t, nil))

	got := decode(t, do(h, "t1", "/v1/workflows"))
	want := workflowapi.List{Items: []workflowapi.Graph{{Name: "w", Version: ver(1),
		States: []workflowapi.State{{"implementing", false, 1}, {"planned", false, 0}},
		Edges:  []workflowapi.Edge{{"planned", "implementing", 1}}}}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("t1 %+v", got)
	}
	all := decode(t, do(h, "org", "/v1/workflows"))
	if len(all.Items) != 2 || *all.Items[0].Version != 2 || *all.Items[1].Version != 1 || edgeMap(all.Items[1])["planned>implementing"] != 2 {
		t.Fatalf("org %+v", all)
	}
}
