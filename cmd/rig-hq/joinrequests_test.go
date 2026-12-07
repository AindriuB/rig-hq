package main

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/AindriuB/rig-hq/internal/store/postgres/pgtest"
)

// joinEnv has team t owning one ingested task and a developer "dev" in no team.
func joinEnv(t *testing.T) (map[string]string, string, string) {
	t.Helper()
	env := map[string]string{"RIGHQ_DATABASE_URL": pgtest.DSN(t)}
	mustCLI(t, env, "admin", "team", "create", "t")
	mustCLI(t, env, "admin", "repo", "map", "t", v1Repo)
	writer := mkToken(t, env, "writer", "rig.events:write")
	dev := mkToken(t, env, "dev", "rig.read", "rig.teams:join")
	base, _ := startServe(t, env)
	if c, _, b := call(t, "POST", base+"/v1/events", writer, v1Batch()); c != 200 {
		t.Fatalf("ingest: %d %s", c, b)
	}
	return env, base, dev
}

func requestJoin(t *testing.T, base, tok string) map[string]any {
	t.Helper()
	c, _, b := call(t, "POST", base+"/v1/join-requests", tok, `{"team":"t"}`)
	if c != 202 {
		t.Fatalf("join: %d %s", c, b)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func list(m map[string]any, k string) []any {
	l, _ := m[k].([]any)
	return l
}

func TestJoinPendingGrantsNothing(t *testing.T) {
	env, base, dev := joinEnv(t)
	requestJoin(t, base, dev)
	me := getJSON(t, base+"/v1/me", dev, 200)
	jr := list(me, "join_requests")
	if len(jr) != 1 || jr[0].(map[string]any)["team"] != "t" || len(list(me, "teams")) != 0 {
		t.Fatalf("me %v", me)
	}
	if n := len(items(t, getJSON(t, base+"/v1/tasks", dev, 200))); n != 0 {
		t.Fatalf("tasks visible: %d", n)
	}
	if out := mustCLI(t, env, "admin", "join", "pending"); !strings.Contains(out, "\tt\tdev\t") {
		t.Fatalf("pending %q", out)
	}
}

func TestJoinApproveMakesTasksVisible(t *testing.T) {
	env, base, dev := joinEnv(t)
	requestJoin(t, base, dev)
	if out := mustCLI(t, env, "admin", "join", "approve", "t", "dev"); out != "approved dev for t\n" {
		t.Fatalf("output %q", out)
	}
	me := getJSON(t, base+"/v1/me", dev, 200)
	if tm := list(me, "teams"); len(tm) != 1 || tm[0] != "t" || len(list(me, "join_requests")) != 0 {
		t.Fatalf("me %v", me)
	}
	if n := len(items(t, getJSON(t, base+"/v1/tasks", dev, 200))); n == 0 {
		t.Fatal("no tasks after approve")
	}
	if out := mustCLI(t, env, "admin", "join", "pending"); out != "" {
		t.Fatalf("pending %q", out)
	}
}

func TestJoinRejectThenNewRequest(t *testing.T) {
	env, base, dev := joinEnv(t)
	first := requestJoin(t, base, dev)
	if out := mustCLI(t, env, "admin", "join", "reject", "t", "dev"); out != "rejected dev for t\n" {
		t.Fatalf("output %q", out)
	}
	me := getJSON(t, base+"/v1/me", dev, 200)
	if len(list(me, "teams")) != 0 || len(list(me, "join_requests")) != 0 {
		t.Fatalf("me %v", me)
	}
	if out := mustCLI(t, env, "admin", "team", "show", "t"); strings.Contains(out, "dev") {
		t.Fatalf("team show %q", out)
	}
	if second := requestJoin(t, base, dev); second["id"] == first["id"] {
		t.Fatalf("id reused: %v", second["id"])
	}
}

func TestJoinRepoPendingThenReject(t *testing.T) {
	env := map[string]string{"RIGHQ_DATABASE_URL": pgtest.DSN(t)}
	mustCLI(t, env, "admin", "team", "create", "t")
	eve := mkToken(t, env, "eve", "rig.read", "rig.repos:register")
	base, _ := startServe(t, env)
	if c, _, b := call(t, "POST", base+"/v1/repo-registrations", eve, `{"repo":"`+onbRepo+`","team":"t"}`); c != 202 {
		t.Fatalf("register: %d %s", c, b)
	}
	if out := mustCLI(t, env, "admin", "repo", "pending"); !strings.Contains(out, "\tt\t"+onbRepo+"\teve\t") {
		t.Fatalf("pending %q", out)
	}
	if out := mustCLI(t, env, "admin", "repo", "reject", "t", onbRepo); out != "rejected "+onbRepo+" for t\n" {
		t.Fatalf("output %q", out)
	}
	if out := mustCLI(t, env, "admin", "repo", "pending"); out != "" {
		t.Fatalf("still pending %q", out)
	}
	if s := repoState(t, base, eve); s != "not_registered" {
		t.Fatalf("state %s", s)
	}
}

func TestRejectCLIExitCodes(t *testing.T) {
	env := map[string]string{"RIGHQ_DATABASE_URL": pgtest.DSN(t)}
	mustCLI(t, env, "admin", "team", "create", "t")
	bad := map[string]string{"RIGHQ_DATABASE_URL": "postgres://127.0.0.1:1/none"}
	for _, a := range [][]string{{"join", "approve", "t", "dev"}, {"join", "reject", "t", "dev"}} {
		c, _, errs := cli(t, env, append([]string{"admin"}, a...)...)
		if c != 1 || !strings.Contains(errs, "dev") || !strings.Contains(errs, " t") {
			t.Errorf("%v nothing pending: %d %q", a, c, errs)
		}
		// An unreachable DSN proves validation runs before the store opens.
		if c, _, e := cli(t, bad, "admin", a[0], a[1], "Bad", "dev"); c != 1 || strings.Contains(e, "connect") {
			t.Errorf("%v bad team: %d %q", a, c, e)
		}
		if c, _, e := cli(t, bad, "admin", a[0], a[1], "t", ""); c != 1 || strings.Contains(e, "connect") {
			t.Errorf("%v bad subject: %d %q", a, c, e)
		}
		if c, _, _ := cli(t, env, "admin", a[0], a[1], "t"); c != 2 {
			t.Errorf("%v arg count: %d", a, c)
		}
	}
	c, _, errs := cli(t, env, "admin", "repo", "reject", "t", onbRepo)
	if c != 1 || !strings.Contains(errs, onbRepo) {
		t.Errorf("repo reject nothing pending: %d %q", c, errs)
	}
	if c, _, e := cli(t, bad, "admin", "repo", "reject", "t", "no key"); c != 1 || strings.Contains(e, "connect") {
		t.Errorf("repo reject bad key: %d %q", c, e)
	}
	for _, a := range [][]string{{"join", "pending", "x"}, {"repo", "pending", "x"}, {"repo", "reject", "t"}} {
		if c, _, _ := cli(t, env, append([]string{"admin"}, a...)...); c != 2 {
			t.Errorf("%v arg count: %d", a, c)
		}
	}
	for _, v := range []string{"join pending", "join approve TEAM SUBJECT", "join reject TEAM SUBJECT", "repo pending", "repo reject TEAM KEY"} {
		if !strings.Contains(usage, "admin "+v) {
			t.Errorf("usage lacks %q", v)
		}
	}
}

func TestPendingCLIOutput(t *testing.T) {
	env, base, dev := joinEnv(t)
	if out := mustCLI(t, env, "admin", "join", "pending"); out != "" {
		t.Fatalf("empty: %q", out)
	}
	requestJoin(t, base, dev)
	f := strings.Split(strings.TrimSuffix(mustCLI(t, env, "admin", "join", "pending"), "\n"), "\t")
	if len(f) != 4 || f[1] != "t" || f[2] != "dev" || !strings.HasSuffix(f[3], "Z") {
		t.Fatalf("join pending fields %q", f)
	}
}
