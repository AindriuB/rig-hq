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
	"github.com/AindriuB/rig-hq/internal/relay/multi"
	"github.com/AindriuB/rig-hq/internal/relay/onboard"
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
		"origin": {args: []string{"set-url", "origin", "git@git.example.com:a*b"},
			remote: `remote "origin"`, names: "git.example.com/a*b"},
		"invite": {args: []string{"set-url", "origin", "git@git.example.com:a*b"}, invite: true,
			remote: `remote "origin"`, names: "git.example.com/a*b"},
		"second remote": {args: []string{"add", "up", "git@nas:repo.git.git"}, remote: `remote "up"`, names: "nas/repo.git"},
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
	e.gitRemote("remote", "add", "up", "git@nas:repo.git.git")
	code, out, errOut := e.add(e.repo)
	if code != 7 || !strings.Contains(out, "github.com/Org/*") || e.hq.paths() != "" {
		t.Fatalf("exit %d %s %s", code, out, errOut)
	}
}

// A repo turned off at one server does not go to another by a rule for its
// owner: only a command that names the repo sends it there.
func TestMachineCmdLoginARepoTurnedOffIsNotSentByAnOwnerRule(t *testing.T) { // AC10, f-x38h
	for name, pick := range map[string]int{"allow": 0, "install": 1} {
		t.Run(name, func(t *testing.T) {
			e := newIenv(t)
			e.login()
			other := newHQ(t)
			cfg := filepath.Join(e.cfgDir, "config.json")
			if code, _, errOut := e.run("tok\n", "login", "--token", "--server", other.url(), "--config", cfg, "--store", "file", "--store-file", e.store); code != 0 {
				t.Fatalf("login: %d %s", code, errOut)
			}
			e.listed(e.repo)
			for _, c := range [][]string{{"install", "--repo", e.repo, "--rig", filepath.Join(e.bin, "rig")}, {"uninstall", "--repo", e.repo}} {
				if code, _, errOut := e.cli(c[0], c[1:]...); code != 0 {
					t.Fatalf("%v: %d %s", c, code, errOut)
				}
			}
			if code, _, errOut := e.run("", "allow", "github.com/Org/*", "--server", other.url(), "--team", "t1", "--config", cfg); code != 0 {
				t.Fatalf("allow: %d %s", code, errOut)
			}
			e.rescan(e.repo)
			e.service()
			p := e.waitPair(e.repo, other.url(), multi.Held)
			if len(p.Commands) != 2 || !strings.HasPrefix(p.Commands[0], "rig-relay allow '"+orgRepo+"' --server '"+other.url()+"' --team 't1'") ||
				!strings.HasPrefix(p.Commands[1], "rig-relay install --repo ") {
				t.Fatalf("reason %q commands %q", p.Reason, p.Commands)
			}
			for _, want := range []string{"rig-relay allow", "install --repo"} {
				if !strings.Contains(p.Reason, want) {
					t.Errorf("the reason does not name %q: %q", want, p.Reason)
				}
			}
			code, out, errOut := e.run("", "status", "--repo", e.repo, "--json", "--server", other.url(), "--config", cfg, "--store", "file", "--store-file", e.store)
			if r := report1(t, out); code != 7 || len(r.NextAction) != 2 {
				t.Errorf("status: %d %s %s", code, out, errOut)
			}
			if got := other.paths(); got != "" {
				t.Fatalf("asked of the other server: %s", got)
			}
			if code, out, errOut := e.shown("", p.Commands[pick]); code != 0 {
				t.Fatalf("%q: %d %s %s", p.Commands[pick], code, out, errOut)
			}
			e.until("it is sent to the other server", func() bool { return len(other.calls("POST", "/v1/events")) > 0 })
			e.waitPair(e.repo, other.url(), multi.Delivering)
			e.waitPair(e.repo, e.server, multi.Off)
			for _, r := range e.records() {
				if r.On != (r.Server == other.url()) {
					t.Errorf("record %+v", r)
				}
			}
		})
	}
}

// status is status --repo, as JSON.
func (e *ienv) status() (onboard.Report, string) {
	e.t.Helper()
	_, out, _ := e.cli("status", "--repo", e.repo, "--rig", filepath.Join(e.bin, "rig"), "--json")
	return report1(e.t, out), out
}

func TestMachineCmdLoginStatusTakesTheNewKeysTeam(t *testing.T) { // AC12, f-04vy
	for name, rule := range map[string]bool{"a rule for beta": true, "no rule": false} {
		t.Run(name, func(t *testing.T) {
			e := newIenv(t)
			e.hq.teams = []string{"alpha"}
			e.login()
			if code, _, errOut := e.add(e.repo, "--team", "alpha"); code != 0 {
				t.Fatalf("install: %d %s", code, errOut)
			}
			if rule {
				if code, _, errOut := e.run("", "allow", "github.com/Org2/*", "--server", e.server, "--team", "beta",
					"--config", filepath.Join(e.cfgDir, "config.json")); code != 0 {
					t.Fatalf("allow: %d %s", code, errOut)
				}
			}
			e.gitRemote("remote", "set-url", "origin", "git@github.com:Org2/B.git")
			e.hq.mu.Lock()
			e.hq.repoState = "not_registered"
			e.hq.mu.Unlock()
			r, out := e.status()
			_, text, _ := e.cli("status", "--repo", e.repo, "--rig", filepath.Join(e.bin, "rig"))
			if strings.Contains(out, "alpha") || strings.Contains(text, "alpha") {
				t.Errorf("the old team is named:\n%s\n%s", out, text)
			}
			if rule && (r.Team != "beta" || !strings.Contains(text, "team: beta") || !strings.Contains(strings.Join(r.NextAction, " "), "beta")) {
				t.Errorf("team %q, next %q\n%s", r.Team, r.NextAction, text)
			}
		})
	}
}

// The command status shows for a repo that is off turns it on, whenever it was
// renamed.
func TestMachineCmdLoginARenamedRepoComesBackOn(t *testing.T) { // f-73es
	for name, c := range map[string]struct{ before, rule bool }{
		"renamed then off":             {before: true},
		"renamed then off, owner rule": {before: true, rule: true},
		"off then renamed":             {},
	} {
		t.Run(name, func(t *testing.T) {
			e := newIenv(t)
			// With no rule for the new key, install takes the only team.
			if c.rule {
				e.hq.teams = []string{"t1", "t2"}
			}
			e.login()
			if code, _, errOut := e.add(e.repo, "--team", "t1"); code != 0 {
				t.Fatalf("install: %d %s", code, errOut)
			}
			rename := func() { e.gitRemote("remote", "set-url", "origin", "git@github.com:Org2/B.git") }
			if c.rule {
				if code, _, errOut := e.run("", "allow", "github.com/Org2/*", "--server", e.server, "--team", "t2",
					"--config", filepath.Join(e.cfgDir, "config.json")); code != 0 {
					t.Fatalf("allow: %d %s", code, errOut)
				}
			}
			if c.before {
				rename()
			}
			if code, _, errOut := e.cli("uninstall", "--repo", e.repo); code != 0 {
				t.Fatalf("uninstall: %d %s", code, errOut)
			}
			if !c.before {
				rename()
			}
			r, out := e.status()
			if len(r.NextAction) != 1 {
				t.Fatalf("status %s", out)
			}
			// The record took the new key, and lost the old one's team.
			if want := "rig-relay allow 'github.com/Org2/B' --server '" + e.server + "' --team 't2'"; c.rule && !strings.HasPrefix(r.NextAction[0], want) {
				t.Fatalf("next %q, want %q", r.NextAction[0], want)
			}
			if code, out, errOut := e.shown("", r.NextAction[0]); code != 0 {
				t.Fatalf("%q: %d %s %s", r.NextAction[0], code, out, errOut)
			}
			e.listed(e.repo)
			e.rescan(e.repo)
			sent := len(e.sent())
			e.service()
			e.until("the new key is sent", func() bool { return slices.Contains(e.sent()[sent:], "github.com/Org2/B") })
		})
	}
}

func TestMachineCmdLoginAOnePartKeyIsSentByItsOwnRule(t *testing.T) { // AC11, 73-2
	e := newIenv(t)
	e.login()
	e.allow("github.com/Org/Elsewhere") // gives the command its server and team
	e.gitRemote("remote", "set-url", "origin", "git@git.example.com:notes.git")
	e.listed(e.repo)
	e.service()
	p := e.waitPair(e.repo, "", multi.Held)
	if len(p.Commands) != 2 || !strings.HasPrefix(p.Commands[0], "rig-relay allow 'git.example.com/notes' --server '"+e.server+"' --team 't1'") {
		t.Fatalf("reason %q commands %q", p.Reason, p.Commands)
	}
	if got := e.hq.paths(); got != "" {
		t.Fatalf("requests for a held repo: %s", got)
	}
	if code, _, errOut := e.shown("", p.Commands[0]); code != 0 {
		t.Fatalf("%q: %d %s", p.Commands[0], code, errOut)
	}
	e.until("it is sent", func() bool { return slices.Contains(e.sent(), "git.example.com/notes") })
}

func TestMachineCmdLoginInstallSendsAOnePartKey(t *testing.T) { // 73-2
	e := newIenv(t)
	e.login()
	e.gitRemote("remote", "set-url", "origin", "git@git.example.com:notes.git")
	if code, out, errOut := e.add(e.repo); code != 0 || !slices.Contains(e.sent(), "git.example.com/notes") {
		t.Fatalf("exit %d sent %v: %s %s", code, e.sent(), out, errOut)
	}
}

// denyOwner denies the whole owner.
func (e *ienv) denyOwner() {
	e.t.Helper()
	if code, _, errOut := e.run("", "deny", "github.com/Org/*", "--config", filepath.Join(e.cfgDir, "config.json")); code != 0 {
		e.t.Fatalf("deny: %d %s", code, errOut)
	}
}

func TestMachineCmdLoginARemoteCoveredByItsOwnerIsNotRefused(t *testing.T) { // f-wbpe
	for _, second := range []string{"git@github.com:Org/foo.git.git", "git@github.com:Org/a*b"} {
		t.Run(second, func(t *testing.T) {
			e := newIenv(t)
			e.login()
			e.allow("github.com/Org/*")
			e.gitRemote("remote", "add", "up", second)
			if code, out, errOut := e.add(e.repo); code != 0 || !e.record().On {
				t.Fatalf("exit %d %s %s", code, out, errOut)
			}
		})
	}
}

func TestMachineCmdLoginADeniedRepoReportsItsLogin(t *testing.T) { // f-fxw7
	e := newIenv(t)
	e.login()
	e.denyOwner()
	e.gitRemote("remote", "add", "up", "git@nas:a*b")
	code, out, errOut := e.add(e.repo, "--json")
	if r := report1(t, out); code != 7 || r.Credential.State != "present" {
		t.Fatalf("exit %d %s %s", code, out, errOut)
	}
}

// A clone that only config.json knows, away for now, is turned off all the same,
// with a warning: its git directory is only guessed.
func TestMachineCmdLoginUninstallOfACloneThatIsAway(t *testing.T) { // f-1rjx
	e := newIenv(t)
	e.repo = strings.TrimSuffix(e.common(e.repo), "/.git") // as it was saved
	e.oldInstall(e.server, "")
	away := e.repo + ".away"
	if err := os.Rename(e.repo, away); err != nil {
		t.Fatal(err)
	}
	code, out, errOut := e.uninstallSaved()
	if code != 1 || !strings.Contains(errOut, "may still be sending") {
		t.Fatalf("exit %d %s %s", code, out, errOut)
	}
	if err := os.Rename(away, e.repo); err != nil {
		t.Fatal(err)
	}
	e.allow("github.com/Org/*")
	e.checkOff()
	e.listed(e.repo)
	e.service()
	e.waitPair(e.repo, e.server, multi.Off)
	if got := e.sent(); len(got) != 0 {
		t.Fatalf("sent %v", got)
	}
}

// A run that takes its server from machine.json obeys the deny rules and off
// records; one that names its server does not.
func TestMachineCmdLoginRunWithAnInferredServerObeysTheRules(t *testing.T) { // f-9wc1
	for name, hold := range map[string]func(e *ienv){
		"a deny rule": func(e *ienv) { e.denyOwner() },
		"an off record": func(e *ienv) {
			if code, _, errOut := e.cli("uninstall", "--repo", e.repo); code != 0 {
				e.t.Fatalf("uninstall: %d %s", code, errOut)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := newIenv(t)
			e.login()
			hold(e)
			runOnce := append([]string{"run", "--once", "--repo", e.repo, "--rig", filepath.Join(e.bin, "rig")}, e.onlyConfig()...)
			code, _, errOut := e.run("", runOnce...)
			if code == 0 || len(e.sent()) != 0 {
				t.Fatalf("exit %d sent %v: %s", code, e.sent(), errOut)
			}
			e.rescan(e.repo)
			if code, _, errOut := e.run("", append(runOnce, "--server", e.server, "--store", "file", "--store-file", e.store)...); code != 0 || len(e.sent()) != 1 {
				t.Fatalf("a named server: exit %d sent %v: %s", code, e.sent(), errOut)
			}
		})
	}
}

// A run that infers its server does not send a repo that is off there, also when
// it is on at a server that run does not know.
func TestMachineCmdLoginRunKeepsARepoOffAtTheServerItInfers(t *testing.T) { // f-b6rj
	e := newIenv(t)
	e.login()
	other := e.otherHQ()
	e.allowAt("github.com/Org/*", other.url())
	common := e.common(e.repo)
	e.editMachine(func(f *machine.File) {
		delete(f.Stores, e.server)
		f.Repos = []machine.Repo{
			{CommonDir: common, Path: e.repo, Repo: orgRepo, Server: e.server, On: true},
			{CommonDir: common, Path: e.repo, Repo: orgRepo, Server: other.url()},
		}
	})
	code, _, errOut := e.run("", append([]string{"run", "--once", "--repo", e.repo, "--rig", filepath.Join(e.bin, "rig")}, e.onlyConfig()...)...)
	if code != 1 || len(other.calls("POST", "/v1/events")) != 0 {
		t.Fatalf("exit %d, sent %q: %s", code, other.paths(), errOut)
	}
}

// The next step after a failed sync adds the repo.
func TestMachineCmdLoginTheStepAfterAFailedSyncAddsTheRepo(t *testing.T) { // 73-4
	e := newIenv(t)
	invite := e.invite("t1")
	e.hq.redeemCode = 503
	code, out, errOut := e.run(invite+"\n", append([]string{"install", "--repo", e.repo, "--rig", filepath.Join(e.bin, "rig"), "--invite", "-", "--json"}, e.flags()...)...)
	r := report1(t, out)
	if code != 5 || len(r.NextAction) != 1 {
		t.Fatalf("exit %d %s %s", code, out, errOut)
	}
	e.hq.redeemCode = 0
	if code, out, errOut := e.shown(invite+"\n", r.NextAction[0]); code != 0 {
		t.Fatalf("%q: %d %s %s", r.NextAction[0], code, out, errOut)
	}
	if !e.record().On || len(e.sent()) == 0 {
		t.Fatalf("%q added no repo: %+v", r.NextAction[0], e.record())
	}
}

// A rename that uninstall wrote down still joins under the new key.
func TestMachineCmdLoginARenamedRepoJoinsAgain(t *testing.T) { // f-hrbv
	const oldToken = "builtin, the revoke fails, a token that names no repo"
	for name, mode := range map[string]string{"oidc": "oidc", "builtin, the revoke fails": "builtin", oldToken: "builtin"} {
		t.Run(name, func(t *testing.T) {
			e := newIenv(t)
			e.hq.mode = mode
			e.login()
			if code, _, errOut := e.add(e.repo); code != 0 {
				t.Fatalf("install: %d %s", code, errOut)
			}
			e.allow("github.com/Org2/*")
			e.gitRemote("remote", "set-url", "origin", "git@github.com:Org2/B.git")
			e.hq.mu.Lock()
			e.hq.repoState = "not_registered"
			if mode == "builtin" {
				e.hq.revokeCode = 500
			}
			e.hq.mu.Unlock()
			if code, _, errOut := e.cli("uninstall", "--repo", e.repo); (code == 0) != (mode == "oidc") {
				t.Fatalf("uninstall: %d %s", code, errOut)
			}
			e.hq.mu.Lock()
			e.hq.revokeCode = 0
			e.hq.mu.Unlock()
			if name == oldToken { // as an older relay stored it
				e.setK(e.record().Account, `{"kind":"bearer","token":"svc-secret-1","id":"tok-id-1"}`)
			}
			r, out := e.status()
			if len(r.NextAction) != 1 || !strings.HasPrefix(r.NextAction[0], "rig-relay allow 'github.com/Org2/B'") {
				t.Fatalf("status %s", out)
			}
			if code, _, errOut := e.shown("", r.NextAction[0]); code != 0 {
				t.Fatalf("%q: %d %s", r.NextAction[0], code, errOut)
			}
			registered, minted := len(e.hq.calls("POST", "/v1/repo-registrations")), len(e.hq.calls("POST", "/v1/relay-tokens"))
			e.listed(e.repo)
			e.rescan(e.repo)
			sent := len(e.sent())
			e.service()
			e.until("the new key is sent", func() bool { return slices.Contains(e.sent()[sent:], "github.com/Org2/B") })
			if got := e.hq.calls("POST", "/v1/repo-registrations")[registered:]; len(got) != 1 || !strings.Contains(got[0].Body, "github.com/Org2/B") {
				t.Errorf("registrations %+v", got)
			}
			if mode != "builtin" {
				return
			}
			got := e.hq.calls("POST", "/v1/relay-tokens")[minted:]
			if len(got) != 1 || !strings.Contains(got[0].Body, "github.com/Org2/B") {
				t.Errorf("tokens asked %+v", got)
			}
			for _, c := range e.hq.calls("POST", "/v1/events") {
				if strings.Contains(c.Body, "github.com/Org2/B") && c.Token != "svc-secret-2" {
					t.Errorf("sent with %s", c.Token)
				}
			}
		})
	}
}

// offAt records the repo as off at server.
func (e *ienv) offAt(server string) {
	e.t.Helper()
	common := e.common(e.repo)
	e.editMachine(func(f *machine.File) {
		f.Repos = append(f.Repos, machine.Repo{CommonDir: common, Server: server, Repo: orgRepo, Move: "moved"})
	})
}

func TestMachineCmdLoginRunKeepsARepoOffAtAnotherServer(t *testing.T) { // f-gr7h (3)
	e := newIenv(t)
	e.login()
	e.allow("github.com/Org/*")
	e.offAt("https://a.example")
	code, _, errOut := e.run("", append([]string{"run", "--once", "--repo", e.repo, "--rig", filepath.Join(e.bin, "rig")}, e.onlyConfig()...)...)
	if code == 0 || len(e.sent()) != 0 {
		t.Fatalf("exit %d sent %v: %s", code, e.sent(), errOut)
	}
}

func TestMachineCmdLoginUninstallRecordsTheOldRelaysRemote(t *testing.T) { // f-gr7h (4)
	e := newIenv(t)
	e.gitRemote("remote", "add", "up", "git@github.com:Org/Up.git")
	e.oldInstall(e.server, `,"remote":"up"`)
	if code, _, errOut := e.uninstallSaved(); code != 0 {
		t.Fatalf("uninstall: %d %s", code, errOut)
	}
	if got := e.record().Repo; got != "github.com/Org/Up" {
		t.Fatalf("recorded %q", got)
	}
	e.login() // an older relay recorded no store
	e.allow("github.com/Org/*")
	e.allow("github.com/Org/Up") // the command status shows
	e.listed(e.repo)
	e.rescan(e.repo)
	e.service()
	e.until("it is sent", func() bool { return len(e.sent()) > 0 })
	if got := e.sent(); got[0] != "github.com/Org/Up" {
		t.Fatalf("sent %v", got)
	}
}

func TestMachineCmdLoginStatusInstallStepIsComplete(t *testing.T) { // f-gr7h (5)
	e := newIenv(t)
	e.login()
	e.allow("github.com/Org/Repo")
	r, out := e.status()
	if len(r.NextAction) != 1 {
		t.Fatalf("status %s", out)
	}
	for _, want := range []string{"--server", "--store file --store-file", "--config"} {
		if !strings.Contains(r.NextAction[0], want) {
			t.Errorf("%q lacks %s", r.NextAction[0], want)
		}
	}
	if code, out, errOut := e.shown("", r.NextAction[0]); code != 0 || !e.record().On {
		t.Fatalf("%q: %d %s %s", r.NextAction[0], code, out, errOut)
	}
}

func TestMachineCmdLoginInstallSaysARemoteIsTurnedOff(t *testing.T) { // f-pmg2
	e := newIenv(t)
	e.login()
	e.gitRemote("remote", "add", "up", "git@github.com:Org/Up.git")
	e.allow("github.com/Org/*")
	e.offAt("https://a.example")
	code, out, errOut := e.add(e.repo)
	if code != 7 || strings.Contains(out+errOut, "no allow rule") || !strings.Contains(out, "turned off") || !strings.Contains(errOut, "turned off") {
		t.Fatalf("exit %d %s %s", code, out, errOut)
	}
}

func TestMachineCmdLoginAKeyNoRuleNamesComesBackOn(t *testing.T) { // f-pr60
	e := newIenv(t)
	e.login()
	e.gitRemote("remote", "set-url", "origin", "git@github.com:Org/foo.git.git")
	e.allow("github.com/Org/*")
	if code, _, errOut := e.run("", "allow", "github.com/Org/*", "--server", "https://b.example", "--team", "t1",
		"--config", filepath.Join(e.cfgDir, "config.json")); code != 0 {
		t.Fatalf("allow: %d %s", code, errOut)
	}
	for _, c := range [][]string{{"install", "--repo", e.repo, "--rig", filepath.Join(e.bin, "rig")}, {"uninstall", "--repo", e.repo}} {
		if code, out, errOut := e.cli(c[0], c[1:]...); code != 0 {
			t.Fatalf("%v: %d %s %s", c, code, out, errOut)
		}
	}
	r, out := e.status()
	if len(r.NextAction) != 1 {
		t.Fatalf("status %s", out)
	}
	if code, out, errOut := e.shown("", r.NextAction[0]); code != 0 {
		t.Fatalf("%q: %d %s %s", r.NextAction[0], code, out, errOut)
	}
}

func TestMachineCmdLoginServeShowsInstallForARepoRenamedWhileOff(t *testing.T) { // f-8kgx
	e := newIenv(t)
	e.login()
	for _, c := range [][]string{{"install", "--repo", e.repo, "--rig", filepath.Join(e.bin, "rig")}, {"uninstall", "--repo", e.repo}} {
		if code, _, errOut := e.cli(c[0], c[1:]...); code != 0 {
			t.Fatalf("%v: %d %s", c, code, errOut)
		}
	}
	e.gitRemote("remote", "set-url", "origin", "git@github.com:Org2/B.git")
	e.listed(e.repo)
	e.rescan(e.repo)
	sent := len(e.sent())
	e.service()
	p := e.waitPair(e.repo, e.server, multi.Off)
	if len(p.Commands) != 1 || !strings.HasPrefix(p.Commands[0], "rig-relay install --repo ") {
		t.Fatalf("commands %q", p.Commands)
	}
	if code, out, errOut := e.shown("", p.Commands[0]); code != 0 {
		t.Fatalf("%q: %d %s %s", p.Commands[0], code, out, errOut)
	}
	e.until("the new key is sent", func() bool { return slices.Contains(e.sent()[sent:], "github.com/Org2/B") })
}

// git runs git in dir and gives its output.
func (e *ienv) git(dir string, args ...string) string {
	e.t.Helper()
	cmd := exec.Command(filepath.Join(e.bin, "git"), append([]string{"-C", dir, "-c", "user.email=a@b.c", "-c", "user.name=a",
		"-c", "protocol.file.allow=always"}, args...)...)
	// git submodule is a shell script.
	cmd.Env = append(os.Environ(), "PATH="+e.bin+":/usr/bin:/bin")
	out, err := cmd.CombinedOutput()
	if err != nil {
		e.t.Fatalf("git %v: %v %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// apart makes e.repo a clone whose git directory is not its .git: by
// --separate-git-dir, or as a submodule.
func (e *ienv) apart(kind string) (common string) {
	e.t.Helper()
	if kind == "separate" {
		e.git(e.repo, "init", "-q", "--separate-git-dir="+filepath.Join(e.t.TempDir(), "apart.git"))
	} else {
		src, super := filepath.Join(e.t.TempDir(), "src"), filepath.Join(e.t.TempDir(), "super")
		for _, dir := range []string{src, super} {
			e.git(filepath.Dir(dir), "init", "-q", dir)
			e.git(dir, "commit", "-q", "--allow-empty", "-m", "a")
		}
		e.git(super, "submodule", "--quiet", "add", src, "sub")
		e.repo = filepath.Join(super, "sub")
		e.git(e.repo, "remote", "set-url", "origin", "git@github.com:Org/Repo.git")
	}
	return e.git(e.repo, "rev-parse", "--path-format=absolute", "--git-common-dir")
}

// offWhileAway turns e.repo off, known only from config.json, while its folder
// is away, and brings it back under an owner rule.
func (e *ienv) offWhileAway() (warning string) {
	e.t.Helper()
	real, err := filepath.EvalSymlinks(e.repo)
	if err != nil {
		e.t.Fatal(err)
	}
	e.repo = real // as it was saved
	e.login()
	e.noMachineFile()
	cfg := filepath.Join(e.cfgDir, "config.json")
	e.write(cfg, `{"server":"`+e.server+`","store":"file","storeFile":`+jsonString(e.store)+`,"clones":{"c1":{"path":`+jsonString(e.repo)+`}}}`)
	if err := os.Chmod(cfg, 0o600); err != nil {
		e.t.Fatal(err)
	}
	if err := os.Rename(e.repo, e.repo+".away"); err != nil {
		e.t.Fatal(err)
	}
	code, _, errOut := e.uninstallSaved()
	if code != 1 || !strings.Contains(errOut, "may still be sending") {
		e.t.Fatalf("uninstall: %d %s", code, errOut)
	}
	// Still away: what was guessed is no surer the second time.
	if code, _, again := e.uninstallSaved(); code != 1 || !strings.Contains(again, "may still be sending") {
		e.t.Fatalf("uninstall again: %d %s", code, again)
	}
	if err := os.Rename(e.repo+".away", e.repo); err != nil {
		e.t.Fatal(err)
	}
	e.allow("github.com/Org/*")
	return errOut
}

// The message's own command turns the clone off once it is back, wherever its
// git directory is.
func TestMachineCmdLoginTheShownUninstallTurnsAnAwayCloneOff(t *testing.T) { // f-f2d9
	e := newIenv(t)
	common := e.apart("separate")
	warning := e.offWhileAway()
	i := strings.Index(warning, "rig-relay uninstall ")
	if i < 0 {
		t.Fatalf("no command: %s", warning)
	}
	command, _, _ := strings.Cut(warning[i:], "\n")
	if code, out, errOut := e.shown("", command); code != 0 {
		t.Fatalf("%q: %d %s %s", command, code, out, errOut)
	}
	e.service()
	e.until("it is off", func() bool {
		s, err := multi.ReadStatus(filepath.Join(e.cfgDir, "status.json"))
		return err == nil && slices.ContainsFunc(s.Pairs, func(p multi.Pair) bool { return p.CommonDir == common && p.State == multi.Off })
	})
	if got := e.sent(); len(got) != 0 {
		t.Fatalf("sent %v", got)
	}
}

// otherHQ is a second server with a login.
func (e *ienv) otherHQ() *hqFake {
	e.t.Helper()
	other := newHQ(e.t)
	if code, _, errOut := e.run("tok\n", "login", "--token", "--server", other.url(), "--config",
		filepath.Join(e.cfgDir, "config.json"), "--store", "file", "--store-file", e.store); code != 0 {
		e.t.Fatalf("login: %d %s", code, errOut)
	}
	return other
}

// allowAt adds a rule of team t1 for server.
func (e *ienv) allowAt(pattern, server string) {
	e.t.Helper()
	if code, _, errOut := e.run("", "allow", pattern, "--server", server, "--team", "t1",
		"--config", filepath.Join(e.cfgDir, "config.json")); code != 0 {
		e.t.Fatalf("allow: %d %s", code, errOut)
	}
}

func TestMachineCmdLoginUninstallOfAnAwayCloneHoldsItAtEveryServer(t *testing.T) { // off rule, 3
	e := newIenv(t)
	e.login()
	other := e.otherHQ()
	e.added()
	e.allowAt(orgRepo, other.url()) // older than the uninstall
	common := e.common(e.repo)
	if err := os.Rename(e.repo, e.repo+".away"); err != nil {
		t.Fatal(err)
	}
	if code, out, errOut := e.cli("uninstall", "--repo", e.repo); code != 0 {
		t.Fatalf("%d %s %s", code, out, errOut)
	}
	if err := os.Rename(e.repo+".away", e.repo); err != nil {
		t.Fatal(err)
	}
	for _, r := range e.machineFile().Repos {
		if r.CommonDir != common || r.On || r.Repo != orgRepo {
			t.Errorf("record %+v", r)
		}
	}
	e.listed(e.repo)
	e.rescan(e.repo)
	e.service()
	e.waitPair(e.repo, other.url(), multi.Off)
	if got := other.calls("POST", "/v1/events"); len(got) != 0 {
		t.Fatalf("sent %+v", got)
	}
}

// installAt adds the clone at dir for a server other than e.server.
func (e *ienv) installAt(stdin, dir, server string, extra ...string) (int, string, string) {
	e.t.Helper()
	return e.run(stdin, append([]string{"install", "--repo", dir, "--rig", filepath.Join(e.bin, "rig"), "--server", server,
		"--config", filepath.Join(e.cfgDir, "config.json"), "--store", "file", "--store-file", e.store}, extra...)...)
}

// The rule that install writes for one clone sends no other clone that is off,
// also one renamed to its key; the command that is then shown does.
func TestMachineCmdLoginInstallDoesNotSendAnotherCloneThatIsOff(t *testing.T) { // off rule, 7; f-2gp0
	const fork = "github.com/Other/Fork"
	for name, c := range map[string]struct {
		was            string // the key of the clone while it was turned off
		before, second bool   // renamed before the install; to the install's second remote
		pick           int    // of the shown commands
	}{
		"allow is run":                 {was: "Org/Repo"},
		"install is run":               {was: "Org/Repo", pick: 1},
		"renamed before the install":   {was: "Org/OldName", before: true},
		"renamed after the install":    {was: "Org/OldName"},
		"it has the install's 2nd key": {was: "Other/Fork", second: true},
	} {
		t.Run(name, func(t *testing.T) {
			e := newIenv(t)
			e.login()
			other := e.otherHQ()
			two, key := e.newRepo(t.TempDir(), "Repo"), orgRepo
			e.git(two, "remote", "set-url", "origin", "git@github.com:"+c.was+".git")
			rename := func() { e.git(two, "remote", "set-url", "origin", "git@github.com:Org/Repo.git") }
			if c.second {
				key = fork
				rename = func() {}
				e.gitRemote("remote", "add", "up", "git@"+strings.Replace(fork, "/", ":", 1)+".git")
			}
			for _, args := range [][]string{{"install", "--repo", two, "--rig", filepath.Join(e.bin, "rig")}, {"uninstall", "--repo", two}} {
				if code, out, errOut := e.cli(args[0], args[1:]...); code != 0 {
					t.Fatalf("%v: %d %s %s", args, code, out, errOut)
				}
			}
			if c.before {
				rename()
			}
			if code, out, errOut := e.installAt("y\n", e.repo, other.url(), "--team", "t1"); code != 0 {
				t.Fatalf("install: %d %s %s", code, out, errOut)
			}
			if !c.before {
				rename()
			}
			if got := e.onRecords(two); !slices.Equal(got, []bool{false}) {
				t.Fatalf("install wrote records of another clone: %v", got)
			}
			id, err := state.NewReader(e.common(two), "").CloneID()
			if err != nil {
				t.Fatal(err)
			}
			fromTwo := func() (n int) {
				other.mu.Lock()
				defer other.mu.Unlock()
				for _, r := range other.reqs {
					if strings.Contains(r.Body, id) {
						n++
					}
				}
				return n
			}
			e.listed(two)
			e.service()
			p := e.waitPair(two, other.url(), multi.Held)
			e.waitPair(e.repo, other.url(), multi.Delivering)
			if got := fromTwo(); got != 0 || len(other.calls("POST", "/v1/relay-tokens")) != 1 {
				t.Fatalf("%d requests of the clone that is off: %s", got, other.paths())
			}
			if len(p.Commands) != 2 || !strings.HasPrefix(p.Commands[0], "rig-relay allow '"+key+"' --server '"+other.url()+"' --team 't1'") {
				t.Fatalf("reason %q commands %q", p.Reason, p.Commands)
			}
			if code, out, errOut := e.shown("", p.Commands[c.pick]); code != 0 {
				t.Fatalf("%q: %d %s %s", p.Commands[c.pick], code, out, errOut)
			}
			e.waitPair(two, other.url(), multi.Delivering)
			if fromTwo() == 0 {
				t.Error("it delivers with no request of its own")
			}
			e.waitPair(two, e.server, multi.Off)
			e.waitPair(e.repo, other.url(), multi.Delivering)
		})
	}
}

func TestMachineCmdLoginInstallDoesNotHoldACloneThatIsOnElsewhere(t *testing.T) { // f-1awc (1)
	e := newIenv(t)
	e.login()
	other := e.otherHQ()
	two := e.newRepo(t.TempDir(), "Repo")
	if code, out, errOut := e.add(two); code != 0 {
		t.Fatalf("install: %d %s %s", code, out, errOut)
	}
	if code, out, errOut := e.installAt("", e.repo, other.url(), "--team", "t1"); code != 0 {
		t.Fatalf("install: %d %s %s", code, out, errOut)
	}
	e.listed(two)
	e.service()
	e.waitPair(two, other.url(), multi.Delivering)
	e.waitPair(two, e.server, multi.Delivering)
}

// runInferred is run --once with its server from machine.json.
func (e *ienv) runInferred() (int, string) {
	e.t.Helper()
	code, _, errOut := e.run("", append([]string{"run", "--once", "--repo", e.repo, "--rig", filepath.Join(e.bin, "rig")}, e.onlyConfig()...)...)
	return code, errOut
}

func TestMachineCmdLoginRunKeepsARepoOffEverywhereWithNoRule(t *testing.T) { // off rule, 6
	for name, c := range map[string]struct {
		rule, remote string // an owner rule; a second remote that sorts before origin
		names        string // the key of the allow command shown
	}{
		"no rule":                               {names: orgRepo},
		"an owner rule and an uncovered remote": {rule: "github.com/Org/*", remote: "git@git.example.com:x/y", names: "git.example.com/x/y"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newIenv(t)
			e.login()
			if c.rule != "" {
				e.allow(c.rule)
			}
			if c.remote != "" {
				e.gitRemote("remote", "add", "fork", c.remote)
			}
			e.offAt("https://a.example")
			code, errOut := e.runInferred()
			if code == 0 || len(e.sent()) != 0 {
				t.Fatalf("exit %d sent %v: %s", code, e.sent(), errOut)
			}
			if want := "rig-relay allow '" + c.names + "' --server '" + e.server + "'"; !strings.Contains(errOut, want) {
				t.Errorf("no %q in %s", want, errOut)
			}
		})
	}
}

// Also a remote that names no host does not count against the rules.
func TestMachineCmdLoginRunSendsARepoThatExactRulesName(t *testing.T) { // off rule, 6; f-amqx (1)
	for name, local := range map[string]bool{"one remote": false, "a local path too": true} {
		t.Run(name, func(t *testing.T) {
			e := newIenv(t)
			e.login()
			e.allow(orgRepo)
			if local {
				e.gitRemote("remote", "add", "local", t.TempDir())
			}
			e.offAt("https://a.example")
			if code, errOut := e.runInferred(); code != 0 || len(e.sent()) != 1 {
				t.Fatalf("exit %d sent %v: %s", code, e.sent(), errOut)
			}
		})
	}
}

// install does not ask about a key that allow would then refuse.
func TestMachineCmdLoginAnOwnerCoversAKeyNoRuleNamesOfARepoOff(t *testing.T) { // f-amqx (2)
	e := newIenv(t)
	e.login()
	e.allow("github.com/Org/*")
	e.gitRemote("remote", "add", "up", "git@github.com:Org/foo.git.git")
	e.offAt("https://a.example")
	code, out, errOut := e.add(e.repo)
	if code != 0 || strings.Contains(errOut, "[y/N]") {
		t.Fatalf("exit %d %s %s", code, out, errOut)
	}
}

func TestMachineCmdLoginTwoOffRecordsOfOneCloneDoNotStopInstall(t *testing.T) { // f-pwms
	e := newIenv(t)
	e.login()
	z := e.repo
	second := e.newRepo(t.TempDir(), "Repo")
	e.added()
	e.git(z, "init", "-q", "--separate-git-dir="+filepath.Join(t.TempDir(), "apart.git"))
	if code, out, errOut := e.newID(z); code != 0 {
		t.Fatalf("new-id: %d %s %s", code, out, errOut)
	}
	e.added()
	if err := os.Rename(z, z+".away"); err != nil {
		t.Fatal(err)
	}
	if code, out, errOut := e.cli("uninstall", "--repo", z); code != 0 {
		t.Fatalf("uninstall: %d %s %s", code, out, errOut)
	}
	if err := os.Rename(z+".away", z); err != nil {
		t.Fatal(err)
	}
	if code, out, errOut := e.add(second); code != 0 {
		t.Fatalf("install: %d %s %s", code, out, errOut)
	}
	for _, r := range e.machineFile().Repos {
		if r.On != (r.CommonDir == filepath.Join(second, ".git")) {
			t.Errorf("record %+v", r)
		}
	}
}

func TestMachineCmdLoginUninstallOfOneRepoLeavesTheOtherOn(t *testing.T) { // f-39zk
	e := newIenv(t)
	e.login()
	root := t.TempDir()
	src, bare, w := filepath.Join(root, "src"), filepath.Join(root, "x.git"), filepath.Join(root, "w")
	e.git(root, "init", "-q", "-b", "main", src)
	e.git(src, "commit", "-q", "--allow-empty", "-m", "a")
	e.git(root, "clone", "-q", "--bare", src, bare)
	e.git(bare, "remote", "set-url", "origin", "git@github.com:Org/X.git")
	e.git(bare, "worktree", "add", "-q", w, "main")
	if code, out, errOut := e.add(w); code != 0 {
		t.Fatalf("install x: %d %s %s", code, out, errOut)
	}
	e.git(bare, "worktree", "remove", w)
	y := e.newRepo(w, "Y")
	if code, out, errOut := e.add(y); code != 0 {
		t.Fatalf("install y: %d %s %s", code, out, errOut)
	}
	e.listed(y)
	e.service()
	e.waitPair(y, e.server, multi.Delivering)
	if code, out, errOut := e.cli("uninstall", "--repo", bare); code != 0 {
		t.Fatalf("uninstall: %d %s %s", code, out, errOut)
	}
	common, err := filepath.EvalSymlinks(bare)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range e.machineFile().Repos {
		if r.On == (r.CommonDir == common) || r.CommonDir == common && r.Path == y {
			t.Errorf("record %+v", r)
		}
	}
	e.rescan(y)
	sent := len(e.sent())
	e.until("y still delivers", func() bool { return slices.Contains(e.sent()[sent:], "github.com/Org/Y") })
}

func TestMachineCmdLoginUninstallRevokesTheTokenOfAGoneDirectory(t *testing.T) { // f-ryd0
	for name, cloneID := range map[string]bool{"a clone id": true, "none": false} {
		t.Run(name, func(t *testing.T) { revokesBoth(t, cloneID) })
	}
}

func revokesBoth(t *testing.T, cloneID bool) {
	e := newIenv(t)
	e.login()
	common := e.common(e.repo)
	path := strings.TrimSuffix(common, "/.git")
	if cloneID {
		dir, err := state.Open(common, e.server)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := dir.CloneID(); err != nil {
			t.Fatal(err)
		}
	}
	record := func(dir, account string) machine.Repo {
		e.setK(account, `{"kind":"bearer","token":"t-`+account[4:5]+`","id":"id-`+account[4:5]+`"}`)
		e.hq.mu.Lock()
		e.hq.svc["t-"+account[4:5]] = "id-" + account[4:5]
		e.hq.mu.Unlock()
		return machine.Repo{CommonDir: dir, Path: path, Repo: orgRepo, Server: e.server, Account: account, Move: "moved"}
	}
	a, b := "svc:a@"+e.server, "svc:b@"+e.server
	records := []machine.Repo{record(filepath.Join(t.TempDir(), "gone.git"), a), record(common, b)}
	e.editMachine(func(f *machine.File) { f.Repos = records })
	code, out, errOut := e.cli("uninstall", "--repo", e.repo)
	if code != 0 || len(e.deletes()) != 2 || e.hasK(a) || e.hasK(b) {
		t.Fatalf("exit %d, %d deletes, kept a %t b %t: %s %s", code, len(e.deletes()), e.hasK(a), e.hasK(b), out, errOut)
	}
	if strings.Contains(out, "also signed out") { // the same repo, cloned again
		t.Errorf("named as another repo: %s", out)
	}
	for _, r := range e.machineFile().Repos {
		if r.Account != "" {
			t.Errorf("record %+v", r)
		}
	}
}

func TestMachineCmdLoginScanSaysARepoIsTurnedOff(t *testing.T) { // f-b2cm
	old := repos.TempRoots
	repos.TempRoots = nil
	t.Cleanup(func() { repos.TempRoots = old })
	for name, at := range map[string]string{"off at another server": "https://a.example", "off at the rule's": ""} {
		t.Run(name, func(t *testing.T) {
			e := newIenv(t)
			e.login()
			e.allow("github.com/Org/*")
			root := t.TempDir()
			e.repo = e.newRepo(filepath.Join(root, "in"), "In")
			e.git(e.repo, "commit", "-q", "--allow-empty", "-m", "x")
			tasks := filepath.Join(e.repo, ".git", "refs", "rig", "tasks")
			if err := os.MkdirAll(tasks, 0o755); err != nil {
				t.Fatal(err)
			}
			e.write(filepath.Join(tasks, "t-1"), e.git(e.repo, "rev-parse", "HEAD")+"\n")
			if at == "" {
				at = e.server
			}
			e.offAt(at)
			code, out, errOut := e.run("", "install", "--scan", root, "--rig", filepath.Join(e.bin, "rig"),
				"--config", filepath.Join(e.cfgDir, "config.json"))
			if code != 0 || !strings.Contains(out, "turned off") || strings.Contains(out, "no allow rule") ||
				strings.Contains(out, "TEAM") || strings.Contains(out, "rig-relay deny") || !strings.Contains(out, "next: rig-relay install ") {
				t.Fatalf("exit %d %s %s", code, out, errOut)
			}
		})
	}
}

// lines gives the lines of text that start with prefix.
func lines(text, prefix string) (out []string) {
	for _, l := range strings.Split(text, "\n") {
		if strings.HasPrefix(l, prefix) {
			out = append(out, l)
		}
	}
	return out
}

// uninstall --repo of a folder that is gone turns off every repo recorded there,
// and names each other one with the command that turns it back on.
func TestMachineCmdLoginUninstallNamesEachOtherRepoItTurnsOff(t *testing.T) { // off rule, 8; f-spht
	for name, c := range map[string]struct {
		apart     bool // X's own git directory is what is left of the folder
		two       bool // X is on at a second server too
		revokeErr bool
	}{
		"a bare repo whose worktree was there":   {},
		"it is on at two servers":                {two: true},
		"its token cannot be revoked":            {revokeErr: true},
		"a git directory apart, its folder gone": {apart: true},
	} {
		t.Run(name, func(t *testing.T) {
			e := newIenv(t)
			e.login()
			other := e.otherHQ()
			root := e.real(t.TempDir())
			src, x, w := filepath.Join(root, "src"), filepath.Join(root, "x's.git"), filepath.Join(root, "w")
			e.git(root, "init", "-q", "-b", "main", src)
			e.git(src, "commit", "-q", "--allow-empty", "-m", "a")
			if c.apart {
				e.git(root, "clone", "-q", "--separate-git-dir="+x, src, w)
			} else {
				e.git(root, "clone", "-q", "--bare", src, x)
				e.git(x, "worktree", "add", "-q", w, "main")
			}
			e.git(x, "remote", "set-url", "origin", "git@github.com:Org/X.git")
			servers := []*hqFake{e.hq}
			if c.two {
				servers = append(servers, other)
			}
			for _, hq := range servers {
				if code, out, errOut := e.installAt("", w, hq.url(), "--team", "t1"); code != 0 {
					t.Fatalf("install x: %d %s %s", code, out, errOut)
				}
			}
			if !c.apart {
				e.git(x, "worktree", "remove", w)
				if code, out, errOut := e.add(e.newRepo(w, "Y")); code != 0 {
					t.Fatalf("install y: %d %s %s", code, out, errOut)
				}
			}
			if err := os.RemoveAll(w); err != nil {
				t.Fatal(err)
			}
			if c.revokeErr {
				e.hq.revokeCode = 500
			}
			code, out, errOut := e.cli("uninstall", "--repo", w)
			if (code != 0) != c.revokeErr {
				t.Fatalf("uninstall: %d %s %s", code, out, errOut)
			}
			for _, r := range e.machineFile().Repos {
				if r.On {
					t.Errorf("still on: %+v", r)
				}
			}
			named := lines(out, "also turned off: ")
			if len(named) != 1 || !strings.Contains(named[0], x) || !strings.Contains(named[0], "github.com/Org/X") ||
				strings.Contains(named[0], "login ended") == c.revokeErr {
				t.Fatalf("named %q in %s", named, out)
			}
			// A login that ends on the rerun is named too, though X is off by then.
			if c.revokeErr {
				e.hq.set(func() { e.hq.revokeCode = 0 })
				rerun := lines(errOut, "or when HQ is reachable, rerun: ")
				if len(rerun) == 0 {
					t.Fatalf("no rerun: %s", errOut)
				}
				code, out, errOut := e.shown("", strings.TrimPrefix(rerun[0], "or when HQ is reachable, rerun: "))
				again := lines(out, "also turned off: ")
				if code != 0 || len(again) != 1 || !strings.Contains(again[0], x) || !strings.Contains(again[0], "its login ended") {
					t.Fatalf("%q: %d %s %s", rerun[0], code, out, errOut)
				}
			}
			commands := lines(out, "rig-relay install ")
			if len(commands) != len(servers) {
				t.Fatalf("commands %q", commands)
			}
			for i, command := range commands {
				if code, out, errOut := e.shown("", command); code != 0 {
					t.Fatalf("%d %q: %d %s %s", i, command, code, out, errOut)
				}
			}
			for _, r := range e.machineFile().Repos {
				if r.On != (r.CommonDir == x && (r.Server == e.server || c.two)) {
					t.Errorf("record %+v", r)
				}
			}
			for _, hq := range servers {
				_ = os.Remove(state.NewReader(x, hq.url()).CursorPath())
			}
			sent := make([]int, len(servers))
			for i, hq := range servers {
				sent[i] = len(hq.calls("POST", "/v1/events"))
			}
			e.service()
			for i, hq := range servers {
				e.until("x delivers again", func() bool {
					return slices.ContainsFunc(hq.calls("POST", "/v1/events")[sent[i]:], func(r hqReq) bool { return strings.Contains(r.Body, "github.com/Org/X") })
				})
			}
			// What was off before is not turned off by this run.
			e.hq.mu.Lock()
			e.hq.revokeCode = 0
			e.hq.mu.Unlock()
			if code, out, errOut := e.cli("uninstall", "--repo", x); code != 0 {
				t.Fatalf("uninstall x: %d %s %s", code, out, errOut)
			}
			if _, out, errOut := e.cli("uninstall", "--repo", w); len(lines(out, "also turned off: ")) != 0 {
				t.Errorf("named though it was off: %s %s", out, errOut)
			}
		})
	}
}

// A server that only a rule gives the other repo is one that it is turned off
// for as well. A repo that is gone too is named with what brings it back.
func TestMachineCmdLoginUninstallNamesARepoThatIsGoneToo(t *testing.T) { // off rule, 8
	e := newIenv(t)
	e.login()
	e.allowAt("github.com/Org/*", "https://b.example")
	gone, x := filepath.Join(e.real(t.TempDir()), "w"), filepath.Join(e.real(t.TempDir()), "x.git")
	e.editMachine(func(f *machine.File) {
		f.Repos = []machine.Repo{{CommonDir: x, Path: gone, Repo: "github.com/Org/X", Server: e.server, On: true, Move: "moved"}}
	})
	code, out, errOut := e.cli("uninstall", "--repo", gone)
	if code != 0 {
		t.Fatalf("%d %s %s", code, out, errOut)
	}
	named, commands := lines(out, "also turned off: "), lines(out, "rig-relay install --repo '"+gone+"' --server ")
	if len(named) != 1 || !strings.Contains(named[0], x) || strings.Contains(named[0], "login ended") || !strings.Contains(named[0], "is back") {
		t.Errorf("named %q in %s", named, out)
	}
	if len(commands) != 2 || !strings.Contains(commands[0], "'"+e.server+"'") || !strings.Contains(commands[1], "'https://b.example'") {
		t.Errorf("commands %q in %s", commands, out)
	}
}

// A repo whose remotes git cannot read is named as such, by the folder it was
// recorded at.
func TestMachineCmdLoginUninstallNamesARepoWhoseRemotesCannotBeRead(t *testing.T) { // f-xhqd
	e := newIenv(t)
	e.login()
	root := e.real(t.TempDir())
	gone, x := filepath.Join(root, "w"), filepath.Join(root, "x.git")
	e.git(root, "init", "-q", "--bare", x)
	e.git(x, "remote", "add", "origin", "git@github.com:Org/X.git")
	e.git(x, "config", "remote.origin.prune", "banana") // git remote fails, rev-parse does not
	e.editMachine(func(f *machine.File) {
		f.Repos = []machine.Repo{{CommonDir: x, Path: gone, Repo: "github.com/Org/X", Server: e.server, On: true}}
	})
	code, out, errOut := e.cli("uninstall", "--repo", gone)
	if code != 0 {
		t.Fatalf("%d %s %s", code, out, errOut)
	}
	named, commands := lines(out, "also turned off: "), lines(out, "rig-relay install --repo '"+gone+"' ")
	if len(named) != 1 || !strings.Contains(named[0], "cannot be read now") || len(commands) != 1 {
		t.Errorf("named %q, commands %q in %s", named, commands, out)
	}
}

// The next step names a relative --rig by its whole path, so that it runs from
// any folder.
func TestMachineCmdLoginTheStepOfInstallRunsFromAnotherFolder(t *testing.T) { // f-xhqd
	e := newIenv(t)
	e.login()
	e.hq.set(func() { e.hq.down = true })
	t.Chdir(e.bin)
	code, out, errOut := e.run("", append([]string{"install", "--json", "--repo", e.repo, "--team", "t1", "--rig", "./rig"}, e.flags()...)...)
	r := report1(t, out)
	if code != 5 || len(r.NextAction) != 1 {
		t.Fatalf("exit %d %s %s", code, out, errOut)
	}
	e.hq.set(func() { e.hq.down = false })
	t.Chdir(t.TempDir())
	if code, out, errOut := e.shown("", r.NextAction[0]); code != 0 {
		t.Fatalf("%q: %d %s %s", r.NextAction[0], code, out, errOut)
	}
}

// saveServer has config.json name server, and nothing else.
func (e *ienv) saveServer(server string) {
	e.t.Helper()
	cfg := filepath.Join(e.cfgDir, "config.json")
	e.write(cfg, `{"server":"`+server+`"}`)
	if err := os.Chmod(cfg, 0o600); err != nil {
		e.t.Fatal(err)
	}
}

func (h *hqFake) set(change func()) {
	h.mu.Lock()
	defer h.mu.Unlock()
	change()
}

// config.json names one server and install another. Whatever stops the install,
// its next step, run as it is, adds the repo to the server that was named.
func TestMachineCmdLoginTheStepOfInstallKeepsWhatItWasTold(t *testing.T) { // f-mk9h; f-1awc (4)
	for name, c := range map[string]struct {
		signedOut, byVariable, invite bool // byVariable: the store is
		recorded                      bool // another store is, and config.json names this one
		extra                         []string
		stop                          func(h *hqFake) // of the server named
		code                          int
		has, lacks                    string // of the step
	}{
		"the server is down":        {stop: func(h *hqFake) { h.down = true }, code: 5, lacks: "--from-start"},
		"the store by variable":     {byVariable: true, stop: func(h *hqFake) { h.down = true }, code: 5},
		"from the start":            {extra: []string{"--from-start"}, stop: func(h *hqFake) { h.down = true }, code: 5, has: "--from-start"},
		"another store is recorded": {signedOut: true, recorded: true, code: 4, invite: true},
		"the login is refused":      {stop: func(h *hqFake) { h.devTokens = nil }, code: 4, invite: true},
		"no login":                  {signedOut: true, code: 4, invite: true},
		"the invite is not taken":   {signedOut: true, extra: []string{"--invite", "-", "--from-start=false"}, stop: func(h *hqFake) { h.redeemCode = 503 }, code: 5, invite: true, lacks: "--from-start"},
		"that, and from the start":  {signedOut: true, extra: []string{"--invite", "-", "--from-start"}, stop: func(h *hqFake) { h.redeemCode = 503 }, code: 5, invite: true, has: "--from-start"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newIenv(t)
			e.login()
			var other *hqFake
			if c.signedOut {
				other = newHQ(t)
			} else {
				other = e.otherHQ()
			}
			e.saveServer(e.server)
			if c.recorded {
				e.editMachine(func(f *machine.File) {
					f.Stores[other.url()] = machine.Store{Kind: "file", File: filepath.Join(e.cfgDir, "old", "creds.json")}
				})
				e.write(filepath.Join(e.cfgDir, "config.json"), `{"server":"`+e.server+`","store":"file","storeFile":`+jsonString(e.store)+`}`)
			}
			other.set(func() { // the invite is for another team than --team
				other.teams, other.redeem[testInviteCode] = []string{"t0", "t1"}, "t0"
				if c.stop != nil {
					c.stop(other)
				}
			})
			invite := other.url() + "#" + testInviteCode + "\n"
			args := append([]string{"install", "--json", "--repo", e.repo, "--team", "t1", "--config", filepath.Join(e.cfgDir, "config.json")}, c.extra...)
			if !slices.Contains(c.extra, "--invite") {
				args = append(args, "--server", other.url())
			}
			if c.byVariable {
				t.Setenv("RIGHQ_RELAY_STORE", "file")
				t.Setenv("RIGHQ_RELAY_STORE_FILE", e.store)
			} else {
				args = append(args, "--store", "file", "--store-file", e.store)
			}
			code, out, errOut := e.run(invite, args...)
			r := report1(t, out)
			if code != c.code || len(r.NextAction) != 1 {
				t.Fatalf("exit %d %s %s", code, out, errOut)
			}
			step := r.NextAction[0]
			if !strings.Contains(step, c.has) || c.lacks != "" && strings.Contains(step, c.lacks) {
				t.Errorf("step %q", step)
			}
			t.Setenv("RIGHQ_RELAY_STORE", "")
			t.Setenv("RIGHQ_RELAY_STORE_FILE", "")
			other.set(func() { other.down, other.redeemCode, other.devTokens = false, 0, map[string]bool{"tok": true} })
			stdin := ""
			if c.invite {
				stdin = invite
			}
			if code, out, errOut := e.shown(stdin, step); code != 0 {
				t.Fatalf("%q: %d %s %s", step, code, out, errOut)
			}
			if !e.hasK(other.url()) || e.record().Team != "t1" {
				t.Errorf("%q used another store, or team %q", step, e.record().Team)
			}
			if len(other.calls("POST", "/v1/events")) == 0 || e.hq.paths() != "" {
				t.Errorf("%q sent to the server named %q, to the other one %q", step, other.paths(), e.hq.paths())
			}
		})
	}
}

// ruleFor says whether the machine.json that --config names has an allow rule.
func (e *ienv) ruleFor(match string) bool {
	return slices.ContainsFunc(e.machineFile().Rules, func(r machine.Rule) bool { return r.Action == machine.ActionAllow && r.Match == match })
}

func TestMachineCmdLoginTheAllowThatInstallShowsIsForItsConfig(t *testing.T) { // f-xd97
	const fork = "github.com/Other/Fork"
	for name, during := range map[string]bool{"a remote that is refused": false, "one added during the sync": true} {
		t.Run(name, func(t *testing.T) {
			e := newIenv(t)
			e.login()
			add := func() { e.gitRemote("remote", "add", "up", "git@github.com:Other/Fork.git") }
			if during {
				defer e.duringScan(add)()
			} else {
				add()
			}
			code, out, errOut := e.add(e.repo, "--json", "--team", "t1")
			r := report1(t, out)
			if code != 7 || len(r.NextAction) != 2 {
				t.Fatalf("exit %d %s %s", code, out, errOut)
			}
			if code, _, errOut := e.shown("", r.NextAction[0]); code != 0 || !e.ruleFor(fork) {
				t.Fatalf("%q: %d %s %+v", r.NextAction[0], code, errOut, e.machineFile().Rules)
			}
			if code, _, errOut := e.shown("", r.NextAction[1]); code != 0 || len(e.machineFile().Rules) != 3 {
				t.Fatalf("%q: %d %s %+v", r.NextAction[1], code, errOut, e.machineFile().Rules)
			}
		})
	}
}

// Each command that --scan shows acts on the files and the server of that run.
func TestMachineCmdLoginTheCommandsOfScanAreComplete(t *testing.T) { // f-1awc (3), f-xd97
	for name, c := range map[string]struct {
		temporary, off bool
		commands       int
	}{
		"no rule":         {commands: 2},
		"turned off":      {off: true, commands: 2},
		"it is temporary": {temporary: true, commands: 1},
	} {
		t.Run(name, func(t *testing.T) {
			e := newIenv(t)
			e.login()
			other := e.otherHQ()
			e.saveServer(e.server)
			if !c.temporary {
				old := repos.TempRoots
				repos.TempRoots = nil
				t.Cleanup(func() { repos.TempRoots = old })
			}
			root := t.TempDir()
			e.repo = e.newRepo(filepath.Join(root, "in"), "Repo")
			e.git(e.repo, "commit", "-q", "--allow-empty", "-m", "x")
			tasks := filepath.Join(e.repo, ".git", "refs", "rig", "tasks")
			if err := os.MkdirAll(tasks, 0o755); err != nil {
				t.Fatal(err)
			}
			e.write(filepath.Join(tasks, "t-1"), e.git(e.repo, "rev-parse", "HEAD")+"\n")
			if c.off {
				e.allowAt("github.com/Org/*", other.url())
				e.offAt("https://a.example")
			}
			code, out, errOut := e.run("", "install", "--scan", root, "--rig", filepath.Join(e.bin, "rig"), "--server", other.url(),
				"--config", filepath.Join(e.cfgDir, "config.json"), "--store", "file", "--store-file", e.store)
			if code != 0 {
				t.Fatalf("exit %d %s %s", code, out, errOut)
			}
			var commands []string
			for _, l := range strings.Split(out, "\n") {
				if _, command, ok := strings.Cut(l, "only with: "); ok {
					commands = append(commands, command)
				} else if command, ok := strings.CutPrefix(l, "next: "); ok {
					commands = append(commands, command)
				}
			}
			if len(commands) != c.commands {
				t.Fatalf("commands %q in %s", commands, out)
			}
			for _, command := range commands {
				if code, out, errOut := e.shown("", command); code != 0 {
					t.Fatalf("%q: %d %s %s", command, code, out, errOut)
				}
				if !e.ruleFor(orgRepo) {
					t.Fatalf("%q wrote no rule: %+v", command, e.machineFile().Rules)
				}
			}
			if name == "no rule" {
				return // allow and deny: nothing is sent
			}
			if !slices.ContainsFunc(e.records(), func(r machine.Repo) bool { return r.On && r.Server == other.url() }) {
				t.Errorf("%q added no repo: %+v", commands, e.machineFile().Repos)
			}
			if len(other.calls("POST", "/v1/events")) == 0 || e.hq.paths() != "" {
				t.Errorf("sent %q, to the other server %q", other.paths(), e.hq.paths())
			}
		})
	}
}

func TestMachineCmdLoginTheStepToAddARepoIsComplete(t *testing.T) { // f-mk9h, its siblings
	e := newIenv(t)
	e.login()
	other := e.otherHQ()
	e.saveServer(e.server)
	step := func(out string) string {
		t.Helper()
		_, command, _ := strings.Cut(out, "add one with: ")
		command, _, _ = strings.Cut(command, "\n")
		if !strings.Contains(command, "--repo DIR") {
			t.Fatalf("no command: %s", out)
		}
		return strings.Replace(command, "DIR", shellQuote(e.repo), 1)
	}
	code, out, errOut := e.run("", "status", "--config", filepath.Join(e.cfgDir, "config.json"))
	if want := multi.ConfigFlag(e.real(filepath.Join(e.cfgDir, "config.json"))); code != 0 || want == "" || !strings.HasSuffix(step(out), want) {
		t.Fatalf("status, want %q: %d %s %s", want, code, out, errOut)
	}
	code, out, errOut = e.run("", "install", "--rig", filepath.Join(e.bin, "rig"), "--server", other.url(),
		"--config", filepath.Join(e.cfgDir, "config.json"), "--store", "file", "--store-file", e.store)
	if code != 0 {
		t.Fatalf("exit %d %s %s", code, out, errOut)
	}
	if code, _, errOut := e.shown("", step(out)); code != 0 || len(other.calls("POST", "/v1/events")) == 0 || e.hq.paths() != "" {
		t.Fatalf("%q: %d %s, sent %q, to the other server %q", step(out), code, errOut, other.paths(), e.hq.paths())
	}
}

// With no store recorded, the install that status shows names the one it was
// told of, where it found the login.
func TestMachineCmdLoginStatusNamesTheStoreItWasTold(t *testing.T) { // f-mk9h, its siblings
	e := newIenv(t)
	e.login()
	e.noMachineFile()
	e.allow(orgRepo)
	r, out := e.status()
	if len(r.NextAction) != 1 {
		t.Fatalf("status %s", out)
	}
	if code, out, errOut := e.shown("", r.NextAction[0]); code != 0 || !e.record().On {
		t.Fatalf("%q: %d %s %s", r.NextAction[0], code, out, errOut)
	}
}

// A server that takes no invite, and a run with no login, name the login of
// the server and files that they were told of.
func TestMachineCmdLoginTheLoginToRunNamesItsServer(t *testing.T) { // f-mk9h, its siblings
	e := newIenv(t)
	e.saveServer("https://a.example")
	e.hq.redeemOIDC = true
	where := []string{"--config", filepath.Join(e.cfgDir, "config.json"), "--store", "file", "--store-file", e.store}
	code, out, errOut := e.run(e.invite("t1")+"\n", append([]string{"install", "--json", "--invite", "-", "--repo", e.repo}, where...)...)
	r := report1(t, out)
	if code != 4 || len(r.NextAction) != 1 {
		t.Fatalf("install: %d %s %s", code, out, errOut)
	}
	_, _, runErr := e.run("", append([]string{"run", "--once", "--repo", e.repo, "--server", e.server}, where...)...)
	_, hint, _ := strings.Cut(runErr, "--device: ")
	hint, _, _ = strings.Cut(hint, "\n")
	for _, command := range []string{strings.NewReplacer("--device", "--token", "--issuer URL --client-id ID ", "").Replace(r.NextAction[0]), hint + " --token"} {
		e.write(e.store, "{}")
		if err := os.Chmod(e.store, 0o600); err != nil {
			t.Fatal(err)
		}
		if code, _, errOut := e.shown("tok\n", command); code != 0 || !e.hasK(e.server) {
			t.Fatalf("%q in %q: %d %s", command, runErr, code, errOut)
		}
	}
}

// The command to run later finds the store from any folder.
func TestMachineCmdLoginTheShownUninstallNamesAWholePath(t *testing.T) { // f-ztgz
	e := newIenv(t)
	e.repo = strings.TrimSuffix(e.common(e.repo), "/.git") // as it was saved
	account := e.oldInstall(e.server, "")
	if err := os.Rename(e.repo, e.repo+".away"); err != nil {
		t.Fatal(err)
	}
	t.Chdir(filepath.Dir(e.store))
	code, _, errOut := e.run("", "uninstall", "--repo", e.repo, "--config", "config.json", "--store", "file", "--store-file", filepath.Base(e.store))
	commands := lines(errOut, "rig-relay uninstall ")
	if code != 1 || len(commands) != 1 {
		t.Fatalf("exit %d %s", code, errOut)
	}
	if err := os.Rename(e.repo+".away", e.repo); err != nil {
		t.Fatal(err)
	}
	t.Chdir(t.TempDir())
	if code, out, errOut := e.shown("", commands[0]); code != 0 || e.hasK(account) || len(e.deletes()) != 1 {
		t.Fatalf("%q: %d, token kept %t: %s %s", commands[0], code, e.hasK(account), out, errOut)
	}
}

// So do the two others that uninstall prints: when the server is away, and for
// another clone whose token may be live.
func TestMachineCmdLoginTheOtherShownUninstallsAreComplete(t *testing.T) { // f-ztgz, its siblings
	for name, elsewhere := range map[string]bool{"the server is away": false, "no install at the folder": true} {
		t.Run(name, func(t *testing.T) {
			e := newIenv(t)
			account := e.oldInstall(e.server, "")
			repo := e.repo
			if elsewhere {
				repo = filepath.Join(e.real(t.TempDir()), "gone")
			} else {
				e.hq.down = true
			}
			_, _, errOut := e.run("", "uninstall", "--repo", repo, "--config", filepath.Join(e.cfgDir, "config.json"), "--store", "file", "--store-file", e.store)
			_, command, ok := strings.Cut(errOut, ": rig-relay uninstall ")
			if !ok {
				t.Fatalf("no command: %s", errOut)
			}
			command, _, _ = strings.Cut(command, "\n")
			e.hq.set(func() { e.hq.down = false })
			if code, out, errOut := e.shown("", "rig-relay uninstall "+command); code != 0 || e.hasK(account) {
				t.Fatalf("%q: %d, token kept %t: %s %s", command, code, e.hasK(account), out, errOut)
			}
		})
	}
}

func TestMachineCmdLoginUninstallTakesTheKeyOfEachRecordsRemote(t *testing.T) { // f-1awc (2)
	e := newIenv(t)
	e.login()
	other := e.otherHQ()
	e.gitRemote("remote", "add", "up", "git@github.com:Org/Up.git")
	e.allowAt("github.com/Org/*", other.url())
	e.allow("github.com/Org/*")
	e.added()
	if code, out, errOut := e.installAt("", e.repo, other.url(), "--remote", "up", "--team", "t1"); code != 0 {
		t.Fatalf("install: %d %s %s", code, out, errOut)
	}
	// Both were renamed since.
	e.gitRemote("remote", "set-url", "origin", "git@github.com:Org/Repo2.git")
	e.gitRemote("remote", "set-url", "up", "git@github.com:Org/Up2.git")
	if code, out, errOut := e.cli("uninstall", "--repo", e.repo); code != 0 {
		t.Fatalf("uninstall: %d %s %s", code, out, errOut)
	}
	got := map[string]string{}
	for _, r := range e.records() {
		got[r.Server] = r.Repo
	}
	if got[e.server] != "github.com/Org/Repo2" || got[other.url()] != "github.com/Org/Up2" {
		t.Errorf("recorded %v", got)
	}
}

// allowTeam adds a rule for server and team.
func (e *ienv) allowTeam(pattern, server, team string) {
	e.t.Helper()
	if code, _, errOut := e.run("", "allow", pattern, "--server", server, "--team", team,
		"--config", filepath.Join(e.cfgDir, "config.json")); code != 0 {
		e.t.Fatalf("allow: %d %s", code, errOut)
	}
}

// The team of an older relay is for the key it had then: after a rename and
// uninstall --repo, the rule's team counts, at each server.
func TestMachineCmdLoginTheOldRelaysTeamEndsWithARename(t *testing.T) { // off rule, 9; f-ddh2
	off := func(t *testing.T) *ienv {
		e := newIenv(t)
		e.hq.teams = []string{"alpha", "beta"}
		e.login()
		if code, _, errOut := e.add(e.repo, "--team", "alpha"); code != 0 {
			t.Fatalf("install: %d %s", code, errOut)
		}
		e.setRecord(func(r *relayconf.Clone) { r.Team = "alpha" })
		e.allowTeam("github.com/Org2/*", e.server, "beta")
		e.allowTeam("github.com/Org2/*", "https://b.example", "beta")
		e.gitRemote("remote", "set-url", "origin", "git@github.com:Org2/B.git")
		if code, _, errOut := e.cli("uninstall", "--repo", e.repo); code != 0 {
			t.Fatalf("uninstall: %d %s", code, errOut)
		}
		for _, r := range e.records() {
			if r.Repo != "github.com/Org2/B" || r.Team != "" {
				t.Errorf("record %+v", r)
			}
		}
		e.hq.set(func() { e.hq.repoState = "not_registered" })
		return e
	}
	// joined checks the team that HQ was asked for and that was recorded.
	joined := func(t *testing.T, e *ienv, before int) {
		t.Helper()
		if got := e.hq.calls("POST", "/v1/repo-registrations")[before:]; len(got) != 1 || !strings.Contains(got[0].Body, `"beta"`) {
			t.Errorf("registrations %+v", got)
		}
		if r, _ := recordOf(e.machineFile(), e.common(e.repo), e.server); !r.On || r.Repo != "github.com/Org2/B" || r.Team != "beta" {
			t.Errorf("record %+v", r)
		}
		if !slices.ContainsFunc(e.machineFile().Rules, func(r machine.Rule) bool {
			return r.Match == "github.com/Org2/B" && r.Server == e.server && r.Team == "beta"
		}) {
			t.Errorf("rules %+v", e.machineFile().Rules)
		}
	}
	t.Run("install", func(t *testing.T) {
		e := off(t)
		before := len(e.hq.calls("POST", "/v1/repo-registrations"))
		if code, out, errOut := e.add(e.repo); code != 0 {
			t.Fatalf("install: %d %s %s", code, out, errOut)
		}
		joined(t, e, before)
	})
	t.Run("status and the allow it shows", func(t *testing.T) {
		e := off(t)
		before := len(e.hq.calls("POST", "/v1/repo-registrations"))
		r, out := e.status()
		_, text, _ := e.cli("status", "--repo", e.repo, "--rig", filepath.Join(e.bin, "rig"))
		want := "rig-relay allow 'github.com/Org2/B' --server '" + e.server + "' --team 'beta'"
		if r.Team != "beta" || !strings.Contains(text, "team: beta") || strings.Contains(out+text, "alpha") ||
			len(r.NextAction) != 1 || !strings.HasPrefix(r.NextAction[0], want) {
			t.Fatalf("team %q, next %q\n%s", r.Team, r.NextAction, text)
		}
		if code, out, errOut := e.shown("", r.NextAction[0]); code != 0 {
			t.Fatalf("%q: %d %s %s", r.NextAction[0], code, out, errOut)
		}
		e.listed(e.repo)
		e.rescan(e.repo)
		sent := len(e.sent())
		e.service()
		e.until("the new key is sent", func() bool { return slices.Contains(e.sent()[sent:], "github.com/Org2/B") })
		joined(t, e, before)
	})
}

// With no rename, the older relay's team is kept, also through uninstall --repo.
func TestMachineCmdLoginTheOldRelaysTeamIsKept(t *testing.T) { // off rule, 9
	for name, off := range map[string]bool{"no record": false, "turned off between": true} {
		t.Run(name, func(t *testing.T) {
			e := newIenv(t)
			e.hq.teams = []string{"alpha", "beta"}
			e.oldInstall(e.server, `,"team":"alpha"`)
			if off {
				if code, _, errOut := e.uninstallSaved(); code != 0 {
					t.Fatalf("uninstall: %d %s", code, errOut)
				}
				if r, out := e.status(); r.Team != "alpha" {
					t.Errorf("status %s", out)
				}
			}
			e.login() // an older relay recorded no store
			if code, out, errOut := e.add(e.repo); code != 0 {
				t.Fatalf("install: %d %s %s", code, out, errOut)
			}
			if r := e.record(); !r.On || r.Team != "alpha" {
				t.Errorf("record %+v", r)
			}
		})
	}
}

// uninstall gives a record its first key and team. An older relay's token that
// is still stored may be for another repo, so the first join asks for one.
func TestMachineCmdLoginAnOldTokenIsNotUsedAfterUninstall(t *testing.T) { // off rule, 9; AC3
	e := newIenv(t)
	e.oldInstall(e.server, `,"team":"t1"`)
	e.gitRemote("remote", "set-url", "origin", "git@github.com:Org2/B.git")
	e.hq.set(func() { e.hq.revokeCode = 500 })
	if code, _, errOut := e.uninstallSaved(); code != 1 {
		t.Fatalf("uninstall: %d %s", code, errOut)
	}
	e.hq.set(func() { e.hq.revokeCode = 0 })
	e.login() // an older relay recorded no store
	e.allow("github.com/Org2/B")
	e.listed(e.repo)
	e.rescan(e.repo)
	e.service()
	e.until("it is sent", func() bool { return len(e.sent()) > 0 })
	for _, c := range e.hq.calls("POST", "/v1/events") {
		if c.Token == "svc-old" {
			t.Error("sent with the older relay's token")
		}
	}
}

// Another repo whose git directory is gone loses its login to an uninstall of
// the folder it was at: it is named, with a command that signs in that repo.
func TestMachineCmdLoginUninstallNamesEachOtherRepoItSignsOut(t *testing.T) { // off rule, 10; f-t8r4
	for name, revokeErr := range map[string]bool{"its token is revoked": false, "it cannot be revoked": true} {
		t.Run(name, func(t *testing.T) {
			e := newIenv(t)
			e.login()
			root := e.real(t.TempDir())
			src, x, w, away := filepath.Join(root, "src"), filepath.Join(root, "x's.git"), filepath.Join(root, "w"), filepath.Join(root, "away")
			e.git(root, "init", "-q", "-b", "main", src)
			e.git(src, "commit", "-q", "--allow-empty", "-m", "a")
			e.git(root, "clone", "-q", "--bare", src, x)
			e.git(x, "worktree", "add", "-q", w, "main")
			e.git(x, "remote", "set-url", "origin", "git@github.com:Org/X.git")
			if code, out, errOut := e.add(w); code != 0 {
				t.Fatalf("install x: %d %s %s", code, out, errOut)
			}
			e.git(x, "worktree", "remove", w)
			if code, out, errOut := e.add(e.newRepo(w, "Y")); code != 0 {
				t.Fatalf("install y: %d %s %s", code, out, errOut)
			}
			if err := os.Rename(x, away); err != nil {
				t.Fatal(err)
			}
			if revokeErr {
				e.hq.set(func() { e.hq.revokeCode = 500 })
			}
			code, out, errOut := e.cli("uninstall", "--repo", w)
			if (code != 0) != revokeErr {
				t.Fatalf("uninstall: %d %s %s", code, out, errOut)
			}
			named, commands := lines(out, "also signed out: "), lines(out, "rig-relay install ")
			if revokeErr {
				if len(named) != 0 || len(commands) != 0 {
					t.Fatalf("named, though its login did not end: %s", out)
				}
				return
			}
			if len(named) != 1 || !strings.Contains(named[0], `"github.com/Org/X"`) || !strings.Contains(named[0], x) ||
				!strings.Contains(named[0], "its login ended") || len(commands) != 1 {
				t.Fatalf("named %q, commands %q in %s", named, commands, out)
			}
			// Only the output is new: X stays on, and Y alone is off.
			for _, r := range e.machineFile().Repos {
				if r.On != (r.CommonDir == x) || r.Account != "" {
					t.Errorf("record %+v", r)
				}
			}
			if err := os.Rename(away, x); err != nil {
				t.Fatal(err)
			}
			if code, out, errOut := e.shown("", commands[0]); code != 0 {
				t.Fatalf("%q: %d %s %s", commands[0], code, out, errOut)
			}
			for _, r := range e.machineFile().Repos {
				if r.On != (r.CommonDir == x) || (r.Account != "") != (r.CommonDir == x) {
					t.Errorf("after %q: record %+v", commands[0], r)
				}
			}
		})
	}
}
