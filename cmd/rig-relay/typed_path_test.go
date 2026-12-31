package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/AindriuB/rig-hq/internal/relay/install"
	"github.com/AindriuB/rig-hq/internal/relay/machine"
)

// linkX makes root/x a link to root/other/place, so that root/x/.. is root/other.
func linkX(t *testing.T, root string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(root, "other", "place"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join("other", "place"), filepath.Join(root, "x")); err != nil {
		t.Fatal(err)
	}
}

// unresolved are paths under root that no system resolves.
func unresolved(t *testing.T, root string) []string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(root, "file"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("loop", filepath.Join(root, "loop")); err != nil {
		t.Fatal(err)
	}
	return []string{root + "/gone/../D", root + "/file/../D", root + "/loop/../D"} // Join would clean them
}

// typedEnv has D, a live repo under root, on, with login d-id.
type typedEnv struct {
	*leftover
	root, d, account string
}

func newTyped(t *testing.T) *typedEnv {
	t.Helper()
	l := newLeftover(t)
	root := l.real(t.TempDir())
	linkX(t, root)
	d := l.newRepo(filepath.Join(root, "D"), "D")
	account := l.entry(l.a, "c-d", "d-id")
	l.record(filepath.Join(d, ".git"), d, l.a, account)
	return &typedEnv{leftover: l, root: root, d: d, account: account}
}

// uninstallAt runs uninstall --repo with path as typed.
func (e *typedEnv) uninstallAt(path string) (int, string) {
	e.t.Helper()
	code, out, errOut := e.run("", append([]string{"uninstall", "--repo", path}, e.bareFlags("--server")...)...)
	return code, out + errOut
}

func (e *typedEnv) recordsAt(path string) []machine.Repo {
	e.t.Helper()
	return slices.DeleteFunc(e.machineFile().Repos, func(r machine.Repo) bool { return r.Path != path })
}

// wantRun uninstalls path and compares the exit code and the DELETEs. D keeps
// its login and its record whatever was typed.
func (e *typedEnv) wantRun(path string, exit int, revokes ...string) string {
	e.t.Helper()
	before := e.recordsAt(e.d)
	n := e.revokes()
	code, all := e.uninstallAt(path)
	got := slices.DeleteFunc(e.revokes(), func(r string) bool { return slices.Contains(n, r) })
	if code != exit || !slices.Equal(got, revokes) {
		e.t.Errorf("exit %d, want %d; revokes %q, want %q: %s", code, exit, got, revokes, all)
	}
	if now := e.recordsAt(e.d); !e.hasK(e.account) || !slices.Equal(now, before) {
		e.t.Errorf("login of D kept %t, records %+v: %s", e.hasK(e.account), now, all)
	}
	return all
}

// other is root/other/D, on, with login o-id.
func (e *typedEnv) other() string {
	e.t.Helper()
	o := e.newRepo(filepath.Join(e.root, "other", "D"), "Other")
	e.record(filepath.Join(o, ".git"), o, e.a, e.entry(e.a, "c-o", "o-id"))
	return o
}

func TestMachineCmdTypedPathDotDot(t *testing.T) { // AC1, rows 1 to 4
	for name, c := range map[string]struct {
		there, gone, relative bool
	}{
		"row 1, there":               {there: true},
		"row 2, gone":                {there: true, gone: true},
		"row 3, nothing":             {},
		"row 4, from the folder x":   {there: true, relative: true},
		"row 4, x and nothing there": {relative: true},
	} {
		t.Run(name, func(t *testing.T) {
			e := newTyped(t)
			o := filepath.Join(e.root, "other", "D")
			var want []string
			if c.there {
				e.other()
				want = []string{"A o-id svc-o-id"}
			}
			if c.gone {
				if err := os.RemoveAll(o); err != nil {
					t.Fatal(err)
				}
			}
			typed := e.root + "/x/../D"
			if c.relative {
				t.Chdir(filepath.Join(e.root, "x"))
				typed = "../D"
			}
			all := e.wantRun(typed, 0, want...)
			if c.there {
				contain(t, all, "turned off: "+o+"\n")
				e.wantOff(filepath.Join(o, ".git"))
			} else {
				contain(t, all, "no install found at "+o+"\n")
			}
		})
	}
}

func TestMachineCmdTypedPathThatCannotBeResolved(t *testing.T) { // AC1, row 5
	e := newTyped(t)
	for _, typed := range unresolved(t, e.root) {
		all := e.wantRun(typed, 1)
		contain(t, all, typed, "cannot be resolved", "nothing was changed")
	}
}

func TestMachineCmdTypedPathInstallAndStatus(t *testing.T) { // AC4
	e := newIenv(t)
	e.login()
	root := e.real(t.TempDir())
	linkX(t, root)
	d := e.newRepo(filepath.Join(root, "D"), "Repo")
	o := e.newRepo(filepath.Join(root, "other", "D"), "Repo")
	at := func(cmd, repo string, extra ...string) (int, string, string) {
		return e.run("", append(append([]string{cmd, "--repo", repo}, extra...), e.flags()...)...)
	}
	rig := []string{"--rig", filepath.Join(e.bin, "rig")}
	for _, typed := range unresolved(t, root) {
		n := len(e.hq.calls("GET", "/")) + len(e.hq.calls("POST", "/"))
		for cmd, extra := range map[string][]string{"install": rig, "status": nil} {
			code, out, errOut := at(cmd, typed, extra...)
			if code != 1 || !strings.Contains(out+errOut, typed) {
				t.Errorf("%s %s: exit %d: %s%s", cmd, typed, code, out, errOut)
			}
		}
		if got := len(e.hq.calls("GET", "/")) + len(e.hq.calls("POST", "/")); got != n {
			t.Errorf("%s: %d requests", typed, got-n)
		}
		if f := e.machineFile(); len(f.Repos) != 0 {
			t.Errorf("%s: recorded %+v", typed, f.Repos)
		}
	}
	if code, out, errOut := at("install", root+"/x/../D", rig...); code != 0 {
		t.Fatalf("exit %d: %s%s", code, out, errOut)
	}
	for _, r := range e.machineFile().Repos {
		if r.CommonDir != filepath.Join(o, ".git") {
			t.Errorf("recorded %+v", r)
		}
	}
	if len(e.machineFile().Repos) == 0 {
		t.Error("nothing was recorded")
	}
	code, out, _ := at("status", root+"/x/../D", "--json")
	wantCode, want, _ := at("status", o, "--json")
	_, beside, _ := at("status", d, "--json")
	if code != wantCode || out != want || out == beside {
		t.Errorf("status: exit %d %s, want %d %s; of D: %s", code, out, wantCode, want, beside)
	}
}

func TestMachineCmdTypedPathRun(t *testing.T) { // AC6
	for name, relative := range map[string]bool{"absolute": false, "from the folder x": true} {
		t.Run(name, func(t *testing.T) {
			e, in := newEnv(t), newIngest(t)
			e.login(in.srv.URL, patSentinel)
			root, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			linkX(t, root)
			l := &ienv{t: t}
			l.newRepo(filepath.Join(root, "D"), "Repo")
			o := l.newRepo(filepath.Join(root, "other", "D"), "Other")
			e.repo = root + "/x/../D"
			if relative {
				t.Chdir(filepath.Join(root, "x"))
				e.repo = "../D"
			}
			code, _, errOut := e.do(context.Background(), "", e.runArgs(in.srv.URL, "--once")...)
			if code != 0 || in.count() != 1 {
				t.Fatalf("exit %d, %d requests: %s", code, in.count(), errOut)
			}
			if got := in.reqs[0].source["repo"]; got != "github.com/Org/Other" {
				t.Errorf("sent for %v: %v", got, in.reqs[0].source)
			}
			if calls := e.readRig("calls"); !strings.Contains(calls, "--repo "+o+"\n") && !strings.Contains(calls, "--repo "+o+" ") {
				t.Errorf("scanned: %s", calls)
			}
		})
	}
}

func TestMachineCmdTypedPathRunThatCannotBeResolved(t *testing.T) { // AC6
	e, in := newEnv(t), newIngest(t)
	e.login(in.srv.URL, patSentinel)
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	(&ienv{t: t}).newRepo(filepath.Join(root, "D"), "Repo")
	for _, typed := range unresolved(t, root) {
		e.repo = typed
		code, _, errOut := e.do(context.Background(), "", e.runArgs(in.srv.URL, "--once")...)
		if code != 1 || in.count() != 0 || e.readRig("calls") != "" {
			t.Errorf("%s: exit %d, %d requests: %s", typed, code, in.count(), errOut)
		}
		contain(t, errOut, typed, "cannot be resolved")
	}
}

// diskAnswers sets what every disk says about letter case.
func diskAnswers(t *testing.T, c install.Case) {
	t.Helper()
	old := install.DiskCase
	install.DiskCase = func(string) install.Case { return c }
	t.Cleanup(func() { install.DiskCase = old })
}

// goneRepo is root/Repo, recorded on with login w-id when record is set, else
// only in config.json with that id, and then removed.
func (e *typedEnv) goneRepo(record bool) (repo, account string) {
	e.t.Helper()
	repo = e.newRepo(filepath.Join(e.root, "Repo"), "W")
	if record {
		account = e.entry(e.a, "c-w", "w-id")
		e.record(filepath.Join(repo, ".git"), repo, e.a, account)
	} else {
		e.old(e.a, "c-w", repo, "w-id")
	}
	if err := os.RemoveAll(repo); err != nil {
		e.t.Fatal(err)
	}
	return repo, account
}

func TestMachineCmdTypedPathLetterCase(t *testing.T) { // AC2, rows 6 and 7
	for name, c := range map[string]struct{ link, live, both bool }{
		"row 6":                  {},
		"row 6, a dangling link": {link: true},
		"row 7, a live login":    {live: true},
		"row 6, in both files":   {both: true},
	} {
		t.Run(name, func(t *testing.T) {
			e := newTyped(t)
			diskAnswers(t, install.CaseIgnored)
			repo, account := e.goneRepo(true)
			if c.both { // one spelling, so one match
				e.old(e.a, "c-w", repo, "w-id")
			}
			typed := filepath.Join(e.root, "REPO")
			if c.link {
				typed = filepath.Join(e.root, "to")
				if err := os.Symlink("REPO", typed); err != nil {
					t.Fatal(err)
				}
			}
			want := []string{"A w-id svc-w-id"}
			if c.live {
				e.live(e.a, account)
				want = nil
			}
			all := e.wantRun(typed, 0, want...)
			contain(t, all, "turned off: "+repo+"\n")
			e.wantOff(filepath.Join(repo, ".git"))
		})
	}
}

func TestMachineCmdTypedPathLetterCaseSavedOnly(t *testing.T) { // AC2, row 8
	e := newTyped(t)
	diskAnswers(t, install.CaseIgnored)
	repo, _ := e.goneRepo(false)
	all := e.wantRun(filepath.Join(e.root, "REPO"), 1, "A w-id tok")
	contain(t, all, "recorded as off only for a git directory at "+filepath.Join(repo, ".git"))
	e.wantOff(filepath.Join(repo, ".git"))
}

func TestMachineCmdTypedPathLetterCaseCannotBeTold(t *testing.T) { // AC2, row 9
	for name, record := range map[string]bool{"in machine.json": true, "only in config.json": false} {
		t.Run(name, func(t *testing.T) {
			e := newTyped(t)
			diskAnswers(t, install.CaseUnknown)
			repo, account := e.goneRepo(record)
			before := e.recordsAt(repo)
			all := e.wantRun(filepath.Join(e.root, "REPO"), 1)
			contain(t, all, "cannot be told", repo)
			if now := e.recordsAt(repo); !slices.Equal(now, before) || record && !e.hasK(account) {
				t.Errorf("records %+v, were %+v", now, before)
			}
			_, rest, ok := strings.Cut(all, "run:\nrig-relay ")
			command, _, _ := strings.Cut(rest, "\n")
			if !ok || !strings.HasPrefix(command, "uninstall --repo "+shellQuote(repo)) {
				t.Fatalf("no command for %s: %s", repo, all)
			}
			words, err := exec.Command("/bin/sh", "-c", `printf '%s\n' `+command).Output()
			if err != nil {
				t.Fatal(err)
			}
			n := len(e.revokes())
			code, out, errOut := e.run("", strings.Split(strings.TrimSuffix(string(words), "\n"), "\n")...)
			// Only config.json knew it: the warning of a guess is exit 1.
			wantCode, want := 0, "A w-id svc-w-id"
			if !record {
				wantCode, want = 1, "A w-id tok"
			}
			if got := e.revokes(); code != wantCode || len(got) != n+1 || !slices.Contains(got, want) {
				t.Errorf("exit %d, revokes %q: %s%s", code, got, out, errOut)
			}
		})
	}
}

func TestMachineCmdTypedPathLetterCaseTellsApart(t *testing.T) { // AC2, rows 10 and 11
	rows := map[string]bool{"row 10, a disk that tells apart": false}
	// Row 11 has one name gone and the other there, which only such a disk holds.
	// internal/relay/install covers its rule on every disk.
	probe := t.TempDir()
	// The disk can be told apart only by an entry with a letter in it.
	if err := os.WriteFile(filepath.Join(probe, "a"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if install.DiskCase(probe) == install.CaseKept {
		rows["row 11, the other is there"] = true
	}
	for name, there := range rows {
		t.Run(name, func(t *testing.T) {
			e := newTyped(t)
			repo, account := e.goneRepo(true)
			if there {
				diskAnswers(t, install.CaseIgnored)
				e.newRepo(repo, "W")
			} else {
				diskAnswers(t, install.CaseKept)
			}
			before := e.recordsAt(repo)
			typed := filepath.Join(e.root, "REPO")
			all := e.wantRun(typed, 0)
			contain(t, all, "no install found at "+typed)
			if now := e.recordsAt(repo); !slices.Equal(now, before) || !e.hasK(account) {
				t.Errorf("records %+v, were %+v", now, before)
			}
		})
	}
}

func TestMachineCmdTypedPathLetterCaseBesideItsOwnRecord(t *testing.T) { // AC2, row 12
	e := newTyped(t)
	diskAnswers(t, install.CaseUnknown)
	repo, account := e.goneRepo(true)
	typed := filepath.Join(e.root, "REPO")
	e.record(filepath.Join(typed, ".git"), typed, e.a, e.entry(e.a, "c-r", "r-id"))
	before := e.recordsAt(repo)
	all := e.wantRun(typed, 1, "A r-id svc-r-id")
	contain(t, all, "turned off: "+typed+"\n", "cannot be told", "rig-relay uninstall --repo "+shellQuote(repo))
	e.wantOff(filepath.Join(typed, ".git"))
	if now := e.recordsAt(repo); !slices.Equal(now, before) || !e.hasK(account) {
		t.Errorf("records %+v, were %+v", now, before)
	}
}

// twoSpellings records root/REPO (r-id) and root/Repo (w-id), both gone and on,
// on a disk that ignores case.
func (e *typedEnv) twoSpellings() (upper, repo, account string) {
	e.t.Helper()
	diskAnswers(e.t, install.CaseIgnored)
	repo, account = e.goneRepo(true)
	upper = filepath.Join(e.root, "REPO")
	e.record(filepath.Join(upper, ".git"), upper, e.a, e.entry(e.a, "c-r", "r-id"))
	return upper, repo, account
}

func TestMachineCmdTypedPathLetterCaseExactSpellingWins(t *testing.T) { // row 13
	e := newTyped(t)
	upper, repo, account := e.twoSpellings()
	before := e.recordsAt(repo)
	all := e.wantRun(upper, 0, "A r-id svc-r-id")
	contain(t, all, "turned off: "+upper+"\n")
	e.wantOff(filepath.Join(upper, ".git"))
	if now := e.recordsAt(repo); !slices.Equal(now, before) || !e.hasK(account) {
		t.Errorf("records %+v, were %+v: %s", now, before, all)
	}
}

func TestMachineCmdTypedPathLetterCaseTwoSpellings(t *testing.T) { // row 14
	e := newTyped(t)
	upper, repo, account := e.twoSpellings()
	beforeUpper, before := e.recordsAt(upper), e.recordsAt(repo)
	all := e.wantRun(filepath.Join(e.root, "rEPO"), 1)
	contain(t, all, "rig-relay uninstall --repo "+shellQuote(upper), "rig-relay uninstall --repo "+shellQuote(repo))
	if !slices.Equal(e.recordsAt(upper), beforeUpper) || !slices.Equal(e.recordsAt(repo), before) || !e.hasK(account) {
		t.Errorf("records %+v: %s", e.machineFile().Repos, all)
	}
}

func TestMachineCmdTypedPathLetterCaseUnderAnotherFolder(t *testing.T) {
	e := newTyped(t)
	diskAnswers(t, install.CaseIgnored)
	repo, account := e.goneRepo(true)
	before := e.recordsAt(repo)
	typed := filepath.Join(e.root, "other", "REPO")
	all := e.wantRun(typed, 0)
	contain(t, all, "no install found at "+typed)
	if now := e.recordsAt(repo); !slices.Equal(now, before) || !e.hasK(account) {
		t.Errorf("records %+v, were %+v", now, before)
	}
}
