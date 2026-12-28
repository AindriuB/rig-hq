package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/AindriuB/rig-hq/internal/api"
	"github.com/AindriuB/rig-hq/internal/feedapi"
	"github.com/AindriuB/rig-hq/internal/ingest"
	"github.com/AindriuB/rig-hq/internal/joinapi"
	"github.com/AindriuB/rig-hq/internal/meapi"
	"github.com/AindriuB/rig-hq/internal/metricsapi"
	"github.com/AindriuB/rig-hq/internal/noticeapi"
	"github.com/AindriuB/rig-hq/internal/orgapi"
	"github.com/AindriuB/rig-hq/internal/relayapi"
	"github.com/AindriuB/rig-hq/internal/store/postgres/pgtest"
	"github.com/AindriuB/rig-hq/internal/tasksapi"
	"github.com/AindriuB/rig-hq/internal/topicapi"
	"github.com/AindriuB/rig-hq/internal/workflowapi"
)

const v1Repo = "example.com/acme/app"

func mustCLI(t *testing.T, env map[string]string, args ...string) string {
	t.Helper()
	c, out, errs := cli(t, env, args...)
	if c != 0 {
		t.Fatalf("%v: %d %s", args, c, errs)
	}
	return out
}

func mkToken(t *testing.T, env map[string]string, subject string, scopes ...string) string {
	t.Helper()
	args := []string{"admin", "token", "create", "--subject", subject}
	for _, s := range scopes {
		args = append(args, "--scope", s)
	}
	return strings.SplitN(mustCLI(t, env, args...), "\n", 2)[0]
}

// call performs a request and returns status, headers and body.
func call(t *testing.T, method, url, token, body string) (int, http.Header, []byte) {
	t.Helper()
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	req, _ := http.NewRequest(method, url, rd)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header, b
}

func getJSON(t *testing.T, url, token string, want int) map[string]any {
	t.Helper()
	c, _, b := call(t, "GET", url, token, "")
	if c != want {
		t.Fatalf("GET %s: %d %s, want %d", url, c, b, want)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("GET %s: %v: %s", url, err, b)
	}
	return m
}

func evJSON(seq int, id, kind, data string) string {
	return fmt.Sprintf(`{"v":1,"id":%q,"seq":%d,"time":"2026-11-28T10:%02d:00Z","actor":"a","kind":%q,"data":%s}`,
		id, seq, seq%60, kind, data)
}

func v1Batch() string {
	items := []string{
		evJSON(1, "T1", "created", `{"short":"t-1","slug":"s","title":"T","state":"new","workflow":{"name":"kit-loop","version":1}}`),
		evJSON(2, "E2", "transition", `{"from":"new","to":"doing"}`),
		evJSON(3, "F1", "finding", `{"id":"F1","short":"f-1","severity":"P1","key":"k1","summary":"x"}`),
	}
	var parts []string
	for _, e := range items {
		parts = append(parts, `{"task":"T1","event":`+e+`}`)
	}
	return `{"source":{"repo":"` + v1Repo + `","clone":"c1","workflow":{"name":"kit-loop","version":1}},"events":[` + strings.Join(parts, ",") + `]}`
}

type v1Env struct {
	base, write, read string
	env               map[string]string
}

func setupV1(t *testing.T) v1Env {
	t.Helper()
	env := map[string]string{"RIGHQ_DATABASE_URL": pgtest.DSN(t)}
	mustCLI(t, env, "admin", "team", "create", "a")
	mustCLI(t, env, "admin", "repo", "map", "a", v1Repo)
	mustCLI(t, env, "admin", "member", "add", "a", "ann")
	mustCLI(t, env, "admin", "member", "add", "a", "pm")
	v := v1Env{env: env}
	v.write = mkToken(t, env, "ann", "rig.events:write")
	v.read = mkToken(t, env, "pm", "rig.read")
	v.base, _ = startServe(t, env)
	if c, _, b := call(t, "POST", v.base+"/v1/events", v.write, v1Batch()); c != 200 {
		t.Fatalf("ingest: %d %s", c, b)
	}
	return v
}

func items(t *testing.T, m map[string]any) []any {
	t.Helper()
	l, ok := m["items"].([]any)
	if !ok {
		t.Fatalf("no items in %v", m)
	}
	return l
}

func TestV1EndToEnd(t *testing.T) {
	v := setupV1(t)
	tl := items(t, getJSON(t, v.base+"/v1/tasks", v.read, 200))
	if len(tl) != 1 || tl[0].(map[string]any)["id"] != "T1" {
		t.Fatalf("tasks: %v", tl)
	}
	d := getJSON(t, v.base+"/v1/tasks/T1", v.read, 200)
	if d["state"] != "doing" || d["openFindings"] != float64(1) {
		t.Fatalf("detail: %v", d)
	}
	if f, _ := d["findings"].([]any); len(f) != 1 {
		t.Fatalf("findings: %v", d["findings"])
	}
	if n := len(items(t, getJSON(t, v.base+"/v1/tasks/T1/events", v.read, 200))); n != 3 {
		t.Fatalf("task events: %d", n)
	}
	// The feed is bounded by the cluster-wide pg_snapshot_xmin, so other
	// packages' open transactions can delay visibility: poll until it settles.
	n := 0
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		n = len(items(t, getJSON(t, v.base+"/v1/events", v.read, 200)))
		if n == 3 || time.Now().After(deadline) {
			break
		}
	}
	if n != 3 {
		t.Fatalf("feed: %d", n)
	}
	s := getJSON(t, v.base+"/v1/summary?team=a", v.read, 200)
	if b, _ := s["blocked"].(map[string]any); b["count"] != float64(1) {
		t.Fatalf("summary: %v", s)
	}
	for path, key := range map[string][2]string{
		"/v1/teams": {"name", "a"}, "/v1/developers": {"subject", "ann"}, "/v1/repos": {"key", v1Repo},
	} {
		found := false
		for _, it := range items(t, getJSON(t, v.base+path, v.read, 200)) {
			found = found || it.(map[string]any)[key[0]] == key[1]
		}
		if !found {
			t.Errorf("%s does not list %s", path, key[1])
		}
	}
}

func TestV1Scoping(t *testing.T) {
	v := setupV1(t)
	out := mkToken(t, v.env, "outsider", "rig.read")
	if n := len(items(t, getJSON(t, v.base+"/v1/tasks", out, 200))); n != 0 {
		t.Fatalf("outsider sees %d tasks", n)
	}
	m := getJSON(t, v.base+"/v1/tasks/T1", out, 404)
	if m["code"] != "TASK_NOT_FOUND" {
		t.Fatalf("%v", m)
	}
	adm := mkToken(t, v.env, "outsider2", "rig.admin", "rig.read")
	if n := len(items(t, getJSON(t, v.base+"/v1/tasks", adm, 200))); n != 1 {
		t.Fatalf("admin sees %d tasks", n)
	}
	getJSON(t, v.base+"/v1/tasks/T1", adm, 200)
}

func TestV1RouteMetrics(t *testing.T) {
	v := setupV1(t)
	getJSON(t, v.base+"/v1/tasks/T1", v.read, 200)
	_, _, b := call(t, "GET", v.base+"/metrics", "", "")
	for _, want := range []string{`route="POST /v1/events"`, `route="GET /v1/tasks/{id}"`} {
		if !strings.Contains(string(b), want) {
			t.Errorf("metrics lack %s", want)
		}
	}
}

func TestV1Fallbacks(t *testing.T) {
	v := setupV1(t)
	ctype := func(h http.Header) {
		t.Helper()
		if h.Get("Content-Type") != "application/problem+json" {
			t.Errorf("content type %q", h.Get("Content-Type"))
		}
	}
	code := func(b []byte) string {
		var m map[string]any
		_ = json.Unmarshal(b, &m)
		s, _ := m["code"].(string)
		return s
	}
	c, h, b := call(t, "GET", v.base+"/v1/x", "", "")
	if c != 401 || code(b) != "UNAUTHENTICATED" {
		t.Errorf("%d %s", c, b)
	}
	ctype(h)
	c, h, b = call(t, "GET", v.base+"/v1/x", v.read, "")
	if c != 404 || code(b) != "NOT_FOUND" {
		t.Errorf("%d %s", c, b)
	}
	ctype(h)
	c, h, b = call(t, "PUT", v.base+"/v1/tasks", v.read, "")
	if c != 405 || h.Get("Allow") != "GET, HEAD" {
		t.Errorf("%d %q %s", c, h.Get("Allow"), b)
	}
	c, _, b = call(t, "GET", v.base+"/v1/tasks", v.write, "")
	if c != 403 {
		t.Errorf("%d %s", c, b)
	}
}

func routePatterns() []string {
	var out []string
	for _, rs := range [][]string{
		patterns(ingest.Routes(ingest.Deps{})), patterns(tasksapi.Routes(tasksapi.Deps{})),
		patterns(orgapi.Routes(orgapi.Deps{})), patterns(metricsapi.Routes(metricsapi.Deps{})), patterns(feedapi.Routes(feedapi.Deps{})),
		patterns(workflowapi.Routes(workflowapi.Deps{})),
		patterns(feedapi.StreamRoutes(feedapi.StreamDeps{})),
		patterns(meapi.Routes(meapi.Deps{})),
		patterns(joinapi.Routes(joinapi.Deps{})),
		patterns(noticeapi.Routes(noticeapi.Deps{})),
		patterns(topicapi.Routes(topicapi.Deps{})),
		patterns(relayapi.Routes(relayapi.Deps{})),
	} {
		out = append(out, rs...)
	}
	sort.Strings(out)
	return out
}

func readSpec(t *testing.T) map[string]any {
	t.Helper()
	b, err := os.ReadFile("../../docs/openapi.json")
	if err != nil {
		t.Fatal(err)
	}
	var d map[string]any
	if err := json.Unmarshal(b, &d); err != nil {
		t.Fatal(err)
	}
	return d
}

// Documented ahead of their handler. Remove an entry when its route is served.
var pendingOperations = []string{"GET /v1/flow"}

func TestOpenAPICoversRoutes(t *testing.T) {
	d := readSpec(t)
	if v, _ := d["openapi"].(string); !strings.HasPrefix(v, "3.1.") {
		t.Fatalf("openapi %q", v)
	}
	var got []string
	for path, pi := range d["paths"].(map[string]any) {
		if !strings.HasPrefix(path, "/v1/") {
			continue
		}
		for method, o := range pi.(map[string]any) {
			got = append(got, strings.ToUpper(method)+" "+path)
			for status, r := range o.(map[string]any)["responses"].(map[string]any) {
				if status != "300" && status[0] != '4' && status[0] != '5' {
					continue
				}
				schema := r.(map[string]any)["content"].(map[string]any)["application/problem+json"].(map[string]any)["schema"].(map[string]any)
				if schema["$ref"] != "#/components/schemas/Problem" {
					t.Errorf("%s %s %s: schema %v", method, path, status, schema)
				}
			}
		}
	}
	sort.Strings(got)
	want := routePatterns()
	for i, w := range want {
		if strings.HasSuffix(w, "...}") {
			want[i] = strings.TrimSuffix(w, "...}") + "}"
		}
	}
	sort.Strings(want)
	for _, p := range pendingOperations {
		if slices.Contains(want, p) {
			t.Errorf("pending operation %s is served", p)
		}
		i := slices.Index(got, p)
		if i < 0 {
			t.Errorf("pending operation %s is not documented", p)
			continue
		}
		got = slices.Delete(got, i, i+1)
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("operations\n got %v\nwant %v", got, want)
	}
}

func TestOpenAPIDecisions(t *testing.T) {
	d := readSpec(t)
	paths := d["paths"].(map[string]any)
	resp := func(path, method, status string) map[string]any {
		return paths[path].(map[string]any)[method].(map[string]any)["responses"].(map[string]any)[status].(map[string]any)
	}
	for _, p := range []string{"/v1/tasks", "/v1/tasks/{id}", "/v1/tasks/{id}/events", "/v1/summary", "/v1/events", "/v1/metrics/flow", "/v1/metrics/flow/states", "/v1/workflows"} {
		if s, _ := resp(p, "get", "400")["description"].(string); !strings.Contains(s, "INVALID_PARAMETER") {
			t.Errorf("GET %s 400: %q", p, s)
		}
	}
	if _, ok := resp("/v1/repo-registrations", "post", "202")["content"].(map[string]any)["application/json"]; !ok {
		t.Errorf("POST /v1/repo-registrations 202 lacks a body")
	}
	schemas := d["components"].(map[string]any)["schemas"].(map[string]any)
	regRef := resp("/v1/repo-registrations", "post", "202")["content"].(map[string]any)["application/json"].(map[string]any)["schema"].(map[string]any)["$ref"]
	if regRef != "#/components/schemas/RepoRegistrationPending" {
		t.Errorf("202 schema ref %v", regRef)
	}
	if _, ok := schemas["RepoRegistrationPending"].(map[string]any)["properties"].(map[string]any)["approve_command"]; !ok {
		t.Errorf("202 body lacks approve_command")
	}
	joinOK := resp("/v1/join-requests", "post", "202")["content"].(map[string]any)["application/json"].(map[string]any)["schema"].(map[string]any)["$ref"]
	if joinOK != "#/components/schemas/JoinRequestPending" {
		t.Errorf("join 202 schema ref %v", joinOK)
	}
	if _, ok := schemas["JoinRequestPending"].(map[string]any)["properties"].(map[string]any)["approve_command"]; !ok {
		t.Errorf("join 202 body lacks approve_command")
	}
	if _, ok := schemas["Me"].(map[string]any)["properties"].(map[string]any)["join_requests"]; !ok {
		t.Errorf("/v1/me lacks join_requests")
	}
	if sec, ok := paths["/v1/invites/redeem"].(map[string]any)["post"].(map[string]any)["security"].([]any); !ok || len(sec) != 0 {
		t.Errorf("redeem security %v", sec)
	}
	if s, _ := resp("/v1/relay-tokens", "post", "403")["description"].(string); !strings.Contains(s, "REPO_NOT_REGISTERED") {
		t.Errorf("mint 403: %q", s)
	}
	st := schemas["Me"].(map[string]any)["properties"].(map[string]any)["repo"].(map[string]any)["properties"].(map[string]any)["state"].(map[string]any)["enum"].([]any)
	var gotStates []string
	for _, v := range st {
		gotStates = append(gotStates, v.(string))
	}
	sort.Strings(gotStates)
	if strings.Join(gotStates, ",") != "not_registered,pending,registered_empty,visible" {
		t.Errorf("repo state enum %v", gotStates)
	}
	if s, _ := resp("/v1/notices", "get", "400")["description"].(string); !strings.Contains(s, "INVALID_PARAMETER") {
		t.Errorf("GET /v1/notices 400: %q", s)
	}
	if s, _ := resp("/v1/notices", "post", "403")["description"].(string); !strings.Contains(s, "NOT_A_TEAM_MEMBER") {
		t.Errorf("POST /v1/notices 403: %q", s)
	}
	if s, _ := resp("/v1/me/topics/{name}", "put", "404")["description"].(string); !strings.Contains(s, "UNKNOWN_TOPIC") {
		t.Errorf("PUT /v1/me/topics/{name} 404: %q", s)
	}
	if s, _ := resp("/v1/notices/{id}/ack", "post", "404")["description"].(string); !strings.Contains(s, "NOT_FOUND") {
		t.Errorf("ack 404: %q", s)
	}
	if s, _ := resp("/v1/events/stream", "get", "400")["description"].(string); !strings.Contains(s, "INVALID_PARAMETER") {
		t.Errorf("GET /v1/events/stream 400: %q", s)
	}
	if _, ok := resp("/v1/events/stream", "get", "200")["content"].(map[string]any)["text/event-stream"]; !ok {
		t.Errorf("GET /v1/events/stream 200 lacks text/event-stream")
	}
	s, _ := resp("/v1/events", "post", "422")["description"].(string)
	if !strings.Contains(s, "INVALID_EVENTS") || !strings.Contains(s, "null") {
		t.Errorf("POST /v1/events 422: %q", s)
	}
	sch := d["components"].(map[string]any)["schemas"].(map[string]any)["TaskEventsPage"].(map[string]any)
	if s, _ := sch["description"].(string); !strings.Contains(s, "verbatim") {
		t.Errorf("TaskEventsPage description %q", s)
	}
	ref := resp("/v1/tasks/{id}/events", "get", "200")["content"].(map[string]any)["application/json"].(map[string]any)["schema"].(map[string]any)["$ref"]
	if ref != "#/components/schemas/TaskEventsPage" {
		t.Errorf("200 schema %v", ref)
	}

	object := func(v any, path ...string) map[string]any {
		t.Helper()
		m, _ := v.(map[string]any)
		for _, k := range path {
			m, _ = m[k].(map[string]any)
		}
		if m == nil {
			t.Fatalf("no object at %v", path)
		}
		return m
	}
	members := func(o map[string]any, key, want string) {
		t.Helper()
		var got []string
		vs, _ := o[key].([]any)
		for _, v := range vs {
			s, ok := v.(string)
			if !ok {
				s = "null"
			}
			got = append(got, s)
		}
		sort.Strings(got)
		if strings.Join(got, " ") != want {
			t.Errorf("%s %v, want %s", key, got, want)
		}
	}
	summary := object(schemas["TaskSummary"], "properties")
	members(object(summary, "status"), "enum", "null on_track stuck unassessed yours")
	reason := object(schemas["TaskReason"], "properties")
	members(object(reason, "kind"), "enum", "blocking_findings human_action inactive limit_reached waiting_on")
	members(object(reason, "sinceBasis"), "enum", "last_activity requested state_entered")
	members(object(schemas["TaskReason"]), "required", "key kind since sinceBasis text")
	members(object(reason, "since"), "type", "null string")
	flow := object(schemas["TaskFlow"])
	members(flow, "required", "asOf nextExpiry people reasons thresholds totals workflows yours")
	members(object(flow, "properties", "thresholds"), "required", "finishedDays inactiveDays oldDays")
	members(object(flow, "properties", "totals"), "required", "finished needsSomeone onTrack open stuck unassessed yours")
	workflow := object(flow, "properties", "workflows", "items")
	members(workflow, "required", "basis edges initial name oldInitial states version")
	members(object(workflow, "properties", "states", "items"), "required", "declared final finished name onTrack open stuck unassessed yours")
	members(object(workflow, "properties", "edges", "items"), "required", "declared from to")
	members(object(flow, "properties", "people", "items"), "required", "onTrack open stuck subject unassessed waitingFor waitingSince yours")
	// allOf[1] adds to the referenced schema in allOf[0].
	extra := func(name string) map[string]any {
		t.Helper()
		return object(object(flow, "properties", name, "items")["allOf"].([]any)[1])
	}
	members(extra("reasons"), "required", "count")
	members(extra("yours"), "required", "reasons status")
	for _, r := range []struct {
		name string
		got  any
		want string
	}{
		{"GET /v1/flow 200", object(resp("/v1/flow", "get", "200"), "content", "application/json", "schema")["$ref"], "TaskFlow"},
		{"TaskFlow.reasons items", object(object(flow, "properties", "reasons", "items")["allOf"].([]any)[0])["$ref"], "TaskReason"},
		{"TaskFlow.yours items", object(object(flow, "properties", "yours", "items")["allOf"].([]any)[0])["$ref"], "TaskSummary"},
	} {
		if r.got != "#/components/schemas/"+r.want {
			t.Errorf("%s schema %v", r.name, r.got)
		}
	}

	var params []string
	for _, p := range object(paths["/v1/tasks"], "get")["parameters"].([]any) {
		params = append(params, object(p)["name"].(string))
	}
	for _, p := range []string{"status", "reason", "waiting_on", "workflow", "with_status"} {
		if !slices.Contains(params, p) {
			t.Errorf("GET /v1/tasks lacks parameter %s", p)
		}
	}
	if _, ok := summary["reasons"]; !ok {
		t.Errorf("TaskSummary lacks reasons")
	}
	members(object(schemas["FeedPage"], "properties", "items", "items"), "required", "workflow")
}

func patterns(rs []api.Route) []string {
	var out []string
	for _, r := range rs {
		out = append(out, r.Pattern)
	}
	return out
}
