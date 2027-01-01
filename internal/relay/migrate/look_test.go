package migrate

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/AindriuB/rig-hq/internal/relay/install"
)

// manager is a fake service manager: what it is asked, and what it answers.
type manager struct {
	asked []string
	can   bool
	err   error
}

func (m *manager) AskOld(_ context.Context, name string, _ []string, _ install.Env) (install.Asked, error) {
	m.asked = append(m.asked, name)
	return install.Asked{CanRun: m.can, Stop: [][]string{{"stop", name}}}, m.err
}

func (b box) look(t *testing.T, m *manager) []Old {
	t.Helper()
	old, err := Look(context.Background(), b.goos, b.env, m)
	if err != nil {
		t.Fatal(err)
	}
	return old
}

func TestOldServiceStandingIsWhatTheManagerSays(t *testing.T) {
	boom := errors.New("boom")
	for _, goos := range platforms {
		b := newBox(t, goos)
		m := &manager{can: true}
		if old := b.look(t, m); len(old) != 0 || len(m.asked) != 0 {
			t.Fatalf("%s: with no file: %+v, asked %q", goos, old, m.asked)
		}
		b.put(t, svc{name: "x", argv: run()})
		name := map[string]string{"darwin": "x", "linux": "x.service"}[goos]
		for want, m := range map[Standing]*manager{CanRun: {can: true}, CannotRun: {}, CannotTell: {err: boom}} {
			old := b.look(t, m)
			if len(old) != 1 || old[0].Standing != want || old[0].Err != m.err || !slices.Equal(m.asked, []string{name}) ||
				len(old[0].Stop) != 1 {
				t.Errorf("%s: want %v: %+v, asked %q", goos, want, old, m.asked)
			}
		}
	}
}

// Row 9.
func TestOldServiceRow9NoLabelOrNoFolder(t *testing.T) {
	b := newBox(t, "darwin")
	write(t, b.file("x"), strings.Replace(plist("x", run(), nil, ""), "<key>Label</key>\n\t<string>x</string>", "", 1), 0o644)
	m := &manager{}
	old := b.look(t, m)
	if len(old) != 1 || old[0].Standing != CannotTell || old[0].Err == nil || len(m.asked) != 0 {
		t.Errorf("no label: %+v, asked %q", old, m.asked)
	}
	for _, goos := range platforms {
		b := newBox(t, goos)
		write(t, b.dir(), "not a folder", 0o644)
		if _, err := Look(context.Background(), goos, b.env, &manager{}); err == nil {
			t.Errorf("%s: a folder that cannot be read is no error", goos)
		}
	}
}

// Row 10.
func TestOldServiceRow10OnlyMentionsIt(t *testing.T) {
	const own = "rig-relay-0123456789ab.service"
	for name, c := range map[string]struct{ goos, file, text string }{
		"a unit with no relay": {"linux", own, "[Service]\nExecStart=/bin/true\nNice=1\n"},
		"a log that is tailed": {"linux", "tail.service", unit([]string{"/bin/sh", "-c", "tail -f /h/rig-relay.log"}, nil, "")},
	} {
		t.Run(name, func(t *testing.T) {
			b := newBox(t, c.goos)
			write(t, filepath.Join(b.dir(), c.file), c.text, 0o644)
			m := &manager{can: true}
			old := b.look(t, m)
			if len(old) != 1 || old[0].Standing != Mentions || len(m.asked) != 0 {
				t.Errorf("%+v, asked %q", old, m.asked)
			}
		})
	}
	// A program named like it that is given run does run a relay.
	b := newBox(t, "linux")
	b.put(t, svc{name: "x", argv: []string{"/h/rig-relay.sh", "run", "--repo", "/src/a"}})
	if old := b.look(t, &manager{can: true}); len(old) != 1 || old[0].Standing != CanRun || !old[0].RepoUnread {
		t.Errorf("rig-relay.sh run: %+v", old)
	}
}

// Row 11 (f-fk8m, f-gehf).
func TestOldServiceRow11AnotherProgram(t *testing.T) {
	exporter := []string{"/h/bin/exporter", "run", "--repo", "/src/a", "--interval", "30s"}
	cases := map[string]struct {
		name string
		argv []string
	}{
		"python -E":  {"x", []string{"/usr/bin/python3", "-E", "/h/src/rig-relay/tool.py"}},
		"python -sE": {"x", []string{"/usr/bin/python3", "-sE", "/h/src/rig-relay/tool.py"}},
		"ruby -c":    {"x", []string{"/usr/bin/ruby", "-c", "/h/src/rig-relay/tool.rb"}},
		"perl -c":    {"x", []string{"/usr/bin/perl", "-c", "/h/src/rig-relay/x.pl"}},
		"node -c":    {"x", []string{"/usr/bin/node", "-c", "/h/src/rig-relay/x.js"}},
		"exporter":   {"exporter", exporter},
	}
	for _, goos := range platforms {
		for name, c := range cases {
			// With a setting install does not write, the file is no plain one.
			for _, odd := range []bool{false, true} {
				b := newBox(t, goos)
				file, label := c.name, c.name
				if c.name == "exporter" {
					file = map[string]string{"darwin": "io.github.aindriub.rig-relay.exporter", "linux": "rig-relay-exporter"}[goos]
					label = file
				}
				text := unit(c.argv, nil, "")
				if odd {
					text = unit(c.argv, nil, "WorkingDirectory=/h\n")
				}
				if goos == "darwin" {
					extra := ""
					if odd {
						extra = "\t<key>WorkingDirectory</key>\n\t<string>/h</string>\n"
					}
					text = plist(label, c.argv, nil, extra)
				}
				write(t, b.file(file), text, 0o644)
				m := &manager{can: true}
				if old := b.look(t, m); len(old) != 0 || len(m.asked) != 0 {
					t.Errorf("%s %s odd %v: %+v, asked %q", goos, name, odd, old, m.asked)
				}
			}
		}
		// The name install gives ends in 12 hex digits: such a file is one.
		b := newBox(t, goos)
		file := map[string]string{"darwin": "io.github.aindriub.rig-relay.0123456789ab", "linux": "rig-relay-0123456789ab"}[goos]
		if goos == "darwin" {
			write(t, b.file(file), plist(file, exporter, nil, ""), 0o644)
		} else {
			write(t, b.file(file), unit(exporter, nil, ""), 0o644)
		}
		m := &manager{can: true}
		if old := b.look(t, m); len(old) != 1 || old[0].Standing != CanRun || len(m.asked) != 1 {
			t.Errorf("%s: the install name: %+v, asked %q", goos, old, m.asked)
		}
	}
}

// A service whose repo is not read in every command says so.
func TestOldServiceSaysWhenARepoIsNotRead(t *testing.T) {
	b := newBox(t, "linux")
	for text, want := range map[string]bool{
		"rig-relay run --repo /src/a":                              false,
		"rig-relay run --repo /src/a; rig-relay run":               true,
		`rig-relay run --repo /src/a; rig-relay run --repo \"$R\"`: true,
		"rig-relay run --repo /src/a; rig-relay run --repo /src/b": false,
	} {
		write(t, b.file("x"), unit([]string{"/bin/sh", "-c", strings.ReplaceAll(text, `\"`, `"`)}, nil, ""), 0o644)
		if old := b.look(t, &manager{}); len(old) != 1 || old[0].RepoUnread != want {
			t.Errorf("%q: %+v", text, old)
		}
	}
}

// ".." after a link goes up from where the link leads, as for the service.
func TestOldServiceRepoIsResolvedAsTheSystemDoes(t *testing.T) {
	b := newBox(t, "linux")
	root := filepath.Dir(b.home)
	if err := os.MkdirAll(filepath.Join(root, "far", "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(root, "far", "repo", "f"), "", 0o644)
	if err := os.Symlink(filepath.Join(root, "far", "sub"), filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	b.put(t, svc{name: "x", argv: run("--repo", root+"/link/../repo")})
	if s := b.one(t); s.Repo != filepath.Join(root, "far", "repo") {
		t.Errorf("repo %q", s.Repo)
	}
}

// Row 12, and each place where the reader gives up on a file: it is asked about
// by the name its file gives, or it is not named. None only mentions.
func TestOldServiceRow12AFileNotRead(t *testing.T) {
	const (
		mac  = "io.github.aindriub.rig-relay.0123456789ab"
		own  = "rig-relay-0123456789ab.service"
		open = "[Service]\nExecStart=/opt/bin/rig-relay run --repo \"/src/a\n"
	)
	text := func(s string, mode os.FileMode) func(*testing.T, string) {
		return func(t *testing.T, path string) { write(t, path, s, mode) }
	}
	dangling := func(t *testing.T, path string) {
		write(t, filepath.Join(filepath.Dir(path), "other"), "", 0o644)
		if err := os.Symlink(path+".gone", path); err != nil {
			t.Fatal(err)
		}
	}
	noStat := func(t *testing.T, path string) {
		write(t, path, "", 0o644)
		if err := os.Chmod(filepath.Dir(path), 0o400); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.Chmod(filepath.Dir(path), 0o755) })
	}
	for name, c := range map[string]struct {
		goos, file string
		put        func(*testing.T, string)
		asked      string // "" is not named
	}{
		"mac: lstat fails, install's prefix":       {"darwin", mac + ".plist", noStat, mac},
		"mac: no permission, install's prefix":     {"darwin", mac + ".plist", text("x", 0), mac},
		"mac: a dead link, install's prefix":       {"darwin", mac + ".plist", dangling, mac},
		"mac: binary, install's prefix":            {"darwin", mac + ".plist", text("bplist00", 0o644), mac},
		"mac: binary, another's prefixed name":     {"darwin", "io.github.aindriub.rig-relay.exporter.plist", text("bplist00", 0o644), "io.github.aindriub.rig-relay.exporter"},
		"mac: binary that names it":                {"darwin", "b.plist", text("bplist00 rig-relay", 0o644), "b"},
		"mac: binary that names it in UTF-16":      {"darwin", "b.plist", text("bplist00 r\x00i\x00g\x00-\x00r\x00e\x00l\x00a\x00y\x00", 0o644), "b"},
		"mac: arguments not parsed":                {"darwin", "b.plist", text(plist("l", nil, nil, "\t<key>ProgramArguments</key>\n\t<string>rig-relay</string>\n"), 0o644), "b"},
		"mac: no permission, named only by name":   {"darwin", "my-rig-relay.plist", text("rig-relay", 0), "my-rig-relay"},
		"mac: binary, neither":                     {"darwin", "b.plist", text("bplist00", 0o644), ""},
		"mac: the one service":                     {"darwin", "io.github.aindriub.rig-relay.machine.plist", text("bplist00", 0o644), ""},
		"linux: lstat fails, install's prefix":     {"linux", own, noStat, own},
		"linux: no permission, install's prefix":   {"linux", own, text("x", 0), own},
		"linux: a dead link, install's prefix":     {"linux", own, dangling, own},
		"linux: a line not parsed, prefix":         {"linux", own, text("[Service]\nExecStart=/bin/true \"\n", 0o644), own},
		"linux: a line not parsed that names it":   {"linux", "v.service", text(open, 0o644), "v.service"},
		"linux: a variable line not parsed":        {"linux", "v.service", text("[Service]\nExecStart=/bin/true\nEnvironment=\"A=rig-relay\n", 0o644), "v.service"},
		"linux: a line not parsed, named by name":  {"linux", "my-rig-relay.service", text("[Service]\nExecStart=/bin/true \"\n", 0o644), "my-rig-relay.service"},
		"linux: a line not parsed, neither":        {"linux", "b.service", text("[Service]\nExecStart=/bin/true \"\n", 0o644), ""},
		"linux: no permission, named only by name": {"linux", "my-rig-relay.service", text("rig-relay", 0), "my-rig-relay.service"},
		"linux: no permission, rig-relay.service":  {"linux", "rig-relay.service", text("x", 0), "rig-relay.service"},
		"linux: the one service":                   {"linux", "rig-relay-machine.service", text("x", 0), ""},
		"linux: a timer is no service":             {"linux", "rig-relay-0123456789ab.timer", text("x", 0), ""},
	} {
		t.Run(name, func(t *testing.T) {
			b := newBox(t, c.goos)
			c.put(t, filepath.Join(b.dir(), c.file))
			m := &manager{can: true}
			old := b.look(t, m)
			if c.asked == "" {
				if len(old) != 0 || len(m.asked) != 0 {
					t.Errorf("%+v, asked %q", old, m.asked)
				}
				return
			}
			if len(old) != 1 || old[0].Standing != CanRun || !old[0].Unread || !old[0].RepoUnread || !slices.Equal(m.asked, []string{c.asked}) {
				t.Errorf("%+v, asked %q", old, m.asked)
			}
		})
	}
}

// A unit that cannot be read still gives the timers that the reader found.
func TestOldServiceRow6TimersOfAUnitThatIsNotRead(t *testing.T) {
	b := newBox(t, "linux")
	write(t, b.file("rig-relay-old"), "x", 0)
	write(t, filepath.Join(b.dir(), "rig-relay-old.timer"), "[Timer]\nOnBootSec=1min\n", 0o644)
	if old := b.look(t, &manager{}); len(old) != 1 || !slices.Equal(old[0].Timers, []string{"rig-relay-old.timer"}) {
		t.Errorf("%+v", old)
	}
}

// Row 12: a file that names rig-relay, gave no relay command and was not read
// whole is asked about, whatever else is in it (f-hkfx, f-2rkh, f-9mw3). Read
// whole, the same file stands by row 10 or 11.
func TestOldServiceRow12AFileReadInPart(t *testing.T) {
	const (
		command = "/opt/bin/rig-relay run --repo /src/a --server https://hq.example"
		script  = "/usr/bin/python3 /h/src/rig-relay/sup.py"
		mkdir   = `/bin/sh -c "mkdir -p /h/.local/state/rig-relay"`
		own     = "rig-relay-0123456789ab"
		prefix  = "io.github.aindriub.rig-relay."
	)
	type file struct{ goos, name, text, dropIn, want string } // want: "asked", "mentions" or ""
	cases := map[string]file{}

	// What else a unit has; named is what in its text names rig-relay.
	others := map[string]struct{ name, lines, named, whole string }{
		"nothing":            {"x", "", "# rig-relay\nNice=1\n", "mentions"},
		"another command":    {"x", "ExecStartPre=" + mkdir + "\n", "", "mentions"},
		"an interpreter":     {"x", "ExecStartPre=" + script + "\n", "", ""},
		"only the prefix":    {"rig-relay-work", "", "", ""},
		"a server not a run": {"x", "ExecStart=/opt/bin/rig-relay serve\n", "", ""},
	}
	ways := map[string]struct{ lines, dropIn string }{
		"a line that is no setting": {"oops\n", ""},
		"a continued line":          {"Nice=1 \\\n", ""},
		"a control character":       {"# \x01\n", ""},
		"a quote not closed":        {"Environment=\"A=1\n", ""},
		"a variable":                {"ExecStartPost=/bin/true $X\n", ""},
		"a variable of a shell":     {"ExecStartPost=/bin/sh -c \"$$X\"\n", ""},
		"a drop-in":                 {"", "[Service]\nExecStart=" + command + "\n"},
		"a backtick of a shell":     {"ExecStartPost=/bin/sh -c \"`x`\"\n", ""},
		"a specifier":               {"ExecStartPost=/bin/true %h\n", ""},
		"an environment file":       {"EnvironmentFile=/h/env\nExecStartPost=/bin/true $X\n", ""},
	}
	for name, o := range others {
		text := "[Service]\n" + o.named + o.lines
		cases["linux whole, "+name] = file{"linux", o.name, text, "", o.whole}
		for way, w := range ways {
			cases["linux "+way+", "+name] = file{"linux", o.name, text + w.lines, w.dropIn, "asked"}
		}
	}

	// A plist has one command.
	macPlist := func(label string, argv []string, cmd string) string {
		env := map[string]string{}
		if cmd != "" {
			env["CMD"] = cmd
		}
		return plist(label, argv, env, "")
	}
	sh := func(text string) []string { return []string{"/bin/sh", "-c", text} }
	for name, c := range map[string]struct {
		label, cmd, whole string
		argv              []string
		read              string // the shell text, read whole
	}{
		"nothing":         {"x", command, "mentions", sh("$CMD"), "true"},
		"another command": {"x", "", "mentions", sh("mkdir -p /h/rig-relay; $CMD"), "mkdir -p /h/rig-relay"},
		"only the prefix": {prefix + "work", "", "", sh("$CMD"), "true"},
	} {
		cases["mac a variable of a shell, "+name] = file{"darwin", c.label, macPlist(c.label, c.argv, c.cmd), "", "asked"}
		cases["mac whole, "+name] = file{"darwin", c.label, macPlist(c.label, sh(c.read), c.cmd), "", c.whole}
	}
	cases["mac whole, an interpreter"] = file{"darwin", "x", macPlist("x", strings.Fields(script), ""), "", ""}
	cases["mac not parsed, an interpreter"] = file{"darwin", "x", "bplist00 " + script, "", "asked"}

	// The inputs of the findings.
	for way, line := range map[string]string{
		"a continued line": "ExecStart=/usr/bin/env \\\n " + command + "\n",
		"a variable":       "ExecStart=/bin/sh -c $CMD\nEnvironment=\"CMD=" + command + "\"\n",
		"a quoted one":     "ExecStart=/bin/sh -c '$CMD'\nEnvironment=\"CMD=" + command + "\"\n",
	} {
		cases["f-2exy "+way] = file{"linux", "rig-relay-work", "[Service]\n" + line, "", "asked"}
	}
	mk := "[Service]\nExecStartPre=" + mkdir + "\nExecStart=/opt/bin/rig-relay run --repo /src/my\\x20repo --server s\n"
	for _, name := range []string{"x", own} {
		cases["f-hkfx "+name] = file{"linux", name, mk, "", "asked"}
		cases["f-2rkh a "+name] = file{"linux", name, "[Service]\nExecStart=/opt/bin/rig-relay \\\n run --repo /src/a --server s\n", "", "asked"}
		cases["f-2rkh b "+name] = file{"linux", name, "[Service]\nExecStart=/opt/bin/rig-relay $ARGS\nEnvironment=\"ARGS=run --repo /src/a\"\n", "", "asked"}
		cases["f-9mw3 "+name] = file{"linux", name, "[Service]\nExecStart=" + script + " \\\n " + command + "\n", "", "asked"}
	}

	for name, text := range map[string]string{
		"a backtick": "`command -v rig-relay` run --repo /src/a --server https://s.example",
		"a pattern":  "/opt/bin/rig-rel?y run --repo /src/a # rig-relay",
		"a brace":    "/opt/bin/{rig-relay,x} run --repo /src/a",
		"an escape":  `/opt/bin/rig\-relay run --repo /src/a # rig-relay`,
	} {
		cases["f-dj2e mac "+name] = file{"darwin", "x", macPlist("x", sh(text), ""), "", "asked"}
		quoted := strings.ReplaceAll(text, `\`, `\\`)
		cases["f-dj2e linux "+name] = file{"linux", "x", "[Service]\nExecStart=/bin/sh -c \"" + quoted + "\"\n", "", "asked"}
	}
	cases["f-dj2e a specifier as the program"] = file{"linux", "rig-relay", "[Service]\nExecStart=/opt/bin/%N run --repo /src/a\n", "", "asked"}

	// Nothing here changes what a command runs.
	for name, line := range map[string]string{
		"a percent sign":      "ExecStart=/bin/date +%%s\n",
		"no command":          "Description=`x` %h rig-r?l run\n",
		"no shell":            "ExecStart=/bin/echo `x` rig-r?l run\n",
		"a pattern argument":  "ExecStart=/bin/sh -c \"ls *.log; [ -d /h ]\"\n",
		"an environment file": "EnvironmentFile=/h/env\nExecStart=/bin/true\n",
	} {
		cases["linux whole, "+name] = file{"linux", "x", "[Service]\n# rig-relay\nNice=1\n" + line, "", "mentions"}
	}

	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			b := newBox(t, c.goos)
			write(t, b.file(c.name), c.text, 0o644)
			if c.dropIn != "" {
				write(t, filepath.Join(b.dir(), c.name+".service.d", "a.conf"), c.dropIn, 0o644)
			}
			asked := c.name
			if c.goos == "linux" {
				asked += ".service"
			}
			m := &manager{can: true}
			old := b.look(t, m)
			ok := false
			switch c.want {
			case "":
				ok = len(old) == 0 && len(m.asked) == 0
			case "mentions":
				ok = len(old) == 1 && old[0].Standing == Mentions && !old[0].Unread && len(m.asked) == 0
			default:
				ok = len(old) == 1 && old[0].Standing == CanRun && old[0].Unread && old[0].RepoUnread && !old[0].Mention &&
					slices.Equal(m.asked, []string{asked})
			}
			if !ok {
				t.Errorf("want %q: %+v, asked %q", c.want, old, m.asked)
			}
		})
	}

	// f-2rkh c: a byte order mark is skipped, so the unit is read.
	b := newBox(t, "linux")
	write(t, b.file(own), "\ufeff[Service]\nExecStart="+command+"\n", 0o644)
	old := b.look(t, &manager{can: true})
	if len(old) != 1 || old[0].Standing != CanRun || old[0].Unread || old[0].Repo != "/src/a" {
		t.Errorf("byte order mark: %+v", old)
	}
	// A command that was read is asked about as before, whatever else is not.
	write(t, b.file(own), "[Service]\noops\nExecStart="+command+"\n", 0o644)
	if old := b.look(t, &manager{can: true}); len(old) != 1 || old[0].Unread || !old[0].MayHideRepos || old[0].Repo != "/src/a" {
		t.Errorf("a command and a line not read: %+v", old)
	}
}

func TestOldServiceRow12UnrecognisedCommand(t *testing.T) {
	const tail = "run --repo /src/a --server https://hq.example"
	const script = "R=/opt/bin/rig-relay; $R " + tail
	for _, goos := range platforms {
		for name, argv := range map[string][]string{
			"sh":          {"/bin/sh", "/h/bin/rig-relay.sh", "run", "--repo", "/src/a", "--server", "https://hq.example"},
			"nice":        {"/usr/bin/nice", "/h/bin/rig-relay.sh", "run", "--repo", "/src/a", "--server", "https://hq.example"},
			"same name":   {"/h/bin/rig-relay", "/opt/bin/rig-relay", "run", "--repo", "/src/a", "--server", "https://hq.example"},
			"verbose":     {"/h/bin/rig-relay", "--verbose", "run"},
			"rcfile":      {"/bin/bash", "--rcfile", "/h/.bashrc", "-ic", script},
			"login":       {"/bin/bash", "-c", "-l", script},
			"exec":        {"/bin/sh", "-c", "exec bash -lc 'rig-relay " + tail + "'"},
			"eval":        {"/bin/sh", "-c", "eval 'rig-relay " + tail + "'"},
			"python":      {"/usr/bin/python3", "-c", "import os; os.system('rig-relay run --repo /src/a')"},
			"osascript":   {"/usr/bin/osascript", "-e", `do shell script "rig-relay run --repo /src/a"`},
			"punctuation": {"tool", "rig-relay.sh", "[run],x"},
			"script":      {"python", "-E", "/src/rig-relay/tool.py", "x;run;"},
		} {
			t.Run(goos+"/"+name, func(t *testing.T) {
				b := newBox(t, goos)
				b.put(t, svc{name: "job", argv: argv})
				m := &manager{can: true}
				old := b.look(t, m)
				if len(old) != 1 || old[0].Standing != CanRun || !old[0].MayHideRepos || len(m.asked) != 1 {
					t.Errorf("%+v, asked %q", old, m.asked)
				}
			})
		}
		for _, text := range []string{"backup /h/rig-relay.log", "run backup rig-relay", "backup rig-relay run-parts", "backup rig-relay running", "backup rig-relayrun"} {
			b := newBox(t, goos)
			b.put(t, svc{name: "backup", argv: []string{"/bin/sh", "-c", text}})
			m := &manager{can: true}
			if old := b.look(t, m); len(old) != 1 || old[0].Standing != Mentions || len(m.asked) != 0 {
				t.Errorf("%s %q: %+v, asked %q", goos, text, old, m.asked)
			}
		}
	}
}

func TestOldServiceRow12CommandText(t *testing.T) {
	b := newBox(t, "darwin")
	b.put(t, svc{name: "job", argv: []string{"rig-relay.sh", "run"}, extra: "<key>Program</key><string>/bin/sh</string>"})
	if old := b.look(t, &manager{can: true}); len(old) != 1 || !old[0].Unread || old[0].Standing != CanRun {
		t.Errorf("ProgramArguments: %+v", old)
	}
	b = newBox(t, "linux")
	write(t, b.file("backup"), "[Unit]\nDescription=rig-relay run\n[Service]\n# rig-relay run\nExecStart=/bin/backup run\nNice=1\n", 0o644)
	m := &manager{can: true}
	if old := b.look(t, m); len(old) != 1 || old[0].Standing != Mentions || len(m.asked) != 0 {
		t.Errorf("description and comment: %+v, asked %q", old, m.asked)
	}
}

// A program named like a release file may be a wrapper (f-z5w5).
func TestOldServiceFirstProgramAndWhatFollows(t *testing.T) {
	const (
		none    = "none"
		read    = "read [--repo /r]"
		wrapped = "wrapped [--repo /r]"
		unread  = "unread"
	)
	follows := [][]string{
		{"run", "--repo", "/r"},
		{"serve"},
		{"serve", "--config", "run"},
		{"/opt/bin/rig-relay", "run", "--repo", "/r"},
		{"--verbose", "run", "--repo", "/r"},
		{"/opt/bin/rig-relay", "serve"},
		{},
	}
	// One result for each of follows, in a file without install's name and in one
	// with it.
	for name, want := range map[string][2][]string{
		"rig-relay": {
			{read, none, none, wrapped, unread, none, none},
			{read, none, none, wrapped, unread, none, none},
		},
		"rig-relay-env": {
			{read, none, none, wrapped, unread, none, none},
			{read, none, none, wrapped, unread, none, none},
		},
		"rig-relay.sh": {
			{unread, none, unread, wrapped, unread, none, none},
			{read, none, none, wrapped, unread, none, none},
		},
		"relay-env": {
			{none, none, none, wrapped, none, none, none},
			{read, none, none, wrapped, none, none, none},
		},
		"env": {
			{none, none, none, wrapped, none, none, none},
			{read, none, none, wrapped, none, none, none},
		},
	} {
		for at, own := range []bool{false, true} {
			for i, f := range follows {
				runs, _, possible := command(append([]string{"/h/bin/" + name}, f...), own)
				got := none
				if possible {
					got = unread
				} else if len(runs) > 0 {
					got = ""
					for _, r := range runs {
						how := "read"
						if r.wrapped {
							how = "wrapped"
						}
						got += fmt.Sprintf("%s %v", how, r.args)
					}
				}
				if got != want[at][i] {
					t.Errorf("%s %q, install's name %v: %q, want %q", name, f, own, got, want[at][i])
				}
			}
		}
	}

	for _, argv := range [][]string{
		{"/h/bin/rig-relay-env", "/opt/bin/rig-relay", "run", "--repo", "/src/a", "--server", "https://hq.example"},
		{"/h/bin/rig-relay-start.sh", "--verbose", "run", "--repo", "/src/a"},
	} {
		for _, goos := range platforms {
			b := newBox(t, goos)
			b.put(t, svc{name: "my-job", argv: argv})
			m := &manager{can: true}
			if old := b.look(t, m); len(old) != 1 || old[0].Standing != CanRun || len(m.asked) != 1 {
				t.Errorf("%s %q: %+v, asked %q", goos, argv, old, m.asked)
			}
		}
	}
}
