package install

import (
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
)

// The temporary disk of macOS ignores case and that of Linux tells apart.
func TestTypedPathDiskCase(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "Entry"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	listing := func() (out []string) {
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			info, err := e.Info()
			if err != nil {
				t.Fatal(err)
			}
			out = append(out, e.Name()+" "+info.ModTime().String())
		}
		return out
	}
	want := CaseKept
	if runtime.GOOS == "darwin" {
		want = CaseIgnored
	}
	before := listing()
	// lookupCase is what systems without a question to ask use.
	if got, looked := DiskCase(dir), lookupCase(dir); got != want || looked != want {
		t.Errorf("asked %d, looked up %d, want %d", got, looked, want)
	}
	if got := listing(); !slices.Equal(got, before) {
		t.Errorf("written to: %q, was %q", got, before)
	}
}

func TestTypedPathDiskCaseOfAnEmptyFolder(t *testing.T) {
	dir := t.TempDir()
	if got := lookupCase(dir); got != CaseUnknown {
		t.Errorf("looked up %d", got)
	}
	// macOS answers for an empty folder too.
	want := CaseUnknown
	if runtime.GOOS == "darwin" {
		want = CaseIgnored
	}
	if got := DiskCase(dir); got != want {
		t.Errorf("asked %d, want %d", got, want)
	}
}

// Row 11: a folder that is there is never the gone one, whatever the disk says.
func TestTypedPathAFolderThatIsThereIsNotTheGoneOne(t *testing.T) {
	root := t.TempDir()
	there, gone := filepath.Join(root, "Repo"), filepath.Join(root, "REPO")
	if err := os.Mkdir(there, 0o755); err != nil {
		t.Fatal(err)
	}
	oldStat, oldCase := stat, DiskCase
	t.Cleanup(func() { stat, DiskCase = oldStat, oldCase })
	// A disk that tells apart, on any machine.
	stat = func(p string) (os.FileInfo, error) {
		if p == gone {
			return nil, fs.ErrNotExist
		}
		return os.Stat(p)
	}
	DiskCase = func(string) Case { return CaseIgnored }
	if SameGone(gone, there) != CaseKept || SameGone(there, gone) != CaseKept {
		t.Error("the folder that is there was taken for the gone one")
	}
}
