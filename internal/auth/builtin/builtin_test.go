package builtin

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/AindriuB/rig-hq/internal/auth"
)

type fakeLookup struct {
	calls int
	got   string
	tok   Token
	err   error
}

func (f *fakeLookup) TokenByHash(_ context.Context, h string) (Token, error) {
	f.calls++
	f.got = h
	return f.tok, f.err
}

var t0 = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

func newAuth(l *fakeLookup) *Authenticator { return New(l, func() time.Time { return t0 }) }

func goodToken(t *testing.T) string {
	t.Helper()
	p, _, err := Generate()
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestGenerateShape(t *testing.T) {
	p, h, err := Generate()
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`^righq_pat_[A-Za-z0-9_-]{43}$`).MatchString(p) {
		t.Fatalf("bad shape %q", p)
	}
	if h != Hash(p) {
		t.Fatal("hash mismatch")
	}
}

func TestGenerateUnique(t *testing.T) {
	a, _, _ := Generate()
	b, _, _ := Generate()
	if a == b {
		t.Fatal("tokens equal")
	}
}

func TestHashVector(t *testing.T) {
	const want = "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"
	if got := Hash("abc"); got != want {
		t.Fatalf("got %s", got)
	}
}

func TestNewID(t *testing.T) {
	id := NewID()
	if !regexp.MustCompile(`^[0-9a-f]{32}$`).MatchString(id) || id == NewID() {
		t.Fatalf("bad id %q", id)
	}
}

func TestAuthenticateMalformed(t *testing.T) {
	for _, tok := range []string{"", "abc", "righq_pat_short", "righq_pat_" + strings.Repeat("a", 44), "other_" + strings.Repeat("a", 43), "righq_pat_" + strings.Repeat("!", 43)} {
		l := &fakeLookup{}
		_, err := newAuth(l).Authenticate(context.Background(), tok)
		if !errors.Is(err, auth.ErrInvalidToken) || l.calls != 0 {
			t.Errorf("%q: err=%v calls=%d", tok, err, l.calls)
		}
	}
}

func TestAuthenticateNotFound(t *testing.T) {
	l := &fakeLookup{err: ErrTokenNotFound}
	tok := goodToken(t)
	_, err := newAuth(l).Authenticate(context.Background(), tok)
	if !errors.Is(err, auth.ErrInvalidToken) || l.calls != 1 {
		t.Fatalf("err=%v calls=%d", err, l.calls)
	}
	if l.got != Hash(tok) {
		t.Fatalf("lookup got %q, want Hash(tok)", l.got)
	}
}

func TestAuthenticateRevoked(t *testing.T) {
	r := t0.Add(-time.Hour)
	l := &fakeLookup{tok: Token{ExpiresAt: t0.Add(time.Hour), RevokedAt: &r}}
	_, err := newAuth(l).Authenticate(context.Background(), goodToken(t))
	if !errors.Is(err, auth.ErrInvalidToken) {
		t.Fatal(err)
	}
}

func TestAuthenticateExpiredAtBoundary(t *testing.T) {
	l := &fakeLookup{tok: Token{ExpiresAt: t0}}
	_, err := newAuth(l).Authenticate(context.Background(), goodToken(t))
	if !errors.Is(err, auth.ErrInvalidToken) {
		t.Fatal(err)
	}
}

func TestAuthenticateOtherError(t *testing.T) {
	boom := errors.New("db down")
	l := &fakeLookup{err: boom}
	_, err := newAuth(l).Authenticate(context.Background(), goodToken(t))
	if !errors.Is(err, boom) || errors.Is(err, auth.ErrInvalidToken) {
		t.Fatal(err)
	}
}

func TestAuthenticateSuccess(t *testing.T) {
	l := &fakeLookup{tok: Token{ID: "id1", RealmID: 7, Subject: "bob", Scopes: []string{auth.ScopeRead}, ExpiresAt: t0.Add(time.Second)}}
	tok := goodToken(t)
	p, err := newAuth(l).Authenticate(context.Background(), tok)
	if err != nil {
		t.Fatal(err)
	}
	if l.got != Hash(tok) {
		t.Fatalf("lookup got %q, want Hash(tok)", l.got)
	}
	if p.Subject != "bob" || p.RealmID != 7 || p.Mode != "builtin" || p.TokenID != "id1" || !p.HasScope(auth.ScopeRead) {
		t.Fatalf("%+v", p)
	}
}

func TestValidateScopes(t *testing.T) {
	for _, s := range []string{auth.ScopeEventsWrite, auth.ScopeRead, auth.ScopeAdmin} {
		if err := ValidateScopes([]string{s}); err != nil {
			t.Errorf("%s: %v", s, err)
		}
	}
	for _, s := range [][]string{nil, {}, {"rig.write"}, {auth.ScopeRead, auth.ScopeRead}} {
		if ValidateScopes(s) == nil {
			t.Errorf("%v accepted", s)
		}
	}
}

func TestExpiryFor(t *testing.T) {
	got, err := ExpiryFor(t0, DefaultTTL)
	if err != nil || !got.Equal(t0.Add(DefaultTTL)) {
		t.Fatalf("%v %v", got, err)
	}
	for _, d := range []time.Duration{0, -time.Hour, 367 * 24 * time.Hour} {
		if _, err := ExpiryFor(t0, d); err == nil {
			t.Errorf("%v accepted", d)
		}
	}
	if _, err := ExpiryFor(t0, MaxTTL); err != nil {
		t.Error(err)
	}
}

func TestNoPlaintextInErrors(t *testing.T) {
	tok := goodToken(t)
	var errs []error
	for _, l := range []*fakeLookup{{err: ErrTokenNotFound}, {err: errors.New("db down")}, {tok: Token{}}} {
		_, err := newAuth(l).Authenticate(context.Background(), tok)
		errs = append(errs, err)
	}
	_, err := newAuth(&fakeLookup{}).Authenticate(context.Background(), tok[:20])
	errs = append(errs, err)
	for _, err := range errs {
		if err != nil && (strings.Contains(err.Error(), tok) || strings.Contains(err.Error(), tok[:20])) {
			t.Errorf("plaintext in %q", err)
		}
	}
}

func TestValidateScopesOrgCost(t *testing.T) {
	for _, s := range []string{"rig.events:write", "rig.read", "rig.read:org", "rig.cost:read", "rig.admin"} {
		if err := ValidateScopes([]string{s}); err != nil {
			t.Errorf("%q: %v", s, err)
		}
	}
	for _, s := range []string{"rig.read:all", "rig.cost:Read", "rig.cost", "rig.read:org "} {
		if err := ValidateScopes([]string{s}); err == nil {
			t.Errorf("%q accepted", s)
		}
	}
}

func TestValidateScopesWrite(t *testing.T) {
	all := []string{"rig.events:write", "rig.read", "rig.read:org", "rig.cost:read", "rig.admin"}
	for _, s := range []string{"rig.repos:register", "rig.teams:join", "rig.notices:write"} {
		if err := ValidateScopes([]string{s}); err != nil {
			t.Errorf("%q: %v", s, err)
		}
		if err := ValidateScopes(append([]string{s}, all...)); err != nil {
			t.Errorf("%q with existing: %v", s, err)
		}
	}
	for _, s := range []string{"rig.repos", "rig.teams", "rig.teams:Join", "rig.notices:Write", "rig.notices:write "} {
		if err := ValidateScopes([]string{s}); err == nil {
			t.Errorf("%q accepted", s)
		}
	}
}

func TestAuthenticateRepoKey(t *testing.T) {
	for _, key := range []string{"h/r", ""} {
		l := &fakeLookup{tok: Token{ID: "id1", Scopes: []string{auth.ScopeRead}, ExpiresAt: t0.Add(time.Second), RepoKey: key}}
		p, err := newAuth(l).Authenticate(context.Background(), goodToken(t))
		if err != nil || p.RepoKey != key {
			t.Fatalf("key %q: %+v, %v", key, p, err)
		}
	}
}

func TestInviteCode(t *testing.T) {
	re := regexp.MustCompile(`^rhqi_[A-Z2-7]{32}$`)
	seen := map[string]bool{}
	for i := 0; i < 1000; i++ {
		c, h, err := NewInviteCode()
		if err != nil || !re.MatchString(c) || len(c) != 37 || h != Hash(c) || !ValidInviteCode(c) {
			t.Fatalf("%q %q %v", c, h, err)
		}
		seen[c] = true
	}
	if len(seen) != 1000 {
		t.Fatalf("%d distinct", len(seen))
	}
}

func TestValidInviteCode(t *testing.T) {
	ok := "rhqi_" + strings.Repeat("A", 26)
	if !ValidInviteCode(ok) {
		t.Fatal("26 chars rejected")
	}
	for _, s := range []string{"rhqx_" + strings.Repeat("A", 26), "rhqi_" + strings.Repeat("a", 26), "rhqi_" + strings.Repeat("A", 25) + "0", "rhqi_" + strings.Repeat("A", 25) + "1", "rhqi_" + strings.Repeat("A", 25) + "8", "rhqi_" + strings.Repeat("A", 25)} {
		if ValidInviteCode(s) {
			t.Errorf("accepted %q", s)
		}
	}
}
