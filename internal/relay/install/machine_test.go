package install

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

const (
	testLabel = "io.github.aindriub.rig-relay.machine"
	testUnit  = "rig-relay-machine.service"
)

// machineBox is a scratch HOME and XDG_CONFIG_HOME with fake launchctl and
// systemctl that log their arguments.
type machineBox struct {
	home, cfg, log string
	env            Env
	out, errb      fmt.Stringer
}

// newMachineBox runs body, a shell case list over "$*", in both fakes.
func newMachineBox(t *testing.T, body string) machineBox {
	t.Helper()
	bin := t.TempDir()
	b := machineBox{home: t.TempDir(), cfg: t.TempDir(), log: filepath.Join(bin, "calls.log")}
	script := fmt.Sprintf("#!/bin/sh\necho \"$*\" >> %q\ncase \"$*\" in\n%s\nesac\nexit 0\n", b.log, body)
	for _, n := range []string{"launchctl", "systemctl"} {
		if err := os.WriteFile(filepath.Join(bin, n), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	oldCtl, oldUID := launchctlPath, launchdUID
	launchctlPath, launchdUID = filepath.Join(bin, "launchctl"), func() int { return 501 }
	t.Cleanup(func() { launchctlPath, launchdUID = oldCtl, oldUID })
	t.Setenv("PATH", bin+":/usr/bin:/bin")
	env, out, errb := launchEnv(b.home)
	env.Getenv = func(k string) string {
		return map[string]string{"HOME": b.home, "XDG_CONFIG_HOME": b.cfg, "USER": "u"}[k]
	}
	env.LingerDir = t.TempDir()
	b.env, b.out, b.errb = env, out, errb
	return b
}

func (b machineBox) plist() string {
	return filepath.Join(b.home, "Library", "LaunchAgents", testLabel+".plist")
}

func (b machineBox) unit() string { return filepath.Join(b.cfg, "systemd", "user", testUnit) }

func (b machineBox) calls(t *testing.T) []string {
	t.Helper()
	data, _ := os.ReadFile(b.log)
	os.Remove(b.log)
	if len(data) == 0 {
		return nil
	}
	return strings.Split(strings.TrimSpace(string(data)), "\n")
}

func (b machineBox) files(t *testing.T) []string {
	t.Helper()
	var out []string
	for _, root := range []string{b.home, b.cfg} {
		filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err == nil && !d.IsDir() {
				out = append(out, p)
			}
			return nil
		})
	}
	return out
}

func put(t *testing.T, path, data string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
}

func read(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func machineSpec() MachineSpec {
	return MachineSpec{RigRelay: "/x/rig-relay", Rig: "/x/rig", Config: "/x/config.json", Interval: "2s", Path: "/usr/bin:/bin"}
}

func TestMachineUnitPlist(t *testing.T) {
	b := newMachineBox(t, "")
	s := machineSpec()
	s.Rig, s.Config = "/a b/&<x>/rig", "/a b/&<x>/config.json"
	s.Path = "/nonexistent" // so the host's git cannot change the PATH
	if err := (launchd{}).InstallMachine(context.Background(), s, b.env); err != nil {
		t.Fatal(err)
	}
	m := parsePlist(t, []byte(read(t, b.plist())))
	log := filepath.Join(b.home, "Library", "Logs", "rig-relay", "machine.log")
	if !exists(filepath.Dir(log)) {
		t.Errorf("log folder was not created")
	}
	for k, want := range map[string]any{
		"Label":             testLabel,
		"ProcessType":       "Background",
		"RunAtLoad":         true,
		"KeepAlive":         map[string]any{"SuccessfulExit": false},
		"StandardOutPath":   log,
		"StandardErrorPath": log,
		"EnvironmentVariables": map[string]any{
			"PATH": "/a b/&<x>:/x:/usr/bin:/bin:/usr/sbin:/sbin",
		},
		"ProgramArguments": []any{"/x/rig-relay", "serve", "--rig", s.Rig, "--interval", "2s", "--config", s.Config},
	} {
		if !reflect.DeepEqual(m[k], want) {
			t.Errorf("%s: got %#v want %#v", k, m[k], want)
		}
	}
}

func TestMachineUnitService(t *testing.T) {
	b := newMachineBox(t, "")
	s := machineSpec()
	s.Rig, s.Config = `/a b/%h $HOME "q"/rig`, `/a b/%h $HOME "q"/config.json`
	s.RigRelay = "/a b/%h $HOME/rig-relay"
	if err := (systemd{}).InstallMachine(context.Background(), s, b.env); err != nil {
		t.Fatal(err)
	}
	text := read(t, b.unit())
	lines := strings.Split(text, "\n")
	for _, want := range []string{"Nice=10", "CPUWeight=20", "Restart=on-failure", "RestartSec=30", "WantedBy=default.target", `Environment="PATH=/usr/bin:/bin"`} {
		if !strings.Contains("\n"+text, "\n"+want+"\n") {
			t.Errorf("unit lacks line %q:\n%s", want, text)
		}
	}
	var got []string
	for _, l := range lines {
		if v, ok := strings.CutPrefix(l, "ExecStart="); ok {
			got = parseExec(t, v)
		}
	}
	// systemd does not collapse $$ in the program path, only in later words.
	if want := "\nExecStart=\"/a b/%%h $HOME/rig-relay\" "; !strings.Contains(text, want) {
		t.Errorf("program word: want %q in:\n%s", want, text)
	}
	want := []string{s.RigRelay, "serve", "--rig", s.Rig, "--interval", "2s", "--config", s.Config}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("ExecStart\n got %q\nwant %q", got, want)
	}
}

// The spec type has no such fields; this catches one leaking in from the
// installing process.
func TestMachineUnitHoldsNoRepoOrLogin(t *testing.T) {
	b := newMachineBox(t, "")
	ctx := context.Background()
	if err := (launchd{}).InstallMachine(ctx, machineSpec(), b.env); err != nil {
		t.Fatal(err)
	}
	if err := (systemd{}).InstallMachine(ctx, machineSpec(), b.env); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{b.plist(), b.unit()} {
		text := read(t, p)
		for _, bad := range []string{"--repo", "--server", "--credential", "--store", "--environment"} {
			if strings.Contains(text, bad) {
				t.Errorf("%s holds %s", p, bad)
			}
		}
	}
}

func TestMachineUnitRefusesBadSpec(t *testing.T) {
	b := newMachineBox(t, "")
	for name, edit := range map[string]func(*MachineSpec){
		"relative config":     func(s *MachineSpec) { s.Config = "config.json" },
		"relative rig":        func(s *MachineSpec) { s.Rig = "rig" },
		"relative relay":      func(s *MachineSpec) { s.RigRelay = "rig-relay" },
		"newline in PATH":     func(s *MachineSpec) { s.Path = "/bin\nExecStartPre=/bin/x" },
		"newline":             func(s *MachineSpec) { s.Config = "/a\nExecStartPre=/bin/x" },
		"no interval":         func(s *MachineSpec) { s.Interval = "" },
		"newline in rig":      func(s *MachineSpec) { s.Rig = "/x/rig\nExecStartPre=/bin/x" },
		"newline in relay":    func(s *MachineSpec) { s.RigRelay = "/x/rig-relay\nExecStartPre=/bin/x" },
		"newline in interval": func(s *MachineSpec) { s.Interval = "2s\nExecStartPre=/bin/x" },
	} {
		s := machineSpec()
		edit(&s)
		for _, m := range []Machine{launchd{}, systemd{}} {
			if err := m.InstallMachine(context.Background(), s, b.env); err == nil {
				t.Errorf("%s: %T accepted", name, m)
			}
		}
	}
	if f, c := b.files(t), b.calls(t); f != nil || c != nil {
		t.Errorf("refused install wrote %v and ran %v", f, c)
	}
}

// A service that never started must not be reported as installed.
func TestMachineUnitFailedInstallIsAnError(t *testing.T) {
	for _, c := range []struct {
		m    Machine
		fail string
	}{
		{launchd{}, "bootout*"},
		{launchd{}, "enable*"},
		{launchd{}, "bootstrap*"},
		{systemd{}, "*daemon-reload*"},
		{systemd{}, "*enable*"},
		{systemd{}, "*restart*"},
	} {
		b := newMachineBox(t, c.fail+") exit 5;;")
		if err := c.m.InstallMachine(context.Background(), machineSpec(), b.env); err == nil {
			t.Errorf("%T: failing %s accepted", c.m, c.fail)
		}
		if strings.Contains(b.out.String(), "installed") {
			t.Errorf("%T: failing %s printed %q", c.m, c.fail, b.out)
		}
	}
	// A file that cannot be written where it belongs.
	for name, block := range map[string]func(machineBox) string{
		"log folder": func(b machineBox) string { return filepath.Join(b.home, "Library", "Logs") },
		"plist":      func(b machineBox) string { return filepath.Join(b.plist(), "x") },
		"unit":       func(b machineBox) string { return filepath.Join(b.unit(), "x") },
	} {
		b := newMachineBox(t, "")
		put(t, block(b), "x")
		var m Machine = launchd{}
		if name == "unit" {
			m = systemd{}
		}
		if err := m.InstallMachine(context.Background(), machineSpec(), b.env); err == nil {
			t.Errorf("%s blocked: %T installed", name, m)
		}
	}
}

// Without a home folder there is no service file to act on.
func TestMachineUnitNoHomeIsAnError(t *testing.T) {
	b := newMachineBox(t, "")
	t.Chdir(t.TempDir()) // a relative path must not land in the package
	b.env.Getenv = func(string) string { return "" }
	ctx := context.Background()
	for _, m := range []Machine{launchd{}, systemd{}} {
		if err := m.InstallMachine(ctx, machineSpec(), b.env); err == nil {
			t.Errorf("%T: installed", m)
		}
		if _, err := m.StatusMachine(ctx, b.env); err == nil {
			t.Errorf("%T: reported a status", m)
		}
		if err := m.RemoveMachine(ctx, b.env); err == nil {
			t.Errorf("%T: removed", m)
		}
	}
}

func TestMachineUnitReinstallLaunchd(t *testing.T) {
	seen := filepath.Join(t.TempDir(), "seen")
	// Each launchctl verb records which plist was on disk when it ran.
	b := newMachineBox(t, fmt.Sprintf(`bootout*|bootstrap*) if grep -q /old/rig "$PLIST"; then echo "$1 old"; else echo "$1 new"; fi >> %q;;`, seen))
	plist := b.plist()
	t.Setenv("PLIST", plist)
	s := machineSpec()
	s.Rig = "/old/rig"
	ctx := context.Background()
	if err := (launchd{}).InstallMachine(ctx, s, b.env); err != nil {
		t.Fatal(err)
	}
	b.calls(t)
	os.Remove(seen)
	s.Rig = "/new/rig"
	if err := (launchd{}).InstallMachine(ctx, s, b.env); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"bootout gui/501/" + testLabel,
		"enable gui/501/" + testLabel,
		"bootstrap gui/501 " + plist,
		"print gui/501/" + testLabel,
		"print-disabled gui/501",
	}
	if got := b.calls(t); !reflect.DeepEqual(got, want) {
		t.Errorf("calls %q want %q", got, want)
	}
	if got := read(t, seen); got != "bootout old\nbootstrap new\n" {
		t.Errorf("plist at each step: %q", got)
	}
}

func TestMachineUnitReinstallSystemd(t *testing.T) {
	b := newMachineBox(t, "")
	ctx := context.Background()
	s := machineSpec()
	for _, rig := range []string{"/old/rig", "/new/rig"} {
		s.Rig = rig
		b.calls(t)
		if err := (systemd{}).InstallMachine(ctx, s, b.env); err != nil {
			t.Fatal(err)
		}
	}
	want := []string{"--user daemon-reload", "--user enable " + testUnit, "--user restart " + testUnit}
	if got := b.calls(t); !reflect.DeepEqual(got, want) {
		t.Errorf("calls %q want %q", got, want)
	}
	if !strings.Contains(read(t, b.unit()), "/new/rig") {
		t.Errorf("unit not rewritten")
	}
}

// Install after disable turning the service on again is the enable call in the
// reinstall tests.
func TestMachineUnitStopAndDisable(t *testing.T) {
	b := newMachineBox(t, "")
	ctx := context.Background()
	put(t, b.plist(), "x")
	put(t, b.unit(), "x")
	for _, c := range []struct {
		name string
		op   func(context.Context, Env) error
		want []string
	}{
		{"launchd stop", launchd{}.StopMachine, []string{"bootout gui/501/" + testLabel}},
		{"launchd disable", launchd{}.DisableMachine, []string{"disable gui/501/" + testLabel, "bootout gui/501/" + testLabel}},
		{"systemd stop", systemd{}.StopMachine, []string{"--user stop " + testUnit}},
		{"systemd disable", systemd{}.DisableMachine, []string{"--user disable --now " + testUnit}},
	} {
		if err := c.op(ctx, b.env); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if got := b.calls(t); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: calls %q want %q", c.name, got, c.want)
		}
	}
	if !exists(b.plist()) || !exists(b.unit()) {
		t.Errorf("stop or disable removed a file")
	}
}

func TestMachineUnitAbsentServiceIsNotAnError(t *testing.T) {
	b := newMachineBox(t, `bootout*) echo 'Boot-out failed: 3: No such process' >&2; exit 3;;
*disable*) [ "$1" = --user ] && { echo 'Failed to disable unit: Unit file x.service does not exist.' >&2; exit 1; };;
*stop*) echo 'Failed to stop x.service: Unit x.service not loaded.' >&2; exit 5;;`)
	ctx := context.Background()
	for _, m := range []Machine{launchd{}, systemd{}} {
		if err := m.StopMachine(ctx, b.env); err != nil {
			t.Errorf("%T stop: %v", m, err)
		}
		if err := m.DisableMachine(ctx, b.env); err != nil {
			t.Errorf("%T disable: %v", m, err)
		}
	}
}

// systemd says "does not exist" about the unit file; the unit may still run.
func TestMachineUnitDisableStopsUnitWithNoFile(t *testing.T) {
	b := newMachineBox(t, `*disable*) echo 'Failed to disable unit: Unit x.service does not exist' >&2; exit 1;;`)
	if err := (systemd{}).DisableMachine(context.Background(), b.env); err != nil {
		t.Fatal(err)
	}
	want := []string{"--user disable --now " + testUnit, "--user stop " + testUnit}
	if got := b.calls(t); !reflect.DeepEqual(got, want) {
		t.Errorf("calls %q want %q", got, want)
	}
}

func TestMachineUnitFailedStopAndDisableAreErrors(t *testing.T) {
	b := newMachineBox(t, `*) echo 'Failed to connect to bus: No such file or directory' >&2; exit 1;;`)
	ctx := context.Background()
	for _, m := range []Machine{launchd{}, systemd{}} {
		if err := m.StopMachine(ctx, b.env); err == nil {
			t.Errorf("%T stop succeeded", m)
		}
		if err := m.DisableMachine(ctx, b.env); err == nil {
			t.Errorf("%T disable succeeded", m)
		}
	}
	// Only disable fails: a later stop must not hide it.
	b = newMachineBox(t, `disable*|*\ disable\ *) echo boom >&2; exit 1;;`)
	for _, m := range []Machine{launchd{}, systemd{}} {
		if err := m.DisableMachine(ctx, b.env); err == nil {
			t.Errorf("%T: failing disable accepted", m)
		}
	}
	// The unit file is gone and the stop that follows fails.
	b = newMachineBox(t, `*disable*) echo 'Unit x.service does not exist' >&2; exit 1;;
*stop*) echo boom >&2; exit 1;;`)
	if err := (systemd{}).DisableMachine(ctx, b.env); err == nil {
		t.Errorf("failing stop after a missing unit file accepted")
	}
	// Only the stop half of a launchd disable fails.
	b = newMachineBox(t, `bootout*) echo boom >&2; exit 1;;`)
	if err := (launchd{}).DisableMachine(ctx, b.env); err == nil {
		t.Errorf("failing bootout accepted")
	}
}

func TestMachineUnitStatus(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		name      string
		installed bool
		body      string
		want      Status
	}{
		{"not installed", false, "", Status{}},
		{"stopped", true, `print\ *) echo 'Could not find service' >&2; exit 113;;
*is-active*) echo inactive; exit 3;;`, Status{Installed: true}},
		// A clean exit leaves the job loaded.
		{"loaded, not running", true, `print\ *) echo ' state = not running';;
*is-active*) echo inactive; exit 3;;`, Status{Installed: true}},
		{"running", true, `print\ *) echo ' state = running';;
*is-active*) echo active;;`, Status{Installed: true, Running: true}},
	} {
		b := newMachineBox(t, c.body)
		if c.installed {
			put(t, b.plist(), "x")
			put(t, b.unit(), "x")
		}
		for _, m := range []Machine{launchd{}, systemd{}} {
			got, err := m.StatusMachine(ctx, b.env)
			if err != nil || got != c.want {
				t.Errorf("%s: %T got %+v, %v want %+v", c.name, m, got, err, c.want)
			}
		}
	}
}

func TestMachineUnitStatusUnreachable(t *testing.T) {
	ctx := context.Background()
	b := newMachineBox(t, `*) echo 'Failed to connect to bus' >&2; exit 1;;`)
	put(t, b.plist(), "x")
	put(t, b.unit(), "x")
	for _, m := range []Machine{launchd{}, systemd{}} {
		if _, err := m.StatusMachine(ctx, b.env); err == nil {
			t.Errorf("%T: failing manager reported as a status", m)
		}
	}
	launchctlPath = filepath.Join(t.TempDir(), "absent")
	t.Setenv("PATH", t.TempDir())
	for _, m := range []Machine{launchd{}, systemd{}} {
		if _, err := m.StatusMachine(ctx, b.env); err == nil {
			t.Errorf("%T: missing manager reported as a status", m)
		}
	}
}

func TestMachineUnitLingerHint(t *testing.T) {
	const hint = "loginctl enable-linger u"
	for _, linger := range []bool{false, true} {
		b := newMachineBox(t, "")
		ran := filepath.Join(t.TempDir(), "ran")
		bin := filepath.Dir(b.log)
		put(t, filepath.Join(bin, "loginctl"), "#!/bin/sh\ntouch "+ran+"\n")
		os.Chmod(filepath.Join(bin, "loginctl"), 0o755)
		if linger {
			put(t, filepath.Join(b.env.LingerDir, "u"), "")
		}
		if err := (systemd{}).InstallMachine(context.Background(), machineSpec(), b.env); err != nil {
			t.Fatal(err)
		}
		if got := strings.Contains(b.errb.String(), hint); got == linger {
			t.Errorf("linger %v: hint printed %v: %q", linger, got, b.errb)
		}
		if exists(ran) {
			t.Errorf("loginctl was run")
		}
	}
}

func TestMachineUnitRemove(t *testing.T) {
	ctx := context.Background()
	for _, m := range []Machine{launchd{}, systemd{}} {
		b := newMachineBox(t, "")
		own, other := b.plist(), b.unit()
		if _, ok := m.(systemd); ok {
			own, other = b.unit(), b.plist()
		}
		keep := []string{
			other,
			filepath.Join(filepath.Dir(own), "rig-relay-0123456789ab.service"),
			filepath.Join(b.home, "Library", "Logs", "rig-relay", "machine.log"),
		}
		for _, p := range append([]string{own}, keep...) {
			put(t, p, "x")
		}
		if err := m.RemoveMachine(ctx, b.env); err != nil {
			t.Fatalf("%T: %v", m, err)
		}
		if exists(own) {
			t.Errorf("%T: service file left", m)
		}
		if got := b.files(t); len(got) != len(keep) {
			t.Errorf("%T: files now %v", m, got)
		}
		if c := b.calls(t); c != nil {
			t.Errorf("%T: ran %v", m, c)
		}
		if err := m.RemoveMachine(ctx, b.env); err != nil {
			t.Errorf("%T: second remove: %v", m, err)
		}
		// A service file that cannot be deleted.
		put(t, filepath.Join(own, "x"), "x")
		if err := m.RemoveMachine(ctx, b.env); err == nil {
			t.Errorf("%T: failed remove accepted", m)
		}
	}
}

func TestMachineCmdInstalledServiceReadsBack(t *testing.T) { // f-4mtz
	want := machineSpec()
	want.Rig, want.Interval = `/opt/ri%g $x "2" \ & <a>/rig`, "30s"
	for _, m := range []Machine{launchd{}, systemd{}} {
		b := newMachineBox(t, "")
		if got, ok := m.InstalledMachine(b.env); ok {
			t.Errorf("%T: none installed, read %+v", m, got)
		}
		if err := m.InstallMachine(context.Background(), want, b.env); err != nil {
			t.Fatalf("%T: %v", m, err)
		}
		if got, ok := m.InstalledMachine(b.env); !ok || got.Rig != want.Rig || got.Interval != want.Interval {
			t.Errorf("%T: read %+v %t, want %q %s", m, got, ok, want.Rig, want.Interval)
		}
	}
}

const oldLabel = "com.example.relay"

// ask asks m about one old service.
func ask(t *testing.T, m Machine, env Env, name string, timers ...string) (Asked, error) {
	t.Helper()
	return m.AskOld(context.Background(), name, timers, env)
}

// says is a fake shell case: print text and exit with code.
func says(pattern, text string, code int) string {
	return fmt.Sprintf("%s) printf '%%b\\n' %q; exit %d;;\n", pattern, text, code)
}

const (
	printOld  = `"print gui/501/` + oldLabel + `"`
	disabled  = `"print-disabled gui/501"`
	noService = `Bad request.\nCould not find service in domain for user gui: 501`
)

func TestOldServiceRowsOnMacOS(t *testing.T) {
	isOff := says(disabled, `"`+oldLabel+`" => disabled`, 0)
	for _, c := range []struct {
		name, body    string
		canRun, fails bool
	}{
		{name: "1 loaded", body: says(printOld, "state = waiting", 0) + isOff, canRun: true},
		{name: "2 not loaded, not disabled", body: says(printOld, noService, 113) + says(disabled, `"other" => disabled`, 0), canRun: true},
		{name: "3 not loaded, disabled", body: says(printOld, noService, 113) + isOff},
		{name: "3 not loaded, disabled, old wording", body: says(printOld, noService, 113) + says(disabled, `"`+oldLabel+`" => true`, 0)},
		{name: "4 print fails", body: says(printOld, "Operation not permitted", 1) + isOff, fails: true},
		{name: "4 no such domain", body: says(printOld, "Could not find domain for user gui: 501", 112) + isOff, fails: true},
		{name: "4 print-disabled fails", body: says(printOld, noService, 113) + says(disabled, "Input/output error", 5), fails: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			b := newMachineBox(t, c.body)
			got, err := ask(t, launchd{}, b.env, oldLabel)
			if got.CanRun != c.canRun || (err != nil) != c.fails {
				t.Fatalf("can run %v, error %v", got.CanRun, err)
			}
			want := [][]string{{"launchctl", "disable", "gui/501/" + oldLabel}, {"launchctl", "bootout", "gui/501/" + oldLabel}}
			if !reflect.DeepEqual(got.Stop, want) {
				t.Errorf("stop %q", got.Stop)
			}
		})
	}
}

// shows is a fake case for `systemctl --user show` of unit.
func shows(unit, active, file, triggeredBy string) string {
	return says(`"--user show "*" `+unit+`"`, "ActiveState="+active+`\nUnitFileState=`+file+`\nTriggeredBy=`+triggeredBy, 0)
}

func TestOldServiceRowsOnLinux(t *testing.T) {
	off := shows("a.service", "inactive", "disabled", "")
	behind := shows("a.service", "inactive", "disabled", "a.timer b.path")
	idle := shows("b.path", "inactive", "disabled", "")
	for _, c := range []struct {
		name, body    string
		canRun, fails bool
		stop          string
	}{
		{name: "5 active", body: shows("a.service", "active", "disabled", ""), canRun: true},
		{name: "5 activating", body: shows("a.service", "activating", "", ""), canRun: true},
		{name: "5 enabled", body: shows("a.service", "inactive", "enabled", ""), canRun: true},
		{name: "5 enabled-runtime", body: shows("a.service", "failed", "enabled-runtime", ""), canRun: true,
			stop: "systemctl --user disable --now a.service|systemctl --user disable --runtime a.service"},
		{name: "6 a timer is active", body: behind + shows("a.timer", "active", "disabled", "") + idle, canRun: true,
			stop: "systemctl --user disable --now a.timer b.path a.service"},
		{name: "6 a path is enabled", body: behind + shows("a.timer", "inactive", "disabled", "") + shows("b.path", "inactive", "enabled", ""), canRun: true,
			stop: "systemctl --user disable --now a.timer b.path a.service"},
		// One that is known to run a relay outweighs a question that failed.
		{name: "6 one trigger is on, another cannot be asked", body: behind + shows("a.timer", "active", "enabled", "") + says(`"--user show "*" b.path"`, "Failed to connect to bus", 1), canRun: true,
			stop: "systemctl --user disable --now a.timer b.path a.service"},
		{name: "7 none of these", body: off},
		{name: "7 failed, its triggers off", body: shows("a.service", "failed", "static", "a.timer") + shows("a.timer", "inactive", "disabled", ""),
			stop: "systemctl --user disable --now a.timer a.service"},
		{name: "8 show fails", body: says(`"--user show "*`, "Failed to connect to bus", 1), fails: true},
		{name: "8 show of a trigger fails", body: behind + shows("a.timer", "inactive", "disabled", "") + says(`"--user show "*" b.path"`, "Failed to connect to bus", 1), fails: true,
			stop: "systemctl --user disable --now a.timer b.path a.service"},
		{name: "8 show says no state", body: says(`"--user show "*`, "", 0), fails: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			b := newMachineBox(t, c.body)
			got, err := ask(t, systemd{}, b.env, "a.service")
			if got.CanRun != c.canRun || (err != nil) != c.fails {
				t.Fatalf("can run %v, error %v", got.CanRun, err)
			}
			want := c.stop
			if want == "" {
				want = "systemctl --user disable --now a.service"
			}
			var lines []string
			for _, argv := range got.Stop {
				lines = append(lines, strings.Join(argv, " "))
			}
			if s := strings.Join(lines, "|"); s != want {
				t.Errorf("stop %q, want %q", s, want)
			}
		})
	}
}

// A timer that the file reader found is in the commands also when systemd
// cannot be asked.
func TestOldServiceStopNamesTheTimerThatWasRead(t *testing.T) {
	b := newMachineBox(t, says(`"--user show "*`, "Failed to connect to bus", 1))
	got, err := ask(t, systemd{}, b.env, "a.service", "a.timer")
	want := [][]string{{"systemctl", "--user", "disable", "--now", "a.timer", "a.service"}}
	if err == nil || !reflect.DeepEqual(got.Stop, want) {
		t.Errorf("%q %v", got.Stop, err)
	}
}

// AC3: the printed commands, run against a service manager that keeps what it
// is told, lead to "cannot run".
func TestOldServiceStopCommandsLeadToCannotRun(t *testing.T) {
	off := t.TempDir()
	marked := func(name string) string { return fmt.Sprintf("[ -e '%s/%s' ]", off, name) }
	for _, m := range []struct {
		goos string
		m    Machine
		body string
		name string
	}{
		{"darwin", launchd{}, fmt.Sprintf(`"print gui/501/%[1]s") %[2]s && { echo 'Could not find service'; exit 113; };;
"print-disabled gui/501") %[3]s && echo '"%[1]s" => disabled';;
"disable gui/501/%[1]s") : > '%[4]s/disabled';;
"bootout gui/501/%[1]s") : > '%[4]s/unloaded';;
`, oldLabel, marked("unloaded"), marked("disabled"), off), oldLabel},
		{"linux", systemd{}, fmt.Sprintf(`"--user show "*" a.service") if %[1]s; then echo ActiveState=inactive; else echo ActiveState=active; fi; echo TriggeredBy=a.timer;;
"--user show "*" a.timer") if %[2]s; then echo ActiveState=inactive; echo UnitFileState=disabled; else echo ActiveState=active; echo UnitFileState=enabled; fi;;
"--user disable --now "*) shift 3; for u; do : > '%[3]s'/$u; done;;
`, marked("a.service"), marked("a.timer"), off), "a.service"},
	} {
		t.Run(m.goos, func(t *testing.T) {
			b := newMachineBox(t, m.body)
			before, err := ask(t, m.m, b.env, m.name)
			if err != nil || !before.CanRun {
				t.Fatalf("before: %+v %v", before, err)
			}
			for _, argv := range before.Stop {
				program := argv[0]
				if program == "launchctl" {
					program = launchctlPath
				}
				// A printed command may fail, as bootout of what is not loaded.
				_ = exec.Command(program, argv[1:]...).Run()
			}
			after, err := ask(t, m.m, b.env, m.name)
			if err != nil || after.CanRun {
				t.Errorf("after %q: %+v %v", before.Stop, after, err)
			}
		})
	}
}

// Row 6: the timers that the reader found are asked too, each unit once, also
// when systemd has not loaded them.
func TestOldServiceRow6AsksTheTimersThatWereRead(t *testing.T) {
	unit := func(by string) string { return shows("a.service", "inactive", "static", by) }
	for _, c := range []struct {
		name, body    string
		canRun, fails bool
		asked         string
	}{
		{"enabled", unit("") + shows("a.timer", "inactive", "enabled", ""), true, false, "a.service a.timer"},
		{"active", unit("") + shows("a.timer", "active", "disabled", ""), true, false, "a.service a.timer"},
		{"off", unit("") + shows("a.timer", "inactive", "disabled", ""), false, false, "a.service a.timer"},
		{"the question fails", unit("") + says(`"--user show "*" a.timer"`, "Failed to connect to bus", 1), false, true, "a.service a.timer"},
		{"in TriggeredBy too", unit("a.timer") + shows("a.timer", "inactive", "disabled", ""), false, false, "a.service a.timer"},
	} {
		t.Run(c.name, func(t *testing.T) {
			b := newMachineBox(t, c.body)
			got, err := ask(t, systemd{}, b.env, "a.service", "a.timer")
			if got.CanRun != c.canRun || (err != nil) != c.fails {
				t.Fatalf("can run %v, error %v", got.CanRun, err)
			}
			var asked []string
			for _, call := range b.calls(t) {
				asked = append(asked, call[strings.LastIndex(call, " ")+1:])
			}
			if s := strings.Join(asked, " "); s != c.asked {
				t.Errorf("asked %q, want %q", s, c.asked)
			}
		})
	}
}
