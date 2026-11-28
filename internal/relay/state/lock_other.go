//go:build !unix

package state

import "errors"

// Lock is not supported off unix.
func (d *Dir) Lock() (func() error, error) {
	return nil, errors.New("relay state: locking not supported on this OS")
}
