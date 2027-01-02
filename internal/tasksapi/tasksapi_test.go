package tasksapi_test

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/AindriuB/rig-eventlog"
	"github.com/AindriuB/rig-hq/internal/admin"
	"github.com/AindriuB/rig-hq/internal/auth"
	"github.com/AindriuB/rig-hq/internal/projection"
	"github.com/AindriuB/rig-hq/internal/reviewhead"
	"github.com/AindriuB/rig-hq/internal/store/postgres"
	"github.com/AindriuB/rig-hq/internal/store/postgres/pgtest"
	"github.com/AindriuB/rig-hq/internal/tasksapi"
	"github.com/AindriuB/rig-hq/internal/workflowcheck"
	"log/slog"
)

var ctx = context.Background()

var base = time.Date(2026, 11, 28, 10, 0, 0, 0, time.UTC)

type authn map[string]auth.Principal

func (a authn) Authenticate(_ context.Context, tok string) (auth.Principal, error) {
	if p, ok := a[tok]; ok {
		return p, nil
	}
	return auth.Principal{}, auth.ErrInvalidToken
}

type env struct {
	t *testing.T
	s *postgres.Store
	h http.Handler
}

func newEnv(t *testing.T) *env {
	t.Helper()
	s := pgtest.New(t)
	for _, team := range []string{"a", "b"} {
		must(t, s.CreateTeam(ctx, 1, team))
		must(t, s.MapRepo(ctx, 1, team, "repo-"+team))
	}
	must(t, s.AddMember(ctx, 1, "a", "alice"))
	must(t, s.AddMember(ctx, 1, "b", "bob"))
	mux := http.NewServeMux()
	for _, rt := range tasksapi.Routes(tasksapi.Deps{Store: s, Log: slog.Default()}) {
		mux.Handle(rt.Pattern, rt.Handler)
	}
	tokens := authn{
		"alice":  {Subject: "alice", RealmID: 1, Scopes: []string{auth.ScopeRead}},
		"bob":    {Subject: "bob", RealmID: 1, Scopes: []string{auth.ScopeRead}},
		"nobody": {Subject: "nobody", RealmID: 1, Scopes: []string{auth.ScopeRead}},
		"admin":  {Subject: "root", RealmID: 1, Scopes: []string{auth.ScopeRead, auth.ScopeAdmin}},
		"noread": {Subject: "alice", RealmID: 1, Scopes: []string{auth.ScopeEventsWrite}},
	}
	return &env{t, s, auth.Middleware(tokens)(mux)}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// seed stores one created event and folds the task to the row mut shapes.
func (e *env) seed(repo, id string, mut func(*postgres.TaskRow)) {
	e.t.Helper()
	ev := eventlog.Event{V: 1, ID: id, Seq: 1, Actor: "x", Kind: "created", Time: base,
		Data: json.RawMessage(`{"short":"s"}`)}
	_, _, err := e.s.AppendEvents(ctx, 1, []postgres.EventRecord{{RepoKey: repo, TaskID: id, CloneID: "c", Developer: "dev", Event: ev}})
	must(e.t, err)
	fold := func(_ []eventlog.Event, devs []string) (postgres.TaskRow, bool, error) {
		r := postgres.TaskRow{RepoKey: repo, TaskID: id, Short: "s-" + id, Slug: "slug", Title: "T " + id,
			State: "new", WorkflowName: "wf", WorkflowVersion: 1, Developers: devs, Created: base, Updated: base,
			Doc: []byte(`{"task":{"id":"` + id + `"},"findings":[],"notes":[]}`)}
		if mut != nil {
			mut(&r)
		}
		return r, true, nil
	}
	must(e.t, e.s.RefreshTask(ctx, 1, repo, id, fold))
}

func (e *env) get(tok, path string, hdr ...string) *httptest.ResponseRecorder {
	req := httptest.NewRequest("GET", path, nil)
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	w := httptest.NewRecorder()
	e.h.ServeHTTP(w, req)
	return w
}

type page struct {
	Items []map[string]any `json:"items"`
	Next  *string          `json:"next"`
}

func (e *env) list(tok, path string) (page, *httptest.ResponseRecorder) {
	e.t.Helper()
	w := e.get(tok, path)
	if w.Code != 200 {
		e.t.Fatalf("%s: %d %s", path, w.Code, w.Body)
	}
	var p page
	must(e.t, json.Unmarshal(w.Body.Bytes(), &p))
	return p, w
}

func ids(p page) []string {
	out := []string{}
	for _, it := range p.Items {
		out = append(out, it["id"].(string))
	}
	return out
}

func code(t *testing.T, w *httptest.ResponseRecorder, status int, c string) {
	t.Helper()
	var b struct{ Code string }
	_ = json.Unmarshal(w.Body.Bytes(), &b)
	if w.Code != status || b.Code != c {
		t.Fatalf("got %d %q (%s), want %d %q", w.Code, b.Code, w.Body, status, c)
	}
}

func TestListScope(t *testing.T) {
	e := newEnv(t)
	e.seed("repo-a", "A1", nil)
	e.seed("repo-b", "B1", nil)
	e.seed("repo-none", "N1", nil)
	if p, _ := e.list("alice", "/v1/tasks"); !reflect.DeepEqual(ids(p), []string{"A1"}) {
		t.Fatalf("alice %v", ids(p))
	}
	if p, _ := e.list("admin", "/v1/tasks"); len(p.Items) != 3 {
		t.Fatalf("admin %v", ids(p))
	}
	w := e.get("nobody", "/v1/tasks")
	if w.Code != 200 || strings.TrimSpace(w.Body.String()) != `{"items":[],"next":null}` {
		t.Fatalf("nobody %d %s", w.Code, w.Body)
	}
}

func TestListFilters(t *testing.T) {
	e := newEnv(t)
	e.seed("repo-a", "A1", func(r *postgres.TaskRow) { r.State = "doing"; r.External = "gh:1"; r.Updated = base.Add(time.Hour) })
	e.seed("repo-a", "A2", func(r *postgres.TaskRow) { r.State = "done"; r.External = "gh:2"; r.Updated = base.Add(2 * time.Hour) })
	e.seed("repo-a", "A3", func(r *postgres.TaskRow) { r.State = "new"; r.Updated = base.Add(3 * time.Hour) })
	e.seed("repo-b", "B1", func(r *postgres.TaskRow) { r.State = "doing"; r.Developers = []string{"zoe"} })
	cases := []struct {
		name, q string
		want    []string
	}{
		{"team", "team=b", []string{"B1"}},
		{"developer", "developer=zoe", []string{"B1"}},
		{"repo", "repo=repo-a", []string{"A3", "A2", "A1"}},
		{"state", "state=doing&state=done", []string{"A2", "A1", "B1"}},
		{"external", "external=gh:2", []string{"A2"}},
		{"updated_since", "updated_since=" + base.Add(2*time.Hour).Format(time.RFC3339), []string{"A3", "A2"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p, _ := e.list("admin", "/v1/tasks?"+c.q)
			if !reflect.DeepEqual(ids(p), c.want) {
				t.Fatalf("got %v want %v", ids(p), c.want)
			}
		})
	}
	t.Run("team outside scope", func(t *testing.T) {
		if p, _ := e.list("alice", "/v1/tasks?team=b"); len(p.Items) != 0 {
			t.Fatalf("got %v", ids(p))
		}
	})
	t.Run("team outside scope via shared repo", func(t *testing.T) {
		must(t, e.s.MapRepo(ctx, 1, "b", "repo-a"))
		if p, _ := e.list("alice", "/v1/tasks?team=b"); len(p.Items) != 0 {
			t.Fatalf("got %v", ids(p))
		}
		if p, _ := e.list("alice", "/v1/tasks?team=a"); len(p.Items) == 0 {
			t.Fatal("own team empty")
		}
	})
}

func TestListPaging(t *testing.T) {
	e := newEnv(t)
	for i := 0; i < 5; i++ {
		id := fmt.Sprintf("A%d", i)
		e.seed("repo-a", id, func(r *postgres.TaskRow) { r.Updated = base.Add(time.Duration(i%2) * time.Hour) })
	}
	full, _ := e.list("alice", "/v1/tasks")
	want := ids(full)
	if full.Next != nil || len(want) != 5 {
		t.Fatalf("full %v", want)
	}
	var got []string
	path := "/v1/tasks?limit=2"
	for pages := 0; ; pages++ {
		p, w := e.list("alice", path)
		got = append(got, ids(p)...)
		if p.Next == nil {
			if w.Header().Get("Link") != "" || pages != 2 {
				t.Fatalf("last page link %q pages %d", w.Header().Get("Link"), pages)
			}
			break
		}
		link := w.Header().Get("Link")
		if !strings.HasSuffix(link, `>; rel="next"`) || !strings.HasPrefix(link, "</v1/tasks?") {
			t.Fatalf("link %q", link)
		}
		path = strings.TrimSuffix(strings.TrimPrefix(link, "<"), `>; rel="next"`)
		if pages > 5 {
			t.Fatal("no end")
		}
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v want %v", got, want)
	}
}

func TestListErrors(t *testing.T) {
	e := newEnv(t)
	cases := []struct {
		name, q, c string
	}{
		{"unknown", "bogus=1", "UNKNOWN_PARAMETER"},
		{"limit zero", "limit=0", "INVALID_PARAMETER"},
		{"limit big", "limit=201", "INVALID_PARAMETER"},
		{"updated_since", "updated_since=yesterday", "INVALID_PARAMETER"},
		{"cursor", "cursor=AAAA", "INVALID_CURSOR"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) { code(t, e.get("alice", "/v1/tasks?"+c.q), 400, c.c) })
	}
	t.Run("tampered cursor", func(t *testing.T) {
		e.seed("repo-a", "A1", nil)
		e.seed("repo-a", "A2", nil)
		p, _ := e.list("alice", "/v1/tasks?limit=1")
		code(t, e.get("alice", "/v1/tasks?cursor="+*p.Next+"x"), 400, "INVALID_CURSOR")
	})
	t.Run("events cursor", func(t *testing.T) {
		code(t, e.get("alice", "/v1/tasks/A1/events?cursor=!!"), 400, "INVALID_CURSOR")
	})
}

func TestTaskDetail(t *testing.T) {
	e := newEnv(t)
	e.seed("repo-a", "P1", func(r *postgres.TaskRow) {
		r.External = "gh:7"
		r.PR = 12
		r.Doc = []byte(`{"task":{"id":"P1","x":1},"findings":[{"id":"f1"}],"notes":[{"id":"n1"}]}`)
	})
	e.seed("repo-a", "C1", func(r *postgres.TaskRow) { r.Parent = "P1" })
	e.seed("repo-b", "C2", func(r *postgres.TaskRow) { r.Parent = "P1" })
	w := e.get("alice", "/v1/tasks/P1")
	if w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	var d struct {
		ID       string
		External *string
		PR       *int
		Parent   *string
		Task     map[string]any
		Findings []map[string]any
		Notes    []map[string]any
		Children []map[string]any
		Href     string
	}
	must(t, json.Unmarshal(w.Body.Bytes(), &d))
	if d.ID != "P1" || *d.External != "gh:7" || *d.PR != 12 || d.Parent != nil || d.Task["x"] != 1.0 ||
		len(d.Findings) != 1 || len(d.Notes) != 1 || d.Href != "/v1/tasks/P1?repo=repo-a" {
		t.Fatalf("detail %s", w.Body)
	}
	if len(d.Children) != 1 || d.Children[0]["id"] != "C1" {
		t.Fatalf("children %v", d.Children)
	}
	tag := w.Header().Get("ETag")
	if tag == "" {
		t.Fatal("no etag")
	}
	if w2 := e.get("alice", "/v1/tasks/P1", "If-None-Match", tag); w2.Code != 304 {
		t.Fatalf("revalidate %d", w2.Code)
	}
	if w3 := e.get("admin", "/v1/tasks/P1"); strings.Contains(w3.Body.String(), `"id":"C2"`) {
		t.Fatalf("children are same-repo only: %s", w3.Body)
	}
}

func TestTaskNotVisible(t *testing.T) {
	e := newEnv(t)
	e.seed("repo-b", "B1", nil)
	hidden := e.get("alice", "/v1/tasks/B1")
	code(t, hidden, 404, "TASK_NOT_FOUND")
	unknown := e.get("alice", "/v1/tasks/NOPE")
	code(t, unknown, 404, "TASK_NOT_FOUND")
	if hidden.Body.String() != unknown.Body.String() {
		t.Fatalf("bodies differ: %s vs %s", hidden.Body, unknown.Body)
	}
	code(t, e.get("alice", "/v1/tasks/B1?repo=repo-b"), 404, "TASK_NOT_FOUND")
	code(t, e.get("alice", "/v1/tasks/B1/events"), 404, "TASK_NOT_FOUND")
}

func TestTaskAmbiguous(t *testing.T) {
	e := newEnv(t)
	e.seed("repo-a", "D1", nil)
	e.seed("repo-b", "D1", nil)
	w := e.get("admin", "/v1/tasks/D1")
	code(t, w, 300, "AMBIGUOUS_TASK")
	var b struct{ Choices []struct{ Repo, Href string } }
	must(t, json.Unmarshal(w.Body.Bytes(), &b))
	if len(b.Choices) != 2 || b.Choices[0].Repo != "repo-a" || b.Choices[1].Href != "/v1/tasks/D1?repo=repo-b" {
		t.Fatalf("choices %s", w.Body)
	}
	if w := e.get("admin", "/v1/tasks/D1?repo=repo-b"); w.Code != 200 {
		t.Fatalf("with repo %d", w.Code)
	}
	if w := e.get("alice", "/v1/tasks/D1"); w.Code != 200 {
		t.Fatalf("one visible repo is not ambiguous: %d", w.Code)
	}
}

func TestTaskEvents(t *testing.T) {
	e := newEnv(t)
	e.seed("repo-a", "E1", nil)
	raw := []string{
		`{"v":1,"id":"E1x2","seq":2,"actor":"x","kind":"note","time":"2026-11-28T10:00:00Z","data":null}`,
		`{"v":1,"id":"E1x3","seq":3,"actor":"x","kind":"note","time":"2026-11-28T10:00:00Z","data":{"b":1,"a":2}}`,
		`{"v":1,"id":"E1x4","seq":4,"actor":"x","kind":"note","time":"2026-11-28T10:00:00Z","data":{}}`,
	}
	for i, r := range raw {
		ev := eventlog.Event{V: 1, ID: fmt.Sprintf("E1x%d", i+2), Seq: i + 2, Actor: "x", Kind: "note", Time: base}
		_, _, err := e.s.AppendEvents(ctx, 1, []postgres.EventRecord{{RepoKey: "repo-a", TaskID: "E1", CloneID: "c", Developer: "d", Event: ev, Raw: json.RawMessage(r)}})
		must(t, err)
	}
	w := e.get("alice", "/v1/tasks/E1/events")
	if w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	for _, r := range raw {
		if !strings.Contains(w.Body.String(), r) {
			t.Fatalf("raw event not verbatim: %s in %s", r, w.Body)
		}
	}
	p, _ := e.list("alice", "/v1/tasks/E1/events")
	if len(p.Items) != 4 || p.Next != nil {
		t.Fatalf("items %d", len(p.Items))
	}
	var got []float64
	path := "/v1/tasks/E1/events?limit=3"
	for n := 0; n < 4; n++ {
		p, w := e.list("alice", path)
		for _, it := range p.Items {
			got = append(got, it["seq"].(float64))
		}
		if p.Next == nil {
			break
		}
		path = strings.TrimSuffix(strings.TrimPrefix(w.Header().Get("Link"), "<"), `>; rel="next"`)
	}
	if !reflect.DeepEqual(got, []float64{1, 2, 3, 4}) {
		t.Fatalf("seqs %v", got)
	}
	tag := w.Header().Get("ETag")
	if w2 := e.get("alice", "/v1/tasks/E1/events", "If-None-Match", tag); w2.Code != 304 {
		t.Fatalf("etag %d", w2.Code)
	}
	code(t, e.get("bob", "/v1/tasks/E1/events"), 404, "TASK_NOT_FOUND")
}

func TestScopeRequired(t *testing.T) {
	e := newEnv(t)
	for _, path := range []string{"/v1/tasks", "/v1/tasks/X", "/v1/tasks/X/events"} {
		code(t, e.get("noread", path), 403, "INSUFFICIENT_SCOPE")
		code(t, e.get("", path), 401, "UNAUTHENTICATED")
	}
}

func TestTaskEventsVerbatim(t *testing.T) {
	e := newEnv(t)
	e.seed("repo-a", "E1", nil)
	raw := "{ \"v\" : 1,\"id\":\"E1x2\", \"seq\":2,\"actor\":\"x\",\"kind\":\"note\",\"time\":\"2026-11-28T10:00:00Z\",\n \"data\":{\"t\":\"a<b>&c\"} }"
	ev := eventlog.Event{V: 1, ID: "E1x2", Seq: 2, Actor: "x", Kind: "note", Time: base}
	_, _, err := e.s.AppendEvents(ctx, 1, []postgres.EventRecord{{RepoKey: "repo-a", TaskID: "E1", CloneID: "c", Developer: "d", Event: ev, Raw: json.RawMessage(raw)}})
	must(t, err)
	w := e.get("alice", "/v1/tasks/E1/events")
	if w.Code != 200 || !strings.Contains(w.Body.String(), ","+raw+"]") {
		t.Fatalf("%d not verbatim: %s", w.Code, w.Body)
	}
	if w2 := e.get("alice", "/v1/tasks/E1/events", "If-None-Match", w.Header().Get("ETag")); w2.Code != 304 {
		t.Fatalf("etag %d", w2.Code)
	}
}

func TestEmptyParams(t *testing.T) {
	e := newEnv(t)
	e.seed("repo-a", "E1", nil)
	routes := map[string][]string{
		"/v1/tasks":           {"team", "developer", "repo", "state", "external", "updated_since", "limit", "cursor"},
		"/v1/tasks/E1":        {"repo"},
		"/v1/tasks/E1/events": {"repo", "limit", "cursor"},
	}
	for path, params := range routes {
		for _, p := range params {
			w := e.get("alice", path+"?"+p+"=")
			code(t, w, 400, "INVALID_PARAMETER")
			var b struct{ Param string }
			_ = json.Unmarshal(w.Body.Bytes(), &b)
			if b.Param != p {
				t.Errorf("%s %s: param %q", path, p, b.Param)
			}
		}
	}
}

func TestReprojectStoredEvalAndClaim(t *testing.T) {
	e := newEnv(t)
	e.seed("repo-a", "T1", nil)
	appendEvent := func(seq int, kind, data string) {
		t.Helper()
		ev := eventlog.Event{V: 1, ID: fmt.Sprintf("E%d", seq), Seq: seq, Actor: "tester", Time: base.Add(time.Duration(seq) * time.Minute), Kind: kind, Data: json.RawMessage(data)}
		_, _, err := e.s.AppendEvents(ctx, 1, []postgres.EventRecord{
			{RepoKey: "repo-a", TaskID: "T1", CloneID: "c", Developer: "dev", Event: ev},
		})
		must(t, err)
	}
	appendEvent(2, "claim", `{"action":"claim","id":"c","holder":"worker"}`)
	appendEvent(3, "eval", `{"id":"result","stage":"tester","verdict":"pass","sha":"abc","evidence":["test.log"]}`)
	// Simulate an existing projection from a reader that skipped both kinds.
	must(t, e.s.RefreshTask(ctx, 1, "repo-a", "T1", func(events []eventlog.Event, devs []string) (postgres.TaskRow, bool, error) {
		for i := range events {
			if events[i].Kind != "created" {
				events[i].Kind = "unknown"
			}
		}
		return projection.Fold(events, devs)
	}))
	const path = "/v1/tasks/T1?repo=repo-a"
	before := e.get("alice", path)
	if before.Code != 200 || !strings.Contains(before.Body.String(), `"skipped":2`) {
		t.Fatalf("before: %s", before.Body)
	}
	for i := 0; i < 2; i++ {
		n, err := admin.Reproject(ctx, e.s, projection.Fold, "repo-a")
		must(t, err)
		if n != 1 {
			t.Fatalf("reprojected %d tasks", n)
		}
		w := e.get("alice", path, "If-None-Match", before.Header().Get("ETag"))
		var detail struct{ Task eventlog.Task }
		if w.Code != 200 {
			t.Fatalf("detail: %d %s", w.Code, w.Body)
		}
		must(t, json.Unmarshal(w.Body.Bytes(), &detail))
		task := detail.Task
		if task.Skipped != 0 || task.Claim == nil || task.Claim.ID != "c" || len(task.Evals) != 1 ||
			task.Evals[0].ID != "result" || task.Evals[0].Actor != "tester" || task.Evals[0].Sha != "abc" {
			t.Fatalf("after: %s", w.Body)
		}
	}
	appendEvent(4, "claim", `{"action":"release","id":"c"}`)
	must(t, e.s.RefreshTask(ctx, 1, "repo-a", "T1", projection.Fold))
	after := e.get("alice", path)
	var released struct {
		Task           eventlog.Task
		StateEnteredAt *time.Time
	}
	must(t, json.Unmarshal(after.Body.Bytes(), &released))
	if released.Task.Claim != nil || len(released.Task.Evals) != 1 || released.StateEnteredAt == nil || !released.StateEnteredAt.Equal(base) {
		t.Fatalf("release: %s", after.Body)
	}
	if w := e.get("bob", path); w.Code != 404 {
		t.Fatalf("out-of-scope detail returned %d", w.Code)
	}
}

func TestStateEnteredAt(t *testing.T) {
	e := newEnv(t)
	e.seed("repo-a", "legacy", nil)
	list, _ := e.list("alice", "/v1/tasks")
	if v, ok := list.Items[0]["stateEnteredAt"]; !ok || v != nil {
		t.Fatalf("legacy: %v", list.Items)
	}
	for i, step := range []struct {
		kind, data string
		minutes    int
	}{
		{"created", `{"state":"new","short":"s"}`, 0},
		{"transition", `{"from":"new","to":"review"}`, 5},
		{"transition", `{"from":"review","to":"new"}`, 6},
		{"transition", `{"from":"new","to":"review"}`, 3},
		{"note", `{"text":"later"}`, 10},
	} {
		ev := eventlog.Event{V: 1, ID: fmt.Sprintf("step%d", i), Seq: i + 1, Actor: "tester", Time: base.Add(time.Duration(step.minutes) * time.Minute), Kind: step.kind, Data: json.RawMessage(step.data)}
		_, _, err := e.s.AppendEvents(ctx, 1, []postgres.EventRecord{{RepoKey: "repo-a", TaskID: "steps", CloneID: "c", Developer: "dev", Event: ev}})
		must(t, err)
	}
	must(t, e.s.RefreshTask(ctx, 1, "repo-a", "steps", projection.Fold))
	want := base.Add(3 * time.Minute)
	w := e.get("alice", "/v1/tasks/steps")
	var d struct {
		StateEnteredAt *time.Time
		State          string
	}
	must(t, json.Unmarshal(w.Body.Bytes(), &d))
	if d.StateEnteredAt == nil || !d.StateEnteredAt.Equal(want) || d.State != "review" {
		t.Fatalf("detail: %s", w.Body)
	}
	list, _ = e.list("alice", "/v1/tasks?state=review")
	if len(list.Items) != 1 || list.Items[0]["stateEnteredAt"] != want.Format(time.RFC3339) {
		t.Fatalf("list: %v", list.Items)
	}
}

func TestReviewRequest(t *testing.T) {
	e := newEnv(t)
	seq := 0
	appendEvent := func(kind, data string) {
		t.Helper()
		seq++
		id := fmt.Sprintf("event%d", seq)
		if seq == 1 {
			id = "T"
		}
		ev := eventlog.Event{V: 1, ID: id, Seq: seq, Actor: "author", Time: base.Add(time.Duration(seq) * time.Minute), Kind: kind, Data: json.RawMessage(data)}
		_, _, err := e.s.AppendEvents(ctx, 1, []postgres.EventRecord{{RepoKey: "repo-a", TaskID: "T", CloneID: "c", Developer: "dev", Event: ev}})
		must(t, err)
		must(t, e.s.RefreshTask(ctx, 1, "repo-a", "T", projection.Fold))
	}
	var digest string
	request := func(subject string) {
		raw := ""
		if subject != "" {
			raw = fmt.Sprintf(`{"v":1,"task":"T","state":"review","subject":%q,"revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","checks":[{"stage":"test","status":"stale","evalId":"result"}]}`, subject)
		}
		digest = fmt.Sprintf("%x", sha256.Sum256([]byte(raw)))
		appendEvent("field", fmt.Sprintf(`{"name":"reviewRequest","value":%q}`, raw))
	}
	appendEvent("created", `{"state":"review","short":"s"}`)
	appendEvent("eval", `{"id":"result","stage":"test","verdict":"pass","sha":"old"}`)
	request("alice")
	appendEvent("note", `{"id":"N","kind":"decision","text":"update"}`)
	const path = "/v1/tasks/T"
	w := e.get("alice", path)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"waitingOnViewer":true`) || !strings.Contains(w.Body.String(), `"waitingSince":"2026-11-28T10:03:00Z"`) || !strings.Contains(w.Body.String(), `"status":"stale"`) {
		t.Fatal(w.Body)
	}
	if other := e.get("admin", path, "If-None-Match", w.Header().Get("ETag")); other.Code != 200 || !strings.Contains(other.Body.String(), `"waitingOnViewer":false`) {
		t.Fatal(other.Body)
	}
	if denied := e.get("bob", path); denied.Code != 404 {
		t.Fatal(denied.Code)
	}
	list, _ := e.list("alice", "/v1/tasks")
	if list.Items[0]["attention"].(map[string]any)["waitingOnViewer"] != true {
		t.Fatal(list)
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	observe := func(clone, author, hash, sha string, at time.Time) {
		must(t, e.s.TouchSource(ctx, 1, postgres.Source{RepoKey: "repo-a", CloneID: clone, Developer: author, WorkflowName: "wf", WorkflowVersion: 1,
			ReviewHeads: []reviewhead.Observation{{Task: "T", RequestHash: hash, SHA: sha, ObservedAt: at}}}, at))
	}
	check := func(want string) {
		t.Helper()
		got := e.get("alice", path).Body.String()
		if !strings.Contains(got, `"freshness":"`+want+`"`) || (want == "unknown") == strings.Contains(got, `"head":`) {
			t.Fatal(got)
		}
	}
	a, b := strings.Repeat("a", 40), strings.Repeat("b", 40)
	check("unknown")
	observe("c", "dev", digest, a, now.Add(-2*time.Minute))
	check("unknown")
	observe("c", "dev", digest, a, now)
	check("current")
	observe("x", "dev", digest, b, now)
	observe("c", "other", digest, b, now)
	observe("c", "dev", strings.Repeat("f", 64), b, now)
	check("current")
	observe("c", "dev", digest, b, now.Add(time.Microsecond))
	observe("c", "dev", digest, a, now)
	check("stale")
	observe("c", "dev", digest, "", now.Add(2*time.Microsecond))
	check("unknown")
	observe("c", "dev", digest, a, now.Add(3*time.Microsecond))
	check("current")
	request("")
	request("alice")
	observe("c", "dev", digest, a, now)
	check("unknown")
	observe("c", "dev", digest, a, time.Now().UTC())
	check("current")
	appendEvent("eval", `{"id":"new","stage":"test","verdict":"pass","sha":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}`)
	if got := e.get("alice", path).Body.String(); strings.Contains(got, `"checks":`) || !strings.Contains(got, `"waitingOnViewer":true`) {
		t.Fatal(got)
	}
	request("root")
	check("unknown")
	if got := e.get("alice", path).Body.String(); !strings.Contains(got, `"waitingOnViewer":false`) || strings.Contains(got, `"checks":`) {
		t.Fatal(got)
	}
	request("")
	if got := e.get("alice", path).Body.String(); strings.Contains(got, `"attention":`) {
		t.Fatal(got)
	}
	request("alice")
	appendEvent("transition", `{"from":"review","to":"build"}`)
	appendEvent("transition", `{"from":"build","to":"review"}`)
	if got := e.get("alice", path).Body.String(); strings.Contains(got, `"attention":`) {
		t.Fatal(got)
	}
}

func TestWorkflowGuidance(t *testing.T) {
	e := newEnv(t)
	e.seed("repo-a", "T", nil)
	at := time.Now().UTC()
	for _, clone := range []string{"other", "c"} {
		must(t, e.s.TouchSource(ctx, 1, postgres.Source{RepoKey: "repo-a", CloneID: clone, Developer: "dev", WorkflowName: "wf", WorkflowVersion: 1, WorkflowChecks: []workflowcheck.Observation{{Task: "T", State: "new", Action: "decide", Who: "human", ObservedAt: at}}}, at))
		page, _ := e.list("alice", "/v1/tasks?with_checks=true")
		if clone == "other" && len(page.Items) != 0 {
			t.Fatal(page)
		}
		if clone == "c" && (len(page.Items) != 1 || page.Items[0]["guidance"] == nil) {
			t.Fatal(page)
		}
	}
	ev := eventlog.Event{V: 1, ID: "N", Seq: 2, Actor: "x", Time: base.Add(time.Minute), Kind: "note", Data: json.RawMessage(`{"id":"N","kind":"decision","text":"update"}`)}
	_, _, err := e.s.AppendEvents(ctx, 1, []postgres.EventRecord{{RepoKey: "repo-a", TaskID: "T", CloneID: "c", Developer: "dev", Event: ev}})
	must(t, err)
	must(t, e.s.RefreshTask(ctx, 1, "repo-a", "T", projection.Fold))
	page, _ := e.list("alice", "/v1/tasks?with_checks=true")
	if len(page.Items) != 0 {
		t.Fatal(page)
	}
}

func TestOverview(t *testing.T) {
	e := newEnv(t)
	e.seed("repo-a", "T", func(r *postgres.TaskRow) {
		r.OpenBlocking = 2
		r.Doc = []byte(`{"task":{},"notes":[{"text":"note\u0000text"}],"review":{"subject":"alice","since":"2026-01-01T00:00:00Z"}}`)
	})
	e.seed("repo-a", "U", func(r *postgres.TaskRow) { r.WorkflowVersion = 2 })
	e.seed("repo-b", "T", nil)
	at := time.Now().UTC()
	must(t, e.s.TouchSource(ctx, 1, postgres.Source{RepoKey: "repo-a", CloneID: "c", Developer: "dev", WorkflowName: "wf", WorkflowVersion: 1, WorkflowChecks: []workflowcheck.Observation{{Task: "T", State: "new", Action: "review", Who: "agent", ObservedAt: at, Failures: []workflowcheck.Failure{{To: "done", Gate: "evals", Stage: "test"}}}}}, at))
	get := func(tok, q string) map[string]any {
		w := e.get(tok, "/v1/overview?"+q)
		if w.Code != 200 {
			t.Fatal(w.Code, w.Body)
		}
		var result map[string]any
		must(t, json.Unmarshal(w.Body.Bytes(), &result))
		return result
	}
	a := get("alice", "queue=mine")
	groups := a["groups"].([]any)
	if len(groups) != 2 || len(a["items"].([]any)) != 1 {
		t.Fatal(a)
	}
	g := groups[0].(map[string]any)
	for _, key := range []string{"all", "attention", "mine", "blocking", "blocked"} {
		if g[key] != float64(1) {
			t.Fatal(g)
		}
	}
	if len(get("admin", "queue=mine")["items"].([]any)) != 0 {
		t.Fatal("viewer leaked")
	}
	first := get("admin", "queue=all&limit=2")
	second := get("admin", "queue=all&limit=2&cursor="+first["next"].(string))
	if len(first["items"].([]any)) != 2 || len(second["items"].([]any)) != 1 || second["next"] != nil || first["revision"] != second["revision"] {
		t.Fatal(first, second)
	}
	if len(get("admin", "queue=unknown&workflow=wf+v2&repo=repo-a")["items"].([]any)) != 1 {
		t.Fatal("scope")
	}
	if len(get("alice", "queue=all&repo=repo-b")["groups"].([]any)) != 0 {
		t.Fatal("scope leaked")
	}
}
