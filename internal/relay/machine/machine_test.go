package machine

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
)

func scratch(t *testing.T) string {
	t.Helper()
	d := t.TempDir()
	t.Setenv("HOME", d)
	return filepath.Join(d, "rig-relay", "machine.json")
}

func TestRulesTwentyUpdatesLoseNothing(t *testing.T) {
	path := scratch(t)
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := Update(path, func(f *File) error {
				return f.Allow(fmt.Sprintf("github.com/me/r%d", i), home, "T")
			}); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	f, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(f.Rules) != 20 || f.V != 1 {
		t.Fatalf("v %d, %d rules", f.V, len(f.Rules))
	}
	fi, err := os.Stat(path)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode: %v %v", fi, err)
	}
}

func TestRulesDamagedFileIsAnErrorAndStays(t *testing.T) {
	for name, body := range map[string]string{
		"not json":        `{"v":1,`,
		"empty":           ``,
		"trailing data":   `{"v":1} {}`,
		"unknown version": `{"v":2}`,
		"no version":      `{}`,
		"token member":    `{"v":1,"repos":[{"commonDir":"/a","server":"s","token":"x"}]}`,
		"bad rule":        `{"v":1,"rules":[{"action":"deny","match":"*"}]}`,
	} {
		path := scratch(t)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(path); err == nil {
			t.Errorf("%s: loaded", name)
		}
		if err := Update(path, func(f *File) error { return f.Deny("github.com/me/a") }); err == nil {
			t.Errorf("%s: updated", name)
		}
		if got, _ := os.ReadFile(path); string(got) != body {
			t.Errorf("%s: file changed to %q", name, got)
		}
	}
	// A file that cannot be read is not an empty one: its deny rules would be lost.
	path := scratch(t)
	if err := os.MkdirAll(path, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path); err == nil {
		t.Error("unreadable: loaded")
	}
}

func TestRulesEveryFieldSurvivesAnUpdate(t *testing.T) {
	path := scratch(t)
	want := File{
		V:      1,
		Rules:  []Rule{allow("github.com/me/*", home, "T"), deny("github.com/me/notes")},
		Stores: map[string]Store{home: {Kind: "file", File: "/abs/path"}},
		Repos: []Repo{{CommonDir: dir, Repo: "github.com/me/x", Server: home, On: true, Path: "/repos/x",
			Remote: "origin", Team: "T", Account: "a", Environment: "e", ReviewHeads: true, Move: "moved"}},
	}
	if err := Update(path, func(f *File) error { *f = want; return nil }); err != nil {
		t.Fatal(err)
	}
	got, err := Load(path)
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, %v", got, err)
	}
}

func TestRulesNoFieldHoldsAToken(t *testing.T) {
	for _, v := range []any{File{}, Rule{}, Store{}, Repo{}} {
		rt := reflect.TypeOf(v)
		for i := range rt.NumField() {
			if n := strings.ToLower(rt.Field(i).Name); strings.Contains(n, "token") || strings.Contains(n, "secret") {
				t.Errorf("%s.%s", rt.Name(), rt.Field(i).Name)
			}
		}
	}
}

func TestRulesGitWorkingTreeIsRefused(t *testing.T) {
	scratch(t)
	repo := t.TempDir()
	if err := os.Mkdir(filepath.Join(repo, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	link := filepath.Join(outside, "machine.json")
	if err := os.Symlink(filepath.Join(repo, "machine.json"), link); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{filepath.Join(repo, "sub", "machine.json"), link} {
		if err := Update(path, func(*File) error { return nil }); err == nil {
			t.Errorf("%s: updated", path)
		}
		if _, err := Load(path); err == nil {
			t.Errorf("%s: loaded", path)
		}
	}
	if m, _ := filepath.Glob(filepath.Join(repo, "[^.]*")); len(m) != 0 {
		t.Errorf("written in the repo: %v", m)
	}
}

// encoding/json would store U+FFFD, and an off record would no longer match.
func TestRulesUpdateRefusesInvalidUTF8(t *testing.T) {
	const bad = "/r/caf\xe9"
	path := scratch(t)
	if err := Update(path, func(f *File) error { return f.Deny("github.com/me/a") }); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	cases := map[string]func(*File){
		"rule match":  func(f *File) { f.Rules = []Rule{deny("github.com/me/" + bad[3:])} },
		"rule server": func(f *File) { f.Rules = []Rule{allow("github.com/me/a", bad, "T")} },
		"rule team":   func(f *File) { f.Rules = []Rule{allow("github.com/me/a", home, bad)} },
		"store key":   func(f *File) { f.Stores = map[string]Store{bad: {Kind: "file"}} },
		"store kind":  func(f *File) { f.Stores = map[string]Store{home: {Kind: bad}} },
		"store file":  func(f *File) { f.Stores = map[string]Store{home: {Kind: "file", File: bad}} },
	}
	rt := reflect.TypeOf(Repo{})
	for i := range rt.NumField() {
		if rt.Field(i).Type.Kind() == reflect.String {
			cases["repo "+rt.Field(i).Name] = func(f *File) {
				var r Repo
				reflect.ValueOf(&r).Elem().Field(i).SetString(bad)
				f.Repos = []Repo{r}
			}
		}
	}
	for name, set := range cases {
		if err := Update(path, func(f *File) error { set(f); return nil }); err == nil {
			t.Errorf("%s: written", name)
		}
		if got, err := os.ReadFile(path); err != nil || string(got) != string(before) {
			t.Errorf("%s: file changed to %q (%v)", name, got, err)
		}
		if err := os.WriteFile(path, before, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}
