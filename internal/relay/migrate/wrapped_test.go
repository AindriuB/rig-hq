package migrate

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// Shell shapes: reported, never complete, only what is written out plainly.
func TestOldServiceWrappedIsReportedAndNeverComplete(t *testing.T) {
	for _, goos := range platforms {
		b := newBox(t, goos)
		const a = "/opt/bin/rig-relay run --repo /src/a --server " + hq
		sh := func(text string) []string { return []string{"/bin/sh", "-c", text} }
		line := func(repo string) []string {
			return sh("/opt/bin/rig-relay run --repo " + repo + " --server " + hq)
		}
		login := " --server " + hq + " --store file --store-file /h/credentials.json"
		type shape struct {
			argv []string
			want []Pair
		}
		cases := map[string]shape{
			"a repo named node":     {[]string{"/usr/bin/env", "rig-relay", "run", "--server", hq, "--repo", "/src/node"}, pairs("/src/node", hq)},
			"a repo named ruby":     {sh("exec rig-relay run --repo /src/ruby" + login), pairs("/src/ruby", hq)},
			"a config of its own":   {sh("exec rig-relay run --repo /src/a --config /h/c.json"), pairs("/src/a", "")},
			"program in a variable": {sh(`R=/opt/bin/rig-relay; exec "$R" run --repo /src/a --server ` + hq), nil},
			"words as parameters":   {[]string{"/bin/sh", "-c", `exec /opt/bin/rig-relay "$@"`, "x", "run", "--repo", "/src/a", "--server", hq}, nil},
			"another subcommand":    {sh("rig-relay status"), nil},
			"python code":           {[]string{"/usr/bin/python3", "-c", "os.system('rig-relay')"}, nil},
			"perl code":             {[]string{"/usr/bin/perl", "-e", "system 'rig-relay'"}, nil},
			"an escaped space":      {line(`/src/my\ app`), pairs("", hq)},
			"a wildcard":            {line("/src/ap*"), pairs("", hq)},
			"a question mark":       {line("/src/ap?"), pairs("", hq)},
			"a class":               {line("/src/ap[p]"), pairs("", hq)},
			"braces":                {line("/src/{a,b}"), pairs("", hq)},
			"a tilde":               {line("/src/~x"), pairs("", hq)},
			"a variable":            {line("/src/$X"), pairs("", hq)},
			"a command's output":    {line("/src/`x`"), pairs("", hq)},
			"a specifier":           {line("/src/%i"), pairs("", hq)},
			"an escaped quote":      {line(`"/src/a\" b"`), pairs("", hq)},
			"a quoted space":        {line(`'/src/my app'`), pairs("/src/my app", hq)},
			"a backslash in quotes": {line(`'/src/a\'`), pairs("", hq)},
			"a hash in a word":      {line("/src/a#b"), pairs("/src/a#b", hq)},
			"a server to normalise": {sh("rig-relay run --repo /src/a --server HTTPS://HQ.example/"), pairs("/src/a", hq)},
			"signs in a comment":    {sh(`: # see <'"; ` + a), nil},
		}
		// A unit's value is one line.
		if goos == "darwin" {
			cases["signs in comments"] = shape{sh("# see <\n" + a + "\n# or >\"\n/opt/bin/rig-relay run --repo /src/c --server " + hq + "\necho \"x\""), pairs("/src/a", hq, "/src/c", hq)}
		}
		for name, c := range cases {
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

func TestOldServiceRelayOnAnotherExecLine(t *testing.T) {
	const a, c = "/opt/bin/rig-relay run --repo /src/a --server " + hq, "/opt/bin/rig-relay run --once --repo /src/c --server " + other
	both := pairs("/src/a", hq, "/src/c", other)
	for _, key := range []string{"ExecCondition", "ExecStartPre", "ExecStartPost", "ExecReload", "ExecStop", "ExecStopPost"} {
		t.Run(key, func(t *testing.T) {
			b := newBox(t, "linux")
			write(t, b.file("x"), "[Service]\n"+key+"="+c+"\nExecStart="+a+"\n", 0o644)
			s := b.one(t)
			b.leftAlone(t, s, "several commands")
			if !slices.Equal(s.Pairs, both) || s.Partial || s.Repo != "/src/a" {
				t.Errorf("%v partial %v repo %q", s.Pairs, s.Partial, s.Repo)
			}
		})
	}
	for name, c2 := range map[string]struct {
		text    string
		want    []Pair
		partial bool
	}{
		"only there":   {"ExecStartPre=" + c + "\nExecStart=/bin/true\n", pairs("/src/c", other), false},
		"wrapped":      {"ExecStart=" + a + "\nExecStartPost=/bin/sh -c '" + c + "'\n", both, true},
		"not parsed":   {"ExecStart=" + a + "\nExecStop=" + c + " \\q\n", pairs("/src/a", hq), true},
		"a variable":   {"ExecStart=" + a + "\nExecStop=/opt/bin/rig-relay run --repo /src/c --server $S\n", pairs("/src/a", hq, "/src/c", ""), true},
		"after a sign": {"ExecStart=" + a + "\nExecStop=-" + c + "\n", both, false},
	} {
		t.Run(name, func(t *testing.T) {
			b := newBox(t, "linux")
			write(t, b.file("x"), "[Service]\n"+c2.text, 0o644)
			s := b.one(t)
			if s.Understood() || !slices.Contains(s.Problems, "it has several commands") {
				t.Errorf("%v", s.Problems)
			}
			if !slices.Equal(s.Pairs, c2.want) || s.Partial != c2.partial {
				t.Errorf("%v partial %v", s.Pairs, s.Partial)
			}
		})
	}
	// Other lines that start no relay change nothing.
	b := newBox(t, "linux")
	write(t, b.file("x"), "[Service]\nExecStartPre=/usr/bin/find /tmp -exec rm {} \\;\nExecStartPre=:/bin/true %i\nExecStart="+a+
		"\nExecStop=/bin/kill -HUP $MAINPID\nExecStopPost=/opt/bin/rig-relay status\nExecReload="+c+"\nExecReload=\n", 0o644)
	if s := b.one(t); !s.Understood() || s.Partial || !slices.Equal(s.Pairs, pairs("/src/a", hq)) {
		t.Errorf("%v %v partial %v", s.Problems, s.Pairs, s.Partial)
	}
}

// A service comes back from its newest backup alone, with that backup's files.
func TestOldServiceRestoreOneServiceAtATime(t *testing.T) {
	move := func(t *testing.T, b box) {
		t.Helper()
		if err := NewBackup(filepath.Join(b.home, "relay", "machine.json")).Move(b.one(t)); err != nil {
			t.Fatal(err)
		}
	}
	restore := func(t *testing.T, b box) Restored {
		t.Helper()
		r, err := Restore(filepath.Join(b.home, "relay", "machine.json"))
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	t.Run("a timer since dropped", func(t *testing.T) {
		b := newBox(t, "linux")
		file, timer := b.put(t, svc{name: "x", argv: run()}), filepath.Join(b.dir(), "x.timer")
		write(t, timer, "[Timer]\nOnBootSec=1\n", 0o644)
		move(t, b)
		b.put(t, svc{name: "x", argv: run()})
		move(t, b)
		if r := restore(t, b); !slices.Equal(r.Files, []string{file}) || len(r.Conflicts) != 0 || !gone(timer) {
			t.Errorf("%+v", r)
		}
	})
	t.Run("a label in another file", func(t *testing.T) {
		b := newBox(t, "darwin")
		one, two := b.file("one"), b.file("two")
		write(t, one, plist("lbl", run(), nil, ""), 0o644)
		move(t, b)
		write(t, two, plist("lbl", run(), nil, ""), 0o644)
		move(t, b)
		if r := restore(t, b); !slices.Equal(r.Files, []string{two}) || len(r.Conflicts) != 0 || !gone(one) {
			t.Errorf("%+v", r)
		}
	})
	// Two services that had one file: the newer goes back, the older is reported.
	t.Run("a file used again", func(t *testing.T) {
		b := newBox(t, "darwin")
		file := b.file("a")
		write(t, file, plist("first", run(), nil, ""), 0o644)
		move(t, b)
		write(t, file, plist("second", run(), nil, ""), 0o644)
		move(t, b)
		r := restore(t, b)
		if !slices.Equal(r.Files, []string{file}) || !slices.Equal(r.Conflicts, []string{file}) || !strings.Contains(read(t, file), "second") {
			t.Errorf("%+v", r)
		}
		write(t, file, "edited", 0o644)
		if r := restore(t, b); !slices.Equal(r.Conflicts, []string{file}) {
			t.Errorf("%+v", r)
		}
	})
}

// systemd expands a variable in a shell's line; what is written out beside it
// is still given.
func TestOldServiceWrappedUnitWithAVariable(t *testing.T) {
	b := newBox(t, "linux")
	write(t, b.file("x"), "[Service]\nExecStart=/bin/sh -c 'echo $X; rig-relay run --repo /src/a --server "+hq+"'\n", 0o644)
	if s := b.one(t); !slices.Equal(s.Pairs, pairs("/src/a", hq)) || !s.Partial {
		t.Errorf("%q partial %v", s.Pairs, s.Partial)
	}
}
