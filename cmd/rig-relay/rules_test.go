package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/AindriuB/rig-hq/internal/relay/machine"
)

// rulesCLI runs the command against a scratch HOME and config folder.
func rulesCLI(t *testing.T) (dir string, cli func(args ...string) (int, string)) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	dir = t.TempDir()
	return dir, func(args ...string) (int, string) {
		var out, errOut bytes.Buffer
		args = append(args, "--config", filepath.Join(dir, "config.json"))
		code := run(context.Background(), args, func(string) string { return "" }, strings.NewReader(""), &out, &errOut)
		return code, errOut.String()
	}
}

func TestRulesCLIBadPatternExits2AndWritesNothing(t *testing.T) {
	dir, cli := rulesCLI(t)
	for _, p := range []string{"*", "*/x", "github.com", "github.com/*", "github.com/Aind*", "github.com/*/x",
		"github.com/a/b.git", "https://github.com/a/b", "github.com/a/b/",
		// Accepted, each would be a deny that matches nothing.
		"github.com/a/b.GIT", "github.com:22/a/b", "git@github.com/a/b", "git hub.com/a/b",
		"github.com/./a/b", "github.com/a/./b", "github.com/a/../b", "github.com/a/b\n"} {
		for _, args := range [][]string{
			{"allow", p, "--server", "https://rig.example", "--team", "T"},
			{"deny", p},
		} {
			if code, msg := cli(args...); code != 2 || !strings.Contains(msg, "pattern") {
				t.Errorf("%q: exit %d %q", args, code, msg)
			}
		}
	}
	if m, _ := os.ReadDir(dir); len(m) != 0 {
		t.Errorf("written: %v", m)
	}
}

func TestRulesCLIMissingFlagsExit2(t *testing.T) {
	dir, cli := rulesCLI(t)
	for _, args := range [][]string{
		{"allow", "github.com/a/b", "--team", "T"},
		{"allow", "github.com/a/b", "--server", "https://rig.example"},
		{"allow", "github.com/a/b", "--server", "http://rig.example", "--team", "T"},
		{"allow", "--server", "https://rig.example", "--team", "T"},
		{"deny", "github.com/a/b", "github.com/a/c"},
	} {
		if code, msg := cli(args...); code != 2 || strings.Contains(msg, "unknown command") {
			t.Errorf("%q: exit %d %q", args, code, msg)
		}
	}
	if m, _ := os.ReadDir(dir); len(m) != 0 {
		t.Errorf("written: %v", m)
	}
}

func TestRulesCLIAddsOnceAndRemoves(t *testing.T) {
	dir, cli := rulesCLI(t)
	path := filepath.Join(dir, "machine.json")
	allow := []string{"allow", "github.com/AindriuB/*", "--server", "https://RIG.example/", "--team", "T"}
	for _, args := range [][]string{allow, allow, {"deny", "github.com/acme/api"}, {"deny", "github.com/acme/api"}} {
		if code, msg := cli(args...); code != 0 {
			t.Fatalf("%q: exit %d %q", args, code, msg)
		}
	}
	f, err := machine.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	want := []machine.Rule{
		{Action: "allow", Match: "github.com/AindriuB/*", Server: "https://rig.example", Team: "T"},
		{Action: "deny", Match: "github.com/acme/api"},
	}
	if !reflect.DeepEqual(f.Rules, want) {
		t.Fatalf("rules %+v", f.Rules)
	}
	for _, args := range [][]string{append(allow, "--remove"), {"deny", "--remove", "github.com/acme/api"}} {
		if code, msg := cli(args...); code != 0 {
			t.Fatalf("%q: exit %d %q", args, code, msg)
		}
	}
	if f, err = machine.Load(path); err != nil || len(f.Rules) != 0 {
		t.Fatalf("after remove: %+v %v", f.Rules, err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if code, msg := cli("deny", "github.com/acme/api", "--remove"); code != 1 {
		t.Errorf("removing a missing rule: exit %d %q", code, msg)
	}
	if after, _ := os.ReadFile(path); !bytes.Equal(before, after) {
		t.Errorf("file changed: %s", after)
	}
}

func TestRulesCLIRefusesAGitWorkingTree(t *testing.T) {
	dir, cli := rulesCLI(t)
	if err := os.Mkdir(filepath.Join(dir, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	if code, msg := cli("deny", "github.com/a/b"); code != 2 || !strings.Contains(msg, "git working tree") {
		t.Errorf("exit %d %q", code, msg)
	}
	if _, err := os.Stat(filepath.Join(dir, "machine.json")); err == nil {
		t.Error("written")
	}
}
