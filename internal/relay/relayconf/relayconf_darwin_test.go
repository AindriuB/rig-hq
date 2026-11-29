//go:build darwin

package relayconf

import (
	"path/filepath"
	"strings"
	"testing"
)

// APFS is case-insensitive by default: a case-changed spelling of the repo
// root names the same directory but defeats the lexical check.
func TestRefuseInRepoCaseChangedSpelling(t *testing.T) {
	repo := t.TempDir()
	alt := filepath.Join(filepath.Dir(repo), strings.ToUpper(filepath.Base(repo)))
	if err := refuseInRepo(filepath.Join(alt, "config.json"), repo); err == nil {
		t.Fatalf("want refusal for %s", alt)
	}
}
