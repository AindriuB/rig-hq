package oidc_test

import (
	"context"
	"errors"
	"strings"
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
	p, err := a.Authenticate(context.Background(), iss.Sign(claims(iss, map[string]any{"scope": "rig.read rig.events:write"})))
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Scopes) != 2 || p.Scopes[0] != "rig.read" || p.Scopes[1] != "rig.events:write" {
		t.Fatalf("scopes = %v", p.Scopes)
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
	rejected(t, a, iss.Sign(claims(iss, map[string]any{"nbf": now.Add(time.Hour).Unix()})))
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
	rejected(t, a, iss.Sign(claims(iss, map[string]any{"scope": []string{"rig.read"}})))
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
