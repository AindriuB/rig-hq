package state

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

const url = "https://hq.example/"

func open(t *testing.T, common, u string) *Dir {
	t.Helper()
	d, err := Open(common, u)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func mode(t *testing.T, p string) os.FileMode {
	t.Helper()
	fi, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	return fi.Mode().Perm()
}

func TestOpenDirs(t *testing.T) {
	c := t.TempDir()
	a := open(t, c, url)
	if m := mode(t, a.Path()); m != 0o700 {
		t.Fatalf("dir mode %o", m)
	}
	if m := mode(t, filepath.Join(c, "rig-relay")); m != 0o700 {
		t.Fatalf("root mode %o", m)
	}
	if b, _ := os.ReadFile(filepath.Join(a.Path(), "server")); string(b) != url {
		t.Fatalf("server file %q", b)
	}
}

func TestOpenSameAndDifferentURL(t *testing.T) {
	c := t.TempDir()
	a := open(t, c, url)
	if open(t, c, url).Path() != a.Path() {
		t.Fatal("same url, different dir")
	}
	if open(t, c, "https://other/").Path() == a.Path() {
		t.Fatal("different url, same dir")
	}
}

func TestCloneID(t *testing.T) {
	c := t.TempDir()
	a := open(t, c, url)
	id, err := a.CloneID()
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`^c-[a-z2-7]{26}$`).MatchString(id) {
		t.Fatalf("bad id %q", id)
	}
	for _, d := range []*Dir{open(t, c, url), open(t, c, "https://other/")} {
		if got, _ := d.CloneID(); got != id {
			t.Fatalf("id changed: %q vs %q", got, id)
		}
	}
	if m := mode(t, filepath.Join(c, "rig-relay", "clone-id")); m != 0o600 {
		t.Fatalf("mode %o", m)
	}
}

func TestMain(m *testing.M) {
	if p := os.Getenv("STATE_LOCK_HELPER"); p != "" {
		_, err := (&Dir{dir: p}).Lock()
		if errors.Is(err, ErrLocked) {
			os.Exit(3)
		}
		if err != nil {
			os.Exit(4)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func runHelper(t *testing.T, dir string) int {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^$")
	cmd.Env = append(os.Environ(), "STATE_LOCK_HELPER="+dir)
	err := cmd.Run()
	if err == nil {
		return 0
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode()
	}
	t.Fatal(err)
	return -1
}

func TestLockAcrossProcesses(t *testing.T) {
	d := open(t, t.TempDir(), url)
	unlock, err := d.Lock()
	if err != nil {
		t.Fatal(err)
	}
	if got := runHelper(t, d.Path()); got != 3 {
		t.Fatalf("held: helper exit %d, want 3", got)
	}
	if err := unlock(); err != nil {
		t.Fatal(err)
	}
	if got := runHelper(t, d.Path()); got != 0 {
		t.Fatalf("released: helper exit %d, want 0", got)
	}
}

func write(t *testing.T, p, s string) {
	t.Helper()
	if err := os.WriteFile(p, []byte(s), 0o600); err != nil {
		t.Fatal(err)
	}
}

func read(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func exists(p string) bool { _, err := os.Stat(p); return err == nil }

func seeded(t *testing.T, content string) *Dir {
	d := open(t, t.TempDir(), url)
	write(t, filepath.Join(d.Path(), "cursor"), content)
	return d
}

func TestAbortKeepsCursor(t *testing.T) {
	d := seeded(t, "one")
	s, from, err := d.Begin()
	if err != nil || from {
		t.Fatal(err, from)
	}
	write(t, s, "two")
	if err := d.Abort(); err != nil {
		t.Fatal(err)
	}
	if read(t, filepath.Join(d.Path(), "cursor")) != "one" || exists(s) {
		t.Fatal("abort changed state")
	}
}

func TestCommitPromotes(t *testing.T) {
	d := seeded(t, "one")
	s, _, _ := d.Begin()
	if read(t, s) != "one" {
		t.Fatal("scratch not a copy")
	}
	write(t, s, "two")
	if err := d.Commit(); err != nil {
		t.Fatal(err)
	}
	if read(t, filepath.Join(d.Path(), "cursor")) != "two" || exists(s) {
		t.Fatal("commit failed")
	}
}

func TestStaleNextIgnored(t *testing.T) {
	d := seeded(t, "good")
	write(t, filepath.Join(d.Path(), "cursor.next"), "stale")
	s, _, err := d.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if read(t, s) != "good" {
		t.Fatal("stale content used")
	}
}

func TestNoCursorFromStart(t *testing.T) {
	d := open(t, t.TempDir(), url)
	s, from, err := d.Begin()
	if err != nil || !from || exists(s) {
		t.Fatal(err, from, exists(s))
	}
	if err := d.Commit(); err != nil {
		t.Fatal(err)
	}
	if exists(filepath.Join(d.Path(), "cursor")) {
		t.Fatal("cursor created")
	}
}

func TestResetFromStart(t *testing.T) {
	d := seeded(t, "one")
	d.Begin()
	if err := d.Reset(); err != nil {
		t.Fatal(err)
	}
	if _, from, _ := d.Begin(); !from {
		t.Fatal("not fromStart after reset")
	}
}

func TestNothingOutsideCommonDir(t *testing.T) {
	parent := t.TempDir()
	c := filepath.Join(parent, "common")
	if err := os.Mkdir(c, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(parent, 0o500); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(parent, 0o700)
	d := open(t, c, url)
	if _, err := d.CloneID(); err != nil {
		t.Fatal(err)
	}
	s, from, err := d.Begin()
	if err != nil || !from {
		t.Fatal(err, from)
	}
	write(t, s, "one")
	if err := d.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, from, err := d.Begin(); err != nil || from {
		t.Fatal(err, from)
	}
	for _, n := range []string{"cursor", "cursor.next"} {
		if !exists(filepath.Join(d.Path(), n)) {
			t.Fatalf("%s not under Path()", n)
		}
	}
	if err := d.Reset(); err != nil {
		t.Fatal(err)
	}
	ents, _ := os.ReadDir(parent)
	if len(ents) != 1 {
		t.Fatalf("parent has %d entries", len(ents))
	}
}

func TestCloneIDEmptyFileNamed(t *testing.T) {
	c := t.TempDir()
	d := open(t, c, url)
	p := filepath.Join(c, "rig-relay", "clone-id")
	if err := os.WriteFile(p, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := d.CloneID()
	if err == nil || !strings.Contains(err.Error(), p) {
		t.Fatalf("err=%v, want it to name %s", err, p)
	}
}

func TestLastAckAndFail(t *testing.T) {
	d := open(t, t.TempDir(), url)
	if _, ok, err := d.LastAck(); ok || err != nil {
		t.Fatalf("empty: %v %v", ok, err)
	}
	a := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	f := a.Add(time.Hour)
	if err := d.WriteLastAck(a); err != nil {
		t.Fatal(err)
	}
	if err := d.WriteLastFail(f); err != nil {
		t.Fatal(err)
	}
	if got, ok, err := d.LastAck(); err != nil || !ok || !got.Equal(a) {
		t.Fatalf("ack %v %v %v", got, ok, err)
	}
	if got, ok, err := d.LastFail(); err != nil || !ok || !got.Equal(f) {
		t.Fatalf("fail %v %v %v", got, ok, err)
	}
	if m := mode(t, filepath.Join(d.Path(), "last_ack")); m != 0o600 {
		t.Fatalf("mode %o", m)
	}
}
