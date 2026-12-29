package login

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AindriuB/rig-hq/internal/relay/client"
	"github.com/AindriuB/rig-hq/internal/relay/machine"
	"github.com/AindriuB/rig-hq/internal/relay/oidcdev"
	"github.com/AindriuB/rig-hq/internal/relay/secret"
)

const server = "https://rig.example"

// issuer accepts each refresh token once.
type issuer struct {
	srv        *httptest.Server
	mu         sync.Mutex
	n, refused int
	life       int // of an issued access token, in seconds
}

func newIssuer(t *testing.T) *issuer {
	is := &issuer{life: 3600}
	mux := http.NewServeMux()
	is.srv = httptest.NewServer(mux)
	t.Cleanup(is.srv.Close)
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{
			"issuer": is.srv.URL, "authorization_endpoint": is.srv.URL + "/auth",
			"token_endpoint": is.srv.URL + "/token", "jwks_uri": is.srv.URL + "/jwks",
		})
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		w.Header().Set("Content-Type", "application/json")
		is.mu.Lock()
		defer is.mu.Unlock()
		if r.PostForm.Get("refresh_token") != fmt.Sprintf("refresh-%d", is.n) {
			is.refused++
			w.WriteHeader(400)
			json.NewEncoder(w).Encode(map[string]any{"error": "invalid_grant"})
			return
		}
		is.n++
		json.NewEncoder(w).Encode(map[string]any{"expires_in": is.life,
			"access_token": fmt.Sprintf("access-%d", is.n), "refresh_token": fmt.Sprintf("refresh-%d", is.n)})
	})
	return is
}

// cred is login n, expiring after ttl.
func (is *issuer) cred(n int, ttl time.Duration) Credential {
	return Credential{Kind: "oidc", Issuer: is.srv.URL, ClientID: "relay",
		Access: fmt.Sprintf("access-%d", n), Refresh: fmt.Sprintf("refresh-%d", n), Expiry: time.Now().Add(ttl)}
}

func fileStore(t *testing.T) secret.Store {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	return secret.File(filepath.Join(t.TempDir(), "s", "creds.json"))
}

func put(t *testing.T, st secret.Store, account string, c Credential) {
	t.Helper()
	b, _ := json.Marshal(c)
	if err := st.Set(context.Background(), account, string(b)); err != nil {
		t.Fatal(err)
	}
}

func sources(st secret.Store, opens *atomic.Int32) *Sources {
	return &Sources{Store: func(string) (secret.Store, error) {
		if opens != nil {
			opens.Add(1)
		}
		return st, nil
	}}
}

func token(t *testing.T, s *Sources) string {
	t.Helper()
	tok, err := s.Source(server, server).Token(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

func TestLoginTwentyReposSharedRenewOnce(t *testing.T) {
	st, is := fileStore(t), newIssuer(t)
	put(t, st, server, is.cred(0, -time.Hour))
	var opens atomic.Int32
	s := sources(st, &opens)
	var wg sync.WaitGroup
	got := make([]string, 20)
	for i := range got {
		src := s.Source(server, server)
		wg.Add(1)
		go func() {
			defer wg.Done()
			got[i], _ = src.Token(context.Background())
		}()
	}
	wg.Wait()
	for i, tok := range got {
		if tok != "access-1" {
			t.Errorf("repo %d got %q", i, tok)
		}
	}
	if is.n != 1 || is.refused != 0 || opens.Load() != 1 {
		t.Fatalf("renewals %d, refused %d, sources made %d", is.n, is.refused, opens.Load())
	}
}

func TestLoginSharedSourcePerAccount(t *testing.T) {
	st := fileStore(t)
	put(t, st, "a", Credential{Kind: "bearer", Token: "tok-a"})
	put(t, st, "b", Credential{Kind: "bearer", Token: "tok-b"})
	s := sources(st, nil)
	for _, c := range [][3]string{{server, "a", "tok-a"}, {server, "b", "tok-b"}} {
		if tok, err := s.Source(c[0], c[1]).Token(context.Background()); err != nil || tok != c[2] {
			t.Errorf("%s: %q %v", c[1], tok, err)
		}
	}
}

func TestLoginDroppedSharedSourceReadsStoreAgain(t *testing.T) {
	st, is := fileStore(t), newIssuer(t)
	s := sources(st, nil)
	held := s.Source(server, server)
	if _, err := held.Token(context.Background()); !errors.Is(err, secret.ErrNotFound) {
		t.Fatalf("no login: %v", err)
	}
	// A failed read is not kept.
	put(t, st, server, is.cred(0, time.Hour))
	if tok := token(t, s); tok != "access-0" {
		t.Fatalf("got %q", tok)
	}
	put(t, st, server, Credential{Kind: "bearer", Token: "pasted"})
	if tok := token(t, s); tok != "access-0" {
		t.Fatalf("before the drop got %q", tok)
	}
	if err := s.Drop(context.Background(), server, server); err != nil {
		t.Fatal(err)
	}
	if tok, err := held.Token(context.Background()); err != nil || tok != "pasted" {
		t.Fatalf("after the drop got %q %v", tok, err)
	}
}

// failSet is a store whose Set fails while fail is true.
type failSet struct {
	secret.Store
	fail atomic.Bool
}

func (f *failSet) Set(ctx context.Context, account, value string) error {
	if f.fail.Load() {
		return errors.New("store is full")
	}
	return f.Store.Set(ctx, account, value)
}

// unsaved returns sources holding a renewed login that could not be saved.
func unsaved(t *testing.T) (*Sources, *failSet) {
	t.Helper()
	st, is := &failSet{Store: fileStore(t)}, newIssuer(t)
	put(t, st, server, is.cred(0, -time.Hour))
	st.fail.Store(true)
	s := sources(st, nil)
	if tok := token(t, s); tok != "access-1" {
		t.Fatalf("got %q", tok)
	}
	return s, st
}

func TestLoginDroppedSharedSourceSavesItsRenewal(t *testing.T) {
	for name, end := range map[string]func(*Sources) error{
		"drop":  func(s *Sources) error { return s.Drop(context.Background(), server, server) },
		"flush": func(s *Sources) error { return s.Flush(context.Background()) },
	} {
		t.Run(name, func(t *testing.T) {
			s, st := unsaved(t)
			st.fail.Store(false)
			if err := end(s); err != nil {
				t.Fatal(err)
			}
			c, err := Read(context.Background(), st, server)
			if err != nil || c.Refresh != "refresh-1" {
				t.Fatalf("stored %q %v", c.Refresh, err)
			}
		})
	}
}

func TestLoginRemovedSharedLoginIsNotWrittenBack(t *testing.T) {
	s, st := unsaved(t)
	if err := st.Delete(context.Background(), server); err != nil {
		t.Fatal(err)
	}
	st.fail.Store(false)
	if err := s.Drop(context.Background(), server, server); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Get(context.Background(), server); !errors.Is(err, secret.ErrNotFound) {
		t.Fatalf("the login came back: %v", err)
	}
}

// A 401 refreshes through the shared source.
func TestLoginRefreshedSharedSource(t *testing.T) {
	st, is := fileStore(t), newIssuer(t)
	put(t, st, server, is.cred(0, time.Hour))
	s := sources(st, nil)
	src := s.Source(server, server).(client.Refresher)
	if err := src.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if tok := token(t, s); tok != "access-1" {
		t.Fatalf("got %q", tok)
	}
	// After logout the removed login is not renewed.
	if err := st.Delete(context.Background(), server); err != nil {
		t.Fatal(err)
	}
	if err := src.Refresh(context.Background()); !errors.Is(err, oidcdev.ErrLoginReplaced) {
		t.Fatalf("err %v", err)
	}
	if is.n != 1 {
		t.Fatalf("renewals %d", is.n)
	}
	put(t, st, "pasted", Credential{Kind: "bearer", Token: "tok"})
	if err := s.Source(server, "pasted").(client.Refresher).Refresh(context.Background()); err == nil {
		t.Fatal("a pasted token was refreshed")
	}
}

func TestLoginRecordsSharedStore(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	dir := t.TempDir()
	path, creds := filepath.Join(dir, "machine.json"), filepath.Join(dir, "s", "creds.json")
	put(t, secret.File(creds), server, Credential{Kind: "bearer", Token: "tok"})
	s := &Sources{Store: MachineStores(path)}
	if _, err := s.Source(server, server).Token(context.Background()); !errors.Is(err, secret.ErrNotFound) {
		t.Fatalf("nothing recorded: %v", err)
	}
	if err := Record(path, server, machine.Store{Kind: "file", File: creds}); err != nil {
		t.Fatal(err)
	}
	if tok := token(t, s); tok != "tok" {
		t.Fatalf("got %q", tok)
	}
	for _, m := range []machine.Store{{}, {Kind: "vault"}, {Kind: "file"}} {
		if st, err := OpenStore(m); err == nil || st != nil {
			t.Errorf("%+v opened", m)
		}
	}
}

func TestLoginSharedMarkerChanges(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "machine.json")
	marker := MarkerPath(path)
	if marker != filepath.Join(dir, "login-changed") {
		t.Fatalf("marker %q", marker)
	}
	var seen []string
	for range 2 {
		if err := Touch(path); err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(marker)
		if err != nil {
			t.Fatal(err)
		}
		seen = append(seen, string(b))
		time.Sleep(time.Millisecond)
	}
	if seen[0] == seen[1] {
		t.Fatalf("unchanged: %q", seen[0])
	}
}

func TestLoginSharedErrorsCarryNoToken(t *testing.T) {
	st := fileStore(t)
	s := sources(st, nil)
	for _, raw := range []string{`{"kind":"bearer","token":"SECRET-tok"`, `{"kind":"SECRET-kind","token":"SECRET-tok"}`} {
		if err := st.Set(context.Background(), server, raw); err != nil {
			t.Fatal(err)
		}
		_, err := s.Source(server, server).Token(context.Background())
		if err == nil || strings.Contains(err.Error(), "SECRET") {
			t.Errorf("err %v", err)
		}
	}
}

// A Drop that cannot save keeps the renewal; the next use saves it and reads
// the store again.
func TestLoginDroppedSharedSourceKeepsAnUnsavedRenewal(t *testing.T) {
	s, st := unsaved(t)
	err := s.Drop(context.Background(), server, server)
	if err == nil || strings.Contains(err.Error(), "refresh-1") || strings.Contains(err.Error(), "access-1") {
		t.Fatalf("drop: %v", err)
	}
	if tok := token(t, s); tok != "access-1" {
		t.Fatalf("got %q", tok)
	}
	st.fail.Store(false)
	if tok := token(t, s); tok != "access-1" {
		t.Fatalf("got %q", tok)
	}
	if c, err := Read(context.Background(), st, server); err != nil || c.Refresh != "refresh-1" {
		t.Fatalf("stored %q %v", c.Refresh, err)
	}
	// Only a source made since can renew.
	if err := s.Source(server, server).(client.Refresher).Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if tok := token(t, s); tok != "access-2" {
		t.Fatalf("got %q", tok)
	}
}

// failGet is a store whose Get fails while fail is true.
type failGet struct {
	secret.Store
	fail atomic.Bool
}

func (f *failGet) Get(ctx context.Context, account string) (string, error) {
	if f.fail.Load() {
		return "", errors.New("store is locked")
	}
	return f.Store.Get(ctx, account)
}

// After a failed Drop, the renewal wins only while the recorded store still
// holds the login it renewed, or cannot be read.
func TestLoginDroppedSharedRenewalYieldsToTheRecordedStore(t *testing.T) {
	// st.Store writes past the failing Set.
	for name, c := range map[string]struct {
		change func(t *testing.T, s *Sources, st *failSet, is Credential)
		want   string // "" means no login
		kept   bool
	}{
		"new login": {change: func(t *testing.T, _ *Sources, st *failSet, c Credential) {
			c.Access, c.Refresh = "access-7", "refresh-7"
			put(t, st.Store, server, c)
		}, want: "access-7"},
		"pasted token": {change: func(t *testing.T, _ *Sources, st *failSet, _ Credential) {
			put(t, st.Store, server, Credential{Kind: "bearer", Token: "pasted"})
		}, want: "pasted"},
		"another client": {change: func(t *testing.T, _ *Sources, st *failSet, c Credential) {
			c.ClientID = "other"
			put(t, st.Store, server, c)
		}, want: "access-0"},
		"another store": {change: func(t *testing.T, s *Sources, _ *failSet, c Credential) {
			other := fileStore(t)
			c.Access, c.Refresh = "access-7", "refresh-7"
			put(t, other, server, c)
			s.Store = func(string) (secret.Store, error) { return other, nil }
		}, want: "access-7"},
		"logout": {change: func(t *testing.T, _ *Sources, st *failSet, _ Credential) {
			if err := st.Delete(context.Background(), server); err != nil {
				t.Fatal(err)
			}
		}},
		"no store recorded": {change: func(_ *testing.T, s *Sources, _ *failSet, _ Credential) {
			s.Store = func(string) (secret.Store, error) { return nil, secret.ErrNotFound }
		}},
		"store cannot be opened": {change: func(_ *testing.T, s *Sources, _ *failSet, _ Credential) {
			s.Store = func(string) (secret.Store, error) { return nil, errors.New("no keychain") }
		}, want: "access-1", kept: true},
		"store cannot be read": {change: func(_ *testing.T, s *Sources, st *failSet, _ Credential) {
			locked := &failGet{Store: st}
			locked.fail.Store(true)
			s.Store = func(string) (secret.Store, error) { return locked, nil }
		}, want: "access-1", kept: true},
	} {
		t.Run(name, func(t *testing.T) {
			s, st := unsaved(t)
			old, err := Read(context.Background(), st, server)
			if err != nil {
				t.Fatal(err)
			}
			if err := s.Drop(context.Background(), server, server); err == nil {
				t.Fatal("dropped")
			}
			old.Expiry = time.Now().Add(time.Hour)
			c.change(t, s, st, old)
			tok, err := s.Source(server, server).Token(context.Background())
			if c.want == "" && !errors.Is(err, secret.ErrNotFound) || c.want != "" && (err != nil || tok != c.want) {
				t.Fatalf("got %q %v", tok, err)
			}
			if c.kept {
				return
			}
			st.fail.Store(false)
			if err := s.Flush(context.Background()); err != nil {
				t.Fatal(err)
			}
			if got, _ := Read(context.Background(), st, server); got.Refresh == "refresh-1" {
				t.Fatal("the renewal was written back")
			}
		})
	}
}

// A Drop can retire a source between a caller getting it and using it.
func TestLoginSharedSourceRetiredInUse(t *testing.T) {
	st, is := fileStore(t), newIssuer(t)
	put(t, st, server, is.cred(0, time.Hour))
	s := sources(st, nil)
	ctx := context.Background()
	key := sourceKey{server, server}
	drop := func() {
		if err := s.Drop(ctx, server, server); err != nil {
			t.Fatal(err)
		}
	}
	calls := 0
	err := s.withSource(ctx, key, false, func(src client.TokenSource) error {
		if calls++; calls == 1 {
			drop()
		}
		return src.(client.Refresher).Refresh(ctx)
	})
	if err != nil || calls != 2 || is.n != 1 {
		t.Fatalf("%v, %d calls, %d renewals", err, calls, is.n)
	}
	// A 401 on the retired source renews nothing: the next use reads the store.
	old, err := s.get(ctx, key, false)
	if err != nil {
		t.Fatal(err)
	}
	drop()
	if err := refresh(ctx, old, ""); err != nil || is.n != 1 {
		t.Fatalf("%v, %d renewals", err, is.n)
	}
	// An ended context does not try again.
	ended, cancel := context.WithCancel(ctx)
	cancel()
	calls = 0
	_ = s.withSource(ended, key, false, func(client.TokenSource) error {
		if calls++; calls > 2 {
			return nil
		}
		return oidcdev.ErrRetired
	})
	if calls != 1 {
		t.Errorf("%d calls", calls)
	}
}

// Forgetting a dropped source leaves the one made since.
func TestLoginDroppedSharedSourceLeavesItsSuccessor(t *testing.T) {
	st := fileStore(t)
	put(t, st, server, Credential{Kind: "bearer", Token: "tok"})
	s := sources(st, nil)
	token(t, s)
	e := s.m[sourceKey{server, server}]
	old := e.cur.Load()
	if err := s.Drop(context.Background(), server, server); err != nil {
		t.Fatal(err)
	}
	token(t, s)
	next := e.cur.Load()
	e.forget(old)
	if next == nil || e.cur.Load() != next {
		t.Fatal("the newer source was forgotten")
	}
}

// Repos whose 401s for one token arrive one after another share one renewal.
func TestLoginTwentyReposSharedRefreshOnce(t *testing.T) {
	st, is := fileStore(t), newIssuer(t)
	put(t, st, server, is.cred(0, time.Hour))
	s := sources(st, nil)
	ctx := context.Background()
	repos := make([]client.TokenSource, 20)
	for i := range repos {
		repos[i] = s.Source(server, server)
		if tok, err := repos[i].Token(ctx); err != nil || tok != "access-0" {
			t.Fatalf("repo %d: %q %v", i, tok, err)
		}
	}
	for i, r := range repos {
		if err := r.(client.Refresher).Refresh(ctx); err != nil {
			t.Fatal(err)
		}
		if tok, err := r.Token(ctx); err != nil || tok != "access-1" {
			t.Fatalf("repo %d: %q %v", i, tok, err)
		}
	}
	if is.n != 1 || is.refused != 0 {
		t.Fatalf("renewals %d, refused %d", is.n, is.refused)
	}
	// A 401 for the new token renews again.
	if err := repos[0].(client.Refresher).Refresh(ctx); err != nil || is.n != 2 {
		t.Fatalf("%v, renewals %d", err, is.n)
	}
}

// flaky is a store that can refuse writes or reads, or hang on both.
type flaky struct {
	secret.Store
	noSet, noGet atomic.Bool
	mu           sync.Mutex
	hung, stuck  chan struct{}
}

// hang blocks every later use until its context ends or the returned func is
// called. stuck receives when one blocks.
func (f *flaky) hang() (stuck <-chan struct{}, unhang func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	h := make(chan struct{})
	f.hung, f.stuck = h, make(chan struct{}, 1)
	return f.stuck, func() { close(h) }
}

func (f *flaky) enter(ctx context.Context) error {
	f.mu.Lock()
	hung, stuck := f.hung, f.stuck
	f.mu.Unlock()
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

func (f *flaky) Get(ctx context.Context, account string) (string, error) {
	if err := f.enter(ctx); err != nil {
		return "", err
	}
	if f.noGet.Load() {
		return "", errors.New("store is locked")
	}
	return f.Store.Get(ctx, account)
}

func (f *flaky) Set(ctx context.Context, account, value string) error {
	if err := f.enter(ctx); err != nil {
		return err
	}
	if f.noSet.Load() {
		return errors.New("store is full")
	}
	return f.Store.Set(ctx, account, value)
}

// droppedUnsaved returns sources after a Drop that could not save access-1,
// which the issuer gave life seconds.
func droppedUnsaved(t *testing.T, life int) (*Sources, *flaky, *issuer) {
	t.Helper()
	st, is := &flaky{Store: fileStore(t)}, newIssuer(t)
	is.life = life
	put(t, st, server, is.cred(0, -time.Hour))
	st.noSet.Store(true)
	s := sources(st, nil)
	if tok := token(t, s); tok != "access-1" {
		t.Fatalf("got %q", tok)
	}
	if err := s.Drop(context.Background(), server, server); err == nil {
		t.Fatal("dropped")
	}
	return s, st, is
}

type answer struct {
	tok string
	err error
}

func ask(ctx context.Context, src client.TokenSource) <-chan answer {
	ch := make(chan answer, 1)
	go func() {
		tok, err := src.Token(ctx)
		ch <- answer{tok, err}
	}()
	return ch
}

// await returns ch's value; the limit only stops a test that would hang.
func await[T any](t *testing.T, ch <-chan T) (v T) {
	t.Helper()
	select {
	case v = <-ch:
	case <-time.After(2 * time.Second):
		t.Fatal("blocked")
	}
	return v
}

func ended() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return ctx
}

func TestLoginDroppedSharedHungStoreHandsOutTheHeldLogin(t *testing.T) {
	s, st, is := droppedUnsaved(t, 3600)
	stuck, unhang := st.hang()
	defer unhang()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	src := s.Source(server, server)
	trying := ask(ctx, src)
	await(t, stuck)
	for range 5 {
		if a := await(t, ask(context.Background(), s.Source(server, server))); a.err != nil || a.tok != "access-1" {
			t.Fatalf("got %q %v", a.tok, a.err)
		}
	}
	// A 401 waits for the store: the held login is not an answer to it.
	if err := src.(client.Refresher).Refresh(ended()); !errors.Is(err, context.Canceled) {
		t.Errorf("refresh: %v", err)
	}
	dropped := make(chan error, 1)
	go func() { dropped <- s.Drop(ended(), server, server) }()
	if err := await(t, dropped); !errors.Is(err, context.Canceled) {
		t.Errorf("drop: %v", err)
	}
	// The one that is trying gives up with its own context.
	cancel()
	await(t, trying)
	if is.n != 1 {
		t.Errorf("renewals %d", is.n)
	}
}

// An expired held login is neither handed out nor renewed while the store
// cannot be read, and a caller waiting for the read can give up.
func TestLoginDroppedSharedExpiredLoginIsNotRenewedUnread(t *testing.T) {
	s, st, is := droppedUnsaved(t, 10)
	src := s.Source(server, server)
	stuck, unhang := st.hang()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	trying := ask(ctx, src)
	await(t, stuck)
	if a := await(t, ask(ended(), src)); !errors.Is(a.err, context.Canceled) {
		t.Errorf("waiting caller got %q %v", a.tok, a.err)
	}
	cancel()
	if a := await(t, trying); a.err == nil {
		t.Errorf("trying caller got %q", a.tok)
	}
	unhang()
	st.noGet.Store(true)
	if a := await(t, ask(context.Background(), src)); a.err == nil {
		t.Errorf("got %q", a.tok)
	}
	if err := src.(client.Refresher).Refresh(context.Background()); err == nil {
		t.Error("refreshed")
	}
	if is.n != 1 || is.refused != 0 {
		t.Fatalf("renewals %d, refused %d", is.n, is.refused)
	}
	// Readable again and unchanged: it renews as before.
	st.noGet.Store(false)
	if a := await(t, ask(context.Background(), src)); a.err != nil || a.tok != "access-2" {
		t.Fatalf("got %q %v", a.tok, a.err)
	}
}

// Nothing is written while the store cannot be read, so the first read applies
// the logout or the newer login.
func TestLoginDroppedSharedStoreComesBack(t *testing.T) {
	for name, want := range map[string]string{"after a logout": "", "after a new login": "access-7"} {
		t.Run(name, func(t *testing.T) {
			s, st, is := droppedUnsaved(t, 3600)
			st.noGet.Store(true)
			if want == "" {
				if err := st.Delete(context.Background(), server); err != nil {
					t.Fatal(err)
				}
			} else {
				put(t, st.Store, server, is.cred(7, time.Hour))
			}
			st.noSet.Store(false)
			if tok := token(t, s); tok != "access-1" {
				t.Fatalf("unread got %q", tok)
			}
			if err := s.Flush(context.Background()); err == nil {
				t.Error("saved over an unread store")
			}
			st.noGet.Store(false)
			tok, err := s.Source(server, server).Token(context.Background())
			if want == "" && !errors.Is(err, secret.ErrNotFound) || want != "" && (err != nil || tok != want) {
				t.Fatalf("got %q %v", tok, err)
			}
			if is.n != 1 {
				t.Errorf("renewals %d", is.n)
			}
		})
	}
}

// Waiting for another caller's first read, or dropping during it, ends with
// the context.
func TestLoginSharedFirstReadWaitEndsWithTheContext(t *testing.T) {
	st := &flaky{Store: fileStore(t)}
	put(t, st, server, Credential{Kind: "bearer", Token: "tok"})
	s := sources(st, nil)
	stuck, unhang := st.hang()
	first := ask(context.Background(), s.Source(server, server))
	await(t, stuck)
	if a := await(t, ask(ended(), s.Source(server, server))); !errors.Is(a.err, context.Canceled) {
		t.Errorf("got %q %v", a.tok, a.err)
	}
	// The read in progress may be of the old login, so a Drop waits for it.
	if err := s.Drop(ended(), server, server); !errors.Is(err, context.Canceled) {
		t.Errorf("drop: %v", err)
	}
	unhang()
	if a := await(t, first); a.tok != "tok" {
		t.Errorf("got %q %v", a.tok, a.err)
	}
}
