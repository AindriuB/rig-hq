// Package repokey checks the form of a rig repository key. The server checks
// the form; it does not normalise.
package repokey

import (
	"errors"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

// MaxLen is the longest accepted key in bytes.
const MaxLen = 512

// Valid returns nil when key is a lowercase host, "/", then a path with no
// ".git" suffix and no empty segment. The error names the rule broken.
func Valid(key string) error {
	switch {
	case key == "":
		return errors.New("repo key is empty")
	case len(key) > MaxLen:
		return fmt.Errorf("repo key is over %d bytes", MaxLen)
	case !utf8.ValidString(key):
		return errors.New("repo key is not valid UTF-8")
	}
	for _, r := range key {
		if unicode.IsControl(r) || unicode.IsSpace(r) {
			return errors.New("repo key contains a control character or whitespace")
		}
	}
	host, path, ok := strings.Cut(key, "/")
	if !ok {
		return errors.New("repo key has no '/' between host and path")
	}
	switch {
	case host == "":
		return errors.New("repo key host is empty")
	case strings.ContainsAny(host, "@:"):
		return errors.New("repo key host contains '@' or ':'")
	case host != strings.ToLower(host):
		return errors.New("repo key host has an upper-case letter")
	case strings.HasSuffix(path, ".git"):
		return errors.New("repo key path ends in .git")
	case strings.HasSuffix(key, "/"):
		return errors.New("repo key path ends in '/'")
	}
	for _, seg := range strings.Split(path, "/") {
		if seg == "" {
			return errors.New("repo key path has an empty segment")
		}
	}
	return nil
}
