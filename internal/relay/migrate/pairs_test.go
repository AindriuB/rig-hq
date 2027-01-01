package migrate

import (
	"os"
	"path/filepath"
	"slices"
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
	oldHead := readHead
	readHead = func(p string) ([]byte, error) {
		got = append(got, p)
		return oldHead(p)
	}
	t.Cleanup(func() { readFile, readHead = old, oldHead })
	return &got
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
			"two commands":    a + " & " + c,
			"one line":        a + " & " + c + "; wait",
			"loop and output": "set -eu; export PATH=/usr/bin:$PATH; while true; do " + a + " >> \"/tmp/a b.log\" 2>&1; " + c + " > /dev/null; sleep 5; done",
		} {
			t.Run(goos+" "+name, func(t *testing.T) {
				os.RemoveAll(b.dir())
				b.put(t, svc{name: "x", argv: []string{"/bin/sh", "-c", text}})
				s := b.one(t)
				b.leftAlone(t, s, "wrapper script or shell")
				if !slices.Equal(s.Pairs, both) || !s.MayHideRepos {
					t.Errorf("%v may hide %v", s.Pairs, s.MayHideRepos)
				}
			})
		}
		t.Run(goos+" understood", func(t *testing.T) {
			os.RemoveAll(b.dir())
			b.put(t, svc{name: "x", argv: run()})
			s := b.one(t)
			if !slices.Equal(s.Pairs, pairs("/src/app", hq)) || s.MayHideRepos {
				t.Errorf("%v may hide %v %v", s.Pairs, s.MayHideRepos, s.Problems)
			}
		})
	}
	t.Run("two ExecStart lines", func(t *testing.T) {
		b := newBox(t, "linux")
		write(t, b.file("x"), "[Service]\nType=oneshot\nExecStart="+a+"\nExecStart="+c+"\n", 0o644)
		s := b.one(t)
		b.leftAlone(t, s, "[Service] ExecStart twice", "writes only with a timer", "it has no [Install]")
		if !slices.Equal(s.Pairs, both) || s.MayHideRepos {
			t.Errorf("%v may hide %v", s.Pairs, s.MayHideRepos)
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
				b.put(t, svc{name: "x", argv: []string{"/bin/sh", "-c", a + "; " + c.line}})
				s := b.one(t)
				if !slices.Equal(s.Pairs, c.want) || !s.MayHideRepos {
					t.Errorf("%v may hide %v", s.Pairs, s.MayHideRepos)
				}
			})
		}
		for name, argv := range map[string][]string{
			"unknown options first": {"/bin/sh", "-c", a + " $EXTRA"},
			"hidden in the text":    {"/bin/sh", "-c", a + "; $R run"},
			"variable":              {"/usr/bin/env", "RIGHQ_RELAY_X=1", "rig-relay", "run", "--repo", "/src/a", "--server", hq},
		} {
			t.Run(goos+" "+name, func(t *testing.T) {
				os.RemoveAll(b.dir())
				b.put(t, svc{name: "x", argv: argv})
				if s := b.one(t); !slices.Equal(s.Pairs, one) || !s.MayHideRepos {
					t.Errorf("%v may hide %v", s.Pairs, s.MayHideRepos)
				}
			})
		}
		t.Run(goos+" nothing read", func(t *testing.T) {
			os.RemoveAll(b.dir())
			b.put(t, svc{name: "x", argv: []string{"/opt/bin/rig-relay.sh", "run"}})
			if s := b.one(t); len(s.Pairs) != 0 || !s.MayHideRepos {
				t.Errorf("%v may hide %v", s.Pairs, s.MayHideRepos)
			}
			write(t, b.file("x"), "[Service]\nExecStart=\"rig-relay\n<", 0o644)
			if s := b.one(t); len(s.Pairs) != 0 || !s.MayHideRepos {
				t.Errorf("%v may hide %v", s.Pairs, s.MayHideRepos)
			}
		})
	}
	for name, c := range map[string]struct {
		line string
		want []Pair
	}{
		"environment file":  {"ExecStart=" + a + "\nEnvironmentFile=/etc/x", one},
		"specifier in repo": {"ExecStart=/opt/bin/rig-relay run --repo /src/%i --server " + hq, pairs("", hq)},
		"variable server":   {"ExecStart=/opt/bin/rig-relay run --repo /src/a --server ${S}", pairs("/src/a", "")},
		"variable options":  {"ExecStart=/opt/bin/rig-relay run --repo /src/a $OPTS", pairs("/src/a", "")},
		"drop-in":           {"ExecStart=" + a, one},
		"variable account":  {"ExecStart=/opt/bin/rig-relay run --repo /src/a --server " + hq + " --credential a-${E}", one},
	} {
		t.Run("linux "+name, func(t *testing.T) {
			b := newBox(t, "linux")
			config(t, filepath.Join(b.configDir(), "config.json"), map[string]any{"server": "https://default.example"})
			write(t, b.file("x"), "[Service]\n"+c.line+"\n", 0o644)
			if name == "drop-in" {
				write(t, filepath.Join(b.dir(), "x.service.d", "o.conf"), "[Service]\n", 0o644)
			}
			s := b.one(t)
			// An environment file changes no word of the command.
			if !slices.Equal(s.Pairs, c.want) || s.MayHideRepos != (name != "environment file") || s.Understood() {
				t.Errorf("%v may hide %v %v", s.Pairs, s.MayHideRepos, s.Problems)
			}
		})
	}
}
