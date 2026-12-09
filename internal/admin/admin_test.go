package admin

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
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

func storeToken(t *testing.T, s *postgres.Store, repoKey string) string {
	t.Helper()
	plain, hash, err := builtin.Generate()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	err = s.CreateToken(context.Background(), postgres.Token{
		ID: builtin.NewID(), RealmID: auth.DefaultRealmID, Subject: "svc", Scopes: []string{auth.ScopeRead},
		Hash: hash, CreatedAt: now, ExpiresAt: now.Add(time.Hour), RepoKey: repoKey,
	})
	if err != nil {
		t.Fatal(err)
	}
	return plain
}

func TestLookupRepoKey(t *testing.T) {
	s := pgtest.New(t)
	ctx := context.Background()
	for _, want := range []string{"h/r", ""} {
		got, err := Lookup(s).TokenByHash(ctx, builtin.Hash(storeToken(t, s, want)))
		if err != nil || got.RepoKey != want {
			t.Errorf("want %q: %+v %v", want, got, err)
		}
	}
}

func TestLookupRepoKeyGuard(t *testing.T) {
	s := pgtest.New(t)
	a := builtin.New(Lookup(s), time.Now)
	bound, unbound := storeToken(t, s, "h/r"), storeToken(t, s, "")
	call := func(tok, pattern string) (int, bool, string) {
		var called bool
		var repo string
		next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			called = true
			if p, ok := auth.FromContext(r.Context()); ok {
				repo = p.RepoKey
			}
		})
		h := auth.Middleware(a)(auth.RepoGuard(pattern, next))
		r := httptest.NewRequest("GET", "/", nil)
		r.Header.Set("Authorization", "Bearer "+tok)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code, called, repo
	}
	for _, pat := range []string{"GET /v1/me", "POST /v1/repo-registrations"} {
		if code, called, _ := call(bound, pat); code != 403 || called {
			t.Errorf("%s: code=%d called=%v", pat, code, called)
		}
	}
	if code, called, repo := call(bound, "POST /v1/events"); code != 200 || !called || repo != "h/r" {
		t.Errorf("events: code=%d called=%v repo=%q", code, called, repo)
	}
	if code, called, _ := call(unbound, "GET /v1/me"); code != 200 || !called {
		t.Errorf("unbound: code=%d called=%v", code, called)
	}
}
