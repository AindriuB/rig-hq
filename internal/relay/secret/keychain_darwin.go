//go:build darwin

package secret

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
)

// securityNotFound is the exit code security uses for a missing item.
const securityNotFound = 44

// Keychain returns the macOS Keychain store, reached through security(1).
func Keychain() (Store, error) { return keychain{}, nil }

type keychain struct{}

// Set passes the base64 encoded value on stdin to add-generic-password with a
// trailing -w, which makes security read the password from stdin. The value
// is in no argument and there is no command-line length cap.
func (keychain) Set(ctx context.Context, account, value string) error {
	if err := checkAccount(account); err != nil {
		return err
	}
	in := base64.StdEncoding.EncodeToString([]byte(value)) + "\n"
	if _, err := run(ctx, in, "security", "add-generic-password", "-U", "-s", Service, "-a", account, "-w"); err != nil {
		return fmt.Errorf("secret: keychain set: %w", err)
	}
	return nil
}

func (keychain) Get(ctx context.Context, account string) (string, error) {
	if err := checkAccount(account); err != nil {
		return "", err
	}
	out, err := run(ctx, "", "security", "find-generic-password", "-s", Service, "-a", account, "-w")
	if err != nil {
		if isNotFound(err) {
			return "", fmt.Errorf("%w: %s", ErrNotFound, account)
		}
		return "", fmt.Errorf("secret: keychain get: %w", err)
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(out)))
	if err != nil {
		return "", fmt.Errorf("secret: stored value is not valid: %w", err)
	}
	return string(raw), nil
}

func (keychain) Delete(ctx context.Context, account string) error {
	if err := checkAccount(account); err != nil {
		return err
	}
	_, err := run(ctx, "", "security", "delete-generic-password", "-s", Service, "-a", account)
	if err != nil && !isNotFound(err) {
		return fmt.Errorf("secret: keychain delete: %w", err)
	}
	return nil
}

func isNotFound(err error) bool {
	var ee *exitError
	return errors.As(err, &ee) && ee.Code == securityNotFound
}
