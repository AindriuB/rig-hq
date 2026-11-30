package install

import (
	"bytes"
	"context"
	"encoding/xml"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// fakeLaunchctl puts a launchctl on PATH that logs its arguments, one command
// per line, and fails as configured. It returns the log path.
func fakeLaunchctl(t *testing.T, bootoutErr, bootstrapErr string) string {
	t.Helper()
	return fakeLaunchctlFull(t, bootoutErr, bootstrapErr, false, "")
}

// fakeLaunchctlFull also scripts `print` (exit 113 when printFails) and the
// output of `print-disabled`.
func fakeLaunchctlFull(t *testing.T, bootoutErr, bootstrapErr string, printFails bool, disabledOut string) string {
	t.Helper()
	printExit := 0
	if printFails {
		printExit = 113
	}
	dir := t.TempDir()
	log := filepath.Join(dir, "calls.log")
	script := fmt.Sprintf(`#!/bin/sh
echo "$@" >> %q
case "$1" in
bootout) if [ -n %q ]; then echo %q >&2; exit 3; fi;;
bootstrap) if [ -n %q ]; then echo %q >&2; exit 5; fi;;
print) exit %d;;
print-disabled) printf '%%s\n' %q;;
esac
exit 0
`, log, bootoutErr, bootoutErr, bootstrapErr, bootstrapErr, printExit, disabledOut)
	if err := os.WriteFile(filepath.Join(dir, "launchctl"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	oldCtl, old := launchctlPath, launchdUID
	launchctlPath = filepath.Join(dir, "launchctl")
	launchdUID = func() int { return 501 }
	t.Cleanup(func() { launchctlPath, launchdUID = oldCtl, old })
	return log
}

func calls(t *testing.T, log string) []string {
	b, _ := os.ReadFile(log)
	return strings.Split(strings.TrimSpace(string(b)), "\n")
}

func launchEnv(home string) (Env, *bytes.Buffer, *bytes.Buffer) {
	var o, e bytes.Buffer
	return Env{Getenv: func(k string) string {
		if k == "HOME" {
			return home
		}
		return ""
	}, Stdout: &o, Stderr: &e}, &o, &e
}

// parsePlist flattens the top-level dict into key -> raw value tokens.
func parsePlist(t *testing.T, data []byte) map[string]any {
	t.Helper()
	d := xml.NewDecoder(bytes.NewReader(data))
	var parseVal func(start xml.StartElement) any
	parseVal = func(start xml.StartElement) any {
		switch start.Name.Local {
		case "true":
			d.Skip()
			return true
		case "false":
			d.Skip()
			return false
		case "string", "integer":
			var s string
			if err := d.DecodeElement(&s, &start); err != nil {
				t.Fatal(err)
			}
			if start.Name.Local == "integer" {
				return "int:" + s
			}
			return s
		case "array":
			var out []any
			for {
				tok, err := d.Token()
				if err != nil {
					t.Fatal(err)
				}
				if se, ok := tok.(xml.StartElement); ok {
					out = append(out, parseVal(se))
				} else if _, ok := tok.(xml.EndElement); ok {
					return out
				}
			}
		case "dict":
			m := map[string]any{}
			var k string
			for {
				tok, err := d.Token()
				if err != nil {
					t.Fatal(err)
				}
				switch x := tok.(type) {
				case xml.StartElement:
					if x.Name.Local == "key" {
						if err := d.DecodeElement(&k, &x); err != nil {
							t.Fatal(err)
						}
					} else {
						m[k] = parseVal(x)
					}
				case xml.EndElement:
					return m
				}
			}
		}
		t.Fatalf("unknown element %s", start.Name.Local)
		return nil
	}
	for {
		tok, err := d.Token()
		if err != nil {
			t.Fatal(err)
		}
		if se, ok := tok.(xml.StartElement); ok && se.Name.Local == "dict" {
			return parseVal(se).(map[string]any)
		}
	}
}

func TestLaunchdInstall(t *testing.T) {
	log := fakeLaunchctl(t, "", "")
	home := t.TempDir()
	env, out, _ := launchEnv(home)
	repo := `/tmp/T/a&b<c>"d`
	s := Spec{Repo: repo, RigRelay: "/x/rig-relay", Rig: "/x/rig", Path: t.TempDir(), Interval: "5s", Server: "http://s", Store: "file", StoreFile: "/f"}
	p, err := For("darwin")
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Install(context.Background(), s, env); err != nil {
		t.Fatal(err)
	}
	id := ID(repo)
	label := labelPrefix + id
	plist := filepath.Join(home, "Library/LaunchAgents", label+".plist")
	want := []string{"bootout gui/501/" + label, "bootstrap gui/501 " + plist, "print gui/501/" + label, "print-disabled gui/501"}
	if got := calls(t, log); !reflect.DeepEqual(got, want) {
		t.Fatalf("launchctl calls %q want %q", got, want)
	}
	data, err := os.ReadFile(plist)
	if err != nil {
		t.Fatal(err)
	}
	m := parsePlist(t, data)
	if m["Label"] != label {
		t.Errorf("Label %v", m["Label"])
	}
	var args []string
	for _, a := range m["ProgramArguments"].([]any) {
		args = append(args, a.(string))
	}
	if w := append([]string{s.RigRelay}, Args(s)...); !reflect.DeepEqual(args, w) {
		t.Errorf("args %q want %q", args, w)
	}
	if args[3] != repo {
		t.Errorf("repo did not round-trip: %q", args[3])
	}
	if m["RunAtLoad"] != true {
		t.Errorf("RunAtLoad %v", m["RunAtLoad"])
	}
	if ka, ok := m["KeepAlive"].(map[string]any); !ok || ka["SuccessfulExit"] != false {
		t.Errorf("KeepAlive %v", m["KeepAlive"])
	}
	if env := m["EnvironmentVariables"].(map[string]any); env["PATH"] != "/x:/usr/bin:/bin:/usr/sbin:/sbin" {
		t.Errorf("PATH %v", env)
	}
	lf := filepath.Join(home, "Library/Logs/rig-relay", id+".log")
	if m["StandardOutPath"] != lf || m["StandardErrorPath"] != lf {
		t.Errorf("log paths %v %v", m["StandardOutPath"], m["StandardErrorPath"])
	}
	if st, err := os.Stat(filepath.Dir(lf)); err != nil || !st.IsDir() {
		t.Errorf("log dir not created: %v", err)
	}
	if strings.Contains(out.String(), "keychain") {
		t.Errorf("file store printed keychain advice: %s", out)
	}
}

func TestLaunchdTimer(t *testing.T) {
	fakeLaunchctl(t, "", "")
	home := t.TempDir()
	env, _, _ := launchEnv(home)
	s := Spec{Repo: "/r", RigRelay: "/x/rig-relay", Rig: "/x/rig", Path: "/bin", Timer: 15 * time.Minute, Store: "file"}
	if err := (launchd{}).Install(context.Background(), s, env); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(plistPath(home, ID("/r")))
	m := parsePlist(t, data)
	if m["StartInterval"] != "int:900" {
		t.Errorf("StartInterval %v", m["StartInterval"])
	}
	if _, ok := m["KeepAlive"]; ok {
		t.Error("timer plist has KeepAlive")
	}
	args := m["ProgramArguments"].([]any)
	if !reflect.DeepEqual(args[len(args)-1], "--once") && !strings.Contains(string(data), "<string>--once</string>") {
		t.Errorf("no --once: %v", args)
	}
}

func TestLaunchdReinstallReloads(t *testing.T) {
	log := fakeLaunchctl(t, "", "")
	home := t.TempDir()
	env, _, _ := launchEnv(home)
	s := Spec{Repo: "/r", RigRelay: "/x/rig-relay", Rig: "/x/rig", Path: "/bin", Interval: "5s", Store: "file"}
	for _, iv := range []string{"5s", "9s"} {
		s.Interval = iv
		if err := (launchd{}).Install(context.Background(), s, env); err != nil {
			t.Fatal(err)
		}
	}
	got := calls(t, log)
	if len(got) != 8 || !strings.HasPrefix(got[0], "bootout") || !strings.HasPrefix(got[1], "bootstrap") || !strings.HasPrefix(got[4], "bootout") || !strings.HasPrefix(got[5], "bootstrap") {
		t.Fatalf("calls %q", got)
	}
	data, _ := os.ReadFile(plistPath(home, ID("/r")))
	if !strings.Contains(string(data), "<string>9s</string>") {
		t.Error("new interval not written")
	}
	// mode switch loop -> timer drops KeepAlive and boots out the old agent first
	s.Timer = time.Minute
	if err := (launchd{}).Install(context.Background(), s, env); err != nil {
		t.Fatal(err)
	}
	got = calls(t, log)
	if len(got) != 12 || !strings.HasPrefix(got[8], "bootout") {
		t.Fatalf("calls %q", got)
	}
	data, _ = os.ReadFile(plistPath(home, ID("/r")))
	if strings.Contains(string(data), "KeepAlive") {
		t.Error("KeepAlive left after switch to timer")
	}
}

func TestLaunchdFailures(t *testing.T) {
	fakeLaunchctl(t, "Boot-out failed: 3: No such process (service not loaded)", "")
	env, _, _ := launchEnv(t.TempDir())
	s := Spec{Repo: "/r", RigRelay: "/x/rig-relay", Rig: "/x/rig", Path: "/bin", Store: "file"}
	if err := (launchd{}).Install(context.Background(), s, env); err != nil {
		t.Fatalf("not-loaded bootout failed install: %v", err)
	}
	fakeLaunchctl(t, "", "Bootstrap failed: 5: Input/output error")
	err := (launchd{}).Install(context.Background(), s, env)
	if err == nil || !strings.Contains(err.Error(), "launchctl bootstrap gui/501") || !strings.Contains(err.Error(), "Bootstrap failed: 5") {
		t.Fatalf("bootstrap err = %v", err)
	}
	fakeLaunchctl(t, "permission denied", "")
	if err := (launchd{}).Install(context.Background(), s, env); err == nil {
		t.Fatal("other bootout failure ignored")
	}
}

func TestLaunchdUninstall(t *testing.T) {
	log := fakeLaunchctl(t, "", "")
	home := t.TempDir()
	env, out, _ := launchEnv(home)
	if err := (launchd{}).Uninstall(context.Background(), "/r", env); err != nil || strings.TrimSpace(out.String()) != "not installed" {
		t.Fatalf("err %v out %q", err, out)
	}
	if _, err := os.Stat(log); err == nil {
		t.Fatal("launchctl ran with nothing installed")
	}
	s := Spec{Repo: "/r", RigRelay: "/x/rig-relay", Rig: "/x/rig", Path: "/bin", Store: "file"}
	if err := (launchd{}).Install(context.Background(), s, env); err != nil {
		t.Fatal(err)
	}
	store := filepath.Join(home, "store.json")
	state := filepath.Join(home, "state")
	os.WriteFile(store, []byte("{}"), 0o600)
	os.MkdirAll(state, 0o755)
	lf := logPath(home, ID("/r"))
	os.WriteFile(lf, []byte("x"), 0o644)
	if err := (launchd{}).Uninstall(context.Background(), "/r", env); err != nil {
		t.Fatal(err)
	}
	if exists(plistPath(home, ID("/r"))) {
		t.Error("plist remains")
	}
	for _, p := range []string{store, state, lf} {
		if !exists(p) {
			t.Errorf("%s removed", p)
		}
	}
	c := calls(t, log)
	if last := c[len(c)-1]; last != "bootout gui/501/"+labelPrefix+ID("/r") {
		t.Errorf("last call %q", last)
	}
}

func TestLaunchdAdvice(t *testing.T) {
	fakeLaunchctl(t, "", "")
	env, out, errb := launchEnv(t.TempDir())
	s := Spec{Repo: "/r", RigRelay: "/x/rig-relay", Rig: "/x/rig", Path: "/bin", Store: "keychain"}
	if err := (launchd{}).Install(context.Background(), s, env); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "rig-relay run --once --repo /r") {
		t.Errorf("no keychain advice: %q", out)
	}
	if strings.Contains(out.String()+errb.String(), "loginctl") {
		t.Error("loginctl advice on darwin")
	}
}

func TestLaunchdUninstallLaunchctlMissing(t *testing.T) {
	home := t.TempDir()
	env, out, _ := launchEnv(home)
	repo := "/r"
	plist := plistPath(home, ID(repo))
	if err := os.MkdirAll(filepath.Dir(plist), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(plist, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	oldCtl := launchctlPath
	launchctlPath = filepath.Join(t.TempDir(), "absent")
	t.Cleanup(func() { launchctlPath = oldCtl })
	if err := (launchd{}).Uninstall(context.Background(), repo, env); err == nil {
		t.Fatal("uninstall succeeded with launchctl missing")
	}
	if _, err := os.Stat(plist); err != nil {
		t.Fatalf("plist removed: %v", err)
	}
	if strings.Contains(out.String(), "removed") {
		t.Fatalf("printed %q", out.String())
	}
}

func TestLaunchdBootoutEIOIsError(t *testing.T) {
	fakeLaunchctl(t, "Boot-out failed: 5: Input/output error", "")
	env, _, _ := launchEnv(t.TempDir())
	s := Spec{Repo: "/r", RigRelay: "/x/rig-relay", Rig: "/x/rig", Path: "/bin", Store: "file"}
	if err := (launchd{}).Install(context.Background(), s, env); err == nil {
		t.Fatal("EIO bootout swallowed")
	}
}

func TestAgentPath(t *testing.T) {
	gitDir := t.TempDir()
	other := t.TempDir()
	if err := os.WriteFile(filepath.Join(gitDir, "git"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(other, "git"), []byte("x"), 0o644); err != nil { // not executable
		t.Fatal(err)
	}
	s := Spec{Rig: "/x/rig", RigRelay: "/Users/u/bin/rig-relay", Path: "/Users/u/.cargo/bin:" + other + ":" + gitDir + ":/nonexistent"}
	if got, want := agentPath(s), "/x:/Users/u/bin:"+gitDir+":/usr/bin:/bin:/usr/sbin:/sbin"; got != want {
		t.Errorf("AC1 PATH %q want %q", got, want)
	}
	s.Path = "/Users/u/.cargo/bin:" + other
	if got, want := agentPath(s), "/x:/Users/u/bin:/usr/bin:/bin:/usr/sbin:/sbin"; got != want {
		t.Errorf("AC2 PATH %q want %q", got, want)
	}
	if x := xmlEscape("a&b"); x != "a&amp;b" {
		t.Errorf("escape %q", x)
	}
}

func TestLaunchdNotAllowed(t *testing.T) {
	s := Spec{Repo: "/r", RigRelay: "/x/rig-relay", Rig: "/x/rig", Path: "/bin", Store: "file"}
	label := labelPrefix + ID("/r")
	cases := map[string]struct {
		bootstrapErr string
		printFails   bool
		disabled     string
		wantErr      bool
		wantMsg      string
	}{
		"not loaded":       {printFails: true, wantErr: true},
		"disabled":         {disabled: `"` + label + `" => disabled`, wantErr: true},
		"disabled true":    {disabled: "\t\"" + label + "\" => true", wantErr: true},
		"other disabled":   {disabled: `"io.example.other" => disabled`},
		"enabled":          {disabled: `"` + label + `" => enabled`},
		"bootstrap failed": {bootstrapErr: "Bootstrap failed: 5: Input/output error", wantErr: true, wantMsg: "Bootstrap failed: 5"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			fakeLaunchctlFull(t, "", c.bootstrapErr, c.printFails, c.disabled)
			env, out, _ := launchEnv(t.TempDir())
			err := (launchd{}).Install(context.Background(), s, env)
			if !c.wantErr {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), "Login Items & Extensions") || !strings.Contains(err.Error(), label) || !strings.Contains(err.Error(), c.wantMsg) {
				t.Fatalf("err = %v", err)
			}
			if strings.Contains(out.String(), "installed") {
				t.Errorf("printed installed: %q", out)
			}
		})
	}
}

func TestLaunchdSuccessLines(t *testing.T) {
	fakeLaunchctl(t, "", "")
	env, out, _ := launchEnv(t.TempDir())
	s := Spec{Repo: "/r", RigRelay: "/x/rig-relay", Rig: "/x/rig", Path: "/bin", Store: "keychain"}
	if err := (launchd{}).Install(context.Background(), s, env); err != nil {
		t.Fatal(err)
	}
	for _, w := range []string{"installed ", "background activity", "approve keychain access"} {
		if !strings.Contains(out.String(), w) {
			t.Errorf("output lacks %q: %q", w, out)
		}
	}
}

func TestLaunchdEnvironmentArg(t *testing.T) {
	for _, tc := range []struct {
		env  string
		want bool
	}{{"homelab", true}, {"", false}} {
		fakeLaunchctl(t, "", "")
		home := t.TempDir()
		env, _, _ := launchEnv(home)
		s := Spec{Repo: "/tmp/T/r", RigRelay: "/x/rig-relay", Rig: "/x/rig", Path: t.TempDir(), Server: "http://s", Store: "file", StoreFile: "/f", Environment: tc.env}
		p, _ := For("darwin")
		if err := p.Install(context.Background(), s, env); err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(filepath.Join(home, "Library/LaunchAgents", labelPrefix+ID(s.Repo)+".plist"))
		if err != nil {
			t.Fatal(err)
		}
		var args []string
		for _, a := range parsePlist(t, data)["ProgramArguments"].([]any) {
			args = append(args, a.(string))
		}
		has := strings.Contains(strings.Join(args, "\x00"), "--environment\x00homelab")
		if has != tc.want || (!tc.want && strings.Contains(strings.Join(args, " "), "--environment")) {
			t.Errorf("env %q: args %q", tc.env, args)
		}
	}
}

func TestLaunchdRefusesControlCharEnvironment(t *testing.T) {
	fakeLaunchctl(t, "", "")
	home := t.TempDir()
	env, _, _ := launchEnv(home)
	s := Spec{Repo: "/tmp/T/r", RigRelay: "/x/rig-relay", Rig: "/x/rig", Path: t.TempDir(), Server: "http://s", Store: "file", StoreFile: "/f", Environment: "a\tb"}
	p, _ := For("darwin")
	if err := p.Install(context.Background(), s, env); err == nil {
		t.Fatal("control character accepted")
	}
	if _, err := os.Stat(filepath.Join(home, "Library")); err == nil {
		t.Error("files written")
	}
}
