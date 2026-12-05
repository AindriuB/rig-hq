package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/AindriuB/rig-hq/internal/store/postgres/pgtest"
	"github.com/jackc/pgx/v5"
)

const e2eRepo = "github.com/example/demo"

// e2eRun runs a command to completion and returns its stdout; a non-zero exit
// fails the test.
func e2eRun(t *testing.T, env []string, dir, stdin, name string, args ...string) string {
	t.Helper()
	cmd := exec.Command(name, args...)
	cmd.Dir, cmd.Env = dir, env
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		t.Fatalf("%s %v: %v\n%s", name, args, err, errb.String())
	}
	return out.String()
}

func e2eGet(t *testing.T, url, token string) (int, []byte) {
	t.Helper()
	req, _ := http.NewRequest("GET", url, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, []byte(err.Error())
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b
}

// eventID reads the id of a feed or task-events item, which may wrap the rig
// event under "event" or be the event itself.
func eventID(item map[string]any) string {
	if e, ok := item["event"].(map[string]any); ok {
		item = e
	}
	id, _ := item["id"].(string)
	return id
}

// pollItems polls a list endpoint until ok accepts its event ids or the
// deadline passes. The feed is bounded by a cluster-wide snapshot xmin, so
// other packages' transactions can delay visibility.
func pollItems(t *testing.T, url, token string, ok func(ids []string) bool) []string {
	t.Helper()
	var ids []string
	var last string
	for deadline := time.Now().Add(60 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		c, b := e2eGet(t, url, token)
		last = fmt.Sprintf("%d %s", c, b)
		if c == 200 {
			var page struct {
				Items []map[string]any `json:"items"`
			}
			if err := json.Unmarshal(b, &page); err != nil {
				t.Fatalf("GET %s: %v: %s", url, err, b)
			}
			ids = ids[:0]
			for _, it := range page.Items {
				ids = append(ids, eventID(it))
			}
			if ok(ids) {
				return ids
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("GET %s never settled: ids=%v last=%s", url, ids, last)
		}
	}
}

// rigFeed returns every event id rig lists, in order, and those per task id.
func rigFeed(t *testing.T, env []string, clone string) (all []string, byTask map[string][]string) {
	t.Helper()
	byTask = map[string][]string{}
	for _, line := range strings.Split(strings.TrimSpace(e2eRun(t, env, clone, "", "rig", "events", "--from-start", "--json", "--repo", clone)), "\n") {
		var l struct {
			Event struct {
				ID string `json:"id"`
			} `json:"event"`
			Task *struct {
				ID string `json:"id"`
			} `json:"task"`
		}
		if err := json.Unmarshal([]byte(line), &l); err != nil {
			t.Fatalf("rig events line %q: %v", line, err)
		}
		all = append(all, l.Event.ID)
		if l.Task != nil {
			byTask[l.Task.ID] = append(byTask[l.Task.ID], l.Event.ID)
		}
	}
	return all, byTask
}

func TestRelayEndToEnd(t *testing.T) {
	if _, err := exec.LookPath("rig"); err != nil {
		t.Fatalf("rig is not on PATH (CI installs it; locally: go install github.com/AindriuB/rig/cmd/rig@v0.9.0): %v", err)
	}
	dsn := pgtest.DSN(t) // skips when RIGHQ_TEST_DATABASE_URL is unset

	bin := t.TempDir()
	home := t.TempDir()
	for name, pkg := range map[string]string{"rig-hq": "github.com/AindriuB/rig-hq/cmd/rig-hq", "rig-relay": "github.com/AindriuB/rig-hq/cmd/rig-relay"} {
		e2eRun(t, os.Environ(), "", "", "go", "build", "-o", filepath.Join(bin, name), pkg)
	}
	hq, relay := filepath.Join(bin, "rig-hq"), filepath.Join(bin, "rig-relay")

	base := append(os.Environ(), "HOME="+home, "XDG_CONFIG_HOME="+filepath.Join(home, "cfg"),
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null", "RIG_WORKFLOW=basic")
	srvEnv := append(append([]string{}, base...), "RIGHQ_DATABASE_URL="+dsn)

	e2eRun(t, srvEnv, "", "", hq, "migrate")
	e2eRun(t, srvEnv, "", "", hq, "admin", "team", "create", "demo")
	e2eRun(t, srvEnv, "", "", hq, "admin", "repo", "map", "demo", e2eRepo)
	e2eRun(t, srvEnv, "", "", hq, "admin", "member", "add", "demo", "dev")
	tokenOf := func(scope string) string {
		return strings.SplitN(e2eRun(t, srvEnv, "", "", hq, "admin", "token", "create", "--subject", "dev", "--scope", scope), "\n", 2)[0]
	}
	write, read := tokenOf("rig.events:write"), tokenOf("rig.read")

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	var logs bytes.Buffer
	srv := exec.Command(hq, "serve")
	srv.Env = append(append([]string{}, srvEnv...), "RIGHQ_LISTEN="+addr)
	srv.Stdout, srv.Stderr = &logs, &logs
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { srv.Wait(); close(done) }()
	t.Cleanup(func() {
		srv.Process.Signal(os.Interrupt)
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			srv.Process.Kill()
			<-done
		}
	})
	server := "http://" + addr
	for deadline := time.Now().Add(15 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		if c, _ := e2eGet(t, server+"/v1/tasks", read); c == 200 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("rig-hq never served: %s", logs.String())
		}
	}

	clone := t.TempDir()
	e2eRun(t, base, clone, "", "git", "init", "-q", ".")
	e2eRun(t, base, clone, "", "git", "remote", "add", "origin", "https://github.com/example/demo.git")
	e2eRun(t, base, clone, "", "git", "config", "user.name", "Dev")
	e2eRun(t, base, clone, "", "git", "config", "user.email", "dev@example.com")
	e2eRun(t, base, clone, "", "git", "commit", "-q", "--allow-empty", "-m", "init")

	rig := func(args ...string) string {
		return e2eRun(t, base, clone, "", "rig", append(args, "--repo", clone)...)
	}
	taskID := func(slug, title string) string {
		var v struct{ ID string }
		if err := json.Unmarshal([]byte(rig("task", "new", "--slug", slug, "--title", title, "--json")), &v); err != nil {
			t.Fatal(err)
		}
		return v.ID
	}
	ids := []string{taskID("alpha", "Alpha task"), taskID("beta", "Beta task")}
	rig("task", "move", ids[0], "active")
	rig("note", "add", "--kind", "decision", "--text", "a repository note")

	relayArgs := []string{"--server", server, "--store", "file", "--store-file", filepath.Join(home, "creds", "relay.json"), "--config", filepath.Join(home, "relay.json")}
	e2eRun(t, base, clone, write+"\n", relay, append([]string{"login", "--token"}, relayArgs...)...)
	runRelay := func(extra ...string) {
		e2eRun(t, base, clone, "", relay, append(append([]string{"run", "--once", "--repo", clone, "--environment", "e2e-env"}, relayArgs...), extra...)...)
	}
	runRelay()

	all, byTask := rigFeed(t, base, clone)
	feed := func(n int) { // wait until the server holds exactly n events
		got := pollItems(t, server+"/v1/events?limit=1000", read, func(ids []string) bool { return len(ids) >= n })
		if len(got) != n {
			t.Fatalf("server holds %d events, want %d: %v", len(got), n, got)
		}
	}
	feed(len(all))

	// AC6: the clone's environment is the relay's label.
	conn, err := pgx.Connect(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(context.Background())
	var gotEnv *string
	if err := conn.QueryRow(context.Background(), `select environment from sources`).Scan(&gotEnv); err != nil || gotEnv == nil || *gotEnv != "e2e-env" {
		t.Fatalf("sources.environment = %v, err %v", gotEnv, err)
	}

	// AC5 (70): the declared definition arrives with rig's own initial state.
	var rigWF struct {
		Workflow struct {
			Name    string `json:"name"`
			Version int    `json:"version"`
			Initial string `json:"initial"`
		} `json:"workflow"`
	}
	if err := json.Unmarshal([]byte(rig("workflow", "show", "--json")), &rigWF); err != nil || rigWF.Workflow.Initial == "" {
		t.Fatalf("rig workflow show: %+v %v", rigWF, err)
	}
	var defRows int
	var gotInitial string
	if err := conn.QueryRow(context.Background(),
		`select count(*), coalesce(min(definition::jsonb->>'initial'), '') from workflow_definitions where workflow_name = $1 and workflow_version = $2`,
		rigWF.Workflow.Name, rigWF.Workflow.Version).Scan(&defRows, &gotInitial); err != nil {
		t.Fatal(err)
	}
	var totalRows int
	if err := conn.QueryRow(context.Background(), `select count(*) from workflow_definitions`).Scan(&totalRows); err != nil {
		t.Fatal(err)
	}
	if defRows != 1 || totalRows != 1 || gotInitial != rigWF.Workflow.Initial {
		t.Fatalf("workflow_definitions: %d rows (%d total), initial %q, want 1 with %q", defRows, totalRows, gotInitial, rigWF.Workflow.Initial)
	}

	// AC3: the folded task and its event ids match rig.
	for _, id := range ids {
		var want struct{ State, Title string }
		if err := json.Unmarshal([]byte(rig("task", "show", id, "--json")), &want); err != nil {
			t.Fatal(err)
		}
		var got struct{ State, Title string }
		for deadline := time.Now().Add(60 * time.Second); ; time.Sleep(100 * time.Millisecond) {
			c, b := e2eGet(t, server+"/v1/tasks/"+id, read)
			if c == 200 {
				if err := json.Unmarshal(b, &got); err != nil {
					t.Fatal(err)
				}
				if got == want {
					break
				}
			}
			if time.Now().After(deadline) {
				t.Fatalf("task %s: server %d %s, want %+v", id, c, b, want)
			}
		}
		wantIDs := byTask[id]
		pollItems(t, server+"/v1/tasks/"+id+"/events", read, func(got []string) bool { return strings.Join(got, ",") == strings.Join(wantIDs, ",") })
	}

	// AC4: nothing new sends nothing; one write adds one event. The feed is
	// capped by snapshot xmin, so a count is only trusted once an event written
	// after the run under test is visible: that write is the sentinel.
	runRelay()
	rig("note", "add", ids[1], "--kind", "decision", "--text", "one more")
	runRelay()
	feed(len(all) + 1)

	// AC5: forgetting the cursor replays everything; every event is a duplicate.
	cursors, _ := filepath.Glob(filepath.Join(clone, ".git", "rig-relay", "*", "cursor"))
	if len(cursors) != 1 {
		t.Fatalf("want one committed cursor, found %v", cursors)
	}
	if err := os.Remove(cursors[0]); err != nil {
		t.Fatal(err)
	}
	runRelay() // the replay
	rig("note", "add", ids[1], "--kind", "decision", "--text", "after replay")
	runRelay()
	feed(len(all) + 2) // sentinel visible, so a duplicate from the replay would show
	if _, err := os.Stat(cursors[0]); err != nil {
		t.Fatalf("cursor not rewritten after the replay: %v", err)
	}
}
