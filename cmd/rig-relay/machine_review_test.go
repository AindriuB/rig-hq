package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AindriuB/rig-hq/internal/relay/install"
	"github.com/AindriuB/rig-hq/internal/relay/machine"
	"github.com/AindriuB/rig-hq/internal/relay/relayconf"
	"github.com/AindriuB/rig-hq/internal/relay/repos"
	"github.com/AindriuB/rig-hq/internal/relay/state"
)

// oldInstall is what an older relay left for the repo: the server and a clone
// record in config.json, its token in the store, and no machine.json. It
// returns the token's entry.
func (e *ienv) oldInstall(serverAsSaved, extraClone string) string {
	e.t.Helper()
	e.login()
	e.noMachineFile()
	dir, err := state.Open(filepath.Join(e.repo, ".git"), e.server)
	if err != nil {
		e.t.Fatal(err)
	}
	id, err := dir.CloneID()
	if err != nil {
		e.t.Fatal(err)
	}
	e.hq.mu.Lock()
	e.hq.svc["svc-old"] = "old-id"
	e.hq.mu.Unlock()
	account := svcAccount(e.server, id)
	e.setK(account, `{"kind":"bearer","token":"svc-old","id":"old-id"}`)
	cfg := filepath.Join(e.cfgDir, "config.json")
	e.write(cfg, `{"server":"`+serverAsSaved+`","clones":{"`+id+`":{"path":`+jsonString(e.repo)+extraClone+`}}}`)
	if err := os.Chmod(cfg, 0o600); err != nil {
		e.t.Fatal(err)
	}
	return account
}

func jsonString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// uninstallSaved runs uninstall --repo with the server from config.json alone.
func (e *ienv) uninstallSaved() (int, string, string) {
	e.t.Helper()
	return e.run("", append([]string{"uninstall", "--repo", e.repo}, e.bareFlags("--server")...)...)
}

func TestMachineCmdUninstallReadsTheSavedServerInNormalForm(t *testing.T) { // f-3hj2
	for name, record := range map[string]string{"no saved id": "", "saved id": `,"service_token_id":"old-id"`} {
		t.Run(name, func(t *testing.T) {
			e := newIenv(t)
			account := e.oldInstall(e.server+"/", record)
			code, out, errOut := e.uninstallSaved()
			if code != 0 || len(e.deletes()) != 1 || e.hasK(account) {
				t.Fatalf("exit %d, %d deletes, entry kept %t: %s %s", code, len(e.deletes()), e.hasK(account), out, errOut)
			}
		})
	}
}

// duringScan runs do while the first scan of rig is under way.
func (e *ienv) duringScan(do func()) (wait func()) {
	e.t.Helper()
	started, goOn := filepath.Join(e.bin, "scan-started"), filepath.Join(e.bin, "scan-go")
	e.write(filepath.Join(e.bin, "rig"), strings.Replace(ienvRig, "events) ",
		"events) : > '"+started+"'; while [ ! -f '"+goOn+"' ]; do /bin/sleep 0.05; done; ", 1))
	done := make(chan struct{})
	quit := make(chan struct{})
	go func() {
		defer close(done)
		for {
			if _, err := os.Stat(started); err == nil {
				break
			}
			select {
			case <-quit:
				return
			case <-time.After(20 * time.Millisecond):
			}
		}
		do()
		if err := os.WriteFile(goOn, nil, 0o600); err != nil {
			e.t.Error(err)
		}
	}()
	return func() { close(quit); <-done }
}

func TestMachineCmdARuleAddedDuringTheSyncStopsTheLastRequest(t *testing.T) { // f-r7yg
	e := newIenv(t)
	e.login()
	wait := e.duringScan(func() {
		var out, errOut bytes.Buffer
		if code := run(context.Background(), []string{"deny", orgRepo, "--config", filepath.Join(e.cfgDir, "config.json")},
			os.Getenv, strings.NewReader(""), &out, &errOut); code != 0 {
			e.t.Errorf("deny: %d %s", code, errOut.String())
		}
	})
	code, out, errOut := e.add(e.repo, "--json")
	wait()
	r := report1(t, out)
	if code != 7 || r.State != "not_installed" || !strings.Contains(r.Error, "is denied") {
		t.Fatalf("exit %d %s %s", code, out, errOut)
	}
	paths := e.hq.paths()
	if _, after, ok := strings.Cut(paths, "POST /v1/relay-tokens"); !ok || strings.Contains(after, "GET /v1/me") || strings.Contains(after, "/v1/events") {
		t.Errorf("requests after the token: %s", paths)
	}
}

// The login comes due as the service starts and its first save fails.
func TestMachineCmdInstallSavesALoginRenewedForItsLastRequest(t *testing.T) { // f-j35y
	e := newIenv(t)
	e.hq.mode = "oidc"
	e.hq.devTokens["a2"] = true
	held := t.TempDir()
	if err := os.Chmod(held, 0o700); err != nil {
		t.Fatal(err)
	}
	e.store = filepath.Join(held, "creds.json")
	t.Cleanup(func() { _ = os.Chmod(held, 0o700) })
	installed := func() bool {
		return slices.ContainsFunc(e.systemctlCalls(), func(c string) bool { return strings.Contains(c, "restart") })
	}
	e.intercept(func(_, path, _ string) int {
		if path == "/v1/me" && installed() {
			_ = os.Chmod(held, 0o700) // the folder was closed only for the first save
		}
		return 0
	})
	var issued atomic.Int32
	var closed atomic.Bool
	is := oidcIssuer(t, func(w http.ResponseWriter, _ *http.Request) {
		if installed() && closed.CompareAndSwap(false, true) {
			_ = os.Chmod(held, 0o500)
		}
		fmt.Fprintf(w, `{"access_token":"a2","refresh_token":"r%d","expires_in":1}`, issued.Add(1))
	})
	e.storeOIDC(is.URL, "r0")
	if code, out, errOut := e.add(e.repo); code != 0 {
		t.Fatalf("exit %d %s %s", code, out, errOut)
	}
	cred, err := e.cred(e.server)
	if want := fmt.Sprintf("r%d", issued.Load()); err != nil || !closed.Load() || cred.Refresh != want {
		t.Fatalf("stored %q, the issuer's last is %q (closed %t) %v", cred.Refresh, want, closed.Load(), err)
	}
}

func TestMachineCmdScanWithNoKnownServerNamesNone(t *testing.T) { // f-rgz3
	old := repos.TempRoots
	repos.TempRoots = nil
	t.Cleanup(func() { repos.TempRoots = old })
	for name, servers := range map[string][]string{"a clean machine": nil, "two servers": {"https://a.example", "https://b.example"}} {
		t.Run(name, func(t *testing.T) {
			e := newIenv(t)
			cfg := filepath.Join(e.cfgDir, "config.json")
			for i, s := range servers {
				if code, _, errOut := e.run("", "allow", fmt.Sprintf("github.com/Elsewhere/r%d", i), "--server", s, "--team", "t1", "--config", cfg); code != 0 {
					t.Fatalf("allow: %d %s", code, errOut)
				}
			}
			root := t.TempDir()
			dir := e.newRepo(filepath.Join(root, "in"), "In")
			for _, args := range [][]string{
				{"-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "--allow-empty", "-m", "x"},
				{"update-ref", "refs/rig/tasks/t-1", "HEAD"},
			} {
				if o, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
					t.Fatalf("git %v: %v %s", args, err, o)
				}
			}
			code, out, errOut := e.run("", "install", "--scan", root, "--rig", filepath.Join(e.bin, "rig"), "--config", cfg)
			if code != 0 || !strings.Contains(out, "rig-relay allow 'github.com/Org/In' --server 'URL'") || strings.Contains(out, "localhost") {
				t.Fatalf("exit %d %s %s", code, out, errOut)
			}
		})
	}
}

func TestMachineCmdALaterInstallKeepsTheServicesRigAndInterval(t *testing.T) { // f-4mtz
	// Linux only: launchctl is run by its absolute path, which no test here can fake.
	e := newIenv(t)
	e.login()
	unit := e.machineUnit()
	odd := filepath.Join(t.TempDir(), `ri%g $x "2"`)
	e.write(odd, ienvRig)
	other := filepath.Join(t.TempDir(), "rig3")
	e.write(other, ienvRig)
	check := func(rig, interval string, args ...string) {
		t.Helper()
		if code, _, errOut := e.cli("install", args...); code != 0 {
			t.Fatalf("%v: %d %s", args, code, errOut)
		}
		got, ok := e.installedService()
		if !ok || got.Rig != rig || got.Interval != interval {
			b, _ := os.ReadFile(unit)
			t.Fatalf("after %v: %+v, want %q %s\n%s", args, got, rig, interval, b)
		}
	}
	check(odd, "30s", "--repo", e.repo, "--rig", odd, "--interval", "30s")
	check(odd, "30s", "--repo", e.newRepo(t.TempDir(), "Two"))
	check(odd, "1m0s", "--interval", "1m")
	check(other, "1m0s", "--rig", other)
	t.Setenv("RIGHQ_RELAY_INTERVAL", "40s")
	check(other, "40s")
	t.Setenv("RIGHQ_RELAY_INTERVAL", "")
	cfg := filepath.Join(e.cfgDir, "config.json")
	e.write(cfg, `{"interval":"50s"}`)
	if err := os.Chmod(cfg, 0o600); err != nil {
		t.Fatal(err)
	}
	check(other, "50s")
	// A rig that is gone cannot be kept: the one on PATH is taken.
	if err := os.Remove(other); err != nil {
		t.Fatal(err)
	}
	check(filepath.Join(e.bin, "rig"), "50s")
}

// installedService is the rig and interval of the written service.
func (e *ienv) installedService() (install.MachineSpec, bool) {
	p, err := install.For(installGOOS)
	if err != nil {
		e.t.Fatal(err)
	}
	return p.(install.Machine).InstalledMachine(install.Env{Getenv: os.Getenv})
}

// onRecords is which of the records of the git directory are on.
func (e *ienv) onRecords(clone string) (on []bool) {
	e.t.Helper()
	real, err := filepath.EvalSymlinks(clone)
	if err != nil {
		e.t.Fatal(err)
	}
	for _, r := range e.machineFile().Repos {
		if r.CommonDir == filepath.Join(real, ".git") {
			on = append(on, r.On)
		}
	}
	return on
}

func TestMachineCmdInstallTurnsOnOnlyTheFolderItNames(t *testing.T) { // f-m1jd
	e := newIenv(t)
	e.login()
	b := e.newRepo(t.TempDir(), "Repo")
	for _, args := range [][]string{
		{"install", "--repo", e.repo}, {"install", "--repo", b}, {"uninstall", "--repo", b},
	} {
		if args[0] == "install" {
			args = append(args, "--rig", filepath.Join(e.bin, "rig"))
		}
		if code, _, errOut := e.cli(args[0], args[1:]...); code != 0 {
			t.Fatalf("%v: %d %s", args, code, errOut)
		}
	}
	// Also when this one fails after the rule was written.
	for _, mintErr := range []int{500, 0} {
		e.hq.mintErr = mintErr
		code, _, errOut := e.add(e.repo)
		if (code != 0) != (mintErr != 0) {
			t.Fatalf("install: %d %s", code, errOut)
		}
		if got := e.onRecords(b); !slices.Equal(got, []bool{false}) {
			t.Fatalf("mint %d: the folder turned off is %v", mintErr, got)
		}
	}
	if got := e.onRecords(e.repo); !slices.Equal(got, []bool{true}) {
		t.Fatalf("the folder named is %v", got)
	}
}

func TestMachineCmdANoToTheRemoteQuestionLeavesEveryRecord(t *testing.T) { // f-m1jd
	e := newIenv(t)
	e.login()
	for _, args := range [][]string{{"install", "--repo", e.repo, "--rig", filepath.Join(e.bin, "rig")}, {"uninstall", "--repo", e.repo}} {
		if code, _, errOut := e.cli(args[0], args[1:]...); code != 0 {
			t.Fatalf("%v: %d %s", args, code, errOut)
		}
	}
	before := e.machineFile().Repos
	e.gitRemote("remote", "add", "up", "git@github.com:Other/Fork.git")
	if code, _, errOut := e.add(e.repo); code != 7 {
		t.Fatalf("install: %d %s", code, errOut)
	}
	if got := e.machineFile().Repos; !slices.Equal(got, before) {
		t.Fatalf("records %+v, were %+v", got, before)
	}
}

func TestMachineCmdUninstallRecordsTheSavedServerAsOff(t *testing.T) { // f-39dn
	e := newIenv(t)
	e.oldInstall(e.server, "")
	if code, out, errOut := e.uninstallSaved(); code != 0 {
		t.Fatalf("exit %d %s %s", code, out, errOut)
	}
	e.allow("github.com/Org/*")
	e.checkOff()
}

func TestMachineCmdUninstallWithNoServerSaysNothingWasRecorded(t *testing.T) { // f-39dn
	e := newIenv(t)
	code, out, errOut := e.run("", append([]string{"uninstall", "--repo", e.repo}, e.bareFlags("--server")...)...)
	if code != 1 || !strings.Contains(errOut, "nothing was recorded") || len(e.records()) != 0 {
		t.Fatalf("exit %d %s %s %+v", code, out, errOut, e.records())
	}
}

// threeCommands runs run, logout and login with no --server.
func (e *ienv) threeCommands(flags ...string) (codes []int, errOuts string) {
	e.t.Helper()
	bare := append(e.bareFlags("--server"), flags...)
	for _, c := range []struct {
		stdin string
		args  []string
	}{
		{"", []string{"run", "--once", "--repo", e.repo, "--rig", filepath.Join(e.bin, "rig")}},
		{"", []string{"logout"}},
		{"tok\n", []string{"login", "--token"}},
	} {
		code, _, errOut := e.run(c.stdin, append(c.args, bare...)...)
		codes, errOuts = append(codes, code), errOuts+errOut
	}
	return codes, errOuts
}

func TestMachineCmdTheOneKnownServerIsUsed(t *testing.T) { // f-b9nv
	e := newIenv(t)
	code, _, errOut := e.run(e.invite("t1")+"\n", append([]string{"install", "--invite", "-", "--repo", e.repo,
		"--rig", filepath.Join(e.bin, "rig")}, e.bareFlags("--server")...)...)
	if code != 0 {
		t.Fatalf("install: %d %s", code, errOut)
	}
	if codes, errOuts := e.threeCommands(); !slices.Equal(codes, []int{0, 0, 0}) {
		t.Fatalf("exit %v %s", codes, errOuts)
	}
	if _, err := e.cred(e.server); err != nil {
		t.Errorf("not stored under the known server: %v", err)
	}
}

func TestMachineCmdSeveralKnownServersAreNamed(t *testing.T) { // f-b9nv
	e := newIenv(t)
	for i, s := range []string{"https://a.example", "https://b.example"} {
		if code, _, errOut := e.run("", "allow", fmt.Sprintf("github.com/Org/r%d", i), "--server", s, "--team", "t1",
			"--config", filepath.Join(e.cfgDir, "config.json")); code != 0 {
			t.Fatalf("allow: %d %s", code, errOut)
		}
	}
	codes, errOuts := e.threeCommands()
	if !slices.Equal(codes, []int{2, 2, 2}) || strings.Count(errOuts, "https://a.example, https://b.example") != 3 || !strings.Contains(errOuts, "--server") {
		t.Fatalf("exit %v %s", codes, errOuts)
	}
}

func TestMachineCmdWithNoKnownServerTheMessageStays(t *testing.T) { // f-b9nv
	e := newIenv(t)
	codes, errOuts := e.threeCommands()
	if !slices.Equal(codes, []int{2, 2, 2}) || strings.Count(errOuts, relayconf.ErrServerNotSet.Error()) != 3 {
		t.Fatalf("exit %v %s", codes, errOuts)
	}
}

// A relay of today: its server is set, whatever machine.json knows.
func TestMachineCmdASetServerWins(t *testing.T) { // f-b9nv
	for _, from := range []string{"config.json", "variable"} {
		t.Run(from, func(t *testing.T) {
			e := newIenv(t)
			cfg := filepath.Join(e.cfgDir, "config.json")
			if code, _, errOut := e.run("", "allow", "github.com/Org/Repo", "--server", "https://other.invalid", "--team", "t1", "--config", cfg); code != 0 {
				t.Fatalf("allow: %d %s", code, errOut)
			}
			if from == "variable" {
				t.Setenv("RIGHQ_RELAY_SERVER", e.server)
			} else {
				e.write(cfg, `{"server":"`+e.server+`"}`)
				if err := os.Chmod(cfg, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			e.login()
			if codes, errOuts := e.threeCommands(); !slices.Equal(codes, []int{0, 0, 0}) || len(e.sent()) != 1 {
				t.Fatalf("exit %v, %d sends: %s", codes, len(e.sent()), errOuts)
			}
		})
	}
}

// runDamaged adds the remote up, cuts machine.json short and runs once.
func (e *ienv) runDamaged(extra ...string) (int, string) {
	e.t.Helper()
	path := filepath.Join(e.cfgDir, "machine.json")
	b, err := os.ReadFile(path)
	if err != nil {
		e.t.Fatal(err)
	}
	e.write(path, string(b[:len(b)-5]))
	code, _, errOut := e.run("", append(append([]string{"run", "--once", "--repo", e.repo, "--rig", filepath.Join(e.bin, "rig")}, e.flags()...), extra...)...)
	return code, errOut
}

func TestMachineCmdRunStopsWhenTheChosenRemoteCannotBeRead(t *testing.T) { // f-ttqd
	e := newIenv(t)
	e.login()
	e.gitRemote("remote", "add", "up", "git@github.com:Org/Up.git")
	e.allow("github.com/Org/Repo")
	if code, _, errOut := e.add(e.repo, "--remote", "up", "--team", "t1"); code != 0 {
		t.Fatalf("install: %d %s", code, errOut)
	}
	_ = os.Remove(state.NewReader(filepath.Join(e.repo, ".git"), e.server).CursorPath())
	before := e.hq.paths()
	code, errOut := e.runDamaged()
	if code != 1 || !strings.Contains(errOut, "machine.json") || e.hq.paths() != before {
		t.Fatalf("exit %d %s: %s", code, errOut, e.hq.paths())
	}
}

// A relay of today names its remote in config.json or in --remote.
func TestMachineCmdRunWithANamedRemoteIgnoresADamagedFile(t *testing.T) { // f-ttqd
	for _, from := range []string{"config.json", "flag"} {
		t.Run(from, func(t *testing.T) {
			e := newIenv(t)
			e.login()
			e.gitRemote("remote", "add", "up", "git@github.com:Org/Up.git")
			var extra []string
			if from == "flag" {
				extra = []string{"--remote", "up"}
			} else {
				dir, err := state.Open(filepath.Join(e.repo, ".git"), e.server)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := dir.CloneID(); err != nil {
					t.Fatal(err)
				}
				e.setRecord(func(r *relayconf.Clone) { r.Remote = "up" })
			}
			code, errOut := e.runDamaged(extra...)
			if code != 0 || !slices.Equal(e.sent(), []string{"github.com/Org/Up"}) {
				t.Fatalf("exit %d sent %v: %s", code, e.sent(), errOut)
			}
		})
	}
}

// Neither record's team, of rig or of an older relay, goes to the renamed repo.
func TestMachineCmdInstallAfterARenameTakesTheRulesTeam(t *testing.T) { // 73-1
	e := newIenv(t)
	e.hq.teams = []string{"alpha", "beta"}
	e.login()
	if code, _, errOut := e.add(e.repo, "--team", "alpha"); code != 0 {
		t.Fatalf("install: %d %s", code, errOut)
	}
	e.setRecord(func(r *relayconf.Clone) { r.Team = "alpha" })
	if code, _, errOut := e.run("", "allow", "github.com/Org2/*", "--server", e.server, "--team", "beta",
		"--config", filepath.Join(e.cfgDir, "config.json")); code != 0 {
		t.Fatalf("allow: %d %s", code, errOut)
	}
	e.gitRemote("remote", "set-url", "origin", "git@github.com:Org2/B.git")
	if code, _, errOut := e.add(e.repo); code != 0 {
		t.Fatalf("install after the rename: %d %s", code, errOut)
	}
	f := e.machineFile()
	if len(f.Repos) != 1 || f.Repos[0].Repo != "github.com/Org2/B" || f.Repos[0].Team != "beta" {
		t.Errorf("records %+v", f.Repos)
	}
	if !slices.ContainsFunc(f.Rules, func(r machine.Rule) bool { return r.Match == "github.com/Org2/B" && r.Team == "beta" }) {
		t.Errorf("rules %+v", f.Rules)
	}
}

// An allow rule is host/owner/name at least, so such a repo is held before
// anything is asked or written.
func TestMachineCmdAKeyNoRuleCanCoverIsHeld(t *testing.T) { // 73-2
	for name, c := range map[string]struct {
		args          []string // of git remote
		invite        bool
		remote, names string
	}{
		"origin": {args: []string{"set-url", "origin", "git@git.example.com:notes.git"},
			remote: `remote "origin"`, names: "git.example.com/notes"},
		"invite": {args: []string{"set-url", "origin", "git@git.example.com:notes.git"}, invite: true,
			remote: `remote "origin"`, names: "git.example.com/notes"},
		"second remote": {args: []string{"add", "up", "git@nas:repo.git"}, remote: `remote "up"`, names: "nas/repo"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newIenv(t)
			args := []string{"install", "--repo", e.repo, "--rig", filepath.Join(e.bin, "rig"), "--team", "t1", "--json"}
			stdin := "y\n"
			if c.invite {
				args, stdin = append(args, "--invite", "-"), e.invite("t1")+"\n"
			} else {
				e.login()
			}
			e.gitRemote(append([]string{"remote"}, c.args...)...)
			code, out, errOut := e.run(stdin, append(args, e.flags()...)...)
			if code != 7 {
				t.Fatalf("exit %d %s %s", code, out, errOut)
			}
			r := report1(t, out)
			if r.State != "not_installed" || !strings.Contains(r.Error, c.remote) || !strings.Contains(r.Error, c.names) ||
				!strings.Contains(r.Error, "host/owner/name") || len(r.NextAction) != 0 {
				t.Errorf("report %s", out)
			}
			if strings.Contains(errOut, "[y/N]") {
				t.Errorf("asked: %s", errOut)
			}
			if f := e.machineFile(); e.hq.paths() != "" || len(f.Rules) != 0 || len(f.Repos) != 0 {
				t.Errorf("sent %q, wrote %+v", e.hq.paths(), f)
			}
			e.noUnits()
		})
	}
}

func TestMachineCmdADenyRuleIsNamedBeforeAKeyNoRuleCanCover(t *testing.T) { // 73-2
	e := newIenv(t)
	e.login()
	if code, _, errOut := e.run("", "deny", "github.com/Org/*", "--config", filepath.Join(e.cfgDir, "config.json")); code != 0 {
		t.Fatalf("deny: %d %s", code, errOut)
	}
	e.gitRemote("remote", "add", "up", "git@nas:repo.git")
	code, out, errOut := e.add(e.repo)
	if code != 7 || !strings.Contains(out, "github.com/Org/*") || e.hq.paths() != "" {
		t.Fatalf("exit %d %s %s", code, out, errOut)
	}
}
