//go:build unix

package secret

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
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
