package repos

import (
	"context"
	"os"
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

// hungGit puts a git that never ends alone first on PATH.
func hungGit(t *testing.T, body string) {
	t.Helper()
	bin := t.TempDir()
	must(t, os.WriteFile(filepath.Join(bin, "git"), []byte("#!/bin/sh\n"+body+"\n"), 0o755))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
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
