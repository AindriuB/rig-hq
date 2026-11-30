//go:build !unix

package secret

import "context"

// lockFile is a no-op off unix; the store's in-process mutex still applies.
func lockFile(context.Context, string) (func(), error) { return func() {}, nil }
