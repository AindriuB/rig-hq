// Package repos finds the repositories on this machine that use rig, from the
// files rig writes under ~/.rig/repos.
package repos

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

// TempRoots are the folders whose repositories are temporary.
var TempRoots = []string{os.TempDir(), "/tmp"}

// maxFile is far above what a path needs.
const maxFile = 1 << 16

// Repo is a repository, named by its git directory.
type Repo struct {
	CommonDir string
	Temporary bool
}

// Problem is a file that is kept but gives no repository.
type Problem struct{ File, Reason string }

// Listing is what the folder holds. Deleted and File are file paths.
type Listing struct {
	identities []os.FileInfo
	Repos      []Repo
	Deleted    []string
	Kept       []Problem
}

// List reads the folder of repository files at dir. A file that is empty or not
// JSON and over a minute old is deleted, so that rig writes it again.
func List(dir string, now time.Time) (Listing, error) {
	var l Listing
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return l, nil
	}
	if err != nil {
		return l, err
	}
	var found dirSet
	for _, e := range entries {
		name := e.Name()
		if b, err := hex.DecodeString(name); err != nil || len(b) != 8 {
			continue
		}
		file := filepath.Join(dir, name)
		keep := func(reason string) { l.Kept = append(l.Kept, Problem{file, reason}) }
		info, err := os.Lstat(file)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			keep(err.Error())
			continue
		}
		if !info.Mode().IsRegular() {
			keep("not a regular file")
			continue
		}
		data, err := readFile(file)
		if err != nil {
			keep(err.Error())
			continue
		}
		if !json.Valid(data) {
			if now.Sub(info.ModTime()) <= time.Minute {
				continue // it may still be being written
			}
			if err := os.Remove(file); err != nil {
				keep(err.Error())
			} else {
				l.Deleted = append(l.Deleted, file)
			}
			continue
		}
		var f struct {
			V         int    `json:"v"`
			CommonDir string `json:"commonDir"`
		}
		switch err := json.Unmarshal(data, &f); {
		case err != nil:
			keep(err.Error())
		case f.V != 1:
			keep(fmt.Sprintf("unknown version %d", f.V))
		case fileName(f.CommonDir) != name:
			keep("the name does not match its path")
		case !filepath.IsAbs(f.CommonDir):
			keep("the path is not absolute")
		default:
			if _, err := os.Stat(filepath.Join(f.CommonDir, "HEAD")); err != nil {
				keep("no git directory at " + f.CommonDir + ": " + err.Error())
				continue
			}
			found.add(f.CommonDir)
		}
	}
	l.Repos = found.repos
	l.identities = found.infos
	return l, nil
}

func readFile(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxFile+1))
	if err == nil && len(data) > maxFile {
		err = errors.New("too large")
	}
	return data, err
}

// fileName is the name rig gives the file of the git directory commonDir.
func fileName(commonDir string) string {
	sum := sha256.Sum256([]byte(commonDir))
	return hex.EncodeToString(sum[:8])
}

// dirSet keeps one Repo for each directory, however its path is spelled.
type dirSet struct {
	roots []os.FileInfo
	repos []Repo
	infos []os.FileInfo
}

func (s *dirSet) add(commonDir string) {
	info, err := os.Stat(commonDir)
	if err != nil {
		return
	}
	for _, o := range s.infos {
		if os.SameFile(o, info) {
			return
		}
	}
	if s.roots == nil {
		s.roots = []os.FileInfo{}
		for _, r := range TempRoots {
			if info, err := os.Stat(r); err == nil {
				s.roots = append(s.roots, info)
			}
		}
	}
	s.infos = append(s.infos, info)
	s.repos = append(s.repos, Repo{commonDir, temporary(commonDir, s.roots)})
}

// temporary says whether dir is under one of TempRoots, symlinks resolved.
func temporary(dir string, roots []os.FileInfo) bool {
	p, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return false
	}
	// Each ancestor is compared as a file, so letter case does not matter.
	for {
		if info, err := os.Stat(p); err == nil {
			for _, r := range roots {
				if os.SameFile(r, info) {
					return true
				}
			}
		}
		parent := filepath.Dir(p)
		if parent == p {
			return false
		}
		p = parent
	}
}

// Identities returns the distinct common directories observed by this listing.
func (l Listing) Identities() []os.FileInfo { return l.identities }
