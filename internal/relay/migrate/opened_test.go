package migrate

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
)

const relayA = "/opt/bin/rig-relay run --repo /src/a --server " + hq

// Only service files, config.json and the start of a program named rig-relay
// are opened, whatever else a service names.
func TestOldServiceOpensOnlyWhatFindNeeds(t *testing.T) {
	for _, goos := range platforms {
		t.Run(goos, func(t *testing.T) {
			b := newBox(t, goos)
			relay := filepath.Join(b.home, "bin", "rig-relay")
			write(t, relay, "\x7fELF", 0o755)
			creds := filepath.Join(b.home, "credentials.json")
			write(t, creds, "#!/bin/sh\n# rig-relay\n", 0o755)
			script := filepath.Join(b.home, "rig-relay.sh")
			write(t, script, "#!/bin/sh\n"+relayA+"\n", 0o755)
			config(t, filepath.Join(b.configDir(), "config.json"), map[string]any{"server": hq})
			for name, argv := range map[string][]string{
				"direct":     {relay, "run", "--repo", "/src/a"},
				"login":      {relay, "run", "--repo", "/src/a", "--store", "file", "--store-file", creds},
				"script":     {script},
				"shell":      {"/bin/sh", script},
				"text":       {"/bin/sh", "-c", "exec " + script + "; " + relayA + " < " + creds},
				"env":        {"/usr/bin/env", relay, "run", "--store-file", creds},
				"node":       {"/usr/bin/node", "--env-file", creds, script},
				"python":     {"/usr/bin/python3", script, "rig-relay"},
				"other":      {"/usr/bin/rsync", creds, "/backup"},
				"in a shell": {"/bin/bash", "--rcfile", creds, "-c", "true"},
			} {
				b.put(t, svc{name: strings.ReplaceAll(name, " ", "-"), argv: argv})
			}
			if goos == "linux" {
				write(t, filepath.Join(b.dir(), "direct.timer"), "[Timer]\nOnBootSec=1\n", 0o644)
				write(t, filepath.Join(b.dir(), "direct.service.d", "o.conf"), "[Service]\n", 0o644)
			}
			got := reads(t)
			b.find(t, nil)
			for _, p := range *got {
				if filepath.Dir(p) != b.dir() && filepath.Base(p) != "config.json" && p != relay && p != "/opt/bin/rig-relay" {
					t.Errorf("opened %s", p)
				}
			}
			if !slices.Contains(*got, relay) || !slices.Contains(*got, b.file("direct")) {
				t.Errorf("the log is not live: %v", *got)
			}
		})
	}
}

// Known limit: a relay started from inside a script is not found.
func TestOldServiceRelayInsideAScriptIsNotFound(t *testing.T) {
	for _, goos := range platforms {
		b := newBox(t, goos)
		script := filepath.Join(b.home, "start.sh")
		write(t, script, "#!/bin/sh\n"+relayA+"\n", 0o755)
		named := filepath.Join(b.home, "rig-relay-start")
		write(t, named, "#!/bin/sh\n"+relayA+"\n", 0o755)
		for name, argv := range map[string][]string{
			"the program":             {script},
			"given to a shell":        {"/bin/sh", script},
			"in a shell's text":       {"/bin/sh", "-c", "exec " + script},
			"named, given to a shell": {"/bin/sh", named},
			"named, to python":        {"/usr/bin/python3", "-u", "/gone/rig-relay.py"},
			"a script's own -c":       {"/usr/bin/python3", "/h/tool.py", "-c", "/h/.config/rig-relay/x.toml"},
			"a tool's own -c":         {"/usr/bin/python3", "/h/tool", "-c", "/h/.config/rig-relay/x"},
			"a script's -c, after -u": {"/usr/bin/python3", "-u", "tool.py", "-c", "/h/.config/rig-relay/x.toml"},
			"named, after a shell -e": {"/bin/bash", "-e", "/h/Application Support/rig-relay/x.sh"},
			"set for env":             {"/usr/bin/env", "CMD=/opt/bin/rig-relay", "/gone/start"},
		} {
			t.Run(goos+" "+name, func(t *testing.T) {
				os.RemoveAll(b.dir())
				b.put(t, svc{name: "x", argv: argv})
				if got := b.find(t, nil); len(got) != 0 {
					t.Errorf("%+v", got)
				}
			})
		}
	}
}

// A program named rig-relay that is a script, or whose first two bytes cannot
// be read, is left alone.
func TestOldServiceProgramThatMayBeAScript(t *testing.T) {
	const unread = "first two bytes"
	for _, goos := range platforms {
		b := newBox(t, goos)
		at := func(dir string) string { return filepath.Join(b.home, dir, "rig-relay") }
		write(t, at("script"), "#!/bin/sh\nexec something \"$@\"\n", 0o755)
		write(t, at("short"), "#", 0o755)
		write(t, at("locked"), "\x7fELF", 0o000)
		write(t, at("binary"), "\x7fELF", 0o755)
		write(t, filepath.Join(at("folder"), "keep"), "", 0o644)
		if err := os.MkdirAll(filepath.Dir(at("pipe")), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := syscall.Mkfifo(at("pipe"), 0o700); err != nil {
			t.Fatal(err)
		}
		args := []string{"run", "--repo", "/src/a", "--server", hq}
		for name, c := range map[string]struct{ program, reason string }{
			"a script": {at("script"), "wrapper script or shell"},
			"one byte": {at("short"), unread},
			"locked":   {at("locked"), unread},
			"missing":  {at("gone"), unread},
			"folder":   {at("folder"), unread},
			"pipe":     {at("pipe"), unread},
			"bare":     {"rig-relay", unread},
		} {
			t.Run(goos+" "+name, func(t *testing.T) {
				if name == "locked" && os.Geteuid() == 0 {
					t.Log("root reads every file")
					return
				}
				os.RemoveAll(b.dir())
				b.put(t, svc{name: "x", argv: append([]string{c.program}, args...)})
				s := b.one(t)
				b.leftAlone(t, s, c.reason)
				if !slices.Equal(s.Pairs, pairs("/src/a", hq)) || !s.Partial {
					t.Errorf("%v partial %v", s.Pairs, s.Partial)
				}
			})
		}
		t.Run(goos+" a binary, also by a relative path", func(t *testing.T) {
			extra := "\t<key>WorkingDirectory</key>\n\t<string>" + b.home + "</string>\n"
			if goos == "linux" {
				extra = "WorkingDirectory=" + b.home + "\n"
			}
			for _, program := range []string{at("binary"), "binary/rig-relay"} {
				os.RemoveAll(b.dir())
				b.put(t, svc{name: "x", argv: append([]string{program}, args...), extra: extra})
				if s := b.one(t); !s.Understood() || s.Partial {
					t.Errorf("%s: %v partial %v", program, s.Problems, s.Partial)
				}
			}
		})
		// A bare name is not the file of that name in the working folder.
		t.Run(goos+" bare beside a binary", func(t *testing.T) {
			extra := "\t<key>WorkingDirectory</key>\n\t<string>" + filepath.Dir(at("binary")) + "</string>\n"
			if goos == "linux" {
				extra = "WorkingDirectory=" + filepath.Dir(at("binary")) + "\n"
			}
			os.RemoveAll(b.dir())
			b.put(t, svc{name: "x", argv: append([]string{"rig-relay"}, args...), extra: extra})
			b.leftAlone(t, b.one(t), unread)
		})
		// The new service is not one, whatever its program is.
		t.Run(goos+" serve", func(t *testing.T) {
			os.RemoveAll(b.dir())
			b.put(t, svc{name: "x", argv: []string{at("script"), "serve"}})
			b.put(t, svc{name: "y", argv: []string{at("gone"), "serve"}})
			if got := b.find(t, nil); len(got) != 0 {
				t.Errorf("%+v", got)
			}
		})
	}
	t.Run("on another Exec line", func(t *testing.T) {
		b := newBox(t, "linux")
		write(t, b.file("x"), "[Service]\nExecStart="+relayA+"\nExecStop=/gone/rig-relay run --repo /src/c --server "+hq+"\n", 0o644)
		s := b.one(t)
		b.leftAlone(t, s, "several commands", unread)
		if !slices.Equal(s.Pairs, pairs("/src/a", hq, "/src/c", hq)) || !s.Partial {
			t.Errorf("%v partial %v", s.Pairs, s.Partial)
		}
	})
}

// A variable counts only when the program or a shell's or interpreter's text
// uses that very one, and its value names rig-relay.
func TestOldServiceCountsOnlyTheVariableThatIsUsed(t *testing.T) {
	const log = "/h/.local/state/rig-relay/x.log"
	path := map[string]string{"PATH": "/h/rig-relay/bin:/usr/bin"}
	for _, goos := range platforms {
		b := newBox(t, goos)
		for name, c := range map[string]struct {
			argv []string
			env  map[string]string
		}{
			"a tail of ${LOG}":        {[]string{"/usr/bin/tail", "-f", "${LOG}"}, map[string]string{"LOG": log}},
			"mkdir $D":                {[]string{"/bin/mkdir", "-p", "$D"}, map[string]string{"D": filepath.Dir(log)}},
			"another variable":        {[]string{"/bin/sh", "-c", "$OTHER"}, map[string]string{"CMD": "rig-relay"}},
			"a longer name":           {[]string{"/bin/sh", "-c", "$CMDX ${CMD2}"}, map[string]string{"CMD": "rig-relay"}},
			"a value without it":      {[]string{"/bin/sh", "-c", "$CMD"}, map[string]string{"CMD": "/x", "PATH": "/h/rig-relay"}},
			"an argument of another":  {[]string{"/usr/bin/syncthing", "${LOG}"}, map[string]string{"LOG": log}},
			"a variable with no name": {[]string{"/bin/sh", "-c", "$x"}, map[string]string{"": "rig-relay"}},
			"the new service":         {[]string{"${BIN}/rig-relay", "serve"}, map[string]string{"BIN": "/h/rig-relay"}},
		} {
			t.Run(goos+" not "+name, func(t *testing.T) {
				os.RemoveAll(b.dir())
				b.put(t, svc{name: "x", argv: c.argv, env: c.env})
				if got := b.find(t, nil); len(got) != 0 {
					t.Errorf("%+v", got)
				}
			})
		}
		cmd := map[string]string{"CMD": "/opt/bin/rig-relay"}
		for name, argv := range map[string][]string{
			"the program":        {"$CMD"},
			"in braces":          {"${CMD}", "go"},
			"a shell's text":     {"/bin/sh", "-c", "exec ${CMD}"},
			"a python text":      {"/usr/bin/python3", "-c", "system('$CMD')"},
			"before run, behind": {"/usr/bin/env", "${CMD}", "run"},
		} {
			t.Run(goos+" "+name, func(t *testing.T) {
				os.RemoveAll(b.dir())
				b.put(t, svc{name: "x", argv: argv, env: cmd})
				if goos == "linux" {
					// As written by hand, where systemd fills the variable in.
					write(t, b.file("x"), "[Service]\nEnvironment=CMD=/opt/bin/rig-relay\nExecStart="+quoted(argv)+"\n", 0o644)
				}
				b.leftAlone(t, b.one(t), namesRig)
			})
		}
		t.Run(goos+" a direct relay beside them", func(t *testing.T) {
			os.RemoveAll(b.dir())
			env := map[string]string{"PATH_": path["PATH"], "D": filepath.Dir(log)}
			b.put(t, svc{name: "x", argv: strings.Fields(relayA), env: env})
			if goos == "linux" {
				write(t, b.file("x"), "[Service]\nEnvironment=PATH="+path["PATH"]+" D="+env["D"]+"\nExecStartPre=/bin/mkdir -p $D\nExecStart="+relayA+
					"\nExecReload=/bin/kill -HUP $MAINPID\n", 0o644)
			}
			if s := b.one(t); !s.Understood() || s.Partial {
				t.Errorf("%v partial %v", s.Problems, s.Partial)
			}
		})
	}
	t.Run("another program's reload", func(t *testing.T) {
		b := newBox(t, "linux")
		write(t, b.file("x"), "[Service]\nEnvironment=PATH="+path["PATH"]+" LOG="+log+
			"\nExecStartPre=/bin/mkdir -p "+filepath.Dir(log)+"\nExecStart=/usr/bin/syncthing\nExecReload=/bin/kill -HUP $MAINPID\n", 0o644)
		if got := b.find(t, nil); len(got) != 0 {
			t.Errorf("%+v", got)
		}
	})
}

func quoted(argv []string) string { return "'" + strings.Join(argv, "' '") + "'" }

// systemd expands a variable in the word; the `run` at its end still counts.
func TestOldServiceRunBesideAVariable(t *testing.T) {
	b := newBox(t, "linux")
	write(t, b.file("x"), "[Service]\nExecStart=/usr/bin/screen -X 'cd $D; rig-relay run'\n", 0o644)
	b.leftAlone(t, b.one(t), "wrapper script or shell", "uses a variable")
}

// A shell's or interpreter's text that names rig-relay is reported, also with
// no `rig-relay run` written out.
func TestOldServiceTextThatNamesIt(t *testing.T) {
	for _, goos := range platforms {
		b := newBox(t, goos)
		for name, argv := range map[string][]string{
			"-c":       {"/bin/sh", "-c", `exec /opt/bin/rig-relay "$@"`},
			"-lc":      {"/bin/bash", "-euo", "pipefail", "-lc", "exec rig-relay"},
			"behind":   {"/usr/bin/flock", "/tmp/l", "/bin/zsh", "-c", "exec rig-relay"},
			"python":   {"/usr/bin/python3", "-u", "-c", "go(['/opt/bin/rig-relay','run'])"},
			"perl -e":  {"/usr/bin/perl", "-le", "system 'rig-relay'"},
			"node":     {"/usr/bin/node", "--eval", "spawn('rig-relay')"},
			"ruby":     {"/usr/bin/ruby", "-e", "exec 'rig-relay'"},
			"unwanted": {"/usr/bin/notify", "rig-relay run failed"},
		} {
			t.Run(goos+" "+name, func(t *testing.T) {
				os.RemoveAll(b.dir())
				b.put(t, svc{name: "x", argv: argv})
				s := b.one(t)
				b.leftAlone(t, s, "wrapper script or shell")
				if !s.Partial {
					t.Error("complete")
				}
			})
		}
	}
}

// Whatever stands around it, a shell's text that runs a relay is reported.
func TestOldServiceReportedBehindOptions(t *testing.T) {
	for _, goos := range platforms {
		b := newBox(t, goos)
		for name, argv := range map[string][]string{
			"-euo pipefail": {"/bin/bash", "-euo", "pipefail", "-c", relayA},
			"timeout":       {"/usr/bin/timeout", "1h", "/bin/sh", "-c", relayA},
			"flock":         {"/usr/bin/flock", "/tmp/l", "/bin/sh", "-c", relayA},
			"screen":        {"/usr/bin/screen", "-DmS", "r", "/bin/sh", "-c", relayA},
		} {
			t.Run(goos+" "+name, func(t *testing.T) {
				os.RemoveAll(b.dir())
				b.put(t, svc{name: "x", argv: argv})
				s := b.one(t)
				b.leftAlone(t, s, "wrapper script or shell")
				if !slices.Equal(s.Pairs, pairs("/src/a", hq)) || !s.Partial {
					t.Errorf("%q partial %v", s.Pairs, s.Partial)
				}
			})
		}
	}
}

func TestOldServiceShellPrefixIsReported(t *testing.T) {
	b := newBox(t, "linux")
	write(t, b.file("x"), "[Service]\nExecStart=|"+relayA+"\n", 0o644)
	b.leftAlone(t, b.one(t), "prefix")
}

func TestOldServiceAtPrefixNamesTheProgram(t *testing.T) {
	const at = "@/opt/bin/rig-relay rig-relay run --repo /src/a --server " + hq
	const bRun = "/opt/bin/rig-relay run --repo /src/b --server " + hq
	for _, prefix := range []string{"", "-", "+", "!", "!!", ":", "|"} {
		t.Run(prefix, func(t *testing.T) {
			b := newBox(t, "linux")
			write(t, b.file("x"), "[Service]\nExecStart="+prefix+at+"\n", 0o644)
			s := b.one(t)
			b.leftAlone(t, s, "prefix")
			if !slices.Equal(s.Pairs, pairs("/src/a", hq)) || s.Partial {
				t.Errorf("%q partial %v", s.Pairs, s.Partial)
			}
		})
	}
	for _, key := range []string{"ExecStart", "ExecCondition", "ExecStartPre", "ExecStartPost", "ExecReload", "ExecStop", "ExecStopPost"} {
		t.Run(key, func(t *testing.T) {
			b := newBox(t, "linux")
			write(t, b.file("x"), "[Service]\nExecStart="+bRun+"\n"+key+"=-"+at+"\n", 0o644)
			s := b.one(t)
			if s.Understood() || !strings.Contains(strings.Join(s.Problems, ";"), "prefix") {
				t.Errorf("%v", s.Problems)
			}
			if !slices.Equal(s.Pairs, pairs("/src/b", hq, "/src/a", hq)) || s.Partial {
				t.Errorf("%q partial %v", s.Pairs, s.Partial)
			}
		})
	}
}

// A file that names rig-relay where it cannot be followed is still returned.
func TestOldServiceNamedButNotReadIsReturned(t *testing.T) {
	const c = "/opt/bin/rig-relay run --repo /src/a --server " + hq
	units := map[string]string{
		"not parsed beside another":   "ExecStart=/bin/sleep infinity\nExecStartPost=/bin/sh -c \"sleep 1\\; " + c + "\"\n",
		"not parsed beside true":      "ExecStart=/bin/true\nExecStartPost=" + c + " \\q\n",
		"the name of another program": "ExecStart=@/h/relay rig-relay run --repo /src/a\n",
		"named so on another line":    "ExecStart=/bin/true\nExecStartPre=@/h/relay rig-relay run\n",
		"the command is a variable":   "ExecStart=/bin/sh -c '$CMD'\nEnvironment=\"CMD=" + c + "\"\n",
		"a variable on another line":  "ExecStart=/bin/true\nExecStop=/bin/sh -c '${CMD}'\nEnvironment=\"CMD=" + c + "\"\n",
	}
	for name, text := range units {
		t.Run(name, func(t *testing.T) {
			b := newBox(t, "linux")
			write(t, b.file("x"), "[Service]\n"+text, 0o644)
			s := b.one(t)
			b.leftAlone(t, s, namesRig)
			if !s.Partial {
				t.Error("complete")
			}
		})
	}
	// A variable set only in a file that is not read is not known.
	t.Run("a variable from a file", func(t *testing.T) {
		b := newBox(t, "linux")
		write(t, b.file("x"), "[Service]\nExecStart=/bin/sh -c '$$CMD'\nEnvironmentFile=%h/.config/rig-relay/env\n", 0o644)
		if got := b.find(t, nil); len(got) != 0 {
			t.Errorf("%+v", got)
		}
	})
	// The name of another program given no `run` starts no relay.
	t.Run("another program named so", func(t *testing.T) {
		b := newBox(t, "linux")
		write(t, b.file("x"), "[Service]\nExecStart=@/h/relay rig-relay serve\n", 0o644)
		write(t, b.file("y"), "[Service]\nExecStart=@/h/relay rig-relay\n", 0o644)
		d := newBox(t, "darwin")
		write(t, d.file("x"), plist("x", []string{"rig-relay", "serve"}, nil, "\t<key>Program</key>\n\t<string>/h/relay</string>\n"), 0o644)
		write(t, d.file("y"), plist("y", []string{"rig-relay"}, nil, "\t<key>Program</key>\n\t<string>/h/relay</string>\n"), 0o644)
		if got := append(b.find(t, nil), d.find(t, nil)...); len(got) != 0 {
			t.Errorf("%+v", got)
		}
	})
	t.Run("a command after another name", func(t *testing.T) {
		b := newBox(t, "linux")
		write(t, b.file("x"), "[Service]\nExecStart=@/bin/true ; "+c+"\n", 0o644)
		if s := b.one(t); !slices.Equal(s.Pairs, pairs("/src/a", hq)) {
			t.Errorf("%v", s.Pairs)
		}
	})
	// Beside a relay that is read, the list is not complete.
	for name, line := range map[string]string{
		"the name of another program": "ExecStartPost=@/h/relay rig-relay run",
		"a variable":                  "ExecStartPost=/bin/sh -c '$CMD'",
		"a second such start":         "ExecStart=@/h/relay rig-relay run",
		"a second variable start":     "ExecStart=/bin/sh -c '$$CMD'",
	} {
		t.Run("beside a relay, "+name, func(t *testing.T) {
			b := newBox(t, "linux")
			write(t, b.file("x"), "[Service]\nEnvironment=CMD=rig-relay\nExecStart="+c+"\n"+line+"\n", 0o644)
			s := b.one(t)
			if s.Understood() || !s.Partial || !slices.Equal(s.Pairs, pairs("/src/a", hq)) {
				t.Errorf("%v %v partial %v", s.Problems, s.Pairs, s.Partial)
			}
		})
	}
	t.Run("an argument systemd fills in", func(t *testing.T) {
		b := newBox(t, "linux")
		write(t, b.file("x"), "[Service]\nExecStart=/opt/bin/rig-relay $ARGS\n", 0o644)
		s := b.one(t)
		if s.Understood() || !s.Partial {
			t.Errorf("%v partial %v", s.Problems, s.Partial)
		}
	})
	t.Run("a byte order mark", func(t *testing.T) {
		b := newBox(t, "linux")
		write(t, b.file("x"), "\ufeff[Service]\nExecStart="+c+"\n", 0o644)
		if s := b.one(t); !slices.Equal(s.Pairs, pairs("/src/a", hq)) {
			t.Errorf("%v", s.Pairs)
		}
	})
	program := func(p string) string { return "\t<key>Program</key>\n\t<string>" + p + "</string>\n" }
	args := []string{"rig-relay", "run", "--repo", "/src/a", "--server", hq}
	t.Run("a Program of another name", func(t *testing.T) {
		b := newBox(t, "darwin")
		write(t, b.file("x"), plist("x", args, nil, program("/h/relay")), 0o644)
		b.leftAlone(t, b.one(t), namesRig)
	})
	t.Run("a Program that is rig-relay", func(t *testing.T) {
		b := newBox(t, "darwin")
		write(t, b.file("x"), plist("x", []string{"rig-relay", "serve"}, nil, program("/opt/bin/rig-relay")), 0o644)
		if got := b.find(t, nil); len(got) != 0 {
			t.Errorf("%+v", got)
		}
	})
	t.Run("a plist variable", func(t *testing.T) {
		b := newBox(t, "darwin")
		b.put(t, svc{name: "x", argv: []string{"/bin/sh", "-c", "$CMD"}, env: map[string]string{"CMD": c}})
		b.leftAlone(t, b.one(t), namesRig)
	})
	// A variable that names it is nothing without a command that uses one, and
	// rig-relay's own variables say nothing about what it runs.
	t.Run("not run", func(t *testing.T) {
		b := newBox(t, "linux")
		write(t, b.file("x"), "[Service]\nEnvironment=CMD=rig-relay\nExecStart=/bin/true\n", 0o644)
		write(t, b.file("y"), "[Service]\nEnvironment=CMD=/x\nExecStart=/bin/sh -c '$CMD'\n", 0o644)
		write(t, b.file("z"), "[Service]\nEnvironment=CMD=rig-relay\nExecStart=/opt/bin/rig-relay serve --rig $$HOME\n", 0o644)
		if got := b.find(t, nil); len(got) != 0 {
			t.Errorf("%+v", got)
		}
	})
}
