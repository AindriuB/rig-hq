package admin

import (
	"context"
	"strings"
	"testing"
)

func TestTeamNameRule(t *testing.T) {
	for _, n := range []string{"a", "0", "core-team", "a-", strings.Repeat("a", 63)} {
		if err := ValidTeamName(n); err != nil {
			t.Errorf("%q rejected: %v", n, err)
		}
	}
	for _, n := range []string{"", "-a", "A", "a_b", "a b", "a.b", "é", strings.Repeat("a", 64)} {
		if err := ValidTeamName(n); err == nil {
			t.Errorf("%q accepted", n)
		}
	}
	if err := CreateTeam(context.Background(), nil, "Bad"); err == nil {
		t.Error("CreateTeam accepted a bad name")
	}
}

func TestValidSubject(t *testing.T) {
	for _, s := range []string{"a", "ann@example.com", strings.Repeat("x", 256)} {
		if err := ValidSubject(s); err != nil {
			t.Errorf("%q: %v", s, err)
		}
	}
	for _, s := range []string{"", strings.Repeat("x", 257), "a\nb", "a\x00"} {
		if err := ValidSubject(s); err == nil {
			t.Errorf("%q accepted", s)
		}
	}
}
