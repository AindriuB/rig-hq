package repos

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// AC6
func TestReposScanFindsReposWithRigRefs(t *testing.T) {
	for _, format := range []string{"files", "reftable"} {
		t.Run(format, func(t *testing.T) {
			home := scratch(t)
			root := filepath.Join(home, "code")
			// rig makes the refs once; the others fetch them.
			seed := initRepo(t, filepath.Join(home, "seed"), "--ref-format="+format)
			run(t, "rig", "task", "new", "--slug", "seed", "--title", "T", "--repo", seed)
			make := func(path string, rigRef bool, flags ...string) string {
				repo := initRepo(t, path, append(flags, "--ref-format="+format)...)
				if rigRef {
					run(t, "git", "-C", repo, "fetch", "-q", seed, "refs/rig/*:refs/rig/*")
				}
				return repo
			}
			normal := make(filepath.Join(root, "a", "normal"), true)
			// The main clone is outside the folder; only its worktree is below it.
			main := make(filepath.Join(home, "elsewhere"), true)
			commit(t, main)
			run(t, "git", "-C", main, "worktree", "add", "-q", filepath.Join(root, "linked"))
			bare := make(filepath.Join(root, "bare.git"), true, "--bare")
			nested := make(filepath.Join(normal, "vendor", "nested"), true)
			make(filepath.Join(root, "plain"), false)
			// Neither an empty .git nor a look-alike is its parent repository.
			must(t, os.MkdirAll(filepath.Join(normal, "broken", ".git"), 0o700))
			viaLink := filepath.Join(home, "to-code")
			must(t, os.Symlink(root, viaLink))

			want := []string{
				filepath.Join(normal, ".git"), filepath.Join(main, ".git"), bare, filepath.Join(nested, ".git"),
			}
			slices.Sort(want)
			dir := filepath.Join(home, "scanned")
			// A file that is there is not changed, even a broken one.
			there := put(t, filepath.Join(dir, fileName(filepath.Join(nested, ".git"))), "")

			got, err := Scan(context.Background(), viaLink, dir)
			if err == nil || !strings.Contains(err.Error(), "broken") {
				t.Errorf("the broken repository is not named: %v", err)
			}
			found := commonDirs(got)
			slices.Sort(found)
			if !slices.Equal(found, want) {
				t.Fatalf("found %v, want %v (%v)", found, want, err)
			}
			entries, err := os.ReadDir(dir)
			must(t, err)
			if len(entries) != len(want) {
				t.Errorf("files: %v", entries)
			}
			for _, c := range want {
				data, err := os.ReadFile(filepath.Join(dir, fileName(c)))
				must(t, err)
				w := content(t, 1, c)
				if filepath.Join(dir, fileName(c)) == there {
					w = ""
				}
				if string(data) != w {
					t.Errorf("%s: %q, want %q", c, data, w)
				}
			}
		})
	}
}

// A root that cannot be read is not a folder without repos.
func TestReposScanOfAnUnreadableRootIsAnError(t *testing.T) {
	home := scratch(t)
	locked := filepath.Join(home, "locked")
	must(t, os.Mkdir(locked, 0))
	t.Cleanup(func() { _ = os.Chmod(locked, 0o700) })
	file := put(t, filepath.Join(home, "file"), "")
	for _, root := range []string{locked, file} {
		if got, err := Scan(context.Background(), root, filepath.Join(home, "scanned")); err == nil {
			t.Errorf("%s: no error, found %v", root, got)
		}
	}
}

// AC6: the bytes and name are the ones the installed rig writes. A rig older
// than 1.6.0 writes none, and then only the cases above apply.
func TestReposScanWritesWhatRigWrites(t *testing.T) {
	home := scratch(t)
	repo := initRepo(t, filepath.Join(home, "r"))
	run(t, "rig", "task", "new", "--slug", "one", "--title", "T", "--repo", repo)
	rigs := filepath.Join(home, ".rig", "repos")
	ours := filepath.Join(home, "scanned")
	got, err := Scan(context.Background(), repo, ours)
	must(t, err)
	if len(got) != 1 {
		t.Fatalf("found %v", got)
	}
	name := fileName(got[0].CommonDir)
	a, err := os.ReadFile(filepath.Join(ours, name))
	must(t, err)
	info, err := os.Stat(filepath.Join(ours, name))
	must(t, err)
	if info.Mode().Perm() != 0o600 {
		t.Errorf("mode %v", info.Mode())
	}
	b, err := os.ReadFile(filepath.Join(rigs, name))
	if os.IsNotExist(err) {
		if list, _ := List(rigs, time.Now()); len(list.Repos) != 0 {
			t.Fatalf("rig named its file otherwise: %+v", list)
		}
		if os.Getenv("RIGHQ_REQUIRE_REGISTRATION") == "1" {
			t.Fatal("rig failed to register the repository")
		}
		t.Log("this rig writes no repo file")
		return
	}
	must(t, err)
	if string(a) != string(b) {
		t.Fatalf("%q, rig wrote %q", a, b)
	}
}
