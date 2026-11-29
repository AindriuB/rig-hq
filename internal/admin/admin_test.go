package admin

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/AindriuB/rig-hq/internal/auth"
	"github.com/AindriuB/rig-hq/internal/auth/builtin"
	"github.com/AindriuB/rig-hq/internal/store/postgres"
	"github.com/AindriuB/rig-hq/internal/store/postgres/pgtest"
)

func TestParseTTL(t *testing.T) {
	for in, want := range map[string]time.Duration{
		"": builtin.DefaultTTL, "90d": 90 * 24 * time.Hour, "36h": 36 * time.Hour, "0": 0, "0d": 0,
	} {
		got, err := ParseTTL(in)
		if err != nil || got != want {
			t.Errorf("%q: %v %v", in, got, err)
		}
	}
	for _, in := range []string{"x", "d", "1.5d", "-", "400d"} {
		if _, err := ParseTTL(in); err == nil {
			t.Errorf("%q accepted", in)
		}
	}
}

func TestParseTTLBoundsDays(t *testing.T) {
	if got, err := ParseTTL("366d"); err != nil || got != builtin.MaxTTL {
		t.Fatalf("366d: %v %v", got, err)
	}
	for _, in := range []string{"367d", "213505d", "2147483647d"} {
		if d, err := ParseTTL(in); err == nil {
			t.Errorf("%q accepted as %v", in, d)
		}
	}
}

func TestStatus(t *testing.T) {
	now := time.Now()
	rev := now
	for _, c := range []struct {
		t    postgres.Token
		want string
	}{
		{postgres.Token{ExpiresAt: now.Add(time.Hour)}, "active"},
		{postgres.Token{ExpiresAt: now.Add(-time.Hour)}, "expired"},
		{postgres.Token{ExpiresAt: now.Add(time.Hour), RevokedAt: &rev}, "revoked"},
		{postgres.Token{ExpiresAt: now.Add(-time.Hour), RevokedAt: &rev}, "revoked"},
	} {
		if got := Status(c.t, now); got != c.want {
			t.Errorf("%v: %s", c.t, got)
		}
	}
}

func TestCreateListRevokeAndLookup(t *testing.T) {
	s := pgtest.New(t)
	ctx := context.Background()
	now := time.Now()
	c, err := CreateToken(ctx, s, now, "alice", "ci", []string{auth.ScopeRead}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	a := builtin.New(Lookup(s), time.Now)
	p, err := a.Authenticate(ctx, c.Plaintext)
	if err != nil || p.Subject != "alice" {
		t.Fatalf("%v %v", p, err)
	}
	rows, err := ListTokens(ctx, s, now)
	if err != nil || len(rows) != 1 || rows[0].Status != "active" || rows[0].ID != c.ID {
		t.Fatalf("%v %v", rows, err)
	}
	if err := RevokeToken(ctx, s, now, c.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Authenticate(ctx, c.Plaintext); !errors.Is(err, auth.ErrInvalidToken) {
		t.Fatal(err)
	}
	if err := RevokeToken(ctx, s, now, "nope"); !errors.Is(err, ErrUnknownToken) {
		t.Fatal(err)
	}
}

func TestLookupUnknownHash(t *testing.T) {
	s := pgtest.New(t)
	if _, err := Lookup(s).TokenByHash(context.Background(), "00"); !errors.Is(err, builtin.ErrTokenNotFound) {
		t.Fatal(err)
	}
}

func TestCreateRejectsBadInputWithoutWriting(t *testing.T) {
	s := pgtest.New(t)
	ctx := context.Background()
	now := time.Now()
	for name, f := range map[string]func() error{
		"unknown scope": func() error { _, e := CreateToken(ctx, s, now, "a", "", []string{"x"}, time.Hour); return e },
		"no scope":      func() error { _, e := CreateToken(ctx, s, now, "a", "", nil, time.Hour); return e },
		"ttl 0":         func() error { _, e := CreateToken(ctx, s, now, "a", "", []string{auth.ScopeRead}, 0); return e },
		"ttl 400d": func() error {
			_, e := CreateToken(ctx, s, now, "a", "", []string{auth.ScopeRead}, 400*24*time.Hour)
			return e
		},
		"no subject": func() error { _, e := CreateToken(ctx, s, now, "", "", []string{auth.ScopeRead}, time.Hour); return e },
	} {
		if err := f(); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	if rows, _ := ListTokens(ctx, s, now); len(rows) != 0 {
		t.Fatal(rows)
	}
}
