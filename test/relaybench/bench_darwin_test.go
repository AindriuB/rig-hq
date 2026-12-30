//go:build relaybench

package relaybench

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
	"unsafe"
)

var window = flag.Duration("window", 10*time.Minute, "length of the idle and of the busy window")

// The limits of one core, in percent.
const (
	idleLimit = 5.0
	busyLimit = 35.0
)

// The 12 repos: most tasks of a repo are finished, as in real ones, and rig
// next costs more with each open task. One repo has many open tasks.
var (
	taskCounts = []int{5, 8, 10, 15, 20, 30, 40, 50, 60, 80, 120, 180}
	openCounts = []int{2, 1, 2, 3, 1, 4, 2, 3, 55, 4, 4, 4}
	// busyRepos get the busy case's writes: one large, one medium and the one
	// with many open tasks.
	busyRepos = []int{8, 9, 11}
)

// server is a fake rig-hq ingest endpoint.
type server struct {
	mu       sync.Mutex
	posts    int
	events   int
	checks   int
	seen     map[string]time.Time // clone/task -> observedAt of its last check
	oldest   time.Duration        // oldest a check got, as HQ ages it
	measured bool
}

func (s *server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Source struct {
			Clone          string
			WorkflowChecks []struct {
				Task       string
				ObservedAt time.Time
			}
		}
		Events []json.RawMessage
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.posts++
	s.events += len(body.Events)
	s.checks += len(body.Source.WorkflowChecks)
	for _, c := range body.Source.WorkflowChecks {
		key := body.Source.Clone + "/" + c.Task
		if at, ok := s.seen[key]; ok && s.measured {
			s.oldest = max(s.oldest, time.Since(at))
		}
		s.seen[key] = c.ObservedAt
	}
	fmt.Fprintf(w, `{"accepted":%d,"duplicates":0,"gaps":[]}`, len(body.Events))
}

func (s *server) reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.posts, s.events, s.checks, s.oldest, s.measured = 0, 0, 0, 0, true
}

func (s *server) report() (posts, events, checks int, oldest time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	oldest = s.oldest
	for _, at := range s.seen {
		oldest = max(oldest, time.Since(at))
	}
	return s.posts, s.events, s.checks, oldest
}

// underLoad calls window while load runs. It stops load and waits for it even if
// window ends in a Fatalf: a load left running writes under the real HOME.
func underLoad(load func(stop <-chan struct{}), window func()) {
	stop, over := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(over)
		if load != nil {
			load(stop)
		}
	}()
	defer func() {
		close(stop)
		<-over
	}()
	window()
}

// cpu is a live process's CPU in mach time units, its own and that of the
// children it has reaped.
func cpu(t *testing.T, pid int) (own, children uint64) {
	t.Helper()
	buf := rusage(t, pid)
	return buf[2] + buf[3], buf[12] + buf[13]
}

func rusage(t *testing.T, pid int) (buf [64]uint64) {
	t.Helper()
	// proc_pid_rusage: proc_info(PIDRUSAGE, pid, RUSAGE_INFO_V2). The buffer is
	// a 16-byte uuid, then uint64s.
	if _, _, errno := syscall.Syscall6(336, 9, uintptr(pid), 2, 0, uintptr(unsafe.Pointer(&buf[0])), 0); errno != 0 {
		t.Fatalf("rusage of %d: %v", pid, errno)
	}
	return buf
}

func command(t *testing.T, dir, name string, args ...string) (string, *os.ProcessState) {
	t.Helper()
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	if err := cmd.Run(); err != nil {
		t.Fatalf("%s %v: %v %s%s", name, args, err, out.String(), errOut.String())
	}
	return out.String(), cmd.ProcessState
}

// allowDropping lets the workflow finish a task without passing its gates.
func allowDropping(t *testing.T, path string) {
	t.Helper()
	var wf map[string]any
	b, err := os.ReadFile(path)
	if err == nil {
		err = json.Unmarshal(b, &wf)
	}
	if err != nil {
		t.Fatal(err)
	}
	wf["states"].(map[string]any)["dropped"] = map[string]any{"final": true, "drop": true}
	wf["transitions"] = append(wf["transitions"].([]any), map[string]any{"from": "*", "to": "dropped", "takes": "reason"})
	if b, err = json.Marshal(wf); err == nil {
		err = os.WriteFile(path, b, 0o600)
	}
	if err != nil {
		t.Fatal(err)
	}
}

// bench is the 12 repos, the fake server and the relay's login, under a scratch
// HOME.
type bench struct {
	root, bin, rig, url string
	hz                  float64
	repos               []string
	tasks               int // those rig next lists
	hq                  *server
	common              []string // the relay flags of the login
}

// newBench sets the bench up with gitConfig as git's global config. wrap, if not
// nil, sees each request before the fake server.
func newBench(t *testing.T, gitConfig string, wrap func(http.Handler) http.Handler) *bench {
	t.Helper()
	rig, err := exec.LookPath("rig")
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	bin := filepath.Join(root, "rig-relay")
	command(t, "../..", "go", "build", "-o", bin, "./cmd/rig-relay") // with the real HOME's caches
	out, _ := command(t, root, "sysctl", "-n", "hw.tbfrequency")
	hz, err := strconv.ParseFloat(strings.TrimSpace(out), 64)
	if err != nil {
		t.Fatal(err)
	}

	home := filepath.Join(root, "home")
	if err := os.MkdirAll(filepath.Join(home, ".rig"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("GIT_CONFIG_GLOBAL", gitConfig)
	t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
	if got, err := os.UserHomeDir(); err != nil || got != home {
		t.Fatalf("HOME is %q, not the scratch one: %v", got, err)
	}
	wf := filepath.Join(home, ".rig", "bench-workflow.json")
	command(t, root, rig, "init", "--template", "kit-loop", "--out", wf)
	allowDropping(t, wf)
	if err := os.WriteFile(filepath.Join(home, ".rig", "config.json"), []byte(fmt.Sprintf(`{"workflow":%q}`, wf)), 0o600); err != nil {
		t.Fatal(err)
	}

	repos := make([]string, len(taskCounts))
	var wg sync.WaitGroup
	for i := range repos {
		repos[i] = filepath.Join(root, fmt.Sprintf("repo%d", i))
		if err := os.Mkdir(repos[i], 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for i, repo := range repos {
		wg.Add(1)
		go func() {
			defer wg.Done()
			run := func(name string, args ...string) bool {
				cmd := exec.Command(name, args...)
				cmd.Dir = repo
				out, err := cmd.CombinedOutput()
				if err != nil {
					t.Errorf("%s %v: %v %s", name, args, err, out)
				}
				return err == nil
			}
			ok := run("git", "init", "-q") &&
				run("git", "config", "user.name", "bench") &&
				run("git", "config", "user.email", "bench@example.invalid") &&
				run("git", "remote", "add", "origin", fmt.Sprintf("git@example.invalid:bench/r%d.git", i)) &&
				run("git", "commit", "-q", "--allow-empty", "-m", "a") &&
				run("git", "commit", "-q", "--allow-empty", "-m", "b")
			for k := 0; ok && k < taskCounts[i]; k++ {
				slug := fmt.Sprintf("t%d", k)
				ok = run(rig, "task", "new", "--slug", slug, "--title", "bench")
				if ok && k >= openCounts[i] {
					ok = run(rig, "task", "move", slug, "dropped", "--reason", "bench")
				}
			}
		}()
	}
	wg.Wait()
	if t.Failed() {
		t.FailNow()
	}
	tasks := 0
	for i, repo := range repos {
		out, ps := command(t, repo, rig, "next", "--json")
		var next struct{ Items []json.RawMessage }
		if err := json.Unmarshal([]byte(out), &next); err != nil {
			t.Fatal(err)
		}
		t.Logf("repo%-2d %3d tasks, %2d checked, one rig next %.2f CPU s", i, taskCounts[i], len(next.Items), (ps.UserTime() + ps.SystemTime()).Seconds())
		tasks += len(next.Items)
	}

	hq := &server{seen: map[string]time.Time{}}
	var handler http.Handler = hq
	if wrap != nil {
		handler = wrap(hq)
	}
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	conf := filepath.Join(root, "relay")
	if err := os.Mkdir(conf, 0o700); err != nil {
		t.Fatal(err)
	}
	common := []string{"--server", srv.URL, "--config", filepath.Join(conf, "config.json"), "--store", "file", "--store-file", filepath.Join(conf, "cred.json")}
	login := exec.Command(bin, append([]string{"login", "--token"}, common...)...)
	login.Stdin = strings.NewReader("bench-token\n")
	if out, err := login.CombinedOutput(); err != nil {
		t.Fatalf("login: %v %s", err, out)
	}
	return &bench{root: root, bin: bin, rig: rig, url: srv.URL, hz: hz, repos: repos, tasks: tasks, hq: hq, common: common}
}

func TestRelayCPU(t *testing.T) {
	b := newBench(t, os.DevNull, nil)
	root, bin, rig, hz, repos, tasks, hq, common := b.root, b.bin, b.rig, b.hz, b.repos, b.tasks, b.hq, b.common
	var err error

	logs := make([]*os.File, len(repos))
	relays := make([]*exec.Cmd, len(repos))
	exited := make(chan string, len(repos))
	for i, repo := range repos {
		logs[i], err = os.Create(filepath.Join(root, fmt.Sprintf("relay%d.log", i)))
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(bin, append([]string{"run", "--repo", repo, "--rig", rig, "--environment", "bench", "--workflow-checks"}, common...)...)
		cmd.Stdout, cmd.Stderr = logs[i], logs[i]
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		relays[i] = cmd
		done := make(chan struct{})
		go func() { _ = cmd.Wait(); close(done); exited <- repo }()
		t.Cleanup(func() {
			_ = cmd.Process.Signal(syscall.SIGTERM)
			select {
			case <-done:
			case <-time.After(20 * time.Second):
				_ = cmd.Process.Kill()
				<-done
			}
		})
	}
	alive := func() {
		t.Helper()
		select {
		case repo := <-exited:
			b, _ := os.ReadFile(logs[0].Name())
			t.Fatalf("the relay of %s exited; relay0 log: %s", repo, b)
		default:
		}
	}

	// Start-up is not measured: wait for every task's check, then settle.
	for deadline := time.Now().Add(5 * time.Minute); ; time.Sleep(time.Second) {
		alive()
		hq.mu.Lock()
		n := len(hq.seen)
		hq.mu.Unlock()
		if n >= tasks {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("checks for %d of %d tasks", n, tasks)
		}
	}
	time.Sleep(30 * time.Second)

	measure := func(name string, limit float64, load func(stop <-chan struct{})) {
		var own, children uint64
		var elapsed float64
		underLoad(load, func() {
			hq.reset()
			for _, r := range relays {
				o, c := cpu(t, r.Process.Pid)
				own, children = own-o, children-c
			}
			start := time.Now()
			time.Sleep(*window)
			for _, r := range relays {
				o, c := cpu(t, r.Process.Pid)
				own, children = own+o, children+c
			}
			elapsed = time.Since(start).Seconds()
		})
		alive()
		posts, events, checks, oldest := hq.report()
		percent := func(u uint64) float64 { return 100 * float64(u) / hz / elapsed }
		total := percent(own + children)
		load1, _ := command(t, root, "sysctl", "-n", "vm.loadavg")
		t.Logf("%s: %.2f%% of one core (relays %.2f%%, children %.2f%%) over %.0f s; %d posts, %d events, %d checks, oldest check %s; load %s",
			name, total, percent(own), percent(children), elapsed, posts, events, checks, oldest.Round(time.Second), strings.TrimSpace(load1))
		warnings := 0
		for _, f := range logs {
			b, _ := os.ReadFile(f.Name())
			warnings += strings.Count(string(b), "level=WARN") + strings.Count(string(b), "level=ERROR")
		}
		t.Logf("%s: %d relay warnings and errors so far", name, warnings)
		if total >= limit {
			t.Errorf("%s: %.2f%% of one core, limit %.0f%%", name, total, limit)
		}
	}

	measure("idle", idleLimit, nil)

	notes := 0
	measure("busy", busyLimit, func(stop <-chan struct{}) {
		// 16 writes a minute: 12 events and 4 branch moves.
		tick := time.NewTicker(time.Minute / 16)
		defer tick.Stop()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			case <-tick.C:
			}
			k := busyRepos[rand.IntN(len(busyRepos))]
			var cmd *exec.Cmd
			if i%4 == 3 {
				cmd = exec.Command("git", "branch", "-f", "task/bench", []string{"HEAD", "HEAD~1"}[(i/4)%2])
			} else {
				cmd = exec.Command(rig, "note", "add", fmt.Sprintf("t%d", rand.IntN(openCounts[k])), "--kind", "bench", "--text", "bench")
				notes++
			}
			cmd.Dir = repos[k]
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Errorf("%v: %v %s", cmd.Args, err, out)
				return
			}
		}
	})
	// The figures mean nothing if the writes did not arrive.
	time.Sleep(10 * time.Second)
	if _, events, _, _ := hq.report(); notes == 0 || events < notes {
		t.Errorf("%d events arrived of %d written", events, notes)
	}
}
