package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/AindriuB/rig-hq/internal/relay/multi"
	"github.com/AindriuB/rig-hq/internal/relay/onboard"
	"github.com/AindriuB/rig-hq/internal/relay/repos"
	"github.com/AindriuB/rig-hq/internal/relay/state"
)

const orgRepo = "github.com/Org/Repo"

// newRepo makes a second clone at dir with the origin github.com/Org/<name>.
func (e *ienv) newRepo(dir, name string) string {
	e.t.Helper()
	for _, args := range [][]string{{"init", "-q", dir}, {"-C", dir, "remote", "add", "origin", "git@github.com:Org/" + name + ".git"}} {
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			e.t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		e.t.Fatal(err)
	}
	return real
}

// cli runs a command with the flags every command here takes.
func (e *ienv) cli(cmd string, extra ...string) (int, string, string) {
	e.t.Helper()
	return e.run("", append(append([]string{cmd}, e.flags()...), extra...)...)
}

func (e *ienv) allow(pattern string) {
	e.t.Helper()
	if code, _, errOut := e.run("", "allow", pattern, "--server", e.server, "--team", "t1", "--config", filepath.Join(e.cfgDir, "config.json")); code != 0 {
		e.t.Fatalf("allow %s: %d %s", pattern, code, errOut)
	}
}

// add runs install --repo dir.
func (e *ienv) add(dir string, extra ...string) (int, string, string) {
	e.t.Helper()
	return e.cli("install", append([]string{"--repo", dir, "--rig", filepath.Join(e.bin, "rig")}, extra...)...)
}

// sent is the repo keys of the event posts.
func (e *ienv) sent() (keys []string) {
	for _, r := range e.hq.calls("POST", "/v1/events") {
		_, after, ok := strings.Cut(r.Body, `"repo":"`)
		key, _, end := strings.Cut(after, `"`)
		if ok && end {
			keys = append(keys, key)
		}
	}
	return keys
}

// serve runs the service in this process until stop is called.
func (e *ienv) serve() (stop func()) {
	e.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	cfg := multi.Config{
		MachinePath: filepath.Join(e.cfgDir, "machine.json"), Rig: filepath.Join(e.bin, "rig"), Version: "test",
		Interval: 200 * time.Millisecond, Notify: func(context.Context, string, []string) error { return nil },
	}
	go func() { done <- multi.Run(ctx, cfg) }()
	return func() {
		cancel()
		if err := <-done; err != nil {
			e.t.Errorf("serve: %v", err)
		}
	}
}

func (e *ienv) until(what string, ok func() bool) {
	e.t.Helper()
	for end := time.Now().Add(15 * time.Second); !ok(); time.Sleep(50 * time.Millisecond) {
		if time.Now().After(end) {
			b, _ := os.ReadFile(filepath.Join(e.cfgDir, "status.json"))
			e.t.Fatalf("not within 15s: %s; status %s", what, b)
		}
	}
}

func (e *ienv) read(name string) string {
	b, _ := os.ReadFile(filepath.Join(e.cfgDir, name))
	return string(b)
}

func report1(t *testing.T, out string) (r onboard.Report) {
	t.Helper()
	if err := json.Unmarshal([]byte(out), &r); err != nil {
		t.Fatalf("not one report: %v: %q", err, out)
	}
	return r
}

func TestMachineCmdInstallMakesOneServiceForEveryRepo(t *testing.T) { // AC1, AC6
	e := newIenv(t)
	e.login()
	code, out, errOut := e.add(e.repo, "--json")
	if r := report1(t, out); code != 0 || r.State != "ready" || !r.Service.Running || !r.ServiceToken.Present {
		t.Fatalf("exit %d %s %s", code, out, errOut)
	}
	if f := e.machineFile(); len(f.Rules) != 1 || f.Rules[0].Match != orgRepo || !e.record().On || len(e.sent()) == 0 {
		t.Fatalf("one rule, the repo on and sent: %+v %v", f, e.sent())
	}
	// Every repo here is under a temporary folder, so this also adds one.
	two := e.newRepo(t.TempDir(), "Two")
	if code, _, errOut := e.add(two); code != 0 {
		t.Fatalf("second repo: %d %s", code, errOut)
	}
	if u := e.units(); len(u) != 1 || u[0] != e.machineUnit() {
		t.Errorf("units %v", u)
	}
	if f := e.machineFile(); len(f.Rules) != 2 || len(f.Repos) != 2 {
		t.Errorf("machine.json %+v", f)
	}
	// A repo that was turned off is turned on again.
	if code, _, errOut := e.cli("uninstall", "--repo", e.repo); code != 0 {
		t.Fatalf("uninstall: %d %s", code, errOut)
	}
	e.checkOff()
	if code, _, errOut := e.add(e.repo); code != 0 || !e.record().On {
		t.Fatalf("again: %d %s %+v", code, errOut, e.record())
	}
}

func TestMachineCmdPlainInstallAddsNoRepo(t *testing.T) { // AC2
	e := newIenv(t)
	e.login()
	code, out, errOut := e.cli("install", "--rig", filepath.Join(e.bin, "rig"))
	if code != 0 || !strings.Contains(out, "rig relay install --repo") {
		t.Fatalf("exit %d %s %s", code, out, errOut)
	}
	if _, err := os.Stat(e.machineUnit()); err != nil {
		t.Errorf("no service: %v", err)
	}
	if f := e.machineFile(); len(f.Repos)+len(f.Rules) != 0 || e.hq.paths() != "" {
		t.Errorf("a repo was added or a request made: %+v %q", f, e.hq.paths())
	}
}

func TestMachineCmdInviteAloneAddsTheCloneItRunsIn(t *testing.T) { // AC2
	e := newIenv(t)
	t.Chdir(e.repo)
	code, _, errOut := e.run(e.invite("t1")+"\n", append([]string{"install", "--invite", "-"}, e.flags()...)...)
	if code != 0 || !e.record().On || e.record().Team != "t1" {
		t.Fatalf("exit %d %s", code, errOut)
	}
}

func TestMachineCmdTimerIsRefused(t *testing.T) { // AC3
	e := newIenv(t)
	e.login()
	before := e.read("machine.json")
	code, _, errOut := e.add(e.repo, "--timer", "5m")
	if code != 2 || !strings.Contains(errOut, "--interval") || !strings.Contains(errOut, "one service") {
		t.Fatalf("exit %d %s", code, errOut)
	}
	e.noUnits()
	if e.read("machine.json") != before || e.hq.paths() != "" {
		t.Errorf("something changed: %q", e.hq.paths())
	}
}

func TestMachineCmdFromStartSendsTheFeedAgain(t *testing.T) { // AC4
	e := newIenv(t)
	e.login()
	for i, extra := range [][]string{nil, nil, {"--from-start"}} {
		if code, _, errOut := e.add(e.repo, extra...); code != 0 {
			t.Fatalf("round %d: %d %s", i, code, errOut)
		}
		// The cursor keeps the second round from sending anything.
		if want := []int{1, 1, 2}[i]; len(e.sent()) != want {
			t.Fatalf("round %d: %d sends, want %d", i, len(e.sent()), want)
		}
	}
}

func TestMachineCmdUncoveredRemoteIsNamedAndHeld(t *testing.T) { // AC5, AC10
	e := newIenv(t)
	e.login()
	e.gitRemote("remote", "add", "up", "git@github.com:Other/Fork.git")
	code, out, errOut := e.add(e.repo, "--json", "--team", "t1")
	r := report1(t, out)
	if code != 7 || r.State != "not_installed" || !strings.Contains(errOut, "up") || !strings.Contains(errOut, "github.com/Other/Fork") {
		t.Fatalf("exit %d %s %s", code, out, errOut)
	}
	if p := e.hq.paths(); p != "" {
		t.Errorf("sent %s", p)
	}
	e.noUnits()
	code, out, errOut = e.cli("status", "--repo", e.repo, "--json")
	r = report1(t, out)
	if code != 7 || r.State != "not_installed" || !strings.Contains(r.Error, "github.com/Other/Fork") ||
		len(r.NextAction) == 0 || !strings.HasPrefix(r.NextAction[0], "rig-relay allow 'github.com/Other/Fork'") {
		t.Fatalf("status of the held repo: %d %s %s", code, out, errOut)
	}
	if p := e.hq.paths(); p != "" {
		t.Errorf("status of a held repo asked %s", p)
	}
}

func TestMachineCmdDeniedRepoIsNamedAndTheRuleStays(t *testing.T) { // step 2
	e := newIenv(t)
	e.login()
	if code, _, errOut := e.run("", "deny", "github.com/Org/*", "--config", filepath.Join(e.cfgDir, "config.json")); code != 0 {
		t.Fatalf("deny: %d %s", code, errOut)
	}
	code, out, _ := e.add(e.repo)
	if code != 7 || !strings.Contains(out, "github.com/Org/*") || len(e.machineFile().Rules) != 1 || e.hq.paths() != "" {
		t.Fatalf("exit %d %s %+v", code, out, e.machineFile())
	}
}

func TestMachineCmdAFailedInstallPutsTheRepoBack(t *testing.T) { // steps 3 and 4
	e := newIenv(t)
	e.login()
	if code, _, errOut := e.add(e.repo); code != 0 {
		t.Fatalf("install: %d %s", code, errOut)
	}
	before := e.record()
	e.hq.mintErr = 500
	if code, _, errOut := e.add(e.repo); code != 1 {
		t.Fatalf("exit %d %s", code, errOut)
	}
	if got := e.record(); got != before {
		t.Errorf("record %+v, was %+v", got, before)
	}
	// Also one that is off: its own allow rule must not leave it on.
	e.hq.mintErr = 0
	if code, _, errOut := e.cli("uninstall", "--repo", e.repo); code != 0 {
		t.Fatalf("uninstall: %d %s", code, errOut)
	}
	e.hq.mintErr = 500
	if code, _, errOut := e.add(e.repo); code != 1 {
		t.Fatalf("exit %d %s", code, errOut)
	}
	e.checkOff()
}

func TestMachineCmdARepoAnotherRelayHoldsIsLeftAsItWas(t *testing.T) { // step 3
	e := newIenv(t)
	e.login()
	dir, err := state.Open(filepath.Join(e.repo, ".git"), e.server)
	if err != nil {
		t.Fatal(err)
	}
	unlock, err := dir.Lock()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unlock() }()
	setWait(t, &installLockWait, 200*time.Millisecond)
	code, _, errOut := e.add(e.repo)
	if code != 1 || !strings.Contains(errOut, "another relay is running") {
		t.Fatalf("exit %d %s", code, errOut)
	}
	if f := e.machineFile(); len(f.Repos) != 0 || len(e.hq.calls("POST", "/")) != 0 {
		t.Errorf("records %+v, requests %s", f.Repos, e.hq.paths())
	}
}

func TestMachineCmdUninstallRepoStaysOffUnderAnOwnerRule(t *testing.T) { // AC7
	e := newIenv(t)
	e.login()
	e.allow("github.com/Org/*")
	two := e.newRepo(t.TempDir(), "Two")
	for _, dir := range []string{e.repo, two} {
		if code, _, errOut := e.add(dir); code != 0 {
			t.Fatalf("install %s: %d %s", dir, code, errOut)
		}
	}
	// rig records both, so that the owner rule would pick them up.
	for _, dir := range []string{e.repo, two} {
		real, err := filepath.EvalSymlinks(dir)
		if err != nil {
			t.Fatal(err)
		}
		common := filepath.Join(real, ".git")
		sum := sha256.Sum256([]byte(common))
		if err := os.MkdirAll(filepath.Join(e.home, ".rig", "repos"), 0o700); err != nil {
			t.Fatal(err)
		}
		e.write(filepath.Join(e.home, ".rig", "repos", hex.EncodeToString(sum[:8])), `{"v":1,"commonDir":"`+common+`"}`)
	}
	if code, _, errOut := e.cli("uninstall", "--repo", e.repo); code != 0 {
		t.Fatalf("uninstall: %d %s", code, errOut)
	}
	twoReal, _ := filepath.EvalSymlinks(two)
	for range 2 { // the second time is after a restart
		before := len(e.sent())
		for _, dir := range []string{e.repo, twoReal} {
			real, _ := filepath.EvalSymlinks(dir)
			_ = os.Remove(state.NewReader(filepath.Join(real, ".git"), e.server).CursorPath())
		}
		_ = os.Remove(filepath.Join(e.cfgDir, "status.json"))
		stop := e.serve()
		e.until("the other repo goes on", func() bool { return slices.Contains(e.sent()[before:], "github.com/Org/Two") })
		e.until("the repo is off", func() bool { return strings.Contains(e.read("status.json"), `"state": "off"`) })
		time.Sleep(time.Second)
		stop()
		if got := e.sent()[before:]; slices.Contains(got, orgRepo) {
			t.Fatalf("sent after uninstall: %v", got)
		}
	}
}

func TestMachineCmdPlainUninstallKeepsWhatIsStored(t *testing.T) { // AC8
	e := newIenv(t)
	e.login()
	if code, _, errOut := e.add(e.repo); code != 0 {
		t.Fatalf("install: %d %s", code, errOut)
	}
	machineBefore := e.read("machine.json")
	k := e.svcAccount()
	code, out, errOut := e.cli("uninstall")
	if code != 0 {
		t.Fatalf("exit %d %s", code, errOut)
	}
	cursors := filepath.Join(e.record().CommonDir, "rig-relay")
	real, _ := filepath.EvalSymlinks(e.cfgDir)
	for _, want := range []string{filepath.Join(real, "machine.json"), filepath.Join(real, "creds.json"), cursors, filepath.Join(real, "backup")} {
		if !strings.Contains(out, want) {
			t.Errorf("does not say %s stays: %s", want, out)
		}
	}
	if _, err := os.Stat(e.machineUnit()); err == nil {
		t.Error("the service stays")
	}
	if _, err := os.Stat(cursors); err != nil || !e.hasK(k) || e.read("machine.json") != machineBefore || len(e.deletes()) != 0 {
		t.Errorf("something was removed: %v", err)
	}
}

func TestMachineCmdStatusListsEveryRepoAndAsksNothing(t *testing.T) { // AC9
	e := newIenv(t)
	st := multi.Status{V: multi.StatusVersion, Pairs: []multi.Pair{
		{CommonDir: "/src/a/.git", Path: "/src/a", Server: e.server, State: multi.Delivering, LastDelivery: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)},
		{CommonDir: "/src/b/.git", Path: "/src/b", State: multi.Held, Reason: "no rule", Commands: []string{"rig-relay deny 'github.com/o/b'"}},
	}, Problems: []multi.Problem{{File: "/home/.rig/repos/0123456789abcdef", Reason: "unknown version"}}}
	b, _ := json.Marshal(st)
	e.write(filepath.Join(e.cfgDir, "status.json"), string(b))
	code, out, errOut := e.cli("status", "--json")
	var got struct {
		Service  onboard.ServiceState
		Repos    []multi.Pair
		Problems []multi.Problem
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil || code != 0 || len(got.Repos) != 2 || len(got.Problems) != 1 || got.Service.Installed {
		t.Fatalf("exit %d %q %s", code, out, errOut)
	}
	code, out, errOut = e.cli("status")
	for _, want := range []string{"installed=false", "/src/a", "delivering", "2026-01-02T03:04:05Z", "/src/b", "no rule", "rig-relay deny 'github.com/o/b'", "0123456789abcdef", "unknown version"} {
		if !strings.Contains(out, want) {
			t.Errorf("text lacks %q: %d %s %s", want, code, out, errOut)
		}
	}
	if p := e.hq.paths(); p != "" {
		t.Errorf("status asked %s", p)
	}
}

func TestMachineCmdConfigGainsNothing(t *testing.T) { // AC11
	e := newIenv(t)
	cfg := filepath.Join(e.cfgDir, "config.json")
	const old = `{"environment":"homelab"}`
	e.write(cfg, old)
	if err := os.Chmod(cfg, 0o600); err != nil {
		t.Fatal(err)
	}
	if code, _, errOut := e.add(e.repo, "--invite", e.invite("t1")); code != 0 {
		t.Fatalf("install: %d %s", code, errOut)
	}
	for _, args := range [][]string{{"status", "--repo", e.repo}, {"status"}, {"uninstall", "--repo", e.repo}, {"uninstall"}} {
		e.cli(args[0], args[1:]...)
		if got := e.read("config.json"); got != old {
			t.Fatalf("after %v: %s", args, got)
		}
	}
}

func TestMachineCmdScanFindsReposRigHasNotRecorded(t *testing.T) { // AC12
	e := newIenv(t)
	e.login()
	old := repos.TempRoots
	repos.TempRoots = nil // the service never joins a temporary repo by itself
	t.Cleanup(func() { repos.TempRoots = old })
	root := t.TempDir()
	in := e.newRepo(filepath.Join(root, "in"), "In")
	out := e.newRepo(filepath.Join(root, "out"), "Out")
	for _, dir := range []string{in, out} {
		for _, args := range [][]string{
			{"-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "--allow-empty", "-m", "x"},
			{"update-ref", "refs/rig/tasks/t-1", "HEAD"},
		} {
			if o, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
				t.Fatalf("git %v: %v %s", args, err, o)
			}
		}
	}
	e.allow("github.com/Org/In")
	code, text, errOut := e.cli("install", "--scan", root, "--rig", filepath.Join(e.bin, "rig"))
	if code != 0 || !strings.Contains(text, "found: "+in) || !strings.Contains(text, "held: "+out) ||
		!strings.Contains(text, "rig-relay allow 'github.com/Org/Out'") {
		t.Fatalf("exit %d %s %s", code, text, errOut)
	}
	stop := e.serve()
	defer stop()
	e.until("the allowed repo joins and the other is held", func() bool {
		s := e.read("status.json")
		return slices.Contains(e.sent(), "github.com/Org/In") && strings.Contains(s, `"state": "held"`) && strings.Contains(s, out)
	})
}

func TestMachineCmdPrintedCommandsSurviveAShell(t *testing.T) { // AC13
	e := newIenv(t)
	odd := filepath.Join(filepath.Dir(e.repo), `it's "a" $(x) %s`)
	if err := os.Rename(e.repo, odd); err != nil {
		t.Fatal(err)
	}
	e.repo = odd
	real, err := filepath.EvalSymlinks(odd)
	if err != nil {
		t.Fatal(err)
	}
	// words is the command as sh splits it.
	words := func(command string) []string {
		t.Helper()
		out, err := exec.Command("/bin/sh", "-c", "set -- "+command+`; for a; do printf '%s\000' "$a"; done`).CombinedOutput()
		if err != nil {
			t.Fatalf("sh cannot read %q: %v %s", command, err, out)
		}
		return strings.Split(string(out), "\x00")
	}
	// Signed out: the next step names the repo.
	code, out, _ := e.add(odd, "--json")
	r := report1(t, out)
	if code != 4 || len(r.NextAction) != 1 || !slices.Contains(words(r.NextAction[0]), real) {
		t.Fatalf("exit %d next %v", code, r.NextAction)
	}
	e.login()
	e.gitRemote("remote", "set-url", "origin", `git@github.com:Org/a'b$(x).git`)
	code, out, _ = e.cli("status", "--repo", odd, "--json")
	r = report1(t, out)
	if code != 7 || len(r.NextAction) == 0 {
		t.Fatalf("held: %d %s", code, out)
	}
	for _, c := range r.NextAction {
		if w := words(c); !slices.Contains(w, `github.com/Org/a'b$(x)`) {
			t.Errorf("%q gives %q", c, w)
		}
	}
}

// Old per-repo services are for the move to take away.
func TestMachineCmdOldPerRepoServicesAreLeftAlone(t *testing.T) {
	e := newIenv(t)
	old := e.unit(".service")
	if err := os.MkdirAll(filepath.Dir(old), 0o755); err != nil {
		t.Fatal(err)
	}
	e.write(old, "[Unit]\n")
	e.login()
	for _, args := range [][]string{{"install", "--repo", e.repo, "--rig", filepath.Join(e.bin, "rig")}, {"uninstall", "--repo", e.repo}, {"uninstall"}} {
		if code, _, errOut := e.cli(args[0], args[1:]...); code != 0 {
			t.Fatalf("%v: %d %s", args, code, errOut)
		}
	}
	if _, err := os.Stat(old); err != nil {
		t.Errorf("the old unit is gone: %v", err)
	}
	for _, c := range e.systemctlCalls() {
		if strings.Contains(c, "rig-relay-"+e.id()+".") {
			t.Errorf("the old service was touched: %s", c)
		}
	}
}
