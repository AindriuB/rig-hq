package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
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

// A clone that only config.json knows, away for now, is turned off all the same.
func TestMachineCmdLoginUninstallOfACloneThatIsAway(t *testing.T) { // f-1rjx
	e := newIenv(t)
	e.repo = strings.TrimSuffix(e.common(e.repo), "/.git") // as it was saved
	e.oldInstall(e.server, "")
	away := e.repo + ".away"
	if err := os.Rename(e.repo, away); err != nil {
		t.Fatal(err)
	}
	code, out, errOut := e.uninstallSaved()
	if code != 0 || !strings.Contains(out, "turned off") {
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

// listedCommon records the git directory common as rig does.
func (e *ienv) listedCommon(common string) {
	e.t.Helper()
	old := repos.TempRoots
	repos.TempRoots = nil
	e.t.Cleanup(func() { repos.TempRoots = old })
	sum := sha256.Sum256([]byte(common))
	if err := os.MkdirAll(filepath.Join(e.home, ".rig", "repos"), 0o700); err != nil {
		e.t.Fatal(err)
	}
	e.write(filepath.Join(e.home, ".rig", "repos", hex.EncodeToString(sum[:8])), `{"v":1,"commonDir":`+jsonString(common)+`}`)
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
func (e *ienv) offWhileAway() {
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
	if code, _, errOut := e.uninstallSaved(); code != 0 {
		e.t.Fatalf("uninstall: %d %s", code, errOut)
	}
	if err := os.Rename(e.repo+".away", e.repo); err != nil {
		e.t.Fatal(err)
	}
	e.allow("github.com/Org/*")
}

// oneRecord asserts that machine.json has one record, of common.
func (e *ienv) oneRecord(common string, on bool) {
	e.t.Helper()
	got := e.machineFile().Repos
	if len(got) != 1 || got[0].CommonDir != common || got[0].On != on {
		e.t.Fatalf("records %+v, want one of %s, on %t", got, common, on)
	}
}

// pairs are the entries of status.json.
func (e *ienv) pairs() []multi.Pair {
	s, err := multi.ReadStatus(filepath.Join(e.cfgDir, "status.json"))
	if err != nil {
		return nil
	}
	return s.Pairs
}

// onePair waits for status.json to have one entry, of common in state.
func (e *ienv) onePair(common, state string) (got multi.Pair) {
	e.t.Helper()
	e.until("one entry, "+state, func() bool {
		p := e.pairs()
		if len(p) != 1 || p[0].CommonDir != common || p[0].State != state {
			return false
		}
		got = p[0]
		return true
	})
	return got
}

func TestMachineCmdLoginACloneOffWhileAwayStaysOff(t *testing.T) { // f-bh05
	for _, kind := range []string{"separate", "submodule"} {
		for _, listed := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, listed %t", kind, listed), func(t *testing.T) {
				e := newIenv(t)
				common := e.apart(kind)
				e.offWhileAway()
				if listed {
					e.listedCommon(common)
				}
				e.service()
				p := e.onePair(common, multi.Off)
				e.oneRecord(common, false)
				if len(p.Commands) != 1 || !strings.HasPrefix(p.Commands[0], "rig-relay install --repo ") || len(e.sent()) != 0 {
					t.Fatalf("commands %q sent %v", p.Commands, e.sent())
				}
				if code, out, errOut := e.shown("", p.Commands[0]); code != 0 {
					t.Fatalf("%q: %d %s %s", p.Commands[0], code, out, errOut)
				}
				e.onePair(common, multi.Delivering)
				e.oneRecord(common, true)
				if len(e.sent()) == 0 {
					t.Fatal("nothing sent")
				}
			})
		}
		t.Run(kind+", no service", func(t *testing.T) {
			e := newIenv(t)
			common := e.apart(kind)
			e.offWhileAway()
			r, out := e.status()
			if len(r.NextAction) != 1 || !strings.HasPrefix(r.NextAction[0], "rig-relay install --repo ") {
				t.Fatalf("status %s", out)
			}
			if code, out, errOut := e.shown("", r.NextAction[0]); code != 0 {
				t.Fatalf("%q: %d %s %s", r.NextAction[0], code, out, errOut)
			}
			e.oneRecord(common, true)
		})
	}
}

// With no server named anywhere, status and install take it from the record
// that is the folder's.
func TestMachineCmdLoginTheServerOfAFoldersRecordIsUsed(t *testing.T) { // f-bh05
	e := newIenv(t)
	common := e.apart("separate")
	e.offWhileAway()
	e.write(filepath.Join(e.cfgDir, "config.json"), `{"store":"file","storeFile":`+jsonString(e.store)+`}`)
	if code, _, errOut := e.run("", "allow", "github.com/other/*", "--server", "https://b.example", "--team", "t1",
		"--config", filepath.Join(e.cfgDir, "config.json")); code != 0 {
		t.Fatalf("allow: %d %s", code, errOut)
	}
	bare := []string{"--repo", e.repo, "--rig", filepath.Join(e.bin, "rig"), "--config", filepath.Join(e.cfgDir, "config.json"), "--json"}
	_, out, errOut := e.run("", append([]string{"status"}, bare...)...)
	if r := report1(t, out); r.Server != e.server {
		t.Fatalf("status: %s %s", out, errOut)
	}
	if code, out, errOut := e.run("", append([]string{"install"}, bare...)...); code != 0 {
		t.Fatalf("install: %d %s %s", code, out, errOut)
	}
	e.oneRecord(common, true)
}

// A record whose git directory moved is read, with its chosen remote, by
// install, uninstall and allow.
func TestMachineCmdLoginAMovedGitDirectoryKeepsItsRecord(t *testing.T) { // f-bh05
	for _, command := range []string{"install", "uninstall", "allow"} {
		t.Run(command, func(t *testing.T) {
			e := newIenv(t)
			common := e.apart("separate")
			e.login()
			e.gitRemote("remote", "add", "up", "git@github.com:Org/Up.git")
			path, err := filepath.EvalSymlinks(e.repo)
			if err != nil {
				t.Fatal(err)
			}
			e.allow("github.com/Org/*")
			key := "github.com/Org/Up"
			if command == "uninstall" { // it writes the key of now
				key = "github.com/Org/Old"
			}
			e.editMachine(func(f *machine.File) {
				f.Repos = []machine.Repo{{CommonDir: common + ".gone", Path: path, Repo: key, Remote: "up",
					Server: e.server, Team: "t1", Move: "moved"}}
			})
			switch command {
			case "install":
				if code, out, errOut := e.add(e.repo); code != 0 {
					t.Fatalf("%d %s %s", code, out, errOut)
				}
			case "uninstall":
				if code, _, errOut := e.cli("uninstall", "--repo", e.repo); code != 0 {
					t.Fatalf("%d %s", code, errOut)
				}
			default:
				e.allow("github.com/Org/Up")
			}
			e.oneRecord(common, command != "uninstall")
			if got := e.machineFile().Repos[0]; got.Repo != "github.com/Org/Up" || got.Remote != "up" {
				t.Errorf("record %+v", got)
			}
		})
	}
}

// An off record whose directory is still a repo stays there, and the folder,
// now of another, is off too.
func TestMachineCmdLoginAFolderGivenAnotherGitDirectoryStaysOff(t *testing.T) { // f-bh05
	e := newIenv(t)
	other := e.apart("separate")
	e.login()
	path, err := filepath.EvalSymlinks(e.repo)
	if err != nil {
		t.Fatal(err)
	}
	old := e.newRepo(t.TempDir(), "Old")
	e.editMachine(func(f *machine.File) {
		f.Repos = []machine.Repo{{CommonDir: e.common(old), Path: path, Repo: orgRepo, Server: e.server, Team: "t1", Move: "moved"}}
	})
	e.allow("github.com/Org/*")
	e.listedCommon(other)
	e.service()
	e.until("both are off", func() bool {
		off := 0
		for _, p := range e.pairs() {
			if p.State == multi.Off {
				off++
			}
		}
		return off == 2 && len(e.machineFile().Repos) == 2
	})
	if len(e.sent()) != 0 {
		t.Fatalf("sent %v", e.sent())
	}
}
