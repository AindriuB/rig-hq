// Package state holds the relay's durable state (clone id, per-server cursor
// and lock) in the clone's git common directory, never in the work tree.
package state

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base32"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// ErrLocked reports that another relay holds the lock for this server dir.
var ErrLocked = errors.New("relay state: locked by another process")

// Dir is the state directory for one server URL within one clone.
type Dir struct {
	root string // <commonDir>/rig-relay
	dir  string // <root>/<hash>
}

// Open creates the state directories (mode 0700) and records the server URL.
func Open(commonDir, serverURL string) (*Dir, error) {
	root, dir := layout(commonDir, serverURL)
	for _, p := range []string{root, dir} {
		if err := os.MkdirAll(p, 0o700); err != nil {
			return nil, err
		}
		if err := os.Chmod(p, 0o700); err != nil {
			return nil, err
		}
	}
	// Another process may already hold the lock. Never truncate its marker.
	if data, err := os.ReadFile(filepath.Join(dir, "server")); err != nil || string(data) != serverURL {
		if err := replaceFile(dir, "server", []byte(serverURL)); err != nil {
			return nil, err
		}
	}
	return &Dir{root: root, dir: dir}, nil
}

// ServerDir identifies an existing state directory by its on-disk name.
// A missing or damaged server marker must not hide a busy lock from new-id.
func ServerDir(commonDir, name string) (*Dir, bool) {
	if b, err := hex.DecodeString(name); err != nil || len(b) != 8 {
		return nil, false
	}
	root := filepath.Join(commonDir, "rig-relay")
	return &Dir{root: root, dir: filepath.Join(root, name)}, true
}

// Matches reports whether this is the directory for serverURL.
func (d *Dir) Matches(serverURL string) bool {
	_, path := layout(filepath.Dir(d.root), serverURL)
	return d.dir == path
}

// layout returns the state root and the per-server directory.
func layout(commonDir, serverURL string) (root, dir string) {
	root = filepath.Join(commonDir, "rig-relay")
	sum := sha256.Sum256([]byte(serverURL))
	return root, filepath.Join(root, hex.EncodeToString(sum[:])[:16])
}

// Path returns the server's state directory.
func (d *Dir) Path() string { return d.dir }

// CloneID returns the clone's stable id, creating it on first use.
func (d *Dir) CloneID() (string, error) {
	p := filepath.Join(d.root, "clone-id")
	for i := 0; i < 3; i++ {
		if b, err := os.ReadFile(p); err == nil {
			if id := strings.TrimSpace(string(b)); id != "" {
				return id, nil
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		raw := make([]byte, 16)
		if _, err := io.ReadFull(rand.Reader, raw); err != nil {
			return "", err
		}
		id := "c-" + strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(raw))[:26]
		tmp, err := os.CreateTemp(d.root, "clone-id.tmp")
		if err != nil {
			return "", err
		}
		_, werr := tmp.WriteString(id)
		var serr error
		if werr == nil {
			serr = tmp.Sync()
		}
		cerr := tmp.Close()
		if werr != nil || serr != nil || cerr != nil {
			os.Remove(tmp.Name())
			return "", errors.Join(werr, serr, cerr)
		}
		// Hard link fails if another process created it first: no overwrite.
		lerr := os.Link(tmp.Name(), p)
		os.Remove(tmp.Name())
		if lerr != nil && !errors.Is(lerr, os.ErrExist) {
			return "", lerr
		}
		if lerr == nil {
			if err := syncDir(d.root); err != nil {
				return "", err
			}
		}
	}
	return "", fmt.Errorf("relay state: cannot create clone id: %s is empty; delete it and retry", p)
}

// Saved reports whether a committed cursor exists. It writes nothing.
func (d *Dir) Saved() bool {
	_, err := os.Stat(d.cursor())
	return err == nil
}

func (d *Dir) cursor() string { return filepath.Join(d.dir, "cursor") }
func (d *Dir) next() string   { return filepath.Join(d.dir, "cursor.next") }

// Begin prepares a scratch cursor for rig to rewrite. fromStart is true when
// no committed cursor exists.
func (d *Dir) Begin() (string, bool, error) {
	if err := os.Remove(d.next()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", false, err
	}
	b, err := os.ReadFile(d.cursor())
	if errors.Is(err, os.ErrNotExist) {
		return d.next(), true, nil
	}
	if err != nil {
		return "", false, err
	}
	if err := os.WriteFile(d.next(), b, 0o600); err != nil {
		return "", false, err
	}
	return d.next(), false, nil
}

// Commit promotes the scratch cursor; a no-op when none exists.
func (d *Dir) Commit() error {
	f, err := os.OpenFile(d.next(), os.O_RDWR, 0)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	serr := f.Sync()
	cerr := f.Close()
	if serr != nil || cerr != nil {
		return errors.Join(serr, cerr)
	}
	if err := os.Rename(d.next(), d.cursor()); err != nil {
		return err
	}
	dh, err := os.Open(d.dir)
	if err != nil {
		return err
	}
	serr = dh.Sync()
	cerr = dh.Close()
	return errors.Join(serr, cerr)
}

// Abort discards the scratch cursor, leaving the committed one.
func (d *Dir) Abort() error { return removeIfExists(d.next()) }

// Reset discards both cursors so the next Begin reports fromStart.
func (d *Dir) Reset() error {
	return errors.Join(removeIfExists(d.cursor()), removeIfExists(d.next()))
}

func removeIfExists(p string) error {
	if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// WriteLastAck records when the server last acknowledged a batch.
func (d *Dir) WriteLastAck(t time.Time) error { return d.writeTime("last_ack", t) }

// LastAck returns the last acknowledgement time; false when none is recorded.
func (d *Dir) LastAck() (time.Time, bool, error) { return d.readTime("last_ack") }

// WriteLastFail records when a cycle last failed on the server or transport.
func (d *Dir) WriteLastFail(t time.Time) error { return d.writeTime("last_fail", t) }

// LastFail returns the last failure time; false when none is recorded.
func (d *Dir) LastFail() (time.Time, bool, error) { return d.readTime("last_fail") }

func (d *Dir) writeTime(name string, t time.Time) error {
	tmp, err := os.CreateTemp(d.dir, name+".tmp")
	if err != nil {
		return err
	}
	_, werr := tmp.WriteString(t.UTC().Format(time.RFC3339Nano))
	var serr error
	if werr == nil {
		serr = tmp.Sync()
	}
	cerr := tmp.Close()
	if err := errors.Join(werr, serr, cerr); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	if err := os.Rename(tmp.Name(), filepath.Join(d.dir, name)); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	return syncDir(d.dir)
}

func (d *Dir) readTime(name string) (time.Time, bool, error) {
	return readTimeFile(d.dir, name)
}

func readTimeFile(dir, name string) (time.Time, bool, error) {
	b, err := os.ReadFile(filepath.Join(dir, name))
	if errors.Is(err, os.ErrNotExist) {
		return time.Time{}, false, nil
	}
	if err != nil {
		return time.Time{}, false, err
	}
	t, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(string(b)))
	if err != nil {
		return time.Time{}, false, fmt.Errorf("relay state: %s: %w", name, err)
	}
	return t, true, nil
}
