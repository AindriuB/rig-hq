package oidc_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/AindriuB/rig-hq/internal/auth"
	"github.com/AindriuB/rig-hq/internal/auth/oidc"
	"github.com/AindriuB/rig-hq/internal/auth/oidc/oidctest"
)

var now = time.Now()

func setup(t *testing.T, mod func(*oidc.Config)) (*oidctest.Issuer, *oidc.Authenticator) {
	t.Helper()
	iss := oidctest.NewIssuer(t)
	cfg := oidc.Config{Issuer: iss.URL(), Audiences: []string{"rig"}, RealmID: 7, HTTPClient: iss.Client(), Now: func() time.Time { return now }}
	if mod != nil {
		mod(&cfg)
	}
	a, err := oidc.New(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	return iss, a
}

func claims(iss *oidctest.Issuer, over map[string]any) map[string]any {
	c := map[string]any{"iss": iss.URL(), "sub": "u1", "aud": "rig", "exp": now.Add(time.Hour).Unix(), "iat": now.Unix(), "scope": "rig.read"}
	for k, v := range over {
		if v == nil {
			delete(c, k)
		} else {
			c[k] = v
		}
	}
	return c
}

func rejected(t *testing.T, a *oidc.Authenticator, tok string) {
	t.Helper()
	_, err := a.Authenticate(context.Background(), tok)
	if !errors.Is(err, auth.ErrInvalidToken) {
		t.Fatalf("err = %v, want ErrInvalidToken", err)
	}
}

func TestValid(t *testing.T) {
	iss, a := setup(t, nil)
	p, err := a.Authenticate(context.Background(), iss.Sign(claims(iss, nil)))
	if err != nil {
		t.Fatal(err)
	}
	if p.Subject != "u1" || p.RealmID != 7 || p.Mode != "oidc" || len(p.Scopes) != 1 {
		t.Fatalf("principal = %+v", p)
	}
}

func TestHomelabShape(t *testing.T) {
	iss, a := setup(t, nil)
	for name, scope := range map[string]any{
		"array":  []string{"rig.read", "rig.events:write"},
		"string": "rig.read rig.events:write",
	} {
		t.Run(name, func(t *testing.T) {
			c := map[string]any{"iss": iss.URL(), "sub": "u1", "aud": "rig", "nbf": now.Unix(), "exp": now.Add(time.Hour).Unix(), "iat": now.Unix(), "scope": scope}
			p, err := a.Authenticate(context.Background(), iss.Sign(c))
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(p.Scopes, []string{"rig.read", "rig.events:write"}) {
				t.Fatalf("scopes = %v", p.Scopes)
			}
		})
	}
}

func TestES256Accepted(t *testing.T) {
	iss, a := setup(t, nil)
	if _, err := a.Authenticate(context.Background(), iss.SignWith("ES256", claims(iss, nil))); err != nil {
		t.Fatal(err)
	}
}

func TestNotAJWS(t *testing.T) {
	_, a := setup(t, nil)
	rejected(t, a, "not-a-jwt")
}

func TestBadSignature(t *testing.T) {
	iss, a := setup(t, nil)
	tok := iss.Sign(claims(iss, nil))
	rejected(t, a, tok[:len(tok)-4]+"AAAA")
}

func TestBadAlgs(t *testing.T) {
	iss, a := setup(t, nil)
	rejected(t, a, iss.SignWith("none", claims(iss, nil)))
	rejected(t, a, iss.SignWith("HS256", claims(iss, nil)))
}

func TestWrongIssuer(t *testing.T) {
	iss, a := setup(t, nil)
	rejected(t, a, iss.Sign(claims(iss, map[string]any{"iss": "https://evil.example"})))
}

func TestExpiredAndNotBefore(t *testing.T) {
	iss, a := setup(t, nil)
	rejected(t, a, iss.Sign(claims(iss, map[string]any{"exp": now.Add(-time.Hour).Unix()})))
	rejected(t, a, iss.Sign(claims(iss, map[string]any{"nbf": now.Add(time.Minute).Unix()})))
}

func TestAudience(t *testing.T) {
	iss, a := setup(t, nil)
	rejected(t, a, iss.Sign(claims(iss, map[string]any{"aud": "other"})))
	rejected(t, a, iss.Sign(claims(iss, map[string]any{"aud": nil})))
	if _, err := a.Authenticate(context.Background(), iss.Sign(claims(iss, map[string]any{"aud": []string{"x", "rig"}}))); err != nil {
		t.Fatal(err)
	}
}

func TestClientIDs(t *testing.T) {
	iss, a := setup(t, func(c *oidc.Config) { c.ClientIDs = []string{"cli"} })
	rejected(t, a, iss.Sign(claims(iss, nil)))
	rejected(t, a, iss.Sign(claims(iss, map[string]any{"azp": "other"})))
	for _, k := range []string{"azp", "client_id"} {
		if _, err := a.Authenticate(context.Background(), iss.Sign(claims(iss, map[string]any{k: "cli"}))); err != nil {
			t.Fatalf("%s: %v", k, err)
		}
	}
}

func TestSubAndScope(t *testing.T) {
	iss, a := setup(t, nil)
	rejected(t, a, iss.Sign(claims(iss, map[string]any{"sub": ""})))
	rejected(t, a, iss.Sign(claims(iss, map[string]any{"scope": json.RawMessage("null")})))
	p, err := a.Authenticate(context.Background(), iss.Sign(claims(iss, map[string]any{"scope": nil})))
	if err != nil || len(p.Scopes) != 0 {
		t.Fatalf("p=%+v err=%v", p, err)
	}
}

func TestKeyRotation(t *testing.T) {
	iss, a := setup(t, nil)
	old := iss.Sign(claims(iss, nil))
	if _, err := a.Authenticate(context.Background(), old); err != nil {
		t.Fatal(err)
	}
	iss.RotateKey()
	if _, err := a.Authenticate(context.Background(), iss.Sign(claims(iss, nil))); err != nil {
		t.Fatalf("new key: %v", err)
	}
	rejected(t, a, old)
}

func TestUnreachableIssuer(t *testing.T) {
	const url = "http://127.0.0.1:1/realms/home"
	_, err := oidc.New(context.Background(), oidc.Config{Issuer: url})
	if err == nil || !strings.Contains(err.Error(), url) {
		t.Fatalf("err = %v", err)
	}
}

func TestGroupsAndTeamsIgnored(t *testing.T) {
	iss, a := setup(t, nil)
	p, err := a.Authenticate(context.Background(), iss.Sign(claims(iss, map[string]any{"groups": []string{"admins"}, "teams": []string{"t1"}})))
	if err != nil || len(p.Teams) != 0 {
		t.Fatalf("p=%+v err=%v", p, err)
	}
}

func unavailable(t *testing.T, a *oidc.Authenticator, tok string) {
	t.Helper()
	_, err := a.Authenticate(context.Background(), tok)
	if !errors.Is(err, oidc.ErrUnavailable) || errors.Is(err, auth.ErrInvalidToken) {
		t.Fatalf("err = %v, want ErrUnavailable only", err)
	}
}

func TestKeysUnavailable(t *testing.T) {
	for _, mode := range []string{"status", "garbage", "nokeys", "drop", "hang"} {
		t.Run(mode, func(t *testing.T) {
			iss := oidctest.NewIssuer(t)
			c := *iss.Client()
			c.Timeout = 300 * time.Millisecond
			a, err := oidc.New(context.Background(), oidc.Config{Issuer: iss.URL(), Audiences: []string{"rig"}, HTTPClient: &c, Now: func() time.Time { return now }})
			if err != nil {
				t.Fatal(err)
			}
			iss.BreakKeys(mode)
			ch := async(context.Background(), a, iss.Sign(claims(iss, nil)))
			select {
			case r := <-ch:
				wantUnavailable(t, r.err)
			case <-time.After(3 * time.Second):
				iss.FixKeys()
				t.Fatal("Authenticate did not return within its own deadline")
			}
		})
	}
}

func TestUnavailableMiddleware(t *testing.T) {
	iss, a := setup(t, nil)
	iss.BreakKeys("status")
	h := auth.Middleware(a)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	r := httptest.NewRequest("GET", "/", nil)
	r.Header.Set("Authorization", "Bearer "+iss.Sign(claims(iss, nil)))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	var body struct{ Code string }
	_ = json.NewDecoder(w.Body).Decode(&body)
	if w.Code != 503 || body.Code != "AUTH_UNAVAILABLE" || w.Header().Get("WWW-Authenticate") != "" {
		t.Fatalf("code=%d body=%+v hdr=%v", w.Code, body, w.Header())
	}
}

func TestEmptyConfigEntries(t *testing.T) {
	iss := oidctest.NewIssuer(t)
	for name, mod := range map[string]func(*oidc.Config){
		"client-trailing": func(c *oidc.Config) { c.ClientIDs = []string{"cli", ""} },
		"client-only":     func(c *oidc.Config) { c.ClientIDs = []string{""} },
		"audience":        func(c *oidc.Config) { c.Audiences = []string{"rig", ""} },
	} {
		t.Run(name, func(t *testing.T) {
			cfg := oidc.Config{Issuer: iss.URL(), Audiences: []string{"rig"}, HTTPClient: iss.Client()}
			mod(&cfg)
			if _, err := oidc.New(context.Background(), cfg); err == nil {
				t.Fatal("want error")
			}
		})
	}
}

func TestDefaultClientTimeout(t *testing.T) {
	iss := oidctest.NewIssuer(t)
	defer oidc.SetDefaultTimeout(200 * time.Millisecond)()
	a, err := oidc.New(context.Background(), oidc.Config{Issuer: iss.URL(), Audiences: []string{"rig"}, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	iss.BreakKeys("hang")
	ch := async(context.Background(), a, iss.Sign(claims(iss, nil)))
	start := time.Now()
	select {
	case r := <-ch:
		wantUnavailable(t, r.err)
		if time.Since(start) > 2*time.Second {
			t.Fatal("took too long")
		}
	case <-time.After(3 * time.Second):
		iss.FixKeys()
		t.Fatal("Authenticate did not return: default client has no timeout")
	}
}

// tamper alters the signature of a compact JWS without breaking its encoding.
func tamper(tok string) string {
	i := len(tok) - 10
	c := byte('A')
	if tok[i] == 'A' {
		c = 'B'
	}
	return tok[:i] + string(c) + tok[i+1:]
}

func clientWith(iss *oidctest.Issuer, d time.Duration) *http.Client {
	c := *iss.Client()
	c.Timeout = d
	return &c
}

func newWith(t *testing.T, iss *oidctest.Issuer, c *http.Client) *oidc.Authenticator {
	t.Helper()
	a, err := oidc.New(context.Background(), oidc.Config{Issuer: iss.URL(), Audiences: []string{"rig"}, RealmID: 7, HTTPClient: c, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func waitHits(t *testing.T, iss *oidctest.Issuer, n int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for iss.JWKSHits() < n {
		if time.Now().After(deadline) {
			t.Fatalf("hits = %d, want %d", iss.JWKSHits(), n)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

type result struct {
	p   auth.Principal
	err error
}

func async(ctx context.Context, a *oidc.Authenticator, tok string) <-chan result {
	ch := make(chan result, 1)
	go func() {
		p, err := a.Authenticate(ctx, tok)
		ch <- result{p, err}
	}()
	return ch
}

func recv(t *testing.T, ch <-chan result) result {
	t.Helper()
	select {
	case r := <-ch:
		return r
	case <-time.After(10 * time.Second):
		t.Fatal("call did not return")
		return result{}
	}
}

func wantUnavailable(t *testing.T, err error) {
	t.Helper()
	if !errors.Is(err, oidc.ErrUnavailable) || errors.Is(err, auth.ErrInvalidToken) {
		t.Fatalf("err = %v, want ErrUnavailable only", err)
	}
}

func wantInvalid(t *testing.T, err error) {
	t.Helper()
	if !errors.Is(err, auth.ErrInvalidToken) || errors.Is(err, oidc.ErrUnavailable) {
		t.Fatalf("err = %v, want ErrInvalidToken only", err)
	}
}

func TestColdOutageRejectsKeyIndependent(t *testing.T) {
	iss, a := setup(t, nil)
	iss.BreakKeys("status")
	toks := map[string]string{
		"not-jws":   "not-a-jwt",
		"hs256":     iss.SignWith("HS256", claims(iss, nil)),
		"none":      iss.SignWith("none", claims(iss, nil)),
		"wrong-iss": iss.Sign(claims(iss, map[string]any{"iss": "https://evil.example"})),
		"expired":   iss.Sign(claims(iss, map[string]any{"exp": now.Add(-time.Hour).Unix()})),
		"nbf":       iss.Sign(claims(iss, map[string]any{"nbf": now.Add(time.Minute).Unix()})),
	}
	for name, tok := range toks {
		t.Run(name, func(t *testing.T) {
			_, err := a.Authenticate(context.Background(), tok)
			wantInvalid(t, err)
		})
	}
	if h := iss.JWKSHits(); h != 0 {
		t.Fatalf("hits = %d, want 0", h)
	}
}

func TestBadSigKnownKidNoFetch(t *testing.T) {
	iss, a := setup(t, nil)
	tok := iss.Sign(claims(iss, nil))
	if _, err := a.Authenticate(context.Background(), tok); err != nil {
		t.Fatal(err)
	}
	if iss.JWKSHits() != 1 {
		t.Fatalf("hits = %d", iss.JWKSHits())
	}
	_, err := a.Authenticate(context.Background(), tamper(tok))
	wantInvalid(t, err)
	iss.BreakKeys("status")
	_, err = a.Authenticate(context.Background(), tamper(tok))
	wantInvalid(t, err)
	if iss.JWKSHits() != 1 {
		t.Fatalf("hits = %d, want 1", iss.JWKSHits())
	}
}

func TestWaitersShareFailure(t *testing.T) {
	iss := oidctest.NewIssuer(t)
	a := newWith(t, iss, clientWith(iss, 5*time.Second))
	iss.BreakKeys("status")
	iss.SlowBody(300 * time.Millisecond)
	tok := iss.Sign(claims(iss, nil))
	ca := async(context.Background(), a, tok)
	waitHits(t, iss, 1)
	time.Sleep(100 * time.Millisecond)
	cb := async(context.Background(), a, tok)
	wantUnavailable(t, recv(t, ca).err)
	wantUnavailable(t, recv(t, cb).err)
	if iss.JWKSHits() != 1 {
		t.Fatalf("hits = %d, want 1", iss.JWKSHits())
	}
}

func TestNoCrossContamination(t *testing.T) {
	iss := oidctest.NewIssuer(t)
	a := newWith(t, iss, clientWith(iss, 5*time.Second))
	k1 := iss.Sign(claims(iss, nil))
	if _, err := a.Authenticate(context.Background(), k1); err != nil {
		t.Fatal(err)
	}
	iss.RotateKey()
	iss.BreakKeys("status")
	iss.SlowBody(300 * time.Millisecond)
	k2 := iss.Sign(claims(iss, nil))
	ca := async(context.Background(), a, k2)
	waitHits(t, iss, 2)
	_, err := a.Authenticate(context.Background(), tamper(k1))
	wantInvalid(t, err)
	_, err = a.Authenticate(context.Background(), iss.SignWith("RS256", claims(iss, map[string]any{"exp": now.Add(-time.Hour).Unix()})))
	wantInvalid(t, err)
	if _, err := a.Authenticate(context.Background(), k1); err != nil {
		t.Fatalf("valid cached token: %v", err)
	}
	wantUnavailable(t, recv(t, ca).err)
	_, err = a.Authenticate(context.Background(), tamper(k1))
	wantInvalid(t, err)
	if iss.JWKSHits() != 2 {
		t.Fatalf("hits = %d, want 2", iss.JWKSHits())
	}
}

func TestSlowBodySuccess(t *testing.T) {
	iss := oidctest.NewIssuer(t)
	a := newWith(t, iss, clientWith(iss, 5*time.Second))
	iss.SlowBody(300 * time.Millisecond)
	tok := iss.Sign(claims(iss, nil))
	ca := async(context.Background(), a, tok)
	waitHits(t, iss, 1)
	time.Sleep(100 * time.Millisecond)
	cb := async(context.Background(), a, tok)
	if r := recv(t, ca); r.err != nil {
		t.Fatal(r.err)
	}
	if r := recv(t, cb); r.err != nil {
		t.Fatal(r.err)
	}
	if iss.JWKSHits() != 1 {
		t.Fatalf("hits = %d, want 1", iss.JWKSHits())
	}
}

func TestRedirectedJWKS(t *testing.T) {
	iss := oidctest.NewIssuer(t)
	iss.RedirectJWKS()
	a := newWith(t, iss, iss.Client())
	k1 := iss.Sign(claims(iss, nil))
	if _, err := a.Authenticate(context.Background(), k1); err != nil {
		t.Fatal(err)
	}
	_, err := a.Authenticate(context.Background(), tamper(k1))
	wantInvalid(t, err)
	iss.RotateKey()
	if _, err := a.Authenticate(context.Background(), iss.Sign(claims(iss, nil))); err != nil {
		t.Fatal(err)
	}
	_, err = a.Authenticate(context.Background(), k1)
	wantInvalid(t, err)
}

func TestCallerDeadlineDuringFetch(t *testing.T) {
	iss := oidctest.NewIssuer(t)
	a := newWith(t, iss, clientWith(iss, 2*time.Second))
	iss.BreakKeys("hang")
	tok := iss.Sign(claims(iss, nil))
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	ca := async(ctx, a, tok)
	waitHits(t, iss, 1)
	time.Sleep(50 * time.Millisecond)
	cb := async(context.Background(), a, tok)
	ra := recv(t, ca)
	if time.Since(start) > time.Second {
		t.Fatalf("A took %v", time.Since(start))
	}
	wantUnavailable(t, ra.err)
	if !errors.Is(ra.err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want DeadlineExceeded", ra.err)
	}
	time.Sleep(150 * time.Millisecond)
	iss.FixKeys()
	if r := recv(t, cb); r.err != nil {
		t.Fatalf("B: %v", r.err)
	}
	if _, err := a.Authenticate(context.Background(), tok); err != nil {
		t.Fatal(err)
	}
	if iss.JWKSHits() != 1 {
		t.Fatalf("hits = %d, want 1", iss.JWKSHits())
	}
}

func TestNoStickyFailure(t *testing.T) {
	iss := oidctest.NewIssuer(t)
	a := newWith(t, iss, clientWith(iss, 5*time.Second))
	k1 := iss.Sign(claims(iss, nil))
	if _, err := a.Authenticate(context.Background(), k1); err != nil {
		t.Fatal(err)
	}
	iss.RotateKey()
	iss.BreakKeys("status")
	k2 := iss.Sign(claims(iss, nil))
	_, err := a.Authenticate(context.Background(), k2)
	wantUnavailable(t, err)
	if _, err := a.Authenticate(context.Background(), k1); err != nil {
		t.Fatalf("cached K1: %v", err)
	}
	iss.FixKeys()
	if _, err := a.Authenticate(context.Background(), k2); err != nil {
		t.Fatalf("K2: %v", err)
	}
	_, err = a.Authenticate(context.Background(), tamper(k2))
	wantInvalid(t, err)
	_, err = a.Authenticate(context.Background(), k1)
	wantInvalid(t, err)
}

func TestUnknownKidAfterRefetch(t *testing.T) {
	iss, a := setup(t, nil)
	k1 := iss.Sign(claims(iss, nil))
	iss.RotateKey()
	if _, err := a.Authenticate(context.Background(), iss.Sign(claims(iss, nil))); err != nil {
		t.Fatal(err)
	}
	if iss.JWKSHits() != 1 {
		t.Fatalf("hits = %d, want 1", iss.JWKSHits())
	}
	_, err := a.Authenticate(context.Background(), k1)
	wantInvalid(t, err)
	if iss.JWKSHits() != 2 {
		t.Fatalf("hits = %d, want 2", iss.JWKSHits())
	}
}

func TestHangReleasedOnClose(t *testing.T) {
	iss := oidctest.NewIssuer(t)
	iss.BreakKeys("hang")
	got := make(chan error, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, iss.URL()+"/jwks", nil)
		resp, err := iss.Client().Do(req)
		if err == nil {
			resp.Body.Close()
		}
		got <- err
	}()
	waitHits(t, iss, 1)
	closed := make(chan struct{})
	go func() { iss.Close(); close(closed) }()
	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		cancel()
		t.Fatal("Close did not return")
	}
	select {
	case <-got:
	case <-time.After(2 * time.Second):
		cancel()
		t.Fatal("GET did not return")
	}
	iss.Close()
}

func TestConcurrentCallsRace(t *testing.T) {
	iss := oidctest.NewIssuer(t)
	a := newWith(t, iss, clientWith(iss, 5*time.Second))
	tok := iss.Sign(claims(iss, nil))
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := a.Authenticate(context.Background(), tok); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
}

func scopeClaims(iss *oidctest.Issuer, over map[string]any) string {
	c := claims(iss, nil)
	delete(c, "scope")
	for k, v := range over {
		c[k] = v
	}
	return iss.Sign(c)
}

func TestScopeClaimShapes(t *testing.T) {
	iss, a := setup(t, nil)
	for _, tc := range []struct {
		name string
		over map[string]any
		want []string
	}{
		{"scp-string", map[string]any{"scp": "a b"}, []string{"a", "b"}},
		{"scp-array", map[string]any{"scp": []string{"a", "b"}}, []string{"a", "b"}},
		{"scope-wins-over-scp", map[string]any{"scope": "a", "scp": []string{"b"}}, []string{"a"}},
		{"scope-wins-over-bad-scp", map[string]any{"scope": []string{"a"}, "scp": 5}, []string{"a"}},
		{"empty-string", map[string]any{"scope": ""}, nil},
		{"empty-array", map[string]any{"scope": []string{}}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, err := a.Authenticate(context.Background(), scopeClaims(iss, tc.over))
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(p.Scopes, tc.want) {
				t.Fatalf("scopes = %#v, want %#v", p.Scopes, tc.want)
			}
		})
	}
}

func TestScopeRejectedShapes(t *testing.T) {
	iss, a := setup(t, nil)
	vals := map[string]any{
		"null":         json.RawMessage("null"),
		"number":       1,
		"bool":         true,
		"object":       map[string]string{"a": "b"},
		"non-string":   []any{"a", 1},
		"empty-string": []any{"a", ""},
	}
	for _, key := range []string{"scope", "scp"} {
		for name, v := range vals {
			t.Run(key+"-"+name, func(t *testing.T) {
				_, err := a.Authenticate(context.Background(), scopeClaims(iss, map[string]any{key: v}))
				wantInvalid(t, err)
			})
		}
	}
	t.Run("scope-null-beside-scp", func(t *testing.T) {
		_, err := a.Authenticate(context.Background(), scopeClaims(iss, map[string]any{"scope": json.RawMessage("null"), "scp": []string{"a"}}))
		wantInvalid(t, err)
	})
}

func TestDiscoveryJWKSURI(t *testing.T) {
	for _, tc := range []struct {
		name string
		doc  func(base string) map[string]any
		ok   bool
	}{
		{"absent", func(string) map[string]any { return nil }, false},
		{"empty", func(string) map[string]any { return map[string]any{"jwks_uri": ""} }, false},
		{"relative", func(string) map[string]any { return map[string]any{"jwks_uri": "/jwks"} }, false},
		{"ftp", func(string) map[string]any { return map[string]any{"jwks_uri": "ftp://127.0.0.1/jwks"} }, false},
		{"http-non-loopback", func(string) map[string]any { return map[string]any{"jwks_uri": "http://auth.example/jwks"} }, false},
		{"http-loopback", func(b string) map[string]any { return map[string]any{"jwks_uri": b + "/jwks"} }, true},
		{"https", func(string) map[string]any { return map[string]any{"jwks_uri": "https://auth.example/jwks"} }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var srv *httptest.Server
			srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				doc := map[string]any{"issuer": srv.URL, "authorization_endpoint": srv.URL + "/a", "token_endpoint": srv.URL + "/t"}
				for k, v := range tc.doc(srv.URL) {
					doc[k] = v
				}
				_ = json.NewEncoder(w).Encode(doc)
			}))
			defer srv.Close()
			_, err := oidc.New(context.Background(), oidc.Config{Issuer: srv.URL, Audiences: []string{"rig"}, HTTPClient: srv.Client()})
			if tc.ok {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), srv.URL) {
				t.Fatalf("err = %v, want error naming %s", err, srv.URL)
			}
		})
	}
}

// hopTransport answers host auth.example itself (any scheme) without dialing,
// recording each request's scheme and host, and sends every other host to other.
type hopTransport struct {
	mu    sync.Mutex
	seen  []string
	serve func(*http.Request) (*http.Response, error)
	other http.RoundTripper
}

func (h *hopTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	h.mu.Lock()
	h.seen = append(h.seen, r.URL.Scheme+"://"+r.URL.Host)
	h.mu.Unlock()
	if r.URL.Host == "auth.example" {
		return h.serve(r)
	}
	return h.other.RoundTrip(r)
}

func (h *hopTransport) count(host string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for _, s := range h.seen {
		if strings.HasSuffix(s, "://"+host) {
			n++
		}
	}
	return n
}

func TestJWKSRedirectHops(t *testing.T) {
	cases := []struct {
		name     string
		location func(*oidctest.Issuer) string
		check    func(t *testing.T, a *oidc.Authenticator, tok string, ht *hopTransport, iss *oidctest.Issuer)
	}{
		{"http hop refused", func(*oidctest.Issuer) string { return "http://auth.example/certs/" },
			func(t *testing.T, a *oidc.Authenticator, tok string, ht *hopTransport, _ *oidctest.Issuer) {
				_, err := a.Authenticate(context.Background(), tok)
				wantUnavailable(t, err)
				if n := ht.count("auth.example"); n != 0 {
					t.Fatalf("%d requests to auth.example", n)
				}
			}},
		{"https hop followed", func(*oidctest.Issuer) string { return "https://auth.example/certs/" },
			func(t *testing.T, a *oidc.Authenticator, tok string, ht *hopTransport, _ *oidctest.Issuer) {
				if _, err := a.Authenticate(context.Background(), tok); err != nil {
					t.Fatal(err)
				}
				if n := ht.count("auth.example"); n != 1 {
					t.Fatalf("%d requests to auth.example, want 1", n)
				}
			}},
		{"loop stops at 10", func(i *oidctest.Issuer) string { return i.URL() + "/away" },
			func(t *testing.T, a *oidc.Authenticator, tok string, _ *hopTransport, iss *oidctest.Issuer) {
				ch := async(context.Background(), a, tok)
				select {
				case r := <-ch:
					wantUnavailable(t, r.err)
				case <-time.After(3 * time.Second):
					t.Fatal("no result within 3s")
				}
				if n := iss.RedirectHits(); n != 10 {
					t.Fatalf("hops = %d, want 10", n)
				}
			}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			iss := oidctest.NewIssuer(t)
			iss2 := oidctest.NewIssuer(t)
			iss.RedirectJWKSTo(tc.location(iss))
			ht := &hopTransport{other: iss.Client().Transport}
			if ht.other == nil {
				ht.other = http.DefaultTransport
			}
			ht.serve = func(r *http.Request) (*http.Response, error) {
				r2 := r.Clone(r.Context())
				u, _ := r2.URL.Parse(iss2.URL() + "/jwks")
				r2.URL, r2.Host = u, ""
				tr := iss2.Client().Transport
				if tr == nil {
					tr = http.DefaultTransport
				}
				return tr.RoundTrip(r2)
			}
			client := &http.Client{Transport: ht, Timeout: time.Second}
			a := newWith(t, iss, client)
			signer := iss2
			if tc.name == "loop stops at 10" {
				signer = iss
			}
			tok := signer.Sign(claims(iss, nil))
			tc.check(t, a, tok, ht, iss)
			if client.CheckRedirect != nil {
				t.Fatal("supplied client CheckRedirect was set")
			}
		})
	}
}

func TestDiscoveryRedirectHops(t *testing.T) {
	cases := []struct {
		name    string
		loc     func(base string) string
		wantErr bool
		hosts   int
	}{
		{"http hop refused", func(string) string { return "http://auth.example/.well-known/openid-configuration" }, true, 0},
		{"https hop followed", func(string) string { return "https://auth.example/.well-known/openid-configuration" }, false, 1},
		{"loop stops at 10", func(b string) string { return b + "/.well-known/openid-configuration" }, true, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			hits := 0
			var srv *httptest.Server
			srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				hits++
				mu.Unlock()
				http.Redirect(w, r, tc.loc(srv.URL), http.StatusFound)
			}))
			defer srv.Close()
			ht := &hopTransport{other: http.DefaultTransport}
			ht.serve = func(r *http.Request) (*http.Response, error) {
				doc, _ := json.Marshal(map[string]any{"issuer": srv.URL, "jwks_uri": srv.URL + "/jwks"})
				return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}},
					Body: io.NopCloser(bytes.NewReader(doc)), Request: r}, nil
			}
			client := &http.Client{Transport: ht, Timeout: time.Second}
			type res struct{ err error }
			ch := make(chan res, 1)
			go func() {
				_, err := oidc.New(context.Background(), oidc.Config{Issuer: srv.URL, Audiences: []string{"rig"}, HTTPClient: client})
				ch <- res{err}
			}()
			select {
			case r := <-ch:
				if tc.wantErr {
					if r.err == nil || !strings.Contains(r.err.Error(), srv.URL) {
						t.Fatalf("err = %v, want error naming %s", r.err, srv.URL)
					}
				} else if r.err != nil {
					t.Fatal(r.err)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("New did not return within 3s")
			}
			if n := ht.count("auth.example"); n != tc.hosts {
				t.Fatalf("%d requests to auth.example, want %d", n, tc.hosts)
			}
			if tc.name == "loop stops at 10" {
				mu.Lock()
				defer mu.Unlock()
				if hits != 10 {
					t.Fatalf("server requests = %d, want 10", hits)
				}
			}
			if client.CheckRedirect != nil {
				t.Fatal("supplied client CheckRedirect was set")
			}
		})
	}
}
