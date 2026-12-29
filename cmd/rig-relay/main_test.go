package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/AindriuB/rig-hq/internal/relay/relayconf"
	"github.com/AindriuB/rig-hq/internal/relay/secret"
	"github.com/AindriuB/rig-hq/internal/relay/state"
)

const (
	patSentinel     = "PAT-SENTINEL-9f31"
	accessSentinel  = "ACCESS-SENTINEL-77aa"
	refreshSentinel = "REFRESH-SENTINEL-55cc"
)

// ingest is a fake rig-hq /v1/events.
type ingest struct {
	srv   *httptest.Server
	mu    sync.Mutex
	reqs  []ingestReq
	reply func(n int, w http.ResponseWriter) // n counts from 0; nil = 200
}

type ingestReq struct {
	auth   string
	ua     string
	source map[string]any
	ids    []string
}

func newIngest(t *testing.T) *ingest {
	in := &ingest{}
	in.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Source map[string]any `json:"source"`
			Events []struct {
				Event struct {
					ID string `json:"id"`
				} `json:"event"`
			} `json:"events"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		rq := ingestReq{auth: r.Header.Get("Authorization"), ua: r.Header.Get("User-Agent"), source: body.Source}
		for _, e := range body.Events {
			rq.ids = append(rq.ids, e.Event.ID)
		}
		in.mu.Lock()
		n := len(in.reqs)
		in.reqs = append(in.reqs, rq)
		in.mu.Unlock()
		if in.reply != nil {
			in.reply(n, w)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"accepted":%d,"duplicates":0,"gaps":[]}`, len(rq.ids))
	}))
	t.Cleanup(in.srv.Close)
	return in
}

func (in *ingest) count() int {
	in.mu.Lock()
	defer in.mu.Unlock()
	return len(in.reqs)
}

func (in *ingest) all() []string {
	in.mu.Lock()
	defer in.mu.Unlock()
	var out []string
	for _, r := range in.reqs {
		out = append(out, r.ids...)
	}
	return out
}

// env is one clone, a fake rig and a credential store.
type env struct {
	t         *testing.T
	repo      string
	rigDir    string
	rig       string
	cfgDir    string
	storeFile string
	config    string
}

const rigScript = `#!/bin/sh
D="$(dirname "$0")"
case "$1" in
workflow)
  if [ -f "$D/workflow" ]; then cat "$D/workflow"; else echo '{"workflow":{"name":"kit-loop","version":3}}'; fi; exit 0;;
events)
  echo "$*" >> "$D/calls"
  while [ $# -gt 0 ]; do
    if [ "$1" = "--cursor-file" ]; then CF="$2"; fi
    shift
  done
  if [ -f "$CF" ]; then cat "$CF" >> "$D/cursors"; else echo '<none>' >> "$D/cursors"; fi
  echo >> "$D/cursors"
  : > "$D/started"
  while [ -f "$D/block" ]; do sleep 0.05; done
  cat "$D/next" > "$CF"
  cat "$D/out"
  exit 0;;
esac
exit 3
`

func newEnv(t *testing.T) *env {
	t.Helper()
	e := &env{t: t, repo: t.TempDir(), rigDir: t.TempDir(), cfgDir: t.TempDir()}
	for _, args := range [][]string{
		{"init", "-q"},
		{"remote", "add", "origin", "git@github.com:Org/Repo.git"},
	} {
		if out, err := exec.Command("git", append([]string{"-C", e.repo}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	if err := os.Chmod(e.cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	e.rig = filepath.Join(e.rigDir, "rig")
	e.write(e.rig, rigScript, 0o755)
	e.events("c1", "e1", "e2", "e3")
	e.storeFile = filepath.Join(e.cfgDir, "creds.json")
	e.config = filepath.Join(e.cfgDir, "config.json")
	return e
}

func (e *env) write(p, s string, mode os.FileMode) {
	e.t.Helper()
	if err := os.WriteFile(p, []byte(s), mode); err != nil {
		e.t.Fatal(err)
	}
}

// events sets what the next fake rig scan prints and the cursor it writes.
func (e *env) events(cursor string, ids ...string) {
	var b strings.Builder
	for _, id := range ids {
		fmt.Fprintf(&b, `{"format":1,"event":{"id":%q,"kind":"note"},"task":{"id":"t-1"}}`+"\n", id)
	}
	e.write(filepath.Join(e.rigDir, "out"), b.String(), 0o644)
	e.write(filepath.Join(e.rigDir, "next"), cursor, 0o644)
}

func (e *env) maxEvents(n int) {
	e.write(e.config, fmt.Sprintf(`{"maxEvents":%d}`, n), 0o600)
}

func (e *env) readRig(name string) string {
	b, _ := os.ReadFile(filepath.Join(e.rigDir, name))
	return string(b)
}

func (e *env) base(server string) []string {
	return []string{"--server", server, "--config", e.config, "--store", "file", "--store-file", e.storeFile}
}

func (e *env) login(server, token string) {
	e.t.Helper()
	code, _, errOut := e.do(context.Background(), token+"\n", append([]string{"login", "--token"}, e.base(server)...)...)
	if code != 0 {
		e.t.Fatalf("login exit %d: %s", code, errOut)
	}
}

func (e *env) runArgs(server string, extra ...string) []string {
	return append(append([]string{"run", "--repo", e.repo, "--rig", e.rig}, e.base(server)...), extra...)
}

func (e *env) do(ctx context.Context, stdin string, args ...string) (int, string, string) {
	var out, errb bytes.Buffer
	code := run(ctx, args, func(string) string { return "" }, strings.NewReader(stdin), &out, &errb)
	return code, out.String(), errb.String()
}

// cursor returns the committed cursor of the one state directory, or "".
func (e *env) cursor() string {
	m, _ := filepath.Glob(filepath.Join(e.repo, ".git", "rig-relay", "*", "cursor"))
	if len(m) != 1 {
		return ""
	}
	b, _ := os.ReadFile(m[0])
	return string(b)
}

func notContain(t *testing.T, what string, texts ...string) {
	t.Helper()
	for _, s := range texts {
		for _, secret := range []string{patSentinel, accessSentinel, refreshSentinel} {
			if strings.Contains(s, secret) {
				t.Fatalf("%s contains a token: %q", what, s)
			}
		}
	}
}

func TestRunOncePostsInOrderThenCommits(t *testing.T) {
	e, in := newEnv(t), newIngest(t)
	e.login(in.srv.URL, patSentinel)
	code, _, errOut := e.do(context.Background(), "", e.runArgs(in.srv.URL, "--once")...)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	if got := strings.Join(in.all(), ","); got != "e1,e2,e3" {
		t.Fatalf("posted %s", got)
	}
	if e.cursor() != "c1" {
		t.Fatalf("committed cursor %q", e.cursor())
	}
	notContain(t, "stderr", errOut)
}

func TestUserAgentIsRigRelayVersion(t *testing.T) {
	e, in := newEnv(t), newIngest(t)
	e.login(in.srv.URL, patSentinel)
	if code, _, errOut := e.do(context.Background(), "", e.runArgs(in.srv.URL, "--once")...); code != 0 {
		t.Fatal(errOut)
	}
	if got, want := in.reqs[0].ua, "rig-relay/"+version; got != want {
		t.Fatalf("User-Agent %q, want %q", got, want)
	}
}

func TestSourceCarriesRepoCloneAndWorkflow(t *testing.T) {
	e, in := newEnv(t), newIngest(t)
	e.login(in.srv.URL, patSentinel)
	if code, _, errOut := e.do(context.Background(), "", e.runArgs(in.srv.URL, "--once")...); code != 0 {
		t.Fatal(errOut)
	}
	cloneID, err := os.ReadFile(filepath.Join(e.repo, ".git", "rig-relay", "clone-id"))
	if err != nil {
		t.Fatal(err)
	}
	src := in.reqs[0].source
	wf, _ := src["workflow"].(map[string]any)
	if src["repo"] != "github.com/Org/Repo" || src["clone"] != string(cloneID) || wf["name"] != "kit-loop" || wf["version"] != float64(3) {
		t.Fatalf("source %v", src)
	}
}

const wfJSON = `{"workflow":{"name":"kit-loop","version":3,"initial":"a","states":{"z":{"final":true}},"transitions":[{"from":["*"],"to":"z"},{"from":["a"],"to":"b"}]}}`

// AC3/AC4: the start line and the posted member, with and without a definition.
func TestDefinitionStartLineAndBody(t *testing.T) {
	for _, tc := range []struct {
		name, out, line string
		sent            bool
	}{
		{"sent", wfJSON, "definition=sent", true},
		{"none", `{"workflow":{"name":"kit-loop","version":3,"states":[]}}`, "definition=none reason=", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, in := newEnv(t), newIngest(t)
			e.write(filepath.Join(e.rigDir, "workflow"), tc.out, 0o644)
			e.login(in.srv.URL, patSentinel)
			code, _, errOut := e.do(context.Background(), "", e.runArgs(in.srv.URL, "--once")...)
			if code != 0 {
				t.Fatalf("exit %d: %s", code, errOut)
			}
			if !strings.Contains(errOut, "workflow=kit-loop version=3 "+tc.line) {
				t.Fatalf("start line missing %q: %s", tc.line, errOut)
			}
			wf, _ := in.reqs[0].source["workflow"].(map[string]any)
			def, has := wf["definition"].(map[string]any)
			if has != tc.sent || (has && def["initial"] != "a") {
				t.Fatalf("workflow member %v", wf)
			}
		})
	}
}

func TestFromStartOnFirstRunOrOnRequest(t *testing.T) {
	e, in := newEnv(t), newIngest(t)
	e.login(in.srv.URL, patSentinel)
	for i, extra := range [][]string{{"--once"}, {"--once"}, {"--once", "--from-start"}} {
		if code, _, errOut := e.do(context.Background(), "", e.runArgs(in.srv.URL, extra...)...); code != 0 {
			t.Fatalf("run %d exit %d: %s", i, code, errOut)
		}
	}
	calls := strings.Split(strings.TrimSpace(e.readRig("calls")), "\n")
	if len(calls) != 3 {
		t.Fatalf("calls %v", calls)
	}
	has := func(i int) bool { return strings.Contains(calls[i], "--from-start") }
	if !has(0) || has(1) || !has(2) {
		t.Fatalf("from-start flags wrong: %v", calls)
	}
}

// AC2: batch 2 of 3 keeps failing; the context ends; the cursor is unchanged
// and the next run starts from it.
func TestFailedBatchLeavesCursorAndNextRunStartsFromIt(t *testing.T) {
	e, in := newEnv(t), newIngest(t)
	e.maxEvents(1)
	e.login(in.srv.URL, patSentinel)
	if code, _, errOut := e.do(context.Background(), "", e.runArgs(in.srv.URL, "--once")...); code != 0 {
		t.Fatal(errOut)
	}
	e.events("c2", "e4", "e5", "e6")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	base := in.count()
	in.reply = func(n int, w http.ResponseWriter) {
		if n >= base+1 { // batch 2 of this run onward
			cancel()
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		fmt.Fprint(w, `{"accepted":1,"duplicates":0,"gaps":[]}`)
	}
	if code, _, errOut := e.do(ctx, "", e.runArgs(in.srv.URL, "--once")...); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	if e.cursor() != "c1" {
		t.Fatalf("cursor moved to %q", e.cursor())
	}
	in.reply = nil
	if code, _, errOut := e.do(context.Background(), "", e.runArgs(in.srv.URL, "--once")...); code != 0 {
		t.Fatal(errOut)
	}
	cursors := strings.Fields(e.readRig("cursors"))
	if last := cursors[len(cursors)-1]; last != "c1" {
		t.Fatalf("next run was given cursor %q (all %v)", last, cursors)
	}
	if e.cursor() != "c2" {
		t.Fatalf("cursor %q", e.cursor())
	}
}

func TestRejectedExitsOneWithIDsAndKeepsCursor(t *testing.T) {
	e, in := newEnv(t), newIngest(t)
	e.login(in.srv.URL, patSentinel)
	in.reply = func(n int, w http.ResponseWriter) {
		w.WriteHeader(http.StatusUnprocessableEntity)
		fmt.Fprint(w, `{"code":"INVALID_EVENTS","detail":"bad","errors":[{"index":1,"id":"e2","field":"kind","reason":"unknown"}]}`)
	}
	code, _, errOut := e.do(context.Background(), "", e.runArgs(in.srv.URL, "--once")...)
	if code != 1 || e.cursor() != "" {
		t.Fatalf("exit %d cursor %q", code, e.cursor())
	}
	for _, s := range []string{"INVALID_EVENTS", "e1,e2,e3", "id=e2"} {
		if !strings.Contains(errOut, s) {
			t.Fatalf("stderr lacks %q: %s", s, errOut)
		}
	}
	notContain(t, "stderr", errOut)
}

func TestUnauthorizedExitsOneWithLoginHint(t *testing.T) {
	e, in := newEnv(t), newIngest(t)
	e.login(in.srv.URL, patSentinel)
	in.reply = func(n int, w http.ResponseWriter) { w.WriteHeader(http.StatusUnauthorized) }
	code, _, errOut := e.do(context.Background(), "", e.runArgs(in.srv.URL, "--once")...)
	if code != 1 || e.cursor() != "" || !strings.Contains(errOut, "token refused; run rig-relay login") {
		t.Fatalf("exit %d cursor %q: %s", code, e.cursor(), errOut)
	}
	notContain(t, "stderr", errOut)
}

func TestRetryAfterHonouredThenCommitted(t *testing.T) {
	e, in := newEnv(t), newIngest(t)
	e.login(in.srv.URL, patSentinel)
	var first time.Time
	var gap time.Duration
	in.reply = func(n int, w http.ResponseWriter) {
		switch n {
		case 0:
			first = time.Now()
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusServiceUnavailable)
		default:
			gap = time.Since(first)
			fmt.Fprint(w, `{"accepted":3,"duplicates":0,"gaps":[]}`)
		}
	}
	if code, _, errOut := e.do(context.Background(), "", e.runArgs(in.srv.URL, "--once")...); code != 0 {
		t.Fatal(errOut)
	}
	if gap < time.Second || e.cursor() != "c1" {
		t.Fatalf("retried after %v, cursor %q", gap, e.cursor())
	}
}

// AC7 and f-sb3b: the lock stays held for the whole run, across GC.
func TestSecondRelayExitsOnLockWhileFirstRuns(t *testing.T) {
	e, in := newEnv(t), newIngest(t)
	e.login(in.srv.URL, patSentinel)
	e.write(filepath.Join(e.rigDir, "block"), "", 0o644)
	done := make(chan int, 1)
	go func() {
		code, _, _ := e.do(context.Background(), "", e.runArgs(in.srv.URL, "--once")...)
		done <- code
	}()
	deadline := time.Now().Add(10 * time.Second)
	for e.readRig("started") == "" && !fileExists(filepath.Join(e.rigDir, "started")) {
		if time.Now().After(deadline) {
			t.Fatal("first relay never reached rig")
		}
		time.Sleep(20 * time.Millisecond)
	}
	for i := 0; i < 3; i++ {
		runtime.GC()
	}
	code, _, errOut := e.do(context.Background(), "", e.runArgs(in.srv.URL, "--once")...)
	if code != 1 || !strings.Contains(errOut, "another relay is running for this clone") {
		t.Fatalf("second relay exit %d: %s", code, errOut)
	}
	os.Remove(filepath.Join(e.rigDir, "block"))
	if c := <-done; c != 0 {
		t.Fatalf("first relay exit %d", c)
	}
	// Released on exit: a third run takes the lock.
	if code, _, errOut := e.do(context.Background(), "", e.runArgs(in.srv.URL, "--once")...); code != 0 {
		t.Fatalf("after release exit %d: %s", code, errOut)
	}
}

func fileExists(p string) bool { _, err := os.Stat(p); return err == nil }

func TestHeldLockRefusesRun(t *testing.T) {
	e, in := newEnv(t), newIngest(t)
	e.login(in.srv.URL, patSentinel)
	if code, _, errOut := e.do(context.Background(), "", e.runArgs(in.srv.URL, "--once")...); code != 0 {
		t.Fatal(errOut)
	}
	d, err := state.Open(filepath.Join(e.repo, ".git"), in.srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	unlock, err := d.Lock()
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	code, _, errOut := e.do(context.Background(), "", e.runArgs(in.srv.URL, "--once")...)
	if code != 1 || !strings.Contains(errOut, "another relay is running") {
		t.Fatalf("exit %d: %s", code, errOut)
	}
}

func TestLoginTokenLogoutRoundTrip(t *testing.T) {
	e, in := newEnv(t), newIngest(t)
	code, out, errOut := e.do(context.Background(), patSentinel+"\n", append([]string{"login", "--token"}, e.base(in.srv.URL)...)...)
	if code != 0 {
		t.Fatalf("login exit %d: %s", code, errOut)
	}
	notContain(t, "login output", out, errOut)
	st := secret.File(e.storeFile)
	raw, err := st.Get(context.Background(), in.srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	var cred map[string]any
	if json.Unmarshal([]byte(raw), &cred) != nil || cred["kind"] != "bearer" || cred["token"] != patSentinel {
		t.Fatalf("stored %s", raw)
	}
	code, out, errOut = e.do(context.Background(), "", e.runArgs(in.srv.URL, "--once")...)
	if code != 0 || in.reqs[0].auth != "Bearer "+patSentinel {
		t.Fatalf("exit %d auth %q: %s", code, in.reqs[0].auth, errOut)
	}
	notContain(t, "run output", out, errOut)
	code, out, errOut = e.do(context.Background(), "", append([]string{"logout"}, e.base(in.srv.URL)...)...)
	if code != 0 {
		t.Fatalf("logout exit %d: %s", code, errOut)
	}
	notContain(t, "logout output", out, errOut)
	if _, err := st.Get(context.Background(), in.srv.URL); err == nil {
		t.Fatal("credential survived logout")
	}
	code, _, errOut = e.do(context.Background(), "", e.runArgs(in.srv.URL, "--once")...)
	if code != 1 || !strings.Contains(errOut, "not logged in to "+in.srv.URL) {
		t.Fatalf("exit %d: %s", code, errOut)
	}
}

func TestLoginTokenAsArgumentIsUsageError(t *testing.T) {
	e := newEnv(t)
	code, _, errOut := e.do(context.Background(), "", append([]string{"login", "--token", patSentinel}, e.base("http://127.0.0.1:1")...)...)
	if code != 2 {
		t.Fatalf("exit %d", code)
	}
	notContain(t, "stderr", errOut)
}

func TestLoginRejectsEmptyStdinAndBadModes(t *testing.T) {
	e := newEnv(t)
	base := e.base("http://127.0.0.1:1")
	for name, c := range map[string]struct {
		stdin string
		args  []string
	}{
		"empty stdin": {"\n", []string{"login", "--token"}},
		"no mode":     {"", []string{"login"}},
		"both modes":  {"x\n", []string{"login", "--token", "--device"}},
		"no issuer":   {"", []string{"login", "--device", "--client-id", "c"}},
	} {
		if code, _, _ := e.do(context.Background(), c.stdin, append(c.args, base...)...); code != 2 {
			t.Errorf("%s: exit %d", name, code)
		}
	}
}

type issuer struct {
	srv       *httptest.Server
	mu        sync.Mutex
	refreshes int
}

func newIssuer(t *testing.T) *issuer {
	is := &issuer{}
	mux := http.NewServeMux()
	is.srv = httptest.NewServer(mux)
	t.Cleanup(is.srv.Close)
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{
			"issuer": is.srv.URL, "authorization_endpoint": is.srv.URL + "/auth", "token_endpoint": is.srv.URL + "/token",
			"jwks_uri": is.srv.URL + "/jwks", "device_authorization_endpoint": is.srv.URL + "/device",
		})
	})
	mux.HandleFunc("/device", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"device_code": "dc", "user_code": "WXYZ-1234",
			"verification_uri": "https://issuer.example/activate", "expires_in": 60, "interval": 1})
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		w.Header().Set("Content-Type", "application/json")
		if r.PostForm.Get("grant_type") == "refresh_token" {
			is.mu.Lock()
			is.refreshes++
			is.mu.Unlock()
			json.NewEncoder(w).Encode(map[string]any{"access_token": accessSentinel + "-2", "refresh_token": refreshSentinel + "-2", "expires_in": 3600})
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"access_token": accessSentinel, "refresh_token": refreshSentinel, "expires_in": 3600})
	})
	return is
}

// AC10 and AC11: device login stores an oidc credential; an expired access
// token is refreshed and the stored credential rewritten; no token is printed.
func TestDeviceLoginAndRefreshOnRun(t *testing.T) {
	e, in, is := newEnv(t), newIngest(t), newIssuer(t)
	args := append([]string{"login", "--device", "--issuer", is.srv.URL, "--client-id", "relay", "--scope", "rig.events:write"}, e.base(in.srv.URL)...)
	code, out, errOut := e.do(context.Background(), "", args...)
	if code != 0 {
		t.Fatalf("login exit %d: %s", code, errOut)
	}
	if !strings.Contains(errOut, "https://issuer.example/activate") || !strings.Contains(errOut, "WXYZ-1234") {
		t.Fatalf("prompt missing: %s", errOut)
	}
	notContain(t, "login output", out, errOut)
	st := secret.File(e.storeFile)
	raw, err := st.Get(context.Background(), in.srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	var cred credential
	if err := json.Unmarshal([]byte(raw), &cred); err != nil || cred.Kind != "oidc" || cred.Access != accessSentinel ||
		cred.Refresh != refreshSentinel || cred.Issuer != is.srv.URL || cred.ClientID != "relay" || len(cred.Scopes) != 1 {
		t.Fatalf("stored %s (%v)", raw, err)
	}
	cred.Expiry = time.Now().Add(-time.Hour)
	b, _ := json.Marshal(cred)
	if err := st.Set(context.Background(), in.srv.URL, string(b)); err != nil {
		t.Fatal(err)
	}
	code, out, errOut = e.do(context.Background(), "", e.runArgs(in.srv.URL, "--once")...)
	if code != 0 {
		t.Fatalf("run exit %d: %s", code, errOut)
	}
	notContain(t, "run output", out, errOut)
	if is.refreshes != 1 || in.reqs[0].auth != "Bearer "+accessSentinel+"-2" {
		t.Fatalf("refreshes %d auth %q", is.refreshes, in.reqs[0].auth)
	}
	raw, _ = st.Get(context.Background(), in.srv.URL)
	var after credential
	if json.Unmarshal([]byte(raw), &after) != nil || after.Access != accessSentinel+"-2" || after.Refresh != refreshSentinel+"-2" ||
		after.Issuer != is.srv.URL || !after.Expiry.After(time.Now()) {
		t.Fatalf("stored after refresh: %s", raw)
	}
}

func TestUsageErrors(t *testing.T) {
	e := newEnv(t)
	noServer := []string{"--config", e.config, "--store", "file", "--store-file", e.storeFile}
	cases := map[string][]string{
		"no args":            {},
		"unknown command":    {"frobnicate"},
		"run unknown flag":   {"run", "--bogus"},
		"login unknown flag": {"login", "--bogus"},
		"logout unknown":     {"logout", "--bogus"},
		"run no server":      append([]string{"run", "--repo", e.repo}, noServer...),
		"login no flags":     {"login"},
		"login no server":    append([]string{"login", "--token"}, noServer...),
		"logout no server":   append([]string{"logout"}, noServer...),
		"run stray arg":      {"run", "stray"},
	}
	for name, args := range cases {
		t.Run(name, func(t *testing.T) {
			code, _, errOut := e.do(context.Background(), "x\n", args...)
			if code != 2 {
				t.Fatalf("exit %d", code)
			}
			if name != "no args" && !strings.HasPrefix(errOut, "rig-relay:") {
				t.Fatalf("stderr %q does not start with rig-relay:", errOut)
			}
			if !strings.Contains(errOut, "rig-relay") {
				t.Fatalf("stderr %q does not name rig-relay", errOut)
			}
		})
	}
}

func TestVersion(t *testing.T) {
	code, out, _ := newEnv(t).do(context.Background(), "", "version")
	if code != 0 || out != "rig-relay "+version+"\n" {
		t.Fatalf("exit %d out %q", code, out)
	}
}

func TestLoginTokenEqualsFormDoesNotEchoToken(t *testing.T) {
	e := newEnv(t)
	code, out, errOut := e.do(context.Background(), "", append([]string{"login", "--token=" + patSentinel}, e.base("http://127.0.0.1:1")...)...)
	if code != 2 {
		t.Fatalf("exit %d", code)
	}
	notContain(t, "output", out, errOut)
}

func TestInGitTreePathsAreRefused(t *testing.T) {
	e := newEnv(t)
	sub := filepath.Join(e.repo, "sub", "dir")
	inStore := filepath.Join(sub, "cred.json")
	inCfg := filepath.Join(sub, "cfg.json")
	e.write(filepath.Join(e.repo, "f"), "x", 0o644)
	for _, args := range [][]string{
		{"-c", "user.name=t", "-c", "user.email=t@t", "add", "f"},
		{"-c", "user.name=t", "-c", "user.email=t@t", "commit", "-qm", "i"},
	} {
		if out, err := exec.Command("git", append([]string{"-C", e.repo}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	wt := filepath.Join(t.TempDir(), "wt")
	if out, err := exec.Command("git", "-C", e.repo, "worktree", "add", "-q", wt).CombinedOutput(); err != nil {
		t.Fatalf("worktree add: %v %s", err, out)
	}
	srv := "http://127.0.0.1:1"
	ctx := context.Background()

	code, _, errOut := e.do(ctx, patSentinel+"\n", "login", "--token", "--server", srv, "--config", e.config, "--store", "file", "--store-file", inStore)
	if code != 2 || !strings.Contains(errOut, inStore) {
		t.Fatalf("login: exit %d, stderr %q", code, errOut)
	}
	notContain(t, "stderr", errOut)
	if fileExists(inStore) || fileExists(sub) {
		t.Fatal("refused login wrote into the working tree")
	}
	if code, _, errOut = e.do(ctx, "", "logout", "--server", srv, "--config", e.config, "--store", "file", "--store-file", inStore); code != 2 {
		t.Fatalf("logout: exit %d %s", code, errOut)
	}
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	e.write(inCfg, `{}`, 0o600)
	for name, args := range map[string][]string{
		"run in repo subdir, store":   {"run", "--repo", sub, "--rig", e.rig, "--server", srv, "--config", e.config, "--store", "file", "--store-file", inStore},
		"run in repo subdir, config":  {"run", "--repo", sub, "--rig", e.rig, "--server", srv, "--config", inCfg, "--store", "file", "--store-file", e.storeFile},
		"run linked worktree, store":  {"run", "--repo", wt, "--rig", e.rig, "--server", srv, "--config", e.config, "--store", "file", "--store-file", filepath.Join(e.repo, "c.json")},
		"run linked worktree, config": {"run", "--repo", wt, "--rig", e.rig, "--server", srv, "--config", filepath.Join(wt, "cfg.json"), "--store", "file", "--store-file", e.storeFile},
	} {
		if code, _, errOut := e.do(ctx, "", args...); code != 2 {
			t.Errorf("%s: exit %d %s", name, code, errOut)
		}
	}
	// Outside any git tree is accepted.
	e.login(srv, patSentinel)
}

func TestStoreFileSymlinkInsideCloneIsRefused(t *testing.T) {
	e := newEnv(t)
	outside := filepath.Join(t.TempDir(), "cred.json")
	e.write(outside, "{}", 0o600)
	link := filepath.Join(e.repo, "link.json")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	var stderr strings.Builder
	_, code := loadConf(common{server: "http://127.0.0.1:1", config: e.config, store: "file", storeFile: link}, relayconf.Overrides{}, func(string) string { return "" }, &stderr)
	if code != 2 || !strings.Contains(stderr.String(), "git working tree") {
		t.Fatalf("exit %d, stderr %q", code, stderr.String())
	}
}

// refusedLogin runs a file-store login for storeFile and requires exit 2 with
// stderr naming it.
func (e *env) refusedLogin(storeFile string) {
	e.t.Helper()
	code, _, errOut := e.do(context.Background(), patSentinel+"\n", "login", "--token", "--server", "http://127.0.0.1:1", "--config", e.config, "--store", "file", "--store-file", storeFile)
	if code != 2 || !strings.Contains(errOut, storeFile) {
		e.t.Fatalf("exit %d, stderr %q", code, errOut)
	}
	notContain(e.t, "stderr", errOut)
}

func TestStoreFileThroughSymlinkDotDotIsRefused(t *testing.T) {
	e := newEnv(t)
	sub := filepath.Join(e.repo, "sub")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	out := t.TempDir()
	if err := os.Chmod(out, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(sub, filepath.Join(out, "link")); err != nil {
		t.Fatal(err)
	}
	e.refusedLogin(out + "/link/../c.json")
	if fileExists(filepath.Join(e.repo, "c.json")) || fileExists(filepath.Join(out, "c.json")) {
		t.Fatal("refused login created a file")
	}
}

func TestRelativeStoreFileThroughSymlinkCwdIsRefused(t *testing.T) {
	e := newEnv(t)
	sub := filepath.Join(e.repo, "sub")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	out := t.TempDir()
	link := filepath.Join(out, "link")
	if err := os.Symlink(sub, link); err != nil {
		t.Fatal(err)
	}
	t.Chdir(link)
	e.refusedLogin("../c.json")
	if fileExists(filepath.Join(e.repo, "c.json")) || fileExists(filepath.Join(out, "c.json")) {
		t.Fatal("refused login created a file")
	}
}

func TestStoreFileSymlinkToCloneFileIsRefusedUnread(t *testing.T) {
	e := newEnv(t)
	target := filepath.Join(e.repo, "c.json")
	e.write(target, "CLONE-FILE-SENTINEL", 0o600)
	link := filepath.Join(t.TempDir(), "c.json")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	code, _, errOut := e.do(context.Background(), patSentinel+"\n", "login", "--token", "--server", "http://127.0.0.1:1", "--config", e.config, "--store", "file", "--store-file", link)
	if code != 2 || !strings.Contains(errOut, link) || strings.Contains(errOut, "CLONE-FILE-SENTINEL") {
		t.Fatalf("exit %d, stderr %q", code, errOut)
	}
	if b, _ := os.ReadFile(target); string(b) != "CLONE-FILE-SENTINEL" {
		t.Fatalf("clone file changed: %q", b)
	}
}

func TestStoreFileDotDotAfterMissingComponentIsRefused(t *testing.T) {
	e := newEnv(t)
	tmp := t.TempDir()
	if err := os.Chmod(tmp, 0o700); err != nil {
		t.Fatal(err)
	}
	e.refusedLogin(tmp + "/new/../c.json")
	if fileExists(filepath.Join(tmp, "new")) || fileExists(filepath.Join(tmp, "c.json")) {
		t.Fatal("refused login created a path")
	}
}

func TestStoreFileSymlinkOutsideCloneIsWrittenThrough(t *testing.T) {
	e := newEnv(t)
	dir, linkDir := t.TempDir(), t.TempDir()
	for _, d := range []string{dir, linkDir} {
		if err := os.Chmod(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	target := filepath.Join(dir, "target.json")
	link := filepath.Join(linkDir, "link.json")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	e.storeFile = link
	srv := "http://127.0.0.1:1"
	e.login(srv, patSentinel)
	if fi, err := os.Lstat(link); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("link replaced: %v %v", fi, err)
	}
	raw, err := secret.File(target).Get(context.Background(), srv)
	if err != nil || !strings.Contains(raw, patSentinel) {
		t.Fatalf("target lacks token: %v", err)
	}
}

func TestDefaultStoreFileInGitHomeIsRefused(t *testing.T) {
	home := t.TempDir()
	if err := os.Mkdir(filepath.Join(home, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", "")
	cfg := filepath.Join(t.TempDir(), "cfg.json")
	var stderr strings.Builder
	_, code := loadConf(common{server: "http://127.0.0.1:1", config: cfg, store: "file"}, relayconf.Overrides{}, func(string) string { return "" }, &stderr)
	if code != 2 || !strings.Contains(stderr.String(), "git working tree") {
		t.Fatalf("exit %d, stderr %q", code, stderr.String())
	}
}

func TestUserConfigDirInCloneRefusesDefaultConfig(t *testing.T) {
	e := newEnv(t)
	t.Setenv("HOME", e.repo)
	t.Setenv("XDG_CONFIG_HOME", e.repo)
	ucd, err := os.UserConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	if rel, err := filepath.Rel(e.repo, ucd); err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		t.Fatalf("os.UserConfigDir() = %q, not inside clone %q", ucd, e.repo)
	}
	var stderr strings.Builder
	_, code := loadConf(common{server: "http://127.0.0.1:1", store: "keychain"}, relayconf.Overrides{}, func(string) string { return "" }, &stderr)
	if code != 2 || !strings.Contains(stderr.String(), "git working tree") {
		t.Fatalf("exit %d, stderr %q", code, stderr.String())
	}
}

func TestKeychainStoreIgnoresDefaultStoreFileInGitHome(t *testing.T) {
	home := t.TempDir()
	if err := os.Mkdir(filepath.Join(home, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", "")
	cfg := filepath.Join(t.TempDir(), "cfg.json")
	var stderr strings.Builder
	_, code := loadConf(common{server: "http://127.0.0.1:1", config: cfg, store: "keychain"}, relayconf.Overrides{}, func(string) string { return "" }, &stderr)
	if code != 0 {
		t.Fatalf("keychain refused: exit %d, stderr %q", code, stderr.String())
	}
}

// AC4: a credential store whose Set fails does not stop the relay; the stop
// flushes once more and the exit code is the normal one.
func TestRunKeepsPostingWhenTokenSaveFails(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	e, in, is := newEnv(t), newIngest(t), newIssuer(t)
	args := append([]string{"login", "--device", "--issuer", is.srv.URL, "--client-id", "relay"}, e.base(in.srv.URL)...)
	if code, _, errOut := e.do(context.Background(), "", args...); code != 0 {
		t.Fatalf("login exit %d: %s", code, errOut)
	}
	st := secret.File(e.storeFile)
	raw, err := st.Get(context.Background(), in.srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	var cred credential
	if err := json.Unmarshal([]byte(raw), &cred); err != nil {
		t.Fatal(err)
	}
	cred.Expiry = time.Now().Add(-time.Hour)
	b, _ := json.Marshal(cred)
	if err := st.Set(context.Background(), in.srv.URL, string(b)); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(e.cfgDir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(e.cfgDir, 0o700) })

	defer churn(t, e.repo)()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	type res struct {
		code   int
		errOut string
	}
	done := make(chan res, 1)
	go func() {
		code, _, errOut := e.do(ctx, "", e.runArgs(in.srv.URL, "--interval", "200ms")...)
		done <- res{code, errOut}
	}()
	deadline := time.Now().Add(20 * time.Second)
	for in.count() < 3 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	r := <-done
	if in.count() < 3 {
		t.Fatalf("only %d posts; stderr %s", in.count(), r.errOut)
	}
	if r.code != 0 {
		t.Fatalf("exit %d: %s", r.code, r.errOut)
	}
	if n := strings.Count(r.errOut, "cannot save refreshed tokens"); n != 1 {
		t.Fatalf("%d save warnings: %s", n, r.errOut)
	}
	if !strings.Contains(r.errOut, "next start may need rig-relay login") {
		t.Fatalf("no flush error: %s", r.errOut)
	}
	notContain(t, "stderr", r.errOut)
}

func TestUsageNamesLaunchAgentAndExplainsD(t *testing.T) {
	_, _, errOut := newEnv(t).do(context.Background(), "")
	for _, w := range []string{"LaunchAgent on macOS", "D is a duration", "--timer D (at least 1m)", "--interval"} {
		if !strings.Contains(errOut, w) {
			t.Fatalf("usage lacks %q", w)
		}
	}
}

func withHostname(t *testing.T, h string, err error) {
	t.Helper()
	old := relayconf.Hostname
	relayconf.Hostname = func() (string, error) { return h, err }
	t.Cleanup(func() { relayconf.Hostname = old })
	t.Cleanup(relayconf.ForceHostnameOnly())
}

func TestRunSendsEnvironmentAndLogsIt(t *testing.T) { // AC3, AC4
	withHostname(t, "box.lan", nil)
	for _, tc := range []struct {
		args    []string
		want    any
		logWant string
	}{
		{[]string{"--environment", "homelab"}, "homelab", "environment=homelab environment_source=flag"},
		{nil, "box", "environment=box environment_source=hostname"},
	} {
		e, in := newEnv(t), newIngest(t)
		e.login(in.srv.URL, patSentinel)
		code, _, errOut := e.do(context.Background(), "", e.runArgs(in.srv.URL, append([]string{"--once"}, tc.args...)...)...)
		if code != 0 {
			t.Fatal(errOut)
		}
		if got := in.reqs[0].source["environment"]; got != tc.want {
			t.Fatalf("environment %v, want %v", got, tc.want)
		}
		if !strings.Contains(errOut, tc.logWant) {
			t.Fatalf("stderr %q lacks %q", errOut, tc.logWant)
		}
	}
}

func TestRunWithoutLabelOmitsMember(t *testing.T) { // AC3, AC4
	withHostname(t, "", errors.New("no hostname"))
	e, in := newEnv(t), newIngest(t)
	e.login(in.srv.URL, patSentinel)
	code, _, errOut := e.do(context.Background(), "", e.runArgs(in.srv.URL, "--once")...)
	if code != 0 {
		t.Fatal(errOut)
	}
	if _, ok := in.reqs[0].source["environment"]; ok {
		t.Fatalf("source %v", in.reqs[0].source)
	}
	if !strings.Contains(errOut, "environment_source=none") || strings.Contains(errOut, "environment=") {
		t.Fatalf("stderr %q", errOut)
	}
}

func TestRunRefusesBadEnvironment(t *testing.T) { // AC1
	e, in := newEnv(t), newIngest(t)
	e.login(in.srv.URL, patSentinel)
	code, _, errOut := e.do(context.Background(), "", e.runArgs(in.srv.URL, "--once", "--environment", strings.Repeat("a", 129))...)
	if code != 2 || !strings.Contains(errOut, "--environment") {
		t.Fatalf("exit %d: %s", code, errOut)
	}
}

func TestRunRefusesRawInvalidUTF8ConfigEnvironment(t *testing.T) { // AC3
	e, in := newEnv(t), newIngest(t)
	e.login(in.srv.URL, patSentinel)
	e.write(e.config, "{\"environment\":\"a\xffb\"}", 0o600)
	code, _, errOut := e.do(context.Background(), "", e.runArgs(in.srv.URL, "--once")...)
	if code != 2 || !strings.Contains(errOut, "environment") || in.count() != 0 {
		t.Fatalf("exit %d sent %d: %s", code, in.count(), errOut)
	}
}

func TestPinnedEnvironment(t *testing.T) { // AC6
	for src, want := range map[string]string{"flag": "x", "env": "x", "config": "", "hostname": "", "none": ""} {
		if got := pinnedEnvironment(relayconf.Config{Environment: "x", EnvironmentSource: src}); got != want {
			t.Errorf("%s: %q", src, got)
		}
	}
}
