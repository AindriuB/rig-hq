package onboard

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

type gateRecorder struct {
	requests []string
	fetches  int
	c        *Client
}

func newGateRecorder(t *testing.T, gate func(context.Context) (string, error)) *gateRecorder {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	g := &gateRecorder{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		g.requests = append(g.requests, r.Method+" "+r.URL.RequestURI()+" "+string(b))
		_, _ = io.WriteString(w, `{}`)
	}))
	t.Cleanup(srv.Close)
	g.c = &Client{Server: srv.URL, Gate: gate, Token: func(context.Context) (string, error) { g.fetches++; return "t", nil }}
	return g
}

func gatedCalls(c *Client) map[string]func() error {
	ctx := context.Background()
	return map[string]func() error{
		"me":       func() error { _, err := c.Me(ctx, "caller/repo"); return err },
		"register": func() error { _, err := c.Register(ctx, "team", "caller/repo"); return err },
		"join":     func() error { _, err := c.Join(ctx, "team"); return err },
		"mint":     func() error { _, err := c.MintServiceToken(ctx, "caller/repo", "clone"); return err },
	}
}

// AC2
func TestGateHeldOnboardingCallsSendNothing(t *testing.T) {
	denied := errors.New("denied")
	g := newGateRecorder(t, func(context.Context) (string, error) { return "", denied })
	for name, call := range gatedCalls(g.c) {
		if err := call(); !errors.Is(err, ErrHeld) || !errors.Is(err, denied) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if len(g.requests) != 0 || g.fetches != 0 {
		t.Fatalf("requests %q, %d token fetches", g.requests, g.fetches)
	}
}

// AC3
func TestGateKeyReplacesTheCallersOnOnboarding(t *testing.T) {
	g := newGateRecorder(t, func(context.Context) (string, error) { return "h/gated", nil })
	want := map[string]string{
		"me":       `GET /v1/me?repo=h%2Fgated `,
		"register": `POST /v1/repo-registrations {"repo":"h/gated","team":"team"}`,
		"join":     `POST /v1/join-requests {"team":"team"}`,
		"mint":     `POST /v1/relay-tokens {"clone_id":"clone","repo":"h/gated"}`,
	}
	for name, call := range gatedCalls(g.c) {
		g.requests = nil
		if err := call(); err != nil || len(g.requests) != 1 || g.requests[0] != want[name] {
			t.Errorf("%s: %q %v", name, g.requests, err)
		}
	}
}

// The calls that carry no repo name stay open, so a denied repo's token can be revoked.
func TestGateLeavesCallsWithoutARepoAlone(t *testing.T) {
	asked := 0
	g := newGateRecorder(t, func(context.Context) (string, error) { asked++; return "", errors.New("denied") })
	ctx := context.Background()
	_, err1 := g.c.Redeem(ctx, "code")
	_, err2 := g.c.Me(ctx, "")
	err3 := g.c.RevokeServiceToken(ctx, "id")
	if err1 != nil || err2 != nil || err3 != nil || asked != 0 || len(g.requests) != 3 {
		t.Fatalf("%v %v %v, asked %d, %q", err1, err2, err3, asked, g.requests)
	}
}

func TestGateOnboardingFollowsNoRedirect(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	requests := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		if r.URL.Path != "/elsewhere" {
			http.Redirect(w, r, "/elsewhere", http.StatusTemporaryRedirect)
		}
	}))
	defer srv.Close()
	c := &Client{
		Server: srv.URL,
		Gate:   func(context.Context) (string, error) { return "h/r", nil },
		Token:  func(context.Context) (string, error) { return "t", nil },
	}
	if _, err := c.Register(context.Background(), "team", "h/r"); err == nil || requests != 1 {
		t.Fatalf("%d requests, %v", requests, err)
	}
}
