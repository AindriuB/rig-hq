package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"testing"
	"time"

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
	settleEvents(t, n.base, n.api, 3)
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

// settleEvents polls GET /v1/events until it shows want items. The feed is
// bounded by the cluster-wide pg_snapshot_xmin, so open transactions elsewhere
// can delay visibility.
func settleEvents(t *testing.T, base, tok string, want int) {
	t.Helper()
	n := 0
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		n = len(items(t, getJSON(t, base+"/v1/events", tok, 200)))
		if n == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("feed shows %d events, want %d", n, want)
		}
	}
}

// world is a served rig-hq where users and teams are made on demand.
type world struct {
	t     *testing.T
	base  string
	env   map[string]string
	teams map[string]bool
	tok   map[string]string
}

func newWorld(t *testing.T) *world {
	t.Helper()
	env := map[string]string{"RIGHQ_DATABASE_URL": pgtest.DSN(t)}
	w := &world{t: t, env: env, teams: map[string]bool{}, tok: map[string]string{}}
	w.base, _ = startServe(t, env)
	return w
}

func (w *world) team(name string) {
	if !w.teams[name] {
		mustCLI(w.t, w.env, "admin", "team", "create", name)
		w.teams[name] = true
	}
}

// user adds sub to each team and returns a read and notices:write token.
func (w *world) user(sub string, teams ...string) string {
	for _, tm := range teams {
		w.team(tm)
		mustCLI(w.t, w.env, "admin", "member", "add", tm, sub)
	}
	if w.tok[sub] == "" {
		w.tok[sub] = mkToken(w.t, w.env, sub, "rig.read", "rig.notices:write")
	}
	return w.tok[sub]
}

func (w *world) topic(names ...string) {
	for _, n := range names {
		mustCLI(w.t, w.env, "admin", "topic", "create", n)
	}
}

func (w *world) obj(method, path, tok, body string, want int) (map[string]any, []byte) {
	w.t.Helper()
	c, _, b := call(w.t, method, w.base+path, tok, body)
	if c != want {
		w.t.Fatalf("%s %s: %d %s, want %d", method, path, c, b, want)
	}
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	return m, b
}

func (w *world) publish(tok, body string, want int) map[string]any {
	w.t.Helper()
	m, _ := w.obj("POST", "/v1/notices", tok, body, want)
	return m
}

// failure publishes expecting want and returns the problem code and raw body.
func (w *world) failure(tok, body string, want int) (string, []byte) {
	w.t.Helper()
	m, b := w.obj("POST", "/v1/notices", tok, body, want)
	code, _ := m["code"].(string)
	return code, b
}

func (w *world) inbox(tok, query string) map[string]any {
	w.t.Helper()
	m, _ := w.obj("GET", "/v1/notices"+query, tok, "", 200)
	return m
}

func noticeIDs(t *testing.T, page map[string]any) []string {
	t.Helper()
	ids := []string{}
	for _, it := range items(t, page) {
		ids = append(ids, it.(map[string]any)["id"].(string))
	}
	return ids
}

func strs(v any) []string {
	out := []string{}
	for _, x := range v.([]any) {
		out = append(out, x.(string))
	}
	return out
}

func (w *world) ack(tok, id string, want int) {
	w.t.Helper()
	w.obj("POST", "/v1/notices/"+id+"/ack", tok, "", want)
}

func note(to ...string) string {
	b, _ := json.Marshal(map[string]any{"title": "t", "body": "b", "to": to})
	return string(b)
}

func idOf(m map[string]any) string { return m["id"].(string) }

func TestNoticesTeamScenario(t *testing.T) {
	w := newWorld(t)
	a, b, c := w.user("a", "api"), w.user("b", "api"), w.user("c", "ui")
	mustCLI(t, w.env, "admin", "repo", "map", "api", v1Repo)
	writer := mkToken(t, w.env, "writer", "rig.events:write")
	if code, _, body := call(t, "POST", w.base+"/v1/events", writer, v1Batch()); code != 200 {
		t.Fatalf("ingest: %d %s", code, body)
	}
	settleEvents(t, w.base, a, 3)
	snap := func() []any {
		return []any{getJSON(t, w.base+"/v1/tasks", a, 200), getJSON(t, w.base+"/v1/events", a, 200)}
	}
	before := snap()

	m := w.publish(a, `{"title":"t","body":"b"}`, 201)
	if !reflect.DeepEqual(strs(m["to"]), []string{"team/api"}) {
		t.Fatalf("to %v", m["to"])
	}
	id := idOf(m)
	if ids := noticeIDs(t, w.inbox(b, "?since=0")); !reflect.DeepEqual(ids, []string{id}) {
		t.Fatalf("b sees %v", ids)
	}
	w.ack(b, id, 201)
	w.ack(b, id, 200)
	if ids := noticeIDs(t, w.inbox(b, "?since=0")); !reflect.DeepEqual(ids, []string{id}) {
		t.Fatalf("replay %v", ids)
	}
	if ids := noticeIDs(t, w.inbox(c, "?since=0")); len(ids) != 0 {
		t.Fatalf("c sees %v", ids)
	}
	w.ack(c, id, 404)
	if after := snap(); !reflect.DeepEqual(before, after) {
		t.Fatalf("task state changed\nbefore %v\nafter  %v", before, after)
	}
}

func TestNoticesDefaultDestination(t *testing.T) {
	w := newWorld(t)
	one := w.user("one", "ui")
	both := w.user("both", "api", "platform")
	none := w.user("none")
	w.team("ops")
	repo := func(n string) string { return "example.com/acme/" + n }
	for team, repos := range map[string][]string{"platform": {"r1", "r3"}, "ops": {"r2"}, "api": {"r3"}} {
		for _, r := range repos {
			mustCLI(t, w.env, "admin", "repo", "map", team, repo(r))
		}
	}
	withRepo := func(r string) string {
		if r == "" {
			return `{"title":"t","body":"b"}`
		}
		return `{"title":"t","body":"b","subject":{"repo":"` + repo(r) + `"}}`
	}
	if m := w.publish(one, withRepo(""), 201); !reflect.DeepEqual(strs(m["to"]), []string{"team/ui"}) {
		t.Fatalf("one team: %v", m)
	}
	if m := w.publish(both, withRepo("r1"), 201); !reflect.DeepEqual(strs(m["to"]), []string{"team/platform"}) {
		t.Fatalf("repo on platform: %v", m)
	}
	for name, r := range map[string]string{"ops only": "r2", "both teams": "r3", "neither": "r4", "no repo": ""} {
		if code, b := w.failure(both, withRepo(r), 422); code != "AUDIENCE_REQUIRED" {
			t.Fatalf("%s: %s %s", name, code, b)
		}
	}
	w.failure(none, withRepo(""), 403)
}

func TestNoticesWhoMayPostWhere(t *testing.T) {
	w := newWorld(t)
	a := w.user("a", "api")
	w.team("ui")
	w.topic("live", "gone")
	mustCLI(t, w.env, "admin", "topic", "delete", "gone")

	c1, b1 := w.failure(a, note("team/ui"), 403)
	c2, b2 := w.failure(a, note("team/ghost"), 403)
	if c1 != "NOT_A_TEAM_MEMBER" || c1 != c2 || !bytes.Equal(b1, b2) {
		t.Fatalf("non-member %s %s vs missing %s %s", c1, b1, c2, b2)
	}
	for _, topic := range []string{"topic/missing", "topic/gone"} {
		if code, b := w.failure(a, note(topic), 422); code != "UNKNOWN_TOPIC" {
			t.Fatalf("%s: %s %s", topic, code, b)
		}
	}
	w.publish(w.user("loner"), note("topic/live"), 201)
	ro := mkToken(t, w.env, "a", "rig.read")
	w.failure(ro, note("team/api"), 403)
	w.failure(a, `{"title":"t","body":"b","to":["team/api"],"audience":["api"]}`, 422)
	many := make([]string, 21)
	for i := range many {
		many[i] = fmt.Sprintf("team/t%02d", i)
	}
	w.failure(a, note(many...), 422)
}

func TestNoticesTopicScenario(t *testing.T) {
	w := newWorld(t)
	const topic = "dependencies/shared-sdk"
	w.topic(topic)
	author := w.user("author", "api")
	d, e := w.user("d", "api", "ui"), w.user("e", "ops")
	w.obj("PUT", "/v1/me/topics/"+topic, d, "", 204)
	w.obj("PUT", "/v1/teams/ui/topics/"+topic, d, "", 204)

	id := idOf(w.publish(author, note("team/api", "topic/"+topic), 201))
	if ids := noticeIDs(t, w.inbox(d, "?since=0")); !reflect.DeepEqual(ids, []string{id}) {
		t.Fatalf("d sees %v", ids)
	}
	if ids := noticeIDs(t, w.inbox(e, "?since=0")); len(ids) != 0 {
		t.Fatalf("e sees %v", ids)
	}
	page := w.inbox(e, "?address=topic/"+topic+"&since=0")
	its := items(t, page)
	if len(its) != 1 || its[0].(map[string]any)["id"] != id {
		t.Fatalf("e address read %v", page)
	}
	if to := strs(its[0].(map[string]any)["to"]); !reflect.DeepEqual(to, []string{"topic/" + topic}) {
		t.Fatalf("e sees to %v", to)
	}
	w.ack(e, id, 201)
}

func TestNoticesCursorAndChangeSignal(t *testing.T) {
	w := newWorld(t)
	w.topic("t", "dependencies/shared-sdk")
	author := w.user("author", "api", "ui")
	e := w.user("e", "ops")
	org := mkToken(t, w.env, "org", "rig.read", "rig.read:org")
	mustCLI(t, w.env, "admin", "member", "add", "api", "org")
	w.team("ui")
	mustCLI(t, w.env, "admin", "team", "topic", "add", "ui", "dependencies/shared-sdk")

	w.publish(author, note("topic/t"), 201)
	last := w.publish(author, note("topic/t"), 201)
	pre := []string{}
	for _, it := range items(t, w.inbox(org, "?since=0")) {
		pre = append(pre, it.(map[string]any)["id"].(string))
	}
	if ids := noticeIDs(t, w.inbox(e, "?since=0")); len(ids) != 0 {
		t.Fatalf("before subscribing e sees %v", ids)
	}
	w.obj("PUT", "/v1/me/topics/t", e, "", 204)
	full := w.inbox(e, "?since=0")
	if len(items(t, full)) != 2 || !slices.Contains(strs(full["addresses"]), "topic/t") {
		t.Fatalf("since=0 after subscribing: %v", full)
	}
	after := w.inbox(e, fmt.Sprintf("?since=%d", int64(last["pos"].(float64))))
	if len(items(t, after)) != 0 || !slices.Contains(strs(after["addresses"]), "topic/t") {
		t.Fatalf("since=last: %v", after)
	}
	first := noticeIDs(t, w.inbox(e, "?address=topic/t&since=0"))
	if len(first) != 2 || !reflect.DeepEqual(first, noticeIDs(t, w.inbox(e, "?address=topic/t&since=0"))) {
		t.Fatalf("address read %v", first)
	}

	// An org-wide reader in api has their own address set, and via on matches.
	w.publish(author, note("team/api"), 201)
	w.publish(author, note("team/ui"), 201)
	op := w.inbox(org, "?since=0")
	if as := strs(op["addresses"]); !reflect.DeepEqual(as, []string{"team/api"}) {
		t.Fatalf("org addresses %v", as)
	}
	var viaAPI, viaNone int
	for _, it := range items(t, op) {
		switch via := strs(it.(map[string]any)["via"]); {
		case reflect.DeepEqual(via, []string{"team/api"}):
			viaAPI++
		case len(via) == 0:
			viaNone++
		}
	}
	if viaAPI != 1 || viaNone != len(pre)+1 {
		t.Fatalf("via counts api=%d none=%d in %v", viaAPI, viaNone, op)
	}

	// Joining ui adds its topic to the address set and the inbox; leaving removes both.
	sdk := w.publish(author, note("topic/dependencies/shared-sdk"), 201)
	if slices.Contains(strs(w.inbox(e, "?since=0")["addresses"]), "topic/dependencies/shared-sdk") {
		t.Fatal("e already has the sdk topic")
	}
	mustCLI(t, w.env, "admin", "member", "add", "ui", "e")
	in := w.inbox(e, "?since=0")
	if !slices.Contains(strs(in["addresses"]), "topic/dependencies/shared-sdk") || !slices.Contains(noticeIDs(t, in), idOf(sdk)) {
		t.Fatalf("after joining ui: %v", in)
	}
	mustCLI(t, w.env, "admin", "member", "remove", "ui", "e")
	in = w.inbox(e, "?since=0")
	if slices.Contains(strs(in["addresses"]), "topic/dependencies/shared-sdk") || slices.Contains(noticeIDs(t, in), idOf(sdk)) {
		t.Fatalf("after leaving ui: %v", in)
	}
}

func TestNoticesSingleAddressAuthorization(t *testing.T) {
	w := newWorld(t)
	x := w.user("x", "x")
	other := w.user("other", "ops")
	org := mkToken(t, w.env, "org", "rig.read", "rig.read:org")
	id := idOf(w.publish(x, note("team/x"), 201))

	_, b1 := w.obj("GET", "/v1/notices?address=team/x", other, "", 403)
	_, b2 := w.obj("GET", "/v1/notices?address=team/ghost", other, "", 403)
	if !bytes.Equal(b1, b2) {
		t.Fatalf("403 bodies differ:\n%s\n%s", b1, b2)
	}
	read := func(stage string) {
		if ids := noticeIDs(t, w.inbox(org, "?address=team/x")); !reflect.DeepEqual(ids, []string{id}) {
			t.Fatalf("%s: org reads %v", stage, ids)
		}
	}
	read("before delete")
	mustCLI(t, w.env, "admin", "team", "delete", "x")
	read("after delete")
	m, b := w.obj("GET", "/v1/notices?address=team/never", org, "", 404)
	if m["code"] != "UNKNOWN_TEAM" {
		t.Fatalf("never existed: %s", b)
	}
}

func TestNoticesAudienceCompatibility(t *testing.T) {
	w := newWorld(t)
	a := w.user("a", "api")
	solo := w.user("solo", "ui")
	w.team("ops")

	m := w.publish(a, `{"title":"t","body":"b","audience":["api"]}`, 201)
	keys := []string{}
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	if !reflect.DeepEqual(keys, []string{"created_at", "id", "pos", "to"}) || !reflect.DeepEqual(strs(m["to"]), []string{"team/api"}) {
		t.Fatalf("audience publish: %v", m)
	}
	c1, b1 := w.failure(a, `{"title":"t","body":"b","audience":["ops"]}`, 403)
	c2, b2 := w.failure(a, `{"title":"t","body":"b","audience":["ghost"]}`, 403)
	if c1 != "NOT_A_TEAM_MEMBER" || c1 != c2 || !bytes.Equal(b1, b2) {
		t.Fatalf("non-member %s %s vs missing %s %s", c1, b1, c2, b2)
	}
	if m := w.publish(solo, `{"title":"t","body":"b","audience":[]}`, 201); !reflect.DeepEqual(strs(m["to"]), []string{"team/ui"}) {
		t.Fatalf("empty audience: %v", m)
	}
	many := make([]string, 21)
	for i := range many {
		many[i] = fmt.Sprintf("t%02d", i)
	}
	long, _ := json.Marshal(map[string]any{"title": "t", "body": "b", "audience": many})
	for name, body := range map[string]string{
		"bad name":   `{"title":"t","body":"b","audience":["Bad Name"]}`,
		"21 entries": string(long),
	} {
		if code, b := w.failure(a, body, 422); code != "INVALID_NOTICE" {
			t.Fatalf("%s: %s %s", name, code, b)
		}
	}
	m = w.publish(a, `{"title":"t","body":"b","audience":[],"to":["team/api"]}`, 201)
	if !reflect.DeepEqual(strs(m["to"]), []string{"team/api"}) {
		t.Fatalf("empty audience with to: %v", m)
	}
}

func TestNoticesSelfUnsubscribeKeepsTeamSubscription(t *testing.T) {
	w := newWorld(t)
	w.topic("t")
	author := w.user("author", "ops")
	p := w.user("p", "api")
	w.obj("PUT", "/v1/teams/api/topics/t", p, "", 204)
	w.obj("PUT", "/v1/me/topics/t", p, "", 204)
	id := idOf(w.publish(author, note("topic/t"), 201))
	w.obj("DELETE", "/v1/me/topics/t", p, "", 204)
	if ids := noticeIDs(t, w.inbox(p, "?since=0")); !reflect.DeepEqual(ids, []string{id}) {
		t.Fatalf("after self-unsubscribe %v", ids)
	}
	w.obj("DELETE", "/v1/teams/api/topics/t", p, "", 204)
	if ids := noticeIDs(t, w.inbox(p, "?since=0")); len(ids) != 0 {
		t.Fatalf("after team unsubscribe %v", ids)
	}
}
