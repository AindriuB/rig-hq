package source

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// separately is the read of task 144: git remote, then two get-url runs for
// each remote.
func separately(t *testing.T, path string) []Remote {
	t.Helper()
	out := func(args ...string) []string {
		b, err := exec.Command("git", append([]string{"-C", path}, args...)...).Output()
		if err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
		return strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
	}
	var remotes []Remote
	for _, name := range out("remote") {
		if name == "" {
			continue
		}
		m := Remote{Name: redactURL(name)}
		for _, u := range append(out("remote", "get-url", "--all", "--", name), out("remote", "get-url", "--push", "--all", "--", name)...) {
			switch key, ok := remoteKey(u); {
			case !ok:
				m.Unusable = true
			case !slices.Contains(m.Keys, key):
				m.Keys = append(m.Keys, key)
			}
		}
		remotes = append(remotes, m)
	}
	return remotes
}

func commonOf(t *testing.T, path string) string {
	t.Helper()
	c, err := Runner{Repo: path}.CommonDir(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// AC4
func TestGateQuietReadsAsTheSeparateRunsDid(t *testing.T) {
	const origin = "git@github.com:acme/app.git"
	set := func(args ...string) func(*testing.T, string) string {
		return func(t *testing.T, d string) string {
			git(t, d, "remote", "add", "origin", origin)
			git(t, d, args...)
			return d
		}
	}
	configs := func(lines ...[]string) func(*testing.T, string) string {
		return func(t *testing.T, d string) string {
			for _, l := range lines {
				git(t, d, append([]string{"config"}, l...)...)
			}
			return d
		}
	}
	cases := map[string]func(*testing.T, string) string{
		"one remote": set("config", "core.logAllRefUpdates", "true"),
		"insteadOf": configs(
			[]string{"url.https://github.com/.insteadOf", "gh:"},
			[]string{"remote.origin.url", "gh:acme/app"}),
		"pushInsteadOf": configs(
			[]string{"url.git@other.example:.pushInsteadOf", "gh:"},
			[]string{"url.https://github.com/.insteadOf", "gh:"},
			[]string{"remote.origin.url", "gh:acme/app"}),
		"pushurl":      set("config", "--add", "remote.origin.pushurl", "git@other.example:acme/push.git"),
		"two pushurls": configs([]string{"remote.origin.url", origin}, []string{"--add", "remote.origin.pushurl", "git@z.example:acme/z.git"}, []string{"--add", "remote.origin.pushurl", "git@a.example:acme/a.git"}),
		"several URLs": set("remote", "set-url", "--add", "origin", "git@other.example:acme/second.git"),
		"several URLs and a pushurl": configs(
			[]string{"--add", "remote.origin.url", origin},
			[]string{"--add", "remote.origin.url", "git@other.example:acme/second.git"},
			[]string{"remote.origin.pushurl", "git@other.example:acme/push.git"}),
		"a URL reset": configs(
			[]string{"--add", "remote.origin.url", "git@other.example:acme/dropped.git"},
			[]string{"--add", "remote.origin.url", ""},
			[]string{"--add", "remote.origin.url", origin}),
		"linked worktree": func(t *testing.T, d string) string {
			git(t, d, "remote", "add", "origin", origin)
			git(t, d, "-c", "user.name=t", "-c", "user.email=t@example.invalid", "commit", "-q", "--allow-empty", "-m", "a")
			wt := filepath.Join(t.TempDir(), "wt")
			git(t, d, "worktree", "add", "-q", wt)
			git(t, d, "config", "extensions.worktreeConfig", "true")
			git(t, wt, "config", "--worktree", "remote.mine.url", "git@other.example:acme/mine.git")
			return wt
		},
		"include file": func(t *testing.T, d string) string {
			write(t, filepath.Join(d, ".git", "inc"), "[remote \"inc\"]\n\turl = git@other.example:acme/inc.git\n", 0o600)
			git(t, d, "config", "include.path", "inc")
			return d
		},
		"a remote without a URL":               set("config", "remote.bare.fetch", "+refs/heads/*:refs/remotes/bare/*"),
		"a remote without a URL but a pushurl": set("config", "remote.p.pushurl", origin),
		// Alone, so that only its name can refuse the fast read.
		"a remote named like a URL":         set("config", "remote.https://user:secret@github.com/acme/named.url", "https://user:secret@github.com/acme/named"),
		"a remote named like a URL, no URL": set("config", "remote.git@github.com:acme/own.fetch", "x"),
		"a newline in a URL":                configs([]string{"remote.origin.url", "git@github.com:acme/a\ngit@github.com:acme/b"}),
		"a tab in a remote's name":          configs([]string{"remote.a\tb.url", origin}),
		"a local path":                      set("remote", "add", "disk", "/tmp/somewhere"),
		"a partial clone": configs(
			[]string{"remote.origin.url", origin},
			[]string{"remote.origin.promisor", "true"},
			[]string{"remote.origin.partialclonefilter", "blob:none"}),
		"no remote": func(t *testing.T, d string) string { return d },
		"a remotes file": func(t *testing.T, d string) string {
			must(t, os.MkdirAll(filepath.Join(d, ".git", "remotes"), 0o700))
			write(t, filepath.Join(d, ".git", "remotes", "old"), "URL: git@other.example:acme/one.git\nURL: git@other.example:acme/two.git\n", 0o600)
			return d
		},
	}
	for name, make := range cases {
		t.Run(name, func(t *testing.T) {
			d := newRepo(t)
			path := make(t, d)
			want := separately(t, path)
			r := Runner{Repo: path}
			got, err := r.Remotes(context.Background())
			if err != nil || !reflect.DeepEqual(got, want) {
				t.Errorf("Remotes: %+v %v, want %+v", got, err, want)
			}
			got, belongs, err := r.RemotesIn(context.Background(), commonOf(t, path))
			if err != nil || !belongs || !reflect.DeepEqual(got, want) {
				t.Errorf("RemotesIn: %+v %v %v, want %+v", got, belongs, err, want)
			}
		})
	}
}

// AC4: belongs is what git rev-parse --git-common-dir would say.
func TestGateQuietDoesNotTakeAnotherRepoForItsOwn(t *testing.T) {
	a, b := newRepo(t), t.TempDir()
	git(t, b, "init", "-q")
	ctx := context.Background()
	if _, belongs, _ := (Runner{Repo: b}).RemotesIn(ctx, commonOf(t, a)); belongs {
		t.Error("another repo belongs")
	}
	// Its config begins with the other one's.
	cfg := filepath.Join(b, ".git", "config")
	own, err := os.ReadFile(cfg)
	if err != nil {
		t.Fatal(err)
	}
	write(t, cfg, "[include]\n\tpath = "+filepath.Join(commonOf(t, a), "config")+"\n"+string(own), 0o600)
	if _, belongs, _ := (Runner{Repo: b}).RemotesIn(ctx, commonOf(t, a)); belongs {
		t.Error("a repo that includes the other's config belongs")
	}
}

// AC2: a clone, and a linked worktree with gh's setting, are two git runs, and
// no read is kept.
func TestGateQuietReadsOneRemoteInTwoRuns(t *testing.T) {
	d := newRepo(t)
	git(t, d, "remote", "add", "origin", "git@github.com:acme/app.git")
	git(t, d, "commit", "-q", "--allow-empty", "-m", "a")
	wt := filepath.Join(t.TempDir(), "wt")
	git(t, d, "worktree", "add", "-q", wt)
	git(t, d, "config", "remote.origin.gh-resolved", "base")
	common := commonOf(t, d)
	log := logGit(t)
	for _, path := range []string{d, wt} {
		write(t, log, "", 0o600)
		for range 2 {
			if remotes, belongs, err := (Runner{Repo: path}).RemotesIn(context.Background(), common); err != nil || !belongs || len(remotes) != 1 {
				t.Fatal(remotes, belongs, err)
			}
		}
		data, err := os.ReadFile(log)
		if err != nil {
			t.Fatal(err)
		}
		if n := strings.Count(string(data), "\n"); n != 4 {
			t.Errorf("%d git runs for two reads:\n%s", n, data)
		}
	}
}

// logGit puts a git before the real one that logs the arguments of each run.
func logGit(t *testing.T) (log string) {
	t.Helper()
	real, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	shim := t.TempDir()
	log = filepath.Join(shim, "log")
	write(t, filepath.Join(shim, "git"), "#!/bin/sh\necho \"$*\" >> '"+log+"'\nexec '"+real+"' \"$@\"\n", 0o700)
	t.Setenv("PATH", shim+string(os.PathListSeparator)+os.Getenv("PATH"))
	return log
}

// AC4: git remote -v would hide these behind the same answer, so the runs show
// that the separate ones decided. Each has one reason to be left to them.
func TestGateQuietLeavesTheRestToTheSeparateRuns(t *testing.T) {
	for name, args := range map[string][]string{
		"a URL rewrite that matches nothing": {"config", "url.https://example.invalid/.insteadOf", "unused:"},
		"a remote key without a name":        {"config", "remote.pushDefault", "origin"},
		"another remote setting":             {"config", "remote.origin.tagOpt", "--no-tags"},
	} {
		t.Run(name, func(t *testing.T) {
			d := newRepo(t)
			git(t, d, "remote", "add", "origin", "git@github.com:acme/app.git")
			git(t, d, args...)
			common := commonOf(t, d)
			log := logGit(t)
			if _, belongs, err := (Runner{Repo: d}).RemotesIn(context.Background(), common); err != nil || !belongs {
				t.Fatal(belongs, err)
			}
			data, err := os.ReadFile(log)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(data), "remote get-url") {
				t.Errorf("the fast read decided:\n%s", data)
			}
		})
	}
}

func write(t *testing.T, path, data string, mode os.FileMode) {
	t.Helper()
	must(t, os.WriteFile(path, []byte(data), mode))
}
