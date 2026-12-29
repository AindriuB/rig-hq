package migrate

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func tree(t *testing.T, dir string) map[string]snapshot {
	t.Helper()
	out := map[string]snapshot{}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		out[e.Name()] = snap(t, filepath.Join(dir, e.Name()))
	}
	return out
}

func mode(t *testing.T, path string) os.FileMode {
	t.Helper()
	st, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	return st.Mode().Perm()
}

func gone(path string) bool {
	_, err := os.Lstat(path)
	return os.IsNotExist(err)
}

func TestOldServiceBackupAndRestore(t *testing.T) {
	for _, goos := range platforms {
		t.Run(goos, func(t *testing.T) {
			b := newBox(t, goos)
			machinePath := filepath.Join(b.home, "relay", "machine.json")
			first := b.put(t, svc{name: "a", argv: run()})
			if err := os.Chmod(first, 0o600); err != nil {
				t.Fatal(err)
			}
			firstData := read(t, first)

			if r, err := Restore(machinePath); err != nil || len(r.Files)+len(r.Conflicts) != 0 {
				t.Fatalf("restore with no backup: %+v %v", r, err)
			}
			one := NewBackup(machinePath)
			if err := one.Move(b.one(t)); err != nil {
				t.Fatal(err)
			}
			if !gone(first) || filepath.Dir(one.Dir()) != filepath.Join(b.home, "relay", "backup") {
				t.Fatalf("not moved into backup/: %q", one.Dir())
			}
			if m := mode(t, one.Dir()); m != 0o700 {
				t.Errorf("folder mode %o", m)
			}
			before := tree(t, one.Dir())

			// A second run, with the same file name among others.
			write(t, first, "new contents of a", 0o640)
			write(t, first, plist("a", run("--once"), nil, ""), 0o640)
			if goos == "linux" {
				write(t, first, unit(run("--once"), nil, ""), 0o640)
				write(t, filepath.Join(b.dir(), "a.timer"), "[Timer]\nOnBootSec=1\n", 0o604)
			}
			secondData := read(t, first)
			other := b.put(t, svc{name: "b", argv: run("--repo", "/src/b")})
			otherData := read(t, other)
			two := NewBackup(machinePath)
			for _, s := range b.find(t, nil) {
				if err := two.Move(s); err != nil {
					t.Fatal(err)
				}
			}
			if two.Dir() == one.Dir() {
				t.Fatal("the same folder again")
			}
			after := tree(t, one.Dir())
			if len(after) != len(before) {
				t.Fatalf("first backup changed: %v", after)
			}
			for n, s := range before {
				if after[n] != s {
					t.Errorf("first backup: %s changed", n)
				}
			}
			// A run that moves nothing makes no folder, so hides no backup.
			if NewBackup(machinePath).Dir() != "" {
				t.Error("a folder before any move")
			}

			r, err := Restore(machinePath)
			if err != nil {
				t.Fatal(err)
			}
			want := []string{first, other}
			if goos == "linux" {
				want = []string{first, filepath.Join(b.dir(), "a.timer"), other}
				if read(t, want[1]) != "[Timer]\nOnBootSec=1\n" || mode(t, want[1]) != 0o604 {
					t.Error("timer not restored")
				}
			}
			if !slices.Equal(r.Files, want) || len(r.Conflicts) != 0 {
				t.Errorf("%+v", r)
			}
			if read(t, first) != secondData || mode(t, first) != 0o640 || read(t, other) != otherData || mode(t, other) != 0o644 {
				t.Error("not the newest bytes and modes")
			}

			// Restoring over the same bytes is fine; other bytes, or a link, are
			// reported and left.
			write(t, first, "edited", 0o644)
			if err := os.Remove(other); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(filepath.Join(b.home, "nowhere"), other); err != nil {
				t.Fatal(err)
			}
			r, err = Restore(machinePath)
			if err != nil || !slices.Equal(r.Conflicts, []string{first, other}) {
				t.Errorf("%+v %v", r, err)
			}
			if read(t, first) != "edited" || !gone(filepath.Join(b.home, "nowhere")) {
				t.Error("overwritten")
			}
			// A link to the same bytes is still not the file.
			copied := filepath.Join(b.home, "copy")
			write(t, copied, otherData, 0o644)
			os.Remove(other)
			if err := os.Symlink(copied, other); err != nil {
				t.Fatal(err)
			}
			if r, err = Restore(machinePath); err != nil || !slices.Contains(r.Conflicts, other) {
				t.Errorf("%+v %v", r, err)
			}

			// The older backup is still whole.
			if err := os.RemoveAll(two.Dir()); err != nil {
				t.Fatal(err)
			}
			os.Remove(first)
			if _, err := Restore(machinePath); err != nil || read(t, first) != firstData || mode(t, first) != 0o600 {
				t.Errorf("first backup not restored: %v", err)
			}
		})
	}
}

// The files may have changed since they were read.
func TestOldServiceBackupRefusesWhatChanged(t *testing.T) {
	b := newBox(t, "linux")
	machinePath := filepath.Join(b.home, "relay", "machine.json")
	file := b.put(t, svc{name: "a", argv: run()})
	timer := filepath.Join(b.dir(), "a.timer")
	write(t, timer, "[Timer]\nOnBootSec=1\n", 0o644)
	s := b.one(t)
	target := filepath.Join(b.home, "t")
	write(t, target, "x", 0o644)
	os.Remove(timer)
	if err := os.Symlink(target, timer); err != nil {
		t.Fatal(err)
	}
	bk := NewBackup(machinePath)
	if err := bk.Move(s); err == nil || gone(file) || gone(timer) || bk.Dir() != "" {
		t.Errorf("Move: %v, folder %q", err, bk.Dir())
	}
}

// A run whose newest folder holds no file list, as after a kill, does not hide
// the backup before it.
func TestOldServiceRestoreSkipsAnEmptyFolder(t *testing.T) {
	b := newBox(t, "linux")
	machinePath := filepath.Join(b.home, "relay", "machine.json")
	file := b.put(t, svc{name: "a", argv: run()})
	one := NewBackup(machinePath)
	if err := one.Move(b.one(t)); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"000002", "notes"} {
		if err := os.Mkdir(filepath.Join(b.home, "relay", "backup", n), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	r, err := Restore(machinePath)
	if err != nil || !slices.Equal(r.Files, []string{file}) || one.Dir() == "" || gone(file) {
		t.Errorf("%+v %v", r, err)
	}
	// And a new run numbers itself after it.
	two := NewBackup(machinePath)
	if err := two.Move(b.one(t)); err != nil || filepath.Base(two.Dir()) != "000003" {
		t.Errorf("%q %v", two.Dir(), err)
	}
	// A damaged list is an error, not an older backup.
	write(t, filepath.Join(two.Dir(), "files.json"), "{", 0o600)
	if r, err := Restore(machinePath); err == nil {
		t.Errorf("%+v", r)
	}
}

// A half-written file from a killed restore does not stop the next one.
func TestOldServiceRestoreAfterAKill(t *testing.T) {
	b := newBox(t, "linux")
	machinePath := filepath.Join(b.home, "relay", "machine.json")
	file := b.put(t, svc{name: "a", argv: run()})
	data := read(t, file)
	if err := NewBackup(machinePath).Move(b.one(t)); err != nil {
		t.Fatal(err)
	}
	write(t, file+".restore-tmp", "half", 0o644)
	r, err := Restore(machinePath)
	if err != nil || !slices.Equal(r.Files, []string{file}) || read(t, file) != data || !gone(file+".restore-tmp") {
		t.Errorf("%+v %v", r, err)
	}
}

// The mode survives the umask, and nothing is written over a file that is there.
func TestOldServiceBackupKeepsTheModeAndWritesOverNothing(t *testing.T) {
	b := newBox(t, "linux")
	machinePath := filepath.Join(b.home, "relay", "machine.json")
	file := b.put(t, svc{name: "a", argv: run()})
	if err := os.Chmod(file, 0o666); err != nil {
		t.Fatal(err)
	}
	bk := NewBackup(machinePath)
	if err := bk.Move(b.one(t)); err != nil {
		t.Fatal(err)
	}
	if _, err := Restore(machinePath); err != nil || mode(t, file) != 0o666 {
		t.Errorf("mode %o, %v", mode(t, file), err)
	}
	if err := create(file, []byte("x"), 0o644); err == nil || read(t, file) == "x" {
		t.Errorf("written over: %v", err)
	}
	// A list that cannot be read is an error, not an older backup.
	two := NewBackup(machinePath)
	if err := two.Move(b.one(t)); err != nil {
		t.Fatal(err)
	}
	list := filepath.Join(two.Dir(), "files.json")
	if err := os.Remove(list); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(list, 0o700); err != nil {
		t.Fatal(err)
	}
	if r, err := Restore(machinePath); err == nil {
		t.Errorf("%+v", r)
	}
}
