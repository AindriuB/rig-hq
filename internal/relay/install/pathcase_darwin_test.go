package install

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Runs on the macOS CI job, where the temp volume is case-insensitive.
func TestCanonicalRepoCaseInsensitive(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "MixedCase")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(root, strings.ToLower("MixedCase"))
	if _, err := os.Stat(other); err != nil {
		t.Skip("volume is case-sensitive")
	}
	a, err := CanonicalRepo(dir)
	if err != nil {
		t.Fatal(err)
	}
	b, err := CanonicalRepo(other)
	if err != nil {
		t.Fatal(err)
	}
	if a != b || ID(a) != ID(b) {
		t.Fatalf("spellings differ: %q vs %q", a, b)
	}
	if !strings.HasSuffix(b, "MixedCase") {
		t.Fatalf("on-disk spelling lost: %q", b)
	}
	c, err := AbsRepo(filepath.Join(other, "gone"))
	if err != nil || !strings.HasSuffix(c, "MixedCase/gone") {
		t.Fatalf("deleted-repo path %q, %v", c, err)
	}
}
