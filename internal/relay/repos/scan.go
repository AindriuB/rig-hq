package repos

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// Scan finds the repositories below root that hold rig refs, and writes into
// the folder dir the file rig would for each. Symlinks below root are not
// followed and unreadable folders are passed over. A repository git cannot read
// is in the error, beside those found.
func Scan(ctx context.Context, root, dir string) ([]Repo, error) {
	root, err := filepath.EvalSymlinks(root)
	if err != nil {
		return nil, err
	}
	var found dirSet
	var errs []error
	seen := map[string]bool{}
	// look reports the repository of gitDir, and whether git could read it.
	look := func(gitDir string) bool {
		common, err := git(ctx, "--git-dir="+gitDir, "rev-parse", "--path-format=absolute", "--git-common-dir")
		if err != nil {
			errs = append(errs, err)
			return false
		}
		if seen[common] {
			return true
		}
		seen[common] = true
		ref, err := git(ctx, "--git-dir="+common, "for-each-ref", "--count=1", "--format=%(refname)", "refs/rig/")
		if err == nil && ref != "" {
			if err = record(dir, common); err == nil {
				found.add(common)
			}
		}
		if err != nil {
			errs = append(errs, err)
		}
		return true
	}
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// Only below the root is what cannot be read passed over.
		if path == root {
			if err != nil {
				return err
			}
			if !d.IsDir() {
				return fmt.Errorf("%s is not a folder", root)
			}
		}
		if err != nil || !d.IsDir() {
			return nil
		}
		if d.Name() == ".git" {
			return fs.SkipDir // its parent looked at it
		}
		dotGit := filepath.Join(path, ".git")
		if _, err := os.Lstat(dotGit); err == nil {
			look(dotGit)
		} else if isBare(path) && look(path) {
			return fs.SkipDir
		}
		return nil
	})
	return found.repos, errors.Join(append(errs, err)...)
}

// isBare says whether path looks like a git directory, in either ref storage.
func isBare(path string) bool {
	for name, isDir := range map[string]bool{"HEAD": false, "objects": true, "refs": true} {
		info, err := os.Stat(filepath.Join(path, name))
		if err != nil || info.IsDir() != isDir {
			return false
		}
	}
	return true
}

// record writes the file for commonDir as rig's internal/repos does, leaving
// one that is there alone.
func record(dir, commonDir string) error {
	path := filepath.Join(dir, fileName(commonDir))
	if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	data, err := json.Marshal(struct {
		V         int    `json:"v"`
		CommonDir string `json:"commonDir"`
	}{1, commonDir})
	if err != nil {
		return err
	}
	// 0700, so rig login still accepts a rig dir made here.
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".tmp*") // mode 0600
	if err != nil {
		return err
	}
	_, werr := f.Write(append(data, '\n'))
	err = errors.Join(werr, f.Close())
	if err == nil {
		err = os.Rename(f.Name(), path)
	}
	if err != nil {
		_ = os.Remove(f.Name())
	}
	return err
}
