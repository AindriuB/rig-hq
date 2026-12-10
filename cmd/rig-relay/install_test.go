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
	svc := e.unit(".service")
	if !strings.Contains(out, svc) {
		t.Errorf("stdout %q does not name %s", out, svc)
	}
	b, err := os.ReadFile(svc)
	if err != nil {
		t.Fatal(err)
	}
	txt := string(b)
	for _, w := range []string{`Environment="PATH=` + e.bin + `"`, "Restart=on-failure", "WantedBy=default.target", `"--interval" "5s"`, `my repo%%1$$x`, `"--rig" "` + filepath.Join(e.bin, "rig") + `"`} {
		if !strings.Contains(txt, w) {
			t.Errorf("service lacks %q:\n%s", w, txt)
		}
	}
	eq(t, e.systemctlCalls(), []string{"systemctl --user daemon-reload", "systemctl --user enable rig-relay-" + e.id() + ".service", "systemctl --user restart rig-relay-" + e.id() + ".service", "systemctl --user is-active rig-relay-" + e.id() + ".service"})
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

func TestInstallTimer(t *testing.T) { // AC3
	e := newIenv(t)
	e.login()
	if code, _, errOut := e.install("--timer", "15m"); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	b, _ := os.ReadFile(e.unit(".service"))
	if !strings.Contains(string(b), "Type=oneshot") || !strings.Contains(string(b), `"--once"`) {
		t.Errorf("service:\n%s", b)
	}
	tb, err := os.ReadFile(e.unit(".timer"))
	if err != nil || !strings.Contains(string(tb), "OnUnitActiveSec=900s") {
		t.Errorf("timer: %v\n%s", err, tb)
	}
	eq(t, e.systemctlCalls(), []string{"systemctl --user daemon-reload", "systemctl --user enable rig-relay-" + e.id() + ".timer", "systemctl --user restart rig-relay-" + e.id() + ".timer", "systemctl --user is-active rig-relay-" + e.id() + ".timer"})
}

func TestInstallTimerBad(t *testing.T) { // AC3
	for _, args := range [][]string{{"--timer", "15m", "--interval", "1m"}, {"--timer", "30s"}, {"--timer", "bogus"}} {
		e := newIenv(t)
		e.login()
		if code, _, _ := e.install(args...); code != 2 {
			t.Errorf("%v: exit %d", args, code)
		}
		e.noUnits()
	}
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
	b, _ := os.ReadFile(e.unit(".service"))
	cwd, _ := os.Getwd()
	if !strings.Contains(string(b), `"--rig" "`+filepath.Join(cwd, "bin", "rig")+`"`) {
		t.Errorf("rig not absolute:\n%s", b)
	}
}

func TestInstallTwiceAndModeSwitch(t *testing.T) { // AC7
	e := newIenv(t)
	e.login()
	for i := 0; i < 2; i++ {
		if code, _, errOut := e.install("--interval", "5s"); code != 0 {
			t.Fatalf("round %d exit %d: %s", i, code, errOut)
		}
	}
	if code, _, errOut := e.install("--timer", "15m"); code != 0 {
		t.Fatalf("timer: %d %s", code, errOut)
	}
	if _, err := os.Stat(e.unit(".timer")); err != nil {
		t.Fatal(err)
	}
	if code, _, errOut := e.install(); code != 0 {
		t.Fatalf("loop: %d %s", code, errOut)
	}
	if _, err := os.Stat(e.unit(".timer")); err == nil {
		t.Error("timer file survived the switch to loop mode")
	}
	calls := strings.Join(e.systemctlCalls(), "\n")
	if !strings.Contains(calls, "disable --now rig-relay-"+e.id()+".timer") {
		t.Errorf("timer not disabled:\n%s", calls)
	}
	b, _ := os.ReadFile(e.unit(".service"))
	if strings.Contains(string(b), "Type=oneshot") {
		t.Errorf("service still oneshot")
	}
}

func TestUninstall(t *testing.T) { // AC8
	e := newIenv(t)
	e.login()
	if code, _, errOut := e.install("--timer", "15m"); code != 0 {
		t.Fatalf("%d %s", code, errOut)
	}
	state := filepath.Join(e.repo, ".git", "rig-relay")
	if err := os.MkdirAll(state, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(e.calls, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	code, _, errOut := e.run("", append([]string{"uninstall", "--repo", e.repo}, e.flags()...)...)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	id := e.id()
	eq(t, e.systemctlCalls(), []string{
		"systemctl --user disable --now rig-relay-" + id + ".timer",
		"systemctl --user disable --now rig-relay-" + id + ".service",
		"systemctl --user daemon-reload"})
	for _, s := range []string{".service", ".timer"} {
		if _, err := os.Stat(e.unit(s)); err == nil {
			t.Errorf("%s survived", s)
		}
	}
	for _, p := range []string{e.store, state} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("%s was removed: %v", p, err)
		}
	}
	code, out, _ := e.run("", append([]string{"uninstall", "--repo", e.repo}, e.flags()...)...)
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
	if !strings.Contains(out, "install --repo") || !strings.Contains(out, "uninstall --repo") {
		t.Errorf("usage lacks install/uninstall:\n%s", out)
	}
	for _, args := range [][]string{{"install"}, {"uninstall"}} {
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
	eq(t, e.systemctlCalls(), []string{"systemctl --user stop rig-relay-" + e.id() + ".service", "systemctl --user daemon-reload", "systemctl --user enable rig-relay-" + e.id() + ".service", "systemctl --user restart rig-relay-" + e.id() + ".service", "systemctl --user is-active rig-relay-" + e.id() + ".service"})
	b, _ := os.ReadFile(e.unit(".service"))
	if !strings.Contains(string(b), `"--interval" "9s"`) {
		t.Errorf("new interval not written:\n%s", b)
	}
}

func TestInstallModeSwitchCalls(t *testing.T) { // AC7, A2
	e := newIenv(t)
	e.login()
	id := e.id()
	if code, _, errOut := e.install("--interval", "5s"); code != 0 {
		t.Fatalf("%d %s", code, errOut)
	}
	os.WriteFile(e.calls, nil, 0o644)
	if code, _, errOut := e.install("--timer", "15m"); code != 0 {
		t.Fatalf("%d %s", code, errOut)
	}
	eq(t, e.systemctlCalls(), []string{"systemctl --user stop rig-relay-" + id + ".service", "systemctl --user disable --now rig-relay-" + id + ".service", "systemctl --user daemon-reload",
		"systemctl --user enable rig-relay-" + id + ".timer", "systemctl --user restart rig-relay-" + id + ".timer", "systemctl --user is-active rig-relay-" + id + ".timer"})
	os.WriteFile(e.calls, nil, 0o644)
	if code, _, errOut := e.install("--interval", "5s"); code != 0 {
		t.Fatalf("%d %s", code, errOut)
	}
	eq(t, e.systemctlCalls(), []string{"systemctl --user stop rig-relay-" + id + ".timer", "systemctl --user stop rig-relay-" + id + ".service", "systemctl --user disable --now rig-relay-" + id + ".timer", "systemctl --user stop rig-relay-" + id + ".service", "systemctl --user daemon-reload",
		"systemctl --user enable rig-relay-" + id + ".service", "systemctl --user restart rig-relay-" + id + ".service", "systemctl --user is-active rig-relay-" + id + ".service"})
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
	b, _ := os.ReadFile(e.unit(".service"))
	for _, w := range []string{`"--server" "` + e.server + `"`, `"--interval" "7s"`, `"--store" "file"`, `"--store-file" "`, `"--config" "`} {
		if !strings.Contains(string(b), w) {
			t.Errorf("unit lacks %s:\n%s", w, b)
		}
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
	b, _ := os.ReadFile(e.unit(".service"))
	for _, w := range []string{`"--store-file" "` + filepath.Join(real, "creds.json") + `"`, `"--config" "` + filepath.Join(real, "config.json") + `"`} {
		if !strings.Contains(string(b), w) {
			t.Errorf("unit lacks %s:\n%s", w, b)
		}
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
	svc := e.unit(".service")
	if err := os.RemoveAll(e.repo); err != nil {
		t.Fatal(err)
	}
	code, out, errOut := e.run("", "uninstall", "--repo", e.repo)
	if code != 0 || strings.Contains(out, "not installed") {
		t.Fatalf("exit %d out %q err %q", code, out, errOut)
	}
	if _, err := os.Stat(svc); err == nil {
		t.Error("unit survived")
	}
}

func TestInstallEnvironment(t *testing.T) { // AC5
	withHostname(t, "box.lan", nil)
	for _, tc := range []struct {
		name   string
		args   []string
		setenv string
		cfg    string
		line   string
		inUnit bool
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
		b, _ := os.ReadFile(e.unit(".service"))
		if got := strings.Contains(string(b), `"--environment" "homelab"`); got != tc.inUnit {
			t.Errorf("%s: unit has --environment=%v:\n%s", tc.name, got, b)
		}
		if !tc.inUnit && strings.Contains(string(b), "--environment") {
			t.Errorf("%s: unit:\n%s", tc.name, b)
		}
		if tc.name == "config" && !strings.Contains(string(b), "--config") {
			t.Errorf("config: unit lacks --config:\n%s", b)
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
