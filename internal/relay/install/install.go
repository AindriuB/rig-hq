// Package install keeps one clone's relay running without a terminal.
//
// The platform-independent part lives here: the unit id, the command line, the
// path rules and a registry that platform files fill in init(). Linux's systemd
// user units are in systemd.go; another platform adds a file and calls Register.
package install

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
)

// Spec is everything a platform needs to install one clone's relay.
type Spec struct {
	Repo      string // canonical absolute repo path
	RigRelay  string // absolute path of the rig-relay binary
	Rig       string // absolute path of the rig binary
	Path      string // the installing shell's PATH
	Interval  string // --interval as given, loop mode only
	Timer     time.Duration
	Server    string
	Config    string
	Store     string
	StoreFile string
	// Environment is an explicit label, written as --environment; empty leaves
	// the hostname default to run.
	Environment string
	// CredentialAccount is written as --credential when non-empty.
	CredentialAccount string
}

// TimerMode reports whether the relay runs as a timer rather than a loop.
func (s Spec) TimerMode() bool { return s.Timer > 0 }

// Env is what a platform needs from the process, injectable in tests.
type Env struct {
	Getenv    func(string) string
	Stdout    io.Writer
	Stderr    io.Writer
	LingerDir string // directory holding one file per lingering user
}

// Platform writes and starts the service of one clone, as relays did before the
// one service for the machine; the move of those reads the files it writes.
type Platform interface {
	Install(ctx context.Context, s Spec, env Env) error
}

// Status says whether a service's file exists and whether it runs.
type Status struct{ Installed, Running bool }

var (
	regMu    sync.Mutex
	registry = map[string]Platform{}
)

// Register makes p the platform for goos. Platform files call it in init().
func Register(goos string, p Platform) {
	regMu.Lock()
	defer regMu.Unlock()
	registry[goos] = p
}

// For returns the platform for goos.
func For(goos string) (Platform, error) {
	regMu.Lock()
	defer regMu.Unlock()
	if p, ok := registry[goos]; ok {
		return p, nil
	}
	return nil, fmt.Errorf("install is not supported on %s", goos)
}

// ID is the first 12 hex characters of the sha256 of the canonical repo path.
func ID(repo string) string {
	sum := sha256.Sum256([]byte(repo))
	return hex.EncodeToString(sum[:])[:12]
}

// Resolve is p with its links resolved, also those whose target is gone, one
// element at a time: ".." goes up from where the links before it lead. It fails
// on a loop, on an element that cannot be read and on ".." after one that is no
// folder; the rest of p is then left as written, as cleaning it could name
// another folder.
func Resolve(p string) (string, bool) {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r, true
	}
	if !filepath.IsAbs(p) {
		return p, false
	}
	sep := string(filepath.Separator)
	vol := filepath.VolumeName(p)
	done := vol + sep
	rest := strings.Split(filepath.ToSlash(p[len(vol):]), "/")
	for links := 0; len(rest) > 0; {
		switch e := rest[0]; e {
		case "", ".":
		case "..":
			if fi, err := os.Lstat(done); err != nil || !fi.IsDir() {
				return done + sep + strings.Join(rest, sep), false
			}
			done = filepath.Dir(done)
		default:
			next := filepath.Join(done, e)
			fi, err := os.Lstat(next)
			if errors.Is(err, fs.ErrNotExist) || err == nil && fi.Mode()&fs.ModeSymlink == 0 {
				done = next
				break
			}
			var to string
			if err == nil {
				to, err = os.Readlink(next)
			}
			if err != nil || links == 40 {
				return done + sep + strings.Join(rest, sep), false
			}
			links++
			v := filepath.VolumeName(to)
			to = filepath.ToSlash(to[len(v):])
			if strings.HasPrefix(to, "/") {
				done = cmp.Or(v, filepath.VolumeName(done)) + sep
			}
			rest = append(strings.Split(to, "/"), rest[1:]...)
			continue
		}
		rest = rest[1:]
	}
	return done, true
}

// Abs is filepath.Abs, except that a path with ".." is resolved as the system
// resolves it, never cleaned: cleaning "link/.." can name another folder. On
// Windows the system cleans it too.
func Abs(p string) (string, error) {
	full := p
	if !filepath.IsAbs(p) {
		wd, err := os.Getwd()
		if err != nil {
			return "", err
		}
		full = wd + string(filepath.Separator) + p
	}
	if runtime.GOOS == "windows" || !slices.Contains(strings.Split(full, "/"), "..") {
		return filepath.Abs(p)
	}
	if r, ok := Resolve(full); ok {
		return r, nil
	}
	why := errors.New("a link or folder in it cannot be followed")
	var pe *fs.PathError
	if _, err := os.Stat(full); errors.As(err, &pe) {
		why = pe.Err
	}
	return "", fmt.Errorf("%q cannot be resolved: %w", p, why)
}

// CanonicalRepo makes p absolute and resolves symlinks. The repo must exist.
func CanonicalRepo(p string) (string, error) {
	abs, err := Abs(p)
	if err != nil {
		return "", err
	}
	if err := CheckPath(abs); err != nil {
		return "", err
	}
	r, err := realPath(abs)
	if err != nil {
		return "", err
	}
	return r, nil
}

// realPath resolves symlinks. On darwin an init replaces it with a version that
// also returns the on-disk spelling, because macOS volumes are case-insensitive
// by default and the unit id hashes the path.
var realPath = filepath.EvalSymlinks

// resolveNearest resolves symlinks in the nearest existing ancestor of abs and
// rejoins the missing tail, so a deleted clone hashes as it did while it existed.
func resolveNearest(abs string) string { return resolveWith(abs, realPath) }

func resolveWith(abs string, resolve func(string) (string, error)) string {
	tail := ""
	for cur := abs; ; {
		if r, err := resolve(cur); err == nil {
			return filepath.Join(r, tail)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return abs
		}
		tail = filepath.Join(filepath.Base(cur), tail)
		cur = parent
	}
}

// AbsRepo is CanonicalRepo for a repo that may have been deleted: when the path
// cannot be resolved it falls back to the absolute path.
func AbsRepo(p string) (string, error) {
	if r, err := CanonicalRepo(p); err == nil {
		return r, nil
	}
	abs, err := Abs(p)
	if err != nil {
		return "", err
	}
	if err := CheckPath(abs); err != nil {
		return "", err
	}
	return resolveNearest(abs), nil
}

// CheckPath refuses a path no unit file can carry.
func CheckPath(p string) error {
	if strings.ContainsFunc(p, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
		return fmt.Errorf("path %q has a control character", p)
	}
	return nil
}

// Args is the argument vector after the rig-relay binary: run --repo ...
func Args(s Spec) []string {
	a := []string{"run", "--repo", s.Repo, "--rig", s.Rig}
	if s.TimerMode() {
		a = append(a, "--once")
	} else if s.Interval != "" {
		a = append(a, "--interval", s.Interval)
	}
	for _, kv := range [][2]string{{"--server", s.Server}, {"--config", s.Config}, {"--store", s.Store}, {"--store-file", s.StoreFile}, {"--environment", s.Environment}} {
		if kv[1] != "" {
			a = append(a, kv[0], kv[1])
		}
	}
	if s.CredentialAccount != "" {
		a = append(a, "--credential", s.CredentialAccount)
	}
	return a
}

// writeFile writes data to path through a temporary file and a rename.
func writeFile(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmp.Name(), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
