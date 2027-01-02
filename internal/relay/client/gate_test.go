package client_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/AindriuB/rig-hq/internal/relay/client"
)

// recorder keeps the repo key of every request it gets.
type recorder struct {
	mu    sync.Mutex
	repos []string
	reply func(n int, w http.ResponseWriter)
	srv   *httptest.Server
}

func newRecorder(t *testing.T) *recorder {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	r := &recorder{}
	r.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		var body struct {
			Source struct{ Repo string }
			Events []json.RawMessage
		}
		b, _ := io.ReadAll(q.Body)
		_ = json.Unmarshal(b, &body)
		r.mu.Lock()
		n := len(r.repos)
		r.repos = append(r.repos, body.Source.Repo)
		r.mu.Unlock()
		if r.reply != nil {
			r.reply(n, w)
			return
		}
		fmt.Fprintf(w, `{"accepted":%d,"duplicates":0,"gaps":[]}`, len(body.Events))
	}))
	t.Cleanup(r.srv.Close)
	return r
}

type countingTokens struct{ fetches, refreshes int }

func (c *countingTokens) Token(context.Context) (string, error) { c.fetches++; return "t", nil }
func (c *countingTokens) Refresh(context.Context) error         { c.refreshes++; return nil }

var errDenied = errors.New("denied")

// gate returns k1, k2, ... for the first allow calls, then refuses.
func gate(allow int) func(context.Context) (string, error) {
	n := 0
	return func(context.Context) (string, error) {
		if n++; n > allow {
			return "", errDenied
		}
		return fmt.Sprintf("k%d", n), nil
	}
}

func items4() []client.Item {
	var out []client.Item
	for range 4 {
		out = append(out, client.Item{Event: []byte(`{}`)})
	}
	return out
}

func classOf(t *testing.T, err error) client.Class {
	t.Helper()
	var e *client.Error
	if !errors.As(err, &e) {
		t.Fatalf("not a client.Error: %v", err)
	}
	return e.Class
}

// AC1, AC3
func TestGateRefusalSendsNothingAndFetchesNoToken(t *testing.T) {
	r, tk := newRecorder(t), &countingTokens{}
	c := &client.Client{BaseURL: r.srv.URL, Tokens: tk, Gate: gate(0)}
	_, err := c.Post(context.Background(), client.Source{Repo: "caller"}, items4())
	if classOf(t, err) != client.Held || !errors.Is(err, errDenied) || len(r.repos) != 0 || tk.fetches != 0 {
		t.Fatalf("err %v, %d requests, %d token fetches", err, len(r.repos), tk.fetches)
	}
}

// AC1, AC3
func TestGateIsAskedForEachHalfOfASplit(t *testing.T) {
	for _, tc := range []struct {
		allow int
		keys  []string
	}{{99, []string{"k1", "k2", "k3", "k4", "k5", "k6", "k7"}}, {3, []string{"k1", "k2", "k3"}}} {
		r := newRecorder(t)
		sizes := []int{413, 413, 200, 200, 413, 200, 200}
		r.reply = func(n int, w http.ResponseWriter) {
			w.WriteHeader(sizes[n])
			fmt.Fprint(w, `{"accepted":1,"duplicates":0,"gaps":[]}`)
		}
		tk := &countingTokens{}
		c := &client.Client{BaseURL: r.srv.URL, Tokens: tk, Gate: gate(tc.allow)}
		_, err := c.Post(context.Background(), client.Source{Repo: "caller"}, items4())
		if !slices.Equal(r.repos, tc.keys) || tk.fetches != len(tc.keys) {
			t.Fatalf("allow %d: keys %v, %d fetches (%v)", tc.allow, r.repos, tk.fetches, err)
		}
		if tc.allow < 99 && classOf(t, err) != client.Held {
			t.Fatalf("got %v", err)
		}
	}
}

// AC1
func TestGateIsAskedAfterATokenRefresh(t *testing.T) {
	for _, tc := range []struct {
		allow, requests, refreshes int
	}{{9, 2, 1}, {1, 1, 0}, {2, 1, 1}} {
		r, tk := newRecorder(t), &countingTokens{}
		r.reply = func(n int, w http.ResponseWriter) {
			if n == 0 {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			fmt.Fprint(w, `{"accepted":0,"duplicates":0,"gaps":[]}`)
		}
		c := &client.Client{BaseURL: r.srv.URL, Tokens: tk, Gate: gate(tc.allow)}
		_, err := c.Post(context.Background(), client.Source{}, nil)
		if len(r.repos) != tc.requests || tk.refreshes != tc.refreshes || (err == nil) != (tc.requests == 2) {
			t.Fatalf("allow %d: %d requests, %d refreshes, %v", tc.allow, len(r.repos), tk.refreshes, err)
		}
	}
}

// A redirect is another request, which the gate has not been asked about.
func TestGatedClientFollowsNoRedirect(t *testing.T) {
	to := newRecorder(t)
	from := newRecorder(t)
	from.reply = func(_ int, w http.ResponseWriter) {
		w.Header().Set("Location", to.srv.URL)
		w.WriteHeader(http.StatusTemporaryRedirect)
	}
	c := &client.Client{BaseURL: from.srv.URL, Tokens: &countingTokens{}, Gate: gate(9)}
	if _, err := c.Post(context.Background(), client.Source{}, nil); err == nil || len(to.repos) != 0 {
		t.Fatalf("err %v, %d requests past the redirect", err, len(to.repos))
	}
}

// AC10
func TestGateForbiddenIsNotRefreshed(t *testing.T) {
	r, tk := newRecorder(t), &countingTokens{}
	r.reply = func(_ int, w http.ResponseWriter) { w.WriteHeader(http.StatusForbidden) }
	c := &client.Client{BaseURL: r.srv.URL, Tokens: tk}
	_, err := c.Post(context.Background(), client.Source{}, nil)
	if classOf(t, err) != client.Forbidden || tk.refreshes != 0 || len(r.repos) != 1 {
		t.Fatalf("%v, %d refreshes, %d requests", err, tk.refreshes, len(r.repos))
	}
}

// An ended context ends the gate call: nothing is sent, and it is not Held.
func TestGateCutShortByItsContextIsNotHeld(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	requests := 0
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { requests++ }))
	defer srv.Close()
	c := &client.Client{BaseURL: srv.URL, Gate: func(ctx context.Context) (string, error) {
		<-ctx.Done()
		return "", errors.New("git: signal: killed")
	}}
	expired, cancel := context.WithDeadline(context.Background(), time.Unix(0, 0))
	defer cancel()
	_, err := c.Post(expired, client.Source{}, nil)
	var ce *client.Error
	if !errors.As(err, &ce) || ce.Class == client.Held || !errors.Is(err, context.DeadlineExceeded) || requests != 0 {
		t.Fatalf("%v (cause %v), %d requests", err, errors.Unwrap(err), requests)
	}
}
