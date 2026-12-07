package teamname

import (
	"strings"
	"testing"
)

func TestValid(t *testing.T) {
	cases := []struct {
		name string
		ok   bool
	}{
		{"", false},
		{"-a", false},
		{"A", false},
		{"a_b", false},
		{"a b", false},
		{"a", true},
		{"0", true},
		{"a-b", true},
		{"a-", true},
		{"0x", true},
		{strings.Repeat("a", 63), true},
		{strings.Repeat("a", 64), false},
	}
	for _, c := range cases {
		err := Valid(c.name)
		if (err == nil) != c.ok {
			t.Errorf("Valid(%q) = %v, want ok=%v", c.name, err, c.ok)
		}
	}
}
