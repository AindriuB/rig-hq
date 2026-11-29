//go:build !unix

package state

// syncDir is a no-op where directories cannot be fsynced.
func syncDir(string) error { return nil }
