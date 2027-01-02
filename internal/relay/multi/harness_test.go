package multi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AindriuB/rig-hq/internal/relay/login"
	"github.com/AindriuB/rig-hq/internal/relay/machine"
	"github.com/AindriuB/rig-hq/internal/relay/repos"
	"github.com/AindriuB/rig-hq/internal/relay/secret"
)

// The fake rig keeps each repo's data in <repo>/.git/fake. The events cursor is
// the number of lines read.
const rigScript = `#!/bin/sh
S="$(dirname "$0")"
cmd="$1"
prev=
for a in "$@"; do
  case "$prev" in --repo) REPO="$a";; --cursor-file) CF="$a";; esac
  prev="$a"
done
[ -d "$REPO" ] || exit 2
# The real rig runs git; a test that hangs git sets this.
[ -f "$S/gitfirst" ] && git -C "$REPO" rev-parse --git-dir >/dev/null 2>&1
D="$REPO/.git/fake"
if [ -f "$REPO/.git" ]; then G=$(sed 's/^gitdir: //' "$REPO/.git"); D="${G%/worktrees/*}/fake"; fi
if [ -f "$S/slow" ]; then
  mkdir -p "$S/running"
  : > "$S/running/$$"
  trap 'rm -f "$S/running/$$"' EXIT
  ls "$S/running" | wc -l >> "$S/peak"
  sleep "$(cat "$S/slow")"
fi
echo "$cmd" >> "$D/log"
case "$cmd" in
workflow) echo '{"workflow":{"name":"kit-loop","version":3}}';;
events)
  if [ -f "$D/broken" ]; then echo "rig: broken" >&2; exit 1; fi
  skip=0; [ -s "$CF" ] && skip=$(cat "$CF")
  total=$(wc -l < "$D/events")
  tail -n +$((skip+1)) "$D/events"
  echo $((total)) > "$CF" || exit 2;;
next) if [ -f "$D/next" ]; then cat "$D/next"; else echo '{"items":[{"task":"t-1","state":"implementing","action":"review","who":"agent","transitions":[]}]}'; fi;;
task) if [ -f "$D/tasks" ]; then cat "$D/tasks"; else echo '[]'; fi;;
esac
exit 0
`

// gitShim hangs or fails a git run whose arguments hold a marked string, fails
// one such run, or runs a script once before it.
const gitShim = `#!/bin/sh
S="$(dirname "$0")"
if [ -f "$S/count" ]; then echo "$*" >> "$S/count"; fi
if [ -s "$S/hang" ] && printf '%s' "$*" | grep -qF -f "$S/hang"; then exec sleep 60; fi
if [ -s "$S/fail" ] && printf '%s' "$*" | grep -qF -f "$S/fail"; then echo >> "$S/failed"; echo "fatal: broken" >&2; exit 128; fi
if [ -s "$S/once" ] && printf '%s' "$*" | grep -qF -f "$S/once" && mv "$S/once" "$S/onced" 2>/dev/null; then echo "fatal: once" >&2; exit 128; fi
if [ -s "$S/hook" ] && printf '%s' "$*" | grep -qF -f "$S/hook" && mv "$S/hookrun" "$S/hookran" 2>/dev/null; then sh "$S/hookran"; fi
exec REALGIT "$@"
`

// binDir holds the scripts every test shares, shimDir the git that can break.
var binDir, shimDir string

// TestMain isolates the whole run, so that tests can run beside each other: a
// scratch HOME, no other git config, and no real notices.
func TestMain(m *testing.M) {
	root, err := os.MkdirTemp("", "rig-relay-multi")
	if err != nil {
		panic(err)
	}
	binDir, shimDir = filepath.Join(root, "bin"), filepath.Join(root, "shim")
	home := filepath.Join(root, "home")
	git, err := exec.LookPath("git")
	if err != nil {
		panic(err)
	}
	for _, d := range []string{binDir, shimDir, home} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			panic(err)
		}
	}
	if err := os.WriteFile(filepath.Join(shimDir, "git"), []byte(strings.Replace(gitShim, "REALGIT", git, 1)), 0o755); err != nil {
		panic(err)
	}
	for name, script := range map[string]string{
		"rig":       rigScript,
		"osascript": "#!/bin/sh\nexit 0\n", "notify-send": "#!/bin/sh\nexit 0\n",
	} {
		if err := os.WriteFile(filepath.Join(binDir, name), []byte(script), 0o755); err != nil {
			panic(err)
		}
	}
	for k, v := range map[string]string{
		"HOME": home, "XDG_CONFIG_HOME": "", "GIT_CONFIG_GLOBAL": os.DevNull, "GIT_CONFIG_SYSTEM": os.DevNull,
		"PATH": binDir + string(os.PathListSeparator) + os.Getenv("PATH"),
	} {
		if err := os.Setenv(k, v); err != nil {
			panic(err)
		}
	}
	if got, err := os.UserHomeDir(); err != nil || got != home {
		panic("HOME is not the scratch one")
	}
	repos.TempRoots = nil
	watchEvery = fastWatch
	// Each harness starts many processes: a few at a time, or all of them crawl.
	flag.Parse()
	if err := flag.Set("test.parallel", "3"); err != nil {
		panic(err)
	}
	code := m.Run()
	os.RemoveAll(root)
	os.Exit(code)
}

// fastWatch is shorter than the real watch; the tests of the time limits put
// that back.
const fastWatch = 100 * time.Millisecond

type harness struct {
	t                                      *testing.T
	home, cfgDir, machine, creds, rig, bin string
	cfg                                    Config

	cancel context.CancelFunc
	done   chan struct{}

	mu      sync.Mutex
	notices [][]string

	how      ending        // of the last attempt run by hand
	lockWait time.Duration // for a renewal, in an attempt run by hand
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func write(t *testing.T, path, data string, mode os.FileMode) {
	t.Helper()
	must(t, os.MkdirAll(filepath.Dir(path), 0o700))
	must(t, os.WriteFile(path, []byte(data), mode))
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	root := t.TempDir()
	root, err := filepath.EvalSymlinks(root)
	must(t, err)
	h := &harness{t: t, home: filepath.Join(root, "home"), cfgDir: filepath.Join(root, "cfg"), bin: filepath.Join(root, "bin")}
	for _, d := range []string{h.home, h.cfgDir, h.bin} {
		must(t, os.MkdirAll(d, 0o700))
	}
	// Linked, not written: macOS checks each new script when it first runs. The
	// fake rig keeps its counts beside the link.
	h.rig = filepath.Join(h.bin, "rig")
	must(t, os.Symlink(filepath.Join(binDir, "rig"), h.rig))

	h.machine = filepath.Join(h.cfgDir, "machine.json")
	h.creds = filepath.Join(h.cfgDir, "creds.json")
	h.cfg = Config{
		MachinePath: h.machine, Rig: h.rig, Environment: "test-box", Version: "test",
		Interval: 200 * time.Millisecond, home: h.home,
		Notify: func(_ context.Context, title string, lines []string) error {
			h.mu.Lock()
			defer h.mu.Unlock()
			h.notices = append(h.notices, append([]string{title}, lines...))
			return nil
		},
	}
	t.Cleanup(h.stop)
	return h
}

// realWatch gives the test the watch the service has.
// Such a test cannot run beside others.
func (h *harness) realWatch() {
	watchEvery = time.Second
	h.t.Cleanup(func() { h.stop(); watchEvery = fastWatch })
}

// shimGit puts the git that can break on PATH; call it before start. Such a
// test cannot run beside others.
func (h *harness) shimGit() {
	h.t.Setenv("PATH", shimDir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// breakGit makes the git runs on r that hold args fail ("fail") or hang
// ("hang"); "" mends it. Only one test at a time can use each.
func (h *harness) breakGit(how string, r *testRepo, args string) {
	pattern := ""
	if args != "" {
		pattern = r.path + args + "\n"
		h.t.Cleanup(func() { _ = os.Remove(filepath.Join(shimDir, how)) })
	}
	write(h.t, filepath.Join(shimDir, how), pattern, 0o600)
}

// countGit starts a list of the git runs from now on; the function gives it. It
// needs shimGit.
func (h *harness) countGit() func() []string {
	path := filepath.Join(shimDir, "count")
	h.t.Cleanup(func() { _ = os.Remove(path) })
	write(h.t, path, "", 0o600)
	return func() []string {
		b, err := os.ReadFile(path)
		must(h.t, err)
		return strings.FieldsFunc(string(b), func(r rune) bool { return r == '\n' })
	}
}

// onGit runs script once, before the first git run on r that holds args. It
// needs shimGit.
func (h *harness) onGit(r *testRepo, args, script string) {
	h.t.Cleanup(func() {
		for _, name := range []string{"hook", "hookrun", "hookran"} {
			_ = os.Remove(filepath.Join(shimDir, name))
		}
	})
	write(h.t, filepath.Join(shimDir, "hook"), r.path+args+"\n", 0o600)
	write(h.t, filepath.Join(shimDir, "hookrun"), script+"\n", 0o700)
}

// holdLoops lets a test stop the loops between two cycles, with no request of
// theirs on its way; call it before start. hold returns when n loops wait.
func (h *harness) holdLoops() (hold func(n int), release func()) {
	var holding atomic.Bool
	held, released := make(chan struct{}, 16), make(chan time.Time)
	h.cfg.sleep = func(d time.Duration) <-chan time.Time {
		if !holding.Load() {
			return time.After(d)
		}
		held <- struct{}{} // once for each loop: it then waits for release
		return released
	}
	hold = func(n int) {
		h.t.Helper()
		holding.Store(true)
		for range n {
			select {
			case <-held:
			case <-time.After(30 * time.Second):
				h.t.Fatal("the loop did not wait")
			}
		}
	}
	release = func() {
		holding.Store(false)
		close(released)
	}
	return hold, release
}

func (h *harness) start() {
	ctx, cancel := context.WithCancel(context.Background())
	h.cancel, h.done = cancel, make(chan struct{})
	cfg, done := h.cfg, h.done
	go func() {
		defer close(done)
		if err := Run(ctx, cfg); err != nil {
			h.t.Errorf("Run: %v", err)
		}
	}()
}

func (h *harness) stop() {
	if h.cancel == nil {
		return
	}
	h.cancel()
	select {
	case <-h.done:
	case <-time.After(30 * time.Second):
		h.t.Error("Run did not return")
	}
	h.cancel = nil
}

func (h *harness) shown() [][]string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.notices)
}

func (h *harness) update(fn func(*machine.File) error) {
	h.t.Helper()
	must(h.t, machine.Update(h.machine, fn))
}

func (h *harness) allow(pattern string, s *hq, team string) {
	h.t.Helper()
	h.update(func(f *machine.File) error { return f.Allow(pattern, s.url(), team) })
}

// login stores a pasted token for s and records the store, as login does.
func (h *harness) login(s *hq, token string) {
	h.t.Helper()
	b, _ := json.Marshal(login.Credential{Kind: "bearer", Token: token})
	must(h.t, secret.File(h.creds).Set(context.Background(), s.url(), string(b)))
	must(h.t, login.Record(h.machine, s.url(), machine.Store{Kind: "file", File: h.creds}))
	must(h.t, login.Touch(h.machine))
}

type testRepo struct {
	t                     *testing.T
	name, path, commonDir string
	n                     int
}

func (r *testRepo) git(args ...string) {
	r.t.Helper()
	if out, err := exec.Command("git", append([]string{"-C", r.path}, args...)...).CombinedOutput(); err != nil {
		r.t.Fatalf("git %v: %v %s", args, err, out)
	}
}

// repo makes a repository with origin (unless url is "") and records it as rig
// does.
func (h *harness) repo(name, origin string) *testRepo {
	h.t.Helper()
	r := h.unrecorded(name, origin)
	r.record(h.home)
	return r
}

func (h *harness) unrecorded(name, origin string) *testRepo {
	h.t.Helper()
	dir := filepath.Join(filepath.Dir(h.home), "src", name)
	must(h.t, os.MkdirAll(dir, 0o755))
	r := &testRepo{t: h.t, name: name, path: dir, commonDir: filepath.Join(dir, ".git")}
	r.git("init", "-q", "-b", "main")
	if origin != "" {
		r.git("remote", "add", "origin", origin)
	}
	write(h.t, filepath.Join(r.commonDir, "fake", "events"), "", 0o644)
	must(h.t, os.MkdirAll(filepath.Join(r.commonDir, "refs", "rig", "tasks"), 0o755))
	return r
}

// record writes the file rig writes in ~/.rig/repos.
func (r *testRepo) record(home string) {
	sum := sha256.Sum256([]byte(r.commonDir))
	b, _ := json.Marshal(map[string]any{"v": 1, "commonDir": r.commonDir})
	write(r.t, filepath.Join(home, ".rig", "repos", hex.EncodeToString(sum[:8])), string(b), 0o600)
}

// event adds one event and changes what the relay watches, as rig does.
func (r *testRepo) event() string {
	r.t.Helper()
	r.n++
	id := fmt.Sprintf("ev-%s-%d", r.name, r.n)
	f, err := os.OpenFile(filepath.Join(r.commonDir, "fake", "events"), os.O_APPEND|os.O_WRONLY, 0o644)
	must(r.t, err)
	_, err = fmt.Fprintf(f, `{"format":1,"event":{"id":%q,"kind":"note","text":"text-of-%s"},"task":{"id":"t-1"}}`+"\n", id, r.name)
	must(r.t, err)
	must(r.t, f.Close())
	write(r.t, filepath.Join(r.commonDir, "refs", "rig", "tasks", id), "x", 0o644)
	return id
}

type hqReq struct {
	method, uri, token, body string
}

// hq is a fake rig-hq that keeps every request.
type hq struct {
	srv *httptest.Server
	mu  sync.Mutex

	mode       string
	teams      []string
	reqs       []hqReq
	got        map[string]time.Time // event id -> first arrival
	repoOf     map[string]string    // event id -> source.repo
	registered map[string]string    // repo -> team
	tokens     map[string]string    // repo token -> repo
	minted     int
	live       map[string]string // repo and clone id -> the token that is live
	// refuse answers 401 to every request with one of these tokens; "*" is all.
	refuse map[string]bool
	// hook, if set, may answer a request itself and then returns true.
	hook func(w http.ResponseWriter, r *http.Request, body []byte) bool
}

func newHQ(t *testing.T) *hq {
	s := &hq{mode: "builtin", teams: []string{"t1", "t2"}, got: map[string]time.Time{}, repoOf: map[string]string{},
		registered: map[string]string{}, tokens: map[string]string{}, live: map[string]string{}, refuse: map[string]bool{}}
	s.srv = httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(s.srv.Close)
	return s
}

func (s *hq) url() string { return s.srv.URL }

func (s *hq) set(fn func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	fn()
}

func (s *hq) serve(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	s.mu.Lock()
	s.reqs = append(s.reqs, hqReq{r.Method, r.URL.RequestURI(), token, string(body) + fmt.Sprint(r.Header)})
	hook := s.hook
	s.mu.Unlock()
	if hook != nil && hook(w, r, body) {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	reply := func(code int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(v)
	}
	if s.refuse["*"] || s.refuse[token] {
		reply(401, map[string]any{"code": "UNAUTHORIZED"})
		return
	}
	var m struct {
		Repo, Team string
		CloneID    string `json:"clone_id"`
		Source     struct{ Repo string }
		Events     []struct{ Event struct{ ID string } }
	}
	_ = json.Unmarshal(body, &m)
	switch {
	case r.URL.Path == "/v1/events":
		if repo, ok := s.tokens[token]; ok && repo != m.Source.Repo {
			reply(403, map[string]any{"code": "REPO_NOT_ALLOWED"})
			return
		}
		for _, e := range m.Events {
			if _, ok := s.got[e.Event.ID]; !ok {
				s.got[e.Event.ID], s.repoOf[e.Event.ID] = time.Now(), m.Source.Repo
			}
		}
		reply(200, map[string]any{"accepted": len(m.Events), "duplicates": 0, "gaps": []any{}})
	case r.URL.Path == "/v1/me":
		me := map[string]any{"subject": "dev", "mode": s.mode, "scopes": []string{"rig.read"}, "teams": s.teams}
		if repo := r.URL.Query().Get("repo"); repo != "" {
			state := "not_registered"
			if s.registered[repo] != "" {
				state = "visible"
			}
			me["repo"] = map[string]any{"state": state}
		}
		reply(200, me)
	case r.URL.Path == "/v1/repo-registrations":
		s.registered[m.Repo] = m.Team
		reply(201, map[string]any{})
	case r.URL.Path == "/v1/join-requests":
		reply(202, map[string]any{})
	case r.Method == http.MethodPost && r.URL.Path == "/v1/relay-tokens":
		s.minted++
		tok := fmt.Sprintf("svc-token-%d-%p", s.minted, s)
		s.tokens[tok] = m.Repo
		// A new token ends the live one of the same repo and clone id.
		name := m.Repo + "|" + m.CloneID
		if old := s.live[name]; old != "" {
			s.refuse[old] = true
		}
		s.live[name] = tok
		reply(201, map[string]any{"id": fmt.Sprintf("id-%d", s.minted), "token": tok, "expires_at": time.Now().Add(time.Hour)})
	case r.Method == http.MethodDelete:
		id := strings.TrimPrefix(r.URL.Path, "/v1/relay-tokens/id-")
		for tok := range s.tokens {
			if strings.HasPrefix(tok, "svc-token-"+id+"-") {
				s.refuse[tok] = true
			}
		}
		w.WriteHeader(204)
	default:
		w.WriteHeader(404)
	}
}

func (s *hq) requests() []hqReq {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.reqs)
}

// count is the requests to path; "" is every request.
func (s *hq) count(path string) (n int) {
	for _, r := range s.requests() {
		if path == "" || strings.HasPrefix(r.uri, path) {
			n++
		}
	}
	return n
}

// carrying is the requests that hold any of the texts, in path, query, headers
// or body.
func (s *hq) carrying(texts ...string) (out []string) {
	for _, r := range s.requests() {
		uri, _ := url.QueryUnescape(r.uri)
		all := r.method + " " + uri + " " + r.body
		for _, t := range texts {
			if strings.Contains(strings.ToLower(all), strings.ToLower(t)) {
				out = append(out, all)
				break
			}
		}
	}
	return out
}

func (s *hq) has(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.got[id]
	return ok
}

func eventually(t *testing.T, d time.Duration, what string, ok func() bool, detail ...func() string) {
	t.Helper()
	for end := time.Now().Add(d); ; time.Sleep(20 * time.Millisecond) {
		if ok() {
			return
		}
		if time.Now().After(end) {
			for _, read := range detail {
				what += "; status " + read()
			}
			t.Fatalf("not within %s: %s", d, what)
		}
	}
}

// arrives waits for the event at s.
func (h *harness) arrives(s *hq, id string, d time.Duration) {
	h.t.Helper()
	var history []string
	var last string
	var next time.Time
	eventually(h.t, d, "event "+id+" at the server", func() bool {
		if s.has(id) {
			return true
		}
		now := time.Now()
		if now.After(next) {
			next = now.Add(250 * time.Millisecond)
			st, _ := ReadStatus(StatusPath(h.machine))
			var states []string
			for _, p := range st.Pairs {
				if p.Server == s.url() {
					states = append(states, p.CommonDir+"="+p.State)
				}
			}
			if current := strings.Join(states, ", "); current != last {
				last = current
				history = append(history, now.Format(time.RFC3339Nano)+" "+current)
				if len(history) > 5 {
					history = history[1:]
				}
			}
		}
		return false
	}, func() string { return strings.Join(history, "\n") + "\n" + h.dump() })
}

func (h *harness) dump() string {
	b, _ := os.ReadFile(StatusPath(h.machine))
	return string(b)
}

// pair is r's entry for server in status.json.
func (h *harness) pair(r *testRepo, server string) (Pair, bool) {
	st, err := ReadStatus(StatusPath(h.machine))
	if err != nil {
		return Pair{}, false
	}
	for _, p := range st.Pairs {
		if p.CommonDir == r.commonDir && p.Server == server {
			return p, true
		}
	}
	return Pair{}, false
}

func (h *harness) state(r *testRepo, server, state string, d time.Duration) Pair {
	h.t.Helper()
	var p Pair
	eventually(h.t, d, fmt.Sprintf("%s is %s", r.name, state), func() bool {
		p, _ = h.pair(r, server)
		return p.State == state
	}, h.dump)
	return p
}
