package migrate

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const relayA = "/opt/bin/rig-relay run --repo /src/a --server " + hq

// noLogin fails when a file of logins was opened.
func noLogin(t *testing.T, got []string, logins ...string) {
	t.Helper()
	for _, l := range logins {
		if slices.Contains(got, l) {
			t.Errorf("read %v", got)
		}
	}
}

func TestOldServiceNeverOpensALoginFile(t *testing.T) {
	for _, goos := range platforms {
		b := newBox(t, goos)
		creds := filepath.Join(b.home, "credentials.json")
		exe := filepath.Join(b.home, "exe-creds.sh")
		kept := filepath.Join(b.configDir(), "key.sh")
		for _, p := range []string{exe, kept} {
			write(t, p, "#!/bin/sh\n# rig-relay\n", 0o755)
		}
		write(t, creds, "# rig-relay\n", 0o600)
		intoFolder := filepath.Join(b.home, "into.sh")
		otherName := filepath.Join(b.home, "other.sh")
		for link, target := range map[string]string{intoFolder: kept, otherName: exe, filepath.Join(b.configDir(), "out.sh"): filepath.Join(b.home, "out.sh"), filepath.Join(b.home, "folder"): b.configDir()} {
			if err := os.Symlink(target, link); err != nil {
				t.Fatal(err)
			}
		}
		write(t, filepath.Join(b.home, "out.sh"), "#!/bin/sh\n", 0o755)
		script := func(name, text string) string {
			p := filepath.Join(b.home, name)
			write(t, p, text, 0o755)
			return p
		}
		flags := " --store file --store-file " + creds + " --repo /src/a --server " + hq
		exeFlags := " --store-file " + exe + " --repo /src/a"
		array := "args=(" + flags + ")\nexec /opt/bin/rig-relay run \"${args[@]}\"\n"
		lines := "args=(\n--store-file # the login\n" + exe + "\n)\nexec /opt/bin/rig-relay run \"${args[@]}\"\n"
		sh := func(text string) []string { return []string{"/bin/sh", "-c", text} }
		for name, argv := range map[string][]string{
			"an array":                  {script("a.sh", array)},
			"an array, a line each":     {script("l.sh", strings.ReplaceAll(array, " ", "\n"))},
			"an array, executable":      {script("m.sh", lines)},
			"a node option":             {"/usr/bin/node", "--env-file", creds, "/h/app.js"},
			"a shell option":            {"/bin/bash", "--rcfile", creds, "-c", "true"},
			"an input":                  sh("exec " + relayA + " < " + creds),
			"named to another program":  {"/usr/bin/rsync", creds, "/backup"},
			"a text of a program":       sh("cat " + creds),
			"an option in argv":         {script("p.sh", "exec "+relayA+"\n"), "--store-file", exe},
			"an option with =":          {script("p.sh", "exec "+relayA+"\n"), "-store-file=" + exe, exe},
			"an option of another word": {"/bin/sh", "-c", "exec " + exe + "; rig-relay run" + exeFlags},
			"an option in a script":     {script("q.sh", exe+"\nexec /opt/bin/rig-relay run"+exeFlags+"\n")},
			"an option to a link":       {script("p.sh", "exec "+relayA+"\n"), "--store-file", otherName, exe},
			"named later in argv":       {"/bin/sh", "-c", relayA + " --store-file " + exe, exe},
			"a relative option":         {"/bin/sh", "-c", "rig-relay status", "--store-file", "exe-creds.sh", exe},
			"in the folder":             {kept},
			"in the folder, after sh":   {"/bin/sh", kept},
			"in the folder, in a text":  sh("exec " + kept),
			"a link into the folder":    {intoFolder},
			"a link to the folder":      {filepath.Join(b.home, "folder", "key.sh")},
			"a link out of the folder":  {filepath.Join(b.configDir(), "out.sh")},
			"named rig-relay":           {filepath.Join(b.home, "shim", "rig-relay"), "run"},
		} {
			t.Run(goos+" "+name, func(t *testing.T) {
				os.RemoveAll(b.dir())
				os.RemoveAll(filepath.Join(b.home, "shim"))
				os.MkdirAll(filepath.Join(b.home, "shim"), 0o755)
				os.Symlink(kept, filepath.Join(b.home, "shim", "rig-relay"))
				extra := "\t<key>WorkingDirectory</key>\n\t<string>" + b.home + "</string>\n"
				if goos == "linux" {
					extra = "WorkingDirectory=" + b.home + "\n"
				}
				b.put(t, svc{name: "x", argv: argv, extra: extra})
				got := reads(t)
				b.find(t, nil)
				noLogin(t, *got, creds, kept, intoFolder, otherName, filepath.Join(b.home, "folder", "key.sh"), filepath.Join(b.configDir(), "out.sh"), filepath.Join(b.home, "shim", "rig-relay"))
				// exe is a script like any other until an option names it.
				if strings.Contains(strings.Join(argv, " "), "exe-creds") || name == "an array, executable" || name == "an option in a script" {
					noLogin(t, *got, exe)
				}
			})
		}
	}
}

// The folders follow the service's own variables, the Linux keychain lock and
// the folder relayconf names for this process.
func TestOldServiceNeverOpensTheLoginFolders(t *testing.T) {
	check := func(t *testing.T, b box, s svc, kept string) {
		t.Helper()
		write(t, kept, "#!/bin/sh\n# rig-relay\n", 0o755)
		s.name, s.argv = "x", []string{kept}
		b.put(t, s)
		got := reads(t)
		b.find(t, nil)
		noLogin(t, *got, kept)
	}
	t.Run("the service's HOME", func(t *testing.T) {
		b := newBox(t, "darwin")
		other := filepath.Join(b.home, "other")
		check(t, b, svc{env: map[string]string{"HOME": other}}, filepath.Join(other, "Library", "Application Support", "rig-relay", "k.sh"))
	})
	t.Run("without XDG_CONFIG_HOME", func(t *testing.T) {
		b := newBox(t, "linux")
		check(t, b, svc{}, filepath.Join(b.home, ".config", "rig-relay", "k.sh"))
	})
	t.Run("this process", func(t *testing.T) {
		b := newBox(t, "linux")
		own := t.TempDir()
		t.Setenv("HOME", own)
		t.Setenv("XDG_CONFIG_HOME", own)
		dir, err := os.UserConfigDir()
		if err != nil {
			t.Fatal(err)
		}
		check(t, b, svc{}, filepath.Join(dir, "rig-relay", "k.sh"))
	})
}

// A script is what is executable, is named like one, or is given to a shell.
func TestOldServiceWhatIsOpened(t *testing.T) {
	for _, goos := range platforms {
		b := newBox(t, goos)
		put := func(name, text string, mode os.FileMode) string {
			p := filepath.Join(b.home, name)
			write(t, p, text, mode)
			return p
		}
		const text = relayA + "\n"
		sh := func(line string) []string { return []string{"/bin/sh", "-c", line} }
		cases := map[string]struct {
			argv []string
			open bool
		}{
			"executable":            {[]string{put("run", text, 0o755)}, true},
			"after a shell":         {[]string{"/bin/bash", put("after", text, 0o644)}, true},
			"after a shell, a text": {sh("exec bash " + put("after2", text, 0o644)), true},
			"neither":               {[]string{"/usr/bin/timeout", "1h", put("plain", text, 0o644)}, false},
			"neither, in a text":    {sh("exec " + put("plain2", text, 0o644)), false},
			"after extra options":   {[]string{"/bin/bash", "--norc", put("opts", text, 0o644)}, false},
			"behind a program":      {[]string{"/usr/bin/flock", "/tmp/l", put("behind.sh", text, 0o644)}, true},
		}
		for _, ext := range []string{".sh", ".bash", ".zsh"} {
			cases["named "+ext] = struct {
				argv []string
				open bool
			}{[]string{"/usr/bin/timeout", "1h", put("s"+ext, text, 0o644)}, true}
		}
		// Another language's script is read for the name alone.
		for _, ext := range []string{".py", ".rb", ".pl", ".js"} {
			inner := put("inner.sh", text, 0o755)
			cases["named "+ext] = struct {
				argv []string
				open bool
			}{[]string{"/usr/bin/timeout", "1h", put("o"+ext, inner+"\n", 0o644)}, false}
		}
		for name, c := range cases {
			t.Run(goos+" "+name, func(t *testing.T) {
				os.RemoveAll(b.dir())
				b.put(t, svc{name: "x", argv: c.argv})
				got := reads(t)
				found := b.find(t, nil)
				pair := len(found) == 1 && slices.Equal(found[0].Pairs, pairs("/src/a", hq))
				if pair != c.open {
					t.Errorf("found %+v, read %v", found, *got)
				}
				if ext := filepath.Ext(name); ext == ".py" || ext == ".rb" || ext == ".pl" || ext == ".js" {
					if !slices.Contains(*got, filepath.Join(b.home, "o"+ext)) {
						t.Errorf("read %v", *got)
					}
				}
			})
		}
		t.Run(goos+" a bare program", func(t *testing.T) {
			os.RemoveAll(b.dir())
			put("bare", text, 0o755)
			extra := "\t<key>WorkingDirectory</key>\n\t<string>" + b.home + "</string>\n"
			if goos == "linux" {
				extra = "WorkingDirectory=" + b.home + "\n"
			}
			b.put(t, svc{name: "x", argv: []string{"bare"}, extra: extra})
			if got := b.find(t, nil); len(got) != 0 {
				t.Errorf("%+v", got)
			}
		})
		// Without a suffix, an interpreter or a first line says the language.
		inner := put("inner.sh", text, 0o755)
		for name, argv := range map[string][]string{
			"given to python":  {"/usr/bin/python3", put("py", inner+"\n", 0o644)},
			"a first line":     {put("fl", "#!/usr/bin/env python3\n"+inner+"\n", 0o755)},
			"python text":      {"/usr/bin/python3", "-c", "# rig-relay\nrun('" + inner + "')"},
			"python in a text": {"/bin/sh", "-c", "# rig-relay\npython3 -c 'run " + inner + "'"},
		} {
			t.Run(goos+" "+name, func(t *testing.T) {
				os.RemoveAll(b.dir())
				b.put(t, svc{name: "x", argv: argv})
				got := reads(t)
				b.find(t, nil)
				noLogin(t, *got, inner)
				if name == "given to python" && !slices.Contains(*got, argv[1]) {
					t.Errorf("read %v", *got)
				}
			})
		}
	}
}

// Whatever stands around it, a text or script that names rig-relay is reported.
func TestOldServiceReportedBehindOptions(t *testing.T) {
	for _, goos := range platforms {
		b := newBox(t, goos)
		w := filepath.Join(b.home, "w.sh")
		write(t, w, relayA+"\n", 0o755)
		py := filepath.Join(b.home, "w.py")
		write(t, py, "# rig-relay\n", 0o644)
		for name, c := range map[string]struct {
			argv []string
			want []Pair
		}{
			"-euo pipefail": {[]string{"/bin/bash", "-euo", "pipefail", "-c", relayA}, pairs("/src/a", hq)},
			"-eo pipefail":  {[]string{"/bin/bash", "-eo", "pipefail", w}, pairs("/src/a", hq)},
			"-O extglob":    {[]string{"/bin/bash", "-O", "extglob", w}, pairs("/src/a", hq)},
			"timeout":       {[]string{"/usr/bin/timeout", "1h", "/bin/sh", "-c", relayA}, pairs("/src/a", hq)},
			"flock":         {[]string{"/usr/bin/flock", "/tmp/l", "/bin/sh", "-c", relayA}, pairs("/src/a", hq)},
			"screen":        {[]string{"/usr/bin/screen", "-DmS", "r", "/bin/sh", "-c", relayA}, pairs("/src/a", hq)},
			"python -W":     {[]string{"/usr/bin/python3", "-W", "ignore", py}, nil},
		} {
			t.Run(goos+" "+name, func(t *testing.T) {
				os.RemoveAll(b.dir())
				b.put(t, svc{name: "x", argv: c.argv})
				s := b.one(t)
				b.leftAlone(t, s, "wrapper script or shell")
				if !slices.Equal(s.Pairs, c.want) || !s.Partial {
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
		"a variable from a file":      "ExecStart=/bin/sh -c '$$CMD'\nEnvironmentFile=%h/.config/rig-relay/env\n",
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

// A folder, or a text, that ends like an interpreter is no interpreter, and a
// variable beside a word hides neither it nor the login it names.
func TestOldServiceWordsThatLookLikeSomethingElse(t *testing.T) {
	b := newBox(t, "linux")
	w, exe, node := filepath.Join(b.home, "w.sh"), filepath.Join(b.home, "exe.sh"), filepath.Join(b.home, "node")
	write(t, w, relayA+"\n", 0o755)
	write(t, exe, "# rig-relay\n", 0o755)
	write(t, filepath.Join(node, "keep"), "", 0o644)
	found := func(t *testing.T, line string) []string {
		t.Helper()
		write(t, b.file("x"), "[Service]\nExecStart="+line+"\n", 0o644)
		got := reads(t)
		if s := b.one(t); !slices.Equal(s.Pairs, pairs("/src/a", hq)) {
			t.Errorf("%v", s.Pairs)
		}
		return *got
	}
	for name, line := range map[string]string{
		"a text ending in one":  "/bin/sh -c 'exec " + w + " " + node + "'",
		"a folder of that name": "/bin/sh -c 'exec " + w + "' " + node,
		"a script before $":     "/bin/sh -c 'echo $X; exec " + w + "'",
		"a $ after the script":  "/bin/sh -c 'exec " + w + " $X'",
		"a word like an option": "/bin/sh -c 'command config " + w + "'",
		"a script in the repo":  "/bin/sh -c 'exec " + w + " --repo " + b.home + "'",
		"a next command":        "@/bin/true ; " + relayA,
		"a text in a text":      "/bin/sh -c \"sh -c 'exec " + w + "'\"",
	} {
		t.Run(name, func(t *testing.T) { found(t, line) })
	}
	t.Run("an option before $", func(t *testing.T) {
		noLogin(t, found(t, "/bin/sh -c 'echo $X; "+relayA+" --store-file "+exe+"'"), exe)
	})
}

// The working folder is where logins are kept: the script there is not opened,
// and the unit that names the folder is still returned.
func TestOldServiceScriptAmongTheLogins(t *testing.T) {
	b := newBox(t, "linux")
	kept := filepath.Join(b.configDir(), "run.sh")
	write(t, kept, relayA+"\n", 0o755)
	write(t, b.file("x"), "[Service]\nWorkingDirectory="+b.configDir()+"\nExecStart=/bin/sh run.sh\n", 0o644)
	got := reads(t)
	b.leftAlone(t, b.one(t), "wrapper script or shell")
	noLogin(t, *got, kept)
}

// Holding the name does not make a word a relay.
func TestOldServiceNamedInAWord(t *testing.T) {
	// A log is tailed under a folder of the name, with a space in the path.
	t.Run("a log", func(t *testing.T) {
		for _, goos := range platforms {
			b := newBox(t, goos)
			for _, log := range []string{filepath.Join(b.home, "My Logs", "rig-relay", "x.log"), filepath.Join(b.home, "rig-relay logs", "x.log")} {
				write(t, log, "x\n", 0o644)
				b.put(t, svc{name: "x", argv: []string{"/usr/bin/tail", "-f", log}})
				if got := b.find(t, nil); len(got) != 0 {
					t.Errorf("%s: %+v", goos, got)
				}
			}
		}
	})
	// The folder is there already, and is where the logins are kept.
	t.Run("a folder made before the start", func(t *testing.T) {
		b := newBox(t, "linux")
		write(t, filepath.Join(b.configDir(), "keep"), "", 0o644)
		write(t, b.file("x"), "[Service]\nExecStartPre=/bin/mkdir -p "+b.configDir()+"\nExecStart="+relayA+"\n", 0o644)
		if s := b.one(t); !s.Understood() || s.Partial {
			t.Errorf("%v partial %v", s.Problems, s.Partial)
		}
	})
	for name, argv := range map[string][]string{
		"given to a shell":        {"/usr/bin/flock", "/tmp/l", "/bin/sh", "/gone/rig-relay-start"},
		"given to an interpreter": {"/usr/bin/python3", "-u", "/gone/rig-relay.py"},
		"set as a variable":       {"/usr/bin/env", "CMD=/opt/bin/rig-relay", "/gone/start"},
	} {
		t.Run(name, func(t *testing.T) {
			b := newBox(t, "linux")
			b.put(t, svc{name: "x", argv: argv})
			b.leftAlone(t, b.one(t), "wrapper script or shell")
		})
	}
}
