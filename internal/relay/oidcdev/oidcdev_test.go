package oidcdev

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type fake struct {
	srv         *httptest.Server
	noDevice    bool
	badDevice   bool // device_authorization_endpoint is a number
	devForm     map[string][]string
	pollReplies []string // error codes in order; "" = success
	polls       atomic.Int32
	pollTimes   []time.Time
	refreshFn   func(form map[string][]string) (int, map[string]any)
	refreshes   atomic.Int32
	mu          sync.Mutex
}

func newFake(t *testing.T) *fake {
	f := &fake{}
	mux := http.NewServeMux()
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		d := map[string]any{
			"issuer": f.srv.URL, "authorization_endpoint": f.srv.URL + "/auth",
			"token_endpoint": f.srv.URL + "/token", "jwks_uri": f.srv.URL + "/jwks",
		}
		if f.badDevice {
			d["device_authorization_endpoint"] = 5
		} else if !f.noDevice {
			d["device_authorization_endpoint"] = f.srv.URL + "/device"
		}
		json.NewEncoder(w).Encode(d)
	})
	mux.HandleFunc("/device", func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		f.devForm = r.PostForm
		json.NewEncoder(w).Encode(map[string]any{
			"device_code": "dc", "user_code": "ABCD", "verification_uri": "https://v/x",
			"verification_uri_complete": "https://v/x?c=ABCD", "expires_in": 60, "interval": 1,
		})
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		w.Header().Set("Content-Type", "application/json")
		if r.PostForm.Get("grant_type") == "refresh_token" {
			f.refreshes.Add(1)
			code, body := f.refreshFn(r.PostForm)
			w.WriteHeader(code)
			json.NewEncoder(w).Encode(body)
			return
		}
		f.mu.Lock()
		n := int(f.polls.Add(1)) - 1
		f.pollTimes = append(f.pollTimes, time.Now())
		f.mu.Unlock()
		code := ""
		if n < len(f.pollReplies) {
			code = f.pollReplies[n]
		}
		if code != "" {
			w.WriteHeader(400)
			json.NewEncoder(w).Encode(map[string]any{"error": code})
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"access_token": "A1", "refresh_token": "R1", "expires_in": 3600})
	})
	return f
}

func fastUnit(t *testing.T) {
	old := intervalUnit
	intervalUnit = 20 * time.Millisecond
	t.Cleanup(func() { intervalUnit = old })
}

func (f *fake) cfg() Config { return Config{Issuer: f.srv.URL, ClientID: "relay"} }

func TestLoginPollsPendingAndSlowDown(t *testing.T) {
	fastUnit(t)
	f := newFake(t)
	f.pollReplies = []string{"authorization_pending", "slow_down", ""}
	var prompts int
	var uri, code string
	tok, err := Login(context.Background(), f.cfg(), func(u, c, _ string) { prompts++; uri, code = u, c })
	if err != nil {
		t.Fatal(err)
	}
	if prompts != 1 || uri != "https://v/x" || code != "ABCD" {
		t.Fatalf("prompt %d %q %q", prompts, uri, code)
	}
	if tok.Access != "A1" || tok.Refresh != "R1" || tok.Expiry.IsZero() {
		t.Fatalf("tokens %+v", tok)
	}
	// poll 3 follows slow_down: gap must be at least interval + 5 units = 6 units.
	if gap := f.pollTimes[2].Sub(f.pollTimes[1]); gap < 6*intervalUnit-5*time.Millisecond {
		t.Fatalf("slow_down gap %v", gap)
	}
}

func TestNoDeviceFlow(t *testing.T) {
	f := newFake(t)
	f.noDevice = true
	called := false
	_, err := Login(context.Background(), f.cfg(), func(string, string, string) { called = true })
	if !errors.Is(err, ErrNoDeviceFlow) || called {
		t.Fatalf("err=%v called=%v", err, called)
	}
}

func TestTerminalCodes(t *testing.T) {
	for _, c := range []string{"expired_token", "access_denied"} {
		t.Run(c, func(t *testing.T) {
			fastUnit(t)
			f := newFake(t)
			f.pollReplies = []string{c}
			_, err := Login(context.Background(), f.cfg(), nil)
			if err == nil || !strings.Contains(err.Error(), c) {
				t.Fatalf("err=%v", err)
			}
		})
	}
}

func TestLoginCancel(t *testing.T) {
	f := newFake(t)
	f.pollReplies = []string{"authorization_pending", "authorization_pending", "authorization_pending"}
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(100 * time.Millisecond); cancel() }()
	start := time.Now()
	_, err := Login(ctx, f.cfg(), nil) // 1 s interval
	if !errors.Is(err, context.Canceled) || time.Since(start) > 900*time.Millisecond {
		t.Fatalf("err=%v after %v", err, time.Since(start))
	}
}

func TestDefaultScopesAndClientID(t *testing.T) {
	fastUnit(t)
	f := newFake(t)
	if _, err := Login(context.Background(), f.cfg(), nil); err != nil {
		t.Fatal(err)
	}
	if got := f.devForm["scope"]; len(got) != 1 || got[0] != "rig.events:write offline_access" {
		t.Fatalf("scope %v", got)
	}
	if got := f.devForm["client_id"]; len(got) != 1 || got[0] != "relay" {
		t.Fatalf("client_id %v", got)
	}
}

func TestCustomScopes(t *testing.T) {
	fastUnit(t)
	f := newFake(t)
	c := f.cfg()
	c.Scopes = []string{"a", "b"}
	if _, err := Login(context.Background(), c, nil); err != nil {
		t.Fatal(err)
	}
	if f.devForm["scope"][0] != "a b" {
		t.Fatalf("scope %v", f.devForm["scope"])
	}
}

func okRefresh(form map[string][]string) (int, map[string]any) {
	return 200, map[string]any{"access_token": "A2", "refresh_token": "R2", "expires_in": 3600}
}

func TestTokenFreshDoesNotRefresh(t *testing.T) {
	f := newFake(t)
	f.refreshFn = okRefresh
	s := NewSource(f.cfg(), Tokens{Access: "A0", Refresh: "R0", Expiry: time.Now().Add(time.Hour)}, nil)
	a, err := s.Token(context.Background())
	if err != nil || a != "A0" || f.refreshes.Load() != 0 {
		t.Fatalf("a=%q err=%v n=%d", a, err, f.refreshes.Load())
	}
}

func TestTokenRefreshesNearExpiryAndPersistsFirst(t *testing.T) {
	f := newFake(t)
	f.refreshFn = okRefresh
	var persisted Tokens
	var order []string
	s := NewSource(f.cfg(), Tokens{Access: "A0", Refresh: "R0", Expiry: time.Now().Add(10 * time.Second)},
		func(_ context.Context, tk Tokens) error { persisted = tk; order = append(order, "persist"); return nil })
	a, err := s.Token(context.Background())
	order = append(order, "return")
	if err != nil || a != "A2" {
		t.Fatalf("a=%q err=%v", a, err)
	}
	if persisted.Access != "A2" || persisted.Refresh != "R2" || strings.Join(order, ",") != "persist,return" {
		t.Fatalf("persisted %+v order %v", persisted, order)
	}
}

func TestRefreshKeepsOldRefreshWhenNotRotated(t *testing.T) {
	f := newFake(t)
	f.refreshFn = func(map[string][]string) (int, map[string]any) {
		return 200, map[string]any{"access_token": "A2", "expires_in": 3600}
	}
	var persisted Tokens
	s := NewSource(f.cfg(), Tokens{Access: "A0", Refresh: "R0"}, func(_ context.Context, tk Tokens) error { persisted = tk; return nil })
	if err := s.Refresh(context.Background()); err != nil || persisted.Refresh != "R0" {
		t.Fatalf("err=%v %+v", err, persisted)
	}
}

func TestRefreshAlwaysRefreshes(t *testing.T) {
	f := newFake(t)
	f.refreshFn = okRefresh
	s := NewSource(f.cfg(), Tokens{Access: "A0", Refresh: "R0", Expiry: time.Now().Add(time.Hour)}, nil)
	if err := s.Refresh(context.Background()); err != nil || f.refreshes.Load() != 1 {
		t.Fatalf("err=%v n=%d", err, f.refreshes.Load())
	}
}

func TestInvalidGrantSaysLoginAgain(t *testing.T) {
	f := newFake(t)
	f.refreshFn = func(map[string][]string) (int, map[string]any) {
		return 400, map[string]any{"error": "invalid_grant"}
	}
	s := NewSource(f.cfg(), Tokens{Access: "A0", Refresh: "R0"}, nil)
	err := s.Refresh(context.Background())
	if err == nil || !strings.Contains(err.Error(), "rig-relay login") {
		t.Fatalf("err=%v", err)
	}
}

func TestConcurrentTokenSingleRefresh(t *testing.T) {
	f := newFake(t)
	f.refreshFn = func(m map[string][]string) (int, map[string]any) {
		time.Sleep(100 * time.Millisecond)
		return okRefresh(m)
	}
	s := NewSource(f.cfg(), Tokens{Access: "A0", Refresh: "R0", Expiry: time.Now().Add(time.Second)}, nil)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if a, err := s.Token(context.Background()); err != nil || a != "A2" {
				t.Errorf("a=%q err=%v", a, err)
			}
		}()
	}
	wg.Wait()
	if n := f.refreshes.Load(); n != 1 {
		t.Fatalf("refreshes=%d", n)
	}
}

func TestConcurrentRefreshSingleFlight(t *testing.T) {
	f := newFake(t)
	f.refreshFn = func(m map[string][]string) (int, map[string]any) {
		time.Sleep(100 * time.Millisecond)
		return okRefresh(m)
	}
	s := NewSource(f.cfg(), Tokens{Access: "A0", Refresh: "R0"}, nil)
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); _ = s.Refresh(context.Background()) }()
	}
	wg.Wait()
	if n := f.refreshes.Load(); n != 1 {
		t.Fatalf("refreshes=%d", n)
	}
}

func TestNoTokenInErrorsOrLogs(t *testing.T) {
	const sentinel = "SENTINEL-SECRET-TOKEN"
	var buf bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(prev) })
	f := newFake(t)
	f.refreshFn = func(map[string][]string) (int, map[string]any) {
		return 400, map[string]any{"error": "invalid_request", "access_token": sentinel, "refresh_token": sentinel, "error_description": sentinel}
	}
	s := NewSource(f.cfg(), Tokens{Access: sentinel, Refresh: sentinel}, nil)
	err := s.Refresh(context.Background())
	if err == nil || strings.Contains(err.Error(), sentinel) || strings.Contains(buf.String(), sentinel) {
		t.Fatalf("err=%v log=%q", err, buf.String())
	}
	f.refreshFn = func(map[string][]string) (int, map[string]any) { return 500, map[string]any{"x": sentinel} }
	if err := s.Refresh(context.Background()); err == nil || strings.Contains(err.Error(), sentinel) {
		t.Fatalf("err=%v", err)
	}
}

// AC1: a failed save never reaches the caller and is retried on the next call.
func TestPersistRetriedAfterFailure(t *testing.T) {
	var calls int
	failOnce := true
	src := NewSource(Config{}, Tokens{Access: "A2", Refresh: "R2", Expiry: time.Now().Add(time.Hour)}, func(context.Context, Tokens) error {
		calls++
		if failOnce {
			failOnce = false
			return errors.New("disk full")
		}
		return nil
	})
	src.dirty = true
	for i := 0; i < 2; i++ {
		if tok, err := src.Token(context.Background()); err != nil || tok != "A2" {
			t.Fatalf("got %q %v", tok, err)
		}
	}
	if calls != 2 {
		t.Fatalf("persist calls = %d, want 2", calls)
	}
}

// AC1: a refresh whose save fails still hands out the new access token.
func TestRefreshWithFailedSaveReturnsNewToken(t *testing.T) {
	f := newFake(t)
	f.refreshFn = func(m map[string][]string) (int, map[string]any) { return okRefresh(m) }
	var calls int
	s := NewSource(f.cfg(), Tokens{Access: "A0", Refresh: "R0", Expiry: time.Now().Add(time.Second)},
		func(context.Context, Tokens) error { calls++; return errors.New("disk full") })
	tok, err := s.Token(context.Background())
	if err != nil || tok == "" || tok == "A0" {
		t.Fatalf("got %q %v", tok, err)
	}
	if err := s.Refresh(context.Background()); err != nil {
		t.Fatalf("refresh: %v", err)
	}
}

// AC2: one warning per failure streak, again only after a success; no tokens in it.
func TestWarnOncePerFailureStreak(t *testing.T) {
	var buf bytes.Buffer
	fail := true
	s := NewSource(Config{}, Tokens{Access: "ACCESS-SECRET", Refresh: "REFRESH-SECRET", Expiry: time.Now().Add(time.Hour)},
		func(context.Context, Tokens) error {
			if fail {
				return errors.New("disk full")
			}
			return nil
		})
	s.Log = slog.New(slog.NewTextHandler(&buf, nil))
	s.dirty = true
	warns := func() int { return strings.Count(buf.String(), "level=WARN") }
	ctx := context.Background()
	_, _ = s.Token(ctx)
	_, _ = s.Token(ctx)
	if warns() != 1 || !strings.Contains(buf.String(), "disk full") {
		t.Fatalf("log %q", buf.String())
	}
	fail = false
	_, _ = s.Token(ctx)
	if !strings.Contains(buf.String(), "level=INFO") || warns() != 1 {
		t.Fatalf("log %q", buf.String())
	}
	fail, s.dirty = true, true
	_, _ = s.Token(ctx)
	if warns() != 2 {
		t.Fatalf("log %q", buf.String())
	}
	if strings.Contains(buf.String(), "SECRET") {
		t.Fatalf("token in log %q", buf.String())
	}
}

// AC3: Flush saves unsaved tokens once and returns the error; nothing unsaved, no call.
func TestFlush(t *testing.T) {
	var calls int
	s := NewSource(Config{}, Tokens{Access: "A", Refresh: "R"}, func(context.Context, Tokens) error {
		calls++
		return errors.New("disk full")
	})
	if err := s.Flush(context.Background()); err != nil || calls != 0 {
		t.Fatalf("clean flush err=%v calls=%d", err, calls)
	}
	s.dirty = true
	if err := s.Flush(context.Background()); err == nil || !strings.Contains(err.Error(), "disk full") || calls != 1 {
		t.Fatalf("err=%v calls=%d", err, calls)
	}
}

func TestTokenWaiterHonoursCtx(t *testing.T) {
	f := newFake(t)
	started, release := make(chan struct{}), make(chan struct{})
	f.refreshFn = func(m map[string][]string) (int, map[string]any) {
		close(started)
		<-release
		return okRefresh(m)
	}
	s := NewSource(f.cfg(), Tokens{Access: "A0", Refresh: "R0", Expiry: time.Now().Add(time.Second)}, nil)
	first := make(chan error, 1)
	go func() { _, err := s.Token(context.Background()); first <- err }()
	<-started
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if _, err := s.Token(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("waiter err=%v", err)
	}
	if err := s.Refresh(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("refresh waiter err=%v", err)
	}
	close(release)
	if err := <-first; err != nil {
		t.Fatalf("in-flight refresh: %v", err)
	}
	if n := f.refreshes.Load(); n != 1 {
		t.Fatalf("refreshes=%d", n)
	}
}

// A Refresh that queued behind a refresh whose save failed retries the save
// and still succeeds: the refresh itself worked.
func TestRefreshWaiterRetriesFailedPersist(t *testing.T) {
	f := newFake(t)
	started, release := make(chan struct{}), make(chan struct{})
	f.refreshFn = func(m map[string][]string) (int, map[string]any) {
		close(started)
		<-release
		return okRefresh(m)
	}
	var calls atomic.Int32
	s := NewSource(f.cfg(), Tokens{Access: "A0", Refresh: "R0", Expiry: time.Now().Add(time.Second)},
		func(context.Context, Tokens) error { calls.Add(1); return errors.New("disk full") })
	errs := make(chan error, 2)
	go func() { errs <- s.Refresh(context.Background()) }()
	<-started
	go func() { errs <- s.Refresh(context.Background()) }()
	time.Sleep(100 * time.Millisecond) // let the second caller queue on the lock
	close(release)
	for i := 0; i < 2; i++ {
		if err := <-errs; err != nil {
			t.Fatalf("err=%v", err)
		}
	}
	if n := calls.Load(); n != 2 {
		t.Fatalf("persist calls=%d, want 2", n)
	}
	if n := f.refreshes.Load(); n != 1 {
		t.Fatalf("refreshes=%d", n)
	}
}

func TestRefreshErrorsAreTyped(t *testing.T) {
	closed := httptest.NewServer(http.NotFoundHandler())
	deadURL := closed.URL
	closed.Close()
	reply := func(code int, body map[string]any) func(map[string][]string) (int, map[string]any) {
		return func(map[string][]string) (int, map[string]any) { return code, body }
	}
	for name, c := range map[string]struct {
		cfg     func(*fake) Config
		refresh string
		fn      func(map[string][]string) (int, map[string]any)
		want    error // nil: none of the three
	}{
		"no refresh token": {refresh: "", want: ErrNoRefreshToken},
		"invalid_grant":    {refresh: "R", fn: reply(400, map[string]any{"error": "invalid_grant"}), want: ErrRefreshRejected},
		"5xx with json":    {refresh: "R", fn: reply(503, map[string]any{"error": "server_error"}), want: ErrIssuerUnreachable},
		"5xx empty":        {refresh: "R", fn: reply(502, nil), want: ErrIssuerUnreachable},
		"discovery fails":  {cfg: func(*fake) Config { return Config{Issuer: deadURL, ClientID: "relay"} }, refresh: "R", want: ErrIssuerUnreachable},
		"invalid_client":   {refresh: "R", fn: reply(401, map[string]any{"error": "invalid_client"})},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFake(t)
			f.refreshFn = c.fn
			cfg := f.cfg()
			if c.cfg != nil {
				cfg = c.cfg(f)
			}
			err := NewSource(cfg, Tokens{Access: "A0", Refresh: c.refresh}, nil).Refresh(context.Background())
			if err == nil {
				t.Fatal("no error")

			}
			for _, k := range []error{ErrNoRefreshToken, ErrRefreshRejected, ErrIssuerUnreachable} {
				if got := errors.Is(err, k); got != (k == c.want) {
					t.Errorf("errors.Is(%v) = %v for %q", k, got, err)
				}
			}
		})
	}
}

func TestRefreshTransportFailureIsUnreachable(t *testing.T) {
	f := newFake(t)
	f.refreshFn = okRefresh
	cfg := f.cfg()
	cfg.HTTP = &http.Client{Transport: roundTripFn(func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, "/token") {
			return nil, errors.New("connection reset")
		}
		return http.DefaultTransport.RoundTrip(r)
	})}
	err := NewSource(cfg, Tokens{Access: "A0", Refresh: "R"}, nil).Refresh(context.Background())
	if !errors.Is(err, ErrIssuerUnreachable) {
		t.Fatalf("err=%v", err)
	}
}

type roundTripFn func(*http.Request) (*http.Response, error)

func (f roundTripFn) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// A refresh that fails any way but the three typed ones is "anything else":
// none of ErrNoRefreshToken, ErrRefreshRejected or ErrIssuerUnreachable.
func TestRefreshOutcomeEdges(t *testing.T) {
	type answer struct {
		status int
		body   string
	}
	for name, c := range map[string]struct {
		token  *answer // nil: the fake answers
		fn     func(map[string][]string) (int, map[string]any)
		bad    bool  // the discovery document types device_authorization_endpoint as a number
		cancel bool  // cancel the ctx as the token request goes out
		want   error // nil: none of the three
	}{
		"4xx with a non-json body":               {token: &answer{404, "<html>no</html>"}},
		"200 with a non-json body":               {token: &answer{200, "ok"}},
		"200 json without a token":               {fn: func(map[string][]string) (int, map[string]any) { return 200, map[string]any{"expires_in": 60} }},
		"plain 500":                              {fn: func(map[string][]string) (int, map[string]any) { return 500, nil }, want: ErrIssuerUnreachable},
		"discovery document does not decode":     {bad: true, want: ErrIssuerUnreachable},
		"ctx cancelled during the token request": {cancel: true},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFake(t)
			f.refreshFn = c.fn
			f.badDevice = c.bad
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			cfg := f.cfg()
			cfg.HTTP = &http.Client{Transport: roundTripFn(func(r *http.Request) (*http.Response, error) {
				reply := func(a answer) (*http.Response, error) {
					return &http.Response{StatusCode: a.status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(a.body)), Request: r}, nil
				}
				switch {
				case c.cancel && strings.HasSuffix(r.URL.Path, "/token"):
					cancel()
					return nil, errors.New("connection reset")
				case c.token != nil && strings.HasSuffix(r.URL.Path, "/token"):
					return reply(*c.token)
				}
				return http.DefaultTransport.RoundTrip(r)
			})}
			err := NewSource(cfg, Tokens{Access: "A0", Refresh: "R"}, nil).Refresh(ctx)
			if err == nil {
				t.Fatal("no error")

			}
			for _, k := range []error{ErrNoRefreshToken, ErrRefreshRejected, ErrIssuerUnreachable} {
				if got := errors.Is(err, k); got != (k == c.want) {
					t.Errorf("errors.Is(%v) = %v for %q", k, got, err)
				}
			}
		})
	}
}
