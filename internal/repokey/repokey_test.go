package repokey

import (
	"strings"
	"testing"
)

func TestValid(t *testing.T) {
	for _, k := range []string{"github.com/acme/rig", "gitlab.example.com/a/b/c"} {
		t.Run("ok "+k, func(t *testing.T) {
			if err := Valid(k); err != nil {
				t.Fatal(err)
			}
		})
	}
	for name, c := range map[string]struct{ key, msg string }{
		"empty":         {"", "empty"},
		"too long":      {"h/" + strings.Repeat("a", 511), "over 512"},
		"bad utf8":      {"h/\xff", "UTF-8"},
		"control":       {"h/a\x01b", "control"},
		"nul":           {"h/a\x00b", "control"},
		"space":         {"h/a b", "whitespace"},
		"tab":           {"h/a\tb", "whitespace"},
		"no slash":      {"github.com", "no '/'"},
		"empty host":    {"/a/b", "host is empty"},
		"upper host":    {"GitHub.com/a/b", "upper-case"},
		"at in host":    {"u@github.com/a/b", "'@'"},
		"colon host":    {"github.com:22/a/b", "':'"},
		"dot git":       {"github.com/a/b.git", ".git"},
		"trailing /":    {"github.com/a/b/", "ends in '/'"},
		"empty segment": {"github.com/a//b", "empty segment"},
		"empty path":    {"github.com/", "ends in '/'"},
	} {
		t.Run("reject "+name, func(t *testing.T) {
			err := Valid(c.key)
			if err == nil || !strings.Contains(err.Error(), c.msg) {
				t.Fatalf("%q: %v", c.key, err)
			}
		})
	}
}
