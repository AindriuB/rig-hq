package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/AindriuB/rig-hq/internal/relay/install"
	"github.com/AindriuB/rig-hq/internal/relay/machine"
	"github.com/AindriuB/rig-hq/internal/relay/relayconf"
	"github.com/AindriuB/rig-hq/internal/relay/state"
)

// saveConfig changes config.json as an older relay wrote it.
func (e *ienv) saveConfig(change func(*relayconf.Saved)) {
	e.t.Helper()
	err := relayconf.UpdateSaved(filepath.Join(e.cfgDir, "config.json"), "", func(s *relayconf.Saved) error {
		if s.Clones == nil {
			s.Clones = map[string]relayconf.Clone{}
		}
		change(s)
		return nil
	})
	if err != nil {
		e.t.Fatal(err)
	}
}

// newCloneID gives e.repo a clone id.
func (e *ienv) newCloneID() string {
	e.t.Helper()
	dir, err := state.Open(filepath.Join(e.repo, ".git"), e.server)
	if err != nil {
		e.t.Fatal(err)
	}
	id, err := dir.CloneID()
	if err != nil {
		e.t.Fatal(err)
	}
	return id
}

func TestMachineCmdLeftoverDefaultTeam(t *testing.T) { // AC1
	// older has the default team alpha, saved for server unless it is "". The
	// developer is logged in at a second server, and in alpha and beta at both.
	older := func(t *testing.T, server string, second bool) (*ienv, *hqFake) {
		e := newIenv(t)
		e.login()
		e.hq.teams = []string{"alpha", "beta"}
		var other *hqFake
		if second {
			other = e.otherHQ()
			other.set(func() { other.teams = []string{"alpha", "beta"} })
		}
		if server == "A" {
			server = e.server
		} else if server == "A/" {
			server = e.server + "/"
		}
		cid := e.newCloneID()
		e.saveConfig(func(s *relayconf.Saved) {
			s.Server, s.Team = server, "alpha"
			if server != "" {
				s.Clones[cid] = relayconf.Clone{Path: e.repo, Team: "alpha"}
			}
		})
		return e, other
	}
	// noCloneTeam leaves only the default: a clone's own team would decide.
	noCloneTeam := func(e *ienv) { e.saveConfig(func(s *relayconf.Saved) { clear(s.Clones) }) }
	asked := func(e *ienv, other *hqFake) {
		e.t.Helper()
		code, out, errOut := e.installAt("", e.repo, other.url())
		if code != 2 || !strings.Contains(out+errOut, "--team") {
			e.t.Fatalf("exit %d: %s %s", code, out, errOut)
		}
		f := e.machineFile()
		if got := registered(other); len(got) != 0 || len(f.Repos) != 0 || len(f.Rules) != 0 {
			e.t.Errorf("registered %q, rules %+v, records %+v", got, f.Rules, f.Repos)
		}
	}
	t.Run("another server, several teams", func(t *testing.T) {
		e, other := older(t, "A", true)
		asked(e, other)
	})
	t.Run("another server, one team", func(t *testing.T) {
		e, other := older(t, "A", true)
		other.set(func() { other.teams = []string{"beta"} })
		if code, out, errOut := e.installAt("", e.repo, other.url()); code != 0 {
			t.Fatalf("exit %d: %s %s", code, out, errOut)
		}
		if got := registered(other); !slices.Equal(got, []string{"beta"}) {
			t.Errorf("registered for %q", got)
		}
	})
	for name, c := range map[string]struct {
		server string
		second bool
	}{
		"at the saved server, saved with a slash": {"A/", true},
		"no saved server, one server known":       {},
	} {
		t.Run(name, func(t *testing.T) {
			e, _ := older(t, c.server, c.second)
			noCloneTeam(e)
			if code, out, errOut := e.install(); code != 0 {
				t.Fatalf("exit %d: %s %s", code, out, errOut)
			}
			if got := registered(e.hq); !slices.Equal(got, []string{"alpha"}) {
				t.Errorf("registered for %q", got)
			}
		})
	}
	t.Run("no saved server, two servers known", func(t *testing.T) {
		e, other := older(t, "", true)
		asked(e, other)
	})
	// A second login store is known: it matters only with no saved server.
	for name, server := range map[string]string{"at the saved server, two known": "A", "no saved server, at one of two": ""} {
		t.Run(name, func(t *testing.T) {
			e, other := older(t, server, true)
			noCloneTeam(e)
			e.editMachine(func(f *machine.File) {
				if f.Stores == nil {
					f.Stores = map[string]machine.Store{}
				}
				f.Stores[other.url()] = machine.Store{Kind: "file", File: e.real(e.store)}
			})
			code, out, errOut := e.install()
			if server == "" {
				if code != 2 || !strings.Contains(out+errOut, "--team") {
					t.Errorf("exit %d: %s %s", code, out, errOut)
				}
			} else if got := registered(e.hq); code != 0 || !slices.Equal(got, []string{"alpha"}) {
				t.Errorf("exit %d, registered for %q: %s %s", code, got, out, errOut)
			}
		})
	}
}

// leftover is what an older relay left of e.repo, with two servers: A is e.server
// and B is other.
type leftover struct {
	*ienv
	other *hqFake
	a, b  string // their URLs
	cid   string // the clone id of e.repo
}

func newLeftover(t *testing.T) *leftover {
	t.Helper()
	e := newIenv(t)
	e.login()
	other := e.otherHQ()
	e.repo = e.real(e.repo)
	return &leftover{ienv: e, other: other, a: e.server, b: other.url(), cid: e.newCloneID()}
}

// gone removes the folder.
func (l *leftover) gone() {
	l.t.Helper()
	if err := os.RemoveAll(l.repo); err != nil {
		l.t.Fatal(err)
	}
}

// noCloneID leaves a clone without a clone id at the folder.
func (l *leftover) noCloneID() {
	l.t.Helper()
	if err := os.RemoveAll(filepath.Join(l.repo, ".git", "rig-relay")); err != nil {
		l.t.Fatal(err)
	}
}

// entry plants the login entry of clone cid at server, its token known there as
// id.
func (l *leftover) entry(server, cid, id string) (account string) {
	l.t.Helper()
	account, tok := svcAccount(server, cid), "svc-"+id
	hq := l.hq
	if server == l.b {
		hq = l.other
	}
	hq.set(func() { hq.svc[tok] = id })
	l.setK(account, `{"kind":"bearer","token":"`+tok+`","id":"`+id+`"}`)
	return account
}

// record adds a record that is on of the git directory, naming account.
func (l *leftover) record(gitDir, path, server, account string) {
	l.t.Helper()
	l.editMachine(func(f *machine.File) {
		f.Repos = append(f.Repos, machine.Repo{CommonDir: gitDir, Server: server, Repo: orgRepo, Path: path, Account: account, On: true, Move: "moved"})
	})
}

// own records the folder at server, with account.
func (l *leftover) own(server, account string) {
	l.t.Helper()
	l.record(filepath.Join(l.repo, ".git"), l.repo, server, account)
}

// live records another repo that is there and names account.
func (l *leftover) live(server, account string) {
	l.t.Helper()
	two := l.newRepo(l.t.TempDir(), "Repo")
	l.record(filepath.Join(two, ".git"), two, server, account)
}

// old saves the token id for clone cid at path, with the server of config.json.
func (l *leftover) old(server, cid, path, id string) {
	l.t.Helper()
	l.saveConfig(func(s *relayconf.Saved) {
		s.Server, s.Clones[cid] = server, relayconf.Clone{Path: path, ServiceTokenID: id}
	})
}

// uninstall runs uninstall --repo for the folder, with no --server unless given.
func (l *leftover) uninstall(extra ...string) (int, string) {
	l.t.Helper()
	code, out, errOut := l.run("", append(append([]string{"uninstall", "--repo", l.repo}, l.bareFlags("--server")...), extra...)...)
	return code, out + errOut
}

// revokes is the DELETEs that both servers saw, each "A id token" or "B id token".
func (l *leftover) revokes() (out []string) {
	for name, hq := range map[string]*hqFake{"A": l.hq, "B": l.other} {
		for _, r := range hq.calls("DELETE", "/v1/relay-tokens/") {
			out = append(out, name+" "+strings.TrimPrefix(r.Path, "/v1/relay-tokens/")+" "+r.Token)
		}
	}
	slices.Sort(out)
	return out
}

// want is what one uninstall does: its exit code, the DELETEs, whether the
// saved id is printed and whether config.json keeps it.
type want struct {
	exit          int
	revokes       []string
	printed, kept bool
}

// check runs uninstall and compares; cid is the clone that old-id is saved for.
// It returns what was printed.
func (l *leftover) check(cid, id string, w want, extra ...string) string {
	l.t.Helper()
	before := l.revokes()
	code, all := l.uninstall(extra...)
	got := l.revokes()
	for _, r := range before {
		if i := slices.Index(got, r); i >= 0 {
			got = slices.Delete(got, i, i+1)
		}
	}
	slices.Sort(w.revokes)
	if code != w.exit || !slices.Equal(got, w.revokes) {
		l.t.Errorf("exit %d, want %d; revokes %q, want %q: %s", code, w.exit, got, w.revokes, all)
	}
	if strings.Contains(all, id) != w.printed {
		l.t.Errorf("%s printed %t, want %t: %s", id, !w.printed, w.printed, all)
	}
	if kept := l.recordID(cid) == id; kept != w.kept {
		l.t.Errorf("%s kept %t, want %t", id, kept, w.kept)
	}
	return all
}

// wantOffHere fails unless the folder is recorded as off, at each of servers too.
func (l *leftover) wantOffHere(servers ...string) {
	l.t.Helper()
	dir := filepath.Join(l.repo, ".git")
	l.wantOff(dir)
	for _, server := range servers {
		if _, ok := recordOf(l.machineFile(), dir, server); !ok {
			l.t.Errorf("no record at %s: %+v", server, l.machineFile().Repos)
		}
	}
}

// f-hac6 (1): the record of a gone folder is at B, the saved token at A.
func TestMachineCmdLeftoverAGoneFolderRecordedAtB(t *testing.T) { // AC2, rows 19 to 19c
	for name, c := range map[string]struct {
		entryA, down, live bool
		flags              bool // --server B
	}{
		"19, A holds it":            {entryA: true},
		"19, A has no entry":        {},
		"19, A holds it, --server":  {entryA: true, flags: true},
		"19, no entry, --server":    {flags: true},
		"19b, A down, it holds it":  {entryA: true, down: true},
		"19b, A down, no entry":     {down: true},
		"19c, a live repo names it": {entryA: true, live: true},
	} {
		t.Run(name, func(t *testing.T) {
			l := newLeftover(t)
			l.own(l.b, l.entry(l.b, l.cid, "b-id"))
			if c.entryA {
				account := l.entry(l.a, l.cid, "old-id")
				if c.live {
					l.live(l.a, account)
				}
			}
			l.old(l.a, l.cid, l.repo, "old-id")
			l.gone()
			l.hqDown(c.down)
			w := want{revokes: []string{"B b-id svc-b-id"}}
			switch {
			case c.live:
				w.kept = true
			case c.down:
				w.exit, w.printed, w.kept = 1, true, true
				w.revokes = append(w.revokes, "A old-id tok")
				if c.entryA {
					w.revokes[1] = "A old-id svc-old-id"
				}
			case c.entryA:
				w.revokes = append(w.revokes, "A old-id svc-old-id")
			default:
				w.revokes = append(w.revokes, "A old-id tok")
			}
			var extra []string
			if c.flags {
				extra = []string{"--server", l.b}
			}
			l.check(l.cid, "old-id", w, extra...)
			l.wantOffHere(l.a, l.b)
		})
	}
}

func TestMachineCmdLeftoverAnotherFoldersToken(t *testing.T) { // AC2, row 20
	l := newLeftover(t)
	l.own(l.b, l.entry(l.b, l.cid, "b-id"))
	l.old(l.a, l.cid, filepath.Join(t.TempDir(), "z"), "old-id")
	l.gone()
	l.check(l.cid, "old-id", want{revokes: []string{"B b-id svc-b-id"}, printed: true, kept: true})
	l.wantOffHere(l.a, l.b)
}

// f-hac6 (2): the clone has an id and its entry at A is missing.
func TestMachineCmdLeftoverNoEntryAtA(t *testing.T) { // AC2, rows 21, 21b
	for name, down := range map[string]bool{"21": false, "21b, A down": true} {
		t.Run(name, func(t *testing.T) {
			l := newLeftover(t)
			l.own(l.b, l.entry(l.b, l.cid, "b-id"))
			l.old(l.a, l.cid, l.repo, "old-id")
			l.hqDown(down)
			w := want{revokes: []string{"B b-id svc-b-id", "A old-id tok"}}
			if down {
				w.exit, w.printed, w.kept = 1, true, true
			}
			l.check(l.cid, "old-id", w, "--server", l.b)
			l.wantOffHere(l.a, l.b)
		})
	}
}

// f-hac6 (3): no saved server, and the entry at B holds another token.
func TestMachineCmdLeftoverNoSavedServer(t *testing.T) { // AC2, rows 22, 22b, 22c, 25, 25b
	row22 := func(t *testing.T) *leftover {
		l := newLeftover(t)
		l.own(l.b, l.entry(l.b, l.cid, "b-id"))
		l.old("", l.cid, l.repo, "old-id")
		return l
	}
	t.Run("22, B does not know it", func(t *testing.T) {
		l := row22(t)
		l.other.set(func() { l.other.revokeCode = 404 })
		l.check(l.cid, "old-id", want{exit: 1, revokes: []string{"B b-id svc-b-id", "B old-id tok"}, printed: true, kept: true})
		l.wantOffHere()
		l.check(l.cid, "old-id", want{exit: 1, revokes: []string{"B old-id tok"}, printed: true, kept: true})
	})
	t.Run("22b, an ended token of B", func(t *testing.T) {
		l := row22(t)
		l.check(l.cid, "old-id", want{revokes: []string{"B b-id svc-b-id", "B old-id tok"}})
		l.wantOffHere()
	})
	for name, c := range map[string]struct{ entryA, bFirst bool }{
		"22c, A holds another":                  {entryA: true},
		"22c, A holds another, recorded second": {entryA: true, bFirst: true},
		"22c, A has no entry":                   {},
		"22c, A has no entry, recorded second":  {bFirst: true},
	} {
		t.Run(name, func(t *testing.T) {
			l := newLeftover(t)
			a, b := svcAccount(l.a, l.cid), l.entry(l.b, l.cid, "old-id")
			w := want{revokes: []string{"B old-id svc-old-id"}}
			if c.entryA {
				l.entry(l.a, l.cid, "a-id")
				w.revokes = append(w.revokes, "A a-id svc-a-id")
			}
			if c.bFirst {
				l.own(l.b, b)
				l.own(l.a, a)
			} else {
				l.own(l.a, a)
				l.own(l.b, b)
			}
			l.old("", l.cid, l.repo, "old-id")
			l.check(l.cid, "old-id", w)
			l.wantOffHere()
		})
	}
	for name, c := range map[string]struct {
		saved, held string
		w           want
	}{
		"25, a copy's entry holds it": {"old-id", "old-id", want{kept: true}},
		"25, no id saved":             {"", "b-id", want{}},
		"25b, a copy's holds another": {"old-id", "b-id", want{exit: 1, printed: true, kept: true}},
	} {
		t.Run(name, func(t *testing.T) {
			l := newLeftover(t)
			account := l.entry(l.b, l.cid, c.held)
			l.own(l.b, account)
			l.live(l.b, account)
			l.old("", l.cid, l.repo, c.saved)
			l.check(l.cid, "old-id", c.w)
			l.wantOffHere()
		})
	}
}

// f-hac6 (4): config.json has another clone id at the folder.
func TestMachineCmdLeftoverAnotherCloneIDAtTheFolder(t *testing.T) { // AC2, rows 24, 24b
	for name, live := range map[string]bool{"24": false, "24b, a live repo names it": true} {
		t.Run(name, func(t *testing.T) {
			l := newLeftover(t)
			l.own(l.a, l.entry(l.a, l.cid, "b-id"))
			account := l.entry(l.a, "c-older", "old-id")
			l.old(l.a, "c-older", l.repo, "old-id")
			w := want{revokes: []string{"A b-id svc-b-id", "A old-id svc-old-id"}}
			if live {
				l.live(l.a, account)
				w = want{revokes: []string{"A b-id svc-b-id"}, kept: true}
			}
			l.check("c-older", "old-id", w)
			l.wantOffHere()
		})
	}
}

// f-cvp0: the entry at home holds another id than the one saved.
func TestMachineCmdLeftoverASavedIDTheEntryDoesNotHold(t *testing.T) { // AC3, row 23
	for name, code := range map[string]int{"A does not know it": 404, "A confirms it": 0} {
		t.Run(name, func(t *testing.T) {
			l := newLeftover(t)
			l.entry(l.a, l.cid, "old-id")
			l.old("", l.cid, l.repo, "saved-id")
			l.noCloneID()
			l.hq.set(func() { l.hq.revokeCode = code })
			w := want{revokes: []string{"A old-id svc-old-id", "A saved-id tok"}}
			if code != 0 {
				w.exit, w.printed, w.kept = 1, true, true
			}
			before := l.revokes()
			exit, all := l.uninstall("--server", l.a)
			if got := l.revokes(); exit != w.exit || len(before) != 0 || !slices.Equal(got, w.revokes) {
				t.Errorf("exit %d, revokes %q: %s", exit, got, all)
			}
			if got := strings.Contains(all, "rig-hq admin token revoke saved-id"); got != w.printed {
				t.Errorf("printed %t: %s", got, all)
			}
			if got := l.recordID(l.cid) == "saved-id"; got != w.kept {
				t.Errorf("kept %t", got)
			}
		})
	}
}

// f-8vb3: uninstall while a repo that shares the login is being installed.
func TestMachineCmdLeftoverAnInstallInProgress(t *testing.T) { // AC4, rows 26 to 27
	for name, itself := range map[string]bool{"26, by the gone worktree": false, "26b, by the repo": true} {
		t.Run(name, func(t *testing.T) {
			e, x, x3, w, account := goneWorktreeWithACopy(t)
			folder := w
			if itself {
				folder = x
			}
			var code, deletes, during int
			var out, errOut string
			wait := e.duringScan(func() {
				// The install has revoked its old token by now.
				deletes = len(e.deletes())
				code, out, errOut = e.cli("uninstall", "--repo", folder)
				during = len(e.deletes()) - deletes
			})
			icode, iout, ierr := e.add(x3, "--environment", "lab")
			wait()
			if code != 0 || during != 0 || !e.hasK(account) {
				t.Fatalf("uninstall: exit %d, %d revokes, login kept %t: %s %s", code, during, e.hasK(account), out, errOut)
			}
			e.wantOff(x)
			if strings.Contains(out+errOut, x3) || strings.Contains(out, "also turned off") == itself {
				t.Errorf("uninstall: %s %s", out, errOut)
			}
			if r, _ := recordOf(e.machineFile(), x3, e.server); icode != 0 || !r.On || r.Account != account {
				t.Fatalf("install: exit %d, x3 %+v: %s %s", icode, r, iout, ierr)
			}
			k, err := e.cred(account)
			if err != nil {
				t.Fatal(err)
			}
			sent := len(e.hq.calls("POST", "/v1/events"))
			_ = os.Remove(state.NewReader(x3, e.server).CursorPath())
			stop := e.serve()
			e.until("x3 delivers with its login", func() bool {
				return slices.ContainsFunc(e.hq.calls("POST", "/v1/events")[sent:], func(r hqReq) bool {
					return r.Token == k.Token && strings.Contains(r.Body, "github.com/Org/X")
				})
			})
			stop()
			deletes = len(e.deletes())
			code, out, errOut = e.cli("uninstall", "--repo", x3)
			if n := len(e.deletes()) - deletes; code != 0 || n != 1 || e.hasK(account) {
				t.Errorf("x3: exit %d, %d revokes: %s %s", code, n, out, errOut)
			}
		})
	}
	// A killed install leaves the record off and holds no lock.
	t.Run("27, a killed install", func(t *testing.T) {
		e, _, x3, w, account := goneWorktreeWithACopy(t)
		e.editMachine(func(f *machine.File) {
			for i := range f.Repos {
				if f.Repos[i].CommonDir == x3 {
					f.Repos[i].On = false
				}
			}
		})
		deletes := len(e.deletes())
		code, out, errOut := e.cli("uninstall", "--repo", w)
		if n := len(e.deletes()) - deletes; code != 0 || n != 1 || e.hasK(account) || !strings.Contains(out, "also turned off") {
			t.Errorf("exit %d, %d revokes: %s %s", code, n, out, errOut)
		}
	})
}

// cloneIDOf is the clone id of the repo at dir.
func (e *ienv) cloneIDOf(dir string) string {
	e.t.Helper()
	id, err := state.NewReader(filepath.Join(dir, ".git"), "").CloneID()
	if err != nil {
		e.t.Fatal(err)
	}
	return id
}

// copyRepo is cp -R of the repo at dir, with its clone id.
func (e *ienv) copyRepo(dir string) string {
	e.t.Helper()
	to := filepath.Join(e.real(e.t.TempDir()), "copy")
	if out, err := exec.Command("/bin/cp", "-R", dir, to).CombinedOutput(); err != nil {
		e.t.Fatalf("cp: %v %s", err, out)
	}
	return to
}

// f-wya5: the record still names the entry of the clone id the folder had.
func TestMachineCmdLeftoverARecordOfAnEarlierCloneID(t *testing.T) {
	t.Run("installed again", func(t *testing.T) {
		e := newIenv(t)
		e.login()
		e.repo = e.real(e.repo)
		if code, out, errOut := e.install(); code != 0 {
			t.Fatalf("install: %d %s %s", code, out, errOut)
		}
		old := e.cloneIDOf(e.repo)
		account := svcAccount(e.server, old)
		k, err := e.cred(account)
		if err != nil {
			t.Fatal(err)
		}
		e.saveConfig(func(s *relayconf.Saved) {
			s.Server, s.Clones[old] = e.server, relayconf.Clone{Path: e.repo, ServiceTokenID: k.ID}
		})
		if err := os.RemoveAll(filepath.Join(e.repo, ".git", "rig-relay")); err != nil {
			t.Fatal(err)
		}
		if code, out, errOut := e.install(); code != 0 {
			t.Fatalf("install again: %d %s %s", code, out, errOut)
		}
		r, _ := recordOf(e.machineFile(), filepath.Join(e.repo, ".git"), e.server)
		if r.Account != account || e.cloneIDOf(e.repo) == old {
			t.Fatalf("record %+v, clone %s", r, e.cloneIDOf(e.repo))
		}
		e.deleteK(e.server)
		code, out, errOut := e.run("", append([]string{"uninstall", "--repo", e.repo}, e.bareFlags("--server")...)...)
		if code != 0 || strings.Contains(out+errOut, "not revoked") || e.recordID(old) != "" {
			t.Errorf("exit %d, saved %q: %s %s", code, e.recordID(old), out, errOut)
		}
	})
	for name, c := range map[string]struct{ server, login bool }{
		"the entry holds it, saved server":           {true, true},
		"the entry holds it, saved server, no login": {true, false},
		"the entry holds it, no server":              {false, true},
		"the entry holds it, no server, no login":    {false, false},
	} {
		t.Run(name, func(t *testing.T) {
			l := newLeftover(t)
			l.own(l.a, l.entry(l.a, "c-older", "old-id"))
			server := ""
			if c.server {
				server = l.a
			}
			l.old(server, "c-older", l.repo, "old-id")
			if !c.login {
				l.deleteK(l.a)
			}
			l.check("c-older", "old-id", want{revokes: []string{"A old-id svc-old-id"}})
		})
	}
}

// f-2tee (1): the entry that was not the saved token stays on the record.
func TestMachineCmdLeftoverALiveEntryStaysRecorded(t *testing.T) {
	e := newIenv(t)
	e.intercept(func(method, path, _ string) int {
		if method == "DELETE" && path == "/v1/relay-tokens/b-id" {
			return 500
		}
		return 0
	})
	e.login()
	e.repo = e.real(e.repo)
	l := &leftover{ienv: e, other: e.otherHQ(), a: e.server, cid: e.newCloneID()}
	l.b = l.other.url()
	account := l.entry(l.a, l.cid, "b-id")
	l.own(l.a, account)
	l.old("", l.cid, l.repo, "old-id")
	l.check(l.cid, "old-id", want{exit: 1, revokes: []string{"A old-id tok"}})
	if r, _ := recordOf(l.machineFile(), filepath.Join(l.repo, ".git"), l.a); r.Account != account || !l.hasK(account) {
		t.Errorf("record %+v, entry kept %t", r, l.hasK(account))
	}
}

// f-2tee (2): a clone saved with no path is not another folder's.
func TestMachineCmdLeftoverASavedCloneWithNoPath(t *testing.T) {
	l := newLeftover(t)
	l.own(l.b, l.entry(l.b, l.cid, "b-id"))
	l.old(l.a, l.cid, "", "old-id")
	l.gone()
	l.check(l.cid, "old-id", want{revokes: []string{"B b-id svc-b-id", "A old-id tok"}})
}

// f-53r7: the clone is saved at z, which is there and has that clone id, so the
// folder is a copy of it and the saved token is z's.
func TestMachineCmdLeftoverACopyOfTheSavedClone(t *testing.T) { // rows 29, 29b
	listed := func(t *testing.T, all, cid, z string) {
		t.Helper()
		contain(t, all, "a service token old-id may still be live (clone "+cid+"); revoke it with: rig-relay uninstall --repo "+shellQuote(z))
	}
	t.Run("29", func(t *testing.T) {
		e := newIenv(t)
		e.login()
		z := e.real(e.repo)
		if code, out, errOut := e.install(); code != 0 {
			t.Fatalf("install z: %d %s %s", code, out, errOut)
		}
		cid := e.cloneIDOf(z)
		e.saveConfig(func(s *relayconf.Saved) {
			s.Server, s.Clones[cid] = "", relayconf.Clone{Path: z, ServiceTokenID: "old-id"}
		})
		w := e.copyRepo(z)
		installed, _ := recordOf(e.machineFile(), e.common(z), e.server)
		e.recordCopy(w, "github.com/Org/Repo", installed.Account)
		deletes := len(e.deletes())
		code, out, errOut := e.run("", append([]string{"uninstall", "--repo", w}, e.bareFlags("--server")...)...)
		if code != 0 || len(e.deletes()) != deletes || e.recordID(cid) != "old-id" {
			t.Errorf("exit %d, %d revokes, saved %q: %s %s", code, len(e.deletes())-deletes, e.recordID(cid), out, errOut)
		}
		listed(t, errOut, cid, z)
		e.wantOff(filepath.Join(w, ".git"))
	})
	t.Run("29b", func(t *testing.T) {
		l := newLeftover(t)
		z := l.copyRepo(l.repo)
		account := l.entry(l.b, l.cid, "b-id")
		l.own(l.b, account)
		l.record(filepath.Join(z, ".git"), z, l.b, account)
		l.old(l.a, l.cid, z, "old-id")
		before := len(l.revokes())
		code, all := l.uninstall("--server", l.b)
		if code != 0 || len(l.revokes()) != before || l.recordID(l.cid) != "old-id" {
			t.Errorf("exit %d, revokes %q, saved %q: %s", code, l.revokes(), l.recordID(l.cid), all)
		}
		listed(t, all, l.cid, z)
		l.wantOffHere()
	})
	// z is off, so the entry the two share is revoked; the saved id is dealt
	// with only when that entry held it.
	for name, c := range map[string]struct {
		server bool
		held   string
		w      want
	}{
		"z off, the entry holds it":                 {true, "old-id", want{revokes: []string{"A old-id svc-old-id"}}},
		"z off, the entry holds it, no server":      {false, "old-id", want{revokes: []string{"A old-id svc-old-id"}}},
		"z off, the entry holds another":            {true, "b-id", want{revokes: []string{"A b-id svc-b-id"}, printed: true, kept: true}},
		"z off, the entry holds another, no server": {false, "b-id", want{revokes: []string{"A b-id svc-b-id"}, printed: true, kept: true}},
	} {
		t.Run(name, func(t *testing.T) {
			l := newLeftover(t)
			z := l.copyRepo(l.repo)
			l.own(l.a, l.entry(l.a, l.cid, c.held))
			server := ""
			if c.server {
				server = l.a
			}
			l.old(server, l.cid, z, "old-id")
			l.check(l.cid, "old-id", c.w)
		})
	}
}

// The saved path is not another clone's: the token is the folder's to revoke.
func TestMachineCmdLeftoverASavedPathThatIsNoOtherClone(t *testing.T) {
	for name, at := range map[string]func(l *leftover) string{
		"gone":             func(l *leftover) string { return filepath.Join(l.t.TempDir(), "z") },
		"another clone id": func(l *leftover) string { return l.newRepo(l.t.TempDir(), "Repo") },
		"a link to the folder": func(l *leftover) string {
			z := filepath.Join(l.t.TempDir(), "z")
			if err := os.Symlink(l.repo, z); err != nil {
				l.t.Fatal(err)
			}
			return z
		},
	} {
		t.Run(name, func(t *testing.T) {
			l := newLeftover(t)
			l.own(l.b, l.entry(l.b, l.cid, "b-id"))
			l.old(l.a, l.cid, at(l), "old-id")
			l.check(l.cid, "old-id", want{revokes: []string{"B b-id svc-b-id", "A old-id tok"}}, "--server", l.b)
		})
	}
}

// shut sets path to mode 000 until the test ends.
func shut(t *testing.T, path string) {
	t.Helper()
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(path, fi.Mode().Perm()) })
	if err := os.Chmod(path, 0); err != nil {
		t.Fatal(err)
	}
}

// sharedWithZ is row 29b: the folder is a copy of z, the two share the entry at
// B, and config.json has old-id at z.
func sharedWithZ(t *testing.T, server bool) (l *leftover, z string) {
	t.Helper()
	l = newLeftover(t)
	z = l.copyRepo(l.repo)
	account := l.entry(l.b, l.cid, "b-id")
	l.own(l.b, account)
	l.record(filepath.Join(z, ".git"), z, l.b, account)
	saved := ""
	if server {
		saved = l.a
	}
	l.old(saved, l.cid, z, "old-id")
	return l, z
}

// none runs uninstall, which must send no DELETE and keep old-id.
func (l *leftover) none(exit int, extra ...string) (all string) {
	l.t.Helper()
	before := len(l.revokes())
	code, all := l.uninstall(extra...)
	if code != exit || len(l.revokes()) != before || l.recordID(l.cid) != "old-id" {
		l.t.Errorf("exit %d, want %d; revokes %q, saved %q: %s", code, exit, l.revokes(), l.recordID(l.cid), all)
	}
	return all
}

func (l *leftover) listed(z string) string {
	return "a service token old-id may still be live (clone " + l.cid + "); revoke it with: rig-relay uninstall --repo " + shellQuote(z)
}

func TestMachineCmdLeftoverAFolderThatCannotBeRead(t *testing.T) { // AC6, V1, V3
	t.Run("V1, z at mode 000", func(t *testing.T) {
		l, z := sharedWithZ(t, true)
		shut(t, z)
		all := l.none(1, "--server", l.b)
		contain(t, all, "rig-hq admin token revoke b-id", l.listed(z))
	})
	for name, server := range map[string]bool{"V3, row 29b": true, "V3, row 29": false} {
		t.Run(name, func(t *testing.T) {
			l, z := sharedWithZ(t, server)
			shut(t, filepath.Join(z, ".git", "rig-relay", "clone-id"))
			at := l.a
			if server {
				at = l.b
			}
			contain(t, l.none(0, "--server", at), l.listed(z))
		})
	}
}

func TestMachineCmdLeftoverAnUnreadableMachineFile(t *testing.T) { // AC6, V2
	for name, server := range map[string]bool{"saved server": true, "no saved server": false} {
		t.Run(name, func(t *testing.T) {
			l := newLeftover(t)
			account := l.entry(l.a, l.cid, "a-id")
			l.own(l.a, account)
			l.live(l.a, account)
			saved := ""
			if server {
				saved = l.a
			}
			l.old(saved, l.cid, l.repo, "old-id")
			l.write(filepath.Join(l.cfgDir, "machine.json"), `{"v":1,`)
			all := l.none(1, "--server", l.a)
			contain(t, all, "rig-hq admin token revoke a-id", "rig-hq admin token revoke old-id")
		})
	}
}

func TestMachineCmdLeftoverAnEntryOfAnotherFoldersCloneID(t *testing.T) { // AC6, V4
	t.Run("W installed", func(t *testing.T) {
		l, z := sharedWithZ(t, true)
		account := l.entry(l.a, l.cid, "old-id")
		contain(t, l.none(0, "--server", l.b), l.listed(z))
		if !l.hasK(account) {
			t.Error("E_A is gone")
		}
	})
	t.Run("W never installed", func(t *testing.T) {
		l := newLeftover(t)
		z := l.copyRepo(l.repo)
		l.record(filepath.Join(z, ".git"), z, l.b, l.entry(l.b, l.cid, "b-id"))
		account := l.entry(l.a, l.cid, "old-id")
		l.old(l.a, l.cid, z, "old-id")
		contain(t, l.none(0), l.listed(z))
		if !l.hasK(account) {
			t.Error("E_A is gone")
		}
	})
}

func TestMachineCmdLeftoverALiveEntryThatCannotBeRead(t *testing.T) { // AC6, V5
	l := newLeftover(t)
	account := svcAccount(l.b, l.cid)
	l.setK(account, "{")
	l.live(l.b, account)
	l.old("", l.cid, l.repo, "old-id")
	contain(t, l.none(1, "--server", l.a), "rig-hq admin token revoke old-id")
}

// f-64wg: an older record names the git directory of the folder by another path.
func TestMachineCmdLeftoverAMovedFolderBehindALink(t *testing.T) { // AC6, V6
	for name, off := range map[string]bool{"the record is on": false, "the record is off": true} {
		t.Run(name, func(t *testing.T) {
			e := newIenv(t)
			e.login()
			e.repo = e.real(e.repo)
			w := e.repo
			if code, out, errOut := e.install(); code != 0 {
				t.Fatalf("install: %d %s %s", code, out, errOut)
			}
			account := svcAccount(e.server, e.cloneIDOf(w))
			uninstall := func() (int, string, string) {
				return e.run("", append([]string{"uninstall", "--repo", w}, e.bareFlags("--server")...)...)
			}
			if off {
				e.hqDown(true)
				if code, out, errOut := uninstall(); code != 1 {
					t.Fatalf("with HQ down: %d %s %s", code, out, errOut)
				}
				e.hqDown(false)
			}
			n := filepath.Join(e.real(t.TempDir()), "n")
			if err := os.Rename(w, n); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(n, w); err != nil {
				t.Fatal(err)
			}
			before := len(e.deletes())
			code, out, errOut := uninstall()
			if got := len(e.deletes()) - before; code != 0 || got != 1 || e.hasK(account) {
				t.Errorf("exit %d, %d revokes, login kept %t: %s %s", code, got, e.hasK(account), out, errOut)
			}
			e.wantOff(filepath.Join(w, ".git"))
		})
	}
}

// The saved path goes through a link that was made after it was saved.
func TestMachineCmdLeftoverAGoneFolderBehindALink(t *testing.T) { // AC6, V7
	for name, recorded := range map[string]bool{"machine.json knows it": true, "only config.json does": false} {
		t.Run(name, func(t *testing.T) {
			l := newLeftover(t)
			root := l.real(t.TempDir())
			a, b := filepath.Join(root, "a"), filepath.Join(root, "b")
			l.repo = l.newRepo(filepath.Join(a, "w"), "Repo")
			w := want{exit: 1, revokes: []string{"A old-id tok"}}
			if recorded {
				l.own(l.a, l.entry(l.a, l.cid, "old-id"))
				w = want{revokes: []string{"A old-id svc-old-id"}}
			}
			l.old(l.a, l.cid, l.repo, "old-id")
			if err := os.Rename(a, b); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(b, a); err != nil {
				t.Fatal(err)
			}
			l.gone()
			w.printed = false
			all := l.check(l.cid, "old-id", w)
			if recorded {
				l.wantOff(filepath.Join(l.repo, ".git"))
				// f-sm59: as row 1, the folder is not named as another repo.
				if strings.Contains(all, "also ") {
					t.Errorf("another repo is named: %s", all)
				}
			} else {
				rel, err := filepath.Rel(a, l.repo)
				if err != nil {
					t.Fatal(err)
				}
				l.wantOff(filepath.Join(b, rel, ".git"))
			}
		})
	}
}

func TestMachineCmdLeftoverFromASubdirectory(t *testing.T) { // AC6, V8
	for name, down := range map[string]bool{"A answers": false, "A down": true} {
		t.Run(name, func(t *testing.T) {
			l := newLeftover(t)
			l.noCloneID()
			l.own(l.b, l.entry(l.b, l.cid, "b-id"))
			l.old(l.a, l.cid, l.repo, "old-id")
			l.repo = filepath.Join(l.repo, "sub")
			if err := os.Mkdir(l.repo, 0o755); err != nil {
				t.Fatal(err)
			}
			l.hqDown(down)
			w := want{revokes: []string{"B b-id svc-b-id", "A old-id tok"}}
			if down {
				w.exit, w.printed, w.kept = 1, true, true
			}
			l.check(l.cid, "old-id", w)
		})
	}
}

func TestMachineCmdLeftoverASavedCloneWithNoPathOrID(t *testing.T) { // AC6, V9
	l := newLeftover(t)
	l.own(l.b, l.entry(l.b, l.cid, "b-id"))
	account := l.entry(l.a, l.cid, "a-id")
	l.old(l.a, l.cid, "", "")
	l.gone()
	code, all := l.uninstall()
	if got := l.revokes(); code != 0 || !slices.Equal(got, []string{"A a-id svc-a-id", "B b-id svc-b-id"}) || l.hasK(account) {
		t.Errorf("exit %d, revokes %q: %s", code, got, all)
	}
}

func TestMachineCmdLeftoverAnUnreadableEntryStaysRecorded(t *testing.T) { // AC6, V10
	l := newLeftover(t)
	account := svcAccount(l.a, l.cid)
	l.setK(account, "{")
	l.own(l.a, account)
	l.old(l.a, l.cid, "", "old-id")
	l.gone()
	for run := 1; run <= 2; run++ {
		code, all := l.uninstall()
		if code != 1 || !strings.Contains(all, account) {
			t.Errorf("run %d: exit %d: %s", run, code, all)
		}
		if r, _ := recordOf(l.machineFile(), filepath.Join(l.repo, ".git"), l.a); r.Account != account {
			t.Errorf("run %d: record %+v", run, r)
		}
	}
}

// f-hd0d: the clone is saved at z, which is gone, and the record of the gone
// folder names its home entry, so the saved id is the folder's.
func TestMachineCmdLeftoverAGoneFolderNamingTheHomeEntry(t *testing.T) { // AC6, V11
	setup := func(t *testing.T, server bool) (*leftover, string) {
		l := newLeftover(t)
		account := svcAccount(l.a, l.cid)
		l.own(l.a, account)
		saved := ""
		if server {
			saved = l.a
		}
		l.old(saved, l.cid, filepath.Join(t.TempDir(), "z"), "old-id")
		l.gone()
		return l, account
	}
	for name, server := range map[string]bool{"f-hd0d": true, "f-hd0d, no saved server": false} {
		t.Run(name, func(t *testing.T) {
			l, _ := setup(t, server)
			l.check(l.cid, "old-id", want{revokes: []string{"A old-id tok"}})
		})
	}
	t.Run("V11, a live repo names it with another id", func(t *testing.T) {
		l, account := setup(t, false)
		l.entry(l.a, l.cid, "a-id")
		l.live(l.a, account)
		contain(t, l.none(1), "rig-hq admin token revoke old-id")
	})
}

// f-ewrk: asking whether an install runs makes nothing in a repo that has no
// relay folder.
func TestMachineCmdLeftoverAnOffRecordOfARepoWithNoState(t *testing.T) { // AC6
	l := newLeftover(t)
	account := l.entry(l.b, l.cid, "b-id")
	l.own(l.b, account)
	other := l.newRepo(t.TempDir(), "Repo")
	l.record(filepath.Join(other, ".git"), other, l.b, account)
	l.editMachine(func(f *machine.File) { f.Repos[len(f.Repos)-1].On = false })
	code, all := l.uninstall()
	if got := l.revokes(); code != 0 || !slices.Equal(got, []string{"B b-id svc-b-id"}) {
		t.Errorf("exit %d, revokes %q: %s", code, got, all)
	}
	if _, err := os.Stat(filepath.Join(other, ".git", "rig-relay")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the other repo has a relay folder: %v", err)
	}
}

// fateOf against the table of the saved id, for every combination of its
// inputs. Each row is the first that fits; -1 fits anything.
func TestMachineCmdLeftoverFateOfASavedID(t *testing.T) { // AC6
	const any = -1
	rows := []struct {
		ours, server, holds, home, homeLive, holderLive int
		want                                            fate
	}{
		{any, any, 1, any, any, any, fateWithEntry},
		{any, 0, 0, any, any, int(liveYes), fateSilent},
		{any, 1, 0, any, int(liveYes), any, fateSilent},
		{0, any, 0, any, any, any, fateList},
		{1, any, 0, any, int(liveUnknown), any, fatePrint},
		{1, any, 0, any, any, int(liveUnknown), fatePrint},
		{1, 0, 0, any, int(liveYes), any, fatePrint},
		{1, 1, 0, int(entryHolds), int(liveNo), any, fateWithEntry},
		{1, 1, 0, int(entryAnother), int(liveNo), any, fateWithEntry},
		{1, any, 0, any, int(liveNo), any, fateAskHome},
	}
	fits := func(want, got int) bool { return want == any || want == got }
	bit := func(b bool) int {
		if b {
			return 1
		}
		return 0
	}
	n := 0
	for _, ours := range []bool{false, true} {
		for _, server := range []bool{false, true} {
			for _, holds := range []bool{false, true} {
				for home := entryHolds; home <= entryUnreadable; home++ {
					for homeLive := liveNo; homeLive <= liveUnknown; homeLive++ {
						for holderLive := liveNo; holderLive <= liveUnknown; holderLive++ {
							n++
							in := fmt.Sprintf("ours %t, server %t, holds %t, home %d, live %d, holder %d", ours, server, holds, home, homeLive, holderLive)
							got := fateOf(ours, server, holds, home, homeLive, holderLive)
							i := slices.IndexFunc(rows, func(r struct {
								ours, server, holds, home, homeLive, holderLive int
								want                                            fate
							}) bool {
								return fits(r.ours, bit(ours)) && fits(r.server, bit(server)) && fits(r.holds, bit(holds)) &&
									fits(r.home, int(home)) && fits(r.homeLive, int(homeLive)) && fits(r.holderLive, int(holderLive))
							})
							if i < 0 || got != rows[i].want {
								t.Errorf("%s: fate %d, row %d", in, got, i)
							}
							// An unknown asks for no DELETE: not of the id by
							// itself, and with an entry only one whose own fate
							// was already decided.
							unknown := homeLive == liveUnknown || holderLive == liveUnknown
							if unknown && (got == fateAskHome || got == fateWithEntry && !holds) {
								t.Errorf("%s: fate %d deletes", in, got)
							}
						}
					}
				}
			}
		}
	}
	if n != 288 {
		t.Errorf("%d combinations", n)
	}
}

// mayBeLive is the line for a token of the folder that was not revoked.
func mayBeLive(id string) string {
	return "the service token " + id + " may be live; revoke it with: rig-hq admin token revoke " + id
}

// f-khd0: the clone-id of the folder cannot be read, so nothing is revoked, and
// every token of the folder is printed or listed by the tables.
func TestMachineCmdLeftoverAnUnreadableCloneID(t *testing.T) { // AC6
	run := func(l *leftover) string {
		l.t.Helper()
		shut(l.t, filepath.Join(l.repo, ".git", "rig-relay", "clone-id"))
		before := len(l.revokes())
		code, all := l.uninstall("--server", l.a)
		if code != 1 || len(l.revokes()) != before {
			l.t.Errorf("exit %d, revokes %q: %s", code, l.revokes(), all)
		}
		return all
	}
	for name, saved := range map[string]string{"an entry": "", "an entry that replaced the saved id": "old-id", "the entry of the saved id": "a-id"} {
		t.Run(name, func(t *testing.T) {
			l := newLeftover(t)
			l.own(l.a, l.entry(l.a, l.cid, "a-id"))
			server := l.a
			if saved == "a-id" { // with no server, the two ids are compared
				server = ""
			}
			if saved != "" {
				l.old(server, l.cid, l.repo, saved)
			}
			all := run(l)
			contain(t, all, mayBeLive("a-id"))
			if saved != "" {
				contain(t, all, mayBeLive(saved))
			}
			if n := strings.Count(all, mayBeLive("a-id")); n != 1 {
				t.Errorf("a-id printed %d times: %s", n, all)
			}
		})
	}
	t.Run("row 29b", func(t *testing.T) {
		l, z := sharedWithZ(t, true)
		all := run(l)
		contain(t, all, l.listed(z))
		if strings.Contains(all, mayBeLive("old-id")) || strings.Contains(all, "b-id") {
			t.Errorf("z's token is not the folder's, and b-id is a live login: %s", all)
		}
	})
	t.Run("a live entry at home", func(t *testing.T) {
		l := newLeftover(t)
		account := l.entry(l.a, l.cid, "a-id")
		l.own(l.a, account)
		l.live(l.a, account)
		l.old(l.a, l.cid, l.repo, "old-id")
		if all := run(l); strings.Contains(all, "a-id") || strings.Contains(all, "old-id") {
			t.Errorf("a live repo's login is named: %s", all)
		}
	})
	t.Run("an entry that cannot be read", func(t *testing.T) {
		l := newLeftover(t)
		account := svcAccount(l.a, l.cid)
		l.setK(account, "{")
		l.own(l.a, account)
		contain(t, run(l), "the keychain ("+account+") could not be read")
	})
	t.Run("a server with no settings", func(t *testing.T) {
		l := newLeftover(t)
		account := svcAccount("http://relay.example.invalid", l.cid)
		l.own("http://relay.example.invalid", account)
		contain(t, run(l), "could not be checked", "(account "+account+")")
	})
	t.Run("a missing entry", func(t *testing.T) {
		l := newLeftover(t)
		account := svcAccount(l.a, l.cid)
		l.own(l.a, account)
		if all := run(l); strings.Contains(all, account) {
			t.Errorf("nothing is in the store: %s", all)
		}
	})
}

// dangle makes link a link to target and removes the folder behind it.
func dangle(t *testing.T, link, target, folder string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(folder); err != nil {
		t.Fatal(err)
	}
}

// f-ac03: the folder is itself a link whose target is gone.
func TestMachineCmdLeftoverADanglingLinkToTheFolder(t *testing.T) { // AC6, V7
	t.Run("recorded at the link, asked at the target", func(t *testing.T) {
		e := newIenv(t)
		e.login()
		w := e.real(e.repo)
		e.repo = w
		if code, out, errOut := e.install(); code != 0 {
			t.Fatalf("install: %d %s %s", code, out, errOut)
		}
		account := svcAccount(e.server, e.cloneIDOf(w))
		n := filepath.Join(e.real(t.TempDir()), "n")
		if err := os.Rename(w, n); err != nil {
			t.Fatal(err)
		}
		dangle(t, w, n, n)
		before := len(e.deletes())
		code, out, errOut := e.run("", append([]string{"uninstall", "--repo", n}, e.bareFlags("--server")...)...)
		if got := len(e.deletes()) - before; code != 0 || got != 1 || e.hasK(account) || strings.Contains(out, "also ") {
			t.Errorf("exit %d, %d revokes, login kept %t: %s %s", code, got, e.hasK(account), out, errOut)
		}
		e.wantOff(filepath.Join(w, ".git"))
	})
	t.Run("recorded at the target, asked at a relative link", func(t *testing.T) {
		l := newLeftover(t)
		n := l.repo
		l.own(l.a, l.entry(l.a, l.cid, "a-id"))
		l.repo = filepath.Join(filepath.Dir(n), "w")
		dangle(t, l.repo, filepath.Base(n), n)
		code, all := l.uninstall()
		if got := l.revokes(); code != 0 || !slices.Equal(got, []string{"A a-id svc-a-id"}) || strings.Contains(all, "also ") {
			t.Errorf("exit %d, revokes %q: %s", code, got, all)
		}
		l.wantOff(filepath.Join(n, ".git"))
	})
	t.Run("only config.json knows the target", func(t *testing.T) {
		l := newLeftover(t)
		n := l.repo
		l.old(l.a, l.cid, n, "old-id")
		l.repo = filepath.Join(filepath.Dir(n), "w")
		dangle(t, l.repo, n, n)
		l.check(l.cid, "old-id", want{exit: 1, revokes: []string{"A old-id tok"}})
		// The guess is at the target, where the folder would come back.
		l.wantOff(filepath.Join(n, ".git"))
	})
}

func TestMachineCmdLeftoverOneDirectoryByTwoPaths(t *testing.T) { // AC6
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "d", "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "d", "t"), 0o755); err != nil {
		t.Fatal(err)
	}
	for link, to := range map[string]string{"loop": "loop", "s": "d/sub", "l": "s/../t"} {
		if err := os.Symlink(to, filepath.Join(root, link)); err != nil {
			t.Fatal(err)
		}
	}
	loop, d := filepath.Join(root, "loop"), filepath.Join(root, "d")
	if sameDir(loop, loop+"x") || !sameDir(loop, loop) {
		t.Error("a loop names only itself")
	}
	if !sameDir(filepath.Join(root, "l", "gone"), filepath.Join(d, "t", "gone")) {
		t.Error("a link whose target goes through a link and ..")
	}
	// Where the file system ignores case, another spelling is the same folder.
	if upper := filepath.Join(root, "D"); sameFile(upper, d) && !sameDir(upper, d) {
		t.Error("another spelling")
	}
}

// f-tq89: whether z uses the entry that holds old-id cannot be told.
func TestMachineCmdLeftoverAnEntryOfUnknownLivenessHoldsTheSavedID(t *testing.T) { // AC6
	l := newLeftover(t)
	account := l.entry(l.b, l.cid, "old-id")
	l.own(l.b, account)
	z := l.newRepo(t.TempDir(), "Repo")
	l.record(filepath.Join(z, ".git"), z, l.b, account)
	l.old("", l.cid, l.repo, "old-id")
	shut(t, z)
	contain(t, l.none(1, "--server", l.a), mayBeLive("old-id"))
}

// f-m7j3 (1): the entry at A is derived only from z's clone id.
func TestMachineCmdLeftoverAListedEntry(t *testing.T) { // AC6, row 29b
	for name, held := range map[string]string{"with an id": "a-id", "unreadable": "", "missing": "-", "with the saved id": "old-id"} {
		t.Run(name, func(t *testing.T) {
			l, z := sharedWithZ(t, true)
			account, lines := svcAccount(l.a, l.cid), 1
			line := "may still be live (clone " + l.cid + "); revoke it with: rig-relay uninstall --repo " + shellQuote(z)
			switch held {
			case "-", "old-id": // only the line of old-id
				if held == "old-id" {
					l.entry(l.a, l.cid, held)
				}
			case "":
				l.setK(account, "{")
				line, lines = "a service token of clone "+l.cid+" may still be live; revoke it with: rig-relay uninstall --repo "+shellQuote(z), 2
			default:
				l.entry(l.a, l.cid, held)
				line, lines = "a service token "+held+" "+line, 2
			}
			all := l.none(0, "--server", l.b)
			contain(t, all, l.listed(z))
			if held != "-" && held != "old-id" {
				contain(t, all, line)
			}
			if n := strings.Count(all, "may still be live"); n != lines {
				t.Errorf("%d lines, want %d: %s", n, lines, all)
			}
		})
	}
}

// The off record does not keep B's entry live (f-m7j3), but it cannot
// settle ownership of the saved token at A while the folder is unreadable.
func TestMachineCmdLeftoverAnOffRecordThatCannotBeRead(t *testing.T) { // AC6, row 29b
	l, z := sharedWithZ(t, true)
	l.editMachine(func(f *machine.File) { f.Repos[len(f.Repos)-1].On = false })
	shut(t, z)
	all := l.check(l.cid, "old-id", want{
		exit: 1, revokes: []string{"B b-id svc-b-id"}, printed: true, kept: true,
	}, "--server", l.b)
	contain(t, all, l.listed(z), "cannot tell", "Retry when the saved folder is readable")
}

// linked is a directory root/a that is a link to root/b.
func linked(t *testing.T) (root, a string) {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "b"), 0o755); err != nil {
		t.Fatal(err)
	}
	a = filepath.Join(root, "a")
	if err := os.Symlink("b", a); err != nil {
		t.Fatal(err)
	}
	return root, a
}

// A gone folder is found by the git directory of a record, whatever path the
// record has, and by any path to it.
func TestMachineCmdLeftoverARecordFoundByItsGitDirectory(t *testing.T) { // rows 1, 2
	for name, c := range map[string]struct {
		dotGit      string
		link, share bool
	}{
		"bare":                  {},
		"bare, shared":          {share: true},
		"bare, shared, by link": {link: true, share: true},
		".git":                  {dotGit: ".git"},
		".git, shared, by link": {dotGit: ".git", link: true, share: true},
	} {
		t.Run(name, func(t *testing.T) {
			l := newLeftover(t)
			root, a := linked(t)
			if !c.link {
				a = filepath.Join(root, "b")
			}
			l.repo = filepath.Join(a, "x")
			dir := filepath.Join(l.repo, c.dotGit)
			account := l.entry(l.a, "c-x", "x-id")
			l.record(dir, filepath.Join(root, "w"), l.a, account)
			want := []string{"A x-id svc-x-id"}
			if c.share {
				l.live(l.a, account)
				want = nil
			}
			code, all := l.uninstall()
			if got := l.revokes(); code != 0 || !slices.Equal(got, want) {
				t.Errorf("exit %d, revokes %q: %s", code, got, all)
			}
			l.wantOff(dir)
		})
	}
}

// A guess made earlier stays a guess when its folder is reached by a link.
func TestMachineCmdLeftoverAGuessByAnotherPath(t *testing.T) { // row 5
	l := newLeftover(t)
	_, a := linked(t)
	l.repo = filepath.Join(a, "w")
	l.editMachine(func(f *machine.File) {
		f.Repos = append(f.Repos, machine.Repo{CommonDir: filepath.Join(l.repo, ".git"), Server: l.a, Move: "moved"})
	})
	l.old(l.a, l.cid, l.repo, "old-id")
	code, all := l.uninstall()
	if code != 1 || strings.Contains(all, "turned off: ") {
		t.Errorf("exit %d: %s", code, all)
	}
	contain(t, all, "recorded as off only for a git directory")
}

// Records with no login share none.
func TestMachineCmdLeftoverARecordWithNoLogin(t *testing.T) {
	l := newLeftover(t)
	x := filepath.Join(l.real(t.TempDir()), "x.git")
	l.record(x, l.repo, l.a, "")
	l.live(l.a, "")
	l.gone()
	if code, all := l.uninstall(); code != 0 {
		t.Errorf("exit %d: %s", code, all)
	}
	l.wantOff(x)
}

// A git directory that is gone is not left as it is for a login that may be no
// repo's.
func TestMachineCmdLeftoverAGoneRecordSharedWithAnUnknownRepo(t *testing.T) { // AC6
	l := newLeftover(t)
	account := l.entry(l.a, l.cid, "a-id")
	x := filepath.Join(l.real(t.TempDir()), "x.git")
	l.record(x, l.repo, l.a, account)
	z := l.newRepo(t.TempDir(), "Repo")
	l.record(filepath.Join(z, ".git"), z, l.a, account)
	shut(t, z)
	l.gone()
	code, all := l.uninstall()
	if got := l.revokes(); code != 1 || len(got) != 0 {
		t.Errorf("exit %d, revokes %q: %s", code, got, all)
	}
	contain(t, all, "rig-hq admin token revoke a-id")
	l.wantOff(x)
}

// The folder's record names the entry of a clone that config.json has at
// another folder: that clone's entry at A is listed, as its saved id is.
func TestMachineCmdLeftoverTheHomeEntryOfARecordedForeignClone(t *testing.T) { // AC6
	for name, unknown := range map[string]bool{"W's state known": false, "not known": true} {
		t.Run(name, func(t *testing.T) {
			l := newLeftover(t)
			l.own(l.b, l.entry(l.b, l.cid, "b-id"))
			z := l.copyRepo(l.repo)
			l.noCloneID()
			l.newCloneID()
			account := l.entry(l.a, l.cid, "a-id")
			l.old(l.a, l.cid, z, "old-id")
			want, exit := []string{"B b-id svc-b-id"}, 0
			if unknown {
				shut(t, filepath.Join(l.repo, ".git", "rig-relay", "clone-id"))
				want, exit = nil, 1
			}
			code, all := l.uninstall("--server", l.b)
			if got := l.revokes(); code != exit || !slices.Equal(got, want) || !l.hasK(account) {
				t.Errorf("exit %d, revokes %q: %s", code, got, all)
			}
			contain(t, all, l.listed(z), "a service token a-id may still be live (clone "+l.cid+")")
		})
	}
}

// Only an entry of the saved clone's own id says whether its token is in use.
func TestMachineCmdLeftoverAnotherClonesUnreadableEntry(t *testing.T) { // row 23
	l := newLeftover(t)
	other := svcAccount(l.b, "c-other")
	l.setK(other, "{")
	l.live(l.b, other)
	l.old("", l.cid, l.repo, "old-id")
	l.check(l.cid, "old-id", want{revokes: []string{"A old-id tok"}}, "--server", l.a)
}

// With a saved server, a live entry elsewhere is not asked about the saved id.
func TestMachineCmdLeftoverAnUnreadableEntryBesideASavedServer(t *testing.T) { // row 14
	l := newLeftover(t)
	account := svcAccount(l.b, l.cid)
	l.setK(account, "{")
	l.live(l.b, account)
	l.old(l.a, l.cid, l.repo, "old-id")
	l.check(l.cid, "old-id", want{revokes: []string{"A old-id tok"}})
}

// The list of a folder with no install leaves out a clone that moved on with a
// live login.
func TestMachineCmdLeftoverTheListOfNoInstall(t *testing.T) {
	for name, c := range map[string]struct {
		saved, live, id string // the server saved, that of a live entry, the saved id
		listed          bool
	}{
		"nothing is live":                 {saved: "A", id: "z-id", listed: true},
		"no server, live at B holds it":   {live: "B", id: "z-id"},
		"no server, no id, live at home":  {live: "A"},
		"saved server, live at home":      {saved: "A", live: "A", id: "z-id"},
		"saved server, live at B only":    {saved: "A", live: "B", id: "z-id", listed: true},
		"no server, live at B holds more": {live: "B", id: "y-id", listed: true},
	} {
		t.Run(name, func(t *testing.T) {
			l := newLeftover(t)
			urls := map[string]string{"A": l.a, "B": l.b}
			if c.live != "" {
				l.live(urls[c.live], l.entry(urls[c.live], "c-z", "z-id"))
			}
			l.old(urls[c.saved], "c-z", filepath.Join(t.TempDir(), "z"), c.id)
			l.repo = filepath.Join(t.TempDir(), "missing")
			code, all := l.uninstall("--server", l.a)
			contain(t, all, "no install found")
			if got := strings.Contains(all, "may still be live"); code != 0 || got != c.listed {
				t.Errorf("exit %d, listed %t: %s", code, got, all)
			}
		})
	}
}

// "no install found" is said only when nothing of the folder was found.
func TestMachineCmdLeftoverAnInstallIsFound(t *testing.T) {
	for name, setup := range map[string]func(l *leftover){
		"a clone id, its logins live": func(l *leftover) {
			for _, server := range []string{l.a, l.b} {
				l.live(server, l.entry(server, l.cid, "a-id"))
			}
		},
		"an entry and no record": func(l *leftover) {
			l.noCloneID()
			l.entry(l.a, l.cid, "old-id")
			l.old(l.a, l.cid, l.repo, "old-id")
		},
		"a record of a login that is live": func(l *leftover) {
			account := l.entry(l.a, l.cid, "a-id")
			l.own(l.a, account)
			l.live(l.a, account)
			l.gone()
		},
	} {
		t.Run(name, func(t *testing.T) {
			l := newLeftover(t)
			setup(l)
			if code, all := l.uninstall("--server", l.a); code != 0 || strings.Contains(all, "no install found") {
				t.Errorf("exit %d: %s", code, all)
			}
		})
	}
}

// A revoked or missing entry is forgotten by the folder's records only.
func TestMachineCmdLeftoverWhatForgetsAnEntry(t *testing.T) {
	accountOf := func(l *leftover, dir string) string {
		r, _ := recordOf(l.machineFile(), dir, l.a)
		return r.Account
	}
	t.Run("a missing entry of the folder", func(t *testing.T) {
		l := newLeftover(t)
		l.own(l.a, svcAccount(l.a, l.cid))
		l.old(l.a, l.cid, l.repo, "old-id")
		l.gone()
		l.check(l.cid, "old-id", want{revokes: []string{"A old-id tok"}})
		if got := accountOf(l, filepath.Join(l.repo, ".git")); got != "" {
			t.Errorf("the record still names %q", got)
		}
	})
	t.Run("another repo's record", func(t *testing.T) {
		l := newLeftover(t)
		l.own(l.a, l.entry(l.a, l.cid, "a-id"))
		other := l.newRepo(t.TempDir(), "Repo")
		dir, kept := filepath.Join(other, ".git"), l.entry(l.a, "c-other", "o-id")
		l.record(dir, other, l.a, kept)
		l.gone()
		if code, all := l.uninstall(); code != 0 || accountOf(l, dir) != kept {
			t.Errorf("exit %d, record %q: %s", code, accountOf(l, dir), all)
		}
	})
	t.Run("another repo's record that is off", func(t *testing.T) {
		l := newLeftover(t)
		l.noCloneID()
		other := l.newRepo(t.TempDir(), "Repo")
		dir, account := filepath.Join(other, ".git"), svcAccount(l.a, l.cid)
		l.record(dir, other, l.a, account)
		l.editMachine(func(f *machine.File) { f.Repos[len(f.Repos)-1].On = false })
		l.old(l.a, l.cid, l.repo, "old-id")
		l.check(l.cid, "old-id", want{revokes: []string{"A old-id tok"}})
		if got := accountOf(l, dir); got != account {
			t.Errorf("its record names %q", got)
		}
	})
}

// A saved id revoked beside an entry of another token ends no other login.
func TestMachineCmdLeftoverARecordWithNoLoginDidNotEnd(t *testing.T) {
	l := newLeftover(t)
	l.record(filepath.Join(l.real(t.TempDir()), "x.git"), l.repo, l.a, "")
	l.entry(l.a, l.cid, "a-id")
	l.old("", l.cid, l.repo, "old-id")
	l.gone()
	code, all := l.uninstall()
	if code != 0 || strings.Contains(all, "login ended") {
		t.Errorf("exit %d: %s", code, all)
	}
	contain(t, all, "also turned off")
}

// Only a held lock says that an install runs.
func TestMachineCmdLeftoverALockThatCannotBeTaken(t *testing.T) { // AC4
	for name, spoil := range map[string]func(l *leftover, gitDir string){
		"no folder for the server": func(l *leftover, gitDir string) {
			pair := filepath.Dir(state.NewReader(gitDir, l.b).CursorPath())
			if err := os.MkdirAll(filepath.Dir(pair), 0o700); err != nil {
				l.t.Fatal(err)
			}
			l.write(pair, "")
		},
		"a lock file that cannot be opened": func(l *leftover, gitDir string) {
			dir, err := state.Open(gitDir, l.b)
			if err != nil {
				l.t.Fatal(err)
			}
			lock := filepath.Join(dir.Path(), "lock")
			l.write(lock, "")
			shut(l.t, lock)
		},
	} {
		t.Run(name, func(t *testing.T) {
			l := newLeftover(t)
			account := l.entry(l.b, l.cid, "b-id")
			l.own(l.b, account)
			other := l.newRepo(t.TempDir(), "Repo")
			l.record(filepath.Join(other, ".git"), other, l.b, account)
			l.editMachine(func(f *machine.File) { f.Repos[len(f.Repos)-1].On = false })
			spoil(l, filepath.Join(other, ".git"))
			code, all := l.uninstall()
			if got := l.revokes(); code != 0 || !slices.Equal(got, []string{"B b-id svc-b-id"}) {
				t.Errorf("exit %d, revokes %q: %s", code, got, all)
			}
		})
	}
}

// A record of the folder that is off counts for nothing, even while its lock is
// held: here an install of the folder runs.
func TestMachineCmdLeftoverAnInstallOfTheFolderItself(t *testing.T) { // AC4
	setWait(t, &installLockWait, 200*time.Millisecond)
	l := newLeftover(t)
	account := l.entry(l.a, l.cid, "a-id")
	l.own(l.a, account)
	// The record names the git directory of the folder by another path.
	link := filepath.Join(l.real(t.TempDir()), "link")
	if err := os.Symlink(l.repo, link); err != nil {
		t.Fatal(err)
	}
	l.editMachine(func(f *machine.File) { f.Repos[0].On, f.Repos[0].CommonDir = false, filepath.Join(link, ".git") })
	x := filepath.Join(l.real(t.TempDir()), "x.git")
	l.record(x, l.repo, l.a, account)
	l.editMachine(func(f *machine.File) { f.Repos[1].Repo = "github.com/Org/Other" })
	dir, err := state.Open(filepath.Join(l.repo, ".git"), l.a)
	if err != nil {
		t.Fatal(err)
	}
	unlock, err := dir.Lock()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unlock() }()
	code, all := l.uninstall()
	if got := l.revokes(); code != 0 || !slices.Equal(got, []string{"A a-id svc-a-id"}) {
		t.Errorf("exit %d, revokes %q: %s", code, got, all)
	}
	contain(t, all, `also signed out: "github.com/Org/Other"`)
}

// f-8vb3, row 28: the install ended after machine.json was read.
func TestMachineCmdLeftoverAnInstallThatJustEnded(t *testing.T) { // AC4
	l := newLeftover(t)
	gitDir := filepath.Join(l.repo, ".git")
	l.own(l.a, svcAccount(l.a, l.cid))
	read := l.machineFile().Repos[0]
	read.On = false
	if !installing(filepath.Join(l.cfgDir, "machine.json"), read) {
		t.Errorf("the record of %s is on by now", gitDir)
	}
}

// Only what config.json saved is looked for, and only what is linked to the
// folder.
func TestMachineCmdLeftoverWhatIsNotLookedAt(t *testing.T) {
	t.Run("a saved clone of another folder", func(t *testing.T) {
		l := newLeftover(t)
		l.own(l.a, l.entry(l.a, l.cid, "a-id"))
		l.old(l.a, "c-other", filepath.Join(t.TempDir(), "z"), "z-id")
		code, all := l.uninstall()
		if code != 0 || strings.Contains(all, "z-id") || strings.Contains(all, "c-other") {
			t.Errorf("exit %d: %s", code, all)
		}
	})
	t.Run("the home entry of an earlier clone that was not saved", func(t *testing.T) {
		l := newLeftover(t)
		l.own(l.b, l.entry(l.b, "c-older", "b-id"))
		account := l.entry(l.a, "c-older", "a-id")
		l.saveConfig(func(s *relayconf.Saved) { s.Server = l.a })
		code, all := l.uninstall("--server", l.b)
		if got := l.revokes(); code != 0 || !slices.Equal(got, []string{"B b-id svc-b-id"}) || !l.hasK(account) {
			t.Errorf("exit %d, revokes %q: %s", code, got, all)
		}
	})
}

// With a saved server, only the entry at home carries the saved id.
func TestMachineCmdLeftoverTheSavedIDUnderAnotherServer(t *testing.T) { // row 19
	l := newLeftover(t)
	l.own(l.b, l.entry(l.b, l.cid, "old-id"))
	l.old(l.a, l.cid, l.repo, "old-id")
	l.gone()
	l.check(l.cid, "old-id", want{revokes: []string{"B old-id svc-old-id", "A old-id tok"}})
}

// f-91nj: w links to x/../D where x is a link, so it names other/D, which is
// gone, and never the live repo D beside w.
func TestMachineCmdLeftoverADanglingLinkWithDotDot(t *testing.T) { // AC6, V7
	for name, c := range map[string]struct {
		target   string // of w, under root
		absolute bool
		saved    bool // config.json has old-id at w
	}{
		"relative":                   {target: "x/../D"},
		"absolute":                   {target: "x/../D", absolute: true},
		"after a folder that is not": {target: "gone/../D", saved: true},
	} {
		t.Run(name, func(t *testing.T) {
			l := newLeftover(t)
			d, account := l.repo, l.entry(l.a, l.cid, "d-id")
			l.own(l.a, account)
			root := filepath.Dir(d)
			if err := os.MkdirAll(filepath.Join(root, "other", "place"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(filepath.Join("other", "place"), filepath.Join(root, "x")); err != nil {
				t.Fatal(err)
			}
			target := strings.Replace(c.target, "D", filepath.Base(d), 1)
			if c.absolute {
				target = root + "/" + target // Join would take the ".." out
			}
			l.repo = filepath.Join(root, "w")
			if err := os.Symlink(target, l.repo); err != nil {
				t.Fatal(err)
			}
			records := func() []machine.Repo {
				return slices.DeleteFunc(l.machineFile().Repos, func(r machine.Repo) bool { return r.Path != d })
			}
			before := records()
			var want []string
			if c.saved {
				l.old(l.a, "cid-w", l.repo, "old-id")
				want = []string{"A old-id tok"} // that of w itself
			}
			_, all := l.uninstall()
			if got := l.revokes(); !slices.Equal(got, want) || !l.hasK(account) {
				t.Errorf("revokes %q, want %q, login of D kept %t: %s", got, want, l.hasK(account), all)
			}
			if got := records(); len(before) != 1 || !slices.Equal(got, before) {
				t.Errorf("records of D %+v, were %+v: %s", got, before, all)
			}
		})
	}
}

func TestMachineCmdLeftoverResolvingAPath(t *testing.T) { // AC6, V7
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	at := func(p string) string { return root + "/" + p } // uncleaned
	for _, dir := range []string{"d/sub", "d/t", "D", "other/place", "other/there", "b", "locked/in"} {
		if err := os.MkdirAll(at(dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(at("file"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for link, to := range map[string]string{
		"s": "d/sub", "l": "s/../t", "c1": "c2", "c2": "d",
		"c3": "c4", "c4": "nowhere/n", "end": "other/nothing",
		"x": "other/place", "there": "x/../there",
		"w": "x/../D", "wabs": at("x/../D"), "gx": "c3/../D", "dead": "nowhere/../D", "viafile": "file/../D",
		"loop": "loop", "p": "q", "q": "p", "a": "b",
	} {
		if err := os.Symlink(to, at(link)); err != nil {
			t.Fatal(err)
		}
	}
	shut(t, at("locked"))

	for _, p := range []string{"d", "d/sub", "l", "c1", "c1/sub", "s/..", "x/..", "x/../there", "there", "a", "file"} {
		want, err := filepath.EvalSymlinks(at(p))
		if err != nil {
			t.Fatal(err)
		}
		if got, ok := install.Resolve(at(p)); !ok || got != want {
			t.Errorf("%s: %q, %t, want %q", p, got, ok, want)
		}
	}
	for p, want := range map[string]string{
		"gone": "gone", "gone/more": "gone/more", "s/gone": "d/sub/gone", "l/gone": "d/t/gone", "c1/gone": "d/gone",
		"end": "other/nothing", "c3": "nowhere/n", "x/../gone": "other/gone",
		"w": "other/D", "wabs": "other/D", "w/.git": "other/D/.git",
		"a/W": "b/W", "a/W/.git": "b/W/.git", // V7
	} {
		if got, ok := install.Resolve(at(p)); !ok || got != at(want) {
			t.Errorf("%s: %q, %t, want %q", p, got, ok, at(want))
		}
	}
	for _, p := range []string{"loop", "loop/y", "p", "locked/in", "locked/gone", "dead", "gx", "viafile", "gone/../D", "file/../D"} {
		if got, ok := install.Resolve(at(p)); ok {
			t.Errorf("%s: resolved as %q", p, got)
		}
		for _, other := range []string{"D", "other/D", "d"} {
			if sameDir(at(p), at(other)) {
				t.Errorf("%s is taken for %s", p, other)
			}
		}
		if !sameDir(at(p), at(p)) {
			t.Errorf("%s does not name itself", p)
		}
	}
	// A relative path is not taken for one at the root.
	if got, ok := install.Resolve("gone/x"); ok || got != "gone/x" || sameDir("gone/x", "/gone/x") {
		t.Errorf("relative: %q, %t", got, ok)
	}
}

// f-05qr: a saved id held by an entry of unknown liveness is printed once.
func TestMachineCmdLeftoverAnUnknownTokenIsPrintedOnce(t *testing.T) { // AC6
	l := newLeftover(t)
	account := l.entry(l.a, l.cid, "old-id")
	l.own(l.a, account)
	z := l.newRepo(t.TempDir(), "Repo")
	l.record(filepath.Join(z, ".git"), z, l.a, account)
	l.old(l.a, l.cid, l.repo, "old-id")
	shut(t, z)
	all := l.none(1)
	if n := strings.Count(all, "rig-hq admin token revoke old-id"); n != 1 {
		t.Errorf("printed %d times: %s", n, all)
	}
}

// O5b: the saved path might still have the clone, but we cannot check.
func TestMachineCmdLeftoverUnreadableSavedFolder(t *testing.T) {
	setup := func(t *testing.T) (*leftover, string) {
		t.Helper()
		l := newLeftover(t)
		old := l.copyRepo(l.repo)
		l.old(l.a, l.cid, old, "old-id")
		shut(t, filepath.Dir(old))
		if _, err := os.Stat(old); !errors.Is(err, fs.ErrPermission) {
			t.Fatalf("want an inaccessible saved folder, got %v", err)
		}
		return l, old
	}
	check := func(t *testing.T, l *leftover, old string) string {
		t.Helper()
		all := l.none(1)
		contain(t, all, l.listed(old), "cannot tell", "permission denied", "Retry when the saved folder is readable")
		if strings.Contains(all, "admin token revoke old-id") || l.saved().Clones[l.cid].Path != old {
			t.Errorf("expected a retry at the saved path: %s", all)
		}
		return all
	}
	for _, gone := range []bool{false, true} {
		t.Run(fmt.Sprintf("retry gone=%t", gone), func(t *testing.T) {
			l, old := setup(t)
			check(t, l, old)
			if err := os.Chmod(filepath.Dir(old), 0o700); err != nil {
				t.Fatal(err)
			}
			if gone {
				if err := os.RemoveAll(old); err != nil {
					t.Fatal(err)
				}
				all := l.check(l.cid, "old-id", want{revokes: []string{"A old-id tok"}})
				contain(t, all, "service token revoked")
			} else {
				contain(t, l.none(0), l.listed(old))
			}
		})
	}
	t.Run("claim names the saved folder", func(t *testing.T) {
		l, old := setup(t)
		if err := state.WriteClaim(filepath.Join(l.repo, ".git"), state.Claim{ID: l.cid, Path: filepath.Join(old, ".git")}); err != nil {
			t.Fatal(err)
		}
		check(t, l, old)
	})
	t.Run("derived entry beside the saved id", func(t *testing.T) {
		l, old := setup(t)
		account := l.entry(l.a, l.cid, "entry-id")
		all := check(t, l, old)
		contain(t, all, strings.Replace(l.listed(old), "old-id", "entry-id", 1))
		if !l.hasK(account) {
			t.Error("derived entry removed")
		}
	})
	t.Run("only a derived entry", func(t *testing.T) {
		l, old := setup(t)
		l.old(l.a, l.cid, old, "")
		account := l.entry(l.a, l.cid, "entry-id")
		code, all := l.uninstall()
		if code != 1 || len(l.revokes()) != 0 || !l.hasK(account) || l.saved().Clones[l.cid].Path != old {
			t.Errorf("exit %d, revokes %q: %s", code, l.revokes(), all)
		}
		contain(t, all, strings.Replace(l.listed(old), "old-id", "entry-id", 1), "cannot tell", "permission denied")
	})
	for _, saved := range []bool{false, true} {
		t.Run(fmt.Sprintf("live entry saved server=%t", saved), func(t *testing.T) {
			l, old := setup(t)
			// Keep the clone here so the live login, not a held clone,
			// settles the token after the saved path has been checked.
			common := filepath.Join(l.repo, ".git")
			if err := state.WriteClaim(common, state.Claim{ID: l.cid, Path: common}); err != nil {
				t.Fatal(err)
			}
			server := l.a
			if !saved {
				l.old("", l.cid, old, "old-id")
				server = l.b
			}
			account := l.entry(server, l.cid, "old-id")
			l.live(server, account)
			all := l.none(0, "--server", l.a)
			if strings.Contains(all, "old-id") || strings.Contains(all, old) || !l.hasK(account) {
				t.Errorf("live token: %s", all)
			}
		})
	}
	t.Run("own record names the entry", func(t *testing.T) {
		l, _ := setup(t)
		account := l.entry(l.a, l.cid, "old-id")
		l.own(l.a, account)
		all := l.check(l.cid, "old-id", want{revokes: []string{"A old-id svc-old-id"}})
		contain(t, all, "service token revoked")
		if l.hasK(account) {
			t.Error("revoked entry remains")
		}
	})
}
