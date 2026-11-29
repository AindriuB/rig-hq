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
	row, ok := projection.Fold(evs, []string{"a", "b"})
	if !ok {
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
	row, _ := projection.Fold(evs, nil)
	if row.OpenBlocking != 1 {
		t.Fatalf("blocking %d", row.OpenBlocking)
	}
}

func TestFoldNotesLog(t *testing.T) {
	evs := []eventlog.Event{pev(1, "N1", "note", `{"id":"N1","short":"n","kind":"k","text":"t"}`)}
	if _, ok := projection.Fold(evs, nil); ok {
		t.Fatal("want false")
	}
}

func TestFoldEmptyLists(t *testing.T) {
	evs := []eventlog.Event{pev(1, "T1", "created", `{"short":"t","slug":"s","state":"new","workflow":{"name":"wf","version":1}}`)}
	row, ok := projection.Fold(evs, nil)
	if !ok {
		t.Fatal("want ok")
	}
	d := string(row.Doc)
	if !strings.Contains(d, `"findings":[]`) || !strings.Contains(d, `"notes":[]`) {
		t.Fatalf("doc %s", d)
	}
}

func TestFolderEqualsFold(t *testing.T) {
	evs := []eventlog.Event{pev(1, "T1", "created", `{"short":"t","slug":"s","title":"T","state":"new","workflow":{"name":"basic","version":1}}`)}
	a, aok := projection.Fold(evs, []string{"d"})
	b, bok := projection.Folder(config.FinalStates{Default: []string{"x"}})(evs, []string{"d"})
	if !aok || !bok || !reflect.DeepEqual(a, b) {
		t.Fatalf("%+v %+v", a, b)
	}
}
