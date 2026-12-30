package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AindriuB/rig-hq/internal/relay/install"
	"github.com/AindriuB/rig-hq/internal/relay/machine"
	"github.com/AindriuB/rig-hq/internal/relay/state"
)

// ienvRig answers workflow show and, once per cursor, prints one event and commits the cursor.
const ienvRig = `#!/bin/sh
case "$1" in
workflow) echo '{"workflow":{"name":"kit-loop","version":3}}';;
events) while [ $# -gt 0 ]; do [ "$1" = --cursor-file ] && CF="$2"; shift; done
  [ -f "$CF" ] && exit 0
  echo c0 > "$CF"
  echo '{"format":1,"event":{"id":"e1","kind":"note"},"task":{"id":"t-1"}}';;
esac
exit 0
`

// ienv is one install test: a temp HOME, fake systemctl and loginctl on PATH,
// a fake rig, a credential file and a clone. Nothing touches the real user manager.
type ienv struct {
	baseline int // systemctl calls made before the step under test
	t        *testing.T
	home     string
	bin      string
	repo     string
	cfgDir   string
	store    string
	linger   string
	calls    string
	server   string
	failFile string
	hq       *hqFake
	seen     string // the clone id of repo, kept for when the clone is gone
}

func newIenv(t *testing.T) *ienv {
	t.Helper()
	e := &ienv{t: t, home: t.TempDir(), bin: t.TempDir(), repo: filepath.Join(t.TempDir(), "my repo%1$x"), cfgDir: t.TempDir(), linger: t.TempDir(), hq: newHQ(t)}
	e.server = e.hq.url()
	if err := os.Chmod(e.cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	e.calls = filepath.Join(e.bin, "calls")
	e.failFile = filepath.Join(e.bin, "fail")
	e.write(filepath.Join(e.bin, "systemctl"), "#!/bin/sh\necho \"systemctl $*\" >> '"+e.calls+"'\n[ \"$2\" = is-active ] && echo active\nif [ -f '"+e.failFile+"' ]; then echo boom-stderr >&2; exit 1; fi\n")
	e.write(filepath.Join(e.bin, "loginctl"), "#!/bin/sh\necho ran > '"+filepath.Join(e.bin, "loginctl-ran")+"'\n")
	// install now syncs: rig answers workflow show and commits a cursor.
	e.write(filepath.Join(e.bin, "rig"), ienvRig)
	if err := os.MkdirAll(e.repo, 0o755); err != nil {
		t.Fatal(err)
	}
	gitBin, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not installed")
	}
	if err := os.Symlink(gitBin, filepath.Join(e.bin, "git")); err != nil { // PATH holds only the fakes and git
		t.Fatal(err)
	}
	for _, a := range [][]string{{"init", "-q"}, {"remote", "add", "origin", "git@github.com:Org/Repo.git"}} {
		if out, err := exec.Command(gitBin, append([]string{"-C", e.repo}, a...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", a, err, out)
		}
	}
	e.store = filepath.Join(e.cfgDir, "creds.json")
	t.Setenv("HOME", e.home)
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("USER", "tester")
	t.Setenv("PATH", e.bin)
	old1, old2 := installGOOS, lingerDir
	installGOOS, lingerDir = "linux", e.linger
	t.Cleanup(func() { installGOOS, lingerDir = old1, old2 })
	return e
}

func (e *ienv) write(p, s string) {
	e.t.Helper()
	if err := os.WriteFile(p, []byte(s), 0o755); err != nil {
		e.t.Fatal(err)
	}
}

func (e *ienv) login() {
	e.t.Helper()
	code, _, errOut := e.run("tok\n", append([]string{"login", "--token"}, e.flags()...)...)
	if code != 0 {
		e.t.Fatalf("login: %d %s", code, errOut)
	}
}

func (e *ienv) flags() []string {
	return []string{"--server", e.server, "--config", filepath.Join(e.cfgDir, "config.json"), "--store", "file", "--store-file", e.store}
}

func (e *ienv) run(stdin string, args ...string) (int, string, string) {
	var out, errb bytes.Buffer
	code := run(context.Background(), args, os.Getenv, strings.NewReader(stdin), &out, &errb)
	if id, err := state.NewReader(filepath.Join(e.repo, ".git"), "").CloneID(); err == nil && id != "" {
		e.seen = id
	}
	return code, out.String(), errb.String()
}

func (e *ienv) install(extra ...string) (int, string, string) {
	args := append([]string{"install", "--repo", e.repo, "--rig", filepath.Join(e.bin, "rig")}, e.flags()...)
	return e.run("", append(args, extra...)...)
}

func (e *ienv) systemctlCalls() []string {
	b, _ := os.ReadFile(e.calls)
	s := strings.TrimSpace(string(b))
	if s == "" {
		return nil
	}
	return strings.Split(s, "\n")
}

func (e *ienv) unit(suffix string) string {
	canon, err := install.CanonicalRepo(e.repo)
	if err != nil {
		e.t.Fatal(err)
	}
	return filepath.Join(e.home, ".config", "systemd", "user", "rig-relay-"+install.ID(canon)+suffix)
}

func (e *ienv) id() string {
	canon, _ := install.CanonicalRepo(e.repo)
	return install.ID(canon)
}

func (e *ienv) noUnits() {
	e.t.Helper()
	if _, err := os.Stat(filepath.Join(e.home, ".config")); err == nil {
		e.t.Errorf("files were written under HOME")
	}
	if c := e.systemctlCalls(); len(c) != 0 {
		e.t.Errorf("systemctl called: %v", c)
	}
}

// machineUnit is the one service's unit.
func (e *ienv) machineUnit() string {
	return filepath.Join(e.home, ".config", "systemd", "user", "rig-relay-machine.service")
}

func (e *ienv) machineFile() machine.File {
	e.t.Helper()
	f, err := machine.Load(filepath.Join(e.cfgDir, "machine.json"))
	if err != nil {
		e.t.Fatal(err)
	}
	return f
}

// records are machine.json's records of repo.
func (e *ienv) records() (out []machine.Repo) {
	e.t.Helper()
	canon, err := install.AbsRepo(e.repo)
	if err != nil {
		e.t.Fatal(err)
	}
	for _, r := range e.machineFile().Repos {
		if r.Path == canon || r.CommonDir == filepath.Join(canon, ".git") {
			out = append(out, r)
		}
	}
	return out
}

func (e *ienv) record() machine.Repo {
	e.t.Helper()
	r := e.records()
	if len(r) != 1 {
		e.t.Fatalf("records of the repo: %+v", r)
	}
	return r[0]
}

// checkOff asserts that the repo is recorded as off and nowhere as on.
func (e *ienv) checkOff() {
	e.t.Helper()
	r := e.records()
	if len(r) == 0 {
		e.t.Error("the repo is not recorded as off")
	}
	for _, one := range r {
		if one.On {
			e.t.Errorf("the repo is still on: %+v", one)
		}
	}
}

// allowRepo adds the rule install would, so that status asks the server.
func (e *ienv) allowRepo() {
	e.t.Helper()
	if code, _, errOut := e.run("", "allow", "github.com/Org/Repo", "--server", e.server, "--team", "t1", "--config", filepath.Join(e.cfgDir, "config.json")); code != 0 {
		e.t.Fatalf("allow: %d %s", code, errOut)
	}
}

func eq(t *testing.T, got, want []string) {
	t.Helper()
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("got %q want %q", got, want)
	}
}

func TestInstallLoop(t *testing.T) { // AC1, AC2 (quoting in the file), AC6
	e := newIenv(t)
	e.login()
	code, out, errOut := e.install("--interval", "5s")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	svc := e.machineUnit()
	if !strings.Contains(out, svc) {
		t.Errorf("stdout %q does not name %s", out, svc)
	}
	b, err := os.ReadFile(svc)
	if err != nil {
		t.Fatal(err)
	}
	txt := string(b)
	for _, w := range []string{`Environment="PATH=` + e.bin + `"`, "Restart=on-failure", "WantedBy=default.target", `"serve"`, `"--interval" "5s"`, `"--rig" "` + filepath.Join(e.bin, "rig") + `"`} {
		if !strings.Contains(txt, w) {
			t.Errorf("service lacks %q:\n%s", w, txt)
		}
	}
	eq(t, e.systemctlCalls(), []string{"systemctl --user daemon-reload", "systemctl --user enable rig-relay-machine.service", "systemctl --user restart rig-relay-machine.service", "systemctl --user is-active rig-relay-machine.service"})
	if !strings.Contains(errOut, "loginctl enable-linger tester") {
		t.Errorf("no linger advice: %q", errOut)
	}
	if _, err := os.Stat(filepath.Join(e.bin, "loginctl-ran")); err == nil {
		t.Error("loginctl ran")
	}
}

func TestInstallLingerPresent(t *testing.T) { // AC6
	e := newIenv(t)
	e.login()
	if err := os.WriteFile(filepath.Join(e.linger, "tester"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	code, _, errOut := e.install()
	if code != 0 || strings.Contains(errOut, "enable-linger") {
		t.Fatalf("exit %d stderr %q", code, errOut)
	}
}

func TestInstallRefusesNewlineRepo(t *testing.T) { // AC2
	e := newIenv(t)
	e.login()
	e.repo = filepath.Join(filepath.Dir(e.repo), "a\nb")
	if err := os.MkdirAll(e.repo, 0o755); err != nil {
		t.Fatal(err)
	}
	if code, _, _ := e.install(); code != 1 {
		t.Fatalf("exit %d", code)
	}
	e.noUnits()
}

func TestInstallNoCredential(t *testing.T) { // AC4
	e := newIenv(t)
	code, out, errOut := e.install()
	if code != 4 || !strings.Contains(out, "sign_in_required") {
		t.Fatalf("exit %d: %s %s", code, out, errOut)
	}
	e.noUnits()
}

func TestInstallKeychainFailureSuggestsFile(t *testing.T) { // AC4
	e := newIenv(t)
	// PATH holds only the fakes, so no keychain tool exists and opening fails.
	args := []string{"install", "--repo", e.repo, "--rig", filepath.Join(e.bin, "rig"), "--server", e.server,
		"--config", filepath.Join(e.cfgDir, "config.json"), "--store", "keychain"}
	code, _, errOut := e.run("", args...)
	if code != 1 || !strings.Contains(errOut, "--store file") {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	e.noUnits()
}

func TestInstallRig(t *testing.T) { // AC5
	e := newIenv(t)
	e.login()
	if err := os.Remove(filepath.Join(e.bin, "rig")); err != nil {
		t.Fatal(err)
	}
	args := append([]string{"install", "--repo", e.repo}, e.flags()...)
	code, _, errOut := e.run("", args...)
	if code != 1 || !strings.Contains(errOut, "rig not found in PATH; pass --rig") {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	e.noUnits()

	if err := os.MkdirAll(filepath.Join(e.cfgDir, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	e.write(filepath.Join(e.cfgDir, "bin", "rig"), ienvRig)
	wd, _ := os.Getwd()
	if err := os.Chdir(e.cfgDir); err != nil {
		t.Fatal(err)
	}
	defer os.Chdir(wd)
	args = append([]string{"install", "--repo", e.repo, "--rig", "./bin/rig"}, e.flags()...)
	if code, _, errOut := e.run("", args...); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	b, _ := os.ReadFile(e.machineUnit())
	cwd, _ := os.Getwd()
	if !strings.Contains(string(b), `"--rig" "`+filepath.Join(cwd, "bin", "rig")+`"`) {
		t.Errorf("rig not absolute:\n%s", b)
	}
}

func TestUninstall(t *testing.T) { // AC8
	e := newIenv(t)
	e.installed()
	state := filepath.Join(e.repo, ".git", "rig-relay")
	if err := os.WriteFile(e.calls, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	code, _, errOut := e.uninstall()
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	eq(t, e.systemctlCalls(), nil)
	e.checkOff()
	code, _, errOut = e.run("", append([]string{"uninstall"}, e.flags()...)...)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	eq(t, e.systemctlCalls(), []string{"systemctl --user is-active rig-relay-machine.service", "systemctl --user disable --now rig-relay-machine.service"})
	if _, err := os.Stat(e.machineUnit()); err == nil {
		t.Error("the unit survived")
	}
	for _, p := range []string{e.store, state, filepath.Join(e.cfgDir, "machine.json")} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("%s was removed: %v", p, err)
		}
	}
	code, out, _ := e.run("", append([]string{"uninstall"}, e.flags()...)...)
	if code != 0 || !strings.Contains(out, "not installed") {
		t.Fatalf("second uninstall: %d %q", code, out)
	}
}

func TestInstallSystemctlFails(t *testing.T) { // AC9
	e := newIenv(t)
	e.login()
	e.write(e.failFile, "")
	code, _, errOut := e.install()
	if code != 1 || !strings.Contains(errOut, "systemctl --user daemon-reload") || !strings.Contains(errOut, "boom-stderr") {
		t.Fatalf("exit %d: %s", code, errOut)
	}
}

func TestInstallUnsupportedOS(t *testing.T) { // AC10
	e := newIenv(t)
	e.login()
	for _, goos := range []string{"windows", "freebsd"} {
		installGOOS = goos
		code, _, errOut := e.install()
		if code != 1 || !strings.Contains(errOut, "install is not supported on "+goos) {
			t.Errorf("%s install: %d %s", goos, code, errOut)
		}
		code, _, errOut = e.run("", "uninstall", "--repo", e.repo)
		if code != 1 || !strings.Contains(errOut, "install is not supported on "+goos) {
			t.Errorf("%s uninstall: %d %s", goos, code, errOut)
		}
	}
	e.noUnits()
}

func TestInstallUsage(t *testing.T) { // AC11
	e := newIenv(t)
	_, out, _ := e.run("", "help")
	if !strings.Contains(out, "install [--repo DIR]") || !strings.Contains(out, "uninstall [--repo DIR]") {
		t.Errorf("usage lacks install/uninstall:\n%s", out)
	}
	for _, args := range [][]string{{"install", "--repo", e.repo}, {"uninstall", "--repo", ""}} {
		if code, _, _ := e.run("", args...); code != 2 {
			t.Errorf("%v: exit %d", args, code)
		}
	}
}

func TestInstallTwiceRestarts(t *testing.T) { // AC7, A2
	e := newIenv(t)
	e.login()
	if code, _, errOut := e.install("--interval", "5s"); code != 0 {
		t.Fatalf("%d %s", code, errOut)
	}
	if err := os.WriteFile(e.calls, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if code, _, errOut := e.install("--interval", "9s"); code != 0 {
		t.Fatalf("%d %s", code, errOut)
	}
	eq(t, e.systemctlCalls(), []string{"systemctl --user daemon-reload", "systemctl --user enable rig-relay-machine.service", "systemctl --user restart rig-relay-machine.service", "systemctl --user is-active rig-relay-machine.service"})
	b, _ := os.ReadFile(e.machineUnit())
	if !strings.Contains(string(b), `"--interval" "9s"`) {
		t.Errorf("new interval not written:\n%s", b)
	}
}

func TestInstallEnvServerWrittenToUnit(t *testing.T) { // A1
	e := newIenv(t)
	e.login()
	t.Setenv("RIGHQ_RELAY_SERVER", e.server)
	t.Setenv("RIGHQ_RELAY_INTERVAL", "7s")
	args := []string{"install", "--repo", e.repo, "--rig", filepath.Join(e.bin, "rig"),
		"--config", filepath.Join(e.cfgDir, "config.json"), "--store", "file", "--store-file", e.store}
	if code, _, errOut := e.run("", args...); code != 0 {
		t.Fatalf("%d %s", code, errOut)
	}
	b, _ := os.ReadFile(e.machineUnit())
	for _, w := range []string{`"--interval" "7s"`, `"--config" "`} {
		if !strings.Contains(string(b), w) {
			t.Errorf("unit lacks %s:\n%s", w, b)
		}
	}
	// The server and its store are in machine.json, which the service reads.
	if st := e.machineFile().Stores[e.server]; st.Kind != "file" || st.File == "" || e.record().Server != e.server {
		t.Errorf("machine.json: %+v", e.machineFile())
	}
}

func TestInstallWritesCanonicalPaths(t *testing.T) { // f-3cgq
	e := newIenv(t)
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(e.cfgDir, link); err != nil {
		t.Fatal(err)
	}
	e.store = filepath.Join(link, "creds.json")
	e.login()
	args := []string{"install", "--repo", e.repo, "--rig", filepath.Join(e.bin, "rig"), "--server", e.server,
		"--config", filepath.Join(link, "config.json"), "--store", "file", "--store-file", e.store}
	if code, _, errOut := e.run("", args...); code != 0 {
		t.Fatalf("%d %s", code, errOut)
	}
	real, _ := filepath.EvalSymlinks(e.cfgDir)
	b, _ := os.ReadFile(e.machineUnit())
	if w := `"--config" "` + filepath.Join(real, "config.json") + `"`; !strings.Contains(string(b), w) {
		t.Errorf("unit lacks %s:\n%s", w, b)
	}
	if got := e.machineFile().Stores[e.server].File; got != filepath.Join(real, "creds.json") {
		t.Errorf("recorded store file %q", got)
	}
	if strings.Contains(string(b), link) {
		t.Errorf("unit carries the symlink path:\n%s", b)
	}
}

func TestUninstallDeletedCloneUnderSymlink(t *testing.T) { // f-37kc
	e := newIenv(t)
	e.login()
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(filepath.Dir(e.repo), link); err != nil {
		t.Fatal(err)
	}
	e.repo = filepath.Join(link, filepath.Base(e.repo))
	if code, _, errOut := e.install(); code != 0 {
		t.Fatalf("%d %s", code, errOut)
	}
	if err := os.RemoveAll(e.repo); err != nil {
		t.Fatal(err)
	}
	code, out, errOut := e.run("", append([]string{"uninstall", "--repo", e.repo}, e.flags()...)...)
	if code != 0 || !strings.Contains(out, "service token revoked") {
		t.Fatalf("exit %d out %q err %q", code, out, errOut)
	}
	e.checkOff()
}

func TestInstallEnvironment(t *testing.T) { // AC5
	withHostname(t, "box.lan", nil)
	for _, tc := range []struct {
		name   string
		args   []string
		setenv string
		cfg    string
		line   string
		pinned bool
	}{
		{"flag", []string{"--environment", "homelab"}, "", "", "environment: homelab (from flag)\n", true},
		{"variable", nil, "homelab", "", "environment: homelab (from RIGHQ_RELAY_ENVIRONMENT)\n", true},
		{"hostname", nil, "", "", "environment: box (from hostname)\n", false},
		{"config", nil, "", `{"environment":"homelab"}`, "environment: homelab (from config)\n", false},
	} {
		e := newIenv(t)
		e.login()
		if tc.cfg != "" {
			e.write(filepath.Join(e.cfgDir, "config.json"), tc.cfg)
		}
		args := append([]string{"install", "--repo", e.repo, "--rig", filepath.Join(e.bin, "rig")}, e.flags()...)
		var out, errb bytes.Buffer
		getenv := func(k string) string {
			if k == "RIGHQ_RELAY_ENVIRONMENT" {
				return tc.setenv
			}
			return os.Getenv(k)
		}
		if code := run(context.Background(), append(args, tc.args...), getenv, strings.NewReader(""), &out, &errb); code != 0 {
			t.Fatalf("%s: exit %d: %s", tc.name, code, errb.String())
		}
		if !strings.HasPrefix(out.String(), tc.line) {
			t.Errorf("%s: stdout %q", tc.name, out.String())
		}
		want := ""
		if tc.pinned {
			want = "homelab"
		}
		if got := e.record().Environment; got != want {
			t.Errorf("%s: recorded environment %q, want %q", tc.name, got, want)
		}
		if b, _ := os.ReadFile(e.machineUnit()); !strings.Contains(string(b), "--config") {
			t.Errorf("%s: unit lacks --config:\n%s", tc.name, b)
		}
	}
}

func TestInstallEnvironmentNone(t *testing.T) { // AC5
	withHostname(t, "", errors.New("x"))
	e := newIenv(t)
	e.login()
	code, out, _ := e.install()
	if code != 0 || !strings.HasPrefix(out, "environment: none\n") {
		t.Fatalf("exit %d stdout %q", code, out)
	}
}

func TestInstallEnvironmentControlCharRefused(t *testing.T) { // AC5
	e := newIenv(t)
	e.login()
	if code, _, _ := e.install("--environment", "a\tb"); code == 0 {
		t.Fatal("accepted")
	}
	e.noUnits()
}

func TestInstallRefusesBadEnvironmentExit2(t *testing.T) { // AC1
	for _, v := range []string{"", strings.Repeat("a", 129), "a\x00b"} {
		e := newIenv(t)
		e.login()
		cfg := filepath.Join(e.cfgDir, "config.json")
		body, _ := json.Marshal(map[string]string{"environment": v})
		if err := os.WriteFile(cfg, body, 0o600); err != nil {
			t.Fatal(err)
		}
		if code, _, errOut := e.install(); code != 2 || !strings.Contains(errOut, "environment") {
			t.Errorf("%q: exit %d: %s", v, code, errOut)
		}
		e.noUnits()
	}
}

func TestInstallRefusesRawInvalidUTF8Environment(t *testing.T) { // AC3
	e := newIenv(t)
	e.login()
	e.write(filepath.Join(e.cfgDir, "config.json"), "{\"environment\":\"a\xffb\"}")
	if code, _, errOut := e.install(); code != 2 || !strings.Contains(errOut, "environment") {
		t.Errorf("exit %d: %s", code, errOut)
	}
	e.noUnits()
}
