//go:build !unix

package relayconf

import "errors"

// lockFile is not supported off unix.
func lockFile(string) (func() error, error) {
	return nil, errors.New("relayconf: file locking not supported on this OS")
}
