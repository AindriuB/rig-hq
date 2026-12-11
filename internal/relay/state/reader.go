package state

import (
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Reader is a read-only view of one server's state in a clone. It does no I/O
// when opened and creates no file or directory.
type Reader struct {
	root string // <commonDir>/rig-relay
	dir  string // <root>/<hash>
}

// NewReader returns a view of the state Open would use for the same arguments.
func NewReader(commonDir, serverURL string) Reader {
	root, dir := layout(commonDir, serverURL)
	return Reader{root: root, dir: dir}
}

// CursorPath returns where the committed cursor lives.
func (r Reader) CursorPath() string { return filepath.Join(r.dir, "cursor") }

// CloneID returns the trimmed clone id. A blank file gives "", nil; a read
// error, including a missing file, comes back unwrapped from os.ReadFile.
func (r Reader) CloneID() (string, error) {
	b, err := os.ReadFile(filepath.Join(r.root, "clone-id"))
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(b)), nil
}

// LastAck returns the last acknowledgement time; false when it is missing,
// unreadable or unparsable.
func (r Reader) LastAck() (time.Time, bool) { return r.time("last_ack") }

// LastFail returns the last failure time; false when it is missing,
// unreadable or unparsable.
func (r Reader) LastFail() (time.Time, bool) { return r.time("last_fail") }

func (r Reader) time(name string) (time.Time, bool) {
	t, ok, err := readTimeFile(r.dir, name)
	return t, ok && err == nil
}
