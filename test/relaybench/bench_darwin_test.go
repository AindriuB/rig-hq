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

// Task counts of the 12 repos; the last three also get the busy case's writes.
var taskCounts = []int{5, 8, 10, 15, 20, 30, 40, 50, 60, 80, 120, 180}

// server is a fake rig-hq ingest endpoint.
type server struct {
	mu       sync.Mutex
	posts    int
	events   int
	checks   int
	seen     map[string]time.Time // clone/task -> last check
	oldest   time.Duration        // longest a task went without one
	measured bool
}

func (s *server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Source struct {
			Clone          string
			WorkflowChecks []struct{ Task string }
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
		s.seen[key] = time.Now()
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

// cpu is a live process's CPU in mach time units, its own and that of the
// children it has reaped.
func cpu(t *testing.T, pid int) (own, children uint64) {
	t.Helper()
	// proc_pid_rusage: proc_info(PIDRUSAGE, pid, RUSAGE_INFO_V2). The buffer is
	// a 16-byte uuid, then uint64s.
	var buf [64]uint64
	if _, _, errno := syscall.Syscall6(336, 9, uintptr(pid), 2, 0, uintptr(unsafe.Pointer(&buf[0])), 0); errno != 0 {
		t.Fatalf("rusage of %d: %v", pid, errno)
	}
	return buf[2] + buf[3], buf[12] + buf[13]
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

func TestRelayCPU(t *testing.T) {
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
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
	if got, err := os.UserHomeDir(); err != nil || got != home {
		t.Fatalf("HOME is %q, not the scratch one: %v", got, err)
	}
	wf := filepath.Join(home, ".rig", "bench-workflow.json")
	command(t, root, rig, "init", "--template", "kit-loop", "--out", wf)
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
				ok = run(rig, "task", "new", "--slug", fmt.Sprintf("t%d", k), "--title", "bench")
			}
		}()
	}
	wg.Wait()
	if t.Failed() {
		t.FailNow()
	}
	tasks := 0
	for i, repo := range repos {
		_, ps := command(t, repo, rig, "next", "--json")
		t.Logf("repo%-2d %3d tasks, one rig next %.2f CPU s", i, taskCounts[i], (ps.UserTime() + ps.SystemTime()).Seconds())
		tasks += taskCounts[i]
	}

	hq := &server{seen: map[string]time.Time{}}
	srv := httptest.NewServer(hq)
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
		stop, over := make(chan struct{}), make(chan struct{})
		go func() {
			defer close(over)
			if load != nil {
				load(stop)
			}
		}()
		hq.reset()
		var own, children uint64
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
		elapsed := time.Since(start).Seconds()
		close(stop)
		<-over
		alive()
		posts, events, checks, oldest := hq.report()
		percent := func(u uint64) float64 { return 100 * float64(u) / hz / elapsed }
		total := percent(own + children)
		load1, _ := command(t, root, "sysctl", "-n", "vm.loadavg")
		t.Logf("%s: %.2f%% of one core (relays %.2f%%, children %.2f%%) over %.0f s; %d posts, %d events, %d checks, oldest check %s; load %s",
			name, total, percent(own), percent(children), elapsed, posts, events, checks, oldest.Round(time.Second), strings.TrimSpace(load1))
		if total >= limit {
			t.Errorf("%s: %.2f%% of one core, limit %.0f%%", name, total, limit)
		}
	}

	measure("idle", idleLimit, nil)

	notes := 0
	measure("busy", busyLimit, func(stop <-chan struct{}) {
		busy := repos[len(repos)-3:]
		// 16 writes a minute: 12 events and 4 branch moves.
		tick := time.NewTicker(time.Minute / 16)
		defer tick.Stop()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			case <-tick.C:
			}
			k := rand.IntN(len(busy))
			var cmd *exec.Cmd
			if i%4 == 3 {
				cmd = exec.Command("git", "branch", "-f", "task/bench", []string{"HEAD", "HEAD~1"}[(i/4)%2])
			} else {
				n := taskCounts[len(repos)-3+k]
				cmd = exec.Command(rig, "note", "add", fmt.Sprintf("t%d", rand.IntN(n)), "--kind", "bench", "--text", "bench")
				notes++
			}
			cmd.Dir = busy[k]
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
