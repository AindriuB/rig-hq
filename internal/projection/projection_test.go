package projection_test

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/AindriuB/rig-eventlog"
	"github.com/AindriuB/rig-hq/internal/config"
	"github.com/AindriuB/rig-hq/internal/projection"
)

func pev(seq int, id, kind, data string) eventlog.Event {
	return eventlog.Event{V: 1, ID: id, Seq: seq, Actor: "a", Kind: kind, Data: json.RawMessage(data),
		Time: time.Date(2026, 11, 28, 10, seq, 0, 0, time.UTC)}
}

func TestFoldRow(t *testing.T) {
	evs := []eventlog.Event{
		pev(1, "T1", "created", `{"short":"t-1","slug":"s","title":"T","state":"new","workflow":{"name":"wf","version":3},"parent":"P1"}`),
		pev(2, "E2", "transition", `{"from":"new","to":"doing","pr":7}`),
		pev(3, "E3", "field", `{"name":"title","value":"Renamed"}`),
		pev(4, "E4", "count", `{"counter":"rounds","by":2}`),
		pev(5, "F1", "finding", `{"id":"F1","short":"f-1","severity":"P1","key":"k1","summary":"x"}`),
		pev(6, "F2", "finding", `{"id":"F2","short":"f-2","severity":"P3","key":"k2","summary":"y"}`),
		pev(7, "E7", "finding-status", `{"finding":"F1","status":"fixed"}`),
		pev(8, "N1", "note", `{"id":"N1","short":"n-1","kind":"decision","text":"hi"}`),
		pev(9, "E9", "external", `{"kind":"jira","key":"PROJ-123"}`),
	}
	row, ok, foldErr := projection.Fold(evs, []string{"a", "b"})
	if foldErr != nil || !ok {
		t.Fatal("want ok")
	}
	task, findings, notes, _ := eventlog.Fold(evs)
	want := map[string]any{
		"Short": "t-1", "Slug": "s", "Title": "Renamed", "State": "doing", "Previous": "new",
		"WorkflowName": "wf", "WorkflowVersion": 3, "Parent": "P1", "External": "jira:PROJ-123",
		"PR": 7, "OpenFindings": 1, "OpenBlocking": 0, "Rounds": 2,
	}
	rv := reflect.ValueOf(row)
	for k, w := range want {
		if g := rv.FieldByName(k).Interface(); g != w {
			t.Errorf("%s = %v, want %v", k, g, w)
		}
	}
	if !reflect.DeepEqual(row.Developers, []string{"a", "b"}) {
		t.Errorf("developers %v", row.Developers)
	}
	if !row.Created.Equal(task.Created) || !row.Updated.Equal(task.Updated) {
		t.Errorf("times %v %v", row.Created, row.Updated)
	}
	var doc struct {
		Task     eventlog.Task
		Findings []eventlog.Finding
		Notes    []eventlog.Note
	}
	if err := json.Unmarshal(row.Doc, &doc); err != nil {
		t.Fatal(err)
	}
	a, _ := json.Marshal([]any{task, findings, notes})
	b, _ := json.Marshal([]any{doc.Task, doc.Findings, doc.Notes})
	if string(a) != string(b) {
		t.Fatalf("doc differs:\n%s\n%s", a, b)
	}
}

func TestFoldBlockingCounts(t *testing.T) {
	evs := []eventlog.Event{
		pev(1, "T1", "created", `{"short":"t","slug":"s","state":"new","workflow":{"name":"wf","version":1}}`),
		pev(2, "F1", "finding", `{"id":"F1","short":"f","severity":"P2","key":"k1","summary":"x"}`),
	}
	row, _, err := projection.Fold(evs, nil)
	if err != nil {
		t.Fatal(err)
	}
	if row.OpenBlocking != 1 {
		t.Fatalf("blocking %d", row.OpenBlocking)
	}
}

func TestFoldNotesLog(t *testing.T) {
	evs := []eventlog.Event{pev(1, "N1", "note", `{"id":"N1","short":"n","kind":"k","text":"t"}`)}
	if _, ok, err := projection.Fold(evs, nil); err != nil || ok {
		t.Fatal("want false")
	}
}

func TestFoldEmptyLists(t *testing.T) {
	evs := []eventlog.Event{pev(1, "T1", "created", `{"short":"t","slug":"s","state":"new","workflow":{"name":"wf","version":1}}`)}
	row, ok, foldErr := projection.Fold(evs, nil)
	if foldErr != nil || !ok {
		t.Fatal("want ok")
	}
	d := string(row.Doc)
	if !strings.Contains(d, `"findings":[]`) || !strings.Contains(d, `"notes":[]`) {
		t.Fatalf("doc %s", d)
	}
}

func TestFolderEqualsFold(t *testing.T) {
	evs := []eventlog.Event{pev(1, "T1", "created", `{"short":"t","slug":"s","title":"T","state":"new","workflow":{"name":"basic","version":1}}`)}
	a, aok, aerr := projection.Fold(evs, []string{"d"})
	b, bok, berr := projection.Folder(config.FinalStates{Default: []string{"x"}})(evs, []string{"d"})
	if aerr != nil || berr != nil || !aok || !bok || !reflect.DeepEqual(a, b) {
		t.Fatalf("%+v %+v", a, b)
	}
}

func TestFoldEvaluationsAndClaims(t *testing.T) {
	events := []eventlog.Event{
		pev(1, "T", "created", `{"short":"t","state":"new","workflow":{"name":"wf","version":1}}`),
		pev(2, "A", "transition", `{"from":"new","to":"review","sha":"abc"}`),
		pev(3, "B", "claim", `{"action":"claim","id":"c1","holder":"worker1","sha":"abc"}`),
		pev(4, "C", "eval", `{"id":"test1","stage":"tester","verdict":"fail","sha":"abc","claim":"c1"}`),
		pev(5, "D", "finding", `{"id":"f1","severity":"P1","summary":"missing check","sha":"abc"}`),
		pev(6, "E", "note", `{"id":"n1","kind":"decision","text":"retry","sha":"abc"}`),
		pev(7, "F", "claim", `{"action":"take-over","prev":"c1","id":"c2","holder":"worker2","sha":"def"}`),
		pev(8, "G", "eval", `{"id":"test2","stage":"tester","verdict":"pass","sha":"def","claim":"c2","evidence":["report.json"]}`),
	}
	check := func(events []eventlog.Event) eventlog.Task {
		t.Helper()
		row, ok, foldErr := projection.Fold(events, nil)
		if foldErr != nil || !ok || row.State != "review" || row.OpenBlocking != 1 || len(row.Transitions) != 2 ||
			!row.Updated.Equal(events[len(events)-1].Time) {
			t.Fatalf("unexpected projection: %+v", row)
		}
		var doc struct {
			Task     eventlog.Task
			Findings []eventlog.Finding
			Notes    []eventlog.Note
		}
		if err := json.Unmarshal(row.Doc, &doc); err != nil {
			t.Fatal(err)
		}
		task := doc.Task
		if task.Skipped != 0 || task.StateSha != "abc" || len(task.Evals) != 2 ||
			task.Evals[0].Verdict != "fail" || task.Evals[1].Sha != "def" || task.Evals[1].Claim != "c2" ||
			!reflect.DeepEqual(task.Evals[1].Evidence, []string{"report.json"}) {
			t.Fatalf("unexpected task: %+v", task)
		}
		if len(doc.Findings) != 1 || doc.Findings[0].Sha != "abc" || len(doc.Notes) != 1 || doc.Notes[0].Sha != "abc" {
			t.Fatalf("missing revision: %s", row.Doc)
		}
		return task
	}
	if c := check(events).Claim; c == nil || c.ID != "c2" || c.Holder != "worker2" {
		t.Fatalf("claim after takeover: %+v", c)
	}
	events = append(events, pev(9, "H", "claim", `{"action":"release","id":"c2"}`))
	if c := check(events).Claim; c != nil {
		t.Fatalf("claim after release: %+v", c)
	}
}
