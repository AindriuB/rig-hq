package repos

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// scratch gives the test its own HOME and git config, with no temporary folders.
func scratch(t *testing.T) string {
	t.Helper()
	home, err := filepath.EvalSymlinks(t.TempDir())
	must(t, err)
	t.Setenv("HOME", home)
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
	for _, k := range []string{"GIT_AUTHOR", "GIT_COMMITTER"} {
		t.Setenv(k+"_NAME", "test")
		t.Setenv(k+"_EMAIL", "test@example.invalid")
	}
	for _, k := range []string{"GIT_DIR", "GIT_COMMON_DIR", "GIT_WORK_TREE"} {
		t.Setenv(k, "") // restored after the test
		must(t, os.Unsetenv(k))
	}
	was := TempRoots
	TempRoots = nil
	t.Cleanup(func() { TempRoots = was })
	return home
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// run runs git or rig, only under a scratch HOME.
func run(t *testing.T, name string, args ...string) string {
	t.Helper()
	if home := os.Getenv("HOME"); !strings.Contains(home, "TestRepos") {
		t.Fatalf("HOME is not the scratch one: %s", home)
	}
	out, err := exec.Command(name, args...).CombinedOutput()
	if err != nil {
		t.Fatalf("%s %q: %v\n%s", name, args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func initRepo(t *testing.T, dir string, flags ...string) string {
	t.Helper()
	run(t, "git", append(append([]string{"init", "-q"}, flags...), dir)...)
	return dir
}

func content(t *testing.T, v int, commonDir string) string {
	t.Helper()
	b, err := json.Marshal(struct {
		V         int    `json:"v"`
		CommonDir string `json:"commonDir"`
	}{v, commonDir})
	must(t, err)
	return string(b) + "\n"
}

func put(t *testing.T, path, data string) string {
	t.Helper()
	must(t, os.MkdirAll(filepath.Dir(path), 0o700))
	must(t, os.WriteFile(path, []byte(data), 0o600))
	return path
}

func commonDirs(repos []Repo) (out []string) {
	for _, r := range repos {
		out = append(out, r.CommonDir)
	}
	return out
}

// AC1
func TestReposListFollowsTheFileTable(t *testing.T) {
	home := scratch(t)
	good := filepath.Join(initRepo(t, filepath.Join(home, "good")), ".git")
	gone := filepath.Join(home, "unmounted", ".git")
	newer := filepath.Join(initRepo(t, filepath.Join(home, "newer")), ".git")
	dir := filepath.Join(home, "files")
	now := time.Now()
	old := now.Add(-61 * time.Second)
	file := func(name, data string) string {
		p := put(t, filepath.Join(dir, name), data)
		must(t, os.Chtimes(p, old, old))
		return p
	}
	ignored := []string{
		file(".tmp123", ""),
		file("notes", "junk"),
		file("0123456789abcde", ""),
		file("0123456789abcdeg", ""),
	}
	valid := file(fileName(good), content(t, 1, good))
	young := put(t, filepath.Join(dir, "1111111111111111"), "")
	must(t, os.Chtimes(young, now.Add(-time.Minute), now.Add(-time.Minute)))
	empty := file("2222222222222222", "")
	broken := file("3333333333333333", `{"v":1,`)
	kept := []string{
		file("4444444444444444", content(t, 2, good)),
		file("5555555555555555", content(t, 1, good)),
		file(fileName(gone), content(t, 1, gone)),
		file("6666666666666666", `["not an object"]`),
		file(fileName(newer), content(t, 2, newer)), // only its version is wrong
	}
	folder := filepath.Join(dir, "7777777777777777")
	must(t, os.Mkdir(folder, 0o700))
	must(t, os.Chtimes(folder, old, old))
	kept = append(kept, folder)

	got, err := List(dir, now)
	must(t, err)

	if want := []string{good}; !slices.Equal(commonDirs(got.Repos), want) {
		t.Errorf("repos: %v", got.Repos)
	}
	slices.Sort(got.Deleted)
	if want := []string{empty, broken}; !slices.Equal(got.Deleted, want) {
		t.Errorf("deleted: %v", got.Deleted)
	}
	var reported []string
	for _, p := range got.Kept {
		reported = append(reported, p.File)
	}
	slices.Sort(reported)
	slices.Sort(kept)
	if !slices.Equal(reported, kept) {
		t.Errorf("reported: %v", got.Kept)
	}
	for _, p := range append(append(ignored, valid, young), kept...) {
		if _, err := os.Lstat(p); err != nil {
			t.Errorf("removed: %v", err)
		}
	}
	for _, p := range got.Deleted {
		if _, err := os.Lstat(p); err == nil {
			t.Errorf("still there: %s", p)
		}
	}
}

func TestReposListWithNoFolderIsEmpty(t *testing.T) {
	got, err := List(filepath.Join(t.TempDir(), "none"), time.Now())
	if err != nil || len(got.Repos)+len(got.Deleted)+len(got.Kept) != 0 {
		t.Fatalf("%+v %v", got, err)
	}
}

// AC2. The installed rig may be older than 1.6.0 (CI has 1.2.0) and write no
// repo file: the test then writes it as rig's internal/repos does.
func TestReposFileWrittenByRigIsReadAndMadeAgain(t *testing.T) {
	home := scratch(t)
	repo := initRepo(t, filepath.Join(home, "r"))
	common := filepath.Join(repo, ".git")
	dir := filepath.Join(home, ".rig", "repos")
	file := filepath.Join(dir, fileName(common))
	write := func(slug string) {
		run(t, "rig", "task", "new", "--slug", slug, "--title", "T", "--repo", repo)
		if _, err := os.Lstat(file); os.IsNotExist(err) {
			if os.Getenv("RIGHQ_REQUIRE_REGISTRATION") == "1" {
				t.Fatal("rig failed to register the repository")
			}
			t.Log("this rig writes no repo file; writing it as rig 1.6.0 does")
			put(t, file, content(t, 1, common))
		}
	}
	write("one")
	got, err := List(dir, time.Now())
	must(t, err)
	if !slices.Equal(commonDirs(got.Repos), []string{common}) || len(got.Kept) != 0 {
		t.Fatalf("%+v", got)
	}

	must(t, os.WriteFile(file, nil, 0o600))
	got, err = List(dir, time.Now().Add(2*time.Minute))
	must(t, err)
	if !slices.Equal(got.Deleted, []string{file}) {
		t.Fatalf("%+v", got)
	}
	write("two")
	got, err = List(dir, time.Now())
	must(t, err)
	if !slices.Equal(commonDirs(got.Repos), []string{common}) {
		t.Fatalf("%+v", got)
	}
}

// AC3
func TestReposTwoFilesForOneDirectoryAreOneRepo(t *testing.T) {
	home := scratch(t)
	common := filepath.Join(initRepo(t, filepath.Join(home, "r")), ".git")
	link := filepath.Join(home, "link")
	must(t, os.Symlink(filepath.Join(home, "r"), link))
	dir := filepath.Join(home, "files")
	for _, c := range []string{common, filepath.Join(link, ".git")} {
		put(t, filepath.Join(dir, fileName(c)), content(t, 1, c))
	}
	got, err := List(dir, time.Now())
	must(t, err)
	if len(got.Repos) != 1 || len(got.Kept) != 0 {
		t.Fatalf("%+v", got)
	}
}

// AC4
func TestReposUnderTheTemporaryFolderAreMarked(t *testing.T) {
	if !slices.Contains(TempRoots, os.TempDir()) || !slices.Contains(TempRoots, "/tmp") {
		t.Fatalf("TempRoots: %v", TempRoots)
	}
	home := scratch(t)
	tmp := filepath.Join(home, "tmp")
	inside := filepath.Join(initRepo(t, filepath.Join(tmp, "in")), ".git")
	outside := filepath.Join(initRepo(t, filepath.Join(home, "tmpnot")), ".git")
	toInside := filepath.Join(home, "to-inside")
	must(t, os.Symlink(filepath.Join(tmp, "in"), toInside))
	rootLink := filepath.Join(home, "root-link")
	must(t, os.Symlink(tmp, rootLink))

	for name, c := range map[string]struct {
		root, common string
		want         bool
	}{
		"inside":                {tmp, inside, true},
		"outside":               {tmp, outside, false},
		"reached by a symlink":  {tmp, filepath.Join(toInside, ".git"), true},
		"the root is a symlink": {rootLink, inside, true},
	} {
		TempRoots = []string{c.root}
		dir := filepath.Join(t.TempDir(), "files")
		put(t, filepath.Join(dir, fileName(c.common)), content(t, 1, c.common))
		got, err := List(dir, time.Now())
		must(t, err)
		if len(got.Repos) != 1 || got.Repos[0].Temporary != c.want {
			t.Errorf("%s: %+v", name, got)
		}
	}
}

func BenchmarkRegistryListing(b *testing.B) {
	root := b.TempDir()
	reg := filepath.Join(root, "registry")
	if err := os.Mkdir(reg, 0700); err != nil {
		b.Fatal(err)
	}
	for i := 1; i <= 200; i++ {
		dir := filepath.Join(root, fmt.Sprintf("project%d", i), ".git")
		if err := os.MkdirAll(dir, 0700); err != nil {
			b.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "HEAD"), nil, 0600); err != nil {
			b.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(reg, fileName(dir)), []byte(fmt.Sprintf(`{"v":1,"commonDir":%q}`, dir)), 0600); err != nil {
			b.Fatal(err)
		}
		if i == 12 || i == 50 || i == 200 {
			b.Run(fmt.Sprint(i), func(b *testing.B) {
				for b.Loop() {
					l, err := List(reg, time.Now())
					if err != nil || len(l.Repos) != i {
						b.Fatal(err, len(l.Repos))
					}
				}
			})
		}
	}
}
