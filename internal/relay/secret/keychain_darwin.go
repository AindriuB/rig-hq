//go:build darwin

package secret

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// securityNotFound is the exit code security uses for a missing item.
const securityNotFound = 44

// maxCommandLine is the longest security -i command line Set will send;
// security -i reads a line buffer of about 4095 bytes and runs the overflow as
// a separate command, so stay well under it.
const maxCommandLine = 2048

// chunkSize is the most base64 characters one chunk item holds.
const chunkSize = 1024

// maxChunks bounds a value and every sweep over chunk items.
const maxChunks = 64

const headPrefix = "righq-chunks/1 "

// Keychain returns the macOS Keychain store, reached through security(1).
//
// A value is stored as base64 text split over chunk items "<account>#1" ...
// "<account>#<n>", plus a head item "<account>" that names n, the text length
// and its SHA-256. Every write goes through "security -i" on stdin, so no
// value is ever in an argument vector.
func Keychain() (Store, error) { return keychain{}, nil }

type keychain struct{}

// quote wraps s for a security -i command line.
func quote(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
}

func chunkName(account string, i int) string { return account + "#" + strconv.Itoa(i) }

// add writes one item with one security -i invocation.
func add(ctx context.Context, account, value string) error {
	line := "add-generic-password -U -s " + Service + " -a " + quote(account) + " -w " + quote(value) + "\n"
	if len(line) > maxCommandLine {
		return fmt.Errorf("secret: keychain set: command line over %d bytes", maxCommandLine)
	}
	if _, err := run(ctx, line, "security", "-i"); err != nil {
		return fmt.Errorf("secret: keychain set: %w", err)
	}
	return nil
}

func del(ctx context.Context, account string) error {
	_, err := run(ctx, "", "security", "delete-generic-password", "-s", Service, "-a", account)
	return err
}

func find(ctx context.Context, account string) (string, error) {
	out, err := run(ctx, "", "security", "find-generic-password", "-s", Service, "-a", account, "-w")
	if err != nil {
		return "", err
	}
	return strings.TrimSuffix(string(out), "\n"), nil
}

func (keychain) Set(ctx context.Context, account, value string) error {
	if err := checkAccount(account); err != nil {
		return err
	}
	text := base64.StdEncoding.EncodeToString([]byte(value))
	n := (len(text) + chunkSize - 1) / chunkSize
	if n > maxChunks {
		return fmt.Errorf("secret: keychain set: value needs %d chunks, over the limit of %d", n, maxChunks)
	}
	for i := 1; i <= n; i++ {
		part := text[(i-1)*chunkSize : min(i*chunkSize, len(text))]
		if err := add(ctx, chunkName(account, i), part); err != nil {
			return err
		}
	}
	sum := sha256.Sum256([]byte(text))
	head := fmt.Sprintf("%sn=%d len=%d sha256=%s", headPrefix, n, len(text), hex.EncodeToString(sum[:]))
	if err := add(ctx, account, head); err != nil {
		return err
	}
	for i := n + 1; i <= maxChunks; i++ {
		if err := del(ctx, chunkName(account, i)); err != nil {
			if isNotFound(err) {
				break
			}
			return fmt.Errorf("secret: keychain set: %w", err)
		}
	}
	return nil
}

// parseHead reads a head item.
func parseHead(head string) (n, length int, sum string, err error) {
	rest, ok := strings.CutPrefix(head, headPrefix)
	if !ok {
		return 0, 0, "", errors.New("secret: stored head is not a chunk head")
	}
	f := strings.Fields(rest)
	if len(f) != 3 {
		return 0, 0, "", errors.New("secret: stored head is malformed")
	}
	var vals [2]int
	for i, key := range []string{"n=", "len="} {
		v, ok := strings.CutPrefix(f[i], key)
		if !ok {
			return 0, 0, "", errors.New("secret: stored head is malformed")
		}
		if vals[i], err = strconv.Atoi(v); err != nil || vals[i] < 0 {
			return 0, 0, "", errors.New("secret: stored head is malformed")
		}
	}
	sum, ok = strings.CutPrefix(f[2], "sha256=")
	if !ok || vals[0] > maxChunks {
		return 0, 0, "", errors.New("secret: stored head is malformed")
	}
	return vals[0], vals[1], sum, nil
}

func (keychain) Get(ctx context.Context, account string) (string, error) {
	if err := checkAccount(account); err != nil {
		return "", err
	}
	head, err := find(ctx, account)
	if err != nil {
		if isNotFound(err) {
			return "", fmt.Errorf("%w: %s", ErrNotFound, account)
		}
		return "", fmt.Errorf("secret: keychain get: %w", err)
	}
	n, length, sum, err := parseHead(head)
	if err != nil {
		return "", err
	}
	var text strings.Builder
	for i := 1; i <= n; i++ {
		part, err := find(ctx, chunkName(account, i))
		if err != nil {
			if isNotFound(err) {
				return "", fmt.Errorf("secret: stored value for %s is incomplete: chunk %d is missing", account, i)
			}
			return "", fmt.Errorf("secret: keychain get: %w", err)
		}
		text.WriteString(part)
	}
	got := sha256.Sum256([]byte(text.String()))
	if text.Len() != length || hex.EncodeToString(got[:]) != sum {
		return "", fmt.Errorf("secret: stored value for %s does not match its head (length or SHA-256)", account)
	}
	raw, err := base64.StdEncoding.DecodeString(text.String())
	if err != nil {
		return "", fmt.Errorf("secret: stored value is not valid: %w", err)
	}
	return string(raw), nil
}

func (keychain) Delete(ctx context.Context, account string) error {
	if err := checkAccount(account); err != nil {
		return err
	}
	n := 0
	if head, err := find(ctx, account); err == nil {
		if hn, _, _, perr := parseHead(head); perr == nil {
			n = hn
		}
	}
	for i := 1; i <= maxChunks; i++ {
		if err := del(ctx, chunkName(account, i)); err != nil {
			if !isNotFound(err) {
				return fmt.Errorf("secret: keychain delete: %w", err)
			}
			if i > n {
				break
			}
		}
	}
	if err := del(ctx, account); err != nil && !isNotFound(err) {
		return fmt.Errorf("secret: keychain delete: %w", err)
	}
	return nil
}

func isNotFound(err error) bool {
	var ee *exitError
	return errors.As(err, &ee) && ee.Code == securityNotFound
}
