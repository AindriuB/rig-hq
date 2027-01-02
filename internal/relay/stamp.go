package relay

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// Paths are the files the stamps are taken from.
type Paths struct {
	CommonDir string // the git common directory
	Home      string
	Workflow  string // the workflow file in use; "" for a preset
}

// Stamps reads the three stamps.
func (p *Paths) Stamps() Stamps {
	in := func(name string) string { return filepath.Join(p.CommonDir, filepath.FromSlash(name)) }
	var log, packed, heads strings.Builder
	stampPath(&log, in("refs/rig"))
	stampPath(&log, in("refs/rig/tasks"))
	stampPath(&packed, in("packed-refs"))
	stampPath(&packed, in("reftable/tables.list"))
	stampTree(&heads, in("refs/heads"), 0)
	return Stamps{Log: log.String() + packed.String(), Heads: heads.String() + packed.String(), Settings: p.SettingsStamp()}
}

// SettingsStamp tracks workflow inputs without walking the Git refs.
func (p *Paths) SettingsStamp() string {
	var settings strings.Builder
	stampPath(&settings, p.Workflow)
	stampPath(&settings, filepath.Join(p.Home, ".rig", "config.json"))
	stampPath(&settings, filepath.Join(p.CommonDir, "config"))
	return settings.String()
}

// stampPath adds the modified time and size of path, following symlinks. A
// missing path is a value too.
func stampPath(b *strings.Builder, path string) {
	fi, err := os.Stat(path)
	if err != nil {
		b.WriteString("-;")
		return
	}
	b.WriteString(strconv.FormatInt(fi.ModTime().UnixNano(), 10))
	b.WriteByte('.')
	b.WriteString(strconv.FormatInt(fi.Size(), 10))
	b.WriteByte(';')
}

// stampTree adds every folder under and including dir. In a reftable repository
// refs/heads is a file, which is stamped as it is.
func stampTree(b *strings.Builder, dir string, depth int) {
	b.WriteString(dir)
	b.WriteByte('=')
	stampPath(b, dir)
	entries, err := os.ReadDir(dir)
	if err != nil || depth > 32 { // the limit ends a symlink loop
		return
	}
	for _, e := range entries {
		p := filepath.Join(dir, e.Name())
		isDir := e.IsDir()
		if e.Type()&os.ModeSymlink != 0 {
			fi, err := os.Stat(p)
			isDir = err == nil && fi.IsDir()
		}
		if isDir {
			stampTree(b, p, depth+1)
		}
	}
}
