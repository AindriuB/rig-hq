package feedapi_test

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/AindriuB/rig-eventlog"
	"github.com/AindriuB/rig-hq/internal/auth"
	"github.com/AindriuB/rig-hq/internal/feedapi"
	"github.com/AindriuB/rig-hq/internal/projection"
	"github.com/AindriuB/rig-hq/internal/store/postgres"
	"github.com/AindriuB/rig-hq/internal/store/postgres/pgtest"
)

var ctx = context.Background()

type fakeAuth struct{}

func (fakeAuth) Authenticate(_ context.Context, token string) (auth.Principal, error) {
	switch token {
	case "ann":
		return auth.Principal{Subject: "ann", RealmID: 1, Scopes: []string{auth.ScopeRead}}, nil
	case "admin":
		return auth.Principal{Subject: "root", RealmID: 1, Scopes: []string{auth.ScopeRead, auth.ScopeAdmin}}, nil
	case "nobody":
		return auth.Principal{Subject: "zed", RealmID: 1, Scopes: []string{auth.ScopeRead}}, nil
	case "noread":
		return auth.Principal{Subject: "ann", RealmID: 1, Scopes: []string{auth.ScopeEventsWrite}}, nil
	}
	return auth.Principal{}, auth.ErrInvalidToken
}

func rec(repo, task, id, kind string, raw string) postgres.EventRecord {
	e := eventlog.Event{V: 1, ID: id, Seq: 1, Time: time.Date(2026, 11, 28, 10, 0, 0, 0, time.UTC), Actor: "a", Kind: kind}
	r := postgres.EventRecord{RepoKey: repo, TaskID: task, CloneID: "c1", Developer: "dev", Event: e}
	if raw != "" {
		r.Raw = json.RawMessage(raw)
	}
	return r
}

func setup(t *testing.T) (*postgres.Store, http.Handler) {
	s := pgtest.New(t)
	mux := http.NewServeMux()
	for _, rt := range feedapi.Routes(feedapi.Deps{Store: s, Log: slog.Default()}) {
		mux.Handle(rt.Pattern, rt.Handler)
	}
	return s, auth.Middleware(fakeAuth{})(mux)
}

// feedSettle waits until the feed shows n events: xmin is cluster-wide, so a
// transaction in another database on a shared server can briefly hold it back.
func feedSettle(t *testing.T, s *postgres.Store, n int) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		items, err := s.Feed(ctx, 1, postgres.FeedFilter{Limit: 1000})
		if err != nil {
			t.Fatal(err)
		}
		if len(items) >= n {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("feed shows %d of %d events", len(items), n)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func get(h http.Handler, tok, target string) *httptest.ResponseRecorder {
	req := httptest.NewRequest("GET", target, nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

type body struct {
	Items []struct {
		Repo       string          `json:"repo"`
		Task       *string         `json:"task"`
		Developer  string          `json:"developer"`
		Clone      string          `json:"clone"`
		ReceivedAt string          `json:"receivedAt"`
		Event      json.RawMessage `json:"event"`
	} `json:"items"`
	Next string `json:"next"`
}

func decode(t *testing.T, w *httptest.ResponseRecorder) body {
	t.Helper()
	if w.Code != 200 {
		t.Fatalf("status %d: %s", w.Code, w.Body)
	}
	var b body
	if err := json.Unmarshal(w.Body.Bytes(), &b); err != nil {
		t.Fatal(err)
	}
	return b
}

func TestFeedHTTP(t *testing.T) {
	s, h := setup(t)
	raw := `{"v":1,"id":"01A","seq":1,"time":"2026-11-28T10:00:00Z","actor":"a","kind":"note",  "x":1}`
	if _, _, err := s.AppendEvents(ctx, 1, []postgres.EventRecord{
		rec("r", "t1", "01A", "note", raw),
		rec("r", "", "01B", "note", ""),
		rec("r", "t1", "01C", "note", ""),
	}); err != nil {
		t.Fatal(err)
	}
	feedSettle(t, s, 3)
	b := decode(t, get(h, "admin", "/v1/events?limit=2"))
	if len(b.Items) != 2 || b.Next == "" {
		t.Fatalf("%+v", b)
	}
	it := b.Items[0]
	if it.Repo != "r" || it.Task == nil || *it.Task != "t1" || it.Developer != "dev" || it.Clone != "c1" || it.ReceivedAt == "" {
		t.Fatalf("%+v", it)
	}
	if string(it.Event) != raw {
		t.Fatalf("event not byte-for-byte: %s", it.Event)
	}
	if b.Items[1].Task != nil {
		t.Fatalf("repo note task: %v", *b.Items[1].Task)
	}
	w := get(h, "admin", "/v1/events?limit=2")
	if l := w.Header().Get("Link"); !strings.Contains(l, `rel="next"`) || !strings.Contains(l, "since=") {
		t.Fatalf("Link %q", l)
	}
	b2 := decode(t, get(h, "admin", "/v1/events?limit=2&since="+b.Next))
	if len(b2.Items) != 1 {
		t.Fatalf("%+v", b2)
	}
	w = get(h, "admin", "/v1/events?limit=2&since="+b2.Next)
	if w.Header().Get("Link") != "" {
		t.Fatalf("Link on empty page")
	}
	b3 := decode(t, w)
	if len(b3.Items) != 0 || b3.Next != b2.Next || string(w.Body.Bytes()[:12]) != `{"items":[],` {
		t.Fatalf("empty page: %s", w.Body)
	}
}

func TestFeedHTTPErrors(t *testing.T) {
	_, h := setup(t)
	for _, c := range []struct {
		target, code string
		status       int
	}{
		{"/v1/events?since=%25%25", "INVALID_CURSOR", 400},
		{"/v1/events?since=e30", "", 200}, // {} is the start cursor
		{"/v1/events?since=eyJ4IjoxLCJ6IjoyfQ", "INVALID_CURSOR", 400},
		{"/v1/events?bogus=1", "UNKNOWN_PARAMETER", 400},
		{"/v1/events?limit=0", "INVALID_PARAMETER", 400},
		{"/v1/events?limit=1001", "INVALID_PARAMETER", 400},
	} {
		w := get(h, "admin", c.target)
		if w.Code != c.status || (c.code != "" && !strings.Contains(w.Body.String(), c.code)) {
			t.Errorf("%s: %d %s", c.target, w.Code, w.Body)
		}
	}
	if w := get(h, "noread", "/v1/events"); w.Code != 403 {
		t.Fatalf("no rig.read: %d", w.Code)
	}
	if w := get(h, "bad", "/v1/events"); w.Code != 401 {
		t.Fatalf("bad token: %d", w.Code)
	}
}

func TestFeedHTTPScopeAndKind(t *testing.T) {
	s, h := setup(t)
	if err := s.CreateTeam(ctx, 1, "a"); err != nil {
		t.Fatal(err)
	}
	if err := s.AddMember(ctx, 1, "a", "ann"); err != nil {
		t.Fatal(err)
	}
	if err := s.MapRepo(ctx, 1, "a", "ra"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.AppendEvents(ctx, 1, []postgres.EventRecord{
		rec("ra", "t1", "01A", "note", ""), rec("ra", "t1", "01B", "transition", ""), rec("rb", "t1", "01C", "note", ""),
	}); err != nil {
		t.Fatal(err)
	}
	feedSettle(t, s, 3)
	if n := len(decode(t, get(h, "ann", "/v1/events")).Items); n != 2 {
		t.Fatalf("ann sees %d", n)
	}
	if n := len(decode(t, get(h, "admin", "/v1/events")).Items); n != 3 {
		t.Fatalf("admin sees %d", n)
	}
	b := decode(t, get(h, "nobody", "/v1/events"))
	if len(b.Items) != 0 || b.Next == "" {
		t.Fatalf("nobody: %+v", b)
	}
	if n := len(decode(t, get(h, "admin", "/v1/events?kind=transition&kind=other")).Items); n != 1 {
		t.Fatalf("kind filter: %d", n)
	}
}

func TestFeedEmptyParams(t *testing.T) {
	_, h := setup(t)
	for _, c := range []struct{ target, param string }{
		{"/v1/events?since=", "since"},
		{"/v1/events?kind=", "kind"},
		{"/v1/events?kind=transition&kind=", "kind"},
	} {
		w := get(h, "admin", c.target)
		if w.Code != 400 || !strings.Contains(w.Body.String(), "INVALID_PARAMETER") ||
			!strings.Contains(w.Body.String(), `"param":"`+c.param+`"`) {
			t.Errorf("%s: %d %s", c.target, w.Code, w.Body)
		}
	}
	if w := get(h, "admin", "/v1/events"); w.Code != 200 {
		t.Fatalf("bare feed: %d %s", w.Code, w.Body)
	}
}

// feedWorkflowRaw is a created event naming a workflow; wf is the JSON of
// data.workflow, or empty for none. The odd spacing catches re-encoding.
func feedWorkflowRaw(id, wf string) string {
	data := `{"short":"t","slug":"s","state":"new"}`
	if wf != "" {
		data = `{"short":"t","slug":"s","state":"new","workflow":` + wf + `}`
	}
	return fmt.Sprintf(`{"v":1,"id":%q,"seq":1,"time":"2026-11-28T10:00:00Z","actor":"a","kind":"created",  "data":%s}`, id, data)
}

func feedWorkflowAppend(t *testing.T, s *postgres.Store, recs ...postgres.EventRecord) {
	t.Helper()
	if _, _, err := s.AppendEvents(ctx, 1, recs); err != nil {
		t.Fatal(err)
	}
}

func feedWorkflowRefresh(t *testing.T, s *postgres.Store, repo, task string) {
	t.Helper()
	if err := s.RefreshTask(ctx, 1, repo, task, projection.Fold); err != nil {
		t.Fatal(err)
	}
}

type feedWorkflowItem struct {
	Repo     string          `json:"repo"`
	Workflow json.RawMessage `json:"workflow"`
	Event    json.RawMessage `json:"event"`
}

// feedWorkflowPage returns one page, each item as "repo/eventID workflow".
func feedWorkflowPage(t *testing.T, h http.Handler, tok, target string) (items []feedWorkflowItem, got []string, next string) {
	t.Helper()
	w := get(h, tok, target)
	var b struct {
		Items []feedWorkflowItem `json:"items"`
		Next  string             `json:"next"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &b); w.Code != 200 || err != nil {
		t.Fatalf("%s: %d %s", target, w.Code, w.Body)
	}
	for _, it := range b.Items {
		var e struct{ ID string }
		if err := json.Unmarshal(it.Event, &e); err != nil {
			t.Fatal(err)
		}
		got = append(got, it.Repo+"/"+e.ID+" "+string(it.Workflow))
	}
	return b.Items, got, b.Next
}

func feedWorkflowEq(t *testing.T, got []string, want ...string) {
	t.Helper()
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("got %q want %q", got, want)
	}
}

func TestFeedWorkflowNamed(t *testing.T) {
	s, h := setup(t)
	raw := feedWorkflowRaw("01A", `{"name":"kit-loop","version":7}`)
	feedWorkflowAppend(t, s, rec("r", "t1", "01A", "created", raw))
	feedWorkflowRefresh(t, s, "r", "t1")
	feedSettle(t, s, 1)
	items, got, _ := feedWorkflowPage(t, h, "admin", "/v1/events")
	feedWorkflowEq(t, got, `r/01A {"name":"kit-loop","version":7}`)
	if string(items[0].Event) != raw {
		t.Fatalf("event not byte-for-byte: %s", items[0].Event)
	}
}

func TestFeedWorkflowNull(t *testing.T) {
	s, h := setup(t)
	feedWorkflowAppend(t, s,
		rec("r", "", "01A", "note", ""),
		rec("r", "t1", "01B", "created", feedWorkflowRaw("01B", `{"name":"wf","version":2}`)),
		rec("r", "t2", "01C", "created", feedWorkflowRaw("01C", "")),
	)
	feedWorkflowRefresh(t, s, "r", "t2")
	feedSettle(t, s, 3)
	_, got, _ := feedWorkflowPage(t, h, "admin", "/v1/events")
	feedWorkflowEq(t, got, "r/01A null", "r/01B null", "r/01C null")
	feedWorkflowRefresh(t, s, "r", "t1")
	_, got, _ = feedWorkflowPage(t, h, "admin", "/v1/events")
	feedWorkflowEq(t, got, "r/01A null", `r/01B {"name":"wf","version":2}`, "r/01C null")
}

func TestFeedWorkflowVersions(t *testing.T) {
	s, h := setup(t)
	feedWorkflowAppend(t, s,
		rec("r", "t1", "01A", "created", feedWorkflowRaw("01A", `{"name":"wf","version":1}`)),
		rec("r", "t2", "01B", "created", feedWorkflowRaw("01B", `{"name":"wf","version":2}`)),
		rec("r", "t3", "01C", "created", feedWorkflowRaw("01C", `{"name":"wf"}`)),
	)
	for _, task := range []string{"t1", "t2", "t3"} {
		feedWorkflowRefresh(t, s, "r", task)
	}
	feedSettle(t, s, 3)
	_, got, _ := feedWorkflowPage(t, h, "admin", "/v1/events")
	feedWorkflowEq(t, got, `r/01A {"name":"wf","version":1}`, `r/01B {"name":"wf","version":2}`,
		`r/01C {"name":"wf","version":0}`)
}

func TestFeedWorkflowScopeAndPaging(t *testing.T) {
	s, h := setup(t)
	for _, err := range []error{
		s.CreateTeam(ctx, 1, "a"), s.AddMember(ctx, 1, "a", "ann"), s.MapRepo(ctx, 1, "a", "ra"),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	feedWorkflowAppend(t, s,
		rec("ra", "t1", "01A", "created", feedWorkflowRaw("01A", `{"name":"alpha","version":1}`)),
		rec("rb", "t1", "01B", "created", feedWorkflowRaw("01B", `{"name":"beta","version":2}`)),
		rec("ra", "t1", "01C", "note", ""),
		rec("rb", "t1", "01D", "note", ""),
	)
	feedWorkflowRefresh(t, s, "ra", "t1")
	feedWorkflowRefresh(t, s, "rb", "t1")
	feedSettle(t, s, 4)
	walk := func(tok string) (all []string) {
		t.Helper()
		target := "/v1/events?limit=1"
		for range 10 {
			_, got, next := feedWorkflowPage(t, h, tok, target)
			if len(got) == 0 {
				return all
			}
			all = append(all, got...)
			target = "/v1/events?limit=1&since=" + next
		}
		t.Fatalf("paging does not end: %q", all)
		return nil
	}
	const alpha, beta = ` {"name":"alpha","version":1}`, ` {"name":"beta","version":2}`
	feedWorkflowEq(t, walk("admin"), "ra/01A"+alpha, "rb/01B"+beta, "ra/01C"+alpha, "rb/01D"+beta)
	feedWorkflowEq(t, walk("ann"), "ra/01A"+alpha, "ra/01C"+alpha)
}
