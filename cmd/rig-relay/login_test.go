package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AindriuB/rig-hq/internal/relay/login"
	"github.com/AindriuB/rig-hq/internal/relay/machine"
)

// loginCLI runs login and logout against a scratch HOME, config folder and store
// file, and reads the marker.
func loginCLI(t *testing.T) (dir, store string, cli func(stdin string, args ...string) (int, string), marker func() string) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	dir = t.TempDir()
	store = filepath.Join(t.TempDir(), "s", "creds.json")
	cli = func(stdin string, args ...string) (int, string) {
		var out, errOut bytes.Buffer
		args = append(args, "--server", "https://rig.example", "--config", filepath.Join(dir, "config.json"),
			"--store", "file", "--store-file", store)
		code := run(context.Background(), args, func(string) string { return "" }, strings.NewReader(stdin), &out, &errOut)
		return code, out.String() + errOut.String()
	}
	marker = func() string {
		b, err := os.ReadFile(filepath.Join(dir, "login-changed"))
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		return string(b)
	}
	return dir, store, cli, marker
}

func TestLoginMarkerChangesOnLoginAndLogout(t *testing.T) {
	dir, store, cli, marker := loginCLI(t)
	if code, msg := cli("SECRET-tok\n", "login", "--token"); code != 0 {
		t.Fatalf("exit %d %s", code, msg)
	}
	first := marker()
	if first == "" || strings.Contains(first, "SECRET") || strings.Contains(first, "rig.example") {
		t.Fatalf("marker %q", first)
	}
	f, err := machine.Load(filepath.Join(dir, "machine.json"))
	if err != nil {
		t.Fatal(err)
	}
	// The service finds the login through machine.json alone.
	want, err := canonicalPath(store)
	if err != nil {
		t.Fatal(err)
	}
	if got := f.Stores["https://rig.example"]; got != (machine.Store{Kind: "file", File: want}) {
		t.Fatalf("store %+v", got)
	}
	s := &login.Sources{Store: login.MachineStores(filepath.Join(dir, "machine.json"))}
	if tok, err := s.Source("https://rig.example", "https://rig.example").Token(context.Background()); tok != "SECRET-tok" {
		t.Fatalf("token %q %v", tok, err)
	}
	if code, msg := cli("", "logout"); code != 0 {
		t.Fatalf("exit %d %s", code, msg)
	}
	if after := marker(); after == first || after == "" {
		t.Fatalf("marker %q after logout", after)
	}
}

func TestLoginMarkerUnchangedByAFailedLoginOrLogout(t *testing.T) {
	dir, store, cli, marker := loginCLI(t)
	// The store file is a folder, so nothing can be stored or deleted.
	if err := os.MkdirAll(store, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		stdin string
		args  []string
	}{{"SECRET-tok\n", []string{"login", "--token"}}, {"\n", []string{"login", "--token"}}, {"", []string{"logout"}}} {
		if code, msg := cli(c.stdin, c.args...); code == 0 {
			t.Fatalf("%v: exit 0 %s", c.args, msg)
		}
		if m := marker(); m != "" {
			t.Fatalf("%v: marker %q", c.args, m)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "machine.json")); !os.IsNotExist(err) {
		t.Fatalf("machine.json: %v", err)
	}
}

// The login is stored, so the service is told even when the record fails.
func TestLoginMarkerChangesWhenTheStoreCannotBeRecorded(t *testing.T) {
	dir, _, cli, marker := loginCLI(t)
	path := filepath.Join(dir, "machine.json")
	if err := os.WriteFile(path, []byte("not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, msg := cli("SECRET-tok\n", "login", "--token")
	if code != 0 || !strings.Contains(msg, "machine.json") || strings.Contains(msg, "SECRET") {
		t.Fatalf("exit %d %s", code, msg)
	}
	if marker() == "" {
		t.Fatal("no marker")
	}
	if b, _ := os.ReadFile(path); string(b) != "not json" {
		t.Fatalf("machine.json rewritten: %s", b)
	}
}
