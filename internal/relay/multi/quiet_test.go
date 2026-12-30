package multi

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AindriuB/rig-hq/internal/relay"
	"github.com/AindriuB/rig-hq/internal/relay/machine"
	"github.com/AindriuB/rig-hq/internal/relay/repos"
	"github.com/AindriuB/rig-hq/internal/relay/source"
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

func TestServeQuietAWaitingPairIsStillWoken(t *testing.T) {
	t.Parallel()
	h, s := setup(t)
	r, _, _ := lockedRepo(h, s)
	// No try ever comes: each wait is one attempt, and only a wake ends it.
	var waits atomic.Int64
	h.cfg.After = func(time.Duration) <-chan time.Time {
		waits.Add(1)
		return nil
	}
	h.start()
	h.state(r, s.url(), WaitingForLock, 10*time.Second)
	eventually(t, 10*time.Second, "it waits", func() bool { return waits.Load() == 1 })
	// A rule team wakes the pair and leaves it what it was.
	h.update(func(f *machine.File) error { f.Rules[0].Team = "t2"; return nil })
	eventually(t, 10*time.Second, "it reads again; "+h.dump(), func() bool { return waits.Load() > 1 })
	h.state(r, s.url(), WaitingForLock, time.Second)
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

// answer144 is the gate's read of task 144: PathFor, then Remotes.
func answer144(ctx context.Context, common, held string) (string, []source.Remote, error) {
	path, err := repos.PathFor(ctx, common, held)
	if err != nil {
		return "", nil, err
	}
	remotes, err := source.Runner{Repo: path}.Remotes(ctx)
	return path, remotes, err
}

func sameAnswer(t *testing.T, common, held string, path string, remotes []source.Remote, err error) {
	t.Helper()
	wantPath, want, wantErr := answer144(context.Background(), common, held)
	if path != wantPath || !reflect.DeepEqual(remotes, want) || fmt.Sprint(err) != fmt.Sprint(wantErr) {
		t.Errorf("read: %q %+v %v\n144:  %q %+v %v", path, remotes, err, wantPath, want, wantErr)
	}
}

func gitIn(t *testing.T, dir string, args ...string) {
	t.Helper()
	(&testRepo{t: t, path: dir}).git(args...)
}

// cloneAt makes a repository with one commit and, unless url is "", an origin.
func cloneAt(t *testing.T, dir, url string) string {
	t.Helper()
	must(t, os.MkdirAll(dir, 0o700))
	gitIn(t, dir, "init", "-q", "-b", "main")
	gitIn(t, dir, "-c", "user.name=t", "-c", "user.email=t@example.invalid", "commit", "-q", "--allow-empty", "-m", "a")
	if url != "" {
		gitIn(t, dir, "remote", "add", "origin", url)
	}
	return dir
}

// scratchGlobal makes settings the global config of the test, in a file that git
// is first seen to read alone.
func scratchGlobal(t *testing.T, settings string) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "gitconfig")
	const probe = "[scratch]\n\tprobe = 1\n"
	write(t, path, probe, 0o600)
	t.Setenv("GIT_CONFIG_GLOBAL", path)
	cmd := exec.Command("git", "config", "--show-origin", "--list")
	cmd.Dir = dir
	out, err := cmd.Output()
	must(t, err)
	if string(out) != "file:"+path+"\tscratch.probe=1\n" {
		t.Fatalf("git reads more than the scratch config:\n%s", out)
	}
	write(t, path, probe+settings, 0o600)
}

const appURL, otherURL = "git@github.com:acme/app.git", "git@github.com:other/outer.git"

// AC4: whatever the config holds, the gate answers as task 144 did.
func TestServeQuietTheGateAnswersAs144Did(t *testing.T) {
	const credURL = "https://u:p@github.com/acme/app"
	// Each makes what it needs beside a, a clone, and gives the common directory
	// recorded and the path held.
	type layout func(t *testing.T, a string) (common, held string)
	with := func(settings ...[]string) layout {
		return func(t *testing.T, a string) (string, string) {
			for _, c := range settings {
				gitIn(t, a, append([]string{"config"}, c...)...)
			}
			return filepath.Join(a, ".git"), a
		}
	}
	global := func(settings string, then layout) layout {
		return func(t *testing.T, a string) (string, string) {
			scratchGlobal(t, settings)
			return then(t, a)
		}
	}
	env := func(kv ...string) layout {
		return func(t *testing.T, a string) (string, string) {
			for i := 0; i < len(kv); i += 2 {
				t.Setenv(kv[i], kv[i+1])
			}
			return filepath.Join(a, ".git"), a
		}
	}
	linked := func(t *testing.T, a string) string {
		wt := filepath.Join(filepath.Dir(a), "wt")
		gitIn(t, a, "worktree", "add", "-q", wt)
		return wt
	}
	// A clone inside another one, whose own .git no longer counts as one.
	broken := func(url string, outerIsRecorded bool) layout {
		return func(t *testing.T, a string) (string, string) {
			in := cloneAt(t, filepath.Join(a, "in"), url)
			must(t, os.Remove(filepath.Join(in, ".git", "HEAD")))
			if outerIsRecorded {
				return filepath.Join(a, ".git"), in
			}
			return filepath.Join(in, ".git"), in
		}
	}
	// Another clone, whose config stands for a's.
	config := func(replace func(a, cfg string) error) layout {
		return func(t *testing.T, a string) (string, string) {
			b := cloneAt(t, filepath.Join(filepath.Dir(a), "b"), "")
			cfg := filepath.Join(b, ".git", "config")
			must(t, os.Remove(cfg))
			must(t, replace(filepath.Join(a, ".git", "config"), cfg))
			return filepath.Join(a, ".git"), b
		}
	}
	include := func(section string) func(string, string) error {
		return func(a, cfg string) error {
			return os.WriteFile(cfg, []byte("["+section+"]\n\tpath = "+a+"\n"), 0o600)
		}
	}
	cases := map[string]layout{
		"a clone":                               with(),
		"a remote only in the global config":    global("[remote \"g\"]\n\turl = "+otherURL+"\n", with()),
		"a remote only in GIT_CONFIG_COUNT":     env("GIT_CONFIG_COUNT", "1", "GIT_CONFIG_KEY_0", "remote.e.url", "GIT_CONFIG_VALUE_0", otherURL),
		"credentials in a URL refused":          with([]string{"remote.origin.url", credURL}, []string{"transfer.credentialsInUrl", "die"}),
		"credentials in a URL, unknown setting": with([]string{"remote.origin.url", credURL}, []string{"transfer.credentialsInUrl", "bogus"}),
		"credentials in a URL, no value": func(t *testing.T, a string) (string, string) {
			f, err := os.OpenFile(filepath.Join(a, ".git", "config"), os.O_APPEND|os.O_WRONLY, 0)
			must(t, err)
			_, err = f.WriteString("[transfer]\n\tcredentialsInUrl\n")
			must(t, errors.Join(err, f.Close()))
			return filepath.Join(a, ".git"), a
		},
		"credentials in a URL refused globally": global("[transfer]\n\tcredentialsInUrl = die\n", with([]string{"remote.origin.url", credURL})),
		"a broken .git, the outer one recorded": broken(appURL, true),
		"a broken .git with the outer's URL":    broken(otherURL, true),
		"a broken .git, its own recorded":       broken(appURL, false),
		"a broken .git with the same URL, own":  broken(otherURL, false),
		"the config a symlink":                  config(os.Symlink),
		"the config a hard link":                config(os.Link),
		"the config only an include":            config(include("include")),
		"the config only an includeIf":          config(include(`includeIf "gitdir:/"`)),
		"a filter that reads like a fetch line": with([]string{"remote.origin.promisor", "true"}, []string{"remote.origin.partialclonefilter", "x (fetch) [y"}),
		"a URL that ends like a fetch line":     with([]string{"remote.origin.url", appURL + " (fetch)"}),
		"a URL of worktree scope": func(t *testing.T, a string) (string, string) {
			wt := linked(t, a)
			gitIn(t, a, "config", "extensions.worktreeConfig", "true")
			gitIn(t, wt, "config", "--worktree", "remote.origin.url", otherURL)
			return filepath.Join(a, ".git"), wt
		},
		"another owner": env("GIT_TEST_ASSUME_DIFFERENT_OWNER", "1"),
		"another owner of a linked worktree": func(t *testing.T, a string) (string, string) {
			wt := linked(t, a)
			t.Setenv("GIT_TEST_ASSUME_DIFFERENT_OWNER", "1")
			return filepath.Join(a, ".git"), wt
		},
	}
	for name, make := range cases {
		t.Run(name, func(t *testing.T) {
			root, err := filepath.EvalSymlinks(t.TempDir())
			must(t, err)
			url := appURL
			if strings.HasPrefix(name, "a broken .git") {
				url = otherURL // the outer clone's
			}
			common, held := make(t, cloneAt(t, filepath.Join(root, "a"), url))
			path, remotes, err := readRepo(context.Background(), common, held)
			sameAnswer(t, common, held, path, remotes, err)
			if strings.HasPrefix(name, "another owner") {
				t.Logf("git: %q %+v %v", path, remotes, err)
			}
		})
	}
}

// onceGit puts a git before the real one that runs script, once, before the
// nth git run whose arguments match the shell pattern. ran says whether it did.
func onceGit(t *testing.T, pattern string, nth int, script func(real string) string) (ran func() bool) {
	t.Helper()
	real, err := exec.LookPath("git")
	must(t, err)
	dir := t.TempDir()
	write(t, filepath.Join(dir, "script"), "set -e\nunset GIT_DIR\n"+script(real)+"\n", 0o600)
	write(t, filepath.Join(dir, "git"), fmt.Sprintf(`#!/bin/sh
S='%s'
case "$*" in %s)
  echo >> "$S/seen"
  if [ $(wc -l < "$S/seen") -eq %d ]; then sh "$S/script" && : > "$S/ran"; fi;;
esac
exec '%s' "$@"
`, dir, pattern, nth, real), 0o700)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return func() bool {
		_, err := os.Stat(filepath.Join(dir, "ran"))
		return err == nil
	}
}

func TestServeQuietTheGateReadsAConfigThatChangesUnderIt(t *testing.T) {
	for name, change := range map[string]string{
		"another URL":  "config remote.origin.url " + otherURL,
		"a second URL": "config --add remote.origin.url " + otherURL,
	} {
		t.Run(name, func(t *testing.T) {
			a := cloneAt(t, t.TempDir(), appURL)
			// Before the second of the fast read's two runs.
			ran := onceGit(t, `*"config --null"*|*"remote -v"*`, 2, func(git string) string {
				return "'" + git + "' -C '" + a + "' " + change
			})
			common := filepath.Join(a, ".git")
			path, remotes, err := readRepo(context.Background(), common, a)
			if !ran() {
				t.Fatal("the config did not change")
			}
			sameAnswer(t, common, a, path, remotes, err)
		})
	}
}

func TestServeQuietTheGateReadsTheFolderPathForFound(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	must(t, err)
	a := cloneAt(t, filepath.Join(root, "a"), appURL)
	held := cloneAt(t, filepath.Join(root, "held"), otherURL)
	// Another repo until PathFor looks at it, then a worktree of a.
	ran := onceGit(t, `*rev-parse*`, 1, func(git string) string {
		return "mv '" + held + "' '" + held + ".gone'\n'" + git + "' -C '" + a + "' worktree add -q '" + held + "'"
	})
	common := filepath.Join(a, ".git")
	path, remotes, err := readRepo(context.Background(), common, held)
	if !ran() {
		t.Fatal("the folder was not swapped")
	}
	sameAnswer(t, common, held, path, remotes, err)
}
