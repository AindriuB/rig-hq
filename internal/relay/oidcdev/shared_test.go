package oidcdev

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

// login is a saved login shared by sources: a lock and a value.
type login struct {
	mu      sync.Mutex
	t       Tokens
	loadErr error
	saveErr error
	saves   int
	sem     chan struct{}
	// hung, when set, blocks loads and saves; each sends on stuck first.
	hung  chan struct{}
	stuck chan struct{}
}

func newLogin(t Tokens) *login { return &login{t: t, sem: make(chan struct{}, 1)} }

func (l *login) set(t Tokens) { l.mu.Lock(); defer l.mu.Unlock(); l.t = t }
func (l *login) get() Tokens  { l.mu.Lock(); defer l.mu.Unlock(); return l.t }

func (l *login) failSaves(err error) { l.mu.Lock(); defer l.mu.Unlock(); l.saveErr = err }
func (l *login) failLoads(err error) { l.mu.Lock(); defer l.mu.Unlock(); l.loadErr = err }

func (l *login) lock(ctx context.Context) (func(), error) {
	select {
	case l.sem <- struct{}{}:
		return func() { <-l.sem }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// free reports whether nothing holds the lock.
func (l *login) free() bool {
	select {
	case l.sem <- struct{}{}:
		<-l.sem
		return true
	default:
		return false
	}
}

// hang blocks every later load and save until its context ends or unhang is
// called. stuck receives when one blocks.
func (l *login) hang() (stuck <-chan struct{}, unhang func()) {
	l.mu.Lock()
	defer l.mu.Unlock()
	h := make(chan struct{})
	l.hung, l.stuck = h, make(chan struct{}, 1)
	return l.stuck, func() { close(h) }
}

// enter fails as a real store does once ctx has ended, and blocks while hung.
func (l *login) enter(ctx context.Context) error {
	l.mu.Lock()
	hung, stuck := l.hung, l.stuck
	l.mu.Unlock()
	if hung != nil {
		select {
		case stuck <- struct{}{}:
		default:
		}
		select {
		case <-hung:
		case <-ctx.Done():
		}
	}
	return ctx.Err()
}

// source returns a source that read the saved login as it is now.
func (l *login) source(f *fake) *Source {
	s := NewSource(f.cfg(), l.get(), func(ctx context.Context, t Tokens) error {
		if err := l.enter(ctx); err != nil {
			return err
		}
		l.mu.Lock()
		defer l.mu.Unlock()
		if l.saveErr != nil {
			return l.saveErr
		}
		l.saves++
		l.t = t
		return nil
	})
	s.Load = func(ctx context.Context) (Tokens, error) {
		if err := l.enter(ctx); err != nil {
			return Tokens{}, err
		}
		l.mu.Lock()
		defer l.mu.Unlock()
		return l.t, l.loadErr
	}
	s.RenewLock = l.lock
	s.RefusedWait = 200 * time.Millisecond
	return s
}

func stale(n string) Tokens {
	return Tokens{Access: "access-" + n, Refresh: "refresh-" + n, Expiry: time.Now().Add(time.Second)}
}

func valid(n string) Tokens {
	return Tokens{Access: "access-" + n, Refresh: "refresh-" + n, Expiry: time.Now().Add(time.Hour)}
}

// issue answers refresh n with login "n2", and records the refresh tokens sent.
func issue(f *fake, sent *[]string, refuse ...string) {
	var mu sync.Mutex
	f.refreshFn = func(form map[string][]string) (int, map[string]any) {
		mu.Lock()
		defer mu.Unlock()
		rt := form["refresh_token"][0]
		*sent = append(*sent, rt)
		for _, r := range refuse {
			if r == rt {
				return 400, map[string]any{"error": "invalid_grant"}
			}
		}
		return 200, map[string]any{"access_token": "access-new", "refresh_token": "refresh-new", "expires_in": 3600}
	}
}

func wantToken(t *testing.T, s *Source, want string) {
	t.Helper()
	got, err := s.Token(context.Background())
	if err != nil || got != want {
		t.Fatalf("Token = %q, %v, want %q", got, err, want)
	}
}

func wantSent(t *testing.T, sent []string, want ...string) {
	t.Helper()
	if strings.Join(sent, ",") != strings.Join(want, ",") {
		t.Fatalf("token requests %q, want %q", sent, want)
	}
}

func wantStored(t *testing.T, l *login, n string) {
	t.Helper()
	if got := l.get(); got.Access != "access-"+n || got.Refresh != "refresh-"+n {
		t.Fatalf("stored %+v, want login %s", got, n)
	}
}

func TestSharedLoginWaitForLockEndsWithContext(t *testing.T) {
	f := newFake(t)
	var sent []string
	issue(f, &sent)
	l := newLogin(stale("old"))
	s := l.source(f)
	release, _ := l.lock(context.Background())
	defer release()
	for name, call := range map[string]func(context.Context) error{
		"Token":   func(c context.Context) error { _, err := s.Token(c); return err },
		"Refresh": s.Refresh,
	} {
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		start := time.Now()
		err := call(ctx)
		cancel()
		if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "waiting for another process") {
			t.Errorf("%s = %v", name, err)
		}
		if d := time.Since(start); d > time.Second {
			t.Errorf("%s took %v", name, d)
		}
	}
	wantSent(t, sent)
}

func TestSharedLoginWaitLimit(t *testing.T) {
	f := newFake(t)
	l := newLogin(stale("old"))
	s := l.source(f)
	release, _ := l.lock(context.Background())
	defer release()
	// The limit holds both below the warning time and past it.
	for _, c := range []struct{ warn, limit time.Duration }{
		{10 * time.Second, 100 * time.Millisecond},
		{50 * time.Millisecond, 200 * time.Millisecond},
	} {
		s.WarnAfter, s.LockWait = c.warn, c.limit
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		start := time.Now()
		_, err := s.Token(ctx)
		cancel()
		if d := time.Since(start); d > time.Second {
			t.Errorf("warn %v, limit %v: took %v", c.warn, c.limit, d)
		}
		if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "gave up after") {
			t.Errorf("warn %v, limit %v: err = %v", c.warn, c.limit, err)
		}
	}
}

func TestSharedLoginWarnsOncePerLongWait(t *testing.T) {
	f := newFake(t)
	var sent []string
	issue(f, &sent)
	l := newLogin(stale("old"))
	s := l.source(f)
	s.WarnAfter = 50 * time.Millisecond
	var buf bytes.Buffer
	s.Log = slog.New(slog.NewTextHandler(&buf, nil))
	release, _ := l.lock(context.Background())
	time.AfterFunc(250*time.Millisecond, release)
	wantToken(t, s, "access-new")
	if n := strings.Count(buf.String(), "waiting for another process"); n != 1 {
		t.Fatalf("%d warnings: %s", n, buf.String())
	}
}

func TestSharedLoginRenewsWithoutALockItCannotTake(t *testing.T) {
	f := newFake(t)
	var sent []string
	issue(f, &sent)
	l := newLogin(stale("old"))
	s := l.source(f)
	s.RenewLock = func(context.Context) (func(), error) { return nil, errors.New("read-only file system") }
	var buf bytes.Buffer
	s.Log = slog.New(slog.NewTextHandler(&buf, nil))
	wantToken(t, s, "access-new")
	if err := s.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	wantSent(t, sent, "refresh-old", "refresh-new")
	wantStored(t, l, "new")
	if n := strings.Count(buf.String(), "renewing without it"); n != 1 {
		t.Fatalf("%d warnings: %s", n, buf.String())
	}
}

func TestSharedLoginUsesNewerValidStored(t *testing.T) {
	for name, call := range map[string]func(*Source) error{
		"expiring": func(s *Source) error { _, err := s.Token(context.Background()); return err },
		"401":      func(s *Source) error { return s.Refresh(context.Background()) },
	} {
		t.Run(name, func(t *testing.T) {
			f := newFake(t)
			var sent []string
			issue(f, &sent)
			l := newLogin(stale("old"))
			s := l.source(f)
			// A new login can be shorter than the one in memory.
			l.set(Tokens{Access: "access-other", Refresh: "refresh-other", Expiry: time.Now().Add(time.Minute)})
			if err := call(s); err != nil {
				t.Fatal(err)
			}
			wantToken(t, s, "access-other")
			wantSent(t, sent)
			wantStored(t, l, "other")
			if !l.free() {
				t.Error("lock still held")
			}
		})
	}
}

func TestSharedLoginRenewsNewerExpiredStored(t *testing.T) {
	f := newFake(t)
	var sent []string
	issue(f, &sent)
	l := newLogin(stale("old"))
	s := l.source(f)
	l.set(stale("other"))
	wantToken(t, s, "access-new")
	wantSent(t, sent, "refresh-other")
	wantStored(t, l, "new")
}

func TestSharedLoginRenewsFromMemory(t *testing.T) {
	for name, loadErr := range map[string]error{"not newer": nil, "missing or unreadable": errors.New("secret not found")} {
		t.Run(name, func(t *testing.T) {
			f := newFake(t)
			var sent []string
			issue(f, &sent)
			l := newLogin(stale("old"))
			s := l.source(f)
			l.failLoads(loadErr)
			wantToken(t, s, "access-new")
			wantSent(t, sent, "refresh-old")
			wantStored(t, l, "new")
			if !l.free() {
				t.Error("lock still held")
			}
		})
	}
}

func TestSharedLoginReplacedIsNeitherRenewedNorOverwritten(t *testing.T) {
	f := newFake(t)
	var sent []string
	issue(f, &sent)
	l := newLogin(stale("old"))
	s := l.source(f)
	l.failLoads(ErrLoginReplaced)
	if _, err := s.Token(context.Background()); !errors.Is(err, ErrLoginReplaced) {
		t.Fatalf("Token = %v", err)
	}
	if err := s.Refresh(context.Background()); !errors.Is(err, ErrLoginReplaced) {
		t.Fatalf("Refresh = %v", err)
	}
	wantSent(t, sent)
	wantStored(t, l, "old")
}

// An older relay takes no lock and saves only after the issuer has answered.
func TestSharedLoginRefusedThenNewerStored(t *testing.T) {
	for name, c := range map[string]struct {
		stored Tokens
		sent   []string
		want   string
	}{
		"valid":   {valid("other"), []string{"refresh-old"}, "other"},
		"expired": {stale("other"), []string{"refresh-old", "refresh-other"}, "new"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFake(t)
			var sent []string
			issue(f, &sent, "refresh-old")
			l := newLogin(stale("old"))
			s := l.source(f)
			s.RefusedWait = 3 * time.Second
			time.AfterFunc(400*time.Millisecond, func() { l.set(c.stored) })
			wantToken(t, s, "access-"+c.want)
			wantSent(t, sent, c.sent...)
			wantStored(t, l, c.want)
		})
	}
}

func TestSharedLoginRefusedStaysRefused(t *testing.T) {
	for name, c := range map[string]struct {
		newer bool
		sent  []string
	}{
		"not newer":     {false, []string{"refresh-old"}},
		"refused again": {true, []string{"refresh-old", "refresh-other"}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFake(t)
			var sent []string
			issue(f, &sent, "refresh-old", "refresh-other")
			l := newLogin(stale("old"))
			s := l.source(f)
			if c.newer {
				time.AfterFunc(50*time.Millisecond, func() { l.set(stale("other")) })
			}
			if _, err := s.Token(context.Background()); !errors.Is(err, ErrRefreshRejected) {
				t.Fatalf("err = %v", err)
			}
			wantSent(t, sent, c.sent...)
			want := "old"
			if c.newer {
				want = "other"
			}
			wantStored(t, l, want)
			if !l.free() {
				t.Error("lock still held")
			}
		})
	}
}

// A login written without the lock between the token request and the save wins.
func TestSharedLoginDropsRenewedForNewerStored(t *testing.T) {
	f := newFake(t)
	l := newLogin(stale("old"))
	f.refreshFn = func(map[string][]string) (int, map[string]any) {
		l.set(valid("other"))
		return 200, map[string]any{"access_token": "access-new", "refresh_token": "refresh-new", "expires_in": 3600}
	}
	s := l.source(f)
	wantToken(t, s, "access-other")
	wantStored(t, l, "other")
	if l.saves != 0 || !l.free() {
		t.Fatalf("saves %d, free %v", l.saves, l.free())
	}
}

// Another kind of credential written during the token request is kept.
func TestSharedLoginReplacedDuringRenewalIsNotOverwritten(t *testing.T) {
	f := newFake(t)
	l := newLogin(stale("old"))
	requests := 0
	f.refreshFn = func(map[string][]string) (int, map[string]any) {
		requests++
		l.set(valid("other"))
		l.failLoads(ErrLoginReplaced)
		return 200, map[string]any{"access_token": "access-new", "refresh_token": "refresh-new", "expires_in": 3600}
	}
	s := l.source(f)
	if _, err := s.Token(context.Background()); !errors.Is(err, ErrLoginReplaced) {
		t.Fatalf("Token = %v", err)
	}
	wantStored(t, l, "other")
	if requests != 1 || l.saves != 0 || !l.free() {
		t.Fatalf("requests %d, saves %d, free %v", requests, l.saves, l.free())
	}
}

func TestSharedLoginUnsavedKeepsLockAndSavesInBackground(t *testing.T) {
	f := newFake(t)
	var sent []string
	issue(f, &sent)
	l := newLogin(stale("old"))
	holder, other := l.source(f), l.source(f)
	holder.RetryEvery = 20 * time.Millisecond
	l.failSaves(errors.New("keychain locked"))
	wantToken(t, holder, "access-new")
	wantToken(t, holder, "access-new")
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	if _, err := other.Token(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("other = %v, want to wait", err)
	}
	wantSent(t, sent, "refresh-old")

	l.failSaves(nil) // no further call to holder
	deadline := time.Now().Add(2 * time.Second)
	for !l.free() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	wantStored(t, l, "new")
	wantToken(t, other, "access-new")
	wantSent(t, sent, "refresh-old")
}

func TestSharedLoginHungStoreStillHandsOutTheRenewedToken(t *testing.T) {
	f := newFake(t)
	var sent []string
	issue(f, &sent)
	l := newLogin(stale("old"))
	s := l.source(f)
	s.RetryEvery = 20 * time.Millisecond
	l.failSaves(errors.New("keychain locked"))
	wantToken(t, s, "access-new")
	stuck, unhang := l.hang()
	defer func() {
		unhang()
		_ = s.Flush(context.Background())
	}()
	<-stuck // the background save is blocked in the store
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	start := time.Now()
	got, err := s.Token(ctx)
	if d := time.Since(start); err != nil || got != "access-new" || d > 500*time.Millisecond {
		t.Fatalf("Token = %q, %v after %v", got, err, d)
	}
}

// The holder renews its unsaved login again from memory.
func TestSharedLoginUnsavedHolderRenewsAgain(t *testing.T) {
	f := newFake(t)
	var sent []string
	issue(f, &sent)
	l := newLogin(stale("old"))
	s := l.source(f)
	l.failSaves(errors.New("keychain locked"))
	wantToken(t, s, "access-new")
	if err := s.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	wantSent(t, sent, "refresh-old", "refresh-new")
	if l.free() {
		t.Error("lock released with an unsaved login")
	}
	if err := s.Flush(context.Background()); err == nil || !strings.Contains(err.Error(), "keychain locked") {
		t.Fatalf("Flush = %v", err)
	}
	if !l.free() {
		t.Error("lock held after Flush")
	}
}

func TestSharedLoginCancelDuringTokenRequestStillSaves(t *testing.T) {
	f := newFake(t)
	l := newLogin(stale("old"))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f.refreshFn = func(map[string][]string) (int, map[string]any) {
		cancel()
		time.Sleep(100 * time.Millisecond)
		return 200, map[string]any{"access_token": "access-new", "refresh_token": "refresh-new", "expires_in": 3600}
	}
	s := l.source(f)
	_, _ = s.Token(ctx)
	wantStored(t, l, "new")
}

func TestSharedLoginErrorsHideTokens(t *testing.T) {
	f := newFake(t)
	l := newLogin(stale("old"))
	f.refreshFn = func(map[string][]string) (int, map[string]any) {
		return 400, map[string]any{"error": "bad refresh-old access-old"}
	}
	err := l.source(f).Refresh(context.Background())
	if err == nil || !strings.Contains(err.Error(), "refresh failed") || strings.Contains(err.Error(), "-old") {
		t.Fatalf("err = %v", err)
	}
}

func TestSharedLoginTransportErrorHidesTokens(t *testing.T) {
	f := newFake(t)
	f.refreshFn = func(map[string][]string) (int, map[string]any) { return 200, nil }
	l := newLogin(stale("old"))
	s := l.source(f)
	s.cfg.HTTP = &http.Client{Transport: roundTripFn(func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, "/token") {
			return nil, errors.New("proxy rejected refresh-old")
		}
		return http.DefaultTransport.RoundTrip(r)
	})}
	err := s.Refresh(context.Background())
	if !errors.Is(err, ErrIssuerUnreachable) || strings.Contains(err.Error(), "refresh-old") {
		t.Fatalf("err = %v", err)
	}
}

// rig-relay login replaces the login while the holder still has an unsaved one.
func TestSharedLoginAdoptedStoredReplacesUnsaved(t *testing.T) {
	f := newFake(t)
	var sent []string
	issue(f, &sent)
	l := newLogin(stale("old"))
	s := l.source(f)
	l.failSaves(errors.New("keychain locked"))
	wantToken(t, s, "access-new")
	l.set(valid("other"))
	if err := s.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	wantToken(t, s, "access-other")
}

// renewed returns a shared source holding a renewed login it could not save.
func renewed(t *testing.T) (*login, *fake, *Source, *[]string) {
	t.Helper()
	f, l := newFake(t), newLogin(stale("1"))
	sent := &[]string{}
	issue(f, sent)
	s := l.source(f)
	s.RetryEvery = 20 * time.Millisecond
	l.failSaves(errors.New("the store is full"))
	if _, err := s.Token(context.Background()); err != nil {
		t.Fatal(err)
	}
	return l, f, s, sent
}

// A Retire that cannot save keeps the login, the lock and the background save.
func TestSharedLoginRetireKeepsAnUnsavedLogin(t *testing.T) {
	l, _, s, sent := renewed(t)
	// A failed Flush has let the lock and the background save go.
	if err := s.Flush(context.Background()); err == nil {
		t.Fatal("flushed")
	}
	// Another process holds the lock: nothing is saved over it.
	release, err := l.lock(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	l.failSaves(nil)
	if unsaved, err := s.Retire(context.Background()); !unsaved || err == nil || l.get().Refresh != "refresh-1" {
		t.Fatalf("lock held elsewhere: %v %v, saved %q", unsaved, err, l.get().Refresh)
	}
	release()
	l.failSaves(errors.New("the store is full: refresh-new"))
	unsaved, err := s.Retire(context.Background())
	if !unsaved || err == nil || strings.Contains(err.Error(), "refresh-new") {
		t.Fatalf("%v %v", unsaved, err)
	}
	if l.free() {
		t.Fatal("the renewal lock was released")
	}
	l.failSaves(nil)
	for end := time.Now().Add(2 * time.Second); !l.free(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("not saved in the background")
		}
	}
	if l.get().Refresh != "refresh-new" {
		t.Fatalf("saved %q", l.get().Refresh)
	}
	if unsaved, err := s.Retire(context.Background()); unsaved || err != nil {
		t.Fatalf("%v %v", unsaved, err)
	}
	if err := s.Refresh(context.Background()); !errors.Is(err, ErrRetired) || len(*sent) != 1 {
		t.Fatalf("a retired source renewed: %v %q", err, *sent)
	}
	if tok, err := s.Token(context.Background()); err != nil || tok != "access-new" {
		t.Fatalf("%q %v", tok, err)
	}
}

func TestSharedLoginRetireDropsAReplacedLogin(t *testing.T) {
	l, _, s, _ := renewed(t)
	l.failLoads(ErrLoginReplaced)
	if unsaved, err := s.Retire(context.Background()); unsaved || err != nil || !l.free() {
		t.Fatalf("%v %v, lock free %v", unsaved, err, l.free())
	}
}

func TestSharedLoginRetireWaitsForARenewal(t *testing.T) {
	f, l := newFake(t), newLogin(stale("1"))
	issue(f, &[]string{})
	s := l.source(f)
	stuck, unhang := l.hang()
	done := make(chan error)
	go func() { _, err := s.Token(context.Background()); done <- err }()
	<-stuck
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if unsaved, err := s.Retire(ctx); !unsaved || !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("%v %v", unsaved, err)
	}
	unhang()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
