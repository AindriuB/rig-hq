package migrate

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
)

// listName is the file in a run's folder that says where each file came from.
const listName = "files.json"

// saved holds names as bytes: a JSON string would change one that is not valid
// UTF-8.
type saved struct {
	Service []byte      `json:"service"` // its label or unit
	Path    []byte      `json:"path"`
	Name    []byte      `json:"name"` // in the run's folder
	Mode    os.FileMode `json:"mode"`
}

// Backup is one run's backup folder.
type Backup struct {
	root, dir string
	files     []saved
}

// NewBackup prepares a backup beside the machine.json at machinePath.
func NewBackup(machinePath string) *Backup { return &Backup{root: backupRoot(machinePath)} }

func backupRoot(machinePath string) string {
	return filepath.Join(filepath.Dir(machinePath), "backup")
}

// Dir is the run's folder; "" until something has been moved.
func (b *Backup) Dir() string { return b.dir }

// Move moves the service and timer files of s into the run's folder. Each file
// is copied and listed before it is removed, so a kill loses none.
func (b *Backup) Move(s Service) error {
	if err := s.movable(); err != nil {
		return err
	}
	files := append([]string{s.File}, s.TimerFiles...)
	// Check all before moving any.
	for _, path := range files {
		st, err := os.Lstat(path)
		if err != nil {
			return err
		}
		if !st.Mode().IsRegular() {
			return fmt.Errorf("%s is no longer a regular file; it is left alone", path)
		}
	}
	for _, path := range files {
		if err := b.move(s.Name, path); err != nil {
			return fmt.Errorf("back up %s: %w", path, err)
		}
	}
	return nil
}

func (b *Backup) move(service, path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	st, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if err := b.open(); err != nil {
		return err
	}
	name := strconv.Itoa(len(b.files)) + "-" + filepath.Base(path)
	f := saved{Service: []byte(service), Path: []byte(path), Name: []byte(name), Mode: st.Mode().Perm()}
	if err := create(filepath.Join(b.dir, name), data, f.Mode); err != nil {
		return err
	}
	b.files = append(b.files, f)
	list, err := json.Marshal(b.files)
	if err != nil {
		return err
	}
	tmp := filepath.Join(b.dir, listName+".tmp")
	if err := create(tmp, list, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, filepath.Join(b.dir, listName)); err != nil {
		return err
	}
	return os.Remove(path)
}

// open makes the run's folder, numbered after every earlier one.
func (b *Backup) open() error {
	if b.dir != "" {
		return nil
	}
	if err := os.MkdirAll(b.root, 0o700); err != nil {
		return err
	}
	runs, err := runs(b.root)
	if err != nil {
		return err
	}
	next := 1
	if len(runs) > 0 {
		next = runs[len(runs)-1] + 1
	}
	dir := runDir(b.root, next)
	// Mkdir fails on a folder that is there: a run never writes into another's.
	if err := os.Mkdir(dir, 0o700); err != nil {
		return err
	}
	b.dir = dir
	return nil
}

func runDir(root string, n int) string { return filepath.Join(root, fmt.Sprintf("%06d", n)) }

// runs is the number of every run folder, oldest first: ReadDir sorts by name
// and the numbers are padded.
func runs(root string) ([]int, error) {
	all, err := os.ReadDir(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []int
	for _, d := range all {
		if n, err := strconv.Atoi(d.Name()); err == nil {
			out = append(out, n)
		}
	}
	return out, nil
}

// create writes a new file with exactly mode, and fails if path is there.
func create(path string, data []byte, mode os.FileMode) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	_, werr := f.Write(data)
	return errors.Join(werr, f.Chmod(mode), f.Sync(), f.Close())
}

// Restored says what Restore did.
type Restored struct {
	Files     []string // back in place
	Conflicts []string // there with other bytes, left as they are
}

// Restore puts each service back from its newest backup in any run, with the
// files that backup holds and no others: an install that was killed and run
// again leaves services in two runs. It overwrites nothing and keeps the
// backups.
func Restore(machinePath string) (Restored, error) {
	var out Restored
	root := backupRoot(machinePath)
	all, err := runs(root)
	if err != nil {
		return out, err
	}
	// Newest first, so that of two services which had one file the newer gets
	// it. Read every list before writing anything.
	var files []saved // Name is made the full path
	taken := map[string]bool{}
	for _, n := range slices.Backward(all) {
		dir := runDir(root, n)
		list, err := os.ReadFile(filepath.Join(dir, listName))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return out, err
		}
		var run []saved
		if err := json.Unmarshal(list, &run); err != nil {
			return out, fmt.Errorf("%s: %w", filepath.Join(dir, listName), err)
		}
		for _, f := range run {
			if !taken[string(f.Service)] {
				f.Name = []byte(filepath.Join(dir, string(f.Name)))
				files = append(files, f)
			}
		}
		for _, f := range run {
			taken[string(f.Service)] = true
		}
	}
	for _, f := range files {
		path := string(f.Path)
		data, err := os.ReadFile(string(f.Name))
		if err != nil {
			return out, err
		}
		ok, err := putBack(path, data, f.Mode)
		if err != nil {
			return out, fmt.Errorf("restore %s: %w", path, err)
		}
		if ok {
			out.Files = append(out.Files, path)
		} else {
			out.Conflicts = append(out.Conflicts, path)
		}
	}
	// A path can be in two services' backups; say each once.
	slices.Sort(out.Files)
	slices.Sort(out.Conflicts)
	out.Files, out.Conflicts = slices.Compact(out.Files), slices.Compact(out.Conflicts)
	return out, nil
}

// putBack writes data at path unless something else is there; ok is false then.
// A file already holding data counts as back.
func putBack(path string, data []byte, mode os.FileMode) (ok bool, err error) {
	st, err := os.Lstat(path)
	if err == nil {
		if !st.Mode().IsRegular() {
			return false, nil
		}
		there, err := os.ReadFile(path)
		return err == nil && bytes.Equal(there, data), err
	}
	if !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return false, err
	}
	// Written aside and linked in, so a kill leaves no half file, and a link
	// fails on a file made meanwhile.
	tmp := path + ".restore-tmp"
	if err := os.Remove(tmp); err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	if err := create(tmp, data, mode); err != nil {
		return false, err
	}
	defer os.Remove(tmp)
	return true, os.Link(tmp, path)
}
