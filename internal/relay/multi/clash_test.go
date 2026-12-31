package multi

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AindriuB/rig-hq/internal/relay/machine"
	"github.com/AindriuB/rig-hq/internal/relay/state"
)

// move is mv: the folder keeps its clone id, its cursor and what it delivered.
func (h *harness) move(r *testRepo, name string) *testRepo {
	h.t.Helper()
	dir := filepath.Join(filepath.Dir(r.path), name)
	must(h.t, os.Rename(r.path, dir))
	return &testRepo{t: h.t, name: name, path: dir, commonDir: filepath.Join(dir, ".git"), n: r.n + 100}
}

func TestServeAFolderWhoseEntryAnotherRecordNamesEndsNoToken(t *testing.T) {
	t.Parallel()
	h, s, app := original(t)
	old := h.move(app, "app-old")
	old.git("remote", "set-url", "origin", origin("fork"))
	old.record(h.home)
	// Cloned again at the old path, whose record names the entry of app-old's id.
	fresh := h.repo("app", origin("app"))
	fresh.n = 200
	h.start()
	h.arrives(s, fresh.event(), 15*time.Second)
	h.copied(old, fresh, s)
	must(t, h.newID(old))
	h.bothArrive(s, fresh, old)
	h.stop()
	h.start()
	h.bothArrive(s, fresh, old)
	if n := s.ended(); n != 0 {
		t.Fatalf("%d tokens ended", n)
	}
}

func TestServeACopyThatJoinsWhileTheOriginalIsAwayLeavesItsLogin(t *testing.T) {
	t.Parallel()
	h, s, app := original(t)
	two := h.copyRepo(app, "app2", origin("app2"))
	two.record(h.home)
	away := filepath.Join(t.TempDir(), "away")
	must(t, os.Rename(app.path, away))
	h.start()
	queued := two.event()
	h.copied(two, app, s)
	must(t, os.Rename(away, app.path))
	h.arrives(s, app.event(), 25*time.Second)
	must(t, h.newID(two))
	h.arrives(s, queued, 15*time.Second)
	if n := s.ended(); n != 0 {
		t.Fatalf("%d tokens ended", n)
	}
}

func (h *harness) configFile() string { return filepath.Join(h.cfgDir, "config.json") }

func (h *harness) newID(r *testRepo) error {
	_, err := NewID(context.Background(), h.machine, h.configFile(), r.path)
	return err
}

// copied waits until r is held as a copy of other, with the command.
func (h *harness) copied(r, other *testRepo, s *hq) Pair {
	h.t.Helper()
	p := h.state(r, s.url(), Held, 30*time.Second)
	if !strings.Contains(p.Reason, r.path) || !strings.Contains(p.Reason, other.path) ||
		len(p.Commands) != 1 || p.Commands[0] != "rig-relay new-id --repo '"+r.path+"'" {
		h.t.Fatalf("reason %q, commands %q", p.Reason, p.Commands)
	}
	return p
}

func TestServeHoldsACopyUntilItHasAnIDOfItsOwn(t *testing.T) {
	for name, remote := range map[string]string{"another remote": "app2", "the same remote": "app"} {
		t.Run(name, func(t *testing.T) {
			h, s, app := original(t)
			h.realWatch()
			two := h.copyRepo(app, "app2", origin(remote))
			two.record(h.home)
			id, entry := h.cloneID(app, s), h.entry(h.account(app, s))
			h.start()
			h.arrives(s, app.event(), 30*time.Second)
			queued := two.event()
			h.copied(two, app, s)
			if h.cloneID(two, s) != id || h.entry("svc:"+id+"@"+s.url()) != entry || s.mints() != 1 {
				t.Fatalf("id %q then %q, %d tokens", id, h.cloneID(two, s), s.mints())
			}
			if remote != "app" {
				if got := s.carrying("acme/app2"); len(got) != 0 {
					t.Fatalf("sent for the held copy: %v", got)
				}
			}
			if err := h.newID(two); err != nil {
				t.Fatal(err)
			}
			h.arrives(s, queued, 30*time.Second)
			h.bothArrive(s, app, two)
			got := h.cloneID(two, s)
			if got == id || h.cloneID(app, s) != id || h.account(two, s) != "svc:"+got+"@"+s.url() {
				t.Fatalf("ids %q and %q, account %q", h.cloneID(app, s), got, h.account(two, s))
			}
			if !regexp.MustCompile(`^c-[a-z2-7]{26}$`).MatchString(got) {
				t.Fatalf("id %q", got)
			}
			if n := s.ended(); n != 0 {
				t.Fatalf("%d tokens ended", n)
			}
		})
	}
}

func TestServeHoldsOneOfTwoCopiesThatJoinAtOnce(t *testing.T) {
	t.Parallel()
	h, s := setup(t)
	app := h.unrecorded("app", origin("app"))
	h.cloneID(app, s)
	two := h.copyRepo(app, "app2", origin("app2"))
	// The first join is still under way when the second is checked.
	var asked atomic.Int32
	release := make(chan struct{})
	s.hook = func(_ http.ResponseWriter, req *http.Request, _ []byte) bool {
		if req.URL.Path == "/v1/me" && asked.Add(1) == 1 {
			select {
			case <-release:
			case <-time.After(10 * time.Second):
			}
		}
		return false
	}
	app.record(h.home)
	two.record(h.home)
	h.start()
	var held, other *testRepo
	eventually(t, 10*time.Second, "one is held; status "+h.dump(), func() bool {
		for _, c := range [][2]*testRepo{{app, two}, {two, app}} {
			if p, _ := h.pair(c[0], s.url()); p.State == Held {
				held, other = c[0], c[1]
			}
		}
		return held != nil
	})
	close(release)
	h.arrives(s, other.event(), 15*time.Second)
	h.copied(held, other, s)
	eventually(t, 30*time.Second, "one notice", func() bool { return len(h.shown()) == 1 })
	h.stop()
	h.start()
	h.arrives(s, other.event(), 15*time.Second)
	h.copied(held, other, s)
	time.Sleep(time.Second)
	if n := h.shown(); len(n) != 1 {
		t.Fatalf("notices %v", n)
	}
}

func TestServeNewIDRefusesWhileTheIDMayBeInUse(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		why     string
		arrange func(h *harness, s *hq, two *testRepo, id string)
	}{
		"its old service sends it": {"move is \"old\"", moveRecord("old")},
		"it is being moved":        {"move is \"moving\"", moveRecord("moving")},
		"a relay holds a lock": {"holds a lock", func(h *harness, _ *hq, two *testRepo, _ string) {
			d, err := state.Open(two.commonDir, "https://old.example")
			must(h.t, err)
			unlock, err := d.Lock()
			must(h.t, err)
			h.t.Cleanup(func() { _ = unlock() })
		}},
		"an old relay chose a remote": {"names remote \"upstream\"", func(h *harness, _ *hq, two *testRepo, id string) {
			b, _ := json.Marshal(map[string]any{"clones": map[string]any{id: map[string]any{"path": two.path, "remote": "upstream"}}})
			write(h.t, h.configFile(), string(b), 0o600)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h, s, app := original(t)
			h.cfg.ConfigPath = h.configFile()
			two := h.copyRepo(app, "app2", origin("app2"))
			two.record(h.home)
			id := h.cloneID(two, s)
			c.arrange(h, s, two, id)
			h.start()
			var p Pair
			eventually(t, 30*time.Second, "held with the refusal; status "+h.dump(), func() bool {
				p, _ = h.pair(two, s.url())
				return p.State == Held && strings.Contains(p.Reason, c.why)
			})
			if len(p.Commands) != 0 || !strings.Contains(p.Reason, app.path) {
				t.Fatalf("reason %q, commands %q", p.Reason, p.Commands)
			}
			h.stop()
			n := s.count("")
			if err := h.newID(two); err == nil || !strings.Contains(err.Error(), c.why) {
				t.Fatalf("new-id: %v", err)
			}
			if h.cloneID(two, s) != id || s.count("") != n {
				t.Fatal("the refusal changed something")
			}
		})
	}
	t.Run("there is no clash", func(t *testing.T) {
		t.Parallel()
		h, s, app := original(t)
		id := h.cloneID(app, s)
		if err := h.newID(app); err == nil || !strings.Contains(err.Error(), "no other folder") || h.cloneID(app, s) != id {
			t.Fatalf("new-id: %v", err)
		}
	})
}

// moveRecord gives two a record, on another server, with that move.
func moveRecord(move string) func(*harness, *hq, *testRepo, string) {
	return func(h *harness, _ *hq, two *testRepo, _ string) {
		h.update(func(f *machine.File) error {
			f.Repos = append(f.Repos, machine.Repo{CommonDir: two.commonDir, Server: "https://old.example", On: true, Move: move})
			return nil
		})
	}
}

// The pair of another server holds its lock, so the command would refuse.
func TestServeShowsTheLockOfARunningPairInsteadOfTheCommand(t *testing.T) {
	t.Parallel()
	h, s, app := original(t)
	other := newHQ(t)
	h.login(other, "other-token")
	h.allow(rule, other, "t1")
	gone := filepath.Join(filepath.Dir(app.path), "gone", ".git")
	h.update(func(f *machine.File) error {
		f.Repos = append(f.Repos, machine.Repo{CommonDir: gone, Server: other.url(), Repo: "github.com/acme/gone",
			On: true, Team: "t1", Account: "svc:" + h.cloneID(app, s) + "@" + other.url(), Move: "moved"})
		return nil
	})
	h.start()
	h.arrives(s, app.event(), 30*time.Second)
	eventually(t, 30*time.Second, "the refusal; status "+h.dump(), func() bool {
		p, _ := h.pair(app, other.url())
		return p.State == Held && strings.Contains(p.Reason, "holds a lock") && len(p.Commands) == 0
	})
}

func TestServeJoinsOrdinaryClonesAndWorktreesByThemselves(t *testing.T) {
	t.Parallel()
	h, s, app := original(t)
	app.git("-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "--allow-empty", "-m", "one")
	wt := filepath.Join(filepath.Dir(app.path), "wt")
	app.git("worktree", "add", "-q", wt)
	second := h.unrecorded("second", "")
	must(t, os.RemoveAll(second.path))
	app.git("clone", "-q", app.path, second.path)
	second.git("remote", "set-url", "origin", origin("app"))
	write(t, filepath.Join(second.commonDir, "fake", "events"), "", 0o644)
	second.record(h.home)
	fresh := h.repo("fresh", origin("fresh"))
	h.start()
	h.bothArrive(s, app, second)
	h.arrives(s, fresh.event(), 15*time.Second)
	if n := s.ended(); n != 0 {
		t.Fatalf("%d tokens ended", n)
	}
}
