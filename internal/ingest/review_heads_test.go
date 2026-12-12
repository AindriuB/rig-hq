package ingest_test

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/AindriuB/rig-hq/internal/ingest"
	"github.com/AindriuB/rig-hq/internal/relay"
	"github.com/AindriuB/rig-hq/internal/relay/client"
	"github.com/AindriuB/rig-hq/internal/relay/source"
	"github.com/AindriuB/rig-hq/internal/relay/state"
)

type testWriter struct{}

func (testWriter) Token(context.Context) (string, error) { return "tok", nil }

// A second commit moves only Git. No field write or event replay is needed.
func TestReviewBranchMove(t *testing.T) {
	for _, bin := range []string{"rig", "git", "jq"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skip(bin + " not installed")
		}
	}
	s := newStore(t)
	srv := newServer(t, ingest.Deps{Store: s}, writer)
	dir := t.TempDir()
	wf := filepath.Join(dir, "workflow.json")
	if err := os.WriteFile(wf, []byte(`{"name":"pilot","version":1,"initial":"planned","branch":"task/{slug}","states":{"planned":{"action":"fanout"},"done":{"final":true}},"transitions":[{"from":"planned","to":"done"}]}`), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", dir)
	t.Setenv("RIG_WORKFLOW", wf)
	run := func(name string, args ...string) []byte {
		t.Helper()
		cmd := exec.Command(name, args...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%s: %v %s", name, err, out)
		}
		return out
	}
	run("git", "init", "-q", "-b", "task/demo")
	commit := func() {
		run("git", "-c", "user.name=Tester", "-c", "user.email=test@example.test", "commit", "-qm", "test", "--allow-empty")
	}
	commit()
	var task struct{ ID, HeadSha string }
	if err := json.Unmarshal(run("rig", "task", "new", "--slug", "demo", "--title", "Demo", "--actor", "tester", "--json"), &task); err != nil {
		t.Fatal(err)
	}
	helper, err := filepath.Abs("../../scripts/request-review")
	if err != nil {
		t.Fatal(err)
	}
	run(helper, "--with-review-field", "demo", "alice")
	runner := source.Runner{Repo: dir}
	st, err := state.Open(filepath.Join(dir, ".git"), srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	sync := func() string {
		loop := relay.Loop{Once: true, State: st, Scanner: runner, ReviewHeads: runner.ReviewHeads, WorkflowChecks: runner.WorkflowChecks, Source: client.Source{Repo: repo, Clone: "c1", WorkflowName: "pilot", WorkflowVersion: 1}, Poster: &client.Client{HTTP: srv.Client(), BaseURL: srv.URL, Tokens: testWriter{}}}
		if loop.Run(ctx) != 0 {
			t.Fatal("relay failed")
		}
		rows, err := s.TasksByID(ctx, 1, nil, task.ID, repo)
		if err != nil || len(rows) != 1 || rows[0].EventCount != 2 || rows[0].ReviewHead == "" || len(rows[0].WorkflowCheck) == 0 {
			t.Fatalf("missing observation or unexpected task events: %v %+v", err, rows)
		}
		return rows[0].ReviewHead
	}
	before := sync()
	if before != task.HeadSha {
		t.Fatalf("head %q want %q", before, task.HeadSha)
	}
	commit()
	if after := sync(); after == before {
		t.Fatal("unchanged observation")
	}
}
