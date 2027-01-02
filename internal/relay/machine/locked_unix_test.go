//go:build unix

package machine

import (
	"errors"
	"os"
	"syscall"
	"testing"
)

func TestWithLockedExcludesSettingsWriters(t *testing.T) {
	path := scratch(t)
	if err := Update(path, func(*File) error { return nil }); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	lock, err := os.OpenFile(path+".lock", os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	try := func() error { return syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) }
	refusal := errors.New("login in use")
	err = WithLocked(path, func(f File) error {
		if err := try(); !errors.Is(err, syscall.EWOULDBLOCK) {
			t.Fatalf("writer lock available during decision: %v", err)
		}
		return refusal
	})
	if !errors.Is(err, refusal) {
		t.Fatal(err)
	}
	if err := try(); err != nil {
		t.Fatalf("writer lock not released: %v", err)
	}
	after, err := os.Stat(path)
	if err != nil || !os.SameFile(before, after) {
		t.Fatalf("settings replaced: %v", err)
	}
}
