package install

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// stub links name, in a temporary folder, to a harmless program outside it.
func stub(t *testing.T, name string) string {
	t.Helper()
	target, err := exec.LookPath("false")
	if err != nil {
		t.Skip("no false program")
	}
	link := filepath.Join(t.TempDir(), name)
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	return link
}

func refused(err error) bool {
	return err != nil && strings.Contains(err.Error(), "test binary refuses to run")
}

func TestMachineCmdATestBinaryRunsOnlyAFakeServiceManager(t *testing.T) { // f-arpy
	ctx := context.Background()
	// The default path is only asked about, never run.
	if err := testSafe("/bin/launchctl"); !refused(err) {
		t.Errorf("the real launchctl: %v", err)
	}
	old := launchctlPath
	t.Cleanup(func() { launchctlPath = old })
	launchctlPath = stub(t, "launchctl")
	if err := launchctl(ctx, "print"); !refused(err) {
		t.Errorf("launchctl outside a temporary folder: %v", err)
	}
	t.Setenv("PATH", filepath.Dir(stub(t, "systemctl")))
	if err := systemctl(ctx, "daemon-reload"); !refused(err) {
		t.Errorf("systemctl outside a temporary folder: %v", err)
	}
}
