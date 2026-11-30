package tasksapi_test

import (
	"encoding/json"
	"net/url"
	"reflect"
	"testing"
	"time"

	"github.com/AindriuB/rig-eventlog"
	"github.com/AindriuB/rig-hq/internal/store/postgres"
)

type coordItem struct {
	ID          string
	Coordinates struct {
		Developer   string
		Environment *string
	}
	Environments []string
}

func sp(s string) *string { return &s }

func (e *env) touch(repo, clone, dev string, label *string) {
	e.t.Helper()
	must(e.t, e.s.TouchSource(ctx, 1, postgres.Source{RepoKey: repo, CloneID: clone, Developer: dev,
		WorkflowName: "wf", WorkflowVersion: 1, Environment: label}, base))
}

// event appends one event for task id from clone by dev at seq.
func (e *env) event(repo, id, clone, dev string, seq int) {
	e.t.Helper()
	ev := eventlog.Event{V: 1, ID: id + "-" + clone + "-" + dev + "-" + string(rune('a'+seq)), Seq: seq, Actor: "x",
		Kind: "note", Time: base.Add(time.Duration(seq) * time.Second), Data: json.RawMessage(`{}`)}
	_, _, err := e.s.AppendEvents(ctx, 1, []postgres.EventRecord{{RepoKey: repo, TaskID: id, CloneID: clone, Developer: dev, Event: ev}})
	must(e.t, err)
}

func (e *env) items(tok, path string) []coordItem {
	e.t.Helper()
	w := e.get(tok, path)
	if w.Code != 200 {
		e.t.Fatalf("%s: %d %s", path, w.Code, w.Body)
	}
	var p struct{ Items []coordItem }
	must(e.t, json.Unmarshal(w.Body.Bytes(), &p))
	return p.Items
}

func coordIDs(it []coordItem) []string {
	out := []string{}
	for _, i := range it {
		out = append(out, i.ID)
	}
	return out
}

func TestCoordinatesTrailAndRelabel(t *testing.T) {
	e := newEnv(t)
	e.touch("repo-a", "C1", "ann", sp("homelab"))
	e.touch("repo-a", "C2", "bob", sp("mbp"))
	e.seed("repo-a", "T1", nil) // created event from clone "c", developer "dev"
	e.event("repo-a", "T1", "C1", "ann", 2)
	e.event("repo-a", "T1", "C2", "bob", 3)
	e.seed("repo-a", "KID", func(r *postgres.TaskRow) { r.Parent = "T1" })
	check := func(want []string) {
		t.Helper()
		it := e.items("alice", "/v1/tasks?repo=repo-a")
		var got *coordItem
		for i := range it {
			if it[i].ID == "T1" {
				got = &it[i]
			}
		}
		if got == nil || got.Coordinates.Developer != "bob" || got.Coordinates.Environment == nil ||
			*got.Coordinates.Environment != "mbp" || !reflect.DeepEqual(got.Environments, want) {
			t.Fatalf("list %+v want %v", got, want)
		}
		w := e.get("alice", "/v1/tasks/T1")
		var d struct {
			coordItem
			Children []coordItem
		}
		must(t, json.Unmarshal(w.Body.Bytes(), &d))
		if d.Coordinates.Developer != "bob" || *d.Coordinates.Environment != "mbp" || !reflect.DeepEqual(d.Environments, want) {
			t.Fatalf("detail %s", w.Body)
		}
		kid := d.Children[0]
		if kid.Coordinates.Environment != nil || kid.Environments == nil || len(kid.Environments) != 0 {
			t.Fatalf("child %+v", kid)
		}
	}
	check([]string{"homelab", "mbp"})
	e.touch("repo-a", "C1", "ann", sp("lab"))
	check([]string{"lab", "mbp"})
}

func TestCoordinatesTrailOrderedByFirstPos(t *testing.T) {
	e := newEnv(t)
	e.touch("repo-a", "CM", "ann", sp("mbp"))
	e.touch("repo-a", "CH", "bob", sp("homelab"))
	e.seed("repo-a", "O1", nil)
	e.event("repo-a", "O1", "CM", "ann", 2) // mbp first, sorts after homelab
	e.event("repo-a", "O1", "CH", "bob", 3)
	want := []string{"mbp", "homelab"}
	for _, i := range e.items("alice", "/v1/tasks?repo=repo-a") {
		if i.ID == "O1" && !reflect.DeepEqual(i.Environments, want) {
			t.Fatalf("list trail %v want %v", i.Environments, want)
		}
	}
	var d coordItem
	must(t, json.Unmarshal(e.get("alice", "/v1/tasks/O1").Body.Bytes(), &d))
	if !reflect.DeepEqual(d.Environments, want) {
		t.Fatalf("detail trail %v want %v", d.Environments, want)
	}
}

func TestCoordinatesNullEnvironment(t *testing.T) {
	e := newEnv(t)
	e.touch("repo-a", "CN", "ann", nil)
	e.touch("repo-a", "CL", "lia", sp("lab"))
	e.seed("repo-a", "N1", nil) // clone "c": no sources row
	e.seed("repo-a", "N2", nil)
	e.event("repo-a", "N2", "CN", "ann", 2) // sources row, null label
	e.seed("repo-a", "N3", nil)
	e.event("repo-a", "N3", "CL", "lia", 2) // earlier labelled clone
	e.event("repo-a", "N3", "", "zed", 3)   // latest event: empty clone
	want := map[string]struct {
		dev   string
		trail []string
	}{
		"N1": {"dev", []string{}},
		"N2": {"ann", []string{}},
		"N3": {"zed", []string{"lab"}},
	}
	items := e.items("alice", "/v1/tasks")
	if len(items) != len(want) {
		t.Fatalf("items %v want %d", coordIDs(items), len(want))
	}
	for _, i := range items {
		w, ok := want[i.ID]
		if !ok || i.Coordinates.Developer != w.dev || i.Coordinates.Environment != nil ||
			i.Environments == nil || !reflect.DeepEqual(i.Environments, w.trail) {
			t.Fatalf("%s: %+v want %+v", i.ID, i, w)
		}
	}
}

func TestEnvironmentAndAddressFilters(t *testing.T) {
	e := newEnv(t)
	e.touch("repo-a", "C1", "ann", sp("homelab"))
	e.touch("repo-a", "C2", "bob", sp("mbp"))
	e.touch("repo-a", "CX1", "x@y", sp("z"))
	e.touch("repo-a", "CX2", "x", sp("y@z"))
	e.touch("repo-b", "CB", "bob", sp("mbp"))
	e.seed("repo-a", "T1", nil)
	e.event("repo-a", "T1", "C1", "ann", 2)
	e.event("repo-a", "T1", "C2", "bob", 3)
	e.seed("repo-b", "B1", nil)
	e.event("repo-b", "B1", "CB", "bob", 2)
	e.seed("repo-a", "X1", nil)
	e.event("repo-a", "X1", "CX1", "x@y", 2)
	e.seed("repo-a", "X2", nil)
	e.event("repo-a", "X2", "CX2", "x", 2)

	q := func(tok string, kv ...string) []string {
		v := url.Values{}
		for i := 0; i < len(kv); i += 2 {
			v.Set(kv[i], kv[i+1])
		}
		return coordIDs(e.items(tok, "/v1/tasks?"+v.Encode()))
	}
	if got := q("admin", "environment", "homelab"); !reflect.DeepEqual(got, []string{"T1"}) {
		t.Fatalf("homelab %v", got)
	}
	if got := q("admin", "environment", "nope"); len(got) != 0 {
		t.Fatalf("nope %v", got)
	}
	if got := q("admin", "address", "bob@mbp:repo-a/slug"); !reflect.DeepEqual(got, []string{"T1"}) {
		t.Fatalf("addr %v", got)
	}
	if got := q("admin", "address", "bob@homelab:repo-a/slug"); len(got) != 0 {
		t.Fatalf("addr homelab %v", got)
	}
	if got := q("admin", "address", "x@y@z:repo-a/slug"); len(got) != 2 {
		t.Fatalf("ambiguous %v", got)
	}
	if got := q("admin", "environment", "mbp", "repo", "repo-a"); !reflect.DeepEqual(got, []string{"T1"}) {
		t.Fatalf("and %v", got)
	}
	// scope: alice sees repo-a only
	if got := q("alice", "environment", "mbp"); !reflect.DeepEqual(got, []string{"T1"}) {
		t.Fatalf("alice env %v", got)
	}
	if got := q("alice", "address", "bob@mbp:repo-b/slug"); len(got) != 0 {
		t.Fatalf("alice addr %v", got)
	}
	if got := q("admin", "address", "bob@mbp:repo-b/slug"); !reflect.DeepEqual(got, []string{"B1"}) {
		t.Fatalf("admin addr %v", got)
	}
	w := e.get("admin", "/v1/tasks?address=nobody")
	code(t, w, 400, "INVALID_PARAMETER")
	if !reflect.DeepEqual(w.Code, 400) || !containsParam(w.Body.String(), "address") {
		t.Fatalf("%s", w.Body)
	}
	code(t, e.get("admin", "/v1/tasks?environment="), 400, "INVALID_PARAMETER")
}

func containsParam(body, p string) bool {
	var v struct{ Param string }
	_ = json.Unmarshal([]byte(body), &v)
	if v.Param == p {
		return true
	}
	var w struct{ Extra struct{ Param string } }
	_ = json.Unmarshal([]byte(body), &w)
	return w.Extra.Param == p
}
