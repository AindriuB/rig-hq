package install

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// testSafe refuses, in a test binary only, a service manager that is not a fake
// in a temporary folder. A released binary is never refused.
func testSafe(program string) error {
	if !testing.Testing() {
		return nil
	}
	real, err := filepath.EvalSymlinks(program)
	if err != nil { // a fake that is not there: resolve its folder
		real = filepath.Join(resolved(filepath.Dir(program)), filepath.Base(program))
	}
	// The fixed roots serve a child test process that was given no TMPDIR.
	for _, root := range []string{os.TempDir(), "/tmp", "/var/folders"} {
		if strings.HasPrefix(real, resolved(root)+string(filepath.Separator)) {
			return nil
		}
	}
	return fmt.Errorf("test binary refuses to run %s: put a fake %s in a temporary folder", program, filepath.Base(program))
}

func resolved(dir string) string {
	if r, err := filepath.EvalSymlinks(dir); err == nil {
		return r
	}
	return filepath.Clean(dir)
}
