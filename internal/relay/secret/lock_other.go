//go:build !unix

package secret

// lockFile is a no-op off unix; the store's in-process mutex still applies.
func lockFile(string) (func(), error) { return func() {}, nil }
