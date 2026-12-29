package migrate

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/AindriuB/rig-hq/internal/relay/install"
	"github.com/AindriuB/rig-hq/internal/relay/machine"
	"github.com/AindriuB/rig-hq/internal/relay/relayconf"
	"github.com/AindriuB/rig-hq/internal/relay/state"
)

var platforms = []string{"darwin", "linux"}

// box is a scratch HOME and XDG_CONFIG_HOME with a fake systemctl on PATH. No
// test calls the real launchd platform: its launchctl cannot be replaced here.
type box struct {
	goos, home, xdg, log string
	env                  install.Env
}

func newBox(t *testing.T, goos string) box {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	b := box{goos: goos, home: filepath.Join(root, "home"), xdg: filepath.Join(root, "xdg"), log: filepath.Join(root, "calls.log")}
	bin := filepath.Join(root, "bin")
	script := fmt.Sprintf("#!/bin/sh\necho \"$*\" >> %q\nexit 0\n", b.log)
	write(t, filepath.Join(bin, "systemctl"), script, 0o755)
	write(t, filepath.Join(bin, "launchctl"), script, 0o755)
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	t.Setenv("HOME", b.home)
	t.Setenv("XDG_CONFIG_HOME", b.xdg)
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_CONFIG_SYSTEM", "/dev/null")
	// Tests name a relay here; whatever is on this machine is never opened.
	old := readHead
	readHead = func(p string) ([]byte, error) {
		if p == "/opt/bin/rig-relay" {
			return []byte("\x7fE"), nil
		}
		return old(p)
	}
	t.Cleanup(func() { readHead = old })
	b.env = install.Env{
		Getenv: func(k string) string {
			return map[string]string{"HOME": b.home, "XDG_CONFIG_HOME": b.xdg, "USER": "u"}[k]
		},
		Stdout: io.Discard, Stderr: io.Discard,
	}
	return b
}

func (b box) dir() string {
	if b.goos == "darwin" {
		return filepath.Join(b.home, "Library", "LaunchAgents")
	}
	return filepath.Join(b.xdg, "systemd", "user")
}

// configDir is where `rig-relay run` of this platform looks by default.
func (b box) configDir() string {
	if b.goos == "darwin" {
		return filepath.Join(b.home, "Library", "Application Support", "rig-relay")
	}
	return filepath.Join(b.xdg, "rig-relay")
}

func write(t *testing.T, path, data string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

func read(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

var esc = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace

func plist(label string, argv []string, env map[string]string, extra string) string {
	var s strings.Builder
	s.WriteString(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
`)
	fmt.Fprintf(&s, "\t<key>Label</key>\n\t<string>%s</string>\n\t<key>ProgramArguments</key>\n\t<array>\n", esc(label))
	for _, a := range argv {
		fmt.Fprintf(&s, "\t\t<string>%s</string>\n", esc(a))
	}
	s.WriteString("\t</array>\n\t<key>RunAtLoad</key>\n\t<true/>\n")
	s.WriteString("\t<key>EnvironmentVariables</key>\n\t<dict>\n\t\t<key>PATH</key>\n\t\t<string>/usr/bin:/bin</string>\n")
	for k, v := range env {
		fmt.Fprintf(&s, "\t\t<key>%s</key>\n\t\t<string>%s</string>\n", esc(k), esc(v))
	}
	s.WriteString("\t</dict>\n" + extra + "</dict>\n</plist>\n")
	return s.String()
}

func unit(argv []string, env map[string]string, extra string) string {
	q := func(v string) string {
		return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`, `%`, `%%`, `$`, `$$`).Replace(v) + `"`
	}
	var words []string
	for _, a := range argv {
		words = append(words, q(a))
	}
	s := "[Unit]\nDescription=x\n\n[Service]\nExecStart=" + strings.Join(words, " ") + "\n"
	for k, v := range env {
		s += `Environment="` + k + "=" + v + "\"\n"
	}
	return s + extra + "\n[Install]\nWantedBy=default.target\n"
}

// svc describes one hand-written service file.
type svc struct {
	name  string // file name without extension
	argv  []string
	env   map[string]string
	extra string
}

func (b box) file(name string) string {
	if b.goos == "darwin" {
		return filepath.Join(b.dir(), name+".plist")
	}
	return filepath.Join(b.dir(), name+".service")
}

// put writes s and returns its file. On darwin the label is the file name.
func (b box) put(t *testing.T, s svc) string {
	t.Helper()
	text := unit(s.argv, s.env, s.extra)
	if b.goos == "darwin" {
		text = plist(s.name, s.argv, s.env, s.extra)
	}
	write(t, b.file(s.name), text, 0o644)
	return b.file(s.name)
}

// run is a command line that is understood when nothing is added to it.
func run(extra ...string) []string {
	return append([]string{"/opt/bin/rig-relay", "run", "--repo", "/src/app", "--server", "https://hq.example"}, extra...)
}

func (b box) find(t *testing.T, chosen map[string]machine.Store) []Service {
	t.Helper()
	got, err := Find(context.Background(), b.goos, b.env, chosen)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func (b box) one(t *testing.T) Service {
	t.Helper()
	got := b.find(t, nil)
	if len(got) != 1 {
		t.Fatalf("found %d services: %+v", len(got), got)
	}
	return got[0]
}

func TestOldServiceFoundByItsCommand(t *testing.T) {
	for _, goos := range platforms {
		t.Run(goos, func(t *testing.T) {
			b := newBox(t, goos)
			want := map[string]string{} // file to repo
			for i := range 12 {
				repo := fmt.Sprintf("/src/repo%d", i)
				spec := install.Spec{Repo: repo, RigRelay: "/opt/bin/rig-relay", Rig: "/opt/bin/rig", Server: "https://hq.example", Path: "/usr/bin"}
				name := "rig-relay-" + install.ID(repo)
				if goos == "darwin" {
					name = "io.github.aindriub.rig-relay." + install.ID(repo)
					b.put(t, svc{name: name, argv: append([]string{spec.RigRelay}, install.Args(spec)...)})
				} else {
					p, err := install.For("linux")
					if err != nil {
						t.Fatal(err)
					}
					if err := p.Install(context.Background(), spec, b.env); err != nil {
						t.Fatal(err)
					}
				}
				want[b.file(name)] = repo
			}
			want[b.put(t, svc{name: "com.me.sender", argv: run()})] = "/src/app"
			want[b.put(t, svc{name: "second", argv: []string{"/opt/bin/rig-relay", "run", "--repo=/src/two", "-server", "https://other.example"}})] = "/src/two"

			b.put(t, svc{name: "backup", argv: []string{"/usr/bin/rsync", "run", "--repo", "/src/app"}})
			b.put(t, svc{name: "tail", argv: []string{"/usr/bin/tail", "-f", "/var/log/rig-relay/x.log"}})
			b.put(t, svc{name: "io.github.aindriub.rig-relay.machine", argv: []string{"/opt/bin/rig-relay", "serve", "--rig", "/opt/bin/rig"}})
			write(t, filepath.Join(b.dir(), "notes.txt"), "rig-relay run", 0o644)

			got := map[string]string{}
			for _, s := range b.find(t, nil) {
				if !s.Understood() {
					t.Errorf("%s: %v", s.File, s.Problems)
				}
				got[s.File] = s.Repo
				wantName := strings.TrimSuffix(filepath.Base(s.File), ".plist")
				if s.Name != wantName {
					t.Errorf("name %q, want %q", s.Name, wantName)
				}
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("got %v\nwant %v", got, want)
			}
		})
	}
}

func TestOldServiceFoundWhenTheProgramKeyNamesIt(t *testing.T) {
	b := newBox(t, "darwin")
	text := plist("x", []string{"relay", "run", "--repo", "/src/app", "--server", "https://hq.example"}, nil,
		"\t<key>Program</key>\n\t<string>/opt/bin/rig-relay</string>\n")
	write(t, b.file("x"), text, 0o644)
	if s := b.one(t); !s.Understood() || s.Repo != "/src/app" {
		t.Errorf("%+v", s)
	}
}

func TestOldServiceValuesFromItsFlags(t *testing.T) {
	for _, goos := range platforms {
		t.Run(goos, func(t *testing.T) {
			b := newBox(t, goos)
			store := filepath.Join(b.home, "creds.json")
			b.put(t, svc{name: "x", argv: []string{"/opt/bin/rig-relay", "run", "--repo", "/src/app/", "--server", "HTTPS://HQ.example/",
				"--store", "file", "--store-file", store, "--credential", "svc:c-1@https://hq.example", "--remote", "up",
				"--environment", "laptop", "--review-heads", "--workflow-checks", "--rig", "/opt/bin/rig", "--config", filepath.Join(b.home, "c.json")}})
			want := Service{
				File: b.file("x"), Name: "x", Repo: "/src/app", Server: "https://hq.example",
				Store: machine.Store{Kind: "file", File: store}, Account: "svc:c-1@https://hq.example", Remote: "up",
				Environment: "laptop", EnvironmentSource: "flag", Rig: "/opt/bin/rig", Config: filepath.Join(b.home, "c.json"),
				ReviewHeads: true, WorkflowChecks: true,
				Pairs: []Pair{{"/src/app", "https://hq.example"}},
			}
			if goos == "linux" {
				want.Name, want.installable = "x.service", true
			}
			if got := b.one(t); !reflect.DeepEqual(got, want) {
				t.Errorf("got  %+v\nwant %+v", got, want)
			}
		})
	}
}

func gitRepo(t *testing.T, dir string) (cloneID string) {
	t.Helper()
	if out, err := exec.Command("git", "init", "-q", dir).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, out)
	}
	common := filepath.Join(dir, ".git")
	d, err := state.Open(common, "https://cfg.example")
	if err != nil {
		t.Fatal(err)
	}
	id, err := d.CloneID()
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func config(t *testing.T, path string, v map[string]any) {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	write(t, path, string(data), 0o600)
}

func TestOldServiceValuesFromTheConfigItNames(t *testing.T) {
	restore := relayconf.ForceHostnameOnly()
	defer restore()
	for _, goos := range platforms {
		t.Run(goos, func(t *testing.T) {
			b := newBox(t, goos)
			repo := filepath.Join(b.home, "src")
			id := gitRepo(t, repo)
			cfg := filepath.Join(b.home, "my.json")
			store := filepath.Join(b.home, "s.json")
			config(t, cfg, map[string]any{"server": "https://cfg.example", "store": "file", "storeFile": store, "rig": "/cfg/rig",
				"environment": "from-config", "clones": map[string]any{id: map[string]any{"remote": "fork"}}})
			b.put(t, svc{name: "x", argv: []string{"/opt/bin/rig-relay", "run", "--repo", repo, "--config", cfg}})
			s := b.one(t)
			if !s.Understood() {
				t.Fatal(s.Problems)
			}
			got := []string{s.Server, s.Store.Kind, s.Store.File, s.Account, s.Remote, s.Environment, s.EnvironmentSource, s.Rig, s.Config}
			want := []string{"https://cfg.example", "file", store, "https://cfg.example", "fork", "from-config", "config", "/cfg/rig", cfg}
			if !slices.Equal(got, want) {
				t.Errorf("got  %v\nwant %v", got, want)
			}
		})
	}
}

// With no --config the service reads the default of its platform, and the
// default credential file is beside it.
func TestOldServiceValuesFromTheDefaultConfig(t *testing.T) {
	for _, goos := range platforms {
		t.Run(goos, func(t *testing.T) {
			b := newBox(t, goos)
			cfg := filepath.Join(b.configDir(), "config.json")
			config(t, cfg, map[string]any{"server": "https://cfg.example", "store": "file"})
			b.put(t, svc{name: "x", argv: []string{"/opt/bin/rig-relay", "run", "--repo", "/src/app"}})
			s := b.one(t)
			got := []string{s.Server, s.Store.File, s.Config, s.Rig, s.Remote}
			want := []string{"https://cfg.example", filepath.Join(b.configDir(), "credentials.json"), cfg, "rig", "origin"}
			if !s.Understood() || !slices.Equal(got, want) {
				t.Errorf("%v\ngot  %v\nwant %v", s.Problems, got, want)
			}
		})
	}
}

// A service's own HOME and XDG_CONFIG_HOME, and its working folder, decide
// which files it reads.
func TestOldServiceValuesFromItsOwnFoldersAndVariables(t *testing.T) {
	for _, goos := range platforms {
		t.Run(goos, func(t *testing.T) {
			b := newBox(t, goos)
			other := filepath.Join(b.home, "other")
			env := map[string]string{"HOME": other}
			dir := filepath.Join(other, "Library", "Application Support", "rig-relay")
			if goos == "linux" {
				env = map[string]string{"XDG_CONFIG_HOME": other}
				dir = filepath.Join(other, "rig-relay")
			}
			config(t, filepath.Join(dir, "config.json"), map[string]any{"server": "https://own.example"})
			b.put(t, svc{name: "x", argv: []string{"/opt/bin/rig-relay", "run", "--repo", "/src/app"}, env: env})
			if s := b.one(t); s.Server != "https://own.example" {
				t.Errorf("server %q, %v", s.Server, s.Problems)
			}

			extra := "\t<key>WorkingDirectory</key>\n\t<string>" + other + "</string>\n"
			if goos == "linux" {
				extra = "WorkingDirectory=-" + other + "\n"
			}
			config(t, filepath.Join(other, "rel.json"), map[string]any{"server": "https://rel.example"})
			b.put(t, svc{name: "x", argv: []string{"/opt/bin/rig-relay", "run", "--repo", "/src/app", "--config", "rel.json", "--store", "file", "--store-file", "c.json"}, extra: extra})
			if s := b.one(t); s.Server != "https://rel.example" || s.Store.File != filepath.Join(other, "c.json") {
				t.Errorf("server %q store %q, %v", s.Server, s.Store.File, s.Problems)
			}
		})
	}
}

func TestOldServiceOptionsNotKept(t *testing.T) {
	for _, goos := range platforms {
		t.Run(goos, func(t *testing.T) {
			b := newBox(t, goos)
			b.put(t, svc{name: "x", argv: run("--from-start", "--interval", "5s")})
			if got, want := b.one(t).NotKept, []string{"--from-start", "--interval"}; !slices.Equal(got, want) {
				t.Errorf("got %v want %v", got, want)
			}
			b.put(t, svc{name: "x", argv: run("--from-start=false", "--once=false")})
			if got := b.one(t).NotKept; len(got) != 0 {
				t.Errorf("got %v", got)
			}
			extras := []string{""}
			if goos == "darwin" {
				extras = []string{"\t<key>StartInterval</key>\n\t<integer>300</integer>\n",
					"\t<key>StartCalendarInterval</key>\n\t<dict><key>Minute</key><integer>1</integer></dict>\n"}
			}
			for _, extra := range extras {
				b.put(t, svc{name: "x", argv: run("--once"), extra: extra})
				if goos == "linux" {
					write(t, filepath.Join(b.dir(), "x.timer"), "[Timer]\nOnUnitActiveSec=60s\n", 0o644)
				}
				s := b.one(t)
				if want := []string{"--once", "timer mode"}; !slices.Equal(s.NotKept, want) || !s.Understood() {
					t.Errorf("got %v want %v (%v)", s.NotKept, want, s.Problems)
				}
			}
		})
	}
}

// A hand-made unit is read as systemd reads it.
func TestOldServiceReadsAHandMadeUnit(t *testing.T) {
	b := newBox(t, "linux")
	write(t, b.file("x"), `[Unit]
Description=mine

[Service]
# an old line \
Environment="RIGHQ_RELAY_SERVER=https://old.example"
Environment=
Environment=XDG_CONFIG_HOME=%h/cfg
ExecStart=/bin/false
ExecStart=
ExecStart=-/opt/bin/rig-relay run \
# a comment inside
  --repo "%h/a\sb\'c" \
  --environment x$$y --server https://hq.example --credential ";"
`, 0o644)
	s := b.one(t)
	if !s.Understood() {
		t.Fatal(s.Problems)
	}
	got := []string{s.Repo, s.Environment, s.Config, s.Account}
	want := []string{filepath.Join(b.home, "a b'c"), "x$y", filepath.Join(b.home, "cfg", "rig-relay", "config.json"), ";"}
	if !slices.Equal(got, want) {
		t.Errorf("got  %q\nwant %q", got, want)
	}

	// Another command before rig-relay is still several commands.
	write(t, b.file("x"), "[Service]\nType=oneshot\nExecStart=/bin/true\nExecStart=/opt/bin/rig-relay run --repo /src/app --server https://hq.example\n", 0o644)
	b.leftAlone(t, b.one(t), "several commands")
}

// A working folder that is not absolute, such as systemd's "~", leaves the
// platform's default.
func TestOldServiceRelativeWorkingFolder(t *testing.T) {
	for goos, c := range map[string]struct {
		extra string
		base  func(box) string
	}{
		"darwin": {"\t<key>WorkingDirectory</key>\n\t<string>rel</string>\n", func(box) string { return "/" }},
		"linux":  {"WorkingDirectory=~\n", func(b box) string { return b.home }},
	} {
		b := newBox(t, goos)
		b.put(t, svc{name: "x", argv: run("--store", "file", "--store-file", "c.json"), extra: c.extra})
		if s := b.one(t); s.Store.File != filepath.Join(c.base(b), "c.json") {
			t.Errorf("%s: %q %v", goos, s.Store.File, s.Problems)
		}
	}
}
