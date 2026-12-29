package secret

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// renewLocker is a store that can name the renewal lock file of an account.
type renewLocker interface {
	renewPath(hash string) (string, error)
}

// accountHash names an account in a file name.
func accountHash(account string) string {
	sum := sha256.Sum256([]byte(account))
	return hex.EncodeToString(sum[:])[:16]
}

// RenewLock waits until ctx ends for the lock that processes take, in turn, to
// renew the login stored under account, and returns what releases it. It is
// not the lock of Get and Set, which work while it is held. Off unix it locks
// nothing.
func RenewLock(ctx context.Context, st Store, account string) (func(), error) {
	if err := checkAccount(account); err != nil {
		return nil, err
	}
	l, ok := st.(renewLocker)
	if !ok {
		return nil, errors.New("secret: this store has no renewal lock")
	}
	path, err := l.renewPath(accountHash(account))
	if err != nil {
		return nil, fmt.Errorf("secret: renewal lock: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("secret: renewal lock: %w", err)
	}
	release, err := lockFile(ctx, path)
	if err != nil {
		return nil, fmt.Errorf("secret: lock %s: %w", path, err)
	}
	return release, nil
}

func (f *fileStore) renewPath(hash string) (string, error) {
	return f.path + ".renew-" + hash + ".lock", nil
}
