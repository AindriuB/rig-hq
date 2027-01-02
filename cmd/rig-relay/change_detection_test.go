package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/AindriuB/rig-hq/internal/relay"
)

// isolate gives the test and its children a scratch HOME and no other git config.
func isolate(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
	if got, err := os.UserHomeDir(); err != nil || got != home {
		t.Fatalf("HOME is %q, not the scratch one: %v", got, err)
	}
	return home
}

// stepper runs a relay one cycle at a time on a fake clock.
type stepper struct {
	t           *testing.T
	ready, over chan struct{}
	tick        chan time.Duration
	cancel      context.CancelFunc
	code        int
	errOut      string

	mu     sync.Mutex
	base   time.Time
	offset time.Duration
}

// startRelay runs "run" for args and returns after its first cycle.
func startRelay(t *testing.T, args []string) *stepper {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	s := &stepper{t: t, ready: make(chan struct{}), over: make(chan struct{}), tick: make(chan time.Duration),
		cancel: cancel, base: time.Now().Round(0)}
	old := tuneLoop
	tuneLoop = func(l *relay.Loop) {
		l.Clock = func() (time.Time, time.Duration) {
			s.mu.Lock()
			defer s.mu.Unlock()
			return s.base.Add(s.offset), s.offset
		}
		l.Wait = func(ctx context.Context, _ time.Duration) error {
			select {
			case s.ready <- struct{}{}:
			case <-ctx.Done():
				return ctx.Err()
			}
			select {
			case d := <-s.tick:
				s.mu.Lock()
				s.offset += d
				s.mu.Unlock()
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}
	t.Cleanup(func() { s.stop(); tuneLoop = old })
	go func() {
		defer close(s.over)
		var errb strings.Builder
		s.code = run(ctx, args, func(string) string { return "" }, strings.NewReader(""), &errb, &errb)
		s.errOut = errb.String()
	}()
	s.await()
	return s
}

func (s *stepper) await() {
	s.t.Helper()
	select {
	case <-s.ready:
	case <-s.over:
		s.t.Fatalf("relay exited %d: %s", s.code, s.errOut)
	case <-time.After(30 * time.Second):
		s.t.Fatal("the cycle did not end")
	}
}

// step moves the clock on by d and runs one cycle.
func (s *stepper) step(d time.Duration) {
	s.t.Helper()
	s.tick <- d
	s.await()
}

func (s *stepper) stop() {
	s.cancel()
	<-s.over
}

// loggedRig is e's fake rig with every command logged, review heads and checks
// answered, and a hook file run once before events answers.
func loggedRig(e *env) {
	s := strings.Replace(rigScript, `case "$1" in`, `echo "$1" >> "$D/log"
if [ -f "$D/$1.hook" ]; then mv "$D/$1.hook" "$D/$1.ran"; . "$D/$1.ran"; fi
case "$1" in
next) echo '`+nextJSON+`'; exit 0;;
task) echo '[]'; exit 0;;`, 1)
	e.write(e.rig, s, 0o755)
}

func (e *env) ran(cmd string) (n int) {
	for _, line := range strings.Split(e.readRig("log"), "\n") {
		if line == cmd {
			n++
		}
	}
	return n
}

// touchRefs changes refs/rig as a rig write does.
func touchRefs(t *testing.T, repo string) {
	t.Helper()
	dir := filepath.Join(repo, ".git", "refs", "rig")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	f, err := os.CreateTemp(t.TempDir(), "ref")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString(strings.Repeat("1", 40) + "\n")
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(f.Name(), filepath.Join(dir, fmt.Sprintf("tick-%d", time.Now().UnixNano()))); err != nil {
		t.Fatal(err)
	}
}

func cursorTime(t *testing.T, e *env) time.Time {
	t.Helper()
	m, _ := filepath.Glob(filepath.Join(e.repo, ".git", "rig-relay", "*", "cursor"))
	if len(m) != 1 {
		t.Fatalf("cursors %v", m)
	}
	fi, err := os.Stat(m[0])
	if err != nil {
		t.Fatal(err)
	}
	return fi.ModTime()
}

// AC1
func TestChangeIdleRelayRunsNoRigAndKeepsItsCursor(t *testing.T) {
	isolate(t)
	e, in := newEnv(t), newIngest(t)
	loggedRig(e)
	e.login(in.srv.URL, patSentinel)
	s := startRelay(t, e.runArgs(in.srv.URL, "--workflow-checks", "--review-heads"))
	log, at := e.readRig("log"), cursorTime(t, e)
	if e.ran("events") != 1 || e.ran("next") != 1 || e.ran("task") != 1 {
		t.Fatalf("first cycle ran %q", log)
	}
	for range 100 {
		s.step(2 * time.Second)
	}
	if got := e.readRig("log"); got != log || !cursorTime(t, e).Equal(at) {
		t.Fatalf("idle ran %q; cursor %v then %v", strings.TrimPrefix(got, log), at, cursorTime(t, e))
	}
	s.step(100 * time.Second) // five minutes since the first
	if e.ran("events") != 2 || e.ran("next") != 2 || e.ran("task") != 2 {
		t.Fatalf("full read ran %q", strings.TrimPrefix(e.readRig("log"), log))
	}
}

// realClone is a repository of the given ref storage behind e, with the real
// rig behind e's wrapper.
func realClone(t *testing.T, e *env, format string) func(dir string, args ...string) {
	t.Helper()
	real, err := exec.LookPath("rig")
	if err != nil {
		t.Fatal(err)
	}
	command := func(name string) func(string, ...string) {
		return func(dir string, args ...string) {
			t.Helper()
			cmd := exec.Command(name, args...)
			cmd.Dir = dir
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("%s %v: %v %s", name, args, err, out)
			}
		}
	}
	git := command("git")
	e.repo = t.TempDir()
	git(e.repo, "init", "-q", "--ref-format="+format)
	for _, args := range [][]string{
		{"config", "user.name", "t"}, {"config", "user.email", "t@example.invalid"},
		{"remote", "add", "origin", "git@github.com:Org/Repo.git"},
		{"commit", "-q", "--allow-empty", "-m", "a"},
	} {
		git(e.repo, args...)
	}
	e.write(e.rig, "#!/bin/sh\nD=\"$(dirname \"$0\")\"\necho \"$1\" >> \"$D/log\"\n"+
		"'"+real+"' \"$@\"; s=$?\n"+
		"if [ -f \"$D/$1.hook\" ]; then mv \"$D/$1.hook\" \"$D/$1.ran\"; . \"$D/$1.ran\"; fi\nexit $s\n", 0o755)
	rig := command(real)
	return func(dir string, args ...string) {
		t.Helper()
		if args[0] == "git" {
			git(dir, args[1:]...)
			return
		}
		rig(dir, args...)
	}
}

// AC2 and AC6: each write is noticed by the next cycle, well inside five minutes.
func TestChangeRealRepositoryWritesAreNoticed(t *testing.T) {
	for _, format := range []string{"files", "reftable"} {
		t.Run(format, func(t *testing.T) {
			isolate(t)
			e, in := newEnv(t), newIngest(t)
			do := realClone(t, e, format)
			do(e.repo, "note", "add", "--kind", "k", "--text", "first")
			e.login(in.srv.URL, patSentinel)
			s := startRelay(t, e.runArgs(in.srv.URL, "--workflow-checks"))

			sent := func(name string, args ...string) {
				t.Helper()
				n := len(in.all())
				do(e.repo, args...)
				s.step(10 * time.Second)
				if len(in.all()) <= n {
					t.Errorf("%s: not sent by the next cycle", name)
				}
			}
			sent("new task", "task", "new", "--title", "x", "--slug", "x")
			sent("note on a task", "note", "add", "x", "--kind", "k", "--text", "1")
			sent("repo note", "note", "add", "--kind", "k", "--text", "2")
			do(e.repo, "git", "pack-refs", "--all")
			s.step(10 * time.Second)
			sent("note after pack-refs", "note", "add", "x", "--kind", "k", "--text", "3")
			sent("a second write in the same second", "note", "add", "x", "--kind", "k", "--text", "4")

			checked := func(name, dir string, args ...string) {
				t.Helper()
				n := e.ran("next")
				do(dir, args...)
				// Past the cost limit of the last check, short of five minutes.
				s.step(time.Minute)
				if e.ran("next") <= n {
					t.Errorf("%s: no check by the next cycle", name)
				}
			}
			checked("branch created", e.repo, "git", "branch", "task/one")
			wt := filepath.Join(t.TempDir(), "wt")
			do(e.repo, "git", "worktree", "add", "-q", wt, "task/one")
			s.step(10 * time.Second)
			checked("commit in a linked worktree", wt, "git", "commit", "-q", "--allow-empty", "-m", "b")
			do(e.repo, "git", "worktree", "remove", "--force", wt)
			checked("branch moved", e.repo, "git", "branch", "-f", "task/one", "HEAD")
			checked("branch deleted", e.repo, "git", "branch", "-D", "task/one")
		})
	}
}

// AC3
func TestChangeWriteDuringAScanIsSentNext(t *testing.T) {
	isolate(t)
	e, in := newEnv(t), newIngest(t)
	do := realClone(t, e, "files")
	do(e.repo, "note", "add", "--kind", "k", "--text", "first")
	e.login(in.srv.URL, patSentinel)
	s := startRelay(t, e.runArgs(in.srv.URL))
	real, _ := exec.LookPath("rig")
	// Runs after rig has read the feed and before the scan ends.
	e.write(filepath.Join(e.rigDir, "events.hook"), "'"+real+"' note add --repo '"+e.repo+"' --kind k --text during >/dev/null\n", 0o644)
	do(e.repo, "note", "add", "--kind", "k", "--text", "before")
	s.step(2 * time.Second)
	if n := len(in.all()); n != 2 {
		t.Fatalf("%d events after the scan with the write", n)
	}
	s.step(2 * time.Second)
	if n := len(in.all()); n != 3 {
		t.Fatalf("%d events after the next cycle", n)
	}
}

// AC4
func TestChangeFailedScanIsRetriedWithNothingChanged(t *testing.T) {
	isolate(t)
	e, in := newEnv(t), newIngest(t)
	loggedRig(e)
	e.login(in.srv.URL, patSentinel)
	s := startRelay(t, e.runArgs(in.srv.URL))
	e.write(filepath.Join(e.rigDir, "events.hook"), "exit 1\n", 0o644)
	e.events("c2", "e4")
	touchRefs(t, e.repo)
	s.step(2 * time.Second)
	if e.cursor() != "c1" || e.ran("events") != 2 {
		t.Fatalf("cursor %q, %d scans", e.cursor(), e.ran("events"))
	}
	s.step(2 * time.Second)
	if e.cursor() != "c2" || e.ran("events") != 3 {
		t.Fatalf("cursor %q, %d scans", e.cursor(), e.ran("events"))
	}
}

// AC4: with no saved cursor every cycle scans, though nothing changed.
func TestChangeRemovedCursorIsScannedAgain(t *testing.T) {
	isolate(t)
	e, in := newEnv(t), newIngest(t)
	loggedRig(e)
	e.login(in.srv.URL, patSentinel)
	s := startRelay(t, e.runArgs(in.srv.URL))
	m, _ := filepath.Glob(filepath.Join(e.repo, ".git", "rig-relay", "*", "cursor"))
	if len(m) != 1 {
		t.Fatalf("cursors %v", m)
	}
	if err := os.Remove(m[0]); err != nil {
		t.Fatal(err)
	}
	s.step(2 * time.Second)
	if e.ran("events") != 2 || e.cursor() != "c1" {
		t.Fatalf("cursor %q, %d scans", e.cursor(), e.ran("events"))
	}
}

// AC4: a retryable send is retried in place; any other ends the process, and
// the next start scans.
func TestChangeFailedSendIsSentAgain(t *testing.T) {
	isolate(t)
	e, in := newEnv(t), newIngest(t)
	loggedRig(e)
	e.login(in.srv.URL, patSentinel)
	status := http.StatusServiceUnavailable
	in.reply = func(n int, w http.ResponseWriter) {
		if status != 0 {
			w.WriteHeader(status)
			status = 0
			return
		}
		in.mu.Lock()
		defer in.mu.Unlock()
		fmt.Fprintf(w, `{"accepted":%d,"duplicates":0,"gaps":[]}`, len(in.reqs[n].ids))
	}
	s := startRelay(t, e.runArgs(in.srv.URL)) // the first Wait is the retry's
	if e.cursor() != "" {
		t.Fatalf("committed %q before the ack", e.cursor())
	}
	s.step(time.Second)
	if e.cursor() != "c1" || in.count() != 2 || e.ran("events") != 1 {
		t.Fatalf("cursor %q, %d posts, %d scans", e.cursor(), in.count(), e.ran("events"))
	}
	s.stop()

	e.events("c2", "e4")
	status = http.StatusUnprocessableEntity
	if code, _, errOut := e.do(context.Background(), "", e.runArgs(in.srv.URL)...); code != 1 || e.cursor() != "c1" {
		t.Fatalf("exit %d, cursor %q: %s", code, e.cursor(), errOut)
	}
	startRelay(t, e.runArgs(in.srv.URL))
	if e.cursor() != "c2" {
		t.Fatalf("cursor %q after the restart", e.cursor())
	}
}

func lastVersion(in *ingest) any {
	in.mu.Lock()
	defer in.mu.Unlock()
	wf, _ := in.reqs[len(in.reqs)-1].source["workflow"].(map[string]any)
	return wf["version"]
}

// lastDefinition is the last posted definition and its version; only posts
// with events carry one.
func lastDefinition(t *testing.T, in *ingest) (any, string) {
	t.Helper()
	in.mu.Lock()
	defer in.mu.Unlock()
	for i := len(in.reqs) - 1; i >= 0; i-- {
		wf, _ := in.reqs[i].source["workflow"].(map[string]any)
		if wf["definition"] == nil {
			continue
		}
		b, err := json.Marshal(wf["definition"])
		if err != nil {
			t.Fatal(err)
		}
		return wf["version"], string(b)
	}
	return nil, ""
}

// AC7
func TestChangeWorkflowVersionIsUsedWithoutARestart(t *testing.T) {
	home := isolate(t)
	e, in := newEnv(t), newIngest(t)
	do := realClone(t, e, "files")
	wf := filepath.Join(t.TempDir(), "wf.json")
	version := func(v int) {
		e.write(wf, fmt.Sprintf(`{"name":"own","version":%d,"initial":"open","states":{"open":{"action":"start"},"done-%d":{"final":true}},"transitions":[{"from":["open"],"to":"done-%d"}]}`, v, v, v), 0o644)
	}
	version(1)
	if err := os.Mkdir(filepath.Join(home, ".rig"), 0o755); err != nil {
		t.Fatal(err)
	}
	e.write(filepath.Join(home, ".rig", "config.json"), fmt.Sprintf(`{"workflow":%q}`, wf), 0o644)
	do(e.repo, "task", "new", "--title", "x", "--slug", "x")
	e.login(in.srv.URL, patSentinel)
	s := startRelay(t, e.runArgs(in.srv.URL, "--workflow-checks"))
	if got := lastVersion(in); got != float64(1) {
		t.Fatalf("version %v", got)
	}
	version(12)
	checks := e.ran("next")
	s.step(time.Minute)
	if e.ran("next") <= checks || lastVersion(in) != float64(12) {
		t.Fatalf("after the change: %d checks, version %v", e.ran("next")-checks, lastVersion(in))
	}
	do(e.repo, "note", "add", "x", "--kind", "k", "--text", "1")
	n := len(in.all())
	s.step(10 * time.Second)
	if len(in.all()) <= n || lastVersion(in) != float64(12) {
		t.Fatalf("event: version %v", lastVersion(in))
	}
	if v, def := lastDefinition(t, in); v != float64(12) || !strings.Contains(def, "done-12") {
		t.Fatalf("event: version %v with definition %s", v, def)
	}

	// The settings file now names a second workflow file, which is then edited.
	wf = filepath.Join(t.TempDir(), "second.json")
	version(3)
	e.write(filepath.Join(home, ".rig", "config.json"), fmt.Sprintf(`{"workflow":%q}`, wf), 0o644)
	s.step(time.Minute)
	if got := lastVersion(in); got != float64(3) {
		t.Fatalf("after the switch: version %v", got)
	}
	version(400)
	s.step(time.Minute)
	if got := lastVersion(in); got != float64(400) {
		t.Fatalf("after the second file's change: version %v", got)
	}
}

func TestStableWorkflowReadOnce(t *testing.T) {
	isolate(t)
	e, in := newEnv(t), newIngest(t)
	loggedRig(e)
	e.write(filepath.Join(e.rigDir, "workflow"), `{"source":{"preset":"basic"},"workflow":{"name":"basic","version":1}}`, 0600)
	e.login(in.srv.URL, patSentinel)
	startRelay(t, e.runArgs(in.srv.URL))
	if got := e.ran("workflow"); got != 1 {
		t.Fatalf("workflow reads %d", got)
	}
}

func TestChangeWorkflowWrittenDuringStartUpIsNotMissed(t *testing.T) {
	isolate(t)
	e, in := newEnv(t), newIngest(t)
	loggedRig(e)
	// The start-up read answers 3; the file says 4 by the time it returns.
	e.write(filepath.Join(e.rigDir, "workflow.hook"),
		"echo '{\"workflow\":{\"name\":\"kit-loop\",\"version\":3}}'\n"+
			"echo '{\"workflow\":{\"name\":\"kit-loop\",\"version\":4}}' > \"$D/workflow\"\nexit 0\n", 0o644)
	e.login(in.srv.URL, patSentinel)
	startRelay(t, e.runArgs(in.srv.URL))
	if got := lastVersion(in); got != float64(4) {
		t.Fatalf("version %v", got)
	}
}

// AC8
func TestChangeRelayRecoversFromAHungScan(t *testing.T) {
	isolate(t)
	setWait(t, &scanIdleLimit, 500*time.Millisecond)
	e, in := newEnv(t), newIngest(t)
	loggedRig(e)
	e.write(filepath.Join(e.rigDir, "events.hook"), "exec sleep 30\n", 0o644)
	e.login(in.srv.URL, patSentinel)
	s := startRelay(t, e.runArgs(in.srv.URL))
	if in.count() != 0 {
		t.Fatal("posted from a hung scan")
	}
	s.step(time.Second)
	if e.cursor() != "c1" {
		t.Fatalf("cursor %q", e.cursor())
	}
	s.stop()
	if !strings.Contains(s.errOut, "printed nothing") {
		t.Fatal(s.errOut)
	}
}

// churn rewrites a ref under refs/rig of each repo until the returned stop, for
// tests that need events to keep coming.
func churn(t *testing.T, repos ...string) (stop func()) {
	t.Helper()
	for _, repo := range repos {
		if err := os.MkdirAll(filepath.Join(repo, ".git", "refs", "rig"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	quit, over := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(over)
		for {
			select {
			case <-quit:
				return
			case <-time.After(100 * time.Millisecond):
			}
			for _, repo := range repos {
				ref := filepath.Join(repo, ".git", "refs", "rig", "tick")
				if err := os.WriteFile(ref+".new", []byte(strings.Repeat("1", 40)+"\n"), 0o644); err != nil {
					t.Error(err)
					return
				}
				if err := os.Rename(ref+".new", ref); err != nil {
					t.Error(err)
					return
				}
			}
		}
	}()
	return func() { close(quit); <-over }
}
