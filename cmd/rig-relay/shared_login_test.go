package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/AindriuB/rig-hq/internal/relay/client"
	"github.com/AindriuB/rig-hq/internal/relay/oidcdev"
	"github.com/AindriuB/rig-hq/internal/relay/secret"
)

// Tests that expect a refused refresh token stay fast. The child relays below
// restore the real wait.
func init() { refusedWait = 50 * time.Millisecond }

// shared is an issuer that accepts each refresh token once.
type shared struct {
	srv       *httptest.Server
	mu        sync.Mutex
	n         int // renewals
	refused   int
	revoked   bool
	expiresIn int
}

func newShared(t *testing.T, expiresIn int) *shared {
	is := &shared{expiresIn: expiresIn}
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
		if is.revoked || r.PostForm.Get("refresh_token") != fmt.Sprintf("%s-%d", refreshSentinel, is.n) {
			is.refused++
			w.WriteHeader(400)
			json.NewEncoder(w).Encode(map[string]any{"error": "invalid_grant"})
			return
		}
		is.n++
		json.NewEncoder(w).Encode(map[string]any{"expires_in": is.expiresIn,
			"access_token": fmt.Sprintf("%s-%d", accessSentinel, is.n), "refresh_token": fmt.Sprintf("%s-%d", refreshSentinel, is.n)})
	})
	return is
}

func (is *shared) counts() (renewals, refused int) {
	is.mu.Lock()
	defer is.mu.Unlock()
	return is.n, is.refused
}

// cred is login n of the issuer, expiring after ttl.
func (is *shared) cred(n int, ttl time.Duration) credential {
	return credential{Kind: "oidc", Issuer: is.srv.URL, ClientID: "relay",
		Access: fmt.Sprintf("%s-%d", accessSentinel, n), Refresh: fmt.Sprintf("%s-%d", refreshSentinel, n),
		Expiry: time.Now().Add(ttl)}
}

func putCred(t *testing.T, st secret.Store, account string, c credential) {
	t.Helper()
	b, err := json.Marshal(c)
	if err == nil {
		err = st.Set(context.Background(), account, string(b))
	}
	if err != nil {
		t.Fatal(err)
	}
}

func getCred(t *testing.T, st secret.Store, account string) credential {
	t.Helper()
	c, err := readCredential(context.Background(), st, account)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

const childEnv = "RIGRELAY_SHARED_LOGIN_ARGS"

// TestSharedLoginChildRelay is one relay process of the tests below.
func TestSharedLoginChildRelay(t *testing.T) {
	var args []string
	if json.Unmarshal([]byte(os.Getenv(childEnv)), &args) != nil {
		return
	}
	refusedWait, workflowCheckEvery = 0, 100*time.Millisecond
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM)
	defer stop()
	os.Exit(run(ctx, args, func(string) string { return "" }, strings.NewReader(""), os.Stdout, os.Stderr))
}

type child struct {
	cmd  *exec.Cmd
	out  bytes.Buffer
	done chan struct{}
	err  error
}

// startChild re-runs this test binary as test name with env added.
func startChild(t *testing.T, name string, env ...string) *child {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	c := &child{cmd: exec.Command(exe, "-test.run=^"+name+"$"), done: make(chan struct{})}
	c.cmd.Env = append(os.Environ(), env...)
	c.cmd.Stdout, c.cmd.Stderr = &c.out, &c.out
	if err := c.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { c.err = c.cmd.Wait(); close(c.done) }()
	t.Cleanup(func() { _ = c.cmd.Process.Kill(); <-c.done })
	return c
}

func (c *child) exited() bool {
	select {
	case <-c.done:
		return true
	default:
		return false
	}
}

const nextJSON = `{"items":[{"task":"t-1","state":"implementing","action":"review","who":"agent","transitions":[{"to":"reviewed","ok":false,"gates":[{"gate":"fieldSet","ok":false}]}]}]}`

// withChecks gives e's fake rig an answer to "next".
func withChecks(e *env) {
	e.write(e.rig, strings.Replace(rigScript, "workflow)", "next) echo '"+nextJSON+"'; exit 0;;\nworkflow)", 1), 0o755)
}

// generations counts the distinct access tokens each clone's event and
// workflow check posts were accepted with.
func generations(in *ingest) (events, checks map[string]int) {
	in.mu.Lock()
	defer in.mu.Unlock()
	seen := map[string]bool{}
	events, checks = map[string]int{}, map[string]int{}
	for _, r := range in.reqs {
		clone, _ := r.source["clone"].(string)
		m, kind := events, "events"
		if r.source["workflowChecks"] != nil {
			m, kind = checks, "checks"
		}
		if key := clone + kind + r.auth; !seen[key] {
			seen[key] = true
			m[clone]++
		}
	}
	return events, checks
}

// twoRelays runs two relay processes on one file-store login until each has had
// events and checks accepted across three renewals, then stops them. during
// runs alongside them and returns once its context ends.
func twoRelays(t *testing.T, expiresIn int, during func(ctx context.Context, is *shared, st secret.Store, account string)) *shared {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	in, is := newIngest(t), newShared(t, expiresIn)
	a, b := newEnv(t), newEnv(t)
	b.cfgDir, b.storeFile, b.config = a.cfgDir, a.storeFile, a.config
	st := secret.File(a.storeFile)
	putCred(t, st, in.srv.URL, is.cred(0, time.Second))

	var relays []*child
	for _, e := range []*env{a, b} {
		withChecks(e)
		args, _ := json.Marshal(e.runArgs(in.srv.URL, "--workflow-checks", "--interval", "200ms"))
		relays = append(relays, startChild(t, "TestSharedLoginChildRelay", childEnv+"="+string(args)))
	}
	defer churn(t, a.repo, b.repo)()
	ctx, cancel := context.WithCancel(context.Background())
	over := make(chan struct{})
	go func() {
		defer close(over)
		if during != nil {
			during(ctx, is, st, in.srv.URL)
		}
	}()
	defer func() { cancel(); <-over }()

	enough := func() bool {
		events, checks := generations(in)
		if len(events) != 2 || len(checks) != 2 {
			return false
		}
		for _, m := range []map[string]int{events, checks} {
			for _, n := range m {
				if n < 4 {
					return false
				}
			}
		}
		return true
	}
	deadline := time.Now().Add(60 * time.Second)
	for !enough() && time.Now().Before(deadline) && !relays[0].exited() && !relays[1].exited() {
		time.Sleep(50 * time.Millisecond)
	}
	ok := enough()
	cancel()
	<-over
	for i, r := range relays {
		if r.exited() {
			t.Errorf("relay %d exited: %v\n%s", i, r.err, r.out.String())
			continue
		}
		_ = r.cmd.Process.Signal(syscall.SIGTERM)
		select {
		case <-r.done:
		case <-time.After(20 * time.Second):
			t.Fatalf("relay %d did not stop", i)
		}
		if r.err != nil {
			t.Errorf("relay %d: %v\n%s", i, r.err, r.out.String())
		}
		notContain(t, "relay log", r.out.String())
	}
	if !ok {
		events, checks := generations(in)
		t.Errorf("generations accepted: events %v, checks %v", events, checks)
	}
	return is
}

func TestSharedLoginTwoRelays(t *testing.T) { // AC1
	is := twoRelays(t, 31, nil) // each token is valid for 1 s
	if n, refused := is.counts(); n < 3 || refused != 0 {
		t.Fatalf("%d renewals, %d refused", n, refused)
	}
}

func TestSharedLoginBesideARelayWithoutTheLock(t *testing.T) { // AC3
	renewed := 0
	twoRelays(t, 32, func(ctx context.Context, is *shared, st secret.Store, account string) {
		for {
			select {
			case <-ctx.Done():
				return
			case <-time.After(1500 * time.Millisecond):
			}
			c, err := readCredential(context.Background(), st, account)
			if err != nil {
				t.Error(err)
				return
			}
			resp, err := http.PostForm(is.srv.URL+"/token", map[string][]string{"grant_type": {"refresh_token"}, "refresh_token": {c.Refresh}})
			if err != nil {
				t.Error(err)
				return
			}
			var tr struct {
				Access  string `json:"access_token"`
				Refresh string `json:"refresh_token"`
				Expires int    `json:"expires_in"`
			}
			err = json.NewDecoder(resp.Body).Decode(&tr)
			resp.Body.Close()
			if err != nil || tr.Access == "" {
				continue
			}
			expiry := time.Now().Add(time.Duration(tr.Expires) * time.Second)
			time.Sleep(500 * time.Millisecond)
			c.Access, c.Refresh, c.Expiry = tr.Access, tr.Refresh, expiry
			b, _ := json.Marshal(c)
			if err := st.Set(context.Background(), account, string(b)); err != nil {
				t.Error(err)
				return
			}
			renewed++
		}
	})
	if renewed < 2 {
		t.Fatalf("the relay without the lock renewed %d times", renewed)
	}
}

// keychainStub puts a fake keychain program that keeps items in a temporary
// directory first on PATH, with a temporary HOME.
func keychainStub(t *testing.T) {
	t.Helper()
	name, script := "security", `#!/bin/sh
cmd() {
  op=$1; shift
  while [ $# -gt 0 ]; do
    case "$1" in
    -a) a=$2; shift;;
    -s) shift;;
    -w) if [ "$op" = add-generic-password ]; then w=$2; shift; fi;;
    esac
    shift
  done
  f="$KC_DIR/$(printf %s "$a" | tr -c 'A-Za-z0-9' _)"
  case "$op" in
  add-generic-password) printf '%s\n' "$w" > "$f";;
  find-generic-password) [ -f "$f" ] || return 44; cat "$f";;
  delete-generic-password) [ -f "$f" ] || return 44; rm "$f";;
  *) return 1;;
  esac
}
if [ "$1" = -i ]; then
  while IFS= read -r line; do eval "set -- $line"; cmd "$@" || exit $?; done
else
  cmd "$@"
fi
`
	if runtime.GOOS == "linux" {
		name, script = "secret-tool", `#!/bin/sh
for a in "$@"; do last=$a; done
f="$KC_DIR/$(printf %s "$last" | tr -c 'A-Za-z0-9' _)"
case "$1" in
store) cat > "$f";;
lookup) [ -f "$f" ] || exit 1; cat "$f";;
clear) rm -f "$f";;
esac
`
	}
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", t.TempDir())
	t.Setenv("KC_DIR", t.TempDir())
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

const keychainAccount = "https://hq.example"

// keychainToken reads the keychain login and returns a function that asks its
// source for a token.
func keychainToken(t *testing.T) func() string {
	t.Helper()
	st, err := secret.Keychain()
	if err != nil {
		t.Fatal(err)
	}
	src, flush, err := tokenSource(st, keychainAccount, getCred(t, st, keychainAccount), nil)
	if err != nil {
		t.Fatal(err)
	}
	return func() string {
		tok, err := src.Token(context.Background())
		if err == nil {
			err = flush(context.Background())
		}
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}
}

// TestSharedLoginChildKeychain renews the keychain login in its own process.
func TestSharedLoginChildKeychain(t *testing.T) {
	if os.Getenv("RIGRELAY_SHARED_LOGIN_KEYCHAIN") == "" {
		return
	}
	fmt.Println("token " + keychainToken(t)())
}

func TestSharedLoginKeychainTwoProcesses(t *testing.T) { // AC2
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		return
	}
	keychainStub(t)
	is := newShared(t, 3600)
	st, err := secret.Keychain()
	if err != nil {
		t.Fatal(err)
	}
	putCred(t, st, keychainAccount, is.cred(0, time.Second))
	second := keychainToken(t) // reads the login before the first renews it

	first := startChild(t, "TestSharedLoginChildKeychain", "RIGRELAY_SHARED_LOGIN_KEYCHAIN=1")
	<-first.done
	want := accessSentinel + "-1"
	if first.err != nil || !strings.Contains(first.out.String(), "token "+want) {
		t.Fatalf("first: %v %s", first.err, first.out.String())
	}
	if got := second(); got != want {
		t.Fatalf("second used %q", got)
	}
	if n, refused := is.counts(); n != 1 || refused != 0 {
		t.Fatalf("%d renewals, %d refused", n, refused)
	}
}

// sourceThenStored builds the source of an expiring login, then saves next over
// it, as rig-relay login does.
func sourceThenStored(t *testing.T, is *shared, next credential) (client.TokenSource, secret.Store) {
	t.Helper()
	st := secret.File(filepath.Join(t.TempDir(), "rig-relay", "credentials"))
	putCred(t, st, keychainAccount, is.cred(0, time.Second))
	src, flush, err := tokenSource(st, keychainAccount, getCred(t, st, keychainAccount), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = flush(context.Background()) })
	putCred(t, st, keychainAccount, next)
	return src, st
}

func TestSharedLoginOtherCredentialIsNotUsed(t *testing.T) { // AC5
	for name, change := range map[string]func(*credential){
		"kind":   func(c *credential) { c.Kind, c.Token = "bearer", patSentinel },
		"issuer": func(c *credential) { c.Issuer = "https://other.example" },
		"client": func(c *credential) { c.ClientID = "other" },
	} {
		t.Run(name, func(t *testing.T) {
			is := newShared(t, 3600)
			next := is.cred(7, time.Hour)
			change(&next)
			src, st := sourceThenStored(t, is, next)
			if tok, err := src.Token(context.Background()); !errors.Is(err, oidcdev.ErrLoginReplaced) {
				t.Fatalf("Token = %q, %v", tok, err)
			}
			if n, refused := is.counts(); n+refused != 0 {
				t.Fatalf("%d token requests", n+refused)
			}
			if c := getCred(t, st, keychainAccount); c.Kind != next.Kind || c.Issuer != next.Issuer ||
				c.ClientID != next.ClientID || c.Refresh != next.Refresh {
				t.Fatalf("stored %+v", c)
			}
		})
	}
}

func TestSharedLoginRenewalKeepsTheStoredScopes(t *testing.T) { // AC5
	is := newShared(t, 3600)
	next := is.cred(0, time.Second)
	next.Access, next.Scopes = "access-of-new-login", []string{"openid", "extra"}
	src, st := sourceThenStored(t, is, next)
	if _, err := src.Token(context.Background()); err != nil {
		t.Fatal(err)
	}
	c := getCred(t, st, keychainAccount)
	if c.Refresh != refreshSentinel+"-1" || !slices.Equal(c.Scopes, next.Scopes) {
		t.Fatalf("stored %+v", c)
	}
}

func TestSharedLoginRevokedStopsRun(t *testing.T) { // AC4
	t.Setenv("HOME", t.TempDir())
	e, in, is := newEnv(t), newIngest(t), newShared(t, 3600)
	is.revoked = true
	putCred(t, secret.File(e.storeFile), in.srv.URL, is.cred(0, time.Second))
	code, _, errOut := e.do(context.Background(), "", e.runArgs(in.srv.URL, "--once")...)
	want := `msg="token refused; run rig-relay login" err="relay ingest unauthorized: token refresh failed"`
	if code != 1 || !strings.Contains(errOut, want) || in.count() != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	notContain(t, "stderr", errOut)
}

func TestSharedLoginReportFailureSaysWhy(t *testing.T) { // AC9
	t.Setenv("HOME", t.TempDir())
	e, in, is := newEnv(t), newIngest(t), newShared(t, 3600)
	is.revoked = true
	withChecks(e)
	in.reply = func(n int, w http.ResponseWriter) {
		if n == 0 {
			io.WriteString(w, `{"accepted":3,"duplicates":0,"gaps":[]}`)
			return
		}
		w.WriteHeader(401)
		fmt.Fprintf(w, `{"code":"UNAUTHENTICATED","detail":"rejected %s-0"}`, accessSentinel)
	}
	putCred(t, secret.File(e.storeFile), in.srv.URL, is.cred(0, time.Hour))
	code, _, errOut := e.do(context.Background(), "", e.runArgs(in.srv.URL, "--once", "--workflow-checks")...)
	if code != 0 || !strings.Contains(errOut, "workflow report failed") || !strings.Contains(errOut, "invalid_grant") {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	notContain(t, "stderr", errOut)
}

func TestSharedLoginBearerTakesNoRenewalLock(t *testing.T) { // AC11
	t.Setenv("HOME", t.TempDir())
	e, in, is := newEnv(t), newIngest(t), newShared(t, 3600)
	locks := func() []string {
		m, _ := filepath.Glob(e.storeFile + ".renew-*.lock")
		return m
	}
	e.login(in.srv.URL, patSentinel)
	if code, _, errOut := e.do(context.Background(), "", e.runArgs(in.srv.URL, "--once")...); code != 0 || len(locks()) != 0 {
		t.Fatalf("exit %d, locks %v: %s", code, locks(), errOut)
	}
	st := secret.File(e.storeFile)
	putCred(t, st, in.srv.URL, is.cred(0, time.Second))
	if code, _, errOut := e.do(context.Background(), "", e.runArgs(in.srv.URL, "--once")...); code != 0 || len(locks()) != 1 {
		t.Fatalf("exit %d, locks %v: %s", code, locks(), errOut)
	}
	if c := getCred(t, st, in.srv.URL); c.Refresh != refreshSentinel+"-1" || c.Issuer != is.srv.URL || c.ClientID != "relay" {
		t.Fatalf("stored %+v", c)
	}
}

// seen is a log writer that says when text first appears.
type seen struct {
	mu   sync.Mutex
	buf  bytes.Buffer
	text string
	hit  chan struct{}
	once sync.Once
}

func (s *seen) Write(b []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n, err := s.buf.Write(b)
	if strings.Contains(s.buf.String(), s.text) {
		s.once.Do(func() { close(s.hit) })
	}
	return n, err
}

func setWait(t *testing.T, v *time.Duration, d time.Duration) {
	t.Helper()
	old := *v
	*v = d
	t.Cleanup(func() { *v = old })
}

// onboardArgs is install or status against an OIDC HQ with a login expiring soon.
func onboardArgs(e *ienv, is *shared, cmd string) []string {
	e.hq.mode = "oidc"
	putCred(e.t, secret.File(e.store), e.server, is.cred(0, time.Second))
	if cmd == "status" {
		e.allowRepo()
	}
	return append([]string{cmd, "--repo", e.repo, "--rig", filepath.Join(e.bin, "rig")}, e.flags()...)
}

func TestSharedLoginOnboardGivesUpOnAHeldLock(t *testing.T) { // AC7
	setWait(t, &onboardLockWait, 200*time.Millisecond)
	for _, cmd := range []string{"install", "status"} {
		t.Run(cmd, func(t *testing.T) {
			e, is := newIenv(t), newShared(t, 3600)
			args := onboardArgs(e, is, cmd)
			release, err := secret.RenewLock(context.Background(), secret.File(e.store), e.server)
			if err != nil {
				t.Fatal(err)
			}
			defer release()
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			var out, errOut bytes.Buffer
			code := run(ctx, args, os.Getenv, strings.NewReader(""), &out, &errOut)
			if code != 1 || !strings.Contains(errOut.String(), "gave up after") {
				t.Fatalf("exit %s: %s", strconv.Itoa(code), errOut.String())
			}
			if n, refused := is.counts(); n+refused != 0 {
				t.Fatalf("%d token requests", n+refused)
			}
		})
	}
}

func TestSharedLoginOnboardUsesARenewedLogin(t *testing.T) { // AC10
	setWait(t, &warnWait, 50*time.Millisecond)
	for _, cmd := range []string{"install", "status"} {
		t.Run(cmd, func(t *testing.T) {
			e, is := newIenv(t), newShared(t, 3600)
			args := onboardArgs(e, is, cmd)
			st := secret.File(e.store)
			release, err := secret.RenewLock(context.Background(), st, e.server)
			if err != nil {
				t.Fatal(err)
			}
			log := &seen{text: "waiting for another process", hit: make(chan struct{})}
			var out bytes.Buffer
			done := make(chan int, 1)
			go func() { done <- run(context.Background(), args, os.Getenv, strings.NewReader(""), &out, log) }()
			select {
			case <-log.hit: // the command has read the old login and waits
			case <-time.After(20 * time.Second):
				t.Fatal("never waited for the lock")
			}
			e.hq.mu.Lock()
			e.hq.devTokens[accessSentinel+"-7"] = true
			e.hq.mu.Unlock()
			putCred(t, st, e.server, is.cred(7, time.Hour))
			release()
			code := <-done
			if n, refused := is.counts(); n+refused != 0 {
				t.Fatalf("%d token requests; exit %d %s", n+refused, code, log.buf.String())
			}
			e.hq.mu.Lock()
			defer e.hq.mu.Unlock()
			if len(e.hq.reqs) == 0 {
				t.Fatalf("no request; exit %d %s", code, log.buf.String())
			}
			for _, r := range e.hq.reqs {
				if r.Token != accessSentinel+"-7" {
					t.Fatalf("%s %s used %q", r.Method, r.Path, r.Token)
				}
			}
		})
	}
}
