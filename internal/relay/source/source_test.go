package source

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/AindriuB/rig-hq/internal/repokey"
	"github.com/AindriuB/rig-hq/internal/workflowdef"
)

// fakeRig writes a script that records argv to args.txt, prints out.txt to
// stdout, prints err.txt to stderr and exits with the given code.
func fakeRig(t *testing.T, stdout, stderr string, code int) (bin, argsFile string) {
	t.Helper()
	d := t.TempDir()
	must(t, os.WriteFile(filepath.Join(d, "out.txt"), []byte(stdout), 0o644))
	must(t, os.WriteFile(filepath.Join(d, "err.txt"), []byte(stderr), 0o644))
	argsFile = filepath.Join(d, "args.txt")
	script := "#!/bin/sh\nfor a in \"$@\"; do printf '%s\\n' \"$a\"; done > '" + argsFile + "'\n" +
		"cat '" + d + "/err.txt' >&2\ncat '" + d + "/out.txt'\nexit " + string(rune('0'+code)) + "\n"
	bin = filepath.Join(d, "rig")
	must(t, os.WriteFile(bin, []byte(script), 0o755))
	return bin, argsFile
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func collect(r Runner, from bool) ([]Item, error) {
	var got []Item
	err := r.Scan(context.Background(), "/c/cur", from, func(i Item) error { got = append(got, i); return nil })
	return got, err
}

func TestScanVerbatimAndOrder(t *testing.T) {
	ev := `{"id":"e1","note":"<&> é","n":{"a":[1, 2],"b":null}}`
	out := `{"format":1,"event":` + ev + `,"task":{"id":"t-1","x":2}}` + "\n" +
		`{"format":1,"event":{"id":"e2"},"task":null}` + "\n"
	bin, _ := fakeRig(t, out, "", 0)
	got, err := collect(Runner{Bin: bin, Repo: "/r"}, false)
	must(t, err)
	if len(got) != 2 || got[0].Task != "t-1" || got[0].EventID != "e1" || string(got[0].Event) != ev ||
		got[1].Task != "" || got[1].EventID != "e2" {
		t.Fatalf("got %+v", got)
	}
}

func TestScanBigLine(t *testing.T) {
	big := strings.Repeat("x", 4<<20)
	out := `{"format":1,"event":{"id":"e","p":"` + big + `"},"task":null}` + "\n"
	bin, _ := fakeRig(t, out, "", 0)
	got, err := collect(Runner{Bin: bin, Repo: "/r"}, false)
	must(t, err)
	if len(got) != 1 || len(got[0].Event) < 4<<20 {
		t.Fatalf("got %d items", len(got))
	}
}

func TestScanBadLines(t *testing.T) {
	good := `{"format":1,"event":{"id":"a"},"task":null}` + "\n"
	cases := map[string]struct {
		line    string
		format  bool
		wantStr string
	}{
		"format 2":   {`{"format":2,"event":{"id":"b"}}`, true, ""},
		"no format":  {`{"event":{"id":"b"}}`, true, ""},
		"not object": {`[1]`, false, "line 2"},
		"no event":   {`{"format":1}`, false, "line 2"},
		"event str":  {`{"format":1,"event":"x"}`, false, "line 2"},
		"garbage":    {`nope`, false, "line 2"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			bin, _ := fakeRig(t, good+c.line+"\n"+good, "", 0)
			got, err := collect(Runner{Bin: bin, Repo: "/r"}, false)
			if err == nil || len(got) != 1 {
				t.Fatalf("err=%v items=%d", err, len(got))
			}
			if c.format && !errors.Is(err, ErrFormat) {
				t.Fatalf("want ErrFormat: %v", err)
			}
			if c.wantStr != "" && !strings.Contains(err.Error(), c.wantStr) {
				t.Fatalf("want %q in %v", c.wantStr, err)
			}
		})
	}
}

func TestScanFnError(t *testing.T) {
	line := `{"format":1,"event":{"id":"a"},"task":null}` + "\n"
	bin, _ := fakeRig(t, line+line, "", 0)
	boom := errors.New("boom")
	n := 0
	err := Runner{Bin: bin, Repo: "/r"}.Scan(context.Background(), "c", false, func(Item) error { n++; return boom })
	if !errors.Is(err, boom) || n != 1 {
		t.Fatalf("err=%v n=%d", err, n)
	}
}

// lingeringRig prints stdout and then keeps running (exec sleep), so Scan
// only returns promptly if it kills the process.
func lingeringRig(t *testing.T, stdout string) string {
	t.Helper()
	d := t.TempDir()
	must(t, os.WriteFile(filepath.Join(d, "out.txt"), []byte(stdout), 0o644))
	bin := filepath.Join(d, "rig")
	must(t, os.WriteFile(bin, []byte("#!/bin/sh\ncat '"+d+"/out.txt'\nexec sleep 5\n"), 0o755))
	return bin
}

func TestScanKillsRigOnBadLine(t *testing.T) {
	bin := lingeringRig(t, "nope\n")
	start := time.Now()
	_, err := collect(Runner{Bin: bin, Repo: "/r"}, false)
	if err == nil || time.Since(start) > 2*time.Second {
		t.Fatalf("err=%v after %v", err, time.Since(start))
	}
}

func TestScanKillsRigOnFnError(t *testing.T) {
	bin := lingeringRig(t, `{"format":1,"event":{"id":"a"},"task":null}`+"\n")
	boom := errors.New("boom")
	start := time.Now()
	err := Runner{Bin: bin, Repo: "/r"}.Scan(context.Background(), "c", false, func(Item) error { return boom })
	if !errors.Is(err, boom) || time.Since(start) > 2*time.Second {
		t.Fatalf("err=%v after %v", err, time.Since(start))
	}
}

// A wrapper that runs the real rig without exec leaves a grandchild holding
// the pipes after the wrapper is killed; Scan must still return promptly.
func TestScanFnErrorNonExecWrapper(t *testing.T) {
	d := t.TempDir()
	bin := filepath.Join(d, "rig")
	script := "#!/bin/sh\nyes '{\"format\":1,\"event\":{\"id\":\"a\"},\"task\":null}' | head -n 5000\nsleep 5\ntrue\n"
	must(t, os.WriteFile(bin, []byte(script), 0o755))
	boom := errors.New("boom")
	start := time.Now()
	err := Runner{Bin: bin, Repo: "/r"}.Scan(context.Background(), "c", false, func(Item) error { return boom })
	if !errors.Is(err, boom) || time.Since(start) > 3*time.Second {
		t.Fatalf("err=%v after %v", err, time.Since(start))
	}
}

type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) { s.mu.Lock(); defer s.mu.Unlock(); return s.b.Write(p) }

func TestScanNonZeroExit(t *testing.T) {
	stderr := "rig events: t-1 held: waiting\nrig events: fatal thing\n"
	bin, _ := fakeRig(t, "", stderr, 3)
	var sb syncBuf
	_, err := collect(Runner{Bin: bin, Repo: "/r", Stderr: &sb}, false)
	if err == nil || !strings.Contains(err.Error(), "fatal thing") {
		t.Fatalf("err=%v", err)
	}
	if sb.b.String() != stderr {
		t.Fatalf("stderr copy %q", sb.b.String())
	}
}

func TestScanArgv(t *testing.T) {
	for _, from := range []bool{false, true} {
		bin, af := fakeRig(t, "", "", 0)
		_, err := collect(Runner{Bin: bin, Repo: "/r"}, from)
		must(t, err)
		b, _ := os.ReadFile(af)
		want := "events\n--json\n--cursor-file\n/c/cur\n--repo\n/r\n"
		if from {
			want += "--from-start\n"
		}
		if string(b) != want {
			t.Fatalf("from=%v argv %q", from, b)
		}
	}
}

func TestWorkflow(t *testing.T) {
	ok := `{"source":"x","workflow":{"name":"kit-loop","version":2,"states":[]}}`
	bin, af := fakeRig(t, ok, "", 0)
	n, v, def, reason, err := Runner{Bin: bin, Repo: "/r"}.Workflow(context.Background())
	must(t, err)
	if n != "kit-loop" || v != 2 || def != nil || reason == "" {
		t.Fatalf("%s %d %s %q", n, v, def, reason)
	}
	b, _ := os.ReadFile(af)
	if string(b) != "workflow\nshow\n--json\n--repo\n/r\n" {
		t.Fatalf("argv %q", b)
	}
	for _, bad := range []string{`{"workflow":{"name":"","version":1}}`, `{"workflow":{"name":"a","version":0}}`, `{}`, `x`} {
		t.Run(bad, func(t *testing.T) {
			bin, _ := fakeRig(t, bad, "", 0)
			if _, _, _, _, err := (Runner{Bin: bin, Repo: "/r"}).Workflow(context.Background()); err == nil {
				t.Errorf("%s: want error", bad)
			}
		})
	}
}

func TestWorkflowDefinitionKitLoop(t *testing.T) {
	raw, err := os.ReadFile("testdata/kit-loop.json")
	must(t, err)
	bin, _ := fakeRig(t, string(raw), "", 0)
	n, v, def, reason, err := Runner{Bin: bin, Repo: "/r"}.Workflow(context.Background())
	must(t, err)
	if n != "kit-loop" || v != 1 || reason != "" {
		t.Fatalf("%s %d %q", n, v, reason)
	}
	d, err := workflowdef.Parse(def)
	must(t, err)
	star := 0
	for _, tr := range d.Transitions {
		if len(tr.From) == 1 && tr.From[0] == "*" && tr.To == "stopped" {
			star++
		}
	}
	if d.Initial != "planned" || len(d.Transitions) != 14 || star != 1 || strings.Join(d.Final, ",") != "merged" {
		t.Fatalf("definition %s", def)
	}
}

func TestWorkflowUnusableDefinition(t *testing.T) {
	many := strings.Repeat(`{"from":["a"],"to":"b"},`, 256) + `{"from":["a"],"to":"b"}`
	for name, out := range map[string]string{
		"no initial":  `{"workflow":{"name":"w","version":1,"transitions":[],"states":{}}}`,
		"states list": `{"workflow":{"name":"w","version":1,"initial":"a","states":[],"transitions":[]}}`,
		"to star":     `{"workflow":{"name":"w","version":1,"initial":"a","states":{},"transitions":[{"from":["a"],"to":"*"}]}}`,
		"257":         `{"workflow":{"name":"w","version":1,"initial":"a","states":{},"transitions":[` + many + `]}}`,
	} {
		t.Run(name, func(t *testing.T) {
			bin, _ := fakeRig(t, out, "", 0)
			n, v, def, reason, err := Runner{Bin: bin, Repo: "/r"}.Workflow(context.Background())
			if err != nil || n != "w" || v != 1 || def != nil || reason == "" {
				t.Fatalf("%q %d %s %q %v", n, v, def, reason, err)
			}
		})
	}
}

func TestRepoKeyTable(t *testing.T) {
	ok := map[string]string{
		"git@github.com:acme/rig.git":               "github.com/acme/rig",
		"github.com:acme/rig.git":                   "github.com/acme/rig",
		"https://github.com/acme/rig":               "github.com/acme/rig",
		"https://user@GitHub.com/acme/rig.git/":     "github.com/acme/rig",
		"https://github.com:443/acme/rig":           "github.com/acme/rig",
		"ssh://git@github.com:22/acme/rig":          "github.com/acme/rig",
		"git://github.com/acme/rig.git":             "github.com/acme/rig",
		" https://github.com/acme/rig\n":            "github.com/acme/rig",
		"git@gitlab.example.com:group/sub/name.git": "gitlab.example.com/group/sub/name",
	}
	for in, want := range ok {
		got, err := RepoKey(in)
		if err != nil || got != want {
			t.Errorf("RepoKey(%q)=%q,%v", in, got, err)
			continue
		}
		if err := repokey.Valid(got); err != nil {
			t.Errorf("%q not valid: %v", got, err)
		}
	}
	for _, in := range []string{"", "/srv/git/rig.git", `C:\repos\rig`, "file:///srv/git/rig.git", "https://github.com/", "git@github.com:"} {
		if got, err := RepoKey(in); err == nil {
			t.Errorf("RepoKey(%q)=%q want error", in, got)
		}
	}
}

func git(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@t"}, args...)...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v %s", args, err, out)
	}
}

func TestRunnerRepoKeyAndCommonDir(t *testing.T) {
	d := t.TempDir()
	main := filepath.Join(d, "main")
	must(t, os.Mkdir(main, 0o755))
	git(t, main, "init", "-q")
	git(t, main, "commit", "-q", "--allow-empty", "-m", "x")
	ctx := context.Background()
	if _, err := (Runner{Repo: main}).RepoKey(ctx); err == nil || !strings.Contains(err.Error(), "origin") {
		t.Fatalf("no origin: %v", err)
	}
	git(t, main, "remote", "add", "origin", "git@GitHub.com:acme/rig.git")
	k, err := Runner{Repo: main}.RepoKey(ctx)
	if err != nil || k != "github.com/acme/rig" {
		t.Fatalf("%q %v", k, err)
	}
	wt := filepath.Join(d, "wt")
	git(t, main, "worktree", "add", "-q", "-b", "b", wt)
	a, err := Runner{Repo: main}.CommonDir(ctx)
	must(t, err)
	b, err := Runner{Repo: wt}.CommonDir(ctx)
	must(t, err)
	if !filepath.IsAbs(a) || a != b {
		t.Fatalf("%q vs %q", a, b)
	}
}

// A child that outlives the killed wrapper holds stderr open; Scan must return
// within the WaitDelay once ctx is cancelled.
func TestScanCancelWithStrayChild(t *testing.T) {
	d := t.TempDir()
	bin := filepath.Join(d, "rig")
	must(t, os.WriteFile(bin, []byte("#!/bin/sh\nsleep 10\ntrue\n"), 0o755))
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(200 * time.Millisecond); cancel() }()
	start := time.Now()
	err := Runner{Bin: bin, Repo: "/r"}.Scan(ctx, "c", false, func(Item) error { return nil })
	if !errors.Is(err, context.Canceled) || time.Since(start) > 3*time.Second {
		t.Fatalf("err=%v after %v", err, time.Since(start))
	}
}

// A clean exit whose background child keeps stderr open hits ErrWaitDelay and
// is still a success.
func TestScanSuccessWithStrayChildIsNotAnError(t *testing.T) {
	d := t.TempDir()
	bin := filepath.Join(d, "rig")
	must(t, os.WriteFile(bin, []byte("#!/bin/sh\nsleep 10 >/dev/null &\nexit 0\n"), 0o755))
	start := time.Now()
	err := Runner{Bin: bin, Repo: "/r"}.Scan(context.Background(), "c", false, func(Item) error { return nil })
	if err != nil || time.Since(start) > 4*time.Second {
		t.Fatalf("err=%v after %v", err, time.Since(start))
	}
}

func TestWorkflowDropsPseudoStates(t *testing.T) {
	raw, err := os.ReadFile("testdata/basic.json")
	must(t, err)
	bin, _ := fakeRig(t, string(raw), "", 0)
	n, v, def, reason, err := Runner{Bin: bin, Repo: "/r"}.Workflow(context.Background())
	must(t, err)
	if n != "basic" || v != 1 || reason != "" || strings.Contains(string(def), "$") {
		t.Fatalf("%s %d %q %s", n, v, reason, def)
	}
	d, err := workflowdef.Parse(def)
	must(t, err)
	var got []string
	for _, tr := range d.Transitions {
		got = append(got, strings.Join(tr.From, "+")+">"+tr.To)
	}
	// Encode canonicalises the rule order, so compare the set.
	sort.Strings(got)
	if d.Initial != "open" || strings.Join(d.Final, ",") != "done" ||
		strings.Join(got, " ") != "*>stopped active>done open>active stopped>open" {
		t.Fatalf("definition %s", def)
	}
}

func TestWorkflowPseudoInitial(t *testing.T) {
	out := `{"workflow":{"name":"w","version":3,"initial":"$previous","states":{},"transitions":[]}}`
	bin, _ := fakeRig(t, out, "", 0)
	n, v, def, reason, err := Runner{Bin: bin, Repo: "/r"}.Workflow(context.Background())
	if err != nil || n != "w" || v != 3 || def != nil || reason == "" {
		t.Fatalf("%q %d %s %q %v", n, v, def, reason, err)
	}
}

func TestWorkflowDropsPseudoFinalState(t *testing.T) {
	out := `{"workflow":{"name":"w","version":1,"initial":"a","states":{"a":{"final":false},"$x":{"final":true}},"transitions":[{"from":["a"],"to":"a"}]}}`
	bin, _ := fakeRig(t, out, "", 0)
	_, _, def, reason, err := Runner{Bin: bin, Repo: "/r"}.Workflow(context.Background())
	must(t, err)
	if reason != "" || strings.Contains(string(def), "$") || !strings.Contains(string(def), `"final":[]`) {
		t.Fatalf("%q %s", reason, def)
	}
}

func TestResolveRemote(t *testing.T) {
	repo := t.TempDir()
	git(t, repo, "init", "-q")
	ctx := context.Background()
	if _, err := ResolveRemote(ctx, repo, ""); !errors.Is(err, ErrNoRemote) || !strings.Contains(err.Error(), "--remote") {
		t.Fatalf("none: %v", err)
	}
	git(t, repo, "remote", "add", "a", "git@h.com:x/a.git")
	if got, err := ResolveRemote(ctx, repo, ""); err != nil || got != "a" {
		t.Fatalf("sole remote: %q %v", got, err)
	}
	if _, err := ResolveRemote(ctx, repo, "gone"); err == nil {
		t.Fatal("replaced a saved remote")
	}
	git(t, repo, "remote", "add", "b", "git@h.com:x/b.git")
	if _, err := ResolveRemote(ctx, repo, ""); !errors.Is(err, ErrAmbiguousRemote) || !strings.Contains(err.Error(), "--remote") {
		t.Fatalf("ambiguous: %v", err)
	}
	if got, err := ResolveRemote(ctx, repo, "b"); err != nil || got != "b" {
		t.Fatalf("explicit: %q %v", got, err)
	}
	if _, err := ResolveRemote(ctx, repo, "nope"); err == nil || !strings.Contains(err.Error(), `"nope"`) {
		t.Fatalf("unknown explicit: %v", err)
	}
	git(t, repo, "remote", "add", "origin", "git@h.com:x/o.git")
	if got, err := ResolveRemote(ctx, repo, ""); err != nil || got != "origin" {
		t.Fatalf("origin: %q %v", got, err)
	}
	if k, err := (Runner{Repo: repo, Remote: "a"}).RepoKey(ctx); err != nil || k != "h.com/x/a" {
		t.Fatalf("Remote a: %q %v", k, err)
	}
}
