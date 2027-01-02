// Package machine holds the relay's per-machine settings, machine.json, and
// decides which repos may leave the machine. It makes no request and starts no
// process.
package machine

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"unicode/utf8"
)

// Version is the only machine.json version this relay reads.
const Version = 1

// File is machine.json. No field holds a token.
type File struct {
	V      int              `json:"v"`
	Rules  []Rule           `json:"rules,omitempty"`
	Stores map[string]Store `json:"stores,omitempty"`
	Repos  []Repo           `json:"repos,omitempty"`
}

// Store is the login store of one server.
type Store struct {
	Kind string `json:"kind"`
	File string `json:"file,omitempty"`
}

// Repo is the record for one git common directory and server.
type Repo struct {
	CommonDir   string `json:"commonDir"`
	Repo        string `json:"repo"`
	Server      string `json:"server"`
	On          bool   `json:"on"`
	Path        string `json:"path"`
	Remote      string `json:"remote"`
	Team        string `json:"team"`
	Account     string `json:"account"`
	Environment string `json:"environment"`
	ReviewHeads bool   `json:"reviewHeads"`
	// Move is "old", "moving" or "moved".
	Move string `json:"move"`
}

// Load reads the file at path; a missing file is empty. A damaged file, an
// unknown v and a path inside a git working tree are errors.
func Load(path string) (File, error) {
	target, err := resolve(path)
	if err != nil {
		return File{}, err
	}
	return read(target)
}

// Update applies fn to the file under an exclusive lock and writes it back
// (0600, temp file then rename). An error from fn writes nothing.
func Update(path string, fn func(*File) error) error {
	return withLocked(path, func(target string, f File) error {
		if err := fn(&f); err != nil {
			return err
		}
		// Never write a file that Load would refuse.
		if err := f.validate(); err != nil {
			return err
		}
		// The encoder stores invalid UTF-8 as U+FFFD, so an off record would no
		// longer match. Sprint copies every string field's bytes as they are.
		if !utf8.ValidString(fmt.Sprint(f)) {
			return fmt.Errorf("write %s: a name or path is not valid UTF-8", target)
		}
		var out bytes.Buffer
		enc := json.NewEncoder(&out)
		enc.SetIndent("", "  ")
		enc.SetEscapeHTML(false)
		if err := enc.Encode(f); err != nil {
			return err
		}
		return replace(target, out.Bytes())
	})
}

// WithLocked reads the current settings and excludes Update until fn returns.
// The callback must not call Update or wait for a pair lock.
func WithLocked(path string, fn func(File) error) error {
	return withLocked(path, func(_ string, f File) error { return fn(f) })
}

func withLocked(path string, fn func(string, File) error) error {
	target, err := resolve(path)
	if err != nil {
		return err
	}
	dir := filepath.Dir(target)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	unlock, err := lockFile(target + ".lock")
	if err != nil {
		return fmt.Errorf("lock %s: %w", target, err)
	}
	defer unlock()
	f, err := read(target)
	if err != nil {
		return err
	}
	return fn(target, f)
}

func read(path string) (File, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return File{V: Version}, nil
	}
	if err != nil {
		return File{}, fmt.Errorf("read %s: %w", path, err)
	}
	var f File
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&f); err != nil {
		return File{}, fmt.Errorf("parse %s: %w", path, err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return File{}, fmt.Errorf("parse %s: unexpected data after the first JSON value", path)
	}
	if err := f.validate(); err != nil {
		return File{}, fmt.Errorf("parse %s: %w", path, err)
	}
	return f, nil
}

// validate refuses what the decision cannot trust: an ignored deny rule would
// send a repo the user wanted kept.
func (f File) validate() error {
	if f.V != Version {
		return fmt.Errorf("unknown version %d", f.V)
	}
	for i, r := range f.Rules {
		if _, err := ParsePattern(r.Match); err != nil {
			return fmt.Errorf("rule %d: %w", i+1, err)
		}
		switch {
		case r.Action == ActionDeny:
		case r.Action != ActionAllow:
			return fmt.Errorf("rule %d: action %q is not allow or deny", i+1, r.Action)
		case r.Server == "" || r.Team == "":
			return fmt.Errorf("rule %d: an allow rule needs a server and a team", i+1)
		}
	}
	return nil
}

func replace(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".tmp")
	if err != nil {
		return err
	}
	_, werr := tmp.Write(data)
	if err := errors.Join(werr, tmp.Chmod(0o600), tmp.Sync(), tmp.Close()); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	return nil
}

// resolve follows symlinks at path, so a write goes to the target, and refuses
// a path or target inside a git working tree.
func resolve(path string) (string, error) {
	cur, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	for hops := 0; ; hops++ {
		dir, err := realDir(filepath.Dir(cur))
		if err != nil {
			return "", err
		}
		for d := dir; ; d = filepath.Dir(d) {
			if _, err := os.Lstat(filepath.Join(d, ".git")); err == nil {
				return "", fmt.Errorf("%s is inside a git working tree (%s); keep it outside any repository", path, d)
			}
			if d == filepath.Dir(d) {
				break
			}
		}
		cur = filepath.Join(dir, filepath.Base(cur))
		target, err := os.Readlink(cur)
		if err != nil {
			return cur, nil // not a symlink, or not there yet
		}
		if hops >= 40 {
			return "", fmt.Errorf("%s: too many levels of symbolic links", path)
		}
		if !filepath.IsAbs(target) {
			target = filepath.Join(dir, target)
		}
		cur = target
	}
}

// realDir resolves the symlinks of the longest existing part of dir.
func realDir(dir string) (string, error) {
	real, err := filepath.EvalSymlinks(dir)
	if err == nil {
		return real, nil
	}
	if !errors.Is(err, os.ErrNotExist) || dir == filepath.Dir(dir) {
		return "", err
	}
	parent, err := realDir(filepath.Dir(dir))
	if err != nil {
		return "", err
	}
	return filepath.Join(parent, filepath.Base(dir)), nil
}
