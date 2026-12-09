package install

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestCredentialAccount(t *testing.T) {
	s := Spec{Repo: "/r", RigRelay: "/x/rig-relay", Rig: "/x/rig", Path: "/bin", Timer: time.Minute}
	base := Args(s)
	s.CredentialAccount = "https://h#svc:c-abc"
	got := Args(s)
	if want := append(append([]string{}, base...), "--credential", s.CredentialAccount); !reflect.DeepEqual(got, want) {
		t.Fatalf("Args %q want %q", got, want)
	}
	if !strings.Contains(plistText(s, "/log"), "<string>https://h#svc:c-abc</string>") {
		t.Errorf("plist lacks credential")
	}
	if !strings.Contains(serviceText(s), `"--credential" "https://h#svc:c-abc"`) {
		t.Errorf("unit lacks credential")
	}
	s.CredentialAccount = ""
	if strings.Contains(plistText(s, "/log"), "credential") || strings.Contains(serviceText(s), "credential") {
		t.Errorf("empty account rendered")
	}
}

// fakeSystemctl logs calls; is-active prints active and stop reports not loaded as configured.
func fakeSystemctl(t *testing.T, active string, stopNotLoaded bool) string {
	t.Helper()
	bin := t.TempDir()
	log := filepath.Join(bin, "calls.log")
	stop := ""
	if stopNotLoaded {
		stop = "echo 'Unit x.service not loaded.' >&2; exit 5"
	}
	script := fmt.Sprintf("#!/bin/sh\necho \"$@\" >> %q\ncase \"$2\" in\nis-active) echo %s; [ %s = active ] || exit 3;;\nstop) %s;;\nesac\nexit 0\n", log, active, active, stop)
	// "$1" is --user, "$2" the verb
	if err := os.WriteFile(filepath.Join(bin, "systemctl"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	return log
}

func systemdEnv(t *testing.T, repo string, units ...string) Env {
	t.Helper()
	cfg := t.TempDir()
	dir := filepath.Join(cfg, "systemd", "user")
	os.MkdirAll(dir, 0o755)
	for _, u := range units {
		os.WriteFile(filepath.Join(dir, "rig-relay-"+ID(repo)+u), []byte("x"), 0o644)
	}
	env, _, _ := launchEnv(t.TempDir())
	env.Getenv = func(k string) string {
		if k == "XDG_CONFIG_HOME" {
			return cfg
		}
		return ""
	}
	return env
}

func TestStatusSystemd(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		name   string
		units  []string
		active string
		want   Status
	}{
		{"none", nil, "active", Status{}},
		{"loop inactive", []string{".service"}, "inactive", Status{Installed: true}},
		{"loop active", []string{".service"}, "active", Status{true, true}},
		{"timer inactive", []string{".service", ".timer"}, "inactive", Status{Installed: true}},
		{"timer active", []string{".service", ".timer"}, "active", Status{true, true}},
	} {
		log := fakeSystemctl(t, c.active, false)
		got, err := (systemd{}).Status(ctx, "/r", systemdEnv(t, "/r", c.units...))
		if err != nil || got != c.want {
			t.Errorf("%s: got %+v, %v want %+v", c.name, got, err, c.want)
		}
		if len(c.units) == 2 {
			if b, _ := os.ReadFile(log); !strings.Contains(string(b), ".timer") {
				t.Errorf("%s: timer not queried: %s", c.name, b)
			}
		}
	}
}

func TestStatusSystemdUnreachable(t *testing.T) {
	bin := t.TempDir()
	script := "#!/bin/sh\necho 'Failed to connect to bus: No such file or directory'\nexit 1\n"
	os.WriteFile(filepath.Join(bin, "systemctl"), []byte(script), 0o755)
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	if _, err := (systemd{}).Status(context.Background(), "/r", systemdEnv(t, "/r", ".service")); err == nil {
		t.Fatal("unreachable systemctl reported as a status")
	}
}

func TestStopSystemd(t *testing.T) {
	ctx := context.Background()
	for _, notLoaded := range []bool{false, true} {
		log := fakeSystemctl(t, "active", notLoaded)
		env := systemdEnv(t, "/r", ".service", ".timer")
		if err := (systemd{}).Stop(ctx, "/r", env); err != nil {
			t.Fatalf("notLoaded=%v: %v", notLoaded, err)
		}
		b, _ := os.ReadFile(log)
		if !strings.Contains(string(b), "stop rig-relay-"+ID("/r")+".timer") || !strings.Contains(string(b), "stop rig-relay-"+ID("/r")+".service") {
			t.Errorf("stop calls: %s", b)
		}
		dir := filepath.Join(env.Getenv("XDG_CONFIG_HOME"), "systemd", "user")
		if ents, _ := os.ReadDir(dir); len(ents) != 2 {
			t.Errorf("unit files removed: %v", ents)
		}
	}
}

func TestStopSystemdMissingSystemctl(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	env := systemdEnv(t, "/r", ".service")
	if err := (systemd{}).Stop(context.Background(), "/r", env); err == nil {
		t.Fatal("missing systemctl treated as not loaded")
	}
}

func launchdStatusEnv(t *testing.T, repo string, installed bool, printOut string, printExit int) (Env, string) {
	t.Helper()
	dir := t.TempDir()
	log := filepath.Join(dir, "calls.log")
	script := fmt.Sprintf("#!/bin/sh\necho \"$@\" >> %q\ncase \"$1\" in\nprint) printf '%%s\\n' %q; exit %d;;\nbootout) echo 'Boot-out failed: 3: No such process' >&2; exit 3;;\nesac\nexit 0\n", log, printOut, printExit)
	os.WriteFile(filepath.Join(dir, "launchctl"), []byte(script), 0o755)
	oldCtl, oldUID := launchctlPath, launchdUID
	launchctlPath, launchdUID = filepath.Join(dir, "launchctl"), func() int { return 501 }
	t.Cleanup(func() { launchctlPath, launchdUID = oldCtl, oldUID })
	home := t.TempDir()
	if installed {
		p := plistPath(home, ID(repo))
		os.MkdirAll(filepath.Dir(p), 0o755)
		os.WriteFile(p, []byte("x"), 0o644)
	}
	env, _, _ := launchEnv(home)
	return env, log
}

func TestStatusLaunchd(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		name      string
		installed bool
		out       string
		exit      int
		timer     bool
		want      Status
	}{
		{"none", false, "state = running", 0, false, Status{}},
		{"not loaded", true, "Could not find service", 113, false, Status{Installed: true}},
		{"waiting", true, "state = not running", 0, false, Status{Installed: true}},
		{"running", true, "\tstate = running", 0, false, Status{true, true}},
		{"timer idle", true, "state = not running", 0, true, Status{true, true}},
		{"timer not loaded", true, "Could not find service", 113, true, Status{Installed: true}},
	} {
		env, _ := launchdStatusEnv(t, "/r", c.installed, c.out, c.exit)
		if c.timer {
			os.WriteFile(plistPath(env.Getenv("HOME"), ID("/r")), []byte("<key>StartInterval</key>"), 0o644)
		}
		got, err := (launchd{}).Status(ctx, "/r", env)
		if err != nil || got != c.want {
			t.Errorf("%s: got %+v, %v want %+v", c.name, got, err, c.want)
		}
	}
}

func TestStatusLaunchdPrintFails(t *testing.T) {
	env, _ := launchdStatusEnv(t, "/r", true, "Operation not permitted", 1)
	if _, err := (launchd{}).Status(context.Background(), "/r", env); err == nil {
		t.Fatal("unrelated print failure reported as not loaded")
	}
}

func TestStopLaunchd(t *testing.T) {
	env, log := launchdStatusEnv(t, "/r", true, "", 0)
	if err := (launchd{}).Stop(context.Background(), "/r", env); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(log)
	if want := "bootout gui/501/" + labelPrefix + ID("/r"); !strings.Contains(string(b), want) {
		t.Errorf("calls %s want %s", b, want)
	}
	if !exists(plistPath(env.Getenv("HOME"), ID("/r"))) {
		t.Errorf("plist removed")
	}
}
