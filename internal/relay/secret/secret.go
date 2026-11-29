// Package secret stores the relay's credential, one opaque string per account.
//
// Keychain returns the operating system's store and File an explicit file
// store; neither is chosen for the caller, so a missing keychain is an error
// and never a silent fallback to a file. A value never appears in a
// subprocess argument vector.
package secret

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"
)

// Service is the keychain service name every entry is stored under.
const Service = "rig-relay"

// ErrNotFound reports that no secret is stored for the account.
var ErrNotFound = errors.New("secret not found")

// ErrUnsupported reports that no store exists for this operating system.
var ErrUnsupported = errors.New("secret store not supported on this OS")

// ErrEmptyValue reports that Set was given an empty value; secret-tool cannot
// tell an empty value from a missing one, so no store accepts it.
var ErrEmptyValue = errors.New("secret: empty value")

// waitDelay is how long run waits for a subprocess's pipes to close after the
// process exits or its context ends, so a stray child holding stdout cannot
// stall the call.
var waitDelay = 5 * time.Second

// commandTimeout bounds each keychain subprocess.
const commandTimeout = 30 * time.Second

// Store keeps one opaque value per account.
type Store interface {
	// Get returns the account's value, or ErrNotFound.
	Get(ctx context.Context, account string) (string, error)
	// Set stores the value, replacing any earlier one.
	Set(ctx context.Context, account, value string) error
	// Delete removes the account's value. A missing account is not an error.
	Delete(ctx context.Context, account string) error
}

// maxAccount is the longest account name, in bytes, any adapter accepts.
const maxAccount = 256

// checkAccount rejects an account name no adapter can carry safely.
func checkAccount(account string) error {
	if account == "" {
		return errors.New("secret: empty account")
	}
	if len(account) > maxAccount {
		return fmt.Errorf("secret: account is longer than %d bytes", maxAccount)
	}
	if strings.ContainsFunc(account, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
		return fmt.Errorf("secret: account %q has a control character", account)
	}
	if strings.HasPrefix(account, "-") {
		return errors.New("secret: account starts with -, which tools read as an option")
	}
	if strings.Contains(account, "#") {
		return errors.New("secret: account contains #, which is reserved for chunk items")
	}
	return nil
}

// checkValue rejects a value no adapter can store.
func checkValue(value string) error {
	if value == "" {
		return ErrEmptyValue
	}
	return nil
}

// exitError is a subprocess that ran and exited non-zero.
type exitError struct {
	Code   int
	Stderr []byte
	err    error
}

func (e *exitError) Error() string {
	msg := e.err.Error()
	if line, _, _ := strings.Cut(strings.TrimSpace(string(e.Stderr)), "\n"); line != "" {
		msg += ": " + line
	}
	return msg
}

func (e *exitError) Unwrap() error { return e.err }

// run executes name with args, an argument vector and never a shell.
func run(ctx context.Context, stdin string, name string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, commandTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	cmd.WaitDelay = waitDelay
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil && !errors.Is(err, exec.ErrWaitDelay) {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return out.Bytes(), &exitError{Code: ee.ExitCode(), Stderr: errb.Bytes(), err: fmt.Errorf("%s: %w", name, err)}
		}
		return out.Bytes(), fmt.Errorf("%s: %w", name, err)
	}
	return out.Bytes(), nil
}
