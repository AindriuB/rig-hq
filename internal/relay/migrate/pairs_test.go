package migrate

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// reads records every file Find opens.
func reads(t *testing.T) *[]string {
	t.Helper()
	var got []string
	old := readFile
	readFile = func(p string) ([]byte, error) {
		got = append(got, p)
		return old(p)
	}
	t.Cleanup(func() { readFile = old })
	return &got
}

func TestOldServiceNeverReadsALoginFile(t *testing.T) {
	for _, goos := range platforms {
		b := newBox(t, goos)
		creds := filepath.Join(b.home, "credentials.json")
		flags := "--repo /src/app --server https://hq.example --store file --store-file " + creds
		script := filepath.Join(b.home, "w.sh")
		write(t, script, "#!/bin/sh\nexec /opt/bin/rig-relay run "+flags+"\n", 0o755)
		for name, c := range map[string]struct {
			argv []string
			mode os.FileMode
		}{
			"direct":             {append([]string{"/opt/bin/rig-relay", "run"}, strings.Fields(flags)...), 0o600},
			"env":                {append([]string{"/usr/bin/env", "rig-relay", "run"}, strings.Fields(flags)...), 0o600},
			"executable":         {append([]string{"/usr/bin/env", "rig-relay", "run"}, strings.Fields(flags)...), 0o755},
			"shell text":         {[]string{"/bin/sh", "-c", "exec /opt/bin/rig-relay run " + flags}, 0o600},
			"executable, text":   {[]string{"/bin/sh", "-c", "exec /opt/bin/rig-relay run " + flags}, 0o755},
			"script":             {[]string{script}, 0o600},
			"another program":    {[]string{"/usr/bin/rsync", creds, "/backup"}, 0o600},
			"text of a program":  {[]string{"/bin/sh", "-c", "cat " + creds}, 0o600},
			"input of a command": {[]string{"/bin/sh", "-c", "exec /opt/bin/rig-relay run " + flags + " < " + creds}, 0o600},
			"interpreter text":   {[]string{"/usr/bin/python3", "-c", "open('" + creds + "')"}, 0o600},
		} {
			t.Run(goos+" "+name, func(t *testing.T) {
				os.RemoveAll(b.dir())
				os.Remove(creds)
				write(t, creds, "#!/bin/sh\n# rig-relay\n", c.mode)
				b.put(t, svc{name: "x", argv: c.argv})
				got := reads(t)
				b.find(t, nil)
				if slices.Contains(*got, creds) {
					t.Errorf("read %v", *got)
				}
			})
		}
	}
}

func TestOldServiceFoundBehindAScriptOfAnyShape(t *testing.T) {
	const line = "exec /opt/bin/rig-relay run --repo /src/app --server https://hq.example\n"
	for _, goos := range platforms {
		b := newBox(t, goos)
		plain := filepath.Join(b.home, "plain.sh")
		write(t, plain, line, 0o644)
		bang := filepath.Join(b.home, "bang.sh")
		write(t, bang, "#!/bin/sh\n"+line, 0o644)
		ran := filepath.Join(b.home, "ran.sh")
		write(t, ran, "#!/bin/sh\n"+line, 0o755)
		for name, argv := range map[string][]string{
			"no first line":          {"/bin/sh", plain},
			"with options":           {"/usr/bin/env", "bash", "--norc", "+e", "-o", "pipefail", plain},
			"named in the text":      {"/bin/sh", "-c", "exec " + bang},
			"text, no first line":    {"/bin/bash", "-lc", "cd /tmp; X=1 " + plain},
			"a shell in the text":    {"/bin/sh", "-c", "exec /bin/sh " + plain},
			"behind another program": {"/usr/bin/caffeinate", "-s", ran},
			"an interpreter":         {"/usr/bin/python3", bang},
			"executable in the text": {"/bin/sh", "-c", "caffeinate -s " + ran},
		} {
			t.Run(goos+" "+name, func(t *testing.T) {
				os.RemoveAll(b.dir())
				b.put(t, svc{name: "x", argv: argv})
				s := b.one(t)
				b.leftAlone(t, s, "wrapper script or shell")
				if s.Repo != "/src/app" || s.Server != "https://hq.example" {
					t.Errorf("repo %q server %q", s.Repo, s.Server)
				}
			})
		}
	}
}

// What a shell does not run as text is not read as text: a binary, or a bare
// name, which is looked up in PATH.
func TestOldServiceIgnoresWhatIsNotAScript(t *testing.T) {
	for _, goos := range platforms {
		b := newBox(t, goos)
		tool := filepath.Join(b.home, "tool")
		write(t, tool, "\x00\nrig-relay run --repo /src/app\n", 0o755)
		write(t, filepath.Join(b.home, "relay"), "rig-relay run --repo /src/app\n", 0o644)
		extra := "\t<key>WorkingDirectory</key>\n\t<string>" + b.home + "</string>\n"
		if goos == "linux" {
			extra = "WorkingDirectory=" + b.home + "\n"
		}
		b.put(t, svc{name: "x", argv: []string{"/bin/sh", "-c", "exec " + tool}})
		b.put(t, svc{name: "y", argv: []string{"/bin/sh", "-c", "relay"}, extra: extra})
		if got := b.find(t, nil); len(got) != 0 {
			t.Errorf("%s: %+v", goos, got)
		}
	}
}

func TestOldServiceTimerNamedWithASpecifier(t *testing.T) {
	for _, unit := range []string{"%p.service", "%N.service"} {
		b := newBox(t, "linux")
		b.put(t, svc{name: "x", argv: run()})
		write(t, filepath.Join(b.dir(), "x.timer"), "[Timer]\nUnit="+unit+"\n", 0o644)
		s := b.one(t)
		if !slices.Equal(s.Timers, []string{"x.timer"}) || !slices.Equal(s.NotKept, []string{"timer mode"}) || !s.Understood() {
			t.Errorf("%s: %v %v %v", unit, s.Timers, s.NotKept, s.Problems)
		}
	}
	// %p of an instance stops at the "@"; %N does not.
	i := newBox(t, "linux")
	i.put(t, svc{name: "x", argv: run()})
	write(t, filepath.Join(i.dir(), "x@y.timer"), "[Timer]\nUnit=%p.service\n", 0o644)
	if s := i.one(t); !slices.Equal(s.Timers, []string{"x@y.timer"}) {
		t.Errorf("%v %v", s.Timers, s.Problems)
	}
	// One that cannot be expanded leaves alone what it may start, and no other.
	b := newBox(t, "linux")
	b.put(t, svc{name: "x-relay", argv: run()})
	b.put(t, svc{name: "other", argv: run()})
	write(t, filepath.Join(b.dir(), "t.timer"), "[Timer]\nUnit=%u-relay.service\n", 0o644)
	got := b.find(t, nil)
	if len(got) != 2 || !got[0].Understood() {
		t.Fatalf("%+v", got)
	}
	b.leftAlone(t, got[1], "specifier")
}

func pairs(repoServer ...string) []Pair {
	var out []Pair
	for i := 0; i < len(repoServer); i += 2 {
		out = append(out, Pair{repoServer[i], repoServer[i+1]})
	}
	return out
}

const (
	hq    = "https://hq.example"
	other = "https://other.example"
)

func TestOldServiceGivesEveryPair(t *testing.T) {
	const a, c = "/opt/bin/rig-relay run --repo /src/a --server " + hq, "/opt/bin/rig-relay run --repo /src/c --server " + other
	both := pairs("/src/a", hq, "/src/c", other)
	for _, goos := range platforms {
		b := newBox(t, goos)
		for name, text := range map[string]string{
			"two lines":       a + " &\n" + c + "\n",
			"one line":        a + " & " + c + "; wait\n",
			"loop and output": "set -eu\nexport PATH=/usr/bin:$PATH\nwhile true; do\n  " + a + " >> \"/tmp/a b.log\" 2>&1\n  " + c + " > /dev/null\n  sleep 5\ndone\n",
		} {
			t.Run(goos+" "+name, func(t *testing.T) {
				os.RemoveAll(b.dir())
				script := filepath.Join(b.home, "w.sh")
				write(t, script, "#!/bin/sh\n"+text, 0o755)
				b.put(t, svc{name: "x", argv: []string{script}})
				s := b.one(t)
				b.leftAlone(t, s, "wrapper script or shell")
				if !slices.Equal(s.Pairs, both) || s.Partial {
					t.Errorf("%v partial %v", s.Pairs, s.Partial)
				}
			})
		}
		// A long option with a "c" in it is not -c, so the script is complete.
		t.Run(goos+" a shell with a long option", func(t *testing.T) {
			os.RemoveAll(b.dir())
			script := filepath.Join(b.home, "long.sh")
			write(t, script, a+"\n"+c+"\n", 0o644)
			b.put(t, svc{name: "x", argv: []string{"/bin/bash", "--norc", script}})
			if s := b.one(t); !slices.Equal(s.Pairs, both) || s.Partial {
				t.Errorf("%v partial %v", s.Pairs, s.Partial)
			}
		})
		t.Run(goos+" understood", func(t *testing.T) {
			os.RemoveAll(b.dir())
			b.put(t, svc{name: "x", argv: run()})
			s := b.one(t)
			if !slices.Equal(s.Pairs, pairs("/src/app", hq)) || s.Partial {
				t.Errorf("%v partial %v %v", s.Pairs, s.Partial, s.Problems)
			}
		})
	}
	t.Run("two ExecStart lines", func(t *testing.T) {
		b := newBox(t, "linux")
		write(t, b.file("x"), "[Service]\nType=oneshot\nExecStart="+a+"\nExecStart="+c+"\n", 0o644)
		s := b.one(t)
		b.leftAlone(t, s, "several commands")
		if !slices.Equal(s.Pairs, both) || s.Partial {
			t.Errorf("%v partial %v", s.Pairs, s.Partial)
		}
	})
}

func TestOldServiceSaysWhenItsPairsAreNotComplete(t *testing.T) {
	const a = "/opt/bin/rig-relay run --repo /src/a --server " + hq
	one := pairs("/src/a", hq)
	for _, goos := range platforms {
		b := newBox(t, goos)
		config(t, filepath.Join(b.configDir(), "config.json"), map[string]any{"server": "https://default.example"})
		for name, c := range map[string]struct {
			line string
			want []Pair
		}{
			"hidden words":        {"$R run --repo /src/b", one},
			"another script":      {"/h/more.sh", one},
			"sourced":             {". /h/env", one},
			"a variable set":      {"export RIGHQ_RELAY_SERVER=" + other, one},
			"set for one command": {"RIGHQ_RELAY_SERVER=" + other + " " + a, one},
			"variable repo":       {"rig-relay run --repo /src/$N --server " + other, pairs("/src/a", hq, "", other)},
			"variable server":     {`rig-relay run --repo /src/b --server "$S"`, pairs("/src/a", hq, "/src/b", "")},
			"all from arguments":  {`rig-relay run "$@"`, one},
			"a relative repo":     {"rig-relay run --repo b --server " + other, pairs("/src/a", hq, "", other)},
			"variable in a host":  {"rig-relay run --repo /src/b --server https://$H", pairs("/src/a", hq, "/src/b", "")},
			"unknown options":     {a + " $EXTRA", one},
		} {
			t.Run(goos+" "+name, func(t *testing.T) {
				os.RemoveAll(b.dir())
				script := filepath.Join(b.home, "w.sh")
				write(t, script, "#!/bin/sh\n"+a+"\n"+c.line+"\n", 0o755)
				b.put(t, svc{name: "x", argv: []string{script}})
				s := b.one(t)
				if !slices.Equal(s.Pairs, c.want) || !s.Partial {
					t.Errorf("%v partial %v", s.Pairs, s.Partial)
				}
			})
		}
		t.Run(goos+" unknown options first", func(t *testing.T) {
			os.RemoveAll(b.dir())
			script := filepath.Join(b.home, "w.sh")
			write(t, script, "#!/bin/sh\n"+a+" $EXTRA\n", 0o755)
			b.put(t, svc{name: "x", argv: []string{script}})
			if s := b.one(t); !slices.Equal(s.Pairs, one) || !s.Partial {
				t.Errorf("%v partial %v", s.Pairs, s.Partial)
			}
		})
		inner := filepath.Join(b.home, "inner.sh")
		write(t, inner, "#!/bin/sh\n"+a+"\n", 0o755)
		for name, argv := range map[string][]string{
			"hidden in the text": {"/bin/sh", "-c", inner + "; $R run"},
			"text":               {"/bin/sh", "-c", a + "; $R run"},
			"variable":           {"/usr/bin/env", "RIGHQ_RELAY_X=1", "rig-relay", "run", "--repo", "/src/a", "--server", hq},
		} {
			t.Run(goos+" "+name, func(t *testing.T) {
				os.RemoveAll(b.dir())
				b.put(t, svc{name: "x", argv: argv})
				if s := b.one(t); !slices.Equal(s.Pairs, one) || !s.Partial {
					t.Errorf("%v partial %v", s.Pairs, s.Partial)
				}
			})
		}
		t.Run(goos+" nothing read", func(t *testing.T) {
			os.RemoveAll(b.dir())
			b.put(t, svc{name: "x", argv: []string{"/opt/bin/rig-relay.sh", "run"}})
			if s := b.one(t); len(s.Pairs) != 0 || !s.Partial {
				t.Errorf("%v partial %v", s.Pairs, s.Partial)
			}
			write(t, b.file("x"), "[Service]\nExecStart=\"rig-relay\n<", 0o644)
			if s := b.one(t); len(s.Pairs) != 0 || !s.Partial {
				t.Errorf("%v partial %v", s.Pairs, s.Partial)
			}
		})
	}
	for name, c := range map[string]struct {
		line string
		want []Pair
	}{
		"environment file":  {"EnvironmentFile=/etc/x", one},
		"specifier in repo": {"ExecStart=\nExecStart=/opt/bin/rig-relay run --repo /src/%i --server " + hq, pairs("", hq)},
		"variable server":   {"ExecStart=\nExecStart=/opt/bin/rig-relay run --repo /src/a --server ${S}", pairs("/src/a", "")},
		"variable options":  {"ExecStart=\nExecStart=/opt/bin/rig-relay run --repo /src/a $OPTS", pairs("/src/a", "")},
		"drop-in":           {"", one},
		"variable account":  {"ExecStart=\nExecStart=/opt/bin/rig-relay run --repo /src/a --server " + hq + " --credential a-${E}", one},
	} {
		t.Run("linux "+name, func(t *testing.T) {
			b := newBox(t, "linux")
			config(t, filepath.Join(b.configDir(), "config.json"), map[string]any{"server": "https://default.example"})
			write(t, b.file("x"), "[Service]\nExecStart="+a+"\n"+c.line+"\n", 0o644)
			if name == "drop-in" {
				write(t, filepath.Join(b.dir(), "x.service.d", "o.conf"), "[Service]\n", 0o644)
			}
			s := b.one(t)
			if !slices.Equal(s.Pairs, c.want) || !s.Partial || strings.ContainsRune(s.Repo+s.Server+s.Account, 0) {
				t.Errorf("%v partial %v %v", s.Pairs, s.Partial, s.Problems)
			}
		})
	}
}

func TestOldServiceRestoreTakesEveryRun(t *testing.T) {
	for _, goos := range platforms {
		t.Run(goos, func(t *testing.T) {
			b := newBox(t, goos)
			machinePath := filepath.Join(b.home, "relay", "machine.json")
			move := func() *Backup {
				bk := NewBackup(machinePath)
				for _, s := range b.find(t, nil) {
					if err := bk.Move(s); err != nil {
						t.Fatal(err)
					}
				}
				return bk
			}
			a := b.put(t, svc{name: "a", argv: run()})
			c := b.put(t, svc{name: "c", argv: run()})
			oldC := read(t, c)
			one := move()
			// As after a killed install that was run again.
			write(t, c, oldC, 0o644)
			d := b.put(t, svc{name: "d", argv: run("--repo", "/src/d")})
			b.put(t, svc{name: "c", argv: run("--once")})
			if err := os.Chmod(c, 0o600); err != nil {
				t.Fatal(err)
			}
			newC, dataD := read(t, c), read(t, d)
			two := move()
			before1, before2 := tree(t, one.Dir()), tree(t, two.Dir())

			r, err := Restore(machinePath)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(r.Files, []string{a, c, d}) || len(r.Conflicts) != 0 {
				t.Errorf("%+v", r)
			}
			if gone(a) || read(t, d) != dataD || read(t, c) != newC || mode(t, c) != 0o600 {
				t.Error("not every service, or not the newest copy")
			}
			for dir, before := range map[string]map[string]snapshot{one.Dir(): before1, two.Dir(): before2} {
				after := tree(t, dir)
				if len(after) != len(before) {
					t.Errorf("%s changed", dir)
				}
				for n, s := range before {
					if after[n] != s {
						t.Errorf("%s changed", n)
					}
				}
			}
		})
	}
}
