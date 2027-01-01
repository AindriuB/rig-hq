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
				// A program that is not there hides nothing.
				if !slices.Equal(s.Pairs, pairs("/src/a", hq)) || s.MayHideRepos != (name != "missing") {
					t.Errorf("%v may hide %v", s.Pairs, s.MayHideRepos)
				}
			})
		}
		t.Run(goos+" a binary", func(t *testing.T) {
			os.RemoveAll(b.dir())
			b.put(t, svc{name: "x", argv: append([]string{at("binary")}, args...)})
			if s := b.one(t); !s.Understood() || s.MayHideRepos {
				t.Errorf("%v may hide %v", s.Problems, s.MayHideRepos)
			}
		})
		// A path that is not full is not looked up, even where it would be found.
		t.Run(goos+" relative", func(t *testing.T) {
			os.RemoveAll(b.dir())
			t.Chdir(b.home)
			b.put(t, svc{name: "x", argv: append([]string{"binary/rig-relay"}, args...)})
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
		b.leftAlone(t, s, "[Service] ExecStop"+noWrite, "it has no [Install]", unread)
		if !slices.Equal(s.Pairs, pairs("/src/a", hq, "/src/c", hq)) || s.MayHideRepos {
			t.Errorf("%v may hide %v", s.Pairs, s.MayHideRepos)
		}
	})
}

// A variable set in the file is not one install writes, so a file that names
// rig-relay in one is reported, whatever uses it.
func TestOldServiceSetsAVariable(t *testing.T) {
	for _, goos := range platforms {
		b := newBox(t, goos)
		for name, argv := range map[string][]string{
			"the program":    {"$CMD"},
			"a shell's text": {"/bin/sh", "-c", "exec ${CMD}"},
		} {
			t.Run(goos+" "+name, func(t *testing.T) {
				os.RemoveAll(b.dir())
				b.put(t, svc{name: "x", argv: argv, env: map[string]string{"CMD": "/opt/bin/rig-relay"}})
				if goos == "linux" {
					// As written by hand, where systemd fills the variable in.
					write(t, b.file("x"), "[Service]\nEnvironment=CMD=/opt/bin/rig-relay\nExecStart="+quoted(argv)+
						"\n[Install]\nWantedBy=default.target\n", 0o644)
				}
				s := b.one(t)
				if s.Understood() || !s.MayHideRepos || !slices.Contains(s.Problems, "it sets the variable CMD") {
					t.Errorf("%q may hide %v", s.Problems, s.MayHideRepos)
				}
			})
		}
		// Another program with no variable of its own is not reported.
		t.Run(goos+" another program", func(t *testing.T) {
			os.RemoveAll(b.dir())
			b.put(t, svc{name: "x", argv: []string{"/usr/bin/tail", "-f", "/h/.local/state/rig-relay/x.log"}})
			if got := b.find(t, nil); len(got) != 0 {
				t.Errorf("%+v", got)
			}
		})
	}
}

func quoted(argv []string) string { return "'" + strings.Join(argv, "' '") + "'" }

// systemd expands a variable in the word; the `run` at its end still counts.
func TestOldServiceRunBesideAVariable(t *testing.T) {
	b := newBox(t, "linux")
	write(t, b.file("x"), "[Service]\nExecStart=/usr/bin/screen -X 'cd $D; rig-relay run'\n[Install]\nWantedBy=default.target\n", 0o644)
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
				if !s.MayHideRepos {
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
				if !slices.Equal(s.Pairs, pairs("/src/a", hq)) || !s.MayHideRepos {
					t.Errorf("%q may hide %v", s.Pairs, s.MayHideRepos)
				}
			})
		}
	}
}

// A file that names rig-relay where it cannot be followed is still returned.
func TestOldServiceNamedButNotReadIsReturned(t *testing.T) {
	const c = "/opt/bin/rig-relay run --repo /src/a --server " + hq
	for name, text := range map[string]string{
		"a shell text not parsed":     "ExecStart=/bin/sleep infinity\nExecStartPost=/bin/sh -c \"sleep 1\\; " + c + "\"\n",
		"an escape":                   "ExecStart=/bin/true\nExecStartPost=" + c + " \\q\n",
		"the name of another program": "ExecStart=@/h/relay rig-relay run --repo /src/a\n",
		"the command is a variable":   "ExecStart=/bin/sh -c '$CMD'\nEnvironment=\"CMD=" + c + "\"\n",
		"an argument systemd fills":   "ExecStart=/opt/bin/rig-relay $ARGS\n",
		"a variable from a file":      "ExecStart=/bin/sh -c '$$CMD'\nEnvironmentFile=%h/.config/rig-relay/env\n",
	} {
		t.Run(name, func(t *testing.T) {
			b := newBox(t, "linux")
			write(t, b.file("x"), "[Service]\n"+text, 0o644)
			s := b.one(t)
			// The renamed program's own repo is written out after its new name.
			want := []Pair(nil)
			if name == "the name of another program" {
				want = pairs("/src/a", "")
			}
			if s.Understood() || !s.MayHideRepos || !slices.Equal(s.Pairs, want) {
				t.Errorf("%q %q may hide %v", s.Problems, s.Pairs, s.MayHideRepos)
			}
		})
	}
	t.Run("a Program of another name", func(t *testing.T) {
		b := newBox(t, "darwin")
		write(t, b.file("x"), plist("x", []string{"rig-relay", "run", "--repo", "/src/a", "--server", hq}, nil,
			"\t<key>Program</key>\n\t<string>/h/relay</string>\n"), 0o644)
		if s := b.one(t); s.Understood() || !slices.Contains(s.Problems, "it has Program"+noWrite) {
			t.Errorf("%q", s.Problems)
		}
	})
}
