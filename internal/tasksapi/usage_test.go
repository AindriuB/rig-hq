package tasksapi_test

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/AindriuB/rig-eventlog"
	"github.com/AindriuB/rig-hq/internal/admin"
	"github.com/AindriuB/rig-hq/internal/projection"
	"github.com/AindriuB/rig-hq/internal/reviewhead"
	"github.com/AindriuB/rig-hq/internal/store/postgres"
	"github.com/AindriuB/rig-hq/internal/workflowcheck"
)

const (
	usageCreated = `{"state":"review","short":"s","workflow":{"name":"wf","version":1}}`
	validUsage   = `{"source":"claude-code","model":"m","session":"s1","tokens":{"input":1,"output":2}}`
)

// usageLog appends events to task T of repo-a and returns them.
func usageLog(t *testing.T, e *env, start time.Time, steps ...[2]string) []eventlog.Event {
	t.Helper()
	var events []eventlog.Event
	for i, step := range steps {
		ev := eventlog.Event{V: 1, ID: fmt.Sprintf("E%d", i+1), Seq: i + 1, Actor: "author",
			Time: start.Add(time.Duration(i) * time.Second), Kind: step[0], Data: json.RawMessage(step[1])}
		if i == 0 {
			ev.ID = "T"
		}
		_, _, err := e.s.AppendEvents(ctx, 1, []postgres.EventRecord{{RepoKey: "repo-a", TaskID: "T", CloneID: "c", Developer: "dev", Event: ev}})
		must(t, err)
		events = append(events, ev)
	}
	must(t, e.s.RefreshTask(ctx, 1, "repo-a", "T", projection.Fold))
	return events
}

// doc returns the task and findings members of the task document.
func (e *env) doc() (task map[string]json.RawMessage, findings []map[string]json.RawMessage) {
	e.t.Helper()
	w := e.get("alice", "/v1/tasks/T")
	if w.Code != 200 {
		e.t.Fatalf("%d %s", w.Code, w.Body)
	}
	var d struct {
		Task     map[string]json.RawMessage
		Findings []map[string]json.RawMessage
	}
	must(e.t, json.Unmarshal(w.Body.Bytes(), &d))
	return d.Task, d.Findings
}

func TestUsageMatchesFold(t *testing.T) {
	e := newEnv(t)
	events := usageLog(t, e, base,
		[2]string{"created", usageCreated},
		[2]string{"usage", `{"source":"claude-code","model":"big","session":"s1","tokens":{"input":1,"output":1}}`},
		[2]string{"usage", `{"source":"claude-code","model":"small","session":"s1","agent":"a1","agentType":"tester","tokens":{"input":7,"output":3}}`},
		[2]string{"usage", `{"source":"claude-code","model":"big","session":"s1","tokens":{"input":10,"cacheRead":0,"output":5}}`},
	)
	folded, _, _, _ := eventlog.Fold(events)
	want, err := json.Marshal(folded.Usage)
	must(t, err)
	task, _ := e.doc()
	got := string(task["usage"])
	if got != string(want) {
		t.Fatalf("usage %s, want %s", got, want)
	}
	if len(folded.Usage) != 2 || !strings.Contains(got, `"cacheRead":0`) || strings.Contains(got, `"cacheWrite"`) {
		t.Fatalf("usage %s", got)
	}
}

// A usage event must not hide guidance or a review request. A task with a
// request is never on_track or unassessed, so a pair without one shows that too.
func TestUsageKeepsGuidanceAndReview(t *testing.T) {
	start := time.Now().Add(-time.Minute).UTC().Truncate(time.Second)
	sha := strings.Repeat("a", 40)
	raw := fmt.Sprintf(`{"v":1,"task":"T","state":"review","subject":"alice","revision":%q,"checks":[{"stage":"test","status":"pass","evalId":"V"}]}`, sha)
	for name, request := range map[string]bool{"request": true, "no request": false} {
		t.Run(name, func(t *testing.T) {
			steps := [][2]string{
				{"created", usageCreated},
				{"eval", fmt.Sprintf(`{"id":"V","stage":"test","verdict":"pass","sha":%q}`, sha)},
			}
			if request {
				steps = append(steps, [2]string{"field", fmt.Sprintf(`{"name":"reviewRequest","value":%q}`, raw)})
			}
			build := func(last ...[2]string) *env {
				e := newEnv(t)
				usageLog(t, e, start, append(steps[:len(steps):len(steps)], last...)...)
				return e
			}
			envs := []*env{
				build(),
				build([2]string{"usage", validUsage}),
				build([2]string{"usage", `{"source":"claude-code","model":"m","session":"s1","tokens":{"input":1}}`}),
			}
			// One time for all three, after every last event.
			at := time.Now().UTC().Truncate(time.Microsecond)
			var seen []map[string]any
			for _, e := range envs {
				src := postgres.Source{RepoKey: "repo-a", CloneID: "c", Developer: "dev", WorkflowName: "wf", WorkflowVersion: 1,
					WorkflowChecks: []workflowcheck.Observation{{Task: "T", State: "review", Action: "review", Who: "agent", ObservedAt: at}}}
				if request {
					src.ReviewHeads = []reviewhead.Observation{{Task: "T", RequestHash: fmt.Sprintf("%x", sha256.Sum256([]byte(raw))), SHA: sha, ObservedAt: at}}
				}
				must(t, e.s.TouchSource(ctx, 1, src, at))
				seen = append(seen, e.answers())
			}
			without, with, invalid := seen[0], seen[1], seen[2]
			for key, want := range without {
				if !reflect.DeepEqual(with[key], want) {
					t.Errorf("%s with usage = %v, want %v", key, with[key], want)
				}
			}
			for _, key := range []string{"detail guidance", "overview guidance"} {
				if without[key] == nil || invalid[key] != nil {
					t.Errorf("%s: %v, invalid usage %v", key, without[key], invalid[key])
				}
			}
			if !request {
				flow := func(a map[string]any) postgres.FlowTotals { return a["flow totals"].(postgres.FlowTotals) }
				if flow(without).OnTrack != 1 || flow(invalid).Unassessed != 1 {
					t.Errorf("flow %+v, invalid usage %+v", flow(without), flow(invalid))
				}
				return
			}
			for _, key := range []string{"detail attention", "flow attention", "overview attention"} {
				a, _ := without[key].(map[string]any)
				if a["freshness"] != "current" || a["checks"] == nil || invalid[key] != nil {
					t.Errorf("%s: %v, invalid usage %v", key, without[key], invalid[key])
				}
			}
			if without["flow guidance"] == nil || invalid["flow guidance"] != nil {
				t.Errorf("flow guidance: %v, invalid usage %v", without["flow guidance"], invalid["flow guidance"])
			}
		})
	}
}

// answers is what the task API, /v1/flow and /v1/overview say about task T.
func (e *env) answers() map[string]any {
	e.t.Helper()
	get := func(path string, v any) {
		w := e.get("alice", path)
		if w.Code != 200 {
			e.t.Fatalf("%s: %d %s", path, w.Code, w.Body)
		}
		must(e.t, json.Unmarshal(w.Body.Bytes(), v))
	}
	var detail map[string]any
	get("/v1/tasks/T", &detail)
	var overview struct {
		Groups []map[string]any
		Items  []map[string]any
	}
	get("/v1/overview?queue=all", &overview)
	if len(overview.Groups) != 1 || len(overview.Items) != 1 {
		e.t.Fatalf("overview %+v", overview)
	}
	flow := e.flow("alice", "")
	out := map[string]any{"flow totals": flow.Totals}
	for _, key := range []string{"guidance", "attention"} {
		out["detail "+key] = detail[key]
		out["overview "+key] = overview.Items[0][key]
		out["flow "+key] = nil
		if len(flow.Yours) == 1 {
			out["flow "+key] = flow.Yours[0][key]
		}
	}
	for _, key := range []string{"all", "attention", "mine", "blocked", "blocking", "unknown"} {
		out["overview count "+key] = overview.Groups[0][key]
	}
	return out
}

func TestUsageShownAfterReproject(t *testing.T) {
	e := newEnv(t)
	usageLog(t, e, base, [2]string{"created", usageCreated}, [2]string{"usage", validUsage})
	// Simulate a row projected by a reader that skipped the kind.
	must(t, e.s.RefreshTask(ctx, 1, "repo-a", "T", func(events []eventlog.Event, devs []string) (postgres.TaskRow, bool, error) {
		events[1].Kind = "unknown"
		return projection.Fold(events, devs)
	}))
	if task, _ := e.doc(); string(task["skipped"]) != "1" || task["usage"] != nil {
		t.Fatalf("before: %s", task)
	}
	_, err := admin.Reproject(ctx, e.s, projection.Fold, "repo-a")
	must(t, err)
	if task, _ := e.doc(); task["skipped"] != nil || task["usage"] == nil {
		t.Fatalf("after: %s", task)
	}
}

func TestUsageDocCarriesSeenParentsAndResolution(t *testing.T) {
	e := newEnv(t)
	usageLog(t, e, base,
		[2]string{"created", usageCreated},
		[2]string{"external", `{"kind":"github","host":"github.com","project":"o/r","key":"7"}`},
		[2]string{"tracker-sync", `{"at":"2026-11-28T10:00:02Z","parent":{"kind":"github","host":"github.com","project":"o/r","child":"7","issue":"4"}}`},
		[2]string{"finding", `{"id":"F1","short":"f-1","severity":"P2","key":"k1","summary":"x"}`},
		[2]string{"finding-status", `{"finding":"F1","status":"fixed","sha":"abc","reason":"owner check"}`},
		[2]string{"finding-status", `{"finding":"F1","status":"fixed","sha":"def","amends":"E5"}`},
	)
	task, findings := e.doc()
	var external struct{ SeenParents []string }
	must(t, json.Unmarshal(task["external"], &external))
	if !reflect.DeepEqual(external.SeenParents, []string{"4"}) {
		t.Errorf("external %s", task["external"])
	}
	want := `{"sha":"def","reason":"owner check","actor":"author","at":"2026-11-28T10:00:04Z","amended":{"actor":"author","at":"2026-11-28T10:00:05Z"}}`
	if got := string(findings[0]["resolution"]); got != want {
		t.Errorf("resolution %s", got)
	}
}
