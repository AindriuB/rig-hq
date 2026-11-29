//go:build darwin || linux

package secret

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func strayChildScript(t *testing.T, body string) string {
	t.Helper()
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "tool"), []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(bin, "tool")
}

func TestRunStrayChildDoesNotStallAfterExit(t *testing.T) {
	old := waitDelay
	waitDelay = 200 * time.Millisecond
	defer func() { waitDelay = old }()
	tool := strayChildScript(t, "echo hi\nsleep 3 &\nexit 0\n")
	start := time.Now()
	out, err := run(context.Background(), "", tool)
	if err != nil {
		t.Fatalf("run = %v, want nil after a successful exit", err)
	}
	if string(out) != "hi\n" {
		t.Errorf("out = %q", out)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("run took %v", d)
	}
}

func TestRunStrayChildDoesNotStallAfterCancel(t *testing.T) {
	old := waitDelay
	waitDelay = 200 * time.Millisecond
	defer func() { waitDelay = old }()
	tool := strayChildScript(t, "sleep 3 &\nwait\n")
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := run(ctx, "", tool)
	if err == nil {
		t.Fatal("run succeeded after its context ended")
	}
	if time.Since(start) > 2*time.Second {
		t.Errorf("run took %v (err %v)", time.Since(start), err)
	}
}
