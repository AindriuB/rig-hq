package install

import (
	"os"
	"path/filepath"
	"syscall"
	"unsafe"
)

func init() { realPath = darwinRealPath }

// darwinRealPath resolves symlinks, then asks the kernel for the path's
// on-disk spelling (F_GETPATH), so ~/code/proj and ~/Code/proj hash alike.
func darwinRealPath(p string) (string, error) {
	r, err := filepath.EvalSymlinks(p)
	if err != nil {
		return "", err
	}
	f, err := os.Open(r)
	if err != nil {
		return "", err
	}
	defer f.Close()
	var buf [1024]byte // MAXPATHLEN
	if _, _, e := syscall.Syscall(syscall.SYS_FCNTL, f.Fd(), syscall.F_GETPATH, uintptr(unsafe.Pointer(&buf[0]))); e != 0 {
		return r, nil
	}
	n := 0
	for n < len(buf) && buf[n] != 0 {
		n++
	}
	if n == 0 {
		return r, nil
	}
	return string(buf[:n]), nil
}

// pcCaseSensitive is pathconf's _PC_CASE_SENSITIVE.
const pcCaseSensitive = 11

// diskCase asks pathconf about the names in dir.
func diskCase(dir string) Case {
	p, err := syscall.BytePtrFromString(dir)
	if err != nil {
		return CaseUnknown
	}
	r, _, e := syscall.Syscall(syscall.SYS_PATHCONF, uintptr(unsafe.Pointer(p)), pcCaseSensitive, 0)
	switch {
	case e != 0:
	case r == 0:
		return CaseIgnored
	case r == 1:
		return CaseKept
	}
	return CaseUnknown
}
