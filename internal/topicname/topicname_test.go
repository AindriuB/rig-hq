package topicname

import (
	"strings"
	"testing"
)

func TestValid(t *testing.T) {
	// 4 segments of 49 + 3 slashes = 199; pad one segment to reach 200.
	seg := strings.Repeat("a", 49)
	ok200 := seg + "/" + seg + "/" + seg + "/" + seg + "a"
	bad201 := ok200 + "a"
	if len(ok200) != 200 || len(bad201) != 201 {
		t.Fatalf("bad fixture lengths %d %d", len(ok200), len(bad201))
	}
	good := []string{"a", "dependencies/shared-sdk", "a/b/c/d", ok200}
	bad := []string{"", "A", "a/", "/a", "a//b", "a/b/c/d/e", bad201, "-a", "a/-b"}
	for _, n := range good {
		if err := Valid(n); err != nil {
			t.Errorf("Valid(%q) = %v, want nil", n, err)
		}
	}
	for _, n := range bad {
		if err := Valid(n); err == nil {
			t.Errorf("Valid(%q) = nil, want error", n)
		}
	}
}
