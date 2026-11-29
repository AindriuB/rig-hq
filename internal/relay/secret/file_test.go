package secret

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestFileRoundTrip(t *testing.T) {
	ctx := context.Background()
	st := File(filepath.Join(t.TempDir(), "sub", "credentials.json"))

	if _, err := st.Get(ctx, "a"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get missing = %v, want ErrNotFound", err)
	}
	if err := st.Delete(ctx, "a"); err != nil {
		t.Fatalf("Delete missing: %v", err)
	}
	if err := st.Set(ctx, "a", `{"t":"1"}`); err != nil {
		t.Fatal(err)
	}
	if err := st.Set(ctx, "b", "y"); err != nil {
		t.Fatal(err)
	}
	if got, err := st.Get(ctx, "a"); err != nil || got != `{"t":"1"}` {
		t.Fatalf("Get = %q, %v", got, err)
	}
	if err := st.Delete(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Get(ctx, "a"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get after delete = %v", err)
	}
	if _, err := st.Get(ctx, "b"); err != nil {
		t.Fatalf("other account lost: %v", err)
	}
}

func TestFileModes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "credentials.json")
	if err := File(path).Set(context.Background(), "a", "t"); err != nil {
		t.Fatal(err)
	}
	for p, want := range map[string]os.FileMode{path: 0o600, filepath.Dir(path): 0o700} {
		fi, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != want {
			t.Errorf("%s mode = %v, want %v", p, fi.Mode().Perm(), want)
		}
	}
	// Only the store and, on unix, its lock file; no temporary file is left.
	for _, e := range func() []os.DirEntry { es, _ := os.ReadDir(filepath.Dir(path)); return es }() {
		if e.Name() != "credentials.json" && e.Name() != "credentials.json.lock" {
			t.Errorf("leftover file in directory: %v", e.Name())
		}
	}
}

func TestFileRefusesOpenPermissions(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		open func(file, dir string)
	}{
		{"file", func(file, dir string) { os.Chmod(file, 0o644) }},
		{"directory", func(file, dir string) { os.Chmod(dir, 0o755) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "d")
			file := filepath.Join(dir, "c.json")
			st := File(file)
			if err := st.Set(ctx, "a", "t"); err != nil {
				t.Fatal(err)
			}
			tc.open(file, dir)
			_, err := st.Get(ctx, "a")
			if err == nil || errors.Is(err, ErrNotFound) {
				t.Fatalf("Get = %v, want permission error", err)
			}
			if !strings.Contains(err.Error(), "mode 0") {
				t.Errorf("error %q does not name the mode", err)
			}
			if err := st.Set(ctx, "b", ""); err == nil {
				t.Error("Set succeeded on an open path")
			}
			if err := st.Delete(ctx, "a"); err == nil {
				t.Error("Delete succeeded on an open path")
			}
		})
	}
}

func TestFileRefusesBadAccount(t *testing.T) {
	ctx := context.Background()
	st := File(filepath.Join(t.TempDir(), "c.json"))
	for _, acct := range []string{"", strings.Repeat("a", 257), "a\x00b", "a#1"} {
		if err := st.Set(ctx, acct, "v"); err == nil {
			t.Errorf("Set(%q) accepted", acct)
		}
		if _, err := st.Get(ctx, acct); err == nil {
			t.Errorf("Get(%q) accepted", acct)
		}
	}
}

func TestSetEmptyValueRefused(t *testing.T) {
	path := filepath.Join(t.TempDir(), "credentials.json")
	st := File(path)
	if err := st.Set(context.Background(), "a", ""); !errors.Is(err, ErrEmptyValue) {
		t.Fatalf("Set empty = %v, want ErrEmptyValue", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("a refused Set created the file: %v", err)
	}
}
