package admin

import (
	"context"
	"strings"
	"testing"

	"github.com/AindriuB/rig-hq/internal/store/postgres/pgtest"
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

func TestRemovalMessagesNameSubjectRepoAndTeam(t *testing.T) {
	s := pgtest.New(t)
	ctx := context.Background()
	if err := CreateTeam(ctx, s, "core"); err != nil {
		t.Fatal(err)
	}
	err := RemoveMember(ctx, s, "core", "ann@example.com")
	if err == nil || err.Error() != `"ann@example.com" is not a member of team core: nothing to remove` {
		t.Fatalf("member: %v", err)
	}
	err = UnmapRepo(ctx, s, "core", "example.com/x")
	if err == nil || err.Error() != `repo "example.com/x" is not mapped to team core: nothing to remove` {
		t.Fatalf("repo: %v", err)
	}
}
