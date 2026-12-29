package repos

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func commit(t *testing.T, repo string) {
	t.Helper()
	run(t, "git", "-C", repo, "commit", "-q", "--allow-empty", "-m", "c")
}

// AC5
func TestReposPathForRig(t *testing.T) {
	home := scratch(t)
	at := func(p string) string { return filepath.Join(home, p) }
	main := initRepo(t, at("main"))
	commit(t, main)
	run(t, "git", "-C", main, "worktree", "add", "-q", at("linked"))
	other := initRepo(t, at("other"))
	bare := initRepo(t, at("bare.git"), "--bare")
	sub := at("super/sub")
	initRepo(t, at("super"))
	run(t, "git", "-C", at("super"), "-c", "protocol.file.allow=always", "submodule", "--quiet", "add", main, "sub")
	separate := at("separate.git")
	initRepo(t, at("split"), "--separate-git-dir="+separate)
	// git's own variables must not redirect the runs.
	t.Setenv("GIT_DIR", filepath.Join(other, ".git"))

	common := filepath.Join(main, ".git")
	for name, c := range map[string]struct{ common, old, want string }{
		"the old path":                  {common, at("linked"), at("linked")},
		"no old path":                   {common, "", main},
		"the old path is gone":          {common, at("gone"), main},
		"the old path is another repo":  {common, other, main},
		"a bare repo":                   {bare, "", bare},
		"a bare repo, another old path": {bare, other, bare},
		"a submodule":                   {at("super/.git/modules/sub"), "", sub},
		"no main worktree to be found":  {separate, "", separate},
	} {
		got, err := PathFor(context.Background(), c.common, c.old)
		if err != nil || got != c.want {
			t.Errorf("%s: %q %v, want %q", name, got, err, c.want)
		}
	}
	if got, err := PathFor(context.Background(), at("nothing"), ""); err == nil {
		t.Errorf("no git directory: %q", got)
	}
}

// fakeGit puts a script named git first on PATH; $real in it is the real git.
func fakeGit(t *testing.T, body string) {
	t.Helper()
	real, err := exec.LookPath("git")
	must(t, err)
	bin := t.TempDir()
	must(t, os.WriteFile(filepath.Join(bin, "git"), []byte("#!/bin/sh\nreal='"+real+"'\n"+body+"\n"), 0o755))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// git before 2.36 has no "worktree list -z"; rig supports git 2.31.
func TestReposPathForRigOnOldGit(t *testing.T) {
	home := scratch(t)
	main := initRepo(t, filepath.Join(home, "main"))
	bare := initRepo(t, filepath.Join(home, "bare.git"), "--bare")
	fakeGit(t, `for a; do [ "$a" = -z ] && { echo "unknown switch z" >&2; exit 129; }; done
exec "$real" "$@"`)
	for common, want := range map[string]string{filepath.Join(main, ".git"): main, bare: bare} {
		got, err := PathFor(context.Background(), common, "")
		if err != nil || got != want {
			t.Errorf("%q %v, want %q", got, err, want)
		}
	}
}

// A git that exits 0 has not failed because a child of it holds the output.
func TestReposGitThatLeavesAChildSucceeds(t *testing.T) {
	home := scratch(t)
	main := initRepo(t, filepath.Join(home, "main"))
	fakeGit(t, `"$real" "$@" || exit
sleep 3 &`)
	got, err := PathFor(context.Background(), filepath.Join(main, ".git"), "")
	if err != nil || got != main {
		t.Fatalf("%q %v, want %q", got, err, main)
	}
}

// hungGit puts a git that never ends first on PATH.
func hungGit(t *testing.T, body string) {
	t.Helper()
	fakeGit(t, body)
	was := gitTimeout
	gitTimeout = 200 * time.Millisecond
	t.Cleanup(func() { gitTimeout = was })
}

// AC8
func TestReposHungGitIsStopped(t *testing.T) {
	if gitTimeout != 10*time.Second {
		t.Fatalf("limit %s", gitTimeout)
	}
	for name, body := range map[string]string{
		"silent":                   "exec sleep 8",
		"a child holds the output": "sleep 8\ntrue",
	} {
		t.Run(name, func(t *testing.T) {
			hungGit(t, body)
			start := time.Now()
			_, err := PathFor(context.Background(), t.TempDir(), "")
			if err == nil || time.Since(start) > 5*time.Second {
				t.Fatalf("err=%v after %v", err, time.Since(start))
			}
		})
	}
}
