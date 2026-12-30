//go:build relaybench

package relaybench

import (
	"bytes"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/AindriuB/rig-hq/internal/relay/machine"
	"github.com/AindriuB/rig-hq/internal/relay/relayconf"
)

// The limits of the one process: CPU of one core in percent, own and children.
const (
	oneIdleLimit = 2.0
	oneBusyLimit = 10.0
	eventLimit   = 5 * time.Second  // an event may take this long, no longer
	checkLimit   = 90 * time.Second // no check may get this old
	// eventWait is how long after the last write an event counts as lost.
	eventWait = 30 * time.Second
	// backgroundPriority is the highest ps priority of a process under
	// taskpolicy -b.
	backgroundPriority = 4
)

// oneRun is what a run of the one process gave.
type oneRun struct {
	idle, busy      float64 // percent of one core
	written, lost   int     // events
	slowest, oldest time.Duration
	problems        []string
}

func (r oneRun) cpuMisses() (misses []string) {
	if r.idle >= oneIdleLimit {
		misses = append(misses, fmt.Sprintf("idle: %.2f%% of one core, limit under %.0f%%", r.idle, oneIdleLimit))
	}
	if r.busy >= oneBusyLimit {
		misses = append(misses, fmt.Sprintf("busy: %.2f%% of one core, limit under %.0f%%", r.busy, oneBusyLimit))
	}
	return misses
}

// deliveryMisses is everything that fails the run but the CPU.
func (r oneRun) deliveryMisses() (misses []string) {
	if r.written == 0 {
		misses = append(misses, "no event was written")
	}
	if r.lost > 0 {
		misses = append(misses, fmt.Sprintf("%d of %d events lost", r.lost, r.written))
	}
	if r.slowest > eventLimit {
		misses = append(misses, fmt.Sprintf("an event took %s, limit %s", r.slowest, eventLimit))
	}
	if r.oldest >= checkLimit {
		misses = append(misses, fmt.Sprintf("a check got %s old, limit under %s", r.oldest, checkLimit))
	}
	return append(misses, r.problems...)
}

var eventMarker = regexp.MustCompile(`bench-event-[0-9]+`)

// arrivals notes when the server first got each event the busy case wrote.
type arrivals struct {
	mu sync.Mutex
	at map[string]time.Time
}

func (a *arrivals) wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		now := time.Now()
		a.mu.Lock()
		for _, m := range eventMarker.FindAll(body, -1) {
			if _, ok := a.at[string(m)]; !ok {
				a.at[string(m)] = now
			}
		}
		a.mu.Unlock()
		r.Body = io.NopCloser(bytes.NewReader(body))
		next.ServeHTTP(w, r)
	})
}

// take gives, for the events written, how many have not arrived and the slowest
// of the others.
func (a *arrivals) take(written map[string]time.Time) (lost int, slowest time.Duration) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for marker, from := range written {
		if at, ok := a.at[marker]; ok {
			slowest = max(slowest, at.Sub(from))
		} else {
			lost++
		}
	}
	return lost, slowest
}

// allowRepos gives each repo the rule and the record serve needs: a repo in a
// temporary folder is sent only with a record.
func allowRepos(t *testing.T, b *bench) {
	t.Helper()
	server, err := relayconf.NormaliseServer(b.url)
	if err != nil {
		t.Fatal(err)
	}
	var records []machine.Repo
	for i, repo := range b.repos {
		out, _ := command(t, repo, "git", "rev-parse", "--path-format=absolute", "--git-common-dir")
		common := strings.TrimSpace(out)
		records = append(records, machine.Repo{
			CommonDir: common, Repo: fmt.Sprintf("example.invalid/bench/r%d", i), Server: server, On: true,
			Path: filepath.Dir(common), Team: "bench", Account: server, Environment: "bench", Move: "moved",
		})
	}
	path := filepath.Join(b.root, "relay", "machine.json")
	err = machine.Update(path, func(f *machine.File) error {
		if _, ok := f.Stores[server]; !ok {
			return fmt.Errorf("the login recorded no store for %s", server)
		}
		f.Repos = records
		return f.Allow("example.invalid/bench/*", server, "bench")
	})
	if err != nil {
		t.Fatal(err)
	}
}

// proc is one child in one ps sample.
type proc struct {
	pid, pri int
	name     string
}

// priorityWatch collects samples of the children of a process. ps shows a child
// under taskpolicy -b above the low priority in single samples (about 2%), while
// it starts or ends, so one sample proves nothing. Children at normal priority
// that are too short to be seen twice are above it in most samples (about 90%).
// Names do not tell them apart: ps gives both in parentheses.
type priorityWatch struct {
	seen, above, highest int
	last                 map[int]bool // above it in the sample before
	held                 bool         // a child was above it two samples in a row
	high                 []string     // each child seen above it, once
}

func (w *priorityWatch) add(children []proc) {
	now := map[int]bool{}
	for _, c := range children {
		w.seen++
		w.highest = max(w.highest, c.pri)
		if c.pri <= backgroundPriority {
			continue
		}
		w.above++
		now[c.pid] = true
		w.held = w.held || w.last[c.pid]
		if !w.last[c.pid] {
			w.high = append(w.high, fmt.Sprintf("child %d %s at %d", c.pid, c.name, c.pri))
		}
	}
	w.last = now
}

func (w *priorityWatch) low() bool { return w.seen > 0 && !w.held && 2*w.above <= w.seen }

// processes reads the priority and command of pid and of its children.
func processes(t *testing.T, pid int) (own int, command string, children []proc) {
	t.Helper()
	out, err := exec.Command("ps", "-axo", "pid=,ppid=,pri=,comm=").Output()
	if err != nil {
		t.Fatalf("ps: %v", err)
	}
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) < 4 {
			continue
		}
		id, _ := strconv.Atoi(f[0])
		parent, _ := strconv.Atoi(f[1])
		pri, _ := strconv.Atoi(f[2])
		switch {
		case id == pid:
			own, command = pri, strings.Join(f[3:], " ")
		case parent == pid:
			children = append(children, proc{id, pri, strings.Join(f[3:], " ")})
		}
	}
	return own, command, children
}

// TestOneProcessCPU measures one rig-relay serve at low priority for the 12
// repos. A missed CPU limit fails only cpu_limits.
func TestOneProcessCPU(t *testing.T) {
	// An ordinary file that nothing writes to: the time of /dev/null moves, and
	// each move makes serve read its repos again.
	gitConfig := filepath.Join(t.TempDir(), "gitconfig")
	if err := os.WriteFile(gitConfig, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	configBefore, err := os.Stat(gitConfig)
	if err != nil {
		t.Fatal(err)
	}
	got := &arrivals{at: map[string]time.Time{}}
	b := newBench(t, gitConfig, got.wrap)
	allowRepos(t, b)

	// A held repo shows a desktop notice: not from this run.
	fake := filepath.Join(b.root, "fake")
	if err := os.Mkdir(fake, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fake, "osascript"), []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	log, err := os.Create(filepath.Join(b.root, "serve.log"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = log.Close() })
	tail := func() string {
		data, _ := os.ReadFile(log.Name())
		return string(data[max(0, len(data)-4000):])
	}
	serve := exec.Command("taskpolicy", "-b", b.bin, "serve", "--rig", b.rig, "--config", filepath.Join(b.root, "relay", "config.json"))
	serve.Env = append(os.Environ(), "PATH="+fake+string(os.PathListSeparator)+os.Getenv("PATH"))
	serve.Stdout, serve.Stderr = log, log
	if err := serve.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan struct{})
	go func() { _ = serve.Wait(); close(exited) }()
	t.Cleanup(func() {
		_ = serve.Process.Signal(syscall.SIGTERM)
		select {
		case <-exited:
		case <-time.After(20 * time.Second):
			_ = serve.Process.Kill()
			<-exited
		}
	})
	alive := func() {
		t.Helper()
		select {
		case <-exited:
			t.Fatalf("serve exited: %s", tail())
		default:
		}
	}

	// Start-up is not measured: wait for every task's check, then settle. It runs
	// many children, so their priority is read here.
	var watch priorityWatch
	for deadline := time.Now().Add(10 * time.Minute); ; time.Sleep(10 * time.Millisecond) {
		alive()
		_, _, children := processes(t, serve.Process.Pid)
		watch.add(children)
		b.hq.mu.Lock()
		n := len(b.hq.seen)
		b.hq.mu.Unlock()
		if n >= b.tasks {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("checks for %d of %d tasks: %s", n, b.tasks, tail())
		}
	}
	time.Sleep(30 * time.Second)

	var run oneRun
	problem := func(format string, args ...any) { run.problems = append(run.problems, fmt.Sprintf(format, args...)) }
	// taskpolicy execs the relay, so the pid is the relay's.
	pri, name, _ := processes(t, serve.Process.Pid)
	if filepath.Base(name) != "rig-relay" {
		t.Fatalf("the measured process is %q", name)
	}
	t.Logf("priority: serve %d; %d of %d samples of its children above %d, highest %d", pri, watch.above, watch.seen, backgroundPriority, watch.highest)
	for _, c := range watch.high {
		t.Logf("above the low priority: %s", c)
	}
	if pri > backgroundPriority || !watch.low() {
		problem("not all at low priority: serve %d, %d of %d samples of its children above it", pri, watch.above, watch.seen)
	}

	measure := func(label string, load func(stop <-chan struct{})) float64 {
		var own, children, own2, children2 uint64
		var elapsed float64
		var usage [64]uint64
		underLoad(load, func() {
			b.hq.reset()
			own, children = cpu(t, serve.Process.Pid)
			start := time.Now()
			time.Sleep(*window)
			alive() // before cpu, which only says that the process is gone
			own2, children2 = cpu(t, serve.Process.Pid)
			elapsed = time.Since(start).Seconds()
			usage = rusage(t, serve.Process.Pid)
		})
		alive()
		posts, events, checks, oldest := b.hq.report()
		run.oldest = max(run.oldest, oldest)
		percent := func(u uint64) float64 { return 100 * float64(u) / b.hz / elapsed }
		total := percent(own2 - own + children2 - children)
		load1, _ := command(t, b.root, "sysctl", "-n", "vm.loadavg")
		t.Logf("%s: %.2f%% of one core (serve %.2f%%, children %.2f%%) over %.0f s; %d posts, %d events, %d checks, oldest check %s; load %s",
			label, total, percent(own2-own), percent(children2-children), elapsed, posts, events, checks, oldest.Round(time.Second), strings.TrimSpace(load1))
		// rusage_info_v2: resident size and physical footprint.
		t.Logf("%s: serve memory %.1f MB footprint, %.1f MB resident", label, float64(usage[9])/(1<<20), float64(usage[8])/(1<<20))
		data, _ := os.ReadFile(log.Name())
		t.Logf("%s: %d relay warnings and errors so far", label, strings.Count(string(data), "level=WARN")+strings.Count(string(data), "level=ERROR"))
		return total
	}

	run.idle = measure("idle", nil)

	written := map[string]time.Time{}
	var writeFailed error
	run.busy = measure("busy", func(stop <-chan struct{}) {
		// 16 writes a minute: 12 events and 4 branch moves.
		tick := time.NewTicker(time.Minute / 16)
		defer tick.Stop()
		moves := map[int]int{}
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			case <-tick.C:
			}
			k := busyRepos[rand.IntN(len(busyRepos))]
			var cmd *exec.Cmd
			marker := ""
			if i%4 == 3 {
				// Turn about in each repo, so that every move changes the branch.
				cmd = exec.Command("git", "branch", "-f", "task/bench", []string{"HEAD", "HEAD~1"}[moves[k]%2])
				moves[k]++
			} else {
				marker = fmt.Sprintf("bench-event-%d", i)
				cmd = exec.Command(b.rig, "note", "add", fmt.Sprintf("t%d", rand.IntN(openCounts[k])), "--kind", "bench", "--text", marker)
			}
			cmd.Dir = b.repos[k]
			from := time.Now()
			if out, err := cmd.CombinedOutput(); err != nil {
				writeFailed = fmt.Errorf("%v: %w %s", cmd.Args, err, out)
				return
			}
			if marker != "" {
				written[marker] = from
			}
		}
	})
	if writeFailed != nil {
		problem("a write failed: %v", writeFailed)
	}
	for end := time.Now().Add(eventWait); time.Now().Before(end); time.Sleep(200 * time.Millisecond) {
		if lost, _ := got.take(written); lost == 0 {
			break
		}
	}
	run.written = len(written)
	run.lost, run.slowest = got.take(written)
	_, _, _, oldest := b.hq.report()
	run.oldest = max(run.oldest, oldest)
	alive()
	if after, err := os.Stat(gitConfig); err != nil || !after.ModTime().Equal(configBefore.ModTime()) || after.Size() != configBefore.Size() {
		problem("the git config file changed during the run: %v", err)
	}

	t.Run("cpu_limits", func(t *testing.T) {
		t.Logf("idle %.2f%% of one core, limit under %.0f%%; busy %.2f%%, limit under %.0f%%", run.idle, oneIdleLimit, run.busy, oneBusyLimit)
		for _, m := range run.cpuMisses() {
			t.Error(m)
		}
	})
	t.Run("delivery", func(t *testing.T) {
		t.Logf("%d events written, %d lost, slowest %s; oldest check %s", run.written, run.lost, run.slowest.Round(time.Millisecond), run.oldest.Round(time.Second))
		for _, m := range run.deliveryMisses() {
			t.Error(m)
		}
		if t.Failed() {
			t.Logf("serve log: %s", tail())
		}
	})
}
