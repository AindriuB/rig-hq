//go:build darwin

package relayconf

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// APFS is case-insensitive by default: a case-changed spelling of the repo
// root names the same directory but defeats the lexical check, so only the
// SameFile walk can refuse it.
func TestRefuseInRepoCaseChangedSpelling(t *testing.T) {
	parent := t.TempDir()
	repo := filepath.Join(parent, "Repo")
	if err := os.Mkdir(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	alt := filepath.Join(parent, strings.ToUpper("Repo"))
	if alt == repo {
		t.Fatal("spelling not changed")
	}
	if _, err := os.Stat(alt); err != nil {
		t.Skipf("volume is case-sensitive: %v", err)
	}
	if err := refuseInRepo(filepath.Join(alt, "config.json"), repo); err == nil {
		t.Fatalf("want refusal for %s", alt)
	}
}
