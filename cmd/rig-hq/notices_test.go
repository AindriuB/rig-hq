package main

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/AindriuB/rig-hq/internal/store/postgres/pgtest"
)

type noticeEnv struct {
	base, sdk, api, ui string
	env                map[string]string
}

// noticeSetup has teams sdk, api and ui; the api team owns one ingested task.
// Every member holds rig.read and rig.notices:write.
func noticeSetup(t *testing.T) noticeEnv {
	t.Helper()
	env := map[string]string{"RIGHQ_DATABASE_URL": pgtest.DSN(t)}
	for _, team := range []string{"sdk", "api", "ui"} {
		mustCLI(t, env, "admin", "team", "create", team)
		mustCLI(t, env, "admin", "member", "add", team, "m-"+team)
	}
	mustCLI(t, env, "admin", "repo", "map", "api", v1Repo)
	writer := mkToken(t, env, "writer", "rig.events:write")
	n := noticeEnv{env: env}
	n.sdk = mkToken(t, env, "m-sdk", "rig.read", "rig.notices:write")
	n.api = mkToken(t, env, "m-api", "rig.read", "rig.notices:write")
	n.ui = mkToken(t, env, "m-ui", "rig.read", "rig.notices:write")
	n.base, _ = startServe(t, env)
	if c, _, b := call(t, "POST", n.base+"/v1/events", writer, v1Batch()); c != 200 {
		t.Fatalf("ingest: %d %s", c, b)
	}
	return n
}

func publishToAPI(t *testing.T, n noticeEnv) string {
	t.Helper()
	body := `{"audience":["api"],"title":"sdk 2.0","body":"upgrade","subject":{"repo":"` + v1Repo + `","task":"t-1"}}`
	c, _, b := call(t, "POST", n.base+"/v1/notices", n.api, body)
	if c != 201 {
		t.Fatalf("publish: %d %s", c, b)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	return m["id"].(string)
}

func TestNoticesCatchUpAndIdempotentAck(t *testing.T) {
	n := noticeSetup(t)
	id := publishToAPI(t, n)
	page := getJSON(t, n.base+"/v1/notices?since=0", n.api, 200)
	its := items(t, page)
	if len(its) != 1 || its[0].(map[string]any)["id"] != id || its[0].(map[string]any)["acked_at"] != nil {
		t.Fatalf("page %v", page)
	}
	c, _, first := call(t, "POST", n.base+"/v1/notices/"+id+"/ack", n.api, "")
	if c != 201 {
		t.Fatalf("ack: %d %s", c, first)
	}
	c, _, again := call(t, "POST", n.base+"/v1/notices/"+id+"/ack", n.api, "")
	if c != 200 {
		t.Fatalf("re-ack: %d %s", c, again)
	}
	var a, b map[string]any
	_ = json.Unmarshal(first, &a)
	_ = json.Unmarshal(again, &b)
	if a["acked_at"] == nil || a["acked_at"] != b["acked_at"] {
		t.Fatalf("acked_at %v vs %v", a, b)
	}
	re := getJSON(t, n.base+"/v1/notices?since=0", n.api, 200)
	if its := items(t, re); len(its) != 1 || its[0].(map[string]any)["acked_at"] != a["acked_at"] {
		t.Fatalf("replay %v", re)
	}
}

func TestNoticesUnaddressedTeamSeesNothing(t *testing.T) {
	n := noticeSetup(t)
	id := publishToAPI(t, n)
	if its := items(t, getJSON(t, n.base+"/v1/notices?since=0", n.ui, 200)); len(its) != 0 {
		t.Fatalf("ui sees %v", its)
	}
	if c, _, b := call(t, "POST", n.base+"/v1/notices/"+id+"/ack", n.ui, ""); c != 404 {
		t.Fatalf("ui ack: %d %s", c, b)
	}
}

func TestNoticesLeaveTaskStateAlone(t *testing.T) {
	n := noticeSetup(t)
	snap := func() []any {
		tasks := items(t, getJSON(t, n.base+"/v1/tasks", n.api, 200))
		if len(tasks) != 1 {
			t.Fatalf("tasks %v", tasks)
		}
		id := tasks[0].(map[string]any)["id"].(string)
		return []any{tasks, getJSON(t, n.base+"/v1/tasks/"+id, n.api, 200), getJSON(t, n.base+"/v1/events", n.api, 200)}
	}
	before := snap()
	id := publishToAPI(t, n)
	if c, _, b := call(t, "POST", n.base+"/v1/notices/"+id+"/ack", n.api, `{"task":"t-1"}`); c != 201 {
		t.Fatalf("ack: %d %s", c, b)
	}
	if after := snap(); !reflect.DeepEqual(before, after) {
		t.Fatalf("task state changed\nbefore %v\nafter  %v", before, after)
	}
}

func TestNoticesAckNeedsWriteScope(t *testing.T) {
	n := noticeSetup(t)
	id := publishToAPI(t, n)
	ro := mkToken(t, n.env, "m-api", "rig.read")
	if c, _, b := call(t, "POST", n.base+"/v1/notices/"+id+"/ack", ro, ""); c != 403 {
		t.Fatalf("read-only ack: %d %s", c, b)
	}
}
