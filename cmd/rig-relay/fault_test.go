package main

import (
	"context"
	"errors"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/AindriuB/rig-hq/internal/relay/machine"
	"github.com/AindriuB/rig-hq/internal/relay/multi"
	"github.com/AindriuB/rig-hq/internal/relay/relayconf"
	"github.com/AindriuB/rig-hq/internal/relay/repos"
	"github.com/AindriuB/rig-hq/internal/relay/secret"
	"github.com/AindriuB/rig-hq/internal/relay/state"
)

// recordAt is the record of e.repo for server.
func (e *ienv) recordAt(server string) (machine.Repo, bool) {
	e.t.Helper()
	return recordOf(e.machineFile(), e.common(e.repo), server)
}

func TestMachineCmdFaultUninstallTurnsOffAServerOfALoginStore(t *testing.T) { // AC1
	// Two servers known from their login stores; uninstall --repo, then an owner
	// rule at the second. With flags, --server names the first.
	for name, c := range map[string]struct {
		skip []string
		off  bool // recorded at the second server
		want string
	}{
		"no other server known": {skip: []string{"--server"}, off: true, want: multi.Off},
		"another server known":  {want: multi.Held},
	} {
		t.Run(name, func(t *testing.T) {
			e := newIenv(t)
			e.login()
			other := e.otherHQ() // known from its login store alone
			if saved := e.saved().Server; saved != "" {
				t.Fatalf("config.json names %s", saved)
			}
			e.listed(e.repo)
			args := append([]string{"uninstall", "--repo", e.repo}, e.bareFlags(c.skip...)...)
			if code, out, errOut := e.run("", args...); code != 0 {
				t.Fatalf("uninstall: %d %s %s", code, out, errOut)
			}
			r, ok := e.recordAt(other.url())
			if ok != c.off || r.On {
				t.Fatalf("records %+v", e.machineFile().Repos)
			}
			if r, ok := e.recordAt(e.server); !ok || r.On {
				t.Fatalf("not off at the first server: %+v", e.machineFile().Repos)
			}
			e.allowAt("github.com/Org/*", other.url())
			e.service()
			e.waitPair(e.repo, other.url(), c.want)
			if got := other.calls("POST", "/v1/events"); len(got) != 0 {
				t.Fatalf("sent %+v", got)
			}
		})
	}
}

// registered is the team of each repo registration that hq was asked for.
func registered(hq *hqFake) (teams []string) {
	for _, r := range hq.calls("POST", "/v1/repo-registrations") {
		_, after, _ := strings.Cut(r.Body, `team="`)
		team, _, _ := strings.Cut(after, `"`)
		teams = append(teams, team)
	}
	return teams
}

// The team that an older relay saved counts only at the server config.json
// names.
func TestMachineCmdFaultTheOldRelaysTeamCountsOnlyAtItsServer(t *testing.T) { // AC2
	// older is a clone of an older relay for server e.server and team alpha,
	// with a login at a second server.
	older := func(t *testing.T, saved string) (*ienv, *hqFake) {
		e := newIenv(t)
		e.hq.teams = []string{"alpha", "beta"}
		if saved == "A" {
			saved = e.server
		}
		e.oldInstall(saved, `,"team":"alpha"`)
		other := e.otherHQ()
		other.set(func() { other.teams = []string{"alpha", "beta"} })
		return e, other
	}
	status := func(e *ienv, server string) (string, []string) {
		_, out, _ := e.run("", "status", "--repo", e.repo, "--server", server, "--json",
			"--config", filepath.Join(e.cfgDir, "config.json"), "--rig", filepath.Join(e.bin, "rig"))
		r := report1(e.t, out)
		return r.Team, r.NextAction
	}
	forBeta := func(e *ienv, other *hqFake) {
		e.t.Helper()
		if got := registered(other); !slices.Equal(got, []string{"beta"}) {
			e.t.Errorf("registered for %q", got)
		}
		if r, _ := e.recordAt(other.url()); !r.On || r.Team != "beta" {
			e.t.Errorf("record %+v", r)
		}
	}
	for name, pattern := range map[string]string{"an owner rule": "github.com/Org/*", "a rule of the repo": orgRepo} {
		t.Run(name, func(t *testing.T) {
			e, other := older(t, "A")
			e.allowTeam(pattern, other.url(), "beta")
			if code, out, errOut := e.uninstallSaved(); code != 0 {
				t.Fatalf("uninstall: %d %s %s", code, out, errOut)
			}
			if r, ok := e.recordAt(other.url()); !ok || r.Team == "alpha" {
				t.Errorf("record %+v", r)
			}
			if r, _ := e.recordAt(e.server); r.Team != "alpha" {
				t.Errorf("record at the saved server %+v", r)
			}
			want := "rig-relay allow '" + orgRepo + "' --server '" + other.url() + "' --team 'beta'"
			team, next := status(e, other.url())
			if team != "beta" || len(next) != 1 || !strings.HasPrefix(next[0], want) {
				t.Errorf("status: team %q, next %q", team, next)
			}
			e.listed(e.repo)
			e.service()
			p := e.waitPair(e.repo, other.url(), multi.Off)
			if len(p.Commands) != 1 || !strings.HasPrefix(p.Commands[0], want) {
				t.Fatalf("status.json: %q", p.Commands)
			}
			if code, out, errOut := e.shown("", p.Commands[0]); code != 0 {
				t.Fatalf("%q: %d %s %s", p.Commands[0], code, out, errOut)
			}
			e.until("it is delivered", func() bool { return len(other.calls("POST", "/v1/events")) > 0 })
			forBeta(e, other)
		})
	}
	for name, off := range map[string]bool{"install": false, "install after uninstall": true} {
		t.Run(name, func(t *testing.T) {
			e, other := older(t, "A")
			e.allowTeam("github.com/Org/*", other.url(), "beta")
			if off {
				if code, out, errOut := e.uninstallSaved(); code != 0 {
					t.Fatalf("uninstall: %d %s %s", code, out, errOut)
				}
			}
			if team, _ := status(e, other.url()); team != "beta" {
				t.Errorf("status: team %q", team)
			}
			if code, out, errOut := e.installAt("", e.repo, other.url()); code != 0 {
				t.Fatalf("install: %d %s %s", code, out, errOut)
			}
			forBeta(e, other)
		})
	}
	for name, c := range map[string]struct {
		saved, want string
	}{"at the saved server": {"A", "alpha"}, "no saved server": {"", "beta"}} {
		t.Run(name, func(t *testing.T) {
			e, _ := older(t, c.saved)
			e.allowTeam("github.com/Org/*", e.server, "beta")
			if code, out, errOut := e.cli("uninstall", "--repo", e.repo); code != 0 {
				t.Fatalf("uninstall: %d %s %s", code, out, errOut)
			}
			if code, out, errOut := e.add(e.repo); code != 0 {
				t.Fatalf("install: %d %s %s", code, out, errOut)
			}
			if r, _ := e.recordAt(e.server); !r.On || r.Team != c.want {
				t.Errorf("record %+v", r)
			}
		})
	}
}

// uninstallBesideAMovedRepo makes a bare repo with a worktree at w, moves it
// after the worktree is removed and adds it again, so that two records name one
// login entry and one of them is not found. at makes what is then at w, before
// uninstall --repo w, and says the exit code and the git directory that is then
// recorded as off, if any. The moved repo must keep its login, unnamed.
func uninstallBesideAMovedRepo(t *testing.T, at func(e *ienv, w string) (exit int, off string)) {
	t.Helper()
	e := newIenv(t)
	e.login()
	root := e.real(t.TempDir())
	src, x, x2, w := filepath.Join(root, "src"), filepath.Join(root, "x.git"), filepath.Join(root, "x2.git"), filepath.Join(root, "w")
	e.git(root, "init", "-q", "-b", "main", src)
	e.git(src, "commit", "-q", "--allow-empty", "-m", "a")
	e.git(root, "clone", "-q", "--bare", src, x)
	e.git(x, "worktree", "add", "-q", w, "main")
	e.git(x, "remote", "set-url", "origin", "git@github.com:Org/X.git")
	if code, out, errOut := e.add(w); code != 0 {
		t.Fatalf("install x: %d %s %s", code, out, errOut)
	}
	e.git(x, "worktree", "remove", w)
	if err := os.Rename(x, x2); err != nil {
		t.Fatal(err)
	}
	e.addWithOwnID(x2)
	e.nameEntryOf(x, x2)
	var account string
	for _, r := range e.machineFile().Repos {
		if account != "" && r.Account != account {
			t.Fatalf("two entries: %+v", e.machineFile().Repos)
		}
		account = r.Account
	}
	if len(e.machineFile().Repos) != 2 || !strings.HasPrefix(account, "svc:") {
		t.Fatalf("records %+v", e.machineFile().Repos)
	}
	k, err := e.cred(account)
	if err != nil {
		t.Fatal(err)
	}
	exit, off := at(e, w)
	deletes := len(e.deletes())
	code, out, errOut := e.cli("uninstall", "--repo", w)
	if code != exit || len(e.deletes()) != deletes || !e.hasK(account) {
		t.Fatalf("exit %d, %d revokes, login kept %t: %s %s", code, len(e.deletes())-deletes, e.hasK(account), out, errOut)
	}
	cid, _, _ := strings.Cut(strings.TrimPrefix(account, "svc:"), "@")
	for _, moved := range []string{"github.com/Org/X", x, k.ID, cid} {
		if strings.Contains(out+errOut, moved) {
			t.Errorf("the moved repo is named by %q: %s%s", moved, out, errOut)
		}
	}
	// w gone, a guess is no "turned off".
	if exit == 1 && strings.Contains(out, "turned off:") {
		t.Errorf("out %s", out)
	}
	want := map[string]bool{x: true, x2: true} // by git directory: on
	if off != "" {
		want[off] = false
	}
	got := map[string]bool{}
	for _, r := range e.machineFile().Repos {
		got[filepath.Clean(r.CommonDir)] = r.On
	}
	if !maps.Equal(got, want) || len(e.machineFile().Repos) != len(want) {
		t.Errorf("records %+v, want on by git directory %v", e.machineFile().Repos, want)
	}
	sent := len(e.hq.calls("POST", "/v1/events"))
	_ = os.Remove(state.NewReader(x2, e.server).CursorPath())
	e.service()
	e.until("x2 delivers with its login", func() bool {
		return slices.ContainsFunc(e.hq.calls("POST", "/v1/events")[sent:], func(r hqReq) bool {
			return r.Token == k.Token && strings.Contains(r.Body, "github.com/Org/X")
		})
	})
}

// savedClone puts c in config.json as the clone of the first record's login, as
// an older relay left it.
func (e *ienv) savedClone(c relayconf.Clone) {
	e.t.Helper()
	cid, _, _ := strings.Cut(strings.TrimPrefix(e.machineFile().Repos[0].Account, "svc:"), "@")
	err := relayconf.UpdateSaved(filepath.Join(e.cfgDir, "config.json"), "", func(s *relayconf.Saved) error {
		s.Clones[cid] = c
		return nil
	})
	if err != nil {
		e.t.Fatal(err)
	}
}

func TestMachineCmdFaultUninstallOfANewCloneKeepsAMovedReposLogin(t *testing.T) { // AC3 (1), (2)
	for name, c := range map[string]struct{ cloneID, saved bool }{
		"no clone id": {},
		"a clone id":  {cloneID: true},
		// config.json of an older relay has the moved clone at the old path.
		"no clone id, a path an older relay saved": {saved: true},
	} {
		t.Run(name, func(t *testing.T) {
			uninstallBesideAMovedRepo(t, func(e *ienv, w string) (int, string) {
				n := e.newRepo(w, "N")
				off := filepath.Join(n, ".git")
				if c.saved {
					e.savedClone(relayconf.Clone{Path: w})
				}
				if !c.cloneID {
					return 0, off
				}
				dir, err := state.Open(filepath.Join(n, ".git"), e.server)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := dir.CloneID(); err != nil {
					t.Fatal(err)
				}
				return 0, off
			})
		})
	}
}

func TestMachineCmdFaultUninstallOfAGoneFolderKeepsAMovedReposLogin(t *testing.T) { // AC3 (3)
	for name, saved := range map[string]bool{
		"no saved path": false,
		// config.json of an older relay has the moved clone at the old path.
		"a path an older relay saved": true,
	} {
		t.Run(name, func(t *testing.T) {
			uninstallBesideAMovedRepo(t, func(e *ienv, w string) (int, string) {
				if _, err := os.Stat(w); !errors.Is(err, fs.ErrNotExist) {
					t.Fatalf("w is there: %v", err)
				}
				if !saved {
					return 0, ""
				}
				// Only config.json knows w: it is off by a guess, with a warning.
				e.savedClone(relayconf.Clone{Path: w})
				return 1, filepath.Join(w, ".git")
			})
		})
	}
}

// addWithOwnID adds a moved or copied clone, which is refused until new-id.
func (e *ienv) addWithOwnID(dir string) {
	e.t.Helper()
	if code, out, errOut := e.newID(dir); code != 0 {
		e.t.Fatalf("new-id %s: %d %s %s", dir, code, out, errOut)
	}
	if code, out, errOut := e.add(dir); code != 0 {
		e.t.Fatalf("install %s: %d %s %s", dir, code, out, errOut)
	}
}

// nameEntryOf has the record of the git directory old name the login entry that
// the record of from names.
func (e *ienv) nameEntryOf(old, from string) {
	e.t.Helper()
	r, ok := recordOf(e.machineFile(), from, e.server)
	if !ok || r.Account == "" {
		e.t.Fatalf("no login of %s: %+v", from, e.machineFile().Repos)
	}
	e.editMachine(func(f *machine.File) {
		for i := range f.Repos {
			if f.Repos[i].CommonDir == old {
				f.Repos[i].Account = r.Account
			}
		}
	})
}

// recordCopy writes the record of the copy at dir, as an install before the
// claim rule left it.
func (e *ienv) recordCopy(dir, key, account string) {
	e.t.Helper()
	e.editMachine(func(f *machine.File) {
		f.Repos = append(f.Repos, machine.Repo{CommonDir: e.common(dir), Repo: key, Server: e.server,
			On: true, Path: dir, Team: "t1", Account: account, Move: "moved"})
	})
}

// goneWorktreeWithACopy adds the bare repo x by a worktree at w, removes the
// worktree, copies x to x3 and adds that. account is the login entry both name.
func goneWorktreeWithACopy(t *testing.T) (e *ienv, x, x3, w, account string) {
	t.Helper()
	e = newIenv(t)
	e.login()
	root := e.real(t.TempDir())
	src := filepath.Join(root, "src")
	x, x3, w = filepath.Join(root, "x.git"), filepath.Join(root, "x3.git"), filepath.Join(root, "w")
	e.git(root, "init", "-q", "-b", "main", src)
	e.git(src, "commit", "-q", "--allow-empty", "-m", "a")
	e.git(root, "clone", "-q", "--bare", src, x)
	e.git(x, "worktree", "add", "-q", w, "main")
	e.git(x, "remote", "set-url", "origin", "git@github.com:Org/X.git")
	if code, out, errOut := e.add(w); code != 0 {
		t.Fatalf("install x: %d %s %s", code, out, errOut)
	}
	e.git(x, "worktree", "remove", w)
	if out, err := exec.Command("/bin/cp", "-R", x, x3).CombinedOutput(); err != nil {
		t.Fatalf("cp: %v %s", err, out)
	}
	e.addWithOwnID(x3)
	e.nameEntryOf(x, x3)
	before, _ := recordOf(e.machineFile(), x3, e.server)
	if old, _ := recordOf(e.machineFile(), x, e.server); old.Path != w || !strings.HasPrefix(before.Account, "svc:") || old.Account != before.Account {
		t.Fatalf("records %+v", e.machineFile().Repos)
	}
	return e, x, x3, w, before.Account
}

// Row 4b: the folder is gone, the repo that had it is still there, and a copy of
// it elsewhere uses its login.
func TestMachineCmdFaultUninstallOfAGoneWorktreeKeepsACopysLogin(t *testing.T) { // AC3
	e, x, x3, w, account := goneWorktreeWithACopy(t)
	k, err := e.cred(account)
	if err != nil {
		t.Fatal(err)
	}
	deletes := len(e.deletes())
	code, out, errOut := e.cli("uninstall", "--repo", w)
	if code != 0 || len(e.deletes()) != deletes || !e.hasK(account) {
		t.Errorf("exit %d, %d revokes, login kept %t: %s %s", code, len(e.deletes())-deletes, e.hasK(account), out, errOut)
	}
	if r, _ := recordOf(e.machineFile(), x3, e.server); !r.On || r.Account != account {
		t.Errorf("x3 record %+v", r)
	}
	e.wantOff(x)
	if strings.Contains(out+errOut, x3) {
		t.Errorf("the copy is named: %s%s", out, errOut)
	}
	sent := len(e.hq.calls("POST", "/v1/events"))
	_ = os.Remove(state.NewReader(x3, e.server).CursorPath())
	e.service()
	e.until("x3 delivers with its login", func() bool {
		return slices.ContainsFunc(e.hq.calls("POST", "/v1/events")[sent:], func(r hqReq) bool {
			return r.Token == k.Token && strings.Contains(r.Body, "github.com/Org/X")
		})
	})
}

// Row 4c: a repo that is off uses the login no longer, so the last uninstall of
// those that share it ends it.
func TestMachineCmdFaultUninstallOfTheLastRepoThatIsOnEndsTheLogin(t *testing.T) { // AC3
	for name, bare := range map[string]bool{"by the gone worktree": false, "by the repo": true} {
		t.Run(name, func(t *testing.T) {
			e, x, x3, w, account := goneWorktreeWithACopy(t)
			deletes := len(e.deletes())
			code, out, errOut := e.cli("uninstall", "--repo", x3)
			if code != 0 || len(e.deletes()) != deletes || !e.hasK(account) {
				t.Fatalf("x3: exit %d, %d revokes, login kept %t: %s %s", code, len(e.deletes())-deletes, e.hasK(account), out, errOut)
			}
			last := w
			if bare {
				last = x
			}
			code, out, errOut = e.cli("uninstall", "--repo", last)
			if n := len(e.deletes()) - deletes; code != 0 || n != 1 || !strings.Contains(out, "service token revoked") || e.hasK(account) {
				t.Errorf("exit %d, %d revokes, login kept %t: %s %s", code, n, e.hasK(account), out, errOut)
			}
		})
	}
}

// The moved repo's record names the gone folder too, as the old one does.
func TestMachineCmdFaultUninstallDoesNotNameTheOldGitDirectoryOfAMovedRepo(t *testing.T) { // AC3
	for name, tokenID := range map[string]bool{"no saved token id": false, "a saved token id": true} {
		t.Run(name, func(t *testing.T) {
			e := newIenv(t)
			e.login()
			root := e.real(t.TempDir())
			src, x, x2, w := filepath.Join(root, "src"), filepath.Join(root, "x.git"), filepath.Join(root, "x2.git"), filepath.Join(root, "w")
			e.git(root, "init", "-q", "-b", "main", src)
			e.git(src, "commit", "-q", "--allow-empty", "-m", "a")
			e.git(root, "clone", "-q", "--bare", src, x)
			e.git(x, "remote", "set-url", "origin", "git@github.com:Org/X.git")
			add := func(dir string) {
				t.Helper()
				e.git(dir, "worktree", "add", "-q", w, "main")
				if code, out, errOut := e.add(w); code != 0 {
					t.Fatalf("install: %d %s %s", code, out, errOut)
				}
				e.git(dir, "worktree", "remove", w)
			}
			add(x)
			if err := os.Rename(x, x2); err != nil {
				t.Fatal(err)
			}
			if code, out, errOut := e.newID(x2); code != 0 {
				t.Fatalf("new-id: %d %s %s", code, out, errOut)
			}
			add(x2)
			e.nameEntryOf(x, x2)
			r := e.machineFile().Repos
			if len(r) != 2 || r[0].Account != r[1].Account || r[0].Path != w || r[1].Path != w {
				t.Fatalf("records %+v", r)
			}
			if tokenID {
				k, err := e.cred(r[0].Account)
				if err != nil {
					t.Fatal(err)
				}
				e.savedClone(relayconf.Clone{Path: w, ServiceTokenID: k.ID})
			}
			deletes := len(e.deletes())
			code, out, errOut := e.cli("uninstall", "--repo", w)
			if n := len(e.deletes()) - deletes; code != 0 || n != 1 || strings.Count(out, "service token revoked") != 1 {
				t.Errorf("exit %d, %d revokes: %s %s", code, n, out, errOut)
			}
			if all := out + errOut; strings.Count(all, "also ") != 1 || strings.Contains(all, x) {
				t.Errorf("the old git directory is named: %s", all)
			}
		})
	}
}

// Every install --repo shown for a recorded repo carries its --environment
// label.
func TestMachineCmdFaultAShownInstallKeepsTheEnvironmentLabel(t *testing.T) { // AC5
	const label = "lab-bench"
	// labelled adds e.repo with the label; kind as for apart, or "".
	labelled := func(t *testing.T, kind string) *ienv {
		e := newIenv(t)
		if kind != "" {
			e.apart(kind)
		}
		e.login()
		e.listed(e.repo)
		if code, out, errOut := e.add(e.repo, "--environment", label); code != 0 {
			t.Fatalf("install: %d %s %s", code, out, errOut)
		}
		return e
	}
	// runKeeps runs command as shown and waits for an event with the label.
	runKeeps := func(e *ienv, command string) {
		e.t.Helper()
		sent := len(e.hq.calls("POST", "/v1/events"))
		e.rescan(e.repo)
		if code, out, errOut := e.shown("", command); code != 0 {
			e.t.Fatalf("%q: %d %s %s", command, code, out, errOut)
		}
		e.until("an event is sent", func() bool { return len(e.hq.calls("POST", "/v1/events")) > sent })
		for _, r := range e.hq.calls("POST", "/v1/events")[sent:] {
			if !strings.Contains(r.Body, `"`+label+`"`) {
				e.t.Errorf("after %q: %s", command, r.Body)
			}
		}
	}
	// line is the line of out that has install --repo.
	line := func(t *testing.T, out string) string {
		for _, l := range strings.Split(out, "\n") {
			if i := strings.Index(l, "install --repo "); i >= 0 {
				if j := strings.LastIndex(l[:i], "rig"); j >= 0 {
					return l[j:]
				}
			}
		}
		t.Fatalf("no install command: %s", out)
		return ""
	}
	keeps := func(t *testing.T, command string) {
		if !strings.Contains(command, " --environment '"+label+"'") {
			t.Errorf("no label: %q", command)
		}
	}
	t.Run("a refused token", func(t *testing.T) {
		e := labelled(t, "")
		e.hq.set(func() {
			for _, id := range e.hq.svc {
				e.hq.revoked[id] = true
			}
		})
		e.rescan(e.repo)
		e.service()
		p := e.waitPair(e.repo, e.server, multi.SignInRequired)
		if len(p.Commands) != 1 {
			t.Fatalf("commands %q", p.Commands)
		}
		keeps(t, p.Commands[0])
		runKeeps(e, p.Commands[0])
	})
	// status --repo's other next step: the repo is on and the service is gone.
	t.Run("status --repo with no service", func(t *testing.T) {
		e := labelled(t, "")
		if code, out, errOut := e.cli("uninstall"); code != 0 {
			t.Fatalf("uninstall: %d %s %s", code, out, errOut)
		}
		next := e.statusNext()
		if len(next) != 1 {
			t.Fatalf("next %q", next)
		}
		keeps(t, next[0])
		runKeeps(e, next[0])
	})
	for _, from := range []string{"status --repo", "status.json"} {
		t.Run("renamed, "+from, func(t *testing.T) {
			e := labelled(t, "")
			if code, out, errOut := e.cli("uninstall", "--repo", e.repo); code != 0 {
				t.Fatalf("uninstall: %d %s %s", code, out, errOut)
			}
			e.git(e.repo, "remote", "set-url", "origin", "git@github.com:Org/Renamed.git")
			e.service()
			var command string
			if from == "status.json" {
				p := e.waitPair(e.repo, e.server, multi.Off)
				command = p.Commands[len(p.Commands)-1]
			} else {
				_, out, _ := e.cli("status", "--repo", e.repo, "--json")
				r := report1(t, out)
				command = r.NextAction[len(r.NextAction)-1]
			}
			keeps(t, command)
			runKeeps(e, command)
		})
	}
	t.Run("install --scan", func(t *testing.T) {
		e := labelled(t, "")
		e.git(e.repo, "commit", "-q", "--allow-empty", "-m", "x")
		e.git(e.repo, "update-ref", "refs/rig/tasks/t-1", "HEAD")
		if code, out, errOut := e.cli("uninstall", "--repo", e.repo); code != 0 {
			t.Fatalf("uninstall: %d %s %s", code, out, errOut)
		}
		scan := func() string {
			code, out, errOut := e.cli("install", "--scan", filepath.Dir(e.repo), "--rig", filepath.Join(e.bin, "rig"))
			if code != 0 {
				t.Fatalf("scan: %d %s %s", code, out, errOut)
			}
			return line(t, out)
		}
		keeps(t, scan()) // held as turned off
		old := repos.TempRoots
		repos.TempRoots = []string{os.TempDir(), "/tmp", "/private/tmp", "/private/var/folders", "/var/folders"}
		defer func() { repos.TempRoots = old }()
		keeps(t, scan()) // held as a temporary repo
	})
	t.Run("uninstall of a folder that is gone", func(t *testing.T) {
		e := labelled(t, "separate") // its git directory is not under the folder
		if err := os.Rename(e.repo, e.repo+".away"); err != nil {
			t.Fatal(err)
		}
		code, out, errOut := e.cli("uninstall", "--repo", e.repo)
		if code != 0 {
			t.Fatalf("uninstall: %d %s %s", code, out, errOut)
		}
		keeps(t, line(t, out))
	})
}

func TestMachineCmdFaultUninstallOfADeletedBareRepoNamesNoOther(t *testing.T) { // AC6
	e := newIenv(t)
	e.login()
	root := t.TempDir()
	src, x := filepath.Join(root, "src"), filepath.Join(root, "x.git")
	e.git(root, "init", "-q", "-b", "main", src)
	e.git(src, "commit", "-q", "--allow-empty", "-m", "a")
	e.git(root, "clone", "-q", "--bare", src, x)
	e.git(x, "remote", "set-url", "origin", "git@github.com:Org/X.git")
	if code, out, errOut := e.add(x); code != 0 {
		t.Fatalf("install: %d %s %s", code, out, errOut)
	}
	if err := os.RemoveAll(x); err != nil {
		t.Fatal(err)
	}
	code, out, errOut := e.cli("uninstall", "--repo", x)
	if code != 0 || strings.Count(out, "turned off") != 1 || strings.Contains(out, "also ") {
		t.Fatalf("exit %d %s %s", code, out, errOut)
	}
}

// offThenRenamed adds e.repo, turns it off and gives its origin another key,
// with rename before the uninstall or after it.
func offThenRenamed(t *testing.T, renameFirst bool) *ienv {
	t.Helper()
	e := newIenv(t)
	e.login()
	if code, out, errOut := e.add(e.repo); code != 0 {
		t.Fatalf("install: %d %s %s", code, out, errOut)
	}
	rename := func() { e.git(e.repo, "remote", "set-url", "origin", "git@github.com:Org2/B.git") }
	if renameFirst {
		rename()
	}
	if code, out, errOut := e.cli("uninstall", "--repo", e.repo); code != 0 {
		t.Fatalf("uninstall: %d %s %s", code, out, errOut)
	}
	if !renameFirst {
		rename()
	}
	return e
}

// statusNext is the next steps of status --repo.
func (e *ienv) statusNext() []string {
	e.t.Helper()
	_, out, _ := e.cli("status", "--repo", e.repo, "--json")
	return report1(e.t, out).NextAction
}

// With no team, allow cannot be shown as a command to run.
func TestMachineCmdFaultAnOffRepoWithNoTeamIsShownInstall(t *testing.T) { // AC4 (1)
	e := offThenRenamed(t, true)
	if next := e.statusNext(); len(next) != 1 || !strings.HasPrefix(next[0], "rig-relay install --repo ") {
		t.Errorf("status --repo: %q", next)
	}
	e.service()
	if p := e.waitPair(e.repo, e.server, multi.Off); len(p.Commands) != 1 || !strings.HasPrefix(p.Commands[0], "rig-relay install --repo ") {
		t.Errorf("status.json: %q", p.Commands)
	}
}

// allow turns on a record of the key of now only, so it is not shown for one of
// an older key.
func TestMachineCmdFaultAnOffRecordOfAnOldKeyIsShownInstall(t *testing.T) { // AC4 (2)
	e := offThenRenamed(t, false)
	e.allow("github.com/Org2/*")
	next := e.statusNext()
	if len(next) != 1 || !strings.HasPrefix(next[0], "rig-relay install --repo ") {
		t.Fatalf("status --repo: %q", next)
	}
	if code, out, errOut := e.shown("", next[0]); code != 0 || !e.record().On {
		t.Fatalf("%q: %d %s %s %+v", next[0], code, out, errOut, e.record())
	}
}

func TestMachineCmdFaultUninstallRevokesOnceForAGitDirectoryMovedApart(t *testing.T) { // AC8 (1)
	e := newIenv(t)
	g1 := e.apart("separate")
	e.login()
	if code, out, errOut := e.add(e.repo); code != 0 {
		t.Fatalf("install: %d %s %s", code, out, errOut)
	}
	cid, _, _ := strings.Cut(strings.TrimPrefix(e.records()[0].Account, "svc:"), "@")
	// As an older relay left it: the token's id in config.json.
	k, err := e.cred(e.records()[0].Account)
	if err != nil {
		t.Fatal(err)
	}
	err = relayconf.UpdateSaved(filepath.Join(e.cfgDir, "config.json"), "", func(s *relayconf.Saved) error {
		s.Clones[cid] = relayconf.Clone{Path: e.repo, ServiceTokenID: k.ID}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	e.git(e.repo, "init", "-q", "--separate-git-dir="+filepath.Join(t.TempDir(), "two.git"))
	if _, err := os.Stat(g1); !errors.Is(err, fs.ErrNotExist) || len(e.records()) != 1 {
		t.Fatalf("G1 %v, records %+v", err, e.records())
	}
	if code, out, errOut := e.newID(e.repo); code != 0 {
		t.Fatalf("new-id: %d %s %s", code, out, errOut)
	}
	deletes := len(e.deletes())
	code, out, errOut := e.cli("uninstall", "--repo", e.repo)
	if n := len(e.deletes()) - deletes; code != 0 || n != 1 || strings.Count(out, "service token revoked") != 1 {
		t.Fatalf("exit %d, %d revokes: %s %s", code, n, out, errOut)
	}
}

func TestMachineCmdFaultUninstallDoesNotNameARepoThatWasOff(t *testing.T) { // AC8 (2)
	e := newIenv(t)
	e.apart("separate")
	e.login()
	for _, c := range [][]string{{"install", "--rig", filepath.Join(e.bin, "rig")}, {"uninstall"}} {
		if code, out, errOut := e.cli(c[0], append([]string{"--repo", e.repo}, c[1:]...)...); code != 0 {
			t.Fatalf("%v: %d %s %s", c, code, out, errOut)
		}
	}
	other := e.otherHQ()
	e.allowAt("github.com/Org/*", other.url())
	if err := os.RemoveAll(e.repo); err != nil {
		t.Fatal(err)
	}
	code, out, errOut := e.cli("uninstall", "--repo", e.repo)
	if r := e.machineFile().Repos; code != 0 || len(r) != 2 || strings.Contains(out, "also turned off") {
		t.Fatalf("exit %d, records %+v: %s %s", code, r, out, errOut)
	}
}

// wantOff fails unless git directory dir has a record and each one is off.
func (e *ienv) wantOff(dir string) {
	e.t.Helper()
	n := 0
	for _, r := range e.machineFile().Repos {
		if filepath.Clean(r.CommonDir) == dir {
			n++
			if r.On {
				e.t.Errorf("on: %+v", r)
			}
		}
	}
	if n == 0 {
		e.t.Errorf("no record of %s: %+v", dir, e.machineFile().Repos)
	}
}

// olderMoved is a clone that an older relay saved at w, then moved and added at
// a second server, so that only config.json knows w.
type olderMoved struct {
	*ienv
	other *hqFake
	w     string
	a, b  string // the login entry at e.server and at other
}

// newOlderMoved saves server, "A" for e.server, and tokenID in config.json. With
// "B" for tokenID, the entry at other holds old-id and config.json does too.
func newOlderMoved(t *testing.T, server, tokenID string) olderMoved {
	t.Helper()
	e := newIenv(t)
	e.repo = e.real(e.repo)
	if server == "A" {
		server = e.server
	}
	record := ""
	if tokenID != "" {
		record = `,"service_token_id":"old-id"`
	}
	m := olderMoved{ienv: e, w: e.repo}
	m.a = e.oldInstall(server, record)
	if err := os.Rename(m.w, m.w+"2"); err != nil {
		t.Fatal(err)
	}
	m.other = e.otherHQ()
	if code, out, errOut := e.installAt("", m.w+"2", m.other.url()); code != 0 {
		t.Fatalf("install at b: %d %s %s", code, out, errOut)
	}
	cid, _, _ := strings.Cut(strings.TrimPrefix(m.a, "svc:"), "@")
	m.b = svcAccount(m.other.url(), cid)
	if tokenID == "B" {
		k, err := e.cred(m.b)
		if err != nil {
			t.Fatal(err)
		}
		e.setK(m.b, `{"kind":"bearer","token":"`+k.Token+`","id":"old-id"}`)
	}
	if got := e.saved(); got.Server != server || got.Clones[cid].Path != m.w || !e.hasK(m.a) || !e.hasK(m.b) {
		t.Fatalf("saved %+v", got)
	}
	return m
}

// uninstallW runs uninstall --repo w, with --server other if named.
func (m olderMoved) uninstallW(named bool) (int, string, string) {
	m.t.Helper()
	args := append([]string{"uninstall", "--repo", m.w}, m.bareFlags("--server")...)
	if named {
		args = append(args, "--server", m.other.url())
	}
	return m.run("", args...)
}

// check fails unless uninstall exits with code, leaves the login at other alone,
// records w/.git as off and, as revoked says, revoked old-id at e.server.
func (m olderMoved) check(named bool, code int, revoked, printed bool) {
	m.t.Helper()
	got, out, errOut := m.uninstallW(named)
	if got != code {
		m.t.Errorf("exit %d, want %d: %s %s", got, code, out, errOut)
	}
	dels := m.deletes()
	if revoked && (len(dels) != 1 || !strings.HasSuffix(dels[0].Path, "/old-id") || m.hasK(m.a)) {
		m.t.Errorf("not revoked at a: %+v %s %s", dels, out, errOut)
	}
	if !revoked && len(dels) != 0 {
		m.t.Errorf("revoked at a: %+v", dels)
	}
	if d := m.other.calls("DELETE", "/v1/relay-tokens/"); len(d) != 0 || !m.hasK(m.b) {
		m.t.Errorf("the login at b ended: %+v", d)
	}
	if strings.Contains(out+errOut, "old-id") != printed {
		m.t.Errorf("old-id printed, want %t: %s %s", printed, out, errOut)
	}
	// w is the only clone, so none is listed with the command just run.
	if strings.Contains(out+errOut, "may still be live") {
		m.t.Errorf("w is listed as another clone: %s %s", out, errOut)
	}
	m.wantOff(filepath.Join(m.w, ".git"))
}

// A copy and a move look the same: w, away, is off even with its login named by
// a copy.
func TestMachineCmdFaultUninstallOfACopiedAwayCloneRecordsItOff(t *testing.T) { // T2, row 7
	e := newIenv(t)
	e.repo = e.real(e.repo)
	account := e.oldInstall(e.server, "")
	w, c := e.repo, filepath.Join(e.real(t.TempDir()), "c")
	if out, err := exec.Command("/bin/cp", "-R", w, c).CombinedOutput(); err != nil {
		t.Fatalf("cp: %v %s", err, out)
	}
	e.git(c, "remote", "set-url", "origin", "git@github.com:Org/C.git") // tells its events from w's
	e.recordCopy(c, "github.com/Org/C", account)
	if err := os.Rename(w, w+".away"); err != nil {
		t.Fatal(err)
	}
	if code, out, errOut := e.uninstallSaved(); code != 1 {
		t.Errorf("uninstall: %d %s %s", code, out, errOut)
	}
	e.wantOff(filepath.Join(w, ".git"))
	if err := os.Rename(w+".away", w); err != nil {
		t.Fatal(err)
	}
	e.allow("github.com/Org/*")
	e.listed(w)
	e.service()
	var p multi.Pair
	e.until("w is settled", func() bool {
		s, err := multi.ReadStatus(filepath.Join(e.cfgDir, "status.json"))
		if err != nil {
			return false
		}
		i := slices.IndexFunc(s.Pairs, func(p multi.Pair) bool {
			return p.CommonDir == filepath.Join(w, ".git") && (p.State == multi.Off || len(p.Commands) > 0)
		})
		if i >= 0 {
			p = s.Pairs[i]
		}
		return i >= 0
	})
	if len(p.Commands) > 0 && strings.Contains(p.Commands[0], "new-id") {
		if code, out, errOut := e.shown("", p.Commands[0]); code != 0 {
			t.Fatalf("%q: %d %s %s", p.Commands[0], code, out, errOut)
		}
	}
	e.waitPair(w, e.server, multi.Off)
	if slices.Contains(e.sent(), orgRepo) {
		t.Errorf("w was sent: %v", e.sent())
	}
}

// The saved token is of the server config.json names, whatever --server names.
func TestMachineCmdFaultUninstallRevokesASavedTokenAtItsServer(t *testing.T) { // T3, row 8
	for name, down := range map[string]bool{"the server answers": false, "the server is down": true} {
		t.Run(name, func(t *testing.T) {
			m := newOlderMoved(t, "A", "A")
			if down {
				m.hqDown(true)
				code, out, errOut := m.uninstallW(true)
				if code != 1 || !strings.Contains(errOut, "old-id") || !m.hasK(m.a) {
					t.Fatalf("%d %s %s", code, out, errOut)
				}
				return
			}
			m.check(true, 1, true, false)
		})
	}
}

// savedNowhere is rows 9, 10, 15 and 16: config.json names no server, so the
// saved id alone says whose token it is.
var savedNowhere = map[string]struct {
	tokenID        string
	named, printed bool
}{
	"another id, --server":  {tokenID: "A", named: true, printed: true},
	"another id":            {tokenID: "A", printed: true},
	"the id at b, --server": {tokenID: "B", named: true},
	"the id at b":           {tokenID: "B"},
	"no saved id, --server": {named: true},
}

func TestMachineCmdFaultUninstallOfAnAwayCloneSavedForNoServer(t *testing.T) { // T4, rows 9, 10
	for name, c := range savedNowhere {
		t.Run(name, func(t *testing.T) {
			newOlderMoved(t, "", c.tokenID).check(c.named, 1, false, c.printed)
		})
	}
}

// The saved id is the login of the live repo at b, so it is not sent to a, which
// has no entry.
func TestMachineCmdFaultUninstallDoesNotRevokeALiveSavedIDElsewhere(t *testing.T) {
	m := newOlderMoved(t, "", "B")
	if err := secret.File(m.store).Delete(context.Background(), m.a); err != nil {
		t.Fatal(err)
	}
	args := append([]string{"uninstall", "--repo", m.w, "--server", m.server}, m.bareFlags("--server")...)
	code, out, errOut := m.run("", args...)
	if code != 1 || len(m.deletes()) != 0 || len(m.other.calls("DELETE", "/v1/relay-tokens/")) != 0 || !m.hasK(m.b) {
		t.Errorf("exit %d, deletes at a %+v: %s %s", code, m.deletes(), out, errOut)
	}
}

// config.json names a, and --server names b.
func TestMachineCmdFaultUninstallWithServerElsewhere(t *testing.T) {
	e := newIenv(t)
	e.repo = e.real(e.repo)
	a := e.oldInstall(e.server, "") // no saved id
	other := e.otherHQ()
	run := func(path string) (int, string, string) {
		args := append([]string{"uninstall", "--repo", path, "--server", other.url()}, e.bareFlags("--server")...)
		return e.run("", args...)
	}
	// The token of another clone is read at a, to be listed.
	code, out, errOut := run(filepath.Join(t.TempDir(), "gone"))
	if code != 0 || !strings.Contains(errOut, "old-id") || !e.hasK(a) {
		t.Errorf("not listed: %d %s %s", code, out, errOut)
	}
	// An entry at b that no repo names ends with the clone's folder.
	cid, _, _ := strings.Cut(strings.TrimPrefix(a, "svc:"), "@")
	b := svcAccount(other.url(), cid)
	other.mu.Lock()
	other.svc["svc-b"] = "b-id"
	other.mu.Unlock()
	e.setK(b, `{"kind":"bearer","token":"svc-b","id":"b-id"}`)
	if err := os.Rename(e.repo, e.repo+".away"); err != nil {
		t.Fatal(err)
	}
	code, out, errOut = run(e.repo)
	if d := other.calls("DELETE", "/v1/relay-tokens/"); len(d) != 1 || !strings.HasSuffix(d[0].Path, "/b-id") || e.hasK(b) {
		t.Errorf("not revoked at b: %d %+v %s %s", code, d, out, errOut)
	}
}

func TestMachineCmdFaultUninstallOfANewCloneWhereASavedOneWas(t *testing.T) { // T5, rows 14, 15, 16
	for name, named := range map[string]bool{"saved for a server": false, "saved for a server, --server": true} {
		t.Run(name, func(t *testing.T) {
			m := newOlderMoved(t, "A", "A")
			m.newRepo(m.w, "N")
			m.check(named, 0, true, false)
		})
	}
	for name, c := range savedNowhere {
		t.Run(name, func(t *testing.T) {
			m := newOlderMoved(t, "", c.tokenID)
			m.newRepo(m.w, "N")
			code := 0
			if c.printed {
				code = 1
			}
			m.check(c.named, code, false, c.printed)
			m.check(c.named, code, false, c.printed) // the same again
		})
	}
}

// The record of the folder itself is turned off, though a moved repo names its
// login.
func TestMachineCmdFaultUninstallTurnsOffTheFoldersOwnRecord(t *testing.T) { // T6, row 2
	e := newIenv(t)
	e.repo = e.real(e.repo)
	e.login()
	w, w2 := e.repo, e.repo+"2"
	if code, out, errOut := e.add(w); code != 0 {
		t.Fatalf("install: %d %s %s", code, out, errOut)
	}
	if err := os.Rename(w, w2); err != nil {
		t.Fatal(err)
	}
	e.addWithOwnID(w2)
	e.nameEntryOf(filepath.Join(w, ".git"), filepath.Join(w2, ".git"))
	moved, _ := recordOf(e.machineFile(), filepath.Join(w2, ".git"), e.server)
	account := moved.Account
	k, err := e.cred(account)
	if err != nil {
		t.Fatal(err)
	}
	deletes := len(e.deletes())
	code, out, errOut := e.cli("uninstall", "--repo", w)
	if code != 0 || !strings.Contains(out, "turned off: "+w+"\n") || len(e.deletes()) != deletes || !e.hasK(account) {
		t.Errorf("exit %d, %d revokes: %s %s", code, len(e.deletes())-deletes, out, errOut)
	}
	e.wantOff(filepath.Join(w, ".git"))
	sent := len(e.hq.calls("POST", "/v1/events"))
	_ = os.Remove(state.NewReader(filepath.Join(w2, ".git"), e.server).CursorPath())
	e.service()
	e.until("w2 delivers with its login", func() bool {
		return slices.ContainsFunc(e.hq.calls("POST", "/v1/events")[sent:], func(r hqReq) bool { return r.Token == k.Token })
	})
}

// A saved clone that moved to a repo that is there is not listed as maybe live.
func TestMachineCmdFaultUninstallElsewhereDoesNotListAMovedClonesToken(t *testing.T) { // T7
	e := newIenv(t)
	e.repo = e.real(e.repo)
	account := e.oldInstall(e.server, `,"service_token_id":"old-id"`)
	z, z2 := e.repo, e.repo+"2"
	if err := os.Rename(z, z2); err != nil {
		t.Fatal(err)
	}
	if code, out, errOut := e.add(z2); code != 0 {
		t.Fatalf("install: %d %s %s", code, out, errOut)
	}
	if got := e.saved().Clones; len(got) != 1 || !e.hasK(account) {
		t.Fatalf("saved %+v", got)
	}
	code, out, errOut := e.cli("uninstall", "--repo", filepath.Join(t.TempDir(), "gone"))
	cid, _, _ := strings.Cut(strings.TrimPrefix(account, "svc:"), "@")
	if code != 0 || !strings.Contains(errOut, "no install found") || strings.Contains(out+errOut, "old-id") || strings.Contains(out+errOut, cid) {
		t.Errorf("%d %s %s", code, out, errOut)
	}
}
