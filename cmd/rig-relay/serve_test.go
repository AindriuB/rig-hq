package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/AindriuB/rig-hq/internal/relay/multi"
	"github.com/AindriuB/rig-hq/internal/relay/repos"
	"github.com/AindriuB/rig-hq/internal/relay/source"
)

// serveEnv is newEnv under a scratch HOME, with its repo recorded as rig does
// and no real notices.
func serveEnv(t *testing.T) *env {
	t.Helper()
	home := isolate(t)
	bin := t.TempDir()
	for _, name := range []string{"osascript", "notify-send"} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	old := repos.TempRoots
	repos.TempRoots = nil
	t.Cleanup(func() { repos.TempRoots = old })

	e := newEnv(t)
	loggedRig(e)
	common, err := source.Runner{Repo: e.repo}.CommonDir(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(common))
	dir := filepath.Join(home, ".rig", "repos")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(map[string]any{"v": 1, "commonDir": common})
	e.write(filepath.Join(dir, hex.EncodeToString(sum[:8])), string(b), 0o600)
	return e
}

// serve runs the command until the test ends and returns what stops it.
func (e *env) serve(extra ...string) (stop func() (int, string)) {
	e.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	var code int
	var errOut string
	done := make(chan struct{})
	go func() {
		defer close(done)
		code, _, errOut = e.do(ctx, "", append([]string{"serve", "--rig", e.rig, "--config", e.config}, extra...)...)
	}()
	stop = func() (int, string) {
		cancel()
		select {
		case <-done:
		case <-time.After(30 * time.Second):
			e.t.Fatal("serve did not stop")
		}
		return code, errOut
	}
	e.t.Cleanup(func() { stop() })
	return stop
}

func (e *env) cli(stdin string, args ...string) {
	e.t.Helper()
	if code, _, errOut := e.do(context.Background(), stdin, args...); code != 0 {
		e.t.Fatalf("%v: exit %d: %s", args, code, errOut)
	}
}

func within(t *testing.T, d time.Duration, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(d); !ok(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("not within %s: %s", d, what)
		}
	}
}

func TestServeCommandFollowsLoginAllowAndDeny(t *testing.T) {
	e := serveEnv(t)
	h := newHQ(t)
	h.devTokens["first"], h.devTokens["second"] = true, true
	const settings = `{"interval":"300ms","environment":"box-9"}`
	e.write(e.config, settings, 0o600)
	// An inherited variable would point every git at one repository.
	t.Setenv("GIT_DIR", t.TempDir())
	stop := e.serve()

	sent := func(token string) (bodies []string) {
		for _, r := range h.calls("POST", "/v1/events") {
			if h.svc[r.Token] != "" && token == "svc" || r.Token == token {
				bodies = append(bodies, r.Body)
			}
		}
		return bodies
	}
	statusPath := multi.StatusPath(filepath.Join(e.cfgDir, "machine.json"))
	state := func() (out []string) {
		st, err := multi.ReadStatus(statusPath)
		if err != nil {
			return nil
		}
		for _, p := range st.Pairs {
			out = append(out, p.State)
		}
		return out
	}
	within(t, 30*time.Second, "the repo is held", func() bool { return slices.Equal(state(), []string{multi.Held}) })
	e.cli("first\n", append([]string{"login", "--token"}, e.base(h.url())...)...)
	if n := len(h.calls("", "/")); n != 0 {
		t.Fatalf("%d requests before a rule", n)
	}
	e.cli("", "allow", "github.com/Org/*", "--server", h.url(), "--team", "t1", "--config", e.config)
	within(t, 30*time.Second, "events after allow", func() bool { return len(sent("svc")) > 0 })
	if body := sent("svc")[0]; !strings.Contains(body, `"box-9"`) || !strings.Contains(body, "github.com/Org/Repo") {
		t.Fatalf("body %s", body)
	}

	e.cli("", "deny", "github.com/Org/Repo", "--config", e.config)
	within(t, 30*time.Second, "held after deny", func() bool { return slices.Equal(state(), []string{multi.Held}) })

	code, errOut := stop()
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	if b, _ := os.ReadFile(e.config); string(b) != settings {
		t.Fatalf("config.json was written: %s", b)
	}
	if strings.Contains(errOut, "first") {
		t.Fatalf("a token is in the log: %s", errOut)
	}
}

func TestServeCommandUsage(t *testing.T) {
	isolate(t)
	e := newEnv(t)
	for _, c := range []struct {
		args []string
		code int
	}{
		{[]string{"serve", "extra"}, 2},
		{[]string{"serve", "--server", "http://localhost:1"}, 2},
		// As run exits for these.
		{[]string{"serve", "--interval", "soon", "--config", e.config}, 1},
		{[]string{"serve", "--interval", "1ms", "--config", e.config}, 1},
	} {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		code, _, errOut := e.do(ctx, "", c.args...)
		cancel()
		if code != c.code || errOut == "" {
			t.Errorf("%v: exit %d: %s", c.args, code, errOut)
		}
	}
	e.write(e.config, `{"unknown":1}`, 0o600)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if code, _, errOut := e.do(ctx, "", "serve", "--config", e.config); code != 1 || errOut == "" {
		t.Errorf("a bad config: exit %d: %s", code, errOut)
	}
}

// An old relay finds the remote it was told to send by the clone id, so new-id
// keeps the id while config.json has that entry.
func TestServeNewIDKeepsTheIDOfAnOldRelaysRemote(t *testing.T) {
	e := serveEnv(t)
	h := newHQ(t)
	e.write(e.config, `{"interval":"300ms"}`, 0o600)
	e.login(h.url(), "tok")
	e.cli("", "allow", "github.com/Org/*", "--server", h.url(), "--team", "t1", "--config", e.config)
	status := multi.StatusPath(filepath.Join(e.cfgDir, "machine.json"))
	stop := e.serve()
	within(t, 30*time.Second, "the original delivers", func() bool { return len(h.calls("POST", "/v1/events")) > 0 })
	stop()

	two := filepath.Join(t.TempDir(), "two")
	if out, err := exec.Command("cp", "-R", e.repo, two).CombinedOutput(); err != nil {
		t.Fatalf("cp: %v %s", err, out)
	}
	for _, args := range [][]string{
		{"remote", "set-url", "origin", "git@github.com:Org/Copy.git"},
		{"remote", "add", "upstream", "git@github.com:Org/Up.git"},
	} {
		if out, err := exec.Command("git", append([]string{"-C", two}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	common, err := source.Runner{Repo: two}.CommonDir(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	cloneID := func() string {
		b, err := os.ReadFile(filepath.Join(common, "rig-relay", "clone-id"))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	id := cloneID()
	sum := sha256.Sum256([]byte(common))
	b, _ := json.Marshal(map[string]any{"v": 1, "commonDir": common})
	e.write(filepath.Join(os.Getenv("HOME"), ".rig", "repos", hex.EncodeToString(sum[:8])), string(b), 0o600)
	b, _ = json.Marshal(map[string]any{"server": h.url(), "store": "file", "storeFile": e.storeFile,
		"clones": map[string]any{id: map[string]any{"path": two, "remote": "upstream"}}})
	e.write(e.config, string(b), 0o600)

	stop = e.serve()
	within(t, 30*time.Second, "the copy is held with the refusal", func() bool {
		st, err := multi.ReadStatus(status)
		return err == nil && slices.ContainsFunc(st.Pairs, func(p multi.Pair) bool {
			return p.State == multi.Held && len(p.Commands) == 0 && strings.Contains(p.Reason, `names remote "upstream"`)
		})
	})
	stop()
	newID := []string{"new-id", "--repo", two, "--config", e.config}
	if code, _, errOut := e.do(context.Background(), "", newID...); code != 1 || !strings.Contains(errOut, `names remote "upstream"`) {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	before := len(h.calls("POST", "/v1/events"))
	e.cli("", "run", "--once", "--from-start", "--repo", two, "--rig", e.rig, "--config", e.config)
	sent := h.calls("POST", "/v1/events")[before:]
	if cloneID() != id || len(sent) == 0 || !strings.Contains(sent[0].Body, "github.com/Org/Up") {
		t.Fatalf("id %q then %q, sent %v", id, cloneID(), sent)
	}

	e.write(e.config, `{"interval":"300ms"}`, 0o600)
	if code, out, errOut := e.do(context.Background(), "", newID...); code != 0 || !strings.Contains(out, "an id of its own") {
		t.Fatalf("exit %d: %s%s", code, out, errOut)
	}
	if cloneID() == id {
		t.Fatal("the id is unchanged")
	}
}
