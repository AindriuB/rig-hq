package main

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/AindriuB/rig-hq/internal/relay/install"
	"github.com/AindriuB/rig-hq/internal/relay/machine"
	"github.com/AindriuB/rig-hq/internal/relay/secret"
	"github.com/AindriuB/rig-hq/internal/relay/state"
)

// oldBox is an ienv whose fake systemctl keeps the state of old units: a file
// <unit>.on, <unit>.err or <unit>.by (its triggers) in units.
type oldBox struct {
	*ienv
	units string
}

func newOldBox(t *testing.T) oldBox {
	t.Helper()
	e := oldBox{newIenv(t), t.TempDir()}
	e.write(filepath.Join(e.bin, "systemctl"), `#!/bin/sh
echo "systemctl $*" >> '`+e.calls+`'
S='`+e.units+`'
case "$2" in
is-active) echo active;;
show) for u; do :; done
  [ -f "$S/$u.err" ] && { echo 'Failed to connect to bus' >&2; exit 1; }
  if [ -f "$S/$u.on" ]; then echo ActiveState=active; echo UnitFileState=enabled; else echo ActiveState=inactive; echo UnitFileState=disabled; fi
  [ -f "$S/$u.by" ] && echo "TriggeredBy=$(/bin/cat "$S/$u.by")";;
disable) shift 3; for u; do /bin/rm -f "$S/$u.on"; done;;
esac
exit 0
`)
	return e
}

func (e oldBox) mark(name string) {
	e.t.Helper()
	e.write(filepath.Join(e.units, name), "")
}

func (e oldBox) unitDir() string { return filepath.Join(e.home, ".config", "systemd", "user") }

// old writes a per-repo service of repo as a relay before the one service had,
// and returns its unit name and file.
func (e oldBox) old(repo string, extra ...string) (string, string) {
	e.t.Helper()
	canon, err := install.AbsRepo(repo)
	if err != nil {
		e.t.Fatal(err)
	}
	// A program that can be seen and is no script, so the list is complete.
	program := filepath.Join(e.units, "rig-relay")
	e.write(program, "\x7fELF")
	argv := append([]string{program, "run", "--repo", canon, "--server", e.server,
		"--store", "file", "--store-file", e.store}, extra...)
	name := "rig-relay-" + install.ID(canon) + ".service"
	return name, e.oldFile(name, argv)
}

func (e oldBox) oldFile(name string, argv []string) string {
	e.t.Helper()
	var words []string
	for _, a := range argv {
		words = append(words, `"`+strings.NewReplacer("%", "%%", "$", "$$").Replace(a)+`"`)
	}
	if err := os.MkdirAll(e.unitDir(), 0o755); err != nil {
		e.t.Fatal(err)
	}
	file := filepath.Join(e.unitDir(), name)
	e.write(file, "[Unit]\nDescription=x\n\n[Service]\nExecStart="+strings.Join(words, " ")+
		"\nRestart=on-failure\nRestartSec=30\n\n[Install]\nWantedBy=default.target\n")
	return file
}

// snapshot is every file under the folders a command could change.
func (e oldBox) snapshot() map[string]string {
	e.t.Helper()
	out := map[string]string{}
	for _, root := range []string{e.home, e.cfgDir, e.repo} {
		filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err == nil && d.Type().IsRegular() {
				b, _ := os.ReadFile(p)
				out[p] = string(b)
			}
			return nil
		})
	}
	return out
}

// printed is what follows prefix on each line of out that has it.
func printed(out, prefix string) (got []string) {
	for _, line := range strings.Split(out, "\n") {
		if rest, ok := strings.CutPrefix(strings.TrimSpace(line), prefix); ok {
			got = append(got, rest)
		}
	}
	return got
}

// shWords is command as sh splits it.
func shWords(t *testing.T, command string) []string {
	t.Helper()
	out, err := exec.Command("/bin/sh", "-c", "set -- "+command+`; for a; do printf '%s\000' "$a"; done`).CombinedOutput()
	if err != nil {
		t.Fatalf("sh cannot read %q: %v %s", command, err, out)
	}
	return strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00")
}

func TestMoveInstallRefusesWhileAnOldRelayCanRun(t *testing.T) { // AC2
	for name, args := range map[string][]string{
		"install": nil, "install --repo": {"--repo"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newOldBox(t)
			e.login()
			two, three := e.newRepo(t.TempDir(), "Two"), e.newRepo(t.TempDir(), "Three")
			on, onFile := e.old(e.repo)
			unsure, unsureFile := e.old(two)
			off, offFile := e.old(three)
			mention := e.oldFile("rig-relay-0123456789ab.service", []string{"/bin/sh", "-c", "tail -f /var/log/rig-relay.log"})
			e.mark(on + ".on")
			e.mark(unsure + ".err")
			before, asked := e.snapshot(), e.hq.paths()
			full := []string{"--rig", filepath.Join(e.bin, "rig"), "--json", "--invite", "-", "--scan", filepath.Dir(two)}
			if args != nil {
				full = append(full, "--repo", e.repo)
			}
			invite := e.invite("t1")
			code, out, errOut := e.run(invite+"\n", append(append([]string{"install"}, e.flags()...), full...)...)
			if code != 1 {
				t.Fatalf("exit %d %s %s", code, out, errOut)
			}
			if after := e.snapshot(); !mapsEqual(before, after) {
				t.Errorf("files changed")
			}
			if got := e.hq.paths(); got != asked {
				t.Errorf("requests: %s", got)
			}
			r := report1(t, out)
			canon, _ := install.AbsRepo(e.repo)
			for _, want := range []string{onFile, unsureFile, canon, two, e.server, "Failed to connect to bus",
				"systemctl --user disable --now " + on, "systemctl --user disable --now " + unsure} {
				if !strings.Contains(r.Error, want) {
					t.Errorf("the refusal does not name %q:\n%s", want, r.Error)
				}
			}
			if strings.Contains(r.Error, offFile) || strings.Contains(r.Error, off) {
				t.Errorf("a service that cannot run is refused:\n%s", r.Error)
			}
			if !strings.Contains(errOut, mention) {
				t.Errorf("no warning about %s:\n%s", mention, errOut)
			}
		})
	}
}

func mapsEqual(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if w, ok := b[k]; !ok || w != v {
			return false
		}
	}
	return true
}

func TestMoveInstallRefusesWhenTheServiceFolderCannotBeRead(t *testing.T) { // row 9
	e := newOldBox(t)
	e.login()
	if err := os.MkdirAll(filepath.Dir(e.unitDir()), 0o755); err != nil {
		t.Fatal(err)
	}
	e.write(e.unitDir(), "not a folder")
	code, _, errOut := e.add(e.repo)
	if code != 1 || !strings.Contains(errOut, "cannot be read") || len(e.hq.calls("POST", "/v1/relay-tokens")) != 0 {
		t.Errorf("exit %d %s", code, errOut)
	}
}

func TestMoveInstallGoesOnWithOnlyAMention(t *testing.T) { // row 10
	e := newOldBox(t)
	e.login()
	file := e.oldFile("rig-relay-0123456789ab.service", []string{"/bin/sh", "-c", "tail -f /var/log/rig-relay.log"})
	code, _, errOut := e.add(e.repo)
	if code != 0 || !strings.Contains(errOut, "warning") || !strings.Contains(errOut, file) {
		t.Errorf("exit %d %s", code, errOut)
	}
}

// AC3: the printed commands lead to "cannot run", and name the timer.
func TestMovePrintedStopCommandsStopTheService(t *testing.T) {
	e := newOldBox(t)
	e.login()
	name, _ := e.old(e.repo, "--once")
	timer := strings.TrimSuffix(name, ".service") + ".timer"
	e.write(filepath.Join(e.unitDir(), timer), "[Timer]\nOnBootSec=1min\nOnUnitActiveSec=60s\n\n[Install]\nWantedBy=timers.target\n")
	e.write(filepath.Join(e.units, name+".by"), timer)
	e.mark(timer + ".on")
	code, _, errOut := e.add(e.repo)
	stops := printed(errOut, "stop: ")
	if code != 1 || len(stops) == 0 || !strings.Contains(strings.Join(stops, "\n"), timer) {
		t.Fatalf("exit %d %s", code, errOut)
	}
	for _, c := range stops {
		if out, err := exec.Command("/bin/sh", "-c", c).CombinedOutput(); err != nil {
			t.Fatalf("%s: %v %s", c, err, out)
		}
	}
	if code, _, errOut := e.add(e.repo); code != 0 {
		t.Errorf("after the commands: exit %d %s", code, errOut)
	}
}

// AC4: the command printed for a stopped service keeps what it was told.
func TestMoveShownInstallCommandKeepsTheSettings(t *testing.T) {
	e := newOldBox(t)
	e.login()
	two := e.newRepo(t.TempDir(), "Two")
	if out, err := exec.Command("git", "-C", two, "remote", "rename", "origin", "up stream").CombinedOutput(); err != nil {
		out, err = exec.Command("git", "-C", two, "remote", "rename", "origin", "upstream").CombinedOutput()
		if err != nil {
			t.Fatalf("%v %s", err, out)
		}
	}
	e.old(two, "--remote", "upstream", "--environment", "lab $x", "--review-heads", "--interval", "7s", "--from-start")
	code, out, errOut := e.add(e.repo)
	if code != 0 {
		t.Fatalf("exit %d %s %s", code, out, errOut)
	}
	var shown []string
	for _, c := range printed(out, "add it: ") {
		if slices.Contains(shWords(t, c), two) {
			shown = append(shown, c)
		}
	}
	if len(shown) != 1 || !strings.Contains(out, "not kept: --from-start, --interval") ||
		!strings.Contains(out, "script or a terminal is not found") {
		t.Fatalf("shown %q in:\n%s", shown, out)
	}
	w := shWords(t, shown[0])
	if w[0] != "rig-relay" {
		t.Fatalf("%q", w)
	}
	if code, out, errOut := e.run("", w[1:]...); code != 0 {
		t.Fatalf("%q: exit %d %s %s", shown[0], code, out, errOut)
	}
	f := e.machineFile()
	var found bool
	for _, r := range f.Repos {
		if r.Path == two {
			found = r.On && r.Server == e.server && r.Remote == "upstream" && r.Environment == "lab $x" && r.ReviewHeads
		}
	}
	if st := f.Stores[e.server]; !found || st.Kind != "file" || filepath.Base(st.File) != "creds.json" {
		t.Errorf("machine.json %+v", f)
	}
	// A repo that a rule now covers gets no command, and the service file stays.
	_, out, _ = e.add(e.repo)
	for _, c := range printed(out, "add it: ") {
		if slices.Contains(shWords(t, c), two) {
			t.Errorf("shown for a repo a rule covers: %s", c)
		}
	}
	if len(printed(out, "old relay, stopped: ")) != 1 {
		t.Errorf("the stopped service is not listed:\n%s", out)
	}
}

func TestMoveInstallReviewHeadsIsKeptWithoutTheFlag(t *testing.T) {
	e := newOldBox(t)
	e.login()
	for _, c := range []struct {
		args []string
		want bool
	}{{nil, false}, {[]string{"--review-heads"}, true}, {nil, true}, {[]string{"--review-heads=false"}, false}} {
		if code, _, errOut := e.add(e.repo, c.args...); code != 0 || e.record().ReviewHeads != c.want {
			t.Fatalf("%v: exit %d, reviewHeads %v %s", c.args, code, e.record().ReviewHeads, errOut)
		}
	}
}

// delivered records when the pair of e.repo last delivered and last failed.
func (e oldBox) delivered(ack, fail time.Time) {
	e.t.Helper()
	d, err := state.Open(filepath.Join(e.repo, ".git"), e.server)
	if err != nil {
		e.t.Fatal(err)
	}
	if !ack.IsZero() {
		if err := d.WriteLastAck(ack); err != nil {
			e.t.Fatal(err)
		}
	}
	if !fail.IsZero() {
		if err := d.WriteLastFail(fail); err != nil {
			e.t.Fatal(err)
		}
	}
}

// standings are the columns of the command table: how e.repo's old service
// stands.
func (e oldBox) standing(how string) (name, file string) {
	e.t.Helper()
	if how == "only mentions" {
		return "", e.oldFile("rig-relay-0123456789ab.service", []string{"/bin/sh", "-c", "tail -f /var/log/rig-relay.log"})
	}
	name, file = e.old(e.repo)
	switch how {
	case "can run":
		e.mark(name + ".on")
	case "cannot tell":
		e.mark(name + ".err")
	case "cannot tell, its repo is not read":
		file = e.oldFile(name, []string{"/opt/bin/rig-relay", "run", "--server", e.server})
		e.mark(name + ".on")
	}
	return name, file
}

func TestMoveStatusOfARepoAnOldRelaySends(t *testing.T) { // AC2
	now := time.Now()
	for _, c := range []struct {
		name      string
		ack, fail time.Time
		state     string
		exit      int
	}{
		{"delivered", now, now.Add(-time.Hour), "ready", 0},
		{"delivered, never failed", now, time.Time{}, "ready", 0},
		{"failed since", now.Add(-time.Hour), now, "sync_failed", 5},
		{"never delivered", time.Time{}, time.Time{}, "sync_failed", 5},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newOldBox(t)
			e.login()
			name, file := e.standing("can run")
			e.delivered(c.ack, c.fail)
			asked := e.hq.paths()
			code, out, errOut := e.cli("status", "--repo", e.repo, "--json")
			r := report1(t, out)
			if code != c.exit || r.State != c.state {
				t.Errorf("exit %d state %q %s", code, r.State, errOut)
			}
			next := strings.Join(r.NextAction, "\n")
			canon, _ := install.AbsRepo(e.repo)
			install := r.NextAction[len(r.NextAction)-1]
			if !strings.Contains(errOut, file) || !strings.Contains(next, "systemctl --user disable --now "+name) ||
				!slices.Contains(shWords(t, install), "install") || !slices.Contains(shWords(t, install), canon) {
				t.Errorf("next %q, named:\n%s", r.NextAction, errOut)
			}
			if got := e.hq.paths(); got != asked {
				t.Errorf("requests: %s", got)
			}
		})
	}
}

func TestMoveStatusByHowTheOldServiceStands(t *testing.T) { // AC2
	e := newOldBox(t)
	e.login()
	_, wantOut, _ := e.cli("status", "--repo", e.repo, "--json")
	wantState := report1(t, wantOut).State
	for _, how := range []string{"cannot run", "only mentions"} {
		t.Run(how, func(t *testing.T) {
			e := newOldBox(t)
			e.login()
			e.standing(how)
			_, out, errOut := e.cli("status", "--repo", e.repo, "--json")
			if got := report1(t, out).State; got != wantState {
				t.Errorf("state %q, want %q %s", got, wantState, errOut)
			}
		})
	}
	for _, how := range []string{"cannot tell", "cannot tell, its repo is not read"} {
		t.Run(how, func(t *testing.T) {
			e := newOldBox(t)
			e.login()
			_, file := e.standing(how)
			asked := e.hq.paths()
			code, out, errOut := e.cli("status", "--repo", e.repo, "--json")
			r := report1(t, out)
			if code != 1 || r.State != "error" || !strings.Contains(r.Error, file) || e.hq.paths() != asked {
				t.Errorf("exit %d %s %s", code, out, errOut)
			}
			why := "Failed to connect to bus"
			if how != "cannot tell" {
				why = "its repo cannot be read"
			}
			if !strings.Contains(r.Error, why) {
				t.Errorf("no %q in %s", why, r.Error)
			}
		})
	}
}

// added is an installed e.repo, beside which the old service then stands.
func added(t *testing.T) oldBox {
	t.Helper()
	e := newOldBox(t)
	e.login()
	if code, _, errOut := e.add(e.repo); code != 0 {
		t.Fatalf("install: %d %s", code, errOut)
	}
	return e
}

func TestMoveUninstallByHowTheOldServiceStands(t *testing.T) { // AC2
	for _, how := range []string{"can run", "cannot tell", "cannot tell, its repo is not read"} {
		t.Run(how, func(t *testing.T) {
			e := added(t)
			name, file := e.standing(how)
			before, deletes := e.snapshot(), len(e.deletes())
			code, out, errOut := e.cli("uninstall", "--repo", e.repo)
			if code != 1 || strings.Contains(out+errOut, "turned off") {
				t.Errorf("exit %d %s %s", code, out, errOut)
			}
			if !mapsEqual(before, e.snapshot()) || len(e.deletes()) != deletes {
				t.Errorf("something changed or a login ended")
			}
			for _, want := range []string{file, "systemctl --user disable --now " + name, "rig-relay uninstall --repo "} {
				if !strings.Contains(errOut, want) {
					t.Errorf("no %q in:\n%s", want, errOut)
				}
			}
			if how == "cannot tell" && !strings.Contains(errOut, "Failed to connect to bus") {
				t.Errorf("no error in:\n%s", errOut)
			}
		})
	}
	for _, how := range []string{"cannot run", "only mentions"} {
		t.Run(how, func(t *testing.T) {
			e := added(t)
			e.standing(how)
			if code, out, errOut := e.cli("uninstall", "--repo", e.repo); code != 0 || !strings.Contains(out, "turned off") {
				t.Errorf("exit %d %s %s", code, out, errOut)
			}
			e.checkOff()
		})
	}
}

// A linked worktree and a subfolder have the git directory of the repo.
func TestMoveSendsIsByTheGitDirectory(t *testing.T) {
	e := added(t)
	sub := filepath.Join(e.repo, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	name, _ := e.old(sub)
	e.mark(name + ".on")
	if code, _, errOut := e.cli("uninstall", "--repo", e.repo); code != 1 {
		t.Errorf("a service of a subfolder: exit %d %s", code, errOut)
	}
	// The repo is gone: its folder is what the service names.
	if err := os.Remove(filepath.Join(e.unitDir(), name)); err != nil {
		t.Fatal(err)
	}
	name, _ = e.old(e.repo)
	e.mark(name + ".on")
	if err := os.RemoveAll(e.repo); err != nil {
		t.Fatal(err)
	}
	if code, _, errOut := e.cli("uninstall", "--repo", e.repo); code != 1 || !strings.Contains(errOut, name) {
		t.Errorf("a gone folder: exit %d %s", code, errOut)
	}
}

// Each stop of uninstall that no service's repo spelled as the folder reaches.
func TestMoveUninstallStopsWhereTheRepoIsNotReadAsTheFolder(t *testing.T) {
	for name, c := range map[string]struct {
		disk install.Case // of a gone folder; unset where git fails on the folder
		git  bool
		want string
	}{
		"git fails on the folder":      {git: true, want: "bad config"},
		"gone, in another letter case": {disk: install.CaseIgnored, want: "still sent by"},
		"gone, the case is not known":  {disk: install.CaseUnknown, want: "disk ignores letter case"},
	} {
		t.Run(name, func(t *testing.T) {
			e := added(t)
			var repo string
			if c.git {
				repo = filepath.Join(e.repo, "sub")
				if err := os.MkdirAll(repo, 0o755); err != nil {
					t.Fatal(err)
				}
				e.write(filepath.Join(e.repo, ".git", "config"), "[\n")
			} else {
				diskAnswers(t, c.disk)
				repo = filepath.Join(filepath.Dir(e.repo), strings.ToUpper(filepath.Base(e.repo)))
				if err := os.RemoveAll(e.repo); err != nil {
					t.Fatal(err)
				}
			}
			unit, _ := e.old(repo)
			e.mark(unit + ".on")
			before, deletes := e.snapshot(), len(e.deletes())
			code, out, errOut := e.cli("uninstall", "--repo", e.repo)
			if code != 1 || strings.Contains(out+errOut, "turned off") || !strings.Contains(errOut, unit) || !strings.Contains(errOut, c.want) {
				t.Errorf("exit %d %s %s", code, out, errOut)
			}
			if !mapsEqual(before, e.snapshot()) || len(e.deletes()) != deletes {
				t.Errorf("something changed or a login ended")
			}
		})
	}
}

func TestMoveAnotherReposServiceChangesNothing(t *testing.T) { // AC2
	e := added(t)
	two := e.newRepo(t.TempDir(), "Two")
	name, _ := e.old(two)
	e.mark(name + ".on")
	if code, out, errOut := e.cli("status", "--repo", e.repo, "--json"); code != 0 || report1(t, out).State != "ready" {
		t.Errorf("status: %d %s %s", code, out, errOut)
	}
	unsure, _ := e.old(e.newRepo(t.TempDir(), "Three"))
	e.mark(unsure + ".err")
	if code, out, errOut := e.cli("uninstall", "--repo", e.repo); code != 0 || !strings.Contains(out, "turned off") {
		t.Errorf("uninstall: %d %s %s", code, out, errOut)
	}
}

// fakeMac is the platform of macOS with a fake answer for each old label: a
// test of cmd/rig-relay has no fake launchctl. The one service is Linux's.
type fakeMac struct {
	install.Platform
	install.Machine
	asked *[]string
	units string
}

func (m fakeMac) Install(ctx context.Context, s install.Spec, env install.Env) error {
	return m.Platform.Install(ctx, s, env)
}

// AskOld answers as for a label that is disabled and not loaded, unless units
// holds a <label>.on or <label>.err.
func (m fakeMac) AskOld(_ context.Context, label string, _ []string, _ install.Env) (install.Asked, error) {
	*m.asked = append(*m.asked, label)
	out := install.Asked{Stop: [][]string{{"launchctl", "disable", "gui/501/" + label}}}
	if _, err := os.Stat(filepath.Join(m.units, label+".err")); err == nil {
		return out, errors.New("Failed to connect to bus")
	}
	_, err := os.Stat(filepath.Join(m.units, label+".on"))
	out.CanRun = err == nil
	return out, nil
}

// onMac has the commands read macOS's old services and ask fakeMac about them.
func (e oldBox) onMac() *[]string {
	e.t.Helper()
	linux, err := install.For("linux")
	if err != nil {
		e.t.Fatal(err)
	}
	mac, err := install.For("darwin")
	if err != nil {
		e.t.Fatal(err)
	}
	asked := new([]string)
	install.Register("darwin", fakeMac{linux, linux.(install.Machine), asked, e.units})
	goos := installGOOS
	e.t.Cleanup(func() { install.Register("darwin", mac); installGOOS = goos })
	installGOOS = "darwin"
	return asked
}

func TestMoveThisMac14DisabledServices(t *testing.T) { // AC1, row 3
	e := newOldBox(t)
	e.login()
	asked := e.onMac()
	agents := filepath.Join(e.home, "Library", "LaunchAgents")
	if err := os.MkdirAll(agents, 0o755); err != nil {
		t.Fatal(err)
	}
	const labels = "io.github.aindriub.rig-relay."
	var want []string
	for i := range 14 {
		repo := e.newRepo(t.TempDir(), "R"+string(rune('a'+i)))
		label := labels + install.ID(repo)
		want = append(want, label)
		args := ""
		for _, a := range []string{"/opt/bin/rig-relay", "run", "--repo", repo, "--server", e.server} {
			args += "<string>" + a + "</string>"
		}
		e.write(filepath.Join(agents, label+".plist"), "<plist version=\"1.0\"><dict><key>Label</key><string>"+label+
			"</string><key>ProgramArguments</key><array>"+args+"</array><key>RunAtLoad</key><true/></dict></plist>\n")
	}
	code, out, errOut := e.cli("install", "--repo", e.repo, "--rig", filepath.Join(e.bin, "rig"))
	if code != 0 {
		t.Fatalf("exit %d %s %s", code, out, errOut)
	}
	slices.Sort(*asked)
	slices.Sort(want)
	if !slices.Equal(*asked, want) {
		t.Errorf("asked %q", *asked)
	}
	if got := printed(out, "old relay, stopped: "); len(got) != 14 {
		t.Errorf("listed %d:\n%s", len(got), out)
	}
}

// AC5: serve goes on from what v0.11.2 left.
func TestMoveServeGoesOnFromWhatTheOldRelayLeft(t *testing.T) {
	for _, mode := range []string{"builtin", "oidc"} {
		t.Run(mode, func(t *testing.T) {
			e := newOldBox(t)
			e.hq.mode = mode
			// The feed after the position c1 holds e2 only.
			e.write(filepath.Join(e.bin, "rig"), `#!/bin/sh
case "$1" in
workflow) echo '{"workflow":{"name":"kit-loop","version":3}}';;
events) while [ $# -gt 0 ]; do [ "$1" = --cursor-file ] && CF="$2"; shift; done
  P=; [ -f "$CF" ] && read -r P < "$CF"
  case "$P" in
  c2) ;;
  c1) echo c2 > "$CF"; echo '{"format":1,"event":{"id":"e2","kind":"note"},"task":{"id":"t-1"}}';;
  *) echo c2 > "$CF"; echo '{"format":1,"event":{"id":"e1","kind":"note"},"task":{"id":"t-1"}}';;
  esac;;
esac
exit 0
`)
			e.login()
			e.allow(orgRepo)
			common := filepath.Join(e.repo, ".git")
			d, err := state.Open(common, e.server)
			if err != nil {
				t.Fatal(err)
			}
			clone, err := d.CloneID()
			if err != nil {
				t.Fatal(err)
			}
			e.write(state.NewReader(common, e.server).CursorPath(), "c1\n")
			// The login entry as v0.11.2 writes it: it names no repo.
			account := svcAccount(e.server, clone)
			e.hq.mu.Lock()
			e.hq.svc["old-secret"], e.hq.svcKey["old-id"] = "old-id", orgRepo+"|"+clone
			e.hq.mu.Unlock()
			entry := `{"kind":"bearer","token":"old-secret","id":"old-id","expires_at":"2099-01-01T00:00:00Z"}`
			if err := secret.File(e.store).Set(context.Background(), account, entry); err != nil {
				t.Fatal(err)
			}
			// The repo is recorded as on: under a temporary folder a rule alone
			// adds none. The record names no key, team or login.
			real, err := filepath.EvalSymlinks(common)
			if err != nil {
				t.Fatal(err)
			}
			if err := machine.Update(filepath.Join(e.cfgDir, "machine.json"), func(f *machine.File) error {
				f.Repos = append(f.Repos, machine.Repo{CommonDir: real, Server: e.server, On: true})
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			stop := e.serve()
			e.until("the next event", func() bool { return len(e.hq.calls("POST", "/v1/events")) > 0 })
			stop()
			posts := e.hq.calls("POST", "/v1/events")
			all := ""
			for _, p := range posts {
				all += p.Body
			}
			if strings.Contains(all, `"e1"`) || !strings.Contains(all, `"e2"`) {
				t.Errorf("sent %s", all)
			}
			mints := len(e.hq.calls("POST", "/v1/relay-tokens"))
			now, err := secret.File(e.store).Get(context.Background(), account)
			if err != nil {
				t.Fatal(err)
			}
			var got struct{ Token string }
			if err := json.Unmarshal([]byte(now), &got); err != nil {
				t.Fatal(err)
			}
			e.hq.mu.Lock()
			ended := e.hq.revoked["old-id"]
			e.hq.mu.Unlock()
			switch mode {
			case "builtin":
				if mints != 1 || got.Token == "old-secret" || !ended {
					t.Errorf("%d new tokens, entry changed %v, old ended %v", mints, got.Token != "old-secret", ended)
				}
			default:
				if mints != 0 || now != entry || ended {
					t.Errorf("%d new tokens, entry %s", mints, now)
				}
			}
		})
	}
}

// Each cell of install's row, alone, with and without --repo.
func TestMoveInstallByHowTheOldServiceStands(t *testing.T) { // AC2
	for _, c := range []struct {
		how  string
		exit int
		says string // on stdout or stderr
	}{
		{"can run", 1, "stop: "},
		{"cannot tell", 1, "Failed to connect to bus"},
		{"cannot run", 0, "old relay, stopped: "},
		{"only mentions", 0, "warning: "},
	} {
		for _, withRepo := range []bool{false, true} {
			name := c.how + ", install"
			if withRepo {
				name += " --repo"
			}
			t.Run(name, func(t *testing.T) {
				e := newOldBox(t)
				e.login()
				_, file := e.standing(c.how)
				args := []string{"--rig", filepath.Join(e.bin, "rig")}
				if withRepo {
					args = append(args, "--repo", e.repo)
				}
				before := e.hq.paths()
				code, out, errOut := e.cli("install", args...)
				if all := out + errOut; code != c.exit || !strings.Contains(all, c.says) || !strings.Contains(all, file) {
					t.Errorf("exit %d %s", code, all)
				}
				_, err := os.Stat(e.machineUnit())
				if went := err == nil; went != (c.exit == 0) {
					t.Errorf("the one service installed: %v", went)
				}
				if c.exit != 0 && e.hq.paths() != before {
					t.Errorf("requests: %s", e.hq.paths())
				}
			})
		}
	}
}

// f-mwnd: status of a repo is read only from the pairs of that repo.
func TestMoveStatusReadsOnlyThePairsOfTheRepo(t *testing.T) {
	for _, otherFirst := range []bool{true, false} {
		e := newOldBox(t)
		e.login()
		// A repo written out in a shell command has no $ in its path.
		e.repo = e.newRepo(t.TempDir(), "One")
		two := e.newRepo(t.TempDir(), "Two")
		canon, _ := install.AbsRepo(e.repo)
		one := "/opt/bin/rig-relay run --repo '" + canon + "' --server " + e.server
		other := "/opt/bin/rig-relay run --repo '" + two + "' --server https://other.example"
		text := one + " & " + other
		if otherFirst {
			text = other + " & " + one
		}
		name := "rig-relay-0123456789ab.service"
		e.oldFile(name, []string{"/bin/sh", "-c", text})
		e.mark(name + ".on")
		e.delivered(time.Now(), time.Time{})
		code, out, errOut := e.cli("status", "--repo", e.repo, "--json")
		r := report1(t, out)
		if code != 0 || r.State != "ready" || r.Server != e.server {
			t.Errorf("other first %v: exit %d state %q server %q %s", otherFirst, code, r.State, r.Server, errOut)
		}
		w := shWords(t, r.NextAction[len(r.NextAction)-1])
		if i := slices.Index(w, "--server"); i < 0 || w[i+1] != e.server || slices.Contains(w, "https://other.example") {
			t.Errorf("other first %v: next %q", otherFirst, w)
		}
	}
}

// f-k87g: a service whose list of repos may be incomplete may send this one.
func TestMoveAnIncompleteListCannotBeTold(t *testing.T) {
	e := added(t)
	two := e.newRepo(t.TempDir(), "Two")
	name := "rig-relay-0123456789ab.service"
	e.oldFile(name, []string{"/bin/sh", "-c", "/opt/bin/rig-relay run --repo '" + two + "' --server " + e.server + "; . /etc/more-relays"})
	e.mark(name + ".on")
	before, deletes := e.snapshot(), len(e.deletes())
	for _, cmd := range []string{"status", "uninstall"} {
		code, out, errOut := e.cli(cmd, "--repo", e.repo)
		if all := out + errOut; code != 1 || !strings.Contains(all, name) || !strings.Contains(errOut, "may be incomplete") ||
			strings.Contains(all, "turned off") {
			t.Errorf("%s: exit %d %s", cmd, code, all)
		}
	}
	if !mapsEqual(before, e.snapshot()) || len(e.deletes()) != deletes {
		t.Errorf("something changed or a login ended")
	}
	// One that cannot run changes nothing.
	if err := os.Remove(filepath.Join(e.units, name+".on")); err != nil {
		t.Fatal(err)
	}
	if code, out, errOut := e.cli("uninstall", "--repo", e.repo); code != 0 || !strings.Contains(out, "turned off") {
		t.Errorf("stopped: %d %s %s", code, out, errOut)
	}
}

// oddUnit is a stopped service whose file is not as install writes it.
func (e oldBox) oddUnit(argv []string) {
	e.t.Helper()
	file := e.oldFile("rig-relay-0123456789ab.service", argv)
	b, err := os.ReadFile(file)
	if err != nil {
		e.t.Fatal(err)
	}
	e.write(file, strings.Replace(string(b), "[Service]\n", "[Service]\nNice=10\n", 1))
}

// f-1mb1: the command for a file that is not plain keeps what is written out.
func TestMoveShownInstallCommandOfAnOddFileKeepsWhatIsWritten(t *testing.T) {
	e := newOldBox(t)
	e.login()
	// A repo written out in such a file has no $ in its path.
	canon, _ := install.AbsRepo(e.newRepo(t.TempDir(), "One"))
	store, _ := filepath.EvalSymlinks(e.store)
	e.oddUnit([]string{"/opt/bin/rig-relay", "run", "--repo", canon, "--server", e.server, "--store", "file",
		"--store-file", store, "--remote", "upstream", "--environment", "lab 1", "--review-heads"})
	_, out, errOut := e.add(e.newRepo(t.TempDir(), "Other"))
	shown := printed(out, "add it: ")
	if len(shown) != 1 {
		t.Fatalf("shown %q %s %s", shown, out, errOut)
	}
	w := shWords(t, shown[0])
	for flag, want := range map[string]string{"--repo": canon, "--server": e.server, "--store": "file",
		"--store-file": store, "--remote": "upstream", "--environment": "lab 1"} {
		if i := slices.Index(w, flag); i < 0 || w[i+1] != want {
			t.Errorf("%s is not %q in %q", flag, want, w)
		}
	}
	if !slices.Contains(w, "--review-heads") {
		t.Errorf("%q", w)
	}
}

// f-1mb1: each command of a file gets its own values, and what cannot be given
// is named.
func TestMoveShownInstallCommandTakesOnlyItsOwnValues(t *testing.T) {
	e := newOldBox(t)
	e.login()
	two, three := e.newRepo(t.TempDir(), "Two"), e.newRepo(t.TempDir(), "Three")
	run := "/opt/bin/rig-relay run --server " + e.server + " --repo "
	e.oldFile("rig-relay-0123456789ab.service", []string{"/bin/sh", "-c",
		run + "'" + two + "' --remote first --environment one --review-heads & " +
			run + "'" + three + "' --remote \"$R\" --environment two --store file --store-file rel --interval 7s"})
	_, out, errOut := e.add(e.repo)
	got := map[string][]string{}
	for _, c := range printed(out, "add it: ") {
		w := shWords(t, c)
		got[w[slices.Index(w, "--repo")+1]] = w
	}
	a, b := strings.Join(got[two], " "), strings.Join(got[three], " ")
	if !strings.Contains(a, "--environment one --remote first --review-heads") {
		t.Errorf("two: %q %s %s", a, out, errOut)
	}
	if !strings.Contains(b, "--environment two") || strings.Contains(b, "--remote") ||
		strings.Contains(b, "--store") || strings.Contains(b, "--review-heads") {
		t.Errorf("three: %q", b)
	}
	lost := strings.Join(printed(out, "not kept: "), "\n")
	for _, want := range []string{"--remote", "--store", "--store-file", "--interval"} {
		if !strings.Contains(lost, want) {
			t.Errorf("%s is not named as not kept:\n%s", want, out)
		}
	}
}

// unreadable writes an old service of another repo that cannot be read for its
// permissions, or is not parsed, and marks how it stands.
func (e oldBox) unreadable(goos, kind, standing string) (file string) {
	e.t.Helper()
	name := "rig-relay-0123456789ab.service"
	file = filepath.Join(e.unitDir(), name)
	text := "[Service]\nExecStart=/opt/bin/rig-relay run --repo \"/src/a\n"
	if goos == "darwin" {
		name = "io.github.aindriub.rig-relay.0123456789ab"
		file = filepath.Join(e.home, "Library", "LaunchAgents", name+".plist")
		text = "bplist00"
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		e.t.Fatal(err)
	}
	e.write(file, text)
	if kind == "no permission" {
		if err := os.Chmod(file, 0); err != nil {
			e.t.Fatal(err)
		}
	}
	switch standing {
	case "can run":
		e.mark(name + ".on")
	case "cannot tell":
		e.mark(name + ".err")
	}
	return file
}

// Row 12: each cell, for a file that cannot be read or parsed.
func TestMoveAFileThatIsNotRead(t *testing.T) {
	for _, goos := range []string{"linux", "darwin"} {
		for _, kind := range []string{"no permission", "not parsed"} {
			for _, standing := range []string{"can run", "cannot run", "cannot tell"} {
				for _, cmd := range []string{"install", "install --repo", "status", "uninstall"} {
					t.Run(goos+", "+kind+", "+standing+", "+cmd, func(t *testing.T) {
						notReadCell(t, goos, kind, standing, cmd)
					})
				}
			}
		}
	}
}

func notReadCell(t *testing.T, goos, kind, standing, cmd string) {
	var e oldBox
	installing := strings.HasPrefix(cmd, "install")
	if installing {
		e = newOldBox(t)
		e.login()
	} else {
		e = added(t)
	}
	if goos == "darwin" {
		e.onMac()
	}
	file := e.unreadable(goos, kind, standing)
	args := []string{cmd, "--repo", e.repo}
	switch cmd {
	case "install":
		args = []string{"install", "--rig", filepath.Join(e.bin, "rig")}
	case "install --repo":
		args = []string{"install", "--rig", filepath.Join(e.bin, "rig"), "--repo", e.repo}
	}
	before, asked, deletes := e.snapshot(), e.hq.paths(), len(e.deletes())
	code, out, errOut := e.cli(args[0], args[1:]...)
	all := out + errOut
	if strings.Contains(all, "no relay command") {
		t.Errorf("says that no command was read:\n%s", all)
	}
	if standing == "cannot run" {
		if code != 0 {
			t.Fatalf("exit %d %s", code, all)
		}
		switch {
		case installing && (!strings.Contains(all, "old relay, stopped: "+file) || !strings.Contains(all, "could not be read")):
			t.Errorf("not listed:\n%s", all)
		case cmd == "uninstall" && !strings.Contains(out, "turned off"):
			t.Errorf("not turned off:\n%s", all)
		}
		return
	}
	// Said only where it is so.
	if got := strings.Contains(all, "not known whether it can run"); got != (standing == "cannot tell") {
		t.Errorf("not known whether it can run: %v in:\n%s", got, all)
	}
	for _, want := range []string{file, "could not be read"} {
		if !strings.Contains(all, want) {
			t.Errorf("no %q in:\n%s", want, all)
		}
	}
	if code != 1 || standing == "cannot tell" && !strings.Contains(all, "Failed to connect to bus") {
		t.Errorf("exit %d %s", code, all)
	}
	if !mapsEqual(before, e.snapshot()) || len(e.deletes()) != deletes || installing && e.hq.paths() != asked {
		t.Errorf("something changed, was requested or a login ended")
	}
}

// AC3 for row 6: a timer that only the file reader knows of.
func TestMoveStopCommandsStopATimerSystemdHasNotLoaded(t *testing.T) {
	e := newOldBox(t)
	e.login()
	name, _ := e.old(e.repo)
	timer := strings.TrimSuffix(name, ".service") + ".timer"
	e.write(filepath.Join(e.unitDir(), timer), "[Timer]\nOnBootSec=1min\nOnUnitActiveSec=30s\n\n[Install]\nWantedBy=timers.target\n")
	e.mark(timer + ".on")
	args := []string{"--rig", filepath.Join(e.bin, "rig")}
	code, out, errOut := e.cli("install", args...)
	stops := printed(out+errOut, "stop: ")
	if code != 1 || len(stops) == 0 || !strings.Contains(stops[0], timer) {
		t.Fatalf("exit %d %s %s", code, out, errOut)
	}
	for _, c := range stops {
		cmd := exec.Command("/bin/sh", "-c", c)
		cmd.Env = append(os.Environ(), "PATH="+e.bin)
		if o, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%s: %v %s", c, err, o)
		}
	}
	if code, out, errOut := e.cli("install", args...); code != 0 {
		t.Errorf("after the commands: exit %d %s %s", code, out, errOut)
	}
}

// Another repo's service that can run blocks status and uninstall only when its
// file may hide another repo.
func TestMoveAnotherReposFileBlocksOnlyIfItMayHideARepo(t *testing.T) {
	edit := func(old, new string) func(oldBox, string) {
		return func(e oldBox, file string) {
			b, err := os.ReadFile(file)
			if err != nil {
				e.t.Fatal(err)
			}
			e.write(file, strings.Replace(string(b), old, new, 1))
		}
	}
	line := func(s string) func(oldBox, string) { return edit("[Service]\n", "[Service]\n"+s+"\n") }
	dropIn := func(e oldBox, file string) {
		if err := os.MkdirAll(file+".d", 0o755); err != nil {
			e.t.Fatal(err)
		}
		e.write(filepath.Join(file+".d", "x.conf"), "[Service]\nNice=1\n")
	}
	timerDropIn := func(e oldBox, file string) {
		timer := strings.TrimSuffix(file, ".service") + ".timer"
		e.write(timer, "[Timer]\nOnBootSec=1min\nOnUnitActiveSec=30s\n\n[Install]\nWantedBy=timers.target\n")
		if err := os.MkdirAll(timer+".d", 0o755); err != nil {
			e.t.Fatal(err)
		}
		e.write(filepath.Join(timer+".d", "x.conf"), "[Timer]\nOnBootSec=2min\n")
	}
	for _, c := range []struct {
		name  string
		hides bool
		// argv replaces the words of the command, which end in the repo.
		argv func(program, repo, server string) []string
		then func(oldBox, string)
	}{
		{name: "as install writes it"},
		{name: "Nice", then: line("Nice=10")},
		{name: "an EnvironmentFile", then: line("EnvironmentFile=/h/env")},
		{name: "a variable that is set", then: line(`Environment="A=b"`)},
		{name: "a drop-in of its timer", then: timerDropIn},
		{name: "a server that is not read", argv: func(p, repo, _ string) []string {
			return []string{p, "run", "--repo", repo, "--server", "not a server"}
		}},
		{name: "a program that is not there", argv: func(_, repo, server string) []string {
			return []string{"/nonexistent/rig-relay", "run", "--repo", repo, "--server", server}
		}},
		{name: "an unrecognised relay command", hides: true, then: line("ExecStartPre=/bin/sh /h/bin/rig-relay.sh run --repo /src/a")},
		{name: "a shell variable on another line", hides: true, then: line(`ExecStartPre=/bin/sh -c "$$CMD"`)},
		{name: "a wrapped command", hides: true, argv: func(p, repo, server string) []string {
			return []string{"/bin/sh", "-c", p + " run --repo '" + repo + "' --server " + server}
		}},
		{name: "a drop-in", hides: true, then: dropIn},
		{name: "a variable in the command", hides: true, then: edit(` "run"`, ` "run" $MORE`)},
		{name: "a line that is not a setting", hides: true, then: line("what")},
		{name: "a continued line", hides: true, then: line(`Nice=10 \`)},
		{name: "a control character", hides: true, then: line("Nice=10\r")},
		{name: "a line that is not parsed", hides: true, then: line(`ExecStartPre=/bin/true "`)},
		{name: "a repo that is not read", hides: true, argv: func(p, _, server string) []string {
			return []string{p, "run", "--repo", "x", "--server", server}
		}},
		{name: "a program by name", hides: true, argv: func(_, repo, server string) []string {
			return []string{"rig-relay", "run", "--repo", repo, "--server", server}
		}},
		{name: "a program that cannot be read", hides: true, argv: func(p, repo, server string) []string {
			if err := os.Chmod(p, 0); err != nil {
				t.Fatal(err)
			}
			return []string{p, "run", "--repo", repo, "--server", server}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := added(t)
			two := e.newRepo(t.TempDir(), "Two")
			canon, _ := install.AbsRepo(two)
			program := filepath.Join(e.units, "rig-relay")
			e.write(program, "\x7fELF")
			argv := []string{program, "run", "--repo", canon, "--server", e.server}
			if c.argv != nil {
				argv = c.argv(program, canon, e.server)
			}
			name := "rig-relay-0123456789ab.service"
			file := e.oldFile(name, argv)
			if c.then != nil {
				c.then(e, file)
			}
			e.mark(name + ".on")
			e.checkAnotherRepo(c.hides, name)
		})
	}
	t.Run("no RunAtLoad", func(t *testing.T) {
		e := added(t)
		e.onMac()
		two := e.newRepo(t.TempDir(), "Two")
		label := "io.github.aindriub.rig-relay.0123456789ab"
		args := ""
		for _, a := range []string{"/opt/bin/rig-relay", "run", "--repo", two, "--server", e.server} {
			args += "<string>" + a + "</string>"
		}
		agents := filepath.Join(e.home, "Library", "LaunchAgents")
		if err := os.MkdirAll(agents, 0o755); err != nil {
			t.Fatal(err)
		}
		e.write(filepath.Join(agents, label+".plist"), "<plist version=\"1.0\"><dict><key>Label</key><string>"+label+
			"</string><key>ProgramArguments</key><array>"+args+"</array></dict></plist>\n")
		e.mark(label + ".on")
		e.checkAnotherRepo(false, label)
	})
}

// checkAnotherRepo runs status and uninstall of e.repo beside a service of
// another repo that can run.
func (e oldBox) checkAnotherRepo(hides bool, name string) {
	e.t.Helper()
	code, out, errOut := e.cli("status", "--repo", e.repo, "--json")
	r := report1(e.t, out)
	if !hides {
		if code != 0 || r.State != "ready" {
			e.t.Errorf("status: %d %s %s", code, out, errOut)
		}
		if code, out, errOut := e.cli("uninstall", "--repo", e.repo); code != 0 || !strings.Contains(out, "turned off") {
			e.t.Errorf("uninstall: %d %s %s", code, out, errOut)
		}
		return
	}
	before, deletes := e.snapshot(), len(e.deletes())
	ucode, uout, uerr := e.cli("uninstall", "--repo", e.repo)
	for cmd, got := range map[string]struct {
		code int
		text string
	}{"status": {code, r.Error}, "uninstall": {ucode, uout + uerr}} {
		if got.code != 1 || !strings.Contains(got.text, name) || !strings.Contains(got.text, "may be incomplete") ||
			strings.Contains(got.text, "turned off") || strings.Contains(got.text, "not known whether it can run") {
			e.t.Errorf("%s: exit %d %s", cmd, got.code, got.text)
		}
	}
	if !mapsEqual(before, e.snapshot()) || len(e.deletes()) != deletes {
		e.t.Errorf("something changed or a login ended")
	}
}

// A folder that is gone has the git directories of its records (f-sp1k).
func TestMoveUninstallOfAGoneFolderIsByTheGitDirectoryOfItsRecords(t *testing.T) { // AC2
	for name, c := range map[string]struct {
		clones int    // that a was a worktree of, each installed
		sends  string // the worktree or repo of the old service
		on     bool
		want   string // in the refusal, "" where uninstall goes on
	}{
		"another worktree":              {clones: 1, sends: "b0", on: true, want: "still sent by"},
		"it cannot run":                 {clones: 1, sends: "b0"},
		"the first of two clones":       {clones: 2, sends: "b0", on: true, want: "still sent by"},
		"the second of two clones":      {clones: 2, sends: "b1", on: true, want: "still sent by"},
		"another git directory":         {clones: 1, sends: "other", on: true},
		"its git directory is not read": {clones: 1, sends: "broken", on: true, want: "may still be sent"},
	} {
		t.Run(name, func(t *testing.T) {
			e := added(t)
			root := t.TempDir()
			a := filepath.Join(root, "a")
			repos := map[string]string{"other": e.newRepo(filepath.Join(root, "other"), "Other"), "broken": e.newRepo(filepath.Join(root, "broken"), "Broken")}
			for i := range c.clones {
				n := strconv.Itoa(i)
				src := e.newRepo(filepath.Join(root, "src"+n), "Two"+n)
				e.git(src, "commit", "-q", "--allow-empty", "-m", "x")
				bare := filepath.Join(root, "r"+n+".git")
				e.git(root, "clone", "-q", "--bare", src, bare)
				e.git(bare, "remote", "set-url", "origin", "git@github.com:Org/Two"+n+".git")
				repos["b"+n] = filepath.Join(root, "b"+n)
				e.git(bare, "worktree", "add", "-q", "--detach", repos["b"+n])
				e.git(bare, "worktree", "add", "-q", "--detach", a)
				if code, _, errOut := e.add(a); code != 0 {
					t.Fatalf("install: %d %s", code, errOut)
				}
				if err := os.RemoveAll(a); err != nil {
					t.Fatal(err)
				}
			}
			e.write(filepath.Join(repos["broken"], ".git", "config"), "[\n")
			unit, _ := e.old(repos[c.sends])
			if c.on {
				e.mark(unit + ".on")
			}
			before, deletes := e.snapshot(), len(e.deletes())
			code, out, errOut := e.cli("uninstall", "--repo", a)
			if c.want == "" {
				if code != 0 || !strings.Contains(out, "turned off") || len(e.deletes()) == deletes {
					t.Errorf("exit %d %s %s", code, out, errOut)
				}
				return
			}
			if code != 1 || strings.Contains(out+errOut, "turned off") || !strings.Contains(errOut, unit) || !strings.Contains(errOut, c.want) {
				t.Errorf("exit %d %s %s", code, out, errOut)
			}
			if !mapsEqual(before, e.snapshot()) || len(e.deletes()) != deletes {
				t.Errorf("something changed or a login ended")
			}
		})
	}
}

// A wrapper named like a release file runs the relay it is given (f-z5w5).
func TestMoveAWrapperNamedLikeARelayIsAskedAbout(t *testing.T) {
	e := added(t)
	name := "my-job.service"
	e.oldFile(name, []string{"/h/bin/rig-relay-env", "/opt/bin/rig-relay", "run", "--repo", e.repo, "--server", e.server})
	e.mark(name + ".on")
	deletes := len(e.deletes())
	for cmd, f := range map[string]func() (int, string, string){
		"install":   func() (int, string, string) { return e.add(e.repo) },
		"uninstall": func() (int, string, string) { return e.cli("uninstall", "--repo", e.repo) },
	} {
		if code, out, errOut := f(); code != 1 || !strings.Contains(out+errOut, name) {
			t.Errorf("%s: exit %d %s %s", cmd, code, out, errOut)
		}
	}
	if got := len(e.deletes()); got != deletes {
		t.Errorf("a login ended: %d deletes, want %d", got, deletes)
	}
}

func TestMoveUnrecognisedCommandProtectsLogin(t *testing.T) {
	e := added(t)
	name := "job.service"
	e.oldFile(name, []string{"/bin/sh", "/h/bin/rig-relay.sh", "run", "--repo", e.repo, "--server", e.server})
	e.mark(name + ".on")
	deletes := len(e.deletes())
	for _, cmd := range []string{"install", "status", "uninstall"} {
		code, out, errOut := e.cli(cmd, "--repo", e.repo)
		if code != 1 || !strings.Contains(out+errOut, name) {
			t.Errorf("%s: exit %d %s %s", cmd, code, out, errOut)
		}
	}
	if got := len(e.deletes()); got != deletes {
		t.Errorf("a login ended: %d deletes, want %d", got, deletes)
	}
}
