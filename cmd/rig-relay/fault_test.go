package main

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/AindriuB/rig-hq/internal/relay/machine"
	"github.com/AindriuB/rig-hq/internal/relay/multi"
	"github.com/AindriuB/rig-hq/internal/relay/relayconf"
	"github.com/AindriuB/rig-hq/internal/relay/repos"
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
// uninstall --repo w. The moved repo must keep its login, unnamed.
func uninstallBesideAMovedRepo(t *testing.T, at func(e *ienv, w string)) {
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
	if code, out, errOut := e.add(x2); code != 0 {
		t.Fatalf("install x2: %d %s %s", code, out, errOut)
	}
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
	at(e, w)
	deletes := len(e.deletes())
	code, out, errOut := e.cli("uninstall", "--repo", w)
	if code != 0 || len(e.deletes()) != deletes || !e.hasK(account) {
		t.Fatalf("exit %d, %d revokes, login kept %t: %s %s", code, len(e.deletes())-deletes, e.hasK(account), out, errOut)
	}
	if all := out + errOut; strings.Contains(all, "github.com/Org/X") || strings.Contains(all, x) {
		t.Errorf("the moved repo is named: %s", all)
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
			uninstallBesideAMovedRepo(t, func(e *ienv, w string) {
				n := e.newRepo(w, "N")
				if c.saved {
					e.savedClone(relayconf.Clone{Path: w})
				}
				if !c.cloneID {
					return
				}
				dir, err := state.Open(filepath.Join(n, ".git"), e.server)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := dir.CloneID(); err != nil {
					t.Fatal(err)
				}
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
			uninstallBesideAMovedRepo(t, func(e *ienv, w string) {
				if _, err := os.Stat(w); !errors.Is(err, fs.ErrNotExist) {
					t.Fatalf("w is there: %v", err)
				}
				if saved {
					e.savedClone(relayconf.Clone{Path: w})
				}
			})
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
			add(x2)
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
