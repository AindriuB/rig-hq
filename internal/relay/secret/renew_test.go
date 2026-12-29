//go:build darwin || linux

package secret

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

// checkRenewLock takes an account's lock, expects its file at want, and expects a
// second taker to wait while the store stays usable.
func checkRenewLock(t *testing.T, st Store, want string) {
	t.Helper()
	ctx := context.Background()
	release, err := RenewLock(ctx, st, "https://hq.example")
	if err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(want)
	if err != nil || fi.Size() != 0 || fi.Mode().Perm() != 0o600 {
		t.Fatalf("lock file %s: %v %v", want, fi, err)
	}
	short, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	if _, err := RenewLock(short, st, "https://hq.example"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("second RenewLock = %v", err)
	}
	other, err := RenewLock(short, st, "another")
	if err != nil {
		t.Fatalf("another account: %v", err)
	}
	other()
	release()
	again, err := RenewLock(ctx, st, "https://hq.example")
	if err != nil {
		t.Fatal(err)
	}
	again()
}

// 16 hex characters of the SHA-256 of https://hq.example.
func hqHash() string { return accountHash("https://hq.example") }

func TestSharedLoginFileStoreLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "creds.json")
	if err := os.Chmod(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	st := File(path)
	if len(hqHash()) != 16 {
		t.Fatalf("hash %q", hqHash())
	}
	checkRenewLock(t, st, path+".renew-"+hqHash()+".lock")
	release, err := RenewLock(context.Background(), st, "a")
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := st.Set(ctx, "a", "v"); err != nil {
		t.Fatalf("Set under the renewal lock: %v", err)
	}
	if v, err := st.Get(ctx, "a"); err != nil || v != "v" {
		t.Fatalf("Get = %q, %v", v, err)
	}
}

func TestSharedLoginKeychainLock(t *testing.T) {
	// No keychain program runs here; the fake is on PATH all the same.
	newStub(t, "security")
	newStub(t, "secret-tool")
	home := t.TempDir()
	t.Setenv("HOME", home)
	// A systemd unit does not inherit the shell's XDG_CONFIG_HOME.
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	dir := filepath.Join(home, ".config", "rig-relay")
	if runtime.GOOS == "darwin" {
		dir = filepath.Join(home, "Library", "Application Support", "rig-relay")
	}
	checkRenewLock(t, keychain{}, filepath.Join(dir, "renew-"+hqHash()+".lock"))
	if fi, err := os.Stat(dir); err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("lock dir: %v %v", fi, err)
	}
}
