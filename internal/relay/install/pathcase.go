package install

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// Case is how a disk takes two spellings that differ in letter case only.
type Case int

const (
	CaseUnknown Case = iota // it cannot be told
	CaseIgnored             // one name
	CaseKept                // two names
)

// DiskCase answers for the names in dir, writing nothing; tests replace it.
var DiskCase = diskCase

// stat is os.Stat; a test replaces it for a disk it does not have.
var stat = os.Stat

// SameGone says whether a and b, resolved paths, name one folder that is not
// there: CaseIgnored that they do, CaseUnknown that it cannot be told, and
// CaseKept that they do not, or that one of them is there.
func SameGone(a, b string) Case {
	dirA, atA, restA, okA := nearest(a)
	_, atB, restB, okB := nearest(b)
	if !okA || !okB || a == b || !strings.EqualFold(restA, restB) || !os.SameFile(atA, atB) {
		return CaseKept
	}
	return DiskCase(dirA)
}

// nearest is the nearest existing folder above p and the rest of p. It is not ok
// when p is there, or when that cannot be told.
func nearest(p string) (dir string, at fs.FileInfo, rest string, ok bool) {
	if _, err := stat(p); !errors.Is(err, fs.ErrNotExist) {
		return "", nil, "", false
	}
	for {
		dir = filepath.Dir(p)
		if dir == p {
			return "", nil, "", false
		}
		rest = filepath.Join(filepath.Base(p), rest)
		at, err := stat(dir)
		if err == nil {
			return dir, at, rest, at.IsDir()
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return "", nil, "", false
		}
		p = dir
	}
}

// lookupCase looks up an entry of dir by its name in the other case. With no
// entry that has one, it cannot be told.
func lookupCase(dir string) Case {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return CaseUnknown
	}
	names := map[string]bool{}
	for _, e := range entries {
		names[e.Name()] = true
	}
	for name := range names {
		other := strings.Map(func(r rune) rune {
			if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' {
				return r ^ 0x20
			}
			return r
		}, name)
		if other == name {
			continue
		}
		if names[other] {
			return CaseKept
		}
		at, err := os.Lstat(filepath.Join(dir, name))
		if err != nil {
			return CaseUnknown
		}
		switch by, err := os.Lstat(filepath.Join(dir, other)); {
		case errors.Is(err, fs.ErrNotExist):
			return CaseKept
		case err == nil && os.SameFile(at, by):
			return CaseIgnored
		}
		return CaseUnknown
	}
	return CaseUnknown
}
