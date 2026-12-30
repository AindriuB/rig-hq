package migrate

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/AindriuB/rig-hq/internal/relay/install"
	"github.com/AindriuB/rig-hq/internal/relay/machine"
)

// calls records what Stop and Start ask of the platform.
type calls []string

func (c *calls) StopService(_ context.Context, n string, _ install.Env) error {
	*c = append(*c, "stop "+n)
	return nil
}
func (c *calls) DisableService(_ context.Context, n string, _ install.Env) error {
	*c = append(*c, "disable "+n)
	return nil
}
func (c *calls) StartService(_ context.Context, n string, _ install.Env) error {
	*c = append(*c, "start "+n)
	return nil
}

type snapshot struct {
	data string
	mode os.FileMode
	link string
}

func snap(t *testing.T, path string) snapshot {
	t.Helper()
	st, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	s := snapshot{mode: st.Mode()}
	s.link, _ = os.Readlink(path)
	if st.Mode().IsRegular() || st.Mode()&os.ModeSymlink != 0 {
		data, _ := os.ReadFile(path)
		s.data = string(data)
	}
	return s
}

// leftAlone checks s is reported with every reason, and that Stop and Backup
// change nothing about it.
func (b box) leftAlone(t *testing.T, s Service, reasons ...string) {
	t.Helper()
	if s.Understood() {
		t.Fatalf("understood: %+v", s)
	}
	all := strings.Join(s.Problems, "; ")
	for _, r := range reasons {
		if !strings.Contains(all, r) {
			t.Errorf("problems %q lack %q", all, r)
		}
	}
	if len(s.Problems) != len(reasons) {
		t.Errorf("problems %q, want only %q", all, reasons)
	}
	before := snap(t, s.File)
	var c calls
	if err := Stop(context.Background(), &c, s, b.env); err == nil || len(c) != 0 {
		t.Errorf("Stop: %v, calls %v", err, c)
	}
	bk := NewBackup(filepath.Join(b.home, "m", "machine.json"))
	if err := bk.Move(s); err == nil || bk.Dir() != "" {
		t.Errorf("Move: %v, folder %q", err, bk.Dir())
	}
	if after := snap(t, s.File); after != before {
		t.Errorf("file changed: %+v to %+v", before, after)
	}
	if calls, _ := os.ReadFile(b.log); len(calls) != 0 {
		t.Errorf("service manager called: %s", calls)
	}
}

func TestOldServiceNotUnderstoodByItsFlags(t *testing.T) {
	cases := map[string]struct {
		extra []string
		want  string
	}{
		"unknown flag":         {[]string{"--verbose"}, `unknown flag "-verbose"`},
		"help":                 {[]string{"-h"}, `unknown flag "-h"`},
		"not a flag":           {[]string{"tok-SECRET"}, "not a flag"},
		"after terminator":     {[]string{"--", "x"}, "not a flag"},
		"single dash":          {[]string{"-"}, "not a flag"},
		"bad bool":             {[]string{"--once=maybe"}, "not true or false"},
		"no value":             {[]string{"--environment"}, "has no value"},
		"bad interval":         {[]string{"--interval", "soon"}, "settings cannot be read"},
		"server is not secure": {[]string{"--server", "http://hq.example"}, "settings cannot be read"},
	}
	for _, goos := range platforms {
		for name, c := range cases {
			t.Run(goos+" "+name, func(t *testing.T) {
				b := newBox(t, goos)
				b.put(t, svc{name: "x", argv: run(c.extra...)})
				s := b.one(t)
				b.leftAlone(t, s, c.want)
				if s.Repo != "/src/app" {
					t.Errorf("repo %q", s.Repo)
				}
				if name != "server is not secure" && s.Server != "https://hq.example" {
					t.Errorf("server %q", s.Server)
				}
				if strings.Contains(strings.Join(s.Problems, " "), "SECRET") {
					t.Error("a value is repeated")
				}
			})
		}
	}
}

func TestOldServiceNotUnderstoodByVariablesAndDropIns(t *testing.T) {
	for _, goos := range platforms {
		t.Run(goos+" variable", func(t *testing.T) {
			b := newBox(t, goos)
			b.put(t, svc{name: "a", argv: strings.Fields(relayA), env: map[string]string{"RIGHQ_RELAY_ENVIRONMENT": ""}})
			b.refused(t, "it sets the variable RIGHQ_RELAY_ENVIRONMENT")
		})
	}
	const tm = timerUnitText
	for name, files := range map[string]map[string]string{
		"a-b-c.service.d": nil, "a-.service.d": nil, "a-b-.service.d": nil, "service.d": nil,
		"a-b-c.timer.d": {"a-b-c.timer": tm}, "a-.timer.d": {"a-b-c.timer": tm}, "timer.d": {"a-b-c.timer": tm},
	} {
		t.Run("linux drop-in "+name, func(t *testing.T) {
			b := newBox(t, "linux")
			text, want := service, "it has a drop-in"
			if files != nil {
				text, want = "[Service]\nExecStart="+relayA+"\n", "its timer has a drop-in"
			}
			write(t, b.file("a-b-c"), text, 0o644)
			write(t, filepath.Join(b.dir(), name, "o.conf"), "[Service]\n", 0o644)
			for p, data := range files {
				write(t, filepath.Join(b.dir(), p), data, 0o644)
			}
			b.refused(t, want)
		})
	}
}

func TestOldServiceNotUnderstoodByItsLoginStore(t *testing.T) {
	for _, goos := range platforms {
		t.Run(goos, func(t *testing.T) {
			b := newBox(t, goos)
			one, two := filepath.Join(b.home, "one.json"), filepath.Join(b.home, "two.json")
			write(t, one, "{}", 0o600)
			link := filepath.Join(b.home, "link.json")
			if err := os.Symlink(one, link); err != nil {
				t.Fatal(err)
			}
			b.put(t, svc{name: "a", argv: run("--store", "file", "--store-file", one)})
			b.put(t, svc{name: "b", argv: run("--store", "file", "--store-file", link)}) // the same file
			b.put(t, svc{name: "c", argv: run("--store", "file", "--store-file", two)})
			b.put(t, svc{name: "d", argv: run()}) // keychain
			b.put(t, svc{name: "e", argv: run("--server", "https://other.example")})

			got := b.find(t, nil)
			if len(got) != 5 || !got[0].Understood() || !got[1].Understood() || !got[4].Understood() {
				t.Fatalf("%+v", got)
			}
			b.leftAlone(t, got[2], "login store")
			b.leftAlone(t, got[3], "login store")

			// machine.json goes first, whatever an earlier service uses.
			got = b.find(t, map[string]machine.Store{"https://hq.example": {Kind: "file", File: two}})
			b.leftAlone(t, got[0], "login store")
			b.leftAlone(t, got[1], "login store")
			if !got[2].Understood() {
				t.Errorf("%v", got[2].Problems)
			}

			// A service that is not understood chooses nothing.
			b.put(t, svc{name: "a", argv: run("--store", "file", "--store-file", two, "--nope")})
			got = b.find(t, nil)
			if !got[1].Understood() {
				t.Errorf("%v", got[1].Problems)
			}
		})
	}
}

func TestOldServiceNotUnderstoodBehindAWrapper(t *testing.T) {
	const tail = "--repo /src/app --server https://hq.example"
	for _, goos := range platforms {
		b := newBox(t, goos)
		named := filepath.Join(b.home, "rig-relay")
		write(t, named, "#!/bin/sh\nexit 0\n", 0o755)
		args := strings.Fields(tail)
		cases := map[string]struct {
			argv       []string
			repo, want string
		}{
			"env":               {append([]string{"/usr/bin/env", "rig-relay", "run"}, args...), "/src/app", "https://hq.example"},
			"shell":             {[]string{"/bin/sh", "-c", "exec /opt/rig-relay run " + tail + " && echo --repo /elsewhere"}, "/src/app", "https://hq.example"},
			"shell no words":    {[]string{"/bin/sh", "-c", `"$R" run; rig-relay run`}, "", ""},
			"its name":          {[]string{"/opt/bin/rig-relay.sh", "run"}, "", ""},
			"a script so named": {[]string{named, "run", "--repo", "/src/app"}, "/src/app", ""},
		}
		for name, c := range cases {
			t.Run(goos+" "+name, func(t *testing.T) {
				os.RemoveAll(b.dir())
				b.put(t, svc{name: "x", argv: c.argv})
				s := b.one(t)
				b.leftAlone(t, s, "wrapper script or shell")
				if s.Repo != c.repo || (c.want != "" && s.Server != c.want) {
					t.Errorf("repo %q server %q", s.Repo, s.Server)
				}
			})
		}
		t.Run(goos+" other programs", func(t *testing.T) {
			os.RemoveAll(b.dir())
			b.put(t, svc{name: "v", argv: []string{"/opt/bin/rig-relay-tool", "status"}})
			b.put(t, svc{name: "y", argv: []string{"/bin/cat", "/h/rig-relay/notes"}})
			b.put(t, svc{name: "z", argv: []string{"/opt/bin/rig-relay", "status"}})
			if got := b.find(t, nil); len(got) != 0 {
				t.Errorf("found %+v", got)
			}
		})
	}
}

func TestOldServiceNotUnderstoodByItsRepo(t *testing.T) {
	for _, goos := range platforms {
		for name, argv := range map[string][]string{
			"relative": {"/opt/bin/rig-relay", "run", "--repo", "src/app", "--server", "https://hq.example"},
			"omitted":  {"/opt/bin/rig-relay", "run", "--server", "https://hq.example"},
		} {
			t.Run(goos+" "+name, func(t *testing.T) {
				b := newBox(t, goos)
				b.put(t, svc{name: "x", argv: argv})
				s := b.one(t)
				b.leftAlone(t, s, "--repo is not an absolute path")
				if s.Repo != "" || s.Server != "https://hq.example" {
					t.Errorf("repo %q server %q", s.Repo, s.Server)
				}
			})
		}
		// The saved remote is in the clone, so a clone that cannot be read
		// leaves the remote unknown.
		t.Run(goos+" no clone", func(t *testing.T) {
			b := newBox(t, goos)
			cfg := filepath.Join(b.home, "c.json")
			config(t, cfg, map[string]any{"clones": map[string]any{"c-x": map[string]any{"remote": "fork"}}})
			b.put(t, svc{name: "x", argv: run("--config", cfg)})
			b.leftAlone(t, b.one(t), "saved remote cannot be read")
			b.put(t, svc{name: "x", argv: run("--config", cfg, "--remote", "up")})
			if s := b.one(t); !s.Understood() || s.Remote != "up" {
				t.Errorf("%+v", s)
			}
		})
	}
}

func TestOldServiceNotUnderstoodWhenItCannotBeParsed(t *testing.T) {
	const want = "cannot be read or parsed"
	bad := map[string]map[string]string{
		"darwin": {
			"binary":          "bplist00\x00\x01/opt/bin/rig-relay\x00run",
			"cut off":         "<plist><dict><key>Label</key><string>rig-relay",
			"not an array":    "<plist><dict><key>ProgramArguments</key><string>rig-relay</string></dict></plist>",
			"not a string":    "<plist><dict><key>ProgramArguments</key><array><integer>1</integer><string>rig-relay</string></array></dict></plist>",
			"no key":          "<plist><dict><string>rig-relay</string></dict></plist>",
			"unknown element": "<plist><dict><key>rig-relay</key><nope/></dict></plist>",
			"no dictionary":   "<plist><string>rig-relay</string></plist>",
			"empty":           "<plist><!-- rig-relay --></plist>",
			"two roots":       "<plist><dict/><dict><key>a</key><string>rig-relay</string></dict></plist>",
		},
		"linux": {
			"open quote": "[Service]\nExecStart=/opt/bin/rig-relay run \"--repo\n",
			"escape":     "[Service]\nExecStart=/opt/bin/rig-relay run \\q\n",
		},
	}
	for _, goos := range platforms {
		for name, data := range bad[goos] {
			t.Run(goos+" "+name, func(t *testing.T) {
				b := newBox(t, goos)
				write(t, b.file("x"), data, 0o644)
				s := b.one(t)
				if s.Understood() || !strings.Contains(strings.Join(s.Problems, "; "), want) || !s.Partial {
					t.Errorf("%q partial %v", s.Problems, s.Partial)
				}
				// The same fault in a file that says nothing of rig-relay is not ours.
				write(t, b.file("x"), strings.ReplaceAll(data, "rig-relay", "other"), 0o644)
				if got := b.find(t, nil); len(got) != 0 {
					t.Errorf("found %+v", got)
				}
			})
		}
		t.Run(goos+" dangling link", func(t *testing.T) {
			b := newBox(t, goos)
			if err := os.MkdirAll(b.dir(), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(filepath.Join(b.home, "gone"), b.file("rig-relay-old")); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(filepath.Join(b.home, "gone"), b.file("unrelated")); err != nil {
				t.Fatal(err)
			}
			b.leftAlone(t, b.one(t), want, "symbolic link")
		})
		t.Run(goos+" dangling link to rig-relay", func(t *testing.T) {
			b := newBox(t, goos)
			if err := os.MkdirAll(b.dir(), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(filepath.Join(b.home, "gone", "rig-relay.conf"), b.file("old")); err != nil {
				t.Fatal(err)
			}
			b.leftAlone(t, b.one(t), want, "symbolic link")
		})
		t.Run(goos+" pipe", func(t *testing.T) {
			b := newBox(t, goos)
			if err := os.MkdirAll(b.dir(), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := syscall.Mkfifo(b.file("rig-relay-pipe"), 0o600); err != nil {
				t.Fatal(err)
			}
			b.leftAlone(t, b.one(t), want)
		})
	}
}

func TestOldServiceNotUnderstoodAsASymbolicLink(t *testing.T) {
	for _, goos := range platforms {
		t.Run(goos, func(t *testing.T) {
			b := newBox(t, goos)
			target := filepath.Join(b.home, "dotfiles", "x")
			b.put(t, svc{name: "x", argv: run()})
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(b.file("x"), target); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, b.file("x")); err != nil {
				t.Fatal(err)
			}
			s := b.one(t)
			b.leftAlone(t, s, "symbolic link")
			if s.Repo != "/src/app" || s.Server != "https://hq.example" {
				t.Errorf("repo %q server %q", s.Repo, s.Server)
			}
			if got, err := os.Readlink(b.file("x")); err != nil || got != target {
				t.Errorf("link %q %v", got, err)
			}
		})
	}
	t.Run("linux timer", func(t *testing.T) {
		b := newBox(t, "linux")
		write(t, b.file("x"), "[Service]\nExecStart="+quoted(run())+"\n", 0o644)
		target := filepath.Join(b.home, "x.timer")
		write(t, target, timerUnitText, 0o644)
		link := filepath.Join(b.dir(), "x.timer")
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
		b.leftAlone(t, b.one(t), "timer file is a symbolic link")
		if got, err := os.Readlink(link); err != nil || got != target {
			t.Errorf("link %q %v", got, err)
		}
		if err := os.Remove(target); err != nil {
			t.Fatal(err)
		}
		b.leftAlone(t, b.one(t), "timer file is a symbolic link", "timer cannot be read")
	})
}

func TestOldServiceNotUnderstoodWhenItCannotBeStoppedOrStarted(t *testing.T) {
	t.Run("no label", func(t *testing.T) {
		b := newBox(t, "darwin")
		write(t, b.file("x"), strings.Replace(plist("x", run(), nil, ""), "<key>Label</key>", "<key>Other</key>", 1), 0o644)
		b.leftAlone(t, b.one(t), "no label", "it has Other"+noWrite)
	})
	// install finds the file to load by <label>.plist, else by the label's text.
	t.Run("label written another way", func(t *testing.T) {
		b := newBox(t, "darwin")
		write(t, b.file("x"), strings.Replace(plist("lbl", run(), nil, ""), "<string>lbl</string>", "<!-- c --><string>lbl</string>", 1), 0o644)
		b.leftAlone(t, b.one(t), "started again")
	})
	// launchd holds one job for a label, so a stop of one stops the other.
	t.Run("two files with one label", func(t *testing.T) {
		b := newBox(t, "darwin")
		config(t, filepath.Join(b.configDir(), "config.json"), map[string]any{"server": "https://cfg.example"})
		write(t, b.file("a"), plist("lbl", []string{"/opt/bin/rig-relay", "run", "--repo", "/src/a"}, nil, ""), 0o644)
		write(t, b.file("lbl"), plist("lbl", run(), nil, ""), 0o644)
		got := b.find(t, nil)
		if len(got) != 2 {
			t.Fatalf("%+v", got)
		}
		for i, want := range [][]Pair{pairs("/src/a", "https://cfg.example"), pairs("/src/app", "https://hq.example")} {
			b.leftAlone(t, got[i], "another service file has its label")
			if !slices.Equal(got[i].Pairs, want) || got[i].Partial {
				t.Errorf("pairs %q partial %v", got[i].Pairs, got[i].Partial)
			}
		}
	})
	for name, other := range map[string]string{
		"another program":               plist("lbl", []string{"/bin/true"}, nil, ""),
		"arguments that are not a list": "<plist><dict><key>Label</key><string>lbl</string><key>ProgramArguments</key><true/></dict></plist>",
	} {
		t.Run("a label shared with "+name, func(t *testing.T) {
			b := newBox(t, "darwin")
			write(t, b.file("a"), other, 0o644)
			write(t, b.file("b"), plist("lbl", run(), nil, ""), 0o644)
			b.leftAlone(t, b.one(t), "another service file has its label")
		})
	}
	// Neither a label that is not there nor another one is shared.
	t.Run("labels of their own", func(t *testing.T) {
		b := newBox(t, "darwin")
		write(t, b.file("a"), "<plist><dict/></plist>", 0o644)
		write(t, b.file("b"), "<plist><dict/></plist>", 0o644)
		write(t, b.file("c"), strings.Replace(plist("c", run(), nil, ""), "<key>Label</key>", "<key>Other</key>", 1), 0o644)
		write(t, b.file("d"), plist("d", run(), nil, ""), 0o644)
		got := b.find(t, nil)
		if len(got) != 2 || !got[1].Understood() {
			t.Fatalf("%+v", got)
		}
		b.leftAlone(t, got[0], "no label", "it has Other"+noWrite)
	})
	t.Run("template", func(t *testing.T) {
		b := newBox(t, "linux")
		b.put(t, svc{name: "x@", argv: run()})
		b.leftAlone(t, b.one(t), "template or instance unit")
	})
}

// A server that only the config file names is given although run would refuse
// the settings.
func TestOldServiceNotUnderstoodStillNamesItsServer(t *testing.T) {
	for _, goos := range platforms {
		b := newBox(t, goos)
		cfg := filepath.Join(b.home, "c.json")
		config(t, cfg, map[string]any{"server": "https://cfg.example"})
		b.put(t, svc{name: "x", argv: []string{"/opt/bin/rig-relay", "run", "--repo", "/src/app", "--config", cfg, "--interval", "soon"}})
		s := b.one(t)
		b.leftAlone(t, s, "settings cannot be read")
		if s.Server != "https://cfg.example" {
			t.Errorf("%s: server %q", goos, s.Server)
		}
	}
}

// A clone whose id cannot be read is a reason of its own.
func TestOldServiceNotUnderstoodByItsCloneID(t *testing.T) {
	for _, goos := range platforms {
		t.Run(goos, func(t *testing.T) {
			b := newBox(t, goos)
			cfg := filepath.Join(b.home, "c.json")
			repo := filepath.Join(b.home, "src")
			gitRepo(t, repo)
			id := filepath.Join(repo, ".git", "rig-relay", "clone-id")
			if err := os.Remove(id); err != nil {
				t.Fatal(err)
			}
			config(t, cfg, map[string]any{"server": "https://cfg.example", "clones": map[string]any{"c-x": map[string]any{"remote": "fork"}}})
			b.put(t, svc{name: "x", argv: []string{"/opt/bin/rig-relay", "run", "--repo", repo, "--config", cfg}})
			// A clone with no id yet has no saved remote.
			if s := b.one(t); !s.Understood() || s.Remote != "origin" {
				t.Errorf("%+v", s)
			}
			if err := os.Mkdir(id, 0o700); err != nil {
				t.Fatal(err)
			}
			b.leftAlone(t, b.one(t), "saved remote cannot be read")
		})
	}
}

// Two spellings of one store are one store, and the file of a keychain service
// means nothing.
func TestOldServiceLoginStoreSpellings(t *testing.T) {
	for _, goos := range platforms {
		t.Run(goos, func(t *testing.T) {
			b := newBox(t, goos)
			one := filepath.Join(b.home, "one.json")
			write(t, one, "{}", 0o600)
			link := filepath.Join(b.home, "link.json")
			if err := os.Symlink(one, link); err != nil {
				t.Fatal(err)
			}
			b.put(t, svc{name: "a", argv: run("--store", "file", "--store-file", one)})
			got := b.find(t, map[string]machine.Store{"https://hq.example": {Kind: "file", File: link}})
			if !got[0].Understood() {
				t.Errorf("%v", got[0].Problems)
			}
			b.put(t, svc{name: "a", argv: run("--store-file", one)})
			b.put(t, svc{name: "b", argv: run("--store-file", filepath.Join(b.home, "two.json"))})
			for _, s := range b.find(t, nil) {
				if !s.Understood() || s.Store != (machine.Store{Kind: "keychain"}) {
					t.Errorf("%+v", s)
				}
			}
		})
	}
}

// run follows links to its config file.
func TestOldServiceConfigBehindALink(t *testing.T) {
	for _, goos := range platforms {
		b := newBox(t, goos)
		target, link := filepath.Join(b.home, "real.json"), filepath.Join(b.home, "c.json")
		config(t, target, map[string]any{})
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
		b.put(t, svc{name: "x", argv: run("--config", link)})
		if s := b.one(t); s.Config != target {
			t.Errorf("%s: %q", goos, s.Config)
		}
	}
}
