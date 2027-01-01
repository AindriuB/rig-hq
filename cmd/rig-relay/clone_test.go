package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/AindriuB/rig-hq/internal/relay/machine"
	"github.com/AindriuB/rig-hq/internal/relay/multi"
	"github.com/AindriuB/rig-hq/internal/relay/relayconf"
	"github.com/AindriuB/rig-hq/internal/relay/state"
)

// installedClone is e.repo, logged in and installed, with its login account.
func installedClone(t *testing.T) (e *ienv, x, account string) {
	t.Helper()
	e = newIenv(t)
	e.repo = e.real(e.repo)
	e.login()
	if code, out, errOut := e.add(e.repo); code != 0 {
		t.Fatalf("install: %d %s %s", code, out, errOut)
	}
	return e, e.repo, e.record().Account
}

// copyOf is cp -R of dir.
func (e *ienv) copyOf(dir string) string {
	e.t.Helper()
	to := filepath.Join(e.real(e.t.TempDir()), "copy")
	if out, err := exec.Command("/bin/cp", "-R", dir, to).CombinedOutput(); err != nil {
		e.t.Fatalf("cp: %v %s", err, out)
	}
	return to
}

func (e *ienv) mvTo(dir string) string {
	e.t.Helper()
	to := filepath.Join(e.real(e.t.TempDir()), "moved")
	if out, err := exec.Command("/bin/mv", dir, to).CombinedOutput(); err != nil {
		e.t.Fatalf("mv: %v %s", err, out)
	}
	return to
}

func (e *ienv) asked() int {
	e.hq.mu.Lock()
	defer e.hq.mu.Unlock()
	return len(e.hq.reqs)
}

func (e *ienv) newID(dir string) (int, string, string) {
	e.t.Helper()
	return e.run("", "new-id", "--repo", dir, "--config", filepath.Join(e.cfgDir, "config.json"))
}

func (e *ienv) statusOf(dir string) (int, string, string) {
	e.t.Helper()
	return e.cli("status", "--repo", dir, "--rig", filepath.Join(e.bin, "rig"), "--json")
}

func (e *ienv) idAt(dir string) string {
	e.t.Helper()
	id, err := state.NewReader(e.common(dir), "").CloneID()
	if err != nil {
		e.t.Fatal(err)
	}
	return id
}

// spoilClaim makes the claim of dir unreadable, and gives its path.
func (e *ienv) spoilClaim(dir string) string {
	e.t.Helper()
	p := state.ClaimPath(e.common(dir))
	if err := os.Remove(p); err != nil {
		e.t.Fatal(err)
	}
	if err := os.Mkdir(p, 0o700); err != nil {
		e.t.Fatal(err)
	}
	return p
}

// 77-1: a copy that was never installed uses no login, so uninstall of the
// original ends none that the copy uses.
func TestMachineCmdCloneCopyNeverInstalledIsRefused(t *testing.T) { // AC8
	e := newIenv(t)
	e.repo = e.real(e.repo)
	var during func()
	e.intercept(func(method, path, _ string) int {
		if during != nil && path == "/v1/events" {
			run := during
			during = nil
			run()
		}
		return 0
	})
	e.login()
	x := e.repo
	if code, out, errOut := e.add(x); code != 0 {
		t.Fatalf("install: %d %s %s", code, out, errOut)
	}
	account := e.record().Account
	x2 := e.copyOf(x)
	uninstall := func() {
		deletes := len(e.deletes())
		code, out, errOut := e.cli("uninstall", "--repo", x)
		if code != 0 || len(e.deletes())-deletes != 1 || e.hasK(account) {
			t.Errorf("uninstall of the original: exit %d, %d revokes: %s %s", code, len(e.deletes())-deletes, out, errOut)
		}
	}
	asked := e.asked()
	code, out, errOut := e.add(x2)
	if code != 7 || e.asked() != asked || !strings.Contains(out+errOut, "new-id --repo '"+x2+"'") {
		t.Errorf("install of the copy: exit %d, %d requests: %s %s", code, e.asked()-asked, out, errOut)
	}
	uninstall()
	if code, out, errOut := e.add(x); code != 0 {
		t.Fatalf("install: %d %s %s", code, out, errOut)
	}
	if code, out, errOut := e.newID(x2); code != 0 {
		t.Fatalf("new-id: %d %s %s", code, out, errOut)
	}
	ran := false
	during = func() { ran = true; uninstall() }
	// From the start: the copy has the original's cursor, with nothing new.
	if code, out, errOut := e.add(x2, "--from-start"); code != 0 {
		t.Fatalf("install of the copy: %d %s %s", code, out, errOut)
	}
	copied, _ := recordOf(e.machineFile(), e.common(x2), e.server)
	k, err := e.cred(copied.Account)
	if !ran || err != nil || copied.Account == account || e.hq.revoked[k.ID] {
		t.Fatalf("ran %t, the copy's login %q: %v", ran, copied.Account, err)
	}
}

func TestMachineCmdCloneInstall(t *testing.T) { // AC2
	t.Run("held", func(t *testing.T) {
		e, x, _ := installedClone(t)
		moved := e.mvTo(x)
		asked, before := e.asked(), e.read("machine.json")
		code, out, errOut := e.add(moved, "--invite", "-")
		if code == 0 {
			t.Fatalf("exit 0: %s %s", out, errOut)
		}
		code, out, errOut = e.add(moved)
		if code != 7 || e.asked() != asked || e.read("machine.json") != before {
			t.Fatalf("exit %d, %d requests: %s %s", code, e.asked()-asked, out, errOut)
		}
		if all := out + errOut; !strings.Contains(all, moved) || !strings.Contains(all, x) || !strings.Contains(all, "new-id --repo '"+moved+"'") {
			t.Fatalf("says %s", all)
		}
	})
	t.Run("held, and new-id would refuse", func(t *testing.T) {
		e, x, _ := installedClone(t)
		moved := e.mvTo(x)
		d, err := state.Open(e.common(moved), "https://old.example")
		if err != nil {
			t.Fatal(err)
		}
		unlock, err := d.Lock()
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = unlock() }()
		code, out, errOut := e.add(moved)
		if all := out + errOut; code != 7 || !strings.Contains(all, "holds a lock") || strings.Contains(all, "new-id --repo") {
			t.Fatalf("exit %d: %s", code, all)
		}
	})
	t.Run("cannot tell", func(t *testing.T) {
		e, x, _ := installedClone(t)
		p := e.spoilClaim(x)
		asked, before := e.asked(), e.read("machine.json")
		code, out, errOut := e.add(x)
		if code != 1 || e.asked() != asked || e.read("machine.json") != before || !strings.Contains(errOut, p) {
			t.Fatalf("exit %d, %d requests: %s %s", code, e.asked()-asked, out, errOut)
		}
	})
	// A join would write into the entry that the other record names.
	t.Run("another record names the login it would join", func(t *testing.T) {
		e, x, account := installedClone(t)
		e.editMachine(func(f *machine.File) {
			other := f.Repos[0]
			other.CommonDir = filepath.Join(filepath.Dir(x), "gone", ".git")
			f.Repos[0].Account = ""
			f.Repos = append(f.Repos, other)
		})
		asked := e.asked()
		if code, out, errOut := e.add(x); code != 7 || e.asked() != asked || !e.hasK(account) {
			t.Fatalf("install: exit %d, %d requests: %s %s", code, e.asked()-asked, out, errOut)
		}
		if code, out, errOut := e.statusOf(x); code != 7 || e.asked() != asked {
			t.Fatalf("status: exit %d: %s %s", code, out, errOut)
		}
	})
	t.Run("owner", func(t *testing.T) {
		e, x, account := installedClone(t)
		if code, out, errOut := e.add(x); code != 0 || e.record().Account != account {
			t.Fatalf("exit %d, account %q: %s %s", code, e.record().Account, out, errOut)
		}
	})
}

func TestMachineCmdCloneUninstall(t *testing.T) { // AC2
	held := func(t *testing.T, away bool) {
		e, x, account := installedClone(t)
		k, err := e.cred(account)
		if err != nil {
			t.Fatal(err)
		}
		x2 := e.copyOf(x)
		if away {
			if err := os.Rename(x, x+".away"); err != nil {
				t.Fatal(err)
			}
		}
		deletes := len(e.deletes())
		code, out, errOut := e.cli("uninstall", "--repo", x2)
		if code != 0 || len(e.deletes()) != deletes || !e.hasK(account) {
			t.Fatalf("exit %d, %d revokes: %s %s", code, len(e.deletes())-deletes, out, errOut)
		}
		e.wantOff(filepath.Join(x2, ".git"))
		if listed := strings.Contains(errOut, k.ID) && strings.Contains(errOut, "uninstall --repo "+shellQuote(x)); listed != away {
			t.Fatalf("listed %t: %s", listed, errOut)
		}
		if !away && strings.Contains(out+errOut, k.ID) {
			t.Fatalf("a live login is named: %s%s", out, errOut)
		}
	}
	t.Run("held, its login in use", func(t *testing.T) { held(t, false) })
	t.Run("held, its original away", func(t *testing.T) { held(t, true) })
	t.Run("cannot tell", func(t *testing.T) {
		e, x, account := installedClone(t)
		k, err := e.cred(account)
		if err != nil {
			t.Fatal(err)
		}
		e.spoilClaim(x)
		deletes := len(e.deletes())
		code, out, errOut := e.cli("uninstall", "--repo", x)
		if code != 1 || len(e.deletes()) != deletes || !e.hasK(account) || !strings.Contains(errOut, "rig-hq admin token revoke "+k.ID) {
			t.Fatalf("exit %d, %d revokes: %s %s", code, len(e.deletes())-deletes, out, errOut)
		}
		e.wantOff(filepath.Join(x, ".git"))
	})
	t.Run("cannot tell, machine.json", func(t *testing.T) {
		e, x, account := installedClone(t)
		e.write(filepath.Join(e.cfgDir, "machine.json"), "{bad")
		deletes := len(e.deletes())
		code, out, errOut := e.cli("uninstall", "--repo", x)
		if code != 1 || len(e.deletes()) != deletes || !e.hasK(account) {
			t.Fatalf("exit %d, %d revokes: %s %s", code, len(e.deletes())-deletes, out, errOut)
		}
	})
	t.Run("owner", func(t *testing.T) {
		e, x, account := installedClone(t)
		deletes := len(e.deletes())
		code, out, errOut := e.cli("uninstall", "--repo", x)
		if code != 0 || len(e.deletes())-deletes != 1 || e.hasK(account) {
			t.Fatalf("exit %d, %d revokes: %s %s", code, len(e.deletes())-deletes, out, errOut)
		}
	})
}

func TestMachineCmdCloneStatus(t *testing.T) { // AC2
	t.Run("held", func(t *testing.T) {
		e, x, _ := installedClone(t)
		moved := e.mvTo(x)
		asked, before := e.asked(), e.read("machine.json")
		code, out, errOut := e.statusOf(moved)
		r := report1(t, out)
		if code != 7 || r.State != "not_installed" || e.asked() != asked || e.read("machine.json") != before {
			t.Fatalf("exit %d, %d requests: %s %s", code, e.asked()-asked, out, errOut)
		}
		if !strings.Contains(r.Error, moved) || !strings.Contains(r.Error, x) || len(r.NextAction) != 1 || !strings.Contains(r.NextAction[0], "new-id --repo '"+moved+"'") {
			t.Fatalf("says %q %q", r.Error, r.NextAction)
		}
		if _, err := os.Stat(state.ClaimPath(e.common(moved))); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("cannot tell", func(t *testing.T) {
		e, x, _ := installedClone(t)
		p := e.spoilClaim(x)
		asked := e.asked()
		code, out, errOut := e.statusOf(x)
		if code != 1 || e.asked() != asked || !strings.Contains(errOut, p) {
			t.Fatalf("exit %d: %s %s", code, out, errOut)
		}
	})
	t.Run("owner", func(t *testing.T) {
		e, x, _ := installedClone(t)
		if code, out, errOut := e.statusOf(x); code != 0 {
			t.Fatalf("exit %d: %s %s", code, out, errOut)
		}
	})
}

func TestMachineCmdCloneNewID(t *testing.T) { // AC2, AC7
	t.Run("owner", func(t *testing.T) {
		e, x, _ := installedClone(t)
		id, asked := e.idAt(x), e.asked()
		code, out, errOut := e.newID(x)
		if code != 1 || !strings.Contains(errOut, "nothing to do") || e.idAt(x) != id || e.asked() != asked {
			t.Fatalf("exit %d: %s %s", code, out, errOut)
		}
	})
	t.Run("cannot tell", func(t *testing.T) {
		e, x, _ := installedClone(t)
		id, before := e.idAt(x), e.read("machine.json")
		p := e.spoilClaim(x)
		code, out, errOut := e.newID(x)
		if code != 1 || !strings.Contains(errOut, p) || e.idAt(x) != id || e.read("machine.json") != before {
			t.Fatalf("exit %d: %s %s", code, out, errOut)
		}
	})
	t.Run("held: off, and the claimed folder gone", func(t *testing.T) {
		e, x, _ := installedClone(t)
		e.editMachine(func(f *machine.File) {
			for i := range f.Repos {
				f.Repos[i].On = false
			}
		})
		moved := e.mvTo(x)
		asked := e.asked()
		code, out, errOut := e.newID(moved)
		id := e.idAt(moved)
		if code != 0 || e.asked() != asked || !strings.Contains(out, id) {
			t.Fatalf("exit %d: %s %s", code, out, errOut)
		}
		for _, want := range []string{"rig-relay install --repo '" + moved + "'", "rig-relay uninstall --repo '" + x + "'"} {
			if !strings.Contains(out, want) {
				t.Errorf("no %q in %s", want, out)
			}
		}
	})
}

// run --once and serve send the repo key that run --once sent before.
func TestMachineCmdCloneRunKeyAfterNewID(t *testing.T) { // AC7
	e, x, _ := installedClone(t)
	e.allow("github.com/Org/*")
	e.git(x, "remote", "add", "upstream", "git@github.com:Org/Up.git")
	cfg := filepath.Join(e.cfgDir, "config.json")
	if err := relayconf.UpdateSaved(cfg, "", func(s *relayconf.Saved) error {
		if s.Clones == nil {
			s.Clones = map[string]relayconf.Clone{}
		}
		s.Clones[e.idAt(x)] = relayconf.Clone{Path: x, Remote: "upstream"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	runOnce := func(dir string) string {
		t.Helper()
		n := len(e.sent())
		if code, out, errOut := e.cli("run", "--once", "--from-start", "--repo", dir, "--rig", filepath.Join(e.bin, "rig")); code != 0 {
			t.Fatalf("run: %d %s %s", code, out, errOut)
		}
		sent := e.sent()
		if len(sent) == n {
			t.Fatal("run sent nothing")
		}
		return sent[len(sent)-1]
	}
	want := runOnce(x)
	moved := e.mvTo(x)
	if code, out, errOut := e.newID(moved); code != 0 {
		t.Fatalf("new-id: %d %s %s", code, out, errOut)
	}
	if got := runOnce(moved); got != want || want != "github.com/Org/Up" {
		t.Fatalf("run sends %q, before %q", got, want)
	}
	n := len(e.sent())
	e.listed(moved)
	e.rescan(moved)
	stop := e.service()
	e.waitPair(moved, e.server, multi.Delivering)
	e.until("serve sends", func() bool { return len(e.sent()) > n })
	stop()
	for _, got := range e.sent()[n:] {
		if got != want {
			t.Fatalf("serve sends %q, want %q", got, want)
		}
	}
}

// install turns on a repo that an off record holds by another path, and no
// other folder or server.
func TestMachineCmdCloneInstallTurnsOnARepoOffByAPath(t *testing.T) { // point 5
	e, x, _ := installedClone(t)
	if code, out, errOut := e.cli("uninstall", "--repo", x); code != 0 {
		t.Fatalf("uninstall: %d %s %s", code, out, errOut)
	}
	away := filepath.Join(e.real(t.TempDir()), "gone", ".git")
	const other = "https://other.example"
	e.editMachine(func(f *machine.File) {
		f.Repos = append(f.Repos,
			machine.Repo{CommonDir: filepath.Join(x, ".git"), Server: other, Move: "moved"},
			machine.Repo{CommonDir: away, Server: e.server, Move: "moved"})
	})
	y := e.mvTo(x)
	if err := os.Symlink(y, x); err != nil {
		t.Fatal(err)
	}
	e.repo = y
	if code, out, errOut := e.add(y); code != 0 {
		t.Fatalf("install: %d %s %s", code, out, errOut)
	}
	left := map[string]bool{} // off records, by git directory and server
	for _, r := range e.machineFile().Repos {
		if !r.On {
			left[r.CommonDir+" "+r.Server] = true
		}
	}
	for _, want := range []string{filepath.Join(x, ".git") + " " + other, away + " " + e.server} {
		if !left[want] {
			t.Errorf("no off record %s: %v", want, left)
		}
	}
	if code, out, errOut := e.statusOf(y); code != 0 {
		t.Errorf("status: %d %s %s", code, out, errOut)
	}
	for _, run := range []string{"serve", "serve again"} {
		_ = os.Remove(filepath.Join(e.cfgDir, "status.json"))
		stop := e.serve()
		e.until(run+" delivers "+y, func() bool {
			st, err := multi.ReadStatus(filepath.Join(e.cfgDir, "status.json"))
			return err == nil && slices.ContainsFunc(st.Pairs, func(p multi.Pair) bool {
				return p.Server == e.server && p.CommonDir == filepath.Join(y, ".git") && p.State == multi.Delivering
			})
		})
		stop()
	}
}

// A gone folder whose record names the same login does not stop the owner's
// own install.
func TestMachineCmdCloneInstallReplacesOnlyItsOwnToken(t *testing.T) { // point 4
	e, x, account := installedClone(t)
	gone := machine.Repo{CommonDir: filepath.Join(e.real(t.TempDir()), "gone", ".git"), Server: e.server,
		Repo: orgRepo, Account: account, On: true, Move: "moved"}
	e.editMachine(func(f *machine.File) { f.Repos = append(f.Repos, gone) })
	old, err := e.cred(account)
	if err != nil {
		t.Fatal(err)
	}
	if code, out, errOut := e.add(x); code != 0 {
		t.Fatalf("install: %d %s %s", code, out, errOut)
	}
	now, err := e.cred(account)
	if err != nil || now.ID == old.ID {
		t.Fatalf("token %q then %q: %v", old.ID, now.ID, err)
	}
	if !slices.Contains(e.machineFile().Repos, gone) || e.record().Account != account {
		t.Fatalf("records %+v", e.machineFile().Repos)
	}
	code, out, errOut := e.statusOf(x)
	if r := report1(t, out); code != 0 || r.State == "not_installed" {
		t.Fatalf("status: %d %s %s", code, out, errOut)
	}
}

// Only an own record that names the login itself is exempt from point 1.
func TestMachineCmdCloneInstallHeldByAnotherOwnAccount(t *testing.T) { // point 4
	for name, own := range map[string]func(server string) string{
		"the developer login":   func(server string) string { return server },
		"another clone's login": func(server string) string { return "svc:other@" + server },
	} {
		t.Run(name, func(t *testing.T) {
			e, x, account := installedClone(t)
			e.editMachine(func(f *machine.File) {
				gone := f.Repos[0]
				gone.CommonDir = filepath.Join(e.real(t.TempDir()), "gone", ".git")
				f.Repos[0].Account = own(e.server)
				f.Repos = append(f.Repos, gone)
			})
			asked := e.asked()
			if code, out, errOut := e.add(x); code != 7 || e.asked() != asked || !e.hasK(account) {
				t.Errorf("install: exit %d, %d requests: %s %s", code, e.asked()-asked, out, errOut)
			}
			asked = e.asked()
			if code, out, errOut := e.statusOf(x); code != 7 || e.asked() != asked || !e.hasK(account) {
				t.Errorf("status: exit %d, %d requests: %s %s", code, e.asked()-asked, out, errOut)
			}
		})
	}
}
