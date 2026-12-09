package main

import (
	"context"
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/AindriuB/rig-hq/internal/store/postgres/pgtest"
	"github.com/jackc/pgx/v5"
)

type topicEnv struct {
	base, ann, bob, ro string
	env                map[string]string
}

// topicSetup: ann is in teams t1 and t2, bob only in t3; ro holds rig.read only.
func topicSetup(t *testing.T, topics ...string) topicEnv {
	t.Helper()
	env := map[string]string{"RIGHQ_DATABASE_URL": pgtest.DSN(t)}
	for _, team := range []string{"t1", "t2", "t3"} {
		mustCLI(t, env, "admin", "team", "create", team)
	}
	mustCLI(t, env, "admin", "member", "add", "t1", "ann")
	mustCLI(t, env, "admin", "member", "add", "t2", "ann")
	mustCLI(t, env, "admin", "member", "add", "t3", "bob")
	for _, tp := range topics {
		mustCLI(t, env, "admin", "topic", "create", tp)
	}
	e := topicEnv{env: env}
	e.ann = mkToken(t, env, "ann", "rig.read", "rig.notices:write")
	e.bob = mkToken(t, env, "bob", "rig.read", "rig.notices:write")
	e.ro = mkToken(t, env, "ann", "rig.read")
	e.base, _ = startServe(t, env)
	return e
}

func count(t *testing.T, e topicEnv, q string) int {
	t.Helper()
	conn, err := pgx.Connect(context.Background(), e.env["RIGHQ_DATABASE_URL"])
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(context.Background())
	var n int
	if err := conn.QueryRow(context.Background(), q).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func wantCode(t *testing.T, method, url, token string, status int, code string) {
	t.Helper()
	c, _, b := call(t, method, url, token, "")
	if c != status || (code != "" && !strings.Contains(string(b), `"`+code+`"`)) {
		t.Fatalf("%s %s: %d %s, want %d %s", method, url, c, b, status, code)
	}
}

func TestTopicsSubscribeUnsubscribeIdempotent(t *testing.T) {
	e := topicSetup(t, "dependencies/shared-sdk", "x")
	for _, name := range []string{"x", "dependencies/shared-sdk"} {
		for _, p := range []string{"/v1/me/topics/", "/v1/teams/t1/topics/"} {
			for _, m := range []string{"PUT", "PUT", "DELETE", "DELETE"} {
				wantCode(t, m, e.base+p+name, e.ann, 204, "")
			}
		}
	}
	const subs = `select count(*) from topic_subscriptions where topic = 'dependencies/shared-sdk'`
	me := e.base + "/v1/me/topics/dependencies/shared-sdk"
	wantCode(t, "PUT", me, e.ann, 204, "")
	if n := count(t, e, subs); n != 1 {
		t.Fatalf("topic_subscriptions after PUT %d", n)
	}
	wantCode(t, "DELETE", me, e.ann, 204, "")
	if n := count(t, e, subs); n != 0 {
		t.Fatalf("topic_subscriptions after DELETE %d", n)
	}
	wantCode(t, "PUT", e.base+"/v1/teams/t1/topics/x", e.ann, 204, "")
	if n := count(t, e, `select count(*) from team_topics`); n != 1 {
		t.Fatalf("team_topics %d", n)
	}
}

func TestTopicsTeamNonMemberAndMissingTeamIdentical(t *testing.T) {
	e := topicSetup(t, "x")
	var bodies [][]byte
	for _, team := range []string{"t3", "nope"} {
		for _, m := range []string{"PUT", "DELETE"} {
			c, _, b := call(t, m, e.base+"/v1/teams/"+team+"/topics/x", e.ann, "")
			if c != 403 || !strings.Contains(string(b), "NOT_A_TEAM_MEMBER") {
				t.Fatalf("%s %s: %d %s", m, team, c, b)
			}
			bodies = append(bodies, b)
		}
	}
	for _, b := range bodies[1:] {
		if string(b) != string(bodies[0]) {
			t.Fatalf("bodies differ: %s vs %s", bodies[0], b)
		}
	}
}

func TestTopicsUnknownAndInvalidNames(t *testing.T) {
	e := topicSetup(t, "x")
	for _, p := range []string{"/v1/me/topics/missing", "/v1/me/topics/", "/v1/me/topics/A", "/v1/me/topics/a/b/c/d/e",
		"/v1/teams/t1/topics/missing", "/v1/teams/t1/topics/", "/v1/teams/t1/topics/A"} {
		wantCode(t, "PUT", e.base+p, e.ann, 404, "UNKNOWN_TOPIC")
	}
}

func TestTopicsEmptySegmentRedirects(t *testing.T) {
	e := topicSetup(t, "a/b")
	req, _ := http.NewRequest("PUT", e.base+"/v1/me/topics/a//b", nil)
	req.Header.Set("Authorization", "Bearer "+e.ann)
	cl := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := cl.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	// AC4: the mux redirects the cleaned path with 307 and writes no row.
	if resp.StatusCode != 307 || resp.Header.Get("Location") != "/v1/me/topics/a/b" {
		t.Fatalf("status %d location %q", resp.StatusCode, resp.Header.Get("Location"))
	}
	if n := count(t, e, `select count(*) from topic_subscriptions`); n != 0 {
		t.Fatalf("rows %d", n)
	}
}

func TestTopicsListSelfAndTeams(t *testing.T) {
	e := topicSetup(t, "a", "b", "c")
	wantCode(t, "PUT", e.base+"/v1/me/topics/a", e.ann, 204, "")
	wantCode(t, "PUT", e.base+"/v1/teams/t1/topics/a", e.ann, 204, "")
	wantCode(t, "PUT", e.base+"/v1/teams/t2/topics/b", e.ann, 204, "")
	wantCode(t, "PUT", e.base+"/v1/teams/t3/topics/c", e.bob, 204, "")
	type sub struct {
		Self  bool     `json:"self"`
		Teams []string `json:"teams"`
	}
	got := map[string]sub{}
	for _, it := range items(t, getJSON(t, e.base+"/v1/topics", e.ann, 200)) {
		b, _ := json.Marshal(it)
		var x struct {
			Name       string `json:"name"`
			Subscribed sub    `json:"subscribed"`
		}
		if err := json.Unmarshal(b, &x); err != nil {
			t.Fatal(err)
		}
		got[x.Name] = x.Subscribed
	}
	want := map[string]sub{"a": {true, []string{"t1"}}, "b": {false, []string{"t2"}}, "c": {false, []string{}}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v want %v", got, want)
	}
}

func TestTopicsWrongMethodIs405(t *testing.T) {
	e := topicSetup(t, "x")
	for _, c := range []struct{ m, p string }{
		{"POST", "/v1/topics"}, {"POST", "/v1/me/topics/x"}, {"GET", "/v1/me/topics/x"},
		{"POST", "/v1/teams/t1/topics/x"}, {"GET", "/v1/teams/t1/topics/x"},
	} {
		code, h, b := call(t, c.m, e.base+c.p, e.ann, "")
		if code != 405 || h.Get("Allow") == "" {
			t.Fatalf("%s %s: %d %v %s", c.m, c.p, code, h, b)
		}
	}
}

func TestTopicsRetire(t *testing.T) {
	e := topicSetup(t, "x", "y")
	wantCode(t, "PUT", e.base+"/v1/me/topics/x", e.ann, 204, "")
	mustCLI(t, e.env, "admin", "topic", "delete", "x")
	for _, it := range items(t, getJSON(t, e.base+"/v1/topics", e.ann, 200)) {
		if it.(map[string]any)["name"] == "x" {
			t.Fatalf("retired topic listed: %v", it)
		}
	}
	wantCode(t, "PUT", e.base+"/v1/me/topics/x", e.ann, 404, "UNKNOWN_TOPIC")
	wantCode(t, "PUT", e.base+"/v1/me/topics/y", e.ann, 204, "")
}

func TestTopicsScopes(t *testing.T) {
	e := topicSetup(t, "x")
	for _, c := range []struct{ m, p string }{
		{"PUT", "/v1/me/topics/x"}, {"DELETE", "/v1/me/topics/x"},
		{"PUT", "/v1/teams/t1/topics/x"}, {"DELETE", "/v1/teams/t1/topics/x"},
	} {
		wantCode(t, c.m, e.base+c.p, e.ro, 403, "")
	}
	w := mkToken(t, e.env, "ann", "rig.notices:write")
	wantCode(t, "GET", e.base+"/v1/topics", w, 403, "")
}
