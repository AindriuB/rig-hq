package multi

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AindriuB/rig-hq/internal/relay"
	"github.com/AindriuB/rig-hq/internal/relay/machine"
	"github.com/AindriuB/rig-hq/internal/relay/state"
)

// quietClock is the loops' clock and waits: time passes only in step.
type quietClock struct {
	mu      sync.Mutex
	passed  time.Duration
	waiting []chan time.Time
}

func (c *quietClock) sleep(time.Duration) <-chan time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	ch := make(chan time.Time, 1)
	c.waiting = append(c.waiting, ch)
	return ch
}

func (c *quietClock) now() (time.Time, time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC).Add(c.passed), c.passed
}

// parked waits until n loops wait, that is, have done their cycle.
func (c *quietClock) parked(t *testing.T, n int) {
	t.Helper()
	eventually(t, 30*time.Second, fmt.Sprintf("%d loops wait", n), func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		return len(c.waiting) == n
	})
}

func (c *quietClock) step(t *testing.T, n int, d time.Duration) {
	t.Helper()
	c.mu.Lock()
	c.passed += d
	for _, ch := range c.waiting {
		ch <- time.Time{}
	}
	c.waiting = nil
	c.mu.Unlock()
	c.parked(t, n)
}

// AC2: each of 12 repos sends its check twice a minute, after a gate of two
// git runs: 48.
func TestServeQuietMinuteRunsGit48Times(t *testing.T) {
	const repos = 12
	h, s := setup(t)
	h.shimGit()
	steady(t)
	clock := &quietClock{}
	h.cfg.sleep, h.cfg.Interval = clock.sleep, 2*time.Second
	h.cfg.Tune = func(l *relay.Loop) { l.Clock = clock.now }
	for i := range repos {
		h.repo(fmt.Sprintf("q%02d", i), origin(fmt.Sprintf("q%02d", i)))
	}
	h.start()
	clock.parked(t, repos)
	eventually(t, 10*time.Second, "every repo is delivering; "+h.dump(), func() bool {
		return strings.Count(h.dump(), `"delivering"`) == repos
	})
	posts, runs := s.count("/v1/events"), h.countGit()
	for range 30 {
		clock.step(t, repos, 2*time.Second)
	}
	if n := s.count("/v1/events") - posts; n != 2*repos {
		t.Fatalf("%d posts in a quiet minute", n)
	}
	if got := runs(); len(got) != 48 {
		t.Fatalf("%d git runs in a quiet minute:\n%s", len(got), strings.Join(got, "\n"))
	}
}

// lockedRepo is a repo whose lock the test holds, with its origin in an included
// file, which no worker watches.
func lockedRepo(h *harness, s *hq) (r *testRepo, setOrigin func(url string), unlock func() error) {
	h.t.Helper()
	r = h.repo("app", "")
	inc := filepath.Join(r.commonDir, "origin.inc")
	setOrigin = func(url string) {
		write(h.t, inc, "[remote \"origin\"]\n\turl = "+url+"\n", 0o600)
	}
	setOrigin(origin("app"))
	r.git("config", "include.path", "origin.inc")
	d, err := state.Open(r.commonDir, s.url())
	must(h.t, err)
	unlock, err = d.Lock()
	must(h.t, err)
	// Held on to, or the file is collected and the lock with it.
	h.t.Cleanup(func() { _ = unlock() })
	return r, setOrigin, unlock
}

// tries makes the waits for a lock short and counts them.
func (h *harness) tries() *atomic.Int64 {
	n := &atomic.Int64{}
	h.cfg.After = func(time.Duration) <-chan time.Time {
		n.Add(1)
		return time.After(20 * time.Millisecond)
	}
	return n
}

// AC3
func TestServeQuietAWaitingPairRunsNoGitAndReadsAgainOnceFree(t *testing.T) {
	h, s := setup(t)
	h.shimGit()
	steady(t)
	r, setOrigin, unlock := lockedRepo(h, s)
	tries := h.tries()
	h.start()
	h.state(r, s.url(), WaitingForLock, 10*time.Second)
	more := func(n int64) {
		t.Helper()
		from := tries.Load()
		eventually(t, 20*time.Second, "more tries", func() bool { return tries.Load() >= from+n })
	}
	more(3)
	d, err := state.Open(r.commonDir, s.url())
	must(t, err)
	written := func() time.Time {
		fi, err := os.Stat(filepath.Join(d.Path(), "server"))
		must(t, err)
		return fi.ModTime()
	}
	before, runs := written(), h.countGit()
	more(20)
	for _, run := range runs() {
		if strings.Contains(run, r.path) {
			t.Errorf("git run between tries: %s", run)
		}
	}
	if !written().Equal(before) {
		t.Error("a file was written between tries")
	}
	h.state(r, s.url(), WaitingForLock, time.Second)

	setOrigin("git@github.com:other/app.git")
	must(t, unlock())
	h.state(r, s.url(), Held, 10*time.Second)
	if got := s.requests(); len(got) != 0 {
		t.Fatalf("requests: %+v", got)
	}
}

func TestServeQuietAWaitingPairIsStillWokenAndMakesNoFolderAgain(t *testing.T) {
	t.Parallel()
	h, s := setup(t)
	r, _, _ := lockedRepo(h, s)
	// No try ever comes: only a wake starts the pair.
	var tried atomic.Bool
	h.cfg.After = func(time.Duration) <-chan time.Time {
		tried.Store(true)
		return nil
	}
	h.start()
	h.state(r, s.url(), WaitingForLock, 10*time.Second)
	eventually(t, 10*time.Second, "it waits", tried.Load)
	h.update(func(f *machine.File) error { return f.Deny(owner + "/app") })
	eventually(t, 10*time.Second, "denied; "+h.dump(), func() bool {
		p, _ := h.pair(r, s.url())
		return p.State != WaitingForLock
	})
}

func TestServeQuietADeletedRepoWaitingForItsLockIsNotMadeAgain(t *testing.T) {
	t.Parallel()
	h, s := setup(t)
	r, _, _ := lockedRepo(h, s)
	// With a record the pair stays when rig no longer lists the repo.
	h.update(func(f *machine.File) error {
		f.Repos = []machine.Repo{{CommonDir: r.commonDir, Server: s.url(), On: true, Move: "moved"}}
		return nil
	})
	h.tries()
	h.start()
	h.state(r, s.url(), WaitingForLock, 10*time.Second)
	// Moved away: removing it file by file races the pair's own reads.
	must(t, os.Rename(r.path, r.path+".gone"))
	h.state(r, s.url(), Retrying, 10*time.Second)
	time.Sleep(500 * time.Millisecond)
	if _, err := os.Stat(r.path); !os.IsNotExist(err) {
		t.Fatalf("the repo was made again: %v", err)
	}
}

// AC7: both servers of a hung repo must not take both slots.
func TestServeQuietAHungRepoHoldsOneSlot(t *testing.T) {
	h, s := setup(t)
	second := newHQ(t)
	h.login(second, "dev-token")
	h.allow(owner+"/stuck", second, "t1")
	h.shimGit()
	write(t, filepath.Join(h.bin, "gitfirst"), "", 0o600)
	stuck, ok := h.repo("stuck", origin("stuck")), h.repo("ok", origin("ok"))
	h.start()
	id := stuck.event()
	h.arrives(s, id, 20*time.Second)
	h.arrives(second, id, 20*time.Second)
	h.arrives(s, ok.event(), 20*time.Second)
	h.breakGit("hang", stuck, " \n"+stuck.path+"/") // every git run that names it
	stuck.event()
	time.Sleep(2 * time.Second) // both pairs of stuck have asked for rig
	h.arrives(s, ok.event(), 5*time.Second)
}
