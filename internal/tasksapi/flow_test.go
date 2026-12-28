package tasksapi_test

import (
	"bytes"
	"encoding/json"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/AindriuB/rig-hq/internal/httpx"
	"github.com/AindriuB/rig-hq/internal/store/postgres"
)

// flowTask seeds an open task updated just now, then applies mut.
func (e *env) flowTask(repo, id string, mut func(*postgres.TaskRow)) {
	e.t.Helper()
	e.seed(repo, id, func(r *postgres.TaskRow) {
		r.State, r.Updated, r.Created = "doing", time.Now(), time.Now()
		if mut != nil {
			mut(r)
		}
	})
}

// flowDoc makes the folded document of a task, with a review request when
// reviewer is set and an open finding when severity is.
func flowDoc(r *postgres.TaskRow, reviewer, severity string) {
	doc := map[string]any{"task": map[string]any{"id": r.TaskID}, "findings": []any{}, "notes": []any{}}
	if reviewer != "" {
		doc["review"] = map[string]any{"subject": reviewer, "since": time.Now().Add(-time.Hour)}
	}
	if severity != "" {
		doc["findings"] = []any{map[string]any{"severity": severity, "status": "open"}}
		r.OpenFindings = 1
	}
	r.Doc, _ = json.Marshal(doc)
}

// flowEnv has in repo-a: w waiting on alice, s with a blocking finding, u with
// nothing and f finished; and o in repo-b.
func flowEnv(t *testing.T) *env {
	t.Helper()
	e := newEnv(t)
	e.flowTask("repo-a", "w", func(r *postgres.TaskRow) {
		r.Developers = []string{"ann"}
		flowDoc(r, "alice", "")
	})
	e.flowTask("repo-a", "s", func(r *postgres.TaskRow) {
		r.Developers = []string{"ben"}
		flowDoc(r, "", "P1")
	})
	e.flowTask("repo-a", "u", func(r *postgres.TaskRow) {
		r.Developers, r.State, r.WorkflowVersion = []string{"ann"}, "new", 2
	})
	e.flowTask("repo-a", "f", func(r *postgres.TaskRow) {
		r.State = "merged"
		r.Transitions = []postgres.TransitionRow{{Seq: 2, EventID: "f2", From: "doing", To: "merged", Time: time.Now()}}
	})
	e.flowTask("repo-b", "o", func(r *postgres.TaskRow) { r.Developers = []string{"cat"} })
	return e
}

// members returns the keys of a JSON object in the order written.
func members(t *testing.T, raw []byte) ([]string, map[string]json.RawMessage) {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(raw))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		t.Fatalf("not an object: %s", raw)
	}
	var keys []string
	values := map[string]json.RawMessage{}
	for dec.More() {
		tok, err := dec.Token()
		must(t, err)
		var v json.RawMessage
		must(t, dec.Decode(&v))
		keys = append(keys, tok.(string))
		values[tok.(string)] = v
	}
	return keys, values
}

func first(t *testing.T, raw json.RawMessage) []byte {
	t.Helper()
	var l []json.RawMessage
	must(t, json.Unmarshal(raw, &l))
	if len(l) == 0 {
		t.Fatalf("empty list %s", raw)
	}
	return l[0]
}

type flowBody struct {
	Totals  postgres.FlowTotals
	Reasons []struct {
		Key   string
		Since *string
	}
	Yours []map[string]any
}

func (e *env) flow(tok, query string) flowBody {
	e.t.Helper()
	w := e.get(tok, "/v1/flow?"+query)
	if w.Code != 200 {
		e.t.Fatalf("%s: %d %s", query, w.Code, w.Body)
	}
	var f flowBody
	if err := json.Unmarshal(w.Body.Bytes(), &f); err != nil {
		e.t.Fatalf("%s: %v: %q", query, err, w.Body)
	}
	return f
}

func TestFlowResponseShape(t *testing.T) {
	e := newEnv(t)
	w := e.get("alice", "/v1/flow")
	if w.Code != 200 || w.Header().Get("Cache-Control") != "private, no-store" || w.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("%d %v %s", w.Code, w.Header(), w.Body)
	}
	_, empty := members(t, w.Body.Bytes())
	for _, k := range []string{"workflows", "people", "reasons", "yours"} {
		if string(empty[k]) != "[]" {
			t.Errorf("empty %s = %s", k, empty[k])
		}
	}
	e = flowEnv(t)
	w = e.get("alice", "/v1/flow")
	order := func(name string, raw []byte, want string) map[string]json.RawMessage {
		t.Helper()
		keys, values := members(t, raw)
		if got := strings.Join(keys, " "); got != want {
			t.Errorf("%s members %q, want %q", name, got, want)
		}
		return values
	}
	top := order("flow", w.Body.Bytes(), "asOf nextExpiry thresholds totals workflows people reasons yours")
	if string(top["nextExpiry"]) != "null" {
		t.Errorf("nextExpiry %s", top["nextExpiry"])
	}
	if got := string(top["thresholds"]); got != `{"inactiveDays":5,"oldDays":28,"finishedDays":7}` {
		t.Errorf("thresholds %s", got)
	}
	order("totals", top["totals"], "open yours stuck onTrack unassessed needsSomeone finished")
	wf := order("workflow", first(t, top["workflows"]), "name version basis initial oldInitial states edges")
	if string(wf["initial"]) != "null" {
		t.Errorf("initial %s", wf["initial"])
	}
	order("state", first(t, wf["states"]), "name declared final open yours stuck onTrack unassessed finished")
	order("edge", first(t, wf["edges"]), "from to declared")
	person := order("person", first(t, top["people"]), "subject open yours stuck onTrack unassessed waitingFor waitingSince")
	if string(person["waitingSince"]) != "null" {
		t.Errorf("waitingSince %s", person["waitingSince"])
	}
	reason := order("reason", first(t, top["reasons"]), "key kind text since sinceBasis count")
	if string(reason["since"]) != "null" {
		t.Errorf("since %s", reason["since"])
	}
	_, yours := members(t, first(t, top["yours"]))
	if string(yours["status"]) != `"yours"` || !strings.Contains(string(yours["reasons"]), `"waiting_on:alice"`) || string(yours["id"]) != `"w"` {
		t.Errorf("yours %v", yours)
	}
}

func TestFlowFilters(t *testing.T) {
	e := flowEnv(t)
	for query, want := range map[string][2]int{ // open, finished
		"":                                     {4, 1},
		"team=a":                               {3, 1},
		"repo=repo-b":                          {1, 0},
		"repo=repo-a&repo=repo-b":              {4, 1},
		"developer=ben":                        {1, 0},
		"developer=ben&developer=cat":          {2, 0},
		"state=new":                            {1, 0},
		"state=new&state=merged":               {1, 1},
		"workflow=" + url.QueryEscape("wf v2"): {1, 0},
	} {
		if got := e.flow("admin", query).Totals; got.Open != want[0] || got.Finished != want[1] {
			t.Errorf("%q: open %d finished %d, want %v", query, got.Open, got.Finished, want)
		}
	}
	for _, p := range []string{"queue", "limit", "cursor"} {
		code(t, e.get("admin", "/v1/flow?"+p+"=1"), 400, "UNKNOWN_PARAMETER")
	}
	for _, p := range []string{"team", "repo", "developer", "state", "workflow"} {
		code(t, e.get("admin", "/v1/flow?"+p+"="), 400, "INVALID_PARAMETER")
	}
	code(t, e.get("noread", "/v1/flow"), 403, "INSUFFICIENT_SCOPE")
}

func TestFlowDependsOnTheViewer(t *testing.T) {
	e := flowEnv(t)
	alice, admin := e.flow("alice", ""), e.flow("admin", "team=a")
	if alice.Totals.Yours != 1 || alice.Totals.Stuck != 1 || len(alice.Yours) != 1 {
		t.Errorf("alice %+v", alice)
	}
	if admin.Totals.Yours != 0 || admin.Totals.Stuck != 2 || len(admin.Yours) != 0 {
		t.Errorf("admin %+v", admin)
	}
	for _, query := range []string{"repo=repo-a", "team=a"} {
		if got := e.flow("bob", query); got.Totals != (postgres.FlowTotals{}) {
			t.Errorf("bob %s: %+v", query, got.Totals)
		}
	}
	if got := e.flow("nobody", ""); got.Totals != (postgres.FlowTotals{}) {
		t.Errorf("nobody %+v", got.Totals)
	}
}

func TestFlowListFilters(t *testing.T) {
	e := flowEnv(t)
	for query, want := range map[string]string{
		"status=yours":                          "w",
		"status=stuck":                          "s",
		"status=unassessed":                     "o u",
		"status=on_track":                       "",
		"status=yours&status=stuck":             "s w",
		"reason=blocking_findings":              "s",
		"reason=waiting_on":                     "w",
		"reason=waiting_on:alice":               "w",
		"reason=waiting_on:zed":                 "",
		"reason=inactive":                       "",
		"reason=human_action":                   "",
		"reason=human_action:merge":             "",
		"reason=limit_reached":                  "",
		"waiting_on=alice":                      "w",
		"waiting_on=zed":                        "",
		"workflow=" + url.QueryEscape("wf v2"):  "u",
		"status=unassessed&waiting_on=alice":    "",
		"status=stuck&reason=blocking_findings": "s",
	} {
		p, _ := e.list("alice", "/v1/tasks?"+query)
		got := ids(p)
		slices.Sort(got)
		// alice sees team a only, so o is never hers.
		want := strings.TrimPrefix(want, "o ")
		if strings.Join(got, " ") != want {
			t.Errorf("%s: %v, want %q", query, got, want)
		}
	}
	var seen []string
	path := "/v1/tasks?status=yours&status=stuck&limit=1"
	for range 3 {
		p, w := e.list("alice", path)
		seen = append(seen, ids(p)...)
		if p.Next == nil {
			break
		}
		link := w.Header().Get("Link")
		path = strings.TrimSuffix(strings.TrimPrefix(link, "<"), `>; rel="next"`)
		u, err := url.Parse(path)
		must(t, err)
		if u.Query().Get("cursor") != *p.Next || !slices.Equal(u.Query()["status"], []string{"yours", "stuck"}) {
			t.Fatalf("link %q next %q", link, *p.Next)
		}
	}
	slices.Sort(seen)
	if !slices.Equal(seen, []string{"s", "w"}) {
		t.Errorf("paged %v", seen)
	}
	for query, param := range map[string]string{
		"status=done": "status", "status=stuck&status=x": "status", "reason=late": "reason",
		"reason=late:x": "reason", "with_status=yes": "with_status",
		"status=": "status", "reason=": "reason", "waiting_on=": "waiting_on", "with_status=": "with_status",
	} {
		w := e.get("alice", "/v1/tasks?"+query)
		code(t, w, 400, "INVALID_PARAMETER")
		if !strings.Contains(w.Body.String(), `"param":"`+param+`"`) {
			t.Errorf("%s: %s", query, w.Body)
		}
	}
}

func TestFlowStatusOnlyWhenAsked(t *testing.T) {
	e := flowEnv(t)
	e.flowTask("repo-a", "kid", func(r *postgres.TaskRow) { r.Parent = "s" })
	p, _ := e.list("alice", "/v1/tasks?with_status=true")
	got := map[string]map[string]any{}
	for _, it := range p.Items {
		got[it["id"].(string)] = it
	}
	if v, ok := got["f"]["status"]; !ok || v != nil {
		t.Errorf("finished status %v %v", v, ok)
	}
	if l, ok := got["f"]["reasons"].([]any); !ok || len(l) != 0 {
		t.Errorf("finished reasons %v", got["f"]["reasons"])
	}
	if l, _ := got["s"]["reasons"].([]any); got["s"]["status"] != "stuck" || len(l) != 1 {
		t.Errorf("stuck %v", got["s"])
	}
	if got["w"]["status"] != "yours" {
		t.Errorf("yours %v", got["w"])
	}
	for _, path := range []string{"/v1/tasks", "/v1/tasks?with_status=false", "/v1/tasks?status=stuck",
		"/v1/tasks/s?repo=repo-a", "/v1/overview?queue=all"} {
		w := e.get("alice", path)
		if w.Code != 200 {
			t.Errorf("%s: %d %s", path, w.Code, w.Body)
		}
		var body struct {
			Items    []map[string]any
			Children []map[string]any
		}
		must(t, json.Unmarshal(w.Body.Bytes(), &body))
		if strings.HasPrefix(path, "/v1/tasks/") && len(body.Children) != 1 {
			t.Fatalf("children %s", w.Body)
		}
		for _, it := range append(body.Items, body.Children...) {
			for _, k := range []string{"status", "reasons"} {
				if _, ok := it[k]; ok {
					t.Errorf("%s: item has %s", path, k)
				}
			}
		}
	}
}

func TestFlowRepoAndDeveloperRepeatOnlyWithNewParameters(t *testing.T) {
	e := flowEnv(t)
	for query, want := range map[string]string{
		"repo=repo-b&repo=repo-a":                                          "o",
		"repo=repo-b&repo=repo-a&with_checks=false":                        "o",
		"developer=cat&developer=ben":                                      "o",
		"repo=repo-b&repo=repo-a&with_status=false":                        "f o s u w",
		"repo=repo-b&repo=repo-a&with_status=true":                         "f o s u w",
		"developer=cat&developer=ben&with_status=false":                    "o s",
		"developer=cat&developer=ben&status=stuck":                         "s",
		"developer=cat&developer=ben&reason=blocking_findings":             "s",
		"developer=cat&developer=ben&waiting_on=alice":                     "",
		"developer=cat&developer=ben&workflow=" + url.QueryEscape("wf v1"): "o s",
	} {
		p, _ := e.list("admin", "/v1/tasks?"+query)
		got := ids(p)
		slices.Sort(got)
		if strings.Join(got, " ") != want {
			t.Errorf("%s: %v, want %q", query, got, want)
		}
	}
}

// A stored time outside the years JSON carries must not empty the answer.
func TestFlowTimesJSONCannotCarry(t *testing.T) {
	late := time.Date(10000, 1, 2, 0, 0, 0, 0, time.UTC)
	early := time.Date(-1, 6, 1, 0, 0, 0, 0, time.UTC)
	stale := time.Now().AddDate(0, 0, -6)
	for name, c := range map[string]struct {
		key, since string
		mut        func(*postgres.TaskRow)
	}{
		"last update": {"inactive", "last_activity", func(r *postgres.TaskRow) {
			r.Created, r.Updated = early, early
			flowDoc(r, "alice", "")
		}},
		"last update late": {"waiting_on:alice", "", func(r *postgres.TaskRow) {
			r.Created, r.Updated = late, late
			flowDoc(r, "alice", "")
		}},
		"state entered": {"blocking_findings", "state_entered", func(r *postgres.TaskRow) {
			r.Created, r.Updated = stale, stale
			flowDoc(r, "alice", "P1")
			r.Transitions = []postgres.TransitionRow{{Seq: 2, EventID: "e2", From: "new", To: "doing", Time: early}}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.flowTask("repo-a", "x", c.mut)
			// The viewer's own task is in yours; anyone else's is in reasons.
			yours, stuck := e.flow("alice", ""), e.flow("admin", "")
			if len(yours.Yours) != 1 || stuck.Totals.Stuck != 1 {
				t.Fatalf("yours %+v stuck %+v", yours, stuck.Totals)
			}
			p, _ := e.list("alice", "/v1/tasks?with_status=true")
			if len(p.Items) != 1 {
				t.Fatalf("page %+v", p)
			}
			if c.since == "" {
				return
			}
			found := false
			for _, r := range stuck.Reasons {
				if r.Key == c.key {
					found = true
					if r.Since != nil {
						t.Errorf("since %s", *r.Since)
					}
				}
			}
			if !found {
				t.Fatalf("no reason %s in %+v", c.key, stuck.Reasons)
			}
			for _, item := range []map[string]any{yours.Yours[0], p.Items[0]} {
				for _, raw := range item["reasons"].([]any) {
					if r := raw.(map[string]any); r["key"] == c.key && r["since"] != nil {
						t.Errorf("item since %v", r["since"])
					}
				}
			}
		})
	}
}

// A last update outside the years JSON carries must still page through.
func TestFlowListPagesPastTimesJSONCannotCarry(t *testing.T) {
	e := newEnv(t)
	normal := time.Date(2026, 1, 2, 3, 4, 5, 6000, time.Local)
	for id, at := range map[string]time.Time{
		"late2": time.Date(10000, 1, 3, 0, 0, 0, 0, time.UTC),
		"late1": time.Date(10000, 1, 2, 0, 0, 0, 0, time.UTC),
		"n":     normal,
		"old":   normal.Add(-time.Hour),
	} {
		e.flowTask("repo-a", id, func(r *postgres.TaskRow) { r.Created, r.Updated = at, at })
	}
	var seen []string
	var last *string
	query := "/v1/tasks?with_status=true&limit=1"
	for path := query; len(seen) < 6; path = query + "&cursor=" + url.QueryEscape(*last) {
		p, _ := e.list("alice", path)
		seen = append(seen, ids(p)...)
		if len(seen) == 3 {
			// An in-range cursor keeps its old bytes.
			want := httpx.EncodeCursor(postgres.TaskCursor{Updated: normal, Repo: "repo-a", ID: "n"})
			if p.Next == nil || *p.Next != want {
				t.Errorf("in-range cursor %v, want %s", p.Next, want)
			}
		}
		if last = p.Next; last == nil {
			break
		}
		if *last == "" {
			t.Fatalf("empty cursor after %v", seen)
		}
	}
	if want := []string{"late2", "late1", "n", "old"}; !slices.Equal(seen, want) {
		t.Errorf("paged %v, want %v", seen, want)
	}
	both := httpx.EncodeCursor(map[string]any{"u": normal, "um": 1, "r": "repo-a", "i": "n"})
	code(t, e.get("alice", "/v1/tasks?cursor="+both), 400, "INVALID_CURSOR")
	neither := httpx.EncodeCursor(map[string]any{"r": "repo-a", "i": "n"})
	e.list("alice", "/v1/tasks?cursor="+neither)
}

// JSON checks the year in the time's own zone, so a server away from UTC must
// still write a stored time at either end of the range.
func TestFlowStateEnteredAtInServerZone(t *testing.T) {
	old := time.Local
	defer func() { time.Local = old }()
	for name, c := range map[string]struct {
		offset int
		at     time.Time
	}{
		"end, east of UTC":   {5 * 3600, time.Date(9999, 12, 31, 23, 30, 0, 0, time.UTC)},
		"start, west of UTC": {-5 * 3600, time.Date(0, 1, 1, 0, 30, 0, 0, time.UTC)},
	} {
		t.Run(name, func(t *testing.T) {
			time.Local = time.FixedZone("X", c.offset)
			e := newEnv(t)
			e.flowTask("repo-a", "x", func(r *postgres.TaskRow) {
				flowDoc(r, "alice", "")
				r.Transitions = []postgres.TransitionRow{{Seq: 2, EventID: "e2", From: "new", To: "doing", Time: c.at}}
			})
			want := c.at.Format(time.RFC3339)
			if got := e.flow("alice", "").Yours; len(got) != 1 || got[0]["stateEnteredAt"] != want {
				t.Errorf("yours %v, want %s", got, want)
			}
			p, _ := e.list("alice", "/v1/tasks?with_status=true")
			if len(p.Items) != 1 || p.Items[0]["stateEnteredAt"] != want {
				t.Errorf("page %v, want %s", p.Items, want)
			}
		})
	}
}
