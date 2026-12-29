//go:build !unix

package machine

import "errors"

// lockFile is not supported off unix.
func lockFile(string) (func() error, error) {
	return nil, errors.New("machine: file locking not supported on this OS")
}
