//go:build unix

package secret

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// TestFileSetterProcess is the child of TestFileTwoProcesses.
func TestFileSetterProcess(t *testing.T) {
	path, account := os.Getenv("SECRET_TEST_FILE"), os.Getenv("SECRET_TEST_ACCOUNT")
	if path == "" {
		return
	}
	st := File(path)
	for i := 0; i < 50; i++ {
		if err := st.Set(context.Background(), account, fmt.Sprintf("v%d", i)); err != nil {
			t.Fatal(err)
		}
	}
}

func TestFileTwoProcesses(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "credentials.json")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	var cmds []*exec.Cmd
	for _, acct := range []string{"a", "b"} {
		cmd := exec.Command(exe, "-test.run=^TestFileSetterProcess$")
		cmd.Env = append(os.Environ(), "SECRET_TEST_FILE="+path, "SECRET_TEST_ACCOUNT="+acct)
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		cmds = append(cmds, cmd)
	}
	for _, cmd := range cmds {
		if err := cmd.Wait(); err != nil {
			t.Errorf("child: %v", err)
		}
	}
	st := File(path)
	for _, acct := range []string{"a", "b"} {
		if got, err := st.Get(context.Background(), acct); err != nil || got != "v49" {
			t.Errorf("Get(%s) = %q, %v, want v49", acct, got, err)
		}
	}
}

// holdLock takes LOCK_EX on path+".lock" on its own open file description.
func holdLock(t *testing.T, path string) func() {
	t.Helper()
	f, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	var once bool
	release := func() {
		if !once {
			once = true
			f.Close()
		}
	}
	t.Cleanup(release)
	return release
}

func TestFileBadDirDoesNotWaitForLock(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "s")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "credentials.json")
	holdLock(t, path)
	if err := os.Chmod(dir, 0o777); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	err := File(path).Set(context.Background(), "a", "v")
	if err == nil || errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Set = %v, want permission error", err)
	}
	if time.Since(start) > time.Second {
		t.Fatalf("Set waited %v", time.Since(start))
	}
	if err := File(path).Delete(context.Background(), "a"); err == nil {
		t.Fatal("Delete on 0777 dir succeeded")
	}
}

func TestFileLockEndsWithContext(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "s")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "credentials.json")
	holdLock(t, path)
	for name, op := range map[string]func(context.Context) error{
		"Set":    func(c context.Context) error { return File(path).Set(c, "a", "v") },
		"Delete": func(c context.Context) error { return File(path).Delete(c, "a") },
	} {
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		start := time.Now()
		err := op(ctx)
		cancel()
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("%s = %v, want DeadlineExceeded", name, err)
		}
		if time.Since(start) > time.Second {
			t.Errorf("%s took %v", name, time.Since(start))
		}
	}
}

func TestFileLockReleasedDuringWait(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "s")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "credentials.json")
	release := holdLock(t, path)
	time.AfterFunc(100*time.Millisecond, release)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := File(path).Set(ctx, "a", "v"); err != nil {
		t.Fatal(err)
	}
	if got, err := File(path).Get(ctx, "a"); err != nil || got != "v" {
		t.Fatalf("Get = %q, %v", got, err)
	}
}
