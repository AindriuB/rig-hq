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

// maxCommandLine is the longest security -i command line Set will send.
const maxCommandLine = 2048

// Keychain returns the macOS Keychain store, reached through security(1).
func Keychain() (Store, error) { return keychain{}, nil }

type keychain struct{}

// quote wraps s for a security -i command line.
func quote(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
}

// Set writes the command to security's stdin so the value is never in an
// argument list. The value is base64 encoded to avoid any quoting.
func (keychain) Set(ctx context.Context, account, value string) error {
	if err := checkAccount(account); err != nil {
		return err
	}
	cmd := "add-generic-password -U -s " + Service + " -a " + quote(account) +
		" -w " + base64.StdEncoding.EncodeToString([]byte(value)) + "\n"
	// security -i reads a line buffer of about 4095 bytes and runs the
	// overflow as a separate command, so refuse anything near that.
	if len(cmd) > maxCommandLine {
		return fmt.Errorf("secret: keychain set: value is too large (command line over %d bytes)", maxCommandLine)
	}
	if _, err := run(ctx, cmd, "security", "-i"); err != nil {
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
