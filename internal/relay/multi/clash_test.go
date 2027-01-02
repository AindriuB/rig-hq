package multi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AindriuB/rig-hq/internal/relay/login"
	"github.com/AindriuB/rig-hq/internal/relay/machine"
	"github.com/AindriuB/rig-hq/internal/relay/relayconf"
	"github.com/AindriuB/rig-hq/internal/relay/secret"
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
	eventually(t, 10*time.Second, "one is held", func() bool {
		for _, c := range [][2]*testRepo{{app, two}, {two, app}} {
			if p, _ := h.pair(c[0], s.url()); p.State == Held {
				held, other = c[0], c[1]
			}
		}
		return held != nil
	}, h.dump)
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
			must(h.t, os.Truncate(filepath.Join(d.Path(), "server"), 0))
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
			eventually(t, 30*time.Second, "held with the refusal", func() bool {
				p, _ = h.pair(two, s.url())
				return p.State == Held && strings.Contains(p.Reason, c.why)
			}, h.dump)
			if len(p.Commands) != 0 || !strings.Contains(p.Reason, app.path) {
				t.Fatalf("reason %q, commands %q", p.Reason, p.Commands)
			}
			h.stop()
			n := s.count("")
			snapshot := func() string {
				var out strings.Builder
				for _, path := range []string{h.machine, h.cfg.ConfigPath, state.ClaimPath(two.commonDir)} {
					data, err := os.ReadFile(path)
					fmt.Fprintf(&out, "%q %v", data, err)
				}
				return out.String()
			}
			before := snapshot()
			if err := h.newID(two); err == nil || !strings.Contains(err.Error(), c.why) {
				t.Fatalf("new-id: %v", err)
			}
			if snapshot() != before || h.cloneID(two, s) != id || s.count("") != n {
				t.Fatal("the refusal changed something")
			}
		})
	}
	t.Run("an old relay chose a remote", func(t *testing.T) {
		t.Parallel()
		h, s, app := original(t)
		h.cfg.ConfigPath = h.configFile()
		two := h.copyRepo(app, "app2", origin("app2"))
		two.git("remote", "add", "upstream", origin("up"))
		two.record(h.home)
		id := h.cloneID(two, s)
		b, _ := json.Marshal(map[string]any{"clones": map[string]any{id: map[string]any{"path": two.path, "remote": "upstream"}}})
		write(t, h.configFile(), string(b), 0o600)
		n := s.count("")
		must(t, h.newID(two))
		if got := h.cloneID(two, s); got == id || h.savedRemote(got) != "upstream" || s.count("") != n {
			t.Fatalf("id %q then %q, remote %q", id, got, h.savedRemote(got))
		}
	})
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
	eventually(t, 30*time.Second, "the refusal", func() bool {
		p, _ := h.pair(app, other.url())
		return p.State == Held && strings.Contains(p.Reason, "holds a lock") && len(p.Commands) == 0
	}, h.dump)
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

func shell(t *testing.T, name string, args ...string) {
	t.Helper()
	if out, err := exec.Command(name, args...).CombinedOutput(); err != nil {
		t.Fatalf("%s %v: %v %s", name, args, err, out)
	}
}

// copyLive is cp -R of a folder that serve may be writing to. A file renamed
// away under cp fails it, so the partial copy is removed and made again.
func copyLive(t *testing.T, from, to string) {
	t.Helper()
	var out []byte
	var err error
	for range 50 {
		if out, err = exec.Command("cp", "-R", from, to).CombinedOutput(); err == nil {
			return
		}
		must(t, os.RemoveAll(to))
	}
	t.Fatalf("cp -R %s %s: %v %s", from, to, err, out)
}

// mv is the real mv of the folder, which keeps what it holds.
func (h *harness) mv(r *testRepo, name string) *testRepo {
	h.t.Helper()
	dir := filepath.Join(filepath.Dir(r.path), name)
	shell(h.t, "mv", r.path, dir)
	return &testRepo{t: h.t, name: name, path: dir, commonDir: filepath.Join(dir, ".git"), n: r.n + 100}
}

func (h *harness) idOf(common string) string {
	h.t.Helper()
	id, err := state.NewReader(common, "").CloneID()
	must(h.t, err)
	return id
}

// held waits until r is held for s, naming the folder other.
func (h *harness) heldFor(r *testRepo, s *hq, other string) Pair {
	h.t.Helper()
	p := h.state(r, s.url(), Held, 30*time.Second)
	if !strings.Contains(p.Reason, r.path) || !strings.Contains(p.Reason, other) {
		h.t.Fatalf("reason %q", p.Reason)
	}
	return p
}

// second is a second server that the rules send every repo to.
func (h *harness) second() *hq {
	h.t.Helper()
	other := newHQ(h.t)
	h.login(other, "other-token")
	h.allow(rule, other, "t1")
	return other
}

func TestServeCloneMovedRepoIsHeldUntilNewID(t *testing.T) { // AC3
	for _, what := range []string{"the folder", "only its git directory"} {
		t.Run(what, func(t *testing.T) {
			h, s := setup(t)
			other := h.second()
			app := h.repo("app", origin("app"))
			h.start()
			first := app.event()
			h.arrives(s, first, 30*time.Second)
			h.arrives(other, first, 30*time.Second)
			time.Sleep(time.Second) // the cursors are committed
			h.stop()
			id := h.idOf(app.commonDir)
			var moved *testRepo
			was := app.path
			if what == "the folder" {
				moved = h.mv(app, "moved")
			} else {
				git := filepath.Join(filepath.Dir(app.path), "apart.git")
				app.git("init", "-q", "--separate-git-dir="+git)
				app.git("config", "core.worktree", app.path) // so that serve finds the folder
				moved = &testRepo{t: t, name: "app", path: app.path, commonDir: git, n: 100}
				was = filepath.Join(app.path, ".git")
			}
			moved.record(h.home)
			asked, askedOther := s.count(""), other.count("")
			ended, mints := s.ended()+other.ended(), s.mints()+other.mints()
			queued := moved.event()
			for range 2 {
				h.start()
				for _, server := range []*hq{s, other} {
					p := h.heldFor(moved, server, was)
					if len(p.Commands) != 1 || !strings.Contains(p.Commands[0], "new-id --repo '"+moved.path+"'") {
						t.Fatalf("commands %q", p.Commands)
					}
				}
				h.stop()
			}
			if s.count("") != asked || other.count("") != askedOther {
				t.Fatal("a request for a held folder")
			}
			must(t, h.newID(moved))
			h.start()
			h.arrives(s, queued, 30*time.Second)
			h.arrives(other, queued, 30*time.Second)
			got := h.idOf(moved.commonDir)
			if got == id || h.account(moved, s) != "svc:"+got+"@"+s.url() || h.account(moved, other) != "svc:"+got+"@"+other.url() {
				t.Fatalf("id %q then %q, account %q", id, got, h.account(moved, s))
			}
			if n := s.ended() + other.ended(); n != ended || s.mints()+other.mints() != mints+2 {
				t.Fatalf("%d tokens ended, %d asked for", n-ended, s.mints()+other.mints()-mints)
			}
			// From its position: what was delivered is not sent again.
			if n := len(s.carrying(`"` + first + `"`)); n != 1 {
				t.Fatalf("the first event was sent %d times", n)
			}
		})
	}
}

func TestServeCloneCopyIsHeld(t *testing.T) { // AC4
	t.Parallel()
	h, s, app := original(t)
	id, account := h.idOf(app.commonDir), h.account(app, s)
	entry := h.entry(account)
	two := h.copyRepo(app, "app2", origin("app2"))
	two.record(h.home)
	h.start()
	h.heldFor(two, s, app.path)
	h.arrives(s, app.event(), 30*time.Second)
	h.stop()
	away := app.path + ".away"
	shell(t, "mv", app.path, away)
	for range 2 {
		h.start()
		h.heldFor(two, s, app.path)
		h.stop()
	}
	shell(t, "mv", away, app.path)
	h.start()
	h.arrives(s, app.event(), 30*time.Second)
	if h.idOf(app.commonDir) != id || h.entry(account) != entry || s.mints() != 1 || s.ended() != 0 {
		t.Fatalf("%d tokens, %d ended", s.mints(), s.ended())
	}
	if got := s.carrying("acme/app2"); len(got) != 0 {
		t.Fatalf("sent for the copy: %v", got)
	}
}

func TestServeCloneRaceReplacedByACopy(t *testing.T) { // AC5
	for _, when := range []string{"serve stopped", "serve running"} {
		t.Run(when, func(t *testing.T) {
			h, s := setup(t)
			app, lib := h.repo("app", origin("app")), h.repo("lib", origin("lib"))
			hold, release := h.holdLoops()
			h.start()
			h.bothArrive(s, app, lib)
			if when == "serve stopped" {
				h.stop()
			} else {
				hold(2) // app's and lib's, so nothing of app is on its way
			}
			// app's folder is now a copy of lib's.
			copyLive(t, lib.path, app.path+".new")
			shell(t, "mv", app.path, app.path+".away")
			shell(t, "mv", app.path+".new", app.path)
			before := len(s.carrying("acme/app"))
			var queued string
			copied := &testRepo{t: t, name: "app", path: app.path, commonDir: app.commonDir, n: 200}
			queued = copied.event()
			if when == "serve stopped" {
				h.start()
			} else {
				release()
			}
			h.heldFor(app, s, lib.path)
			h.arrives(s, lib.event(), 30*time.Second)
			time.Sleep(time.Second)
			if s.has(queued) || len(s.carrying("acme/app")) != before {
				t.Fatal("sent for the replaced folder")
			}
			if n := s.ended(); n != 0 {
				t.Fatalf("%d tokens ended", n)
			}
		})
	}
}

// Two folders with one id and no claim, as an older version left them.
func TestServeCloneRaceTwoFoldersWithNoClaim(t *testing.T) { // AC9
	for name, c := range map[string]struct {
		named, off bool // app's record names the login; app2 is off
		only       string
	}{
		"the one a record names": {named: true, only: "app"},
		"the one that is on":     {named: true, off: true, only: "app"},
		"exactly one":            {},
	} {
		t.Run(name, func(t *testing.T) {
			h, s := setup(t)
			app := h.unrecorded("app", origin("app"))
			id := h.cloneID(app, s)
			two := h.copyRepo(app, "app2", origin("app2"))
			app.record(h.home)
			two.record(h.home)
			if c.named {
				account := "svc:" + id + "@" + s.url()
				h.update(func(f *machine.File) error {
					f.Repos = append(f.Repos, machine.Repo{CommonDir: app.commonDir, Server: s.url(), On: true, Move: "moved",
						Repo: "github.com/acme/app", Team: "t1", Account: account})
					if c.off {
						f.Repos = append(f.Repos, machine.Repo{CommonDir: two.commonDir, Server: "https://old.example", Account: account, Move: "moved"})
					}
					return nil
				})
				b, _ := json.Marshal(login.Credential{Kind: "bearer", Token: "old-token", ID: "id-0"})
				must(t, secret.File(h.creds).Set(context.Background(), account, string(b)))
			}
			var owner, held *testRepo
			settle := func() {
				h.start()
				eventually(t, 30*time.Second, "one is held", func() bool {
					a, _ := h.pair(app, s.url())
					b, _ := h.pair(two, s.url())
					switch {
					case a.State == Held && b.State == Delivering:
						owner, held = two, app
					case b.State == Held && a.State == Delivering:
						owner, held = app, two
					default:
						return false
					}
					return true
				}, h.dump)
				h.stop()
			}
			settle()
			first := owner.name
			if c.only != "" && first != c.only {
				t.Fatalf("%s is sent", first)
			}
			settle()
			if owner.name != first {
				t.Fatalf("%s, then %s after a restart", first, owner.name)
			}
			if h.idOf(held.commonDir) != id || s.ended() != 0 {
				t.Fatalf("%d tokens ended", s.ended())
			}
		})
	}
}

func TestServeCloneRestoredOrLinkedGoesOn(t *testing.T) { // AC6
	t.Parallel()
	h, s, app := original(t)
	id := h.idOf(app.commonDir)
	backup := app.path + ".backup"
	shell(t, "cp", "-R", app.path, backup)
	must(t, os.RemoveAll(app.path))
	shell(t, "mv", backup, app.path)
	h.start()
	h.arrives(s, app.event(), 30*time.Second)
	h.stop()
	moved := h.mv(app, "elsewhere")
	shell(t, "ln", "-s", moved.path, app.path)
	moved.record(h.home)
	h.start()
	app.n = 300
	h.arrives(s, app.event(), 30*time.Second)
	if h.idOf(app.commonDir) != id || s.mints() != 1 || s.ended() != 0 {
		t.Fatalf("id %q, %d tokens, %d ended", h.idOf(app.commonDir), s.mints(), s.ended())
	}
}

func TestServeCloneNamedLoginHoldsTheOwner(t *testing.T) { // AC10, point 1
	t.Parallel()
	h, s, app := original(t)
	account := h.account(app, s)
	entry := h.entry(account)
	gone := filepath.Join(filepath.Dir(app.path), "gone", ".git")
	h.update(func(f *machine.File) error {
		// app's record names none, as after a killed uninstall: it joins next.
		for i := range f.Repos {
			f.Repos[i].Account = ""
		}
		f.Repos = append(f.Repos, machine.Repo{CommonDir: gone, Server: s.url(), Repo: "github.com/acme/app",
			Team: "t1", Account: account, On: true, Move: "moved"})
		return nil
	})
	asked, queued := s.count(""), app.event()
	h.start()
	h.heldFor(app, s, filepath.Dir(gone))
	if s.count("") != asked || s.has(queued) || s.ended() != 0 || h.entry(account) != entry {
		t.Fatalf("%d requests, %d ended", s.count("")-asked, s.ended())
	}
	h.stop()
	must(t, h.newID(app))
	h.start()
	h.arrives(s, queued, 30*time.Second)
	if s.ended() != 0 || h.entry(account) != entry {
		t.Fatalf("%d ended", s.ended())
	}
}

func TestServeCloneOffByALinkStaysOff(t *testing.T) { // AC10, point 2
	t.Parallel()
	h, s, app := original(t)
	h.update(func(f *machine.File) error {
		f.Repos[0].On = false
		return nil
	})
	moved := h.mv(app, "elsewhere")
	shell(t, "ln", "-s", moved.path, app.path)
	moved.record(h.home)
	asked, queued := s.count(""), moved.event()
	h.start()
	h.state(moved, s.url(), Off, 30*time.Second)
	time.Sleep(time.Second)
	if s.count("") != asked || s.has(queued) || s.ended() != 0 {
		t.Fatalf("%d requests", s.count("")-asked)
	}
}

func TestServeCloneSendsBesideADamagedFolder(t *testing.T) { // AC10, point 3
	t.Parallel()
	h, s := setup(t)
	app := h.unrecorded("app", origin("app"))
	h.cloneID(app, s)
	damaged := h.copyRepo(app, "damaged", origin("damaged"))
	write(t, state.ClaimPath(damaged.commonDir), "{", 0o600)
	damaged.record(h.home)
	app.record(h.home)
	h.start()
	h.arrives(s, app.event(), 30*time.Second)
}

// Before each request the claim is read again; nothing else wakes the pair.
func TestServeCloneGateReadsTheClaim(t *testing.T) { // AC2
	for name, c := range map[string]struct {
		state string
		spoil func(h *harness, common string)
	}{
		"held": {Held, func(h *harness, common string) {
			must(h.t, state.WriteClaim(common, state.Claim{ID: h.idOf(common), Path: filepath.Join(common, "elsewhere")}))
		}},
		"cannot tell": {Retrying, func(h *harness, common string) {
			must(h.t, os.Remove(state.ClaimPath(common)))
			must(h.t, os.Mkdir(state.ClaimPath(common), 0o700))
		}},
	} {
		t.Run(name, func(t *testing.T) {
			h, s := setup(t)
			app := h.repo("app", origin("app"))
			h.start()
			h.arrives(s, app.event(), 30*time.Second)
			claim, err := os.ReadFile(state.ClaimPath(app.commonDir))
			must(t, err)
			c.spoil(h, app.commonDir)
			queued := app.event()
			p := h.state(app, s.url(), c.state, 30*time.Second)
			time.Sleep(time.Second)
			if s.has(queued) || s.ended() != 0 {
				t.Fatal("sent")
			}
			if c.state != Retrying {
				return
			}
			eventually(t, 30*time.Second, "the file is named", func() bool {
				p, _ = h.pair(app, s.url())
				return p.State == Retrying && strings.Contains(p.Reason, state.ClaimPath(app.commonDir))
			}, h.dump)
			// Tried again by itself.
			must(t, os.Remove(state.ClaimPath(app.commonDir)))
			write(t, state.ClaimPath(app.commonDir), string(claim), 0o600)
			h.arrives(s, queued, 30*time.Second)
		})
	}
}

// movedApp is an app that delivered, was set up by arrange, and was moved.
func movedApp(t *testing.T, arrange func(h *harness, s, other *hq, app *testRepo)) (h *harness, s, other *hq, app, moved *testRepo) {
	t.Helper()
	h, s = setup(t)
	h.cfg.ConfigPath = h.configFile()
	other = h.second()
	app = h.repo("app", origin("app"))
	app.git("remote", "add", "upstream", origin("up"))
	h.start()
	first := app.event()
	h.arrives(s, first, 30*time.Second)
	h.arrives(other, first, 30*time.Second)
	h.stop()
	if arrange != nil {
		arrange(h, s, other, app)
	}
	moved = h.mv(app, "moved")
	moved.record(h.home)
	return h, s, other, app, moved
}

func (h *harness) records(common string) map[string]machine.Repo {
	h.t.Helper()
	f, err := machine.Load(h.machine)
	must(h.t, err)
	out := map[string]machine.Repo{}
	for _, r := range f.Repos {
		if r.CommonDir == common {
			out[r.Server] = r
		}
	}
	return out
}

func (h *harness) savedRemote(id string) string {
	h.t.Helper()
	saved, err := relayconf.ReadSaved(h.configFile(), "")
	must(h.t, err)
	return saved.Clones[id].Remote
}

func (h *harness) saveClone(id string, c relayconf.Clone) {
	h.t.Helper()
	must(h.t, relayconf.UpdateSaved(h.configFile(), "", func(s *relayconf.Saved) error {
		if s.Clones == nil {
			s.Clones = map[string]relayconf.Clone{}
		}
		s.Clones[id] = c
		return nil
	}))
}

// setRemote chooses remote in the record of app for every server, or for s.
func (h *harness) setRecords(common string, change func(*machine.Repo)) {
	h.update(func(f *machine.File) error {
		for i := range f.Repos {
			if f.Repos[i].CommonDir == common {
				change(&f.Repos[i])
			}
		}
		return nil
	})
}

func TestServeCloneNewIDCarriesTheChosenRemote(t *testing.T) { // AC7
	for name, c := range map[string]struct {
		configAt, record string // the path config.json has for the id: "moved" or "app"
		want             string
	}{
		"config.json, for this folder":   {configAt: "moved", record: "origin", want: "upstream"},
		"the record at the claimed path": {configAt: "app", record: "origin", want: "origin"},
		"config.json, for another path":  {configAt: "app", want: "upstream"},
	} {
		t.Run(name, func(t *testing.T) {
			h, s, _, app, moved := movedApp(t, func(h *harness, _, _ *hq, app *testRepo) {
				h.setRecords(app.commonDir, func(r *machine.Repo) { r.Remote = c.record })
			})
			id := h.idOf(moved.commonDir)
			path := map[string]string{"app": app.path, "moved": moved.path}[c.configAt]
			h.saveClone(id, relayconf.Clone{Path: path, Remote: "upstream"})
			original := h.records(app.commonDir)[s.url()]
			must(t, h.newID(moved))
			got := h.idOf(moved.commonDir)
			if h.savedRemote(got) != c.want || h.records(moved.commonDir)[s.url()].Remote != c.want {
				t.Fatalf("config %q, record %+v", h.savedRemote(got), h.records(moved.commonDir)[s.url()])
			}
			// The original's entry does not change, and no login is carried.
			if h.savedRemote(id) != "upstream" || h.records(app.commonDir)[s.url()] != original ||
				h.records(moved.commonDir)[s.url()].Account != "" {
				t.Fatalf("original %+v", h.records(app.commonDir)[s.url()])
			}
		})
	}
}

func TestServeCloneNewIDCarriesOff(t *testing.T) { // AC7
	for name, c := range map[string]struct {
		remote        string
		offAtTheFirst bool
		offAtBoth     bool
	}{
		"off at one of two":                      {},
		"off at one of two with a chosen remote": {remote: "upstream", offAtBoth: true},
	} {
		t.Run(name, func(t *testing.T) {
			h, s, other, _, moved := movedApp(t, func(h *harness, _, other *hq, app *testRepo) {
				h.setRecords(app.commonDir, func(r *machine.Repo) {
					r.Remote, r.On = c.remote, r.Server != other.url()
				})
			})
			must(t, h.newID(moved))
			r := h.records(moved.commonDir)
			if rec, has := r[other.url()]; !has || rec.On {
				t.Fatalf("records %+v", r)
			}
			if rec, has := r[s.url()]; c.offAtBoth && (!has || rec.On) || !c.offAtBoth && has && !rec.On {
				t.Fatalf("records %+v", r)
			}
			asked, askedOther := s.count(""), other.count("")
			h.start()
			h.state(moved, other.url(), Off, 30*time.Second)
			if c.offAtBoth {
				h.state(moved, s.url(), Off, 30*time.Second)
				if s.count("") != asked {
					t.Fatal("sent while off")
				}
			} else {
				h.arrives(s, moved.event(), 30*time.Second)
			}
			if other.count("") != askedOther {
				t.Fatal("sent while off")
			}
		})
	}
}

func TestServeCloneNewIDWithNoRecordOfTheOriginal(t *testing.T) { // AC7
	t.Parallel()
	h, s, app := original(t)
	two := h.copyRepo(app, "app2", origin("app2"))
	must(t, os.Remove(h.machine))
	h.allow(rule, s, "t1")
	h.login(s, "dev-token")
	done, err := NewID(context.Background(), h.machine, h.configFile(), two.path)
	must(t, err)
	if !strings.Contains(strings.Join(done.Notes, "\n"), "no record of the original") || len(h.records(two.commonDir)) != 0 {
		t.Fatalf("notes %q, records %+v", done.Notes, h.records(two.commonDir))
	}
}

func TestServeCloneNewIDKilledAndRunAgain(t *testing.T) { // AC7
	for n := 1; n <= 4; n++ {
		t.Run(fmt.Sprintf("after write %d", n), func(t *testing.T) {
			h, s, other, _, moved := movedApp(t, func(h *harness, _, other *hq, app *testRepo) {
				h.setRecords(app.commonDir, func(r *machine.Repo) {
					r.Remote, r.On = "upstream", r.Server != other.url()
				})
			})
			id := h.idOf(moved.commonDir)
			killed := errors.New("killed")
			afterNewIDWrite = func(i int) error {
				if i == n {
					return killed
				}
				return nil
			}
			t.Cleanup(func() { afterNewIDWrite = func(int) error { return nil } })
			if err := h.newID(moved); !errors.Is(err, killed) {
				t.Fatalf("new-id: %v", err)
			}
			afterNewIDWrite = func(int) error { return nil }
			if n < 4 {
				must(t, h.newID(moved))
			} else if err := h.newID(moved); err == nil || !strings.Contains(err.Error(), "nothing to do") {
				t.Fatalf("new-id again: %v", err)
			}
			got := h.idOf(moved.commonDir)
			claim, err := os.ReadFile(state.ClaimPath(moved.commonDir))
			must(t, err)
			if got == id || !strings.Contains(string(claim), got) || h.savedRemote(got) != "upstream" {
				t.Fatalf("id %q, claim %s, remote %q", got, claim, h.savedRemote(got))
			}
			for _, server := range []string{s.url(), other.url()} {
				if r := h.records(moved.commonDir)[server]; r.On || r.Remote != "upstream" || r.Account != "" {
					t.Fatalf("record %+v", r)
				}
			}
		})
	}
}

func TestServeCloneNewIDRefusesOrDoesNothing(t *testing.T) { // AC2
	t.Run("cannot tell", func(t *testing.T) {
		h, _, app := original(t)
		id := h.idOf(app.commonDir)
		must(t, os.Remove(state.ClaimPath(app.commonDir)))
		must(t, os.Mkdir(state.ClaimPath(app.commonDir), 0o700))
		err := h.newID(app)
		if err == nil || !strings.Contains(err.Error(), state.ClaimPath(app.commonDir)) || h.idOf(app.commonDir) != id {
			t.Fatalf("new-id: %v", err)
		}
	})
	t.Run("a lock of the folder is held", func(t *testing.T) {
		h, _, _, _, moved := movedApp(t, nil)
		id := h.idOf(moved.commonDir)
		d, err := state.Open(moved.commonDir, "https://old.example")
		must(t, err)
		unlock, err := d.Lock()
		must(t, err)
		defer func() { _ = unlock() }()
		if err := h.newID(moved); err == nil || !strings.Contains(err.Error(), "holds a lock") || h.idOf(moved.commonDir) != id {
			t.Fatalf("new-id: %v", err)
		}
	})
}

// A server with no record of the original gets one only if its rules allow the
// repo.
func TestServeCloneNewIDAddsNoServerWhoseRulesDoNotAllowTheRepo(t *testing.T) {
	for name, offAtOne := range map[string]bool{"on": false, "off at one": true} {
		t.Run(name, func(t *testing.T) {
			var third, fourth *hq
			h, _, other, _, moved := movedApp(t, func(h *harness, _, other *hq, app *testRepo) {
				h.setRecords(app.commonDir, func(r *machine.Repo) {
					r.Remote, r.On = "upstream", !offAtOne || r.Server != other.url()
				})
				third, fourth = newHQ(h.t), newHQ(h.t)
				h.allow("github.com/elsewhere/*", third, "t1")
				h.allow(rule, fourth, "t1")
			})
			must(t, h.newID(moved))
			r := h.records(moved.commonDir)
			if _, has := r[third.url()]; has {
				t.Errorf("a record for a server whose rules do not allow the repo: %+v", r)
			}
			if rec, has := r[fourth.url()]; !has || rec.On == offAtOne {
				t.Errorf("no record as carried for a server that allows the repo: %+v", r)
			}
			if _, has := r[other.url()]; !has {
				t.Errorf("records %+v", r)
			}
		})
	}
}

// An oidc server records its URL as the account, so no record names the id of
// app: a copy that is looked at first must not take it.
func TestServeCloneOnRecordKeepsTheID(t *testing.T) { // AC3
	t.Parallel()
	h, s := setup(t)
	s.mode = "oidc"
	h.oidcLogin(s, "access-1")
	h.cfg.ConfigPath = h.configFile()
	app := h.unrecorded("app", origin("app"))
	id := h.cloneID(app, s)
	h.record(s, app, func(r *machine.Repo) { r.Account = s.url() })
	app.record(h.home)
	two := h.copyRepo(app, "app2", origin("app2"))
	two.record(h.home)
	v := state.Settle(context.Background(), Places(h.home, h.machine, h.configFile(), nil), two.commonDir)
	if v.Standing != state.Held || v.Holder != app.commonDir {
		t.Fatalf("the copy, settled first: %+v", v)
	}
	queued := two.event()
	for range 2 {
		// So that held is not read from the run before.
		_ = os.Remove(StatusPath(h.machine))
		h.start()
		h.arrives(s, app.event(), 30*time.Second)
		h.heldFor(two, s, app.path)
		h.stop()
	}
	if s.has(queued) || len(s.carrying("acme/app2")) != 0 {
		t.Fatalf("sent for the copy: %v", s.carrying("acme/app2"))
	}
	if h.idOf(app.commonDir) != id || len(s.carrying(id)) == 0 || s.ended() != 0 {
		t.Fatalf("id %q then %q, %d tokens ended", id, h.idOf(app.commonDir), s.ended())
	}
}

// ownRemotes is an original and a copy of it that is held, with a record at
// "s" or "o" for each of app and own, which gives the remote it chose.
type ownRemotes struct {
	app, own map[string]string
	offAt    string // where the original is off
}

func (c ownRemotes) make(t *testing.T) (h *harness, servers map[string]*hq, app, two *testRepo) {
	t.Helper()
	h, s := setup(t)
	servers = map[string]*hq{"s": s, "o": h.second()}
	if _, third := c.app["t"]; third {
		servers["t"] = h.second()
	}
	app = h.unrecorded("app", origin("app"))
	for _, name := range []string{"upstream", "fork", "other", "third"} {
		app.git("remote", "add", name, origin(name))
	}
	id := h.cloneID(app, s)
	must(t, state.WriteClaim(app.commonDir, state.Claim{ID: id, Path: app.commonDir}))
	two = h.copyRepo(app, "app2", origin("app"))
	h.update(func(f *machine.File) error {
		for _, of := range []struct {
			r       *testRepo
			remotes map[string]string
		}{{app, c.app}, {two, c.own}} {
			for at, remote := range of.remotes {
				f.Repos = append(f.Repos, machine.Repo{CommonDir: of.r.commonDir, Server: servers[at].url(), Repo: "github.com/acme/app",
					Path: of.r.path, Remote: remote, On: of.r != app || at != c.offAt, Move: "moved"})
			}
		}
		return nil
	})
	return h, servers, app, two
}

func TestServeCloneNewIDKeepsItsOwnRemote(t *testing.T) { // AC4
	up := map[string]string{"s": "upstream", "o": "upstream"}
	none := map[string]string{"s": "", "o": ""}
	for name, c := range map[string]struct {
		ownRemotes
		savedAt, saved string            // config.json has saved for the id, for "app" or "two"
		want           map[string]string // the remote of each record of the copy
		entry          string            // the remote config.json gets for the new id
		printed        map[string]string // the servers whose remote is said to differ
		off            bool              // the copy is off at both
	}{
		"its own, not the original's": {ownRemotes: ownRemotes{app: up, own: map[string]string{"s": "fork"}},
			want: map[string]string{"s": "fork", "o": "fork"}, entry: "fork"},
		"config.json for the folder comes first": {ownRemotes: ownRemotes{app: up, own: map[string]string{"s": "fork"}},
			savedAt: "two", saved: "third",
			want: map[string]string{"s": "fork", "o": "third"}, entry: "third", printed: map[string]string{"s": "fork"}},
		"a record with none gets the one the folder chose": {ownRemotes: ownRemotes{app: up, own: map[string]string{"s": "", "o": "fork"}},
			want: map[string]string{"s": "fork", "o": "fork"}, entry: "fork"},
		"then the record at the claimed path": {ownRemotes: ownRemotes{app: up, own: map[string]string{"s": ""}},
			savedAt: "app", saved: "third",
			want: map[string]string{"s": "upstream", "o": "upstream"}, entry: "upstream"},
		"then config.json for the original": {ownRemotes: ownRemotes{app: none, own: map[string]string{"s": ""}},
			savedAt: "app", saved: "third",
			want: map[string]string{"s": "third", "o": "third"}, entry: "third"},
		"two own remotes and no other": {ownRemotes: ownRemotes{app: none, own: map[string]string{"s": "fork", "o": "other"}},
			want:    map[string]string{"s": "fork", "o": "other"},
			printed: map[string]string{"s": "fork", "o": "other"}},
		"two own remotes, and the order goes on": {ownRemotes: ownRemotes{app: up, own: map[string]string{"s": "fork", "o": "other"}},
			want: map[string]string{"s": "fork", "o": "other"}, entry: "upstream",
			printed: map[string]string{"s": "fork", "o": "other"}},
		"its own, and the original off at one": {ownRemotes: ownRemotes{app: none, own: map[string]string{"s": "fork"}, offAt: "o"},
			want: map[string]string{"s": "fork", "o": "fork"}, entry: "fork", off: true},
		"two own remotes, and the original off at one": {ownRemotes: ownRemotes{app: none, own: map[string]string{"s": "fork", "o": "other"}, offAt: "o"},
			want:    map[string]string{"s": "fork", "o": "other"},
			printed: map[string]string{"s": "fork", "o": "other"}, off: true},
		"no record to add where no remote is found": {ownRemotes: ownRemotes{app: map[string]string{"s": "", "o": "", "t": ""}, own: map[string]string{"s": "fork", "o": "other"}},
			want:    map[string]string{"s": "fork", "o": "other"},
			printed: map[string]string{"s": "fork", "o": "other"}},
	} {
		t.Run(name, func(t *testing.T) {
			h, servers, app, two := c.make(t)
			id := h.idOf(two.commonDir)
			if c.saved != "" {
				h.saveClone(id, relayconf.Clone{Path: map[string]string{"app": app.path, "two": two.path}[c.savedAt], Remote: c.saved})
			}
			before := h.records(app.commonDir)
			done, err := NewID(context.Background(), h.machine, h.configFile(), two.path)
			must(t, err)
			got := h.idOf(two.commonDir)
			records := h.records(two.commonDir)
			for at, server := range servers {
				want, ok := c.want[at] // none: the copy gets no record there
				if r, has := records[server.url()]; has != ok || ok && (r.Remote != want || r.On == c.off) {
					t.Errorf("%s: record %+v, want remote %q", at, r, want)
				}
				said := slices.ContainsFunc(done.Notes, func(n string) bool {
					return strings.Contains(n, server.url()) && strings.Contains(n, `"`)
				})
				if want := c.printed[at]; said != (want != "") || want != "" && !slices.ContainsFunc(done.Notes, func(n string) bool {
					return strings.Contains(n, server.url()) && strings.Contains(n, `"`+want+`"`)
				}) {
					t.Errorf("%s: notes %q", at, done.Notes)
				}
			}
			if got == id || h.savedRemote(got) != c.entry {
				t.Errorf("config.json has %q, want %q", h.savedRemote(got), c.entry)
			}
			if h.savedRemote(id) != c.saved || !maps.Equal(h.records(app.commonDir), before) {
				t.Errorf("the original changed: %+v", h.records(app.commonDir))
			}
		})
	}
}

func TestServeCloneNewIDOwnRemoteKilledAndRunAgain(t *testing.T) { // AC5
	for name, c := range map[string]struct {
		own   map[string]string
		want  map[string]string
		entry string
	}{
		"equal":        {map[string]string{"s": "fork", "o": "fork"}, map[string]string{"s": "fork", "o": "fork"}, "fork"},
		"different":    {map[string]string{"s": "fork", "o": "other"}, map[string]string{"s": "fork", "o": "other"}, "upstream"},
		"one and none": {map[string]string{"s": "fork", "o": ""}, map[string]string{"s": "fork", "o": "fork"}, "fork"},
	} {
		for n := 1; n <= 4; n++ {
			t.Run(fmt.Sprintf("%s, after write %d", name, n), func(t *testing.T) {
				h, servers, _, two := ownRemotes{app: map[string]string{"s": "upstream", "o": "upstream"}, own: c.own}.make(t)
				id := h.idOf(two.commonDir)
				killed := errors.New("killed")
				afterNewIDWrite = func(i int) error {
					if i == n {
						return killed
					}
					return nil
				}
				t.Cleanup(func() { afterNewIDWrite = func(int) error { return nil } })
				if err := h.newID(two); !errors.Is(err, killed) {
					t.Fatalf("new-id: %v", err)
				}
				afterNewIDWrite = func(int) error { return nil }
				if n < 4 {
					must(t, h.newID(two))
				} else if err := h.newID(two); err == nil || !strings.Contains(err.Error(), "nothing to do") {
					t.Fatalf("new-id again: %v", err)
				}
				got := h.idOf(two.commonDir)
				if got == id || h.savedRemote(got) != c.entry {
					t.Fatalf("id %q then %q, config.json has %q", id, got, h.savedRemote(got))
				}
				records := h.records(two.commonDir)
				for at, server := range servers {
					if r := records[server.url()]; r.Remote != c.want[at] {
						t.Fatalf("%s: record %+v", at, r)
					}
				}
			})
		}
	}
	// With no claim on the original, and no record or claim on the copy, a kill
	// must leave the original the id. Write 0 is the claim of the held copy.
	for name, n := range map[string]int{"after the claim": 0, "after write 1": 1, "after write 2": 2,
		"after write 3": 3, "after write 4": 4, "unbroken": -1} {
		t.Run("no claim and no record, "+name, func(t *testing.T) {
			h, s := setup(t)
			s.mode = "oidc"
			app := h.unrecorded("app", origin("app"))
			app.git("remote", "add", "upstream", origin("upstream"))
			id := h.cloneID(app, s)
			h.record(s, app, func(r *machine.Repo) { r.Account, r.Remote = s.url(), "upstream" })
			app.record(h.home)
			two := h.copyRepo(app, "app2", origin("app"))
			two.record(h.home)
			before := h.records(app.commonDir)
			places := Places(h.home, h.machine, h.configFile(), nil)
			if n >= 0 {
				killed := errors.New("killed")
				afterNewIDWrite = func(i int) error {
					if i == n {
						return killed
					}
					return nil
				}
				t.Cleanup(func() { afterNewIDWrite = func(int) error { return nil } })
				if err := h.newID(two); !errors.Is(err, killed) {
					t.Fatalf("new-id: %v", err)
				}
				afterNewIDWrite = func(int) error { return nil }
				v := state.Settle(context.Background(), places, two.commonDir)
				if n < 4 && (v.Standing != state.Held || v.Holder != app.commonDir) ||
					n == 4 && (v.Standing != state.Owner || v.ID == id) {
					t.Fatalf("the copy, settled first: %+v", v)
				}
				if v := state.Settle(context.Background(), places, app.commonDir); v.Standing != state.Owner || v.ID != id {
					t.Fatalf("the original: %+v", v)
				}
			}
			if n < 4 {
				must(t, h.newID(two))
			} else if err := h.newID(two); err == nil || !strings.Contains(err.Error(), "nothing to do") {
				t.Fatalf("new-id again: %v", err)
			}
			got := h.idOf(two.commonDir)
			if got == id || h.idOf(app.commonDir) != id || h.savedRemote(got) != "upstream" {
				t.Fatalf("ids %q and %q, config.json has %q", h.idOf(app.commonDir), got, h.savedRemote(got))
			}
			if r := h.records(two.commonDir)[s.url()]; r.Remote != "upstream" || !r.On || r.Account != "" {
				t.Fatalf("record %+v", r)
			}
			if !maps.Equal(h.records(app.commonDir), before) {
				t.Fatalf("the original changed: %+v", h.records(app.commonDir))
			}
		})
	}
}

// askedGit puts a git on PATH that, before it answers for the folder at path,
// notes whether the lock of machine.json is free, moves swap over machine.json if
// it is there, and then hangs if told to. It gives what was noted.
func (h *harness) askedGit(path, swap string, hang bool) func() []string {
	h.t.Helper()
	git, err := exec.LookPath("git")
	must(h.t, err)
	dir := h.t.TempDir()
	asked := filepath.Join(dir, "asked")
	after := ""
	if hang {
		after = "exec sleep 60"
	}
	write(h.t, filepath.Join(dir, "git"), fmt.Sprintf(`#!/bin/sh
case "$*" in *'%s'*)
	perl -MFcntl=:flock -e 'open(F, "+>>", $ARGV[0]) or die; print flock(F, LOCK_EX|LOCK_NB) ? "free\n" : "held\n"' '%s.lock' >> '%s'
	mv '%s' '%s' 2>/dev/null
	%s;;
esac
exec '%s' "$@"
`, path, h.machine, asked, swap, h.machine, after, git), 0o700)
	h.t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return func() []string {
		b, err := os.ReadFile(asked)
		must(h.t, err)
		return strings.Fields(string(b))
	}
}

// A copy with no claim, so new-id writes one, and config.json names one more
// folder, which git is asked about at each look.
func TestServeCloneNewIDAsksOtherFoldersWithoutTheLock(t *testing.T) {
	arrange := func(t *testing.T) (h *harness, app, two, far *testRepo) {
		h, s := setup(t)
		s.mode = "oidc"
		app = h.unrecorded("app", origin("app"))
		h.record(s, app, func(r *machine.Repo) { r.Account = s.url() })
		h.cloneID(app, s)
		app.record(h.home)
		two = h.copyRepo(app, "app2", origin("app"))
		two.record(h.home)
		far = h.unrecorded("far", origin("far"))
		other, err := state.NewCloneID()
		must(t, err)
		h.saveClone(other, relayconf.Clone{Path: far.path, Remote: "origin"})
		return h, app, two, far
	}
	t.Run("one that hangs", func(t *testing.T) {
		h, _, two, far := arrange(t)
		id := h.idOf(two.commonDir)
		asked := h.askedGit(far.path, filepath.Join(h.cfgDir, "none"), true)
		must(t, h.newID(two))
		if got := asked(); len(got) == 0 || slices.Contains(got, "held") {
			t.Fatalf("the lock of machine.json when git was asked: %v", got)
		}
		if h.idOf(two.commonDir) == id {
			t.Fatal("the copy has no id of its own")
		}
	})
	t.Run("the folders change after the first look", func(t *testing.T) {
		h, app, two, far := arrange(t)
		id := h.idOf(two.commonDir)
		// The original is turned off once new-id has read machine.json.
		on, err := os.ReadFile(h.machine)
		must(t, err)
		h.setRecords(app.commonDir, func(r *machine.Repo) { r.On = false })
		off := filepath.Join(h.cfgDir, "off")
		must(t, os.Rename(h.machine, off))
		must(t, os.WriteFile(h.machine, on, 0o600))
		h.askedGit(far.path, off, false)
		if err := h.newID(two); err == nil || !strings.Contains(err.Error(), "run rig-relay new-id again") {
			t.Fatalf("new-id: %v", err)
		}
		if h.idOf(two.commonDir) != id || h.savedRemote(id) != "" || len(h.records(two.commonDir)) != 0 {
			t.Fatalf("new-id wrote: id %q then %q, records %+v", id, h.idOf(two.commonDir), h.records(two.commonDir))
		}
	})
}
