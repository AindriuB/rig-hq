package main

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/AindriuB/rig-hq/internal/store/postgres/pgtest"
)

// flowBatch ingests one task of workflow, moved from "new" to state and
// given an open P1 finding.
func flowBatch(workflow, task, state, definition string) string {
	ev := func(seq int, kind, data string) string {
		return fmt.Sprintf(`{"task":%q,"event":{"v":1,"id":"%s-%d","seq":%d,"time":%q,"actor":"a","kind":%q,"data":%s}}`,
			task, task, seq, seq, time.Now().Add(-time.Hour).UTC().Format(time.RFC3339Nano), kind, data)
	}
	wf := fmt.Sprintf(`{"name":%q,"version":1}`, workflow)
	source := wf
	if definition != "" {
		source = fmt.Sprintf(`{"name":%q,"version":1,"definition":%s}`, workflow, definition)
	}
	return `{"source":{"repo":"` + v1Repo + `","clone":"c1","workflow":` + source + `},"events":[` + strings.Join([]string{
		ev(1, "created", `{"short":"`+task+`","slug":"`+task+`","title":"T","state":"new","workflow":`+wf+`}`),
		ev(2, "transition", `{"from":"new","to":"`+state+`"}`),
		ev(3, "finding", `{"id":"`+task+`-F","short":"f-`+task+`","severity":"P1","key":"k","summary":"x"}`),
	}, ",") + `]}`
}

// A definition's final states count on /v1/flow only; a workflow without one
// takes the server's final_states.
func TestFlowFinalStatesServed(t *testing.T) {
	env := map[string]string{"RIGHQ_DATABASE_URL": pgtest.DSN(t), "RIGHQ_FINAL_STATES": "closed"}
	mustCLI(t, env, "admin", "team", "create", "a")
	mustCLI(t, env, "admin", "repo", "map", "a", v1Repo)
	mustCLI(t, env, "admin", "member", "add", "a", "ann")
	write := mkToken(t, env, "ann", "rig.events:write")
	read := mkToken(t, env, "ann", "rig.read")
	base, _ := startServe(t, env)
	for _, batch := range []string{
		flowBatch("late", "T1", "shipped", `{"initial":"new","final":["shipped"],"transitions":[{"from":["new"],"to":"shipped"}]}`),
		flowBatch("free", "T2", "closed", ""),
	} {
		if c, _, b := call(t, "POST", base+"/v1/events", write, batch); c != 200 {
			t.Fatalf("ingest: %d %s", c, b)
		}
	}
	answer := func(path string) string {
		t.Helper()
		b, err := json.Marshal(getJSON(t, base+path, read, 200))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	has := func(path string, wants ...string) {
		t.Helper()
		got := answer(path)
		for _, want := range wants {
			if !strings.Contains(got, want) {
				t.Errorf("%s lacks %s: %s", path, want, got)
			}
		}
	}
	has("/v1/flow", `"totals":{"finished":2,"needsSomeone":0,"onTrack":0,"open":0,"stuck":0,"unassessed":0,"yours":0}`)
	// The list agrees: a finished task has a null status.
	items := getJSON(t, base+"/v1/tasks?with_status=true", read, 200)["items"].([]any)
	if len(items) != 2 {
		t.Fatalf("list items %v", items)
	}
	for _, raw := range items {
		item := raw.(map[string]any)
		if v, ok := item["status"]; !ok || v != nil {
			t.Errorf("%v status %v %v, want null", item["id"], v, ok)
		}
	}
	// T1 is still open to everything that reads final_states.
	has("/v1/summary", `"blocked":{"count":1,`, `"T1"`)
	has("/v1/metrics/flow", `"throughput":1,`)
	has("/v1/metrics/flow/states", `"state":"shipped"`)
	// /v1/workflows already took the definition's final states.
	has("/v1/workflows", `"count":1,"final":true,"name":"shipped"`, `"count":1,"final":true,"name":"closed"`)
}
