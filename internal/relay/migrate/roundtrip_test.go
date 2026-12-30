package migrate

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/AindriuB/rig-hq/internal/relay/install"
	"github.com/AindriuB/rig-hq/internal/relay/machine"
)

// binaryNames are the names a release, a kept version or a copy may have.
var binaryNames = []string{"rig-relay", "rig-relay-darwin-arm64", "rig-relay-linux-arm64", "rig-relay-0.11.1", "relay"}

// latin1Config moves XDG_CONFIG_HOME to a folder whose name is not valid UTF-8,
// where the file system allows one.
func (b *box) latin1Config(t *testing.T) {
	dir := b.xdg + "-andr\xe9"
	if os.Mkdir(dir, 0o755) != nil {
		return
	}
	b.xdg = dir
	t.Setenv("XDG_CONFIG_HOME", dir)
	was := b.env.Getenv
	b.env.Getenv = func(k string) string {
		if k == "XDG_CONFIG_HOME" {
			return dir
		}
		return was(k)
	}
}

// installed is one service as install writes it, and what Find should say.
type installed struct {
	files []string
	want  Service
}

func TestOldServiceUnderstandsWhatInstallWrites(t *testing.T) {
	for _, goos := range platforms {
		for mode, every := range map[string]time.Duration{"loop": 0, "timer": 5 * time.Minute} {
			for _, bin := range binaryNames {
				t.Run(goos+" "+mode+" "+bin, func(t *testing.T) { roundTrip(t, goos, bin, every) })
			}
		}
	}
}

// roundTrip takes what install writes through Find, Stop, Move, Restore, Find
// and Start.
func roundTrip(t *testing.T, goos, bin string, every time.Duration) {
	ctx := context.Background()
	b := newBox(t, goos)
	if goos == "linux" {
		b.latin1Config(t)
	}
	program := filepath.Join(b.home, "bin", bin)
	write(t, program, "\x7fELF", 0o755)
	cfg := filepath.Join(b.home, "my é 5%.json")
	store := filepath.Join(b.home, "store é 5%.json")

	// The last is in loop mode in both runs, beside the timers of the others.
	names := []string{`my repo/50% "x" & <é>`, `a\b`, "c\u0085d", `e\`, "plain"}
	clones := map[string]any{}
	var repos []string
	for _, n := range names {
		repo := filepath.Join(b.home, "src") + "/" + n
		clones[gitRepo(t, repo)] = map[string]any{"remote": "fork"}
		repos = append(repos, repo)
	}
	config(t, cfg, map[string]any{"clones": clones})

	all := map[string]installed{} // by service file
	for i, repo := range repos {
		spec := install.Spec{Repo: repo, RigRelay: program, Rig: "/opt/é 5%/rig", Server: hq, Config: cfg,
			Path: `/a b/50%:/é/"q":/usr/bin`, Environment: `lap "é" 5%`, Store: "file", StoreFile: store}
		if names[i] != "plain" {
			spec.Timer = every
		}
		if spec.Timer == 0 {
			spec.Interval = "5s"
		}
		id := install.ID(repo)
		s := installed{want: Service{Repo: repo, Server: hq, Rig: spec.Rig, Config: cfg, Account: hq, Remote: "fork",
			Store: machine.Store{Kind: "file", File: store}, Environment: spec.Environment, EnvironmentSource: "flag",
			NotKept: []string{"--interval"}, Pairs: []Pair{{repo, hq}}}}
		if spec.TimerMode() {
			s.want.NotKept = []string{"--once", "timer mode"}
		}
		if goos == "darwin" {
			s.want.Name = "io.github.aindriub.rig-relay." + id
			s.want.File = b.file(s.want.Name)
			s.files = []string{s.want.File}
			write(t, s.want.File, plistText(spec, "/h/Library/Logs/rig-relay/"+id+".log"), 0o644)
		} else {
			s.want.Name = "rig-relay-" + id + ".service"
			s.want.File = b.file("rig-relay-" + id)
			s.files = []string{s.want.File}
			write(t, s.want.File, serviceText(spec), 0o644)
			if spec.TimerMode() {
				timer := filepath.Join(b.dir(), "rig-relay-"+id+".timer")
				write(t, timer, timerText(spec), 0o600)
				s.want.Timers, s.want.TimerFiles = []string{filepath.Base(timer)}, []string{timer}
				s.files = append(s.files, timer)
			}
			// What install writes for these two is left alone, and only these.
			odd := map[string]string{"c\u0085d": "it has a control character", `e\`: "line 2 is continued with a backslash"}
			if why := odd[names[i]]; why != "" {
				w := Service{File: s.want.File, Name: s.want.Name, Timers: s.want.Timers, TimerFiles: s.want.TimerFiles,
					Repo: repo, Server: hq, NotKept: s.want.NotKept, Pairs: s.want.Pairs, Partial: true, Problems: []string{why}}
				if spec.TimerMode() {
					w.Problems = []string{"in its timer, " + why, why}
				}
				// A repo with a backslash is not taken as written out.
				if names[i] == `e\` {
					w.Repo, w.Pairs = "", []Pair{{"", hq}}
				}
				s.want = w
			}
		}
		all[s.want.File] = s
	}
	machineSpec := install.MachineSpec{RigRelay: program, Rig: "/opt/bin/rig", Config: cfg, Interval: "5s", Path: "/usr/bin"}
	if goos == "darwin" {
		write(t, b.file("io.github.aindriub.rig-relay.machine"), machinePlistText(machineSpec, "/h/x.log"), 0o644)
	} else {
		write(t, b.file("rig-relay-machine"), machineServiceText(machineSpec), 0o644)
	}

	// The caller's git variables are not the service's.
	elsewhere := filepath.Join(b.home, "elsewhere")
	gitRepo(t, elsewhere)
	for k, v := range map[string]string{"GIT_DIR": "/.git", "GIT_COMMON_DIR": "/.git", "GIT_WORK_TREE": ""} {
		t.Setenv(k, elsewhere+v)
	}

	before := tree(t, b.dir())
	found := b.find(t, nil)
	if len(found) != len(all) {
		t.Fatalf("found %d of %d: %+v", len(found), len(all), found)
	}
	var movable []Service
	for _, s := range found {
		if want := all[s.File].want; !reflect.DeepEqual(s, want) {
			t.Errorf("got  %#v\nwant %#v", s, want)
		}
		if s.Understood() {
			movable = append(movable, s)
		}
	}

	var c, wantCalls calls
	machinePath := filepath.Join(b.home, "relay", "machine.json")
	bk := NewBackup(machinePath)
	var moved []string
	for _, s := range movable {
		if err := Stop(ctx, &c, s, b.env); err != nil {
			t.Fatal(err)
		}
		if err := bk.Move(s); err != nil {
			t.Fatal(err)
		}
		for _, unit := range append(slices.Clone(s.Timers), s.Name) {
			wantCalls = append(wantCalls, "disable "+unit)
		}
		moved = append(moved, all[s.File].files...)
	}
	for _, path := range moved {
		if !gone(path) {
			t.Errorf("%s was not moved", path)
		}
	}
	r, err := Restore(machinePath)
	slices.Sort(moved)
	if err != nil || !slices.Equal(r.Files, moved) || len(r.Conflicts) != 0 {
		t.Fatalf("%q conflicts %q %v\nwant %q", r.Files, r.Conflicts, err, moved)
	}
	if after := tree(t, b.dir()); !reflect.DeepEqual(after, before) {
		t.Errorf("not as they were:\n%v\n%v", after, before)
	}
	if again := b.find(t, nil); !reflect.DeepEqual(again, found) {
		t.Errorf("found again %#v", again)
	}
	for _, s := range movable {
		if err := Start(ctx, &c, s, b.env); err != nil {
			t.Fatal(err)
		}
		unit := s.Name
		if len(s.Timers) > 0 {
			unit = s.Timers[0]
		}
		wantCalls = append(wantCalls, "start "+unit)
	}
	if !slices.Equal(c, wantCalls) {
		t.Errorf("calls %q\nwant  %q", c, wantCalls)
	}
}

// Under any name a script is not read, and a name that is not rig-relay's counts
// only in a file named as install names it, with rig-relay's flags.
func TestOldServiceBinaryNames(t *testing.T) {
	args := []string{"run", "--repo", "/src/a", "--server", hq}
	for _, goos := range platforms {
		own := "rig-relay-0123456789ab"
		if goos == "darwin" {
			own = "io.github.aindriub.rig-relay.0123456789ab"
		}
		find := func(t *testing.T, label, program, head string, argv ...string) []Service {
			b := newBox(t, goos)
			path := filepath.Join(b.home, program)
			write(t, path, head, 0o755)
			b.put(t, svc{name: label, argv: append([]string{path}, argv...)})
			return b.find(t, nil)
		}
		for _, program := range binaryNames {
			t.Run(goos+" script "+program, func(t *testing.T) {
				got := find(t, own, program, "#!/bin/sh\n", args...)
				if len(got) != 1 || got[0].Understood() || !strings.Contains(strings.Join(got[0].Problems, ";"), "wrapper script") {
					t.Errorf("%+v", got)
				}
			})
		}
		t.Run(goos+" another label", func(t *testing.T) {
			if got := find(t, "com.me.sender", "relay", "\x7fE", args...); len(got) != 0 {
				t.Errorf("%+v", got)
			}
		})
		for name, argv := range map[string][]string{
			"another flag":  append(slices.Clone(args), "--mine"),
			"another serve": {"serve", "--port", "1"},
		} {
			t.Run(goos+" "+name, func(t *testing.T) {
				if got := find(t, own, "relay", "\x7fE", argv...); len(got) != 0 {
					t.Errorf("%+v", got)
				}
			})
		}
		// Only run or serve makes a program of another name rig-relay.
		t.Run(goos+" text given to another program", func(t *testing.T) {
			got := find(t, own, "tool", "\x7fE", "rig-relay "+strings.Join(args, " "))
			if len(got) != 1 || !slices.Equal(got[0].Pairs, pairs("/src/a", hq)) {
				t.Errorf("%+v", got)
			}
		})
		t.Run(goos+" behind another program", func(t *testing.T) {
			b := newBox(t, goos)
			b.put(t, svc{name: "x", argv: append([]string{"/usr/bin/env", "/h/rig-relay-0.11.1"}, args...)})
			if s := b.one(t); s.Understood() || !slices.Equal(s.Pairs, pairs("/src/a", hq)) {
				t.Errorf("%q %q", s.Problems, s.Pairs)
			}
		})
	}
}

// Only what may hide a Unit= makes a timer one that may start anything.
func TestOldServiceTimerThatMayHideItsUnit(t *testing.T) {
	for name, text := range map[string]string{
		"a key split":      "[Timer]\nUnit\\\n=x.service\n",
		"a comment within": "[Timer]\nUnit\\\n# c\n=x.service\n",
		"a return":         "[Timer]\n#\rUnit=x.service\n",
		"an escaped name":  "[Timer]\nUnit=x\\x2e.service\n",
		"spaces after it":  "[Timer]\nUnit\\ \t\n=x.service\n",
	} {
		t.Run(name, func(t *testing.T) {
			b := newBox(t, "linux")
			write(t, b.file("x"), service, 0o644)
			write(t, filepath.Join(b.dir(), "other.timer"), text, 0o644)
			b.refused(t, "a timer may start it")
		})
	}
}
