//go:build linux

package secret

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
)

// Keychain returns the Secret Service store, reached through secret-tool.
// It fails when secret-tool is not installed; it never falls back silently.
func Keychain() (Store, error) {
	if _, err := exec.LookPath("secret-tool"); err != nil {
		return nil, errors.New("secret: secret-tool is not installed; use --store file")
	}
	return keychain{}, nil
}

type keychain struct{}

// Set sends the value on stdin, which secret-tool store reads.
func (keychain) Set(ctx context.Context, account, value string) error {
	if err := checkAccount(account); err != nil {
		return err
	}
	if err := checkValue(value); err != nil {
		return err
	}
	if _, err := run(ctx, value, "secret-tool", "store", "--label="+Service, "service", Service, "account", account); err != nil {
		return fmt.Errorf("secret: keychain set: %w", err)
	}
	return nil
}

func (keychain) Get(ctx context.Context, account string) (string, error) {
	if err := checkAccount(account); err != nil {
		return "", err
	}
	out, err := run(ctx, "", "secret-tool", "lookup", "service", Service, "account", account)
	if err != nil {
		var ee *exitError
		// lookup exits 1 with no output when nothing matches.
		if errors.As(err, &ee) && ee.Code == 1 && strings.TrimSpace(string(out)) == "" && strings.TrimSpace(string(ee.Stderr)) == "" {
			return "", fmt.Errorf("%w: %s", ErrNotFound, account)
		}
		return "", fmt.Errorf("secret: keychain get: %w", err)
	}
	if strings.TrimSpace(string(out)) == "" {
		return "", fmt.Errorf("%w: %s", ErrNotFound, account)
	}
	return string(out), nil
}

func (keychain) Delete(ctx context.Context, account string) error {
	if err := checkAccount(account); err != nil {
		return err
	}
	if _, err := run(ctx, "", "secret-tool", "clear", "service", Service, "account", account); err != nil {
		return fmt.Errorf("secret: keychain delete: %w", err)
	}
	return nil
}
