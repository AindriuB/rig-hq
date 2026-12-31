package main

// End-to-end proof of relay onboarding: a real rig-hq (builtin auth, Postgres)
// and rig-relay run as a subprocess against a temporary clone. Every scenario
// has its own database, HOME and fake service manager; nothing reaches the
// real user's services, keychain or config.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/AindriuB/rig-hq/internal/relay/onboard"
	"github.com/AindriuB/rig-hq/internal/store/postgres/pgtest"
	"github.com/jackc/pgx/v5"
)

const onbChildEnv = "RIGRELAY_E2E_CHILD"

// init turns this test binary into rig-relay when onbChildEnv is set. Off
// Linux the real binary would call /bin/launchctl, which a test cannot
// redirect, so there the child plays Linux and uses the fake systemctl.
func init() {
	if os.Getenv(onbChildEnv) != "1" {
		return
	}
	installGOOS, lingerDir = "linux", os.Getenv("RIGRELAY_E2E_LINGER")
	os.Exit(run(context.Background(), os.Args[1:], os.Getenv, os.Stdin, os.Stdout, os.Stderr))
}

type lockedBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuf) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// onbEnv is one scenario: database, HQ, fake service manager and temp HOME.
type onbEnv struct {
	t        *testing.T
	dsn      string
	hqBin    string
	relayBin string
	base     []string // environment for rig, git and the relay
	srvEnv   []string // environment for rig-hq
	home     string
	linger   string
	calls    string
	cfgPath  string
	store    string
	unitDir  string
	addr     string
	server   string

	srv    *exec.Cmd
	srvLog *lockedBuf
	done   chan struct{}

	db      *pgx.Conn
	secrets []string
	seen    map[string]bool
}

func newOnb(t *testing.T) *onbEnv {
	t.Helper()
	dsn := pgtest.DSN(t) // skips when RIGHQ_TEST_DATABASE_URL is unset
	rigPath, err := exec.LookPath("rig")
	if err != nil {
		t.Fatalf("rig is not on PATH (CI installs it; locally: go install github.com/AindriuB/rig/cmd/rig@v0.9.0): %v", err)
	}
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Fatalf("git is not on PATH: %v", err)
	}
	e := &onbEnv{t: t, dsn: dsn, seen: map[string]bool{}}
	bin, fake := t.TempDir(), t.TempDir()
	e.home, e.linger = t.TempDir(), t.TempDir()
	e.hqBin = filepath.Join(bin, "rig-hq")
	e2eRun(t, os.Environ(), "", "", "go", "build", "-o", e.hqBin, "github.com/AindriuB/rig-hq/cmd/rig-hq")
	if runtime.GOOS == "linux" {
		e.relayBin = filepath.Join(bin, "rig-relay")
		e2eRun(t, os.Environ(), "", "", "go", "build", "-o", e.relayBin, "github.com/AindriuB/rig-hq/cmd/rig-relay")
	}

	e.calls = filepath.Join(fake, "calls")
	// The fake service manager reports every unit active.
	writeExec(t, filepath.Join(fake, "systemctl"), "#!/bin/sh\necho \"systemctl $*\" >> '"+e.calls+"'\n[ \"$2\" = is-active ] && echo active\nexit 0\n")
	writeExec(t, filepath.Join(fake, "loginctl"), "#!/bin/sh\necho \"loginctl $*\" >> '"+e.calls+"'\nexit 0\n")

	cfgHome := filepath.Join(e.home, "cfg")
	e.unitDir = filepath.Join(cfgHome, "systemd", "user")
	e.cfgPath = filepath.Join(e.home, "relay-config", "config.json")
	e.store = filepath.Join(e.home, "creds", "relay.json")
	e.base = []string{
		"HOME=" + e.home, "XDG_CONFIG_HOME=" + cfgHome, "USER=e2e",
		"PATH=" + strings.Join([]string{fake, filepath.Dir(rigPath), filepath.Dir(gitPath), "/usr/bin", "/bin"}, ":"),
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null", "RIG_WORKFLOW=basic",
	}

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	e.addr = l.Addr().String()
	l.Close()
	e.server = "http://" + e.addr
	e.srvEnv = append(append([]string{}, e.base...), "RIGHQ_DATABASE_URL="+dsn, "RIGHQ_LISTEN="+e.addr, "RIGHQ_PUBLIC_URL="+e.server)
	e2eRun(t, e.srvEnv, "", "", e.hqBin, "migrate")
	e.startHQ()
	t.Cleanup(e.stopHQ)
	return e
}

// serve runs the service, which the fake service manager does not.
func (e *onbEnv) serve() {
	e.t.Helper()
	cmd := exec.Command(os.Args[0], "serve", "--config", e.cfgPath)
	cmd.Env = append(append([]string{}, e.base...), onbChildEnv+"=1", "RIGRELAY_E2E_LINGER="+e.linger)
	log := &lockedBuf{}
	cmd.Stdout, cmd.Stderr = log, log
	if err := cmd.Start(); err != nil {
		e.t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	e.t.Cleanup(func() {
		// Not os.Interrupt: a shell's & leaves SIGINT ignored, and the child has no handler.
		_ = cmd.Process.Signal(syscall.SIGTERM)
		select {
		case <-done:
		case <-time.After(30 * time.Second):
			_ = cmd.Process.Kill()
			<-done
		}
		if e.t.Failed() {
			e.t.Log(log.String())
		}
	})
}

func writeExec(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
}

func (e *onbEnv) startHQ() {
	e.t.Helper()
	e.srvLog = &lockedBuf{}
	srv := exec.Command(e.hqBin, "serve")
	srv.Env = e.srvEnv
	srv.Stdout, srv.Stderr = e.srvLog, e.srvLog
	if err := srv.Start(); err != nil {
		e.t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { srv.Wait(); close(done) }()
	e.srv, e.done = srv, done
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		if c, _ := e.api("GET", "/v1/me", "", nil); c == http.StatusUnauthorized {
			return
		}
		if time.Now().After(deadline) {
			e.t.Fatalf("rig-hq never served: %s", e.srvLog.String())
		}
	}
}

func (e *onbEnv) stopHQ() {
	if e.srv == nil {
		return
	}
	e.srv.Process.Signal(os.Interrupt)
	select {
	case <-e.done:
	case <-time.After(30 * time.Second):
		e.srv.Process.Kill()
		<-e.done
	}
	e.srv = nil
}

func (e *onbEnv) api(method, path, token string, body any) (int, []byte) {
	e.t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, e.server+path, rd)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		return 0, []byte(err.Error())
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b
}

func (e *onbEnv) admin(args ...string) string {
	e.t.Helper()
	return e2eRun(e.t, e.srvEnv, "", "", e.hqBin, append([]string{"admin"}, args...)...)
}

// userToken makes a builtin token for subject; scopes default to a reader.
func (e *onbEnv) userToken(subject string, scopes ...string) string {
	e.t.Helper()
	if len(scopes) == 0 {
		scopes = []string{"rig.read"}
	}
	args := []string{"token", "create", "--subject", subject}
	for _, s := range scopes {
		args = append(args, "--scope", s)
	}
	tok := strings.SplitN(e.admin(args...), "\n", 2)[0]
	e.addSecret(tok)
	return tok
}

// invite issues an invite and returns the full "<url>#<code>" string.
func (e *onbEnv) invite(team, subject string) string {
	e.t.Helper()
	inv := strings.SplitN(e.admin("team", "invite", team, "--subject", subject), "\n", 2)[0]
	if !strings.Contains(inv, "#rhqi_") {
		e.t.Fatalf("not an invite: %q", inv)
	}
	e.addSecret(inv)
	e.addSecret(inv[strings.Index(inv, "#")+1:])
	return inv
}

func (e *onbEnv) addSecret(s string) {
	if len(s) < 8 || e.seen[s] {
		return
	}
	e.seen[s] = true
	sum := sha256.Sum256([]byte(s))
	e.secrets = append(e.secrets, s, hex.EncodeToString(sum[:]))
}

func (e *onbEnv) conn() *pgx.Conn {
	e.t.Helper()
	if e.db == nil {
		c, err := pgx.Connect(context.Background(), e.dsn)
		if err != nil {
			e.t.Fatal(err)
		}
		e.t.Cleanup(func() { c.Close(context.Background()) })
		e.db = c
	}
	return e.db
}

func (e *onbEnv) count(sql string, args ...any) int {
	e.t.Helper()
	var n int
	if err := e.conn().QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
		e.t.Fatalf("%s: %v", sql, err)
	}
	return n
}

// refreshSecrets learns every credential now stored on the client side, and
// the hashes the server keeps of tokens and invites.
func (e *onbEnv) refreshSecrets() {
	if b, err := os.ReadFile(e.store); err == nil {
		m := map[string]string{}
		if json.Unmarshal(b, &m) == nil {
			for _, v := range m {
				var c struct{ Token string }
				if json.Unmarshal([]byte(v), &c) == nil {
					e.addSecret(c.Token)
				}
			}
		}
	}
	for _, q := range []string{`select hash from tokens`, `select code_hash from invites`} {
		rows, err := e.conn().Query(context.Background(), q)
		if err != nil {
			e.t.Fatal(err)
		}
		for rows.Next() {
			var h string
			rows.Scan(&h)
			e.addSecret(h)
		}
		rows.Close()
	}
}

// storedCred returns the credential stored under account, or false.
func (e *onbEnv) storedCred(account string) (struct{ Token, ID string }, bool) {
	var c struct{ Token, ID string }
	b, err := os.ReadFile(e.store)
	if err != nil {
		return c, false
	}
	m := map[string]string{}
	if json.Unmarshal(b, &m) != nil || m[account] == "" {
		return c, false
	}
	json.Unmarshal([]byte(m[account]), &c)
	return c, true
}

// devToken is the developer token install stored under the server URL.
func (e *onbEnv) devToken() string {
	e.t.Helper()
	c, ok := e.storedCred(e.server)
	if !ok || c.Token == "" {
		e.t.Fatalf("no developer credential stored for %s", e.server)
	}
	return c.Token
}

// leaks lists the secrets that appear in text, compared without case so a
// hex digest in either case is found.
func onbLeaks(text string, secrets []string) []string {
	var out []string
	low := strings.ToLower(text)
	for _, s := range secrets {
		if strings.Contains(low, strings.ToLower(s)) {
			out = append(out, fmt.Sprintf("a %d-char secret", len(s)))
		}
	}
	return out
}

type relOut struct {
	stdout, stderr string
	code           int
}

// relay runs rig-relay <sub> for the clone with the scenario's config and
// file credential store, then fails the test if its output leaks a secret.
func (e *onbEnv) relay(clone, stdin, sub string, extra ...string) relOut {
	e.t.Helper()
	args := []string{sub, "--repo", clone, "--config", e.cfgPath, "--store", "file", "--store-file", e.store}
	return e.relayRaw(stdin, append(args, extra...)...)
}

func (e *onbEnv) relayRaw(stdin string, args ...string) relOut {
	e.t.Helper()
	r := e.exec(stdin, args...)
	if l := e.leaksIn(r); len(l) > 0 {
		e.t.Errorf("rig-relay %s leaked %v\nstdout: %s\nstderr: %s", args[0], l, r.stdout, r.stderr)
	}
	return r
}

// leaksIn lists the secrets the scenario knows that r's output holds.
func (e *onbEnv) leaksIn(r relOut) []string {
	e.refreshSecrets()
	return onbLeaks(r.stdout+"\n"+r.stderr, e.secrets)
}

// exec runs rig-relay and returns what it said, without the leak check.
func (e *onbEnv) exec(stdin string, args ...string) relOut {
	e.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	env := append([]string{}, e.base...)
	var cmd *exec.Cmd
	if e.relayBin != "" {
		cmd = exec.CommandContext(ctx, e.relayBin, args...)
	} else {
		self, err := os.Executable()
		if err != nil {
			e.t.Fatal(err)
		}
		cmd = exec.CommandContext(ctx, self, args...)
		env = append(env, onbChildEnv+"=1", "RIGRELAY_E2E_LINGER="+e.linger)
	}
	cmd.Env = env
	cmd.Stdin = strings.NewReader(stdin)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	code := 0
	if err != nil {
		ee, ok := err.(*exec.ExitError)
		if !ok {
			e.t.Fatalf("rig-relay %v: %v", args[0], err)
		}
		code = ee.ExitCode()
	}
	return relOut{out.String(), errb.String(), code}
}

func (r relOut) report(t *testing.T) onboard.Report {
	t.Helper()
	var rep onboard.Report
	if err := json.Unmarshal([]byte(r.stdout), &rep); err != nil {
		t.Fatalf("stdout is not one report: %v\nstdout: %s\nstderr: %s", err, r.stdout, r.stderr)
	}
	return rep
}

// want asserts the report's state and exit code.
func (r relOut) want(t *testing.T, state string, code int) onboard.Report {
	t.Helper()
	rep := r.report(t)
	if rep.State != state || r.code != code {
		t.Fatalf("want state %s exit %d, got state %s exit %d (error %q)\nstderr: %s", state, code, rep.State, r.code, rep.Error, r.stderr)
	}
	return rep
}

// newClone makes a git clone for url with n tasks.
func (e *onbEnv) newClone(url string, n int, remotes ...string) string {
	e.t.Helper()
	dir := e.t.TempDir()
	git := func(args ...string) { e2eRun(e.t, e.base, dir, "", "git", args...) }
	git("init", "-q", ".")
	if len(remotes) == 0 {
		remotes = []string{"origin"}
	}
	for _, r := range remotes {
		git("remote", "add", r, url)
	}
	git("config", "user.name", "Dev")
	git("config", "user.email", "dev@example.com")
	git("commit", "-q", "--allow-empty", "-m", "init")
	for i := 0; i < n; i++ {
		e2eRun(e.t, e.base, dir, "", "rig", "task", "new", "--slug", fmt.Sprintf("t%d", i), "--title", fmt.Sprintf("Task %d", i), "--repo", dir)
	}
	return dir
}

func (e *onbEnv) cloneID(clone string) string {
	e.t.Helper()
	b, err := os.ReadFile(filepath.Join(clone, ".git", "rig-relay", "clone-id"))
	if err != nil {
		e.t.Fatal(err)
	}
	return strings.TrimSpace(string(b))
}

func (e *onbEnv) cursors(clone string) map[string]string {
	e.t.Helper()
	files, _ := filepath.Glob(filepath.Join(clone, ".git", "rig-relay", "*", "cursor"))
	m := map[string]string{}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			e.t.Fatal(err)
		}
		m[f] = string(b)
	}
	return m
}

func (e *onbEnv) units() []string {
	files, _ := filepath.Glob(filepath.Join(e.unitDir, "rig-relay-*"))
	for i, f := range files {
		files[i] = filepath.Base(f)
	}
	return files
}

func (e *onbEnv) serviceCalls() string {
	b, _ := os.ReadFile(e.calls)
	return string(b)
}

// tasks lists the task ids token sees for repo, optionally under team.
func (e *onbEnv) tasks(token, repo, team string) []string {
	e.t.Helper()
	path := "/v1/tasks?repo=" + repo
	if team != "" {
		path += "&team=" + team
	}
	code, b := e.api("GET", path, token, nil)
	if code != 200 {
		e.t.Fatalf("GET %s: %d %s", path, code, b)
	}
	var page struct {
		Items []struct{ ID string } `json:"items"`
	}
	if err := json.Unmarshal(b, &page); err != nil {
		e.t.Fatalf("GET %s: %v: %s", path, err, b)
	}
	var ids []string
	for _, it := range page.Items {
		ids = append(ids, it.ID)
	}
	return ids
}

// waitTasks polls until token sees n tasks for repo.
func (e *onbEnv) waitTasks(token, repo, team string, n int) []string {
	e.t.Helper()
	var ids []string
	for deadline := time.Now().Add(60 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		if ids = e.tasks(token, repo, team); len(ids) == n {
			return ids
		}
		if time.Now().After(deadline) {
			e.t.Fatalf("%s sees %d tasks of %s (team %q), want %d", token[:4], len(ids), repo, team, n)
		}
	}
}

// eventCount is how many events the feed shows token.
func (e *onbEnv) eventCount(token string) int {
	e.t.Helper()
	code, b := e.api("GET", "/v1/events?limit=500", token, nil)
	var page struct {
		Items []json.RawMessage `json:"items"`
	}
	if code != 200 || json.Unmarshal(b, &page) != nil {
		e.t.Fatalf("GET /v1/events: %d %s", code, b)
	}
	return len(page.Items)
}

func (e *onbEnv) meRepoState(token, repo string) string {
	e.t.Helper()
	code, b := e.api("GET", "/v1/me?repo="+repo, token, nil)
	var me struct {
		Repo struct{ State string } `json:"repo"`
	}
	if code != 200 || json.Unmarshal(b, &me) != nil {
		e.t.Fatalf("GET /v1/me?repo=: %d %s", code, b)
	}
	return me.Repo.State
}

// observer is a token that reads every team's tasks, so a test can tell
// when events are projected before it asserts that someone else sees none.
func (e *onbEnv) observer() string {
	return e.userToken("observer", "rig.read", "rig.read:org")
}

const onbRepoKey = "github.com/example/demo"
const onbRepoURL = "https://github.com/example/demo.git"

// TestOnboardingE2EFreshClone covers AC1.
func TestOnboardingE2EFreshClone(t *testing.T) {
	e := newOnb(t)
	e.admin("team", "create", "team-a")
	invite := e.invite("team-a", "dev")
	clone := e.newClone(onbRepoURL, 4)

	r := e.relay(clone, invite+"\n", "install", "--invite", "-", "--json")
	rep := r.want(t, "ready", 0)
	if rep.Team != "team-a" || rep.Repo != onbRepoKey || rep.Subject != "dev" {
		t.Fatalf("report: %+v", rep)
	}
	tok := e.devToken()
	if got := e.meRepoState(tok, onbRepoKey); got != "visible" {
		t.Fatalf("/v1/me?repo= state = %q, want visible", got)
	}
	if ids := e.waitTasks(tok, onbRepoKey, "team-a", 4); len(ids) != 4 {
		t.Fatalf("tasks under team-a: %v", ids)
	}
}

// TestOnboardingE2EApprovalBoundary covers AC2.
func TestOnboardingE2EApprovalBoundary(t *testing.T) {
	e := newOnb(t)
	for _, team := range []string{"team-a", "team-b", "team-c"} {
		e.admin("team", "create", team)
	}
	e.admin("member", "add", "team-a", "amy")
	e.admin("member", "add", "team-c", "carl")
	amy, carl := e.userToken("amy"), e.userToken("carl")
	obs := e.observer()
	invite := e.invite("team-a", "dev")
	clone := e.newClone(onbRepoURL, 3)

	// The relay sends nothing for a repo that waits, so another sender stores
	// its events, from a copy that leaves the clone's cursor alone.
	seed := filepath.Join(t.TempDir(), "seed")
	if err := os.CopyFS(seed, os.DirFS(clone)); err != nil {
		t.Fatal(err)
	}
	seedFlags := []string{"--server", e.server, "--store", "file", "--store-file", filepath.Join(e.home, "seed", "creds.json"),
		"--config", filepath.Join(e.home, "seed", "config.json")}
	if r := e.relayRaw(e.userToken("xavier", "rig.events:write")+"\n", append([]string{"login", "--token"}, seedFlags...)...); r.code != 0 {
		t.Fatalf("seed login: %s %s", r.stdout, r.stderr)
	}
	if r := e.relayRaw("", append([]string{"run", "--once", "--repo", seed, "--environment", "x"}, seedFlags...)...); r.code != 0 {
		t.Fatalf("seed run: %s %s", r.stdout, r.stderr)
	}
	e.waitTasks(obs, onbRepoKey, "", 3) // projected, so "none" below means hidden
	seeded := e.count(`select count(*) from events`)

	r := e.relay(clone, invite+"\n", "install", "--invite", "-", "--team", "team-b", "--json")
	rep := r.want(t, "approval_required", 3)
	var joinCmd, repoCmd bool
	for _, c := range rep.NextAction {
		joinCmd = joinCmd || (strings.Contains(c, "admin join approve") && strings.Contains(c, "team-b") && strings.Contains(c, "dev"))
		repoCmd = repoCmd || (strings.Contains(c, "admin repo approve") && strings.Contains(c, "team-b") && strings.Contains(c, onbRepoKey))
	}
	if !joinCmd || !repoCmd {
		t.Fatalf("next_action lacks the join and repo approve commands: %v", rep.NextAction)
	}
	// A repo that waits gets no token, so install sends nothing.
	if got := e.count(`select count(*) from events`); seeded == 0 || got != seeded {
		t.Fatalf("server stores %d events of a repo that waits, %d were seeded", got, seeded)
	}
	dev := e.devToken()
	for name, tok := range map[string]string{"A member amy": amy, "C member carl": carl, "dev (team-a)": dev} {
		if ids := e.tasks(tok, onbRepoKey, ""); len(ids) != 0 {
			t.Fatalf("%s sees tasks before approval: %v", name, ids)
		}
	}

	e.admin("join", "approve", "team-b", "dev")
	e.admin("repo", "approve", "team-b", onbRepoKey)
	e.serve() // the service joins by itself once approved
	deadline := time.Now().Add(60 * time.Second)
	for {
		s := e.relay(clone, "", "status", "--json")
		if rep := s.report(t); rep.State == "ready" && s.code == 0 {
			break
		} else if time.Now().After(deadline) {
			t.Fatalf("status never reached ready without reinstall: %s %s", s.stdout, s.stderr)
		}
		time.Sleep(200 * time.Millisecond)
	}
	e.waitTasks(dev, onbRepoKey, "team-b", 3)
	for name, tok := range map[string]string{"amy": amy, "carl": carl} {
		if ids := e.tasks(tok, onbRepoKey, ""); len(ids) != 0 {
			t.Fatalf("%s sees tasks after B's approval: %v", name, ids)
		}
	}
}

// TestOnboardingE2ENoReach covers AC3.
func TestOnboardingE2ENoReach(t *testing.T) {
	e := newOnb(t)
	e.admin("team", "create", "team-a")
	e.admin("team", "create", "team-x")
	e.admin("repo", "map", "team-x", onbRepoKey)
	e.admin("member", "add", "team-a", "amy")
	e.admin("member", "add", "team-x", "xmem")
	amy := e.userToken("amy")
	xmem := e.userToken("xmem")
	obs := e.observer()

	// X's own events put tasks under R, so "sees nothing" below is meaningful.
	xClone := e.newClone(onbRepoURL, 2)
	xCfg := filepath.Join(e.home, "x", "config.json")
	xFlags := []string{"--server", e.server, "--store", "file", "--store-file", filepath.Join(e.home, "x", "creds.json"), "--config", xCfg}
	w := e.userToken("xavier", "rig.events:write")
	if r := e.relayRaw(w+"\n", append([]string{"login", "--token"}, xFlags...)...); r.code != 0 {
		t.Fatalf("seed login: %s %s", r.stdout, r.stderr)
	}
	if r := e.relayRaw("", append([]string{"run", "--once", "--repo", xClone, "--environment", "x"}, xFlags...)...); r.code != 0 {
		t.Fatalf("seed run: %s %s", r.stdout, r.stderr)
	}
	e.waitTasks(obs, onbRepoKey, "", 2)
	// The feed hides events until the cluster-wide snapshot xmin passes them,
	// so poll until X's member sees every seeded event before asserting "none".
	seeded := e.count(`select count(*) from events`)
	if seeded == 0 {
		t.Fatal("seed run wrote no events")
	}
	for deadline := time.Now().Add(60 * time.Second); e.eventCount(xmem) < seeded; time.Sleep(100 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("a member of X sees %d of %d events: the feed check below would prove nothing", e.eventCount(xmem), seeded)
		}
	}

	// A member registering R for A gets a pending registration.
	token1 := redeem(t, e, e.invite("team-a", "dev"))
	code, body := e.api("POST", "/v1/repo-registrations", token1, map[string]string{"repo": onbRepoKey, "team": "team-a"})
	if code != http.StatusAccepted {
		t.Fatalf("register R for A: %d %s, want 202", code, body)
	}
	clone := e.newClone(onbRepoURL, 1)
	r := e.relay(clone, e.invite("team-a", "dev")+"\n", "install", "--invite", "-", "--json")
	r.want(t, "approval_required", 3)
	// The one service is set up, to join once the repo is approved; no token yet.
	if rep := r.report(t); rep.ServiceToken.Present || !rep.Service.Installed {
		t.Fatalf("report %+v", rep)
	}
	if _, ok := e.storedCred("svc:" + e.cloneID(clone) + "@" + e.server); ok {
		t.Fatal("install stored a service token")
	}

	for name, tok := range map[string]string{"dev": e.devToken(), "token1 (dev)": token1, "amy": amy} {
		if ids := e.tasks(tok, onbRepoKey, ""); len(ids) != 0 {
			t.Fatalf("%s sees tasks of R: %v", name, ids)
		}
	}
	for name, tok := range map[string]string{"dev": e.devToken(), "token1 (dev)": token1, "amy": amy} {
		if n := e.eventCount(tok); n != 0 {
			t.Fatalf("%s sees %d events of X", name, n)
		}
	}
	if got := e.meRepoState(token1, onbRepoKey); got != "pending" {
		t.Fatalf("dev's view of R = %q, want pending", got)
	}
	code, body = e.api("POST", "/v1/relay-tokens", token1, map[string]string{"repo": onbRepoKey, "clone_id": e.cloneID(clone)})
	if code != http.StatusForbidden || !strings.Contains(string(body), "REPO_NOT_REGISTERED") {
		t.Fatalf("mint for R: %d %s, want 403 REPO_NOT_REGISTERED", code, body)
	}
	if n := e.count(`select count(*) from tokens where repo_key is not null`); n != 0 {
		t.Fatalf("%d service tokens exist, want none", n)
	}
}

// redeem exchanges an invite for a developer token directly.
func redeem(t *testing.T, e *onbEnv, invite string) string {
	t.Helper()
	code, b := e.api("POST", "/v1/invites/redeem", "", map[string]string{"code": invite[strings.Index(invite, "#")+1:]})
	var r struct{ Token string }
	if code != 200 || json.Unmarshal(b, &r) != nil || r.Token == "" {
		t.Fatalf("redeem: %d %s", code, b)
	}
	e.addSecret(r.Token)
	return r.Token
}

// TestOnboardingE2ERerun covers AC4.
func TestOnboardingE2ERerun(t *testing.T) {
	e := newOnb(t)
	e.admin("team", "create", "team-a")
	invite := e.invite("team-a", "dev")
	clone := e.newClone(onbRepoURL, 3)
	e.relay(clone, invite+"\n", "install", "--invite", "-", "--json").want(t, "ready", 0)

	id := e.cloneID(clone)
	name := "relay:" + onbRepoKey + ":" + id
	events := e.count(`select count(*) from events`)
	cursors, units := e.cursors(clone), e.units()
	if len(cursors) != 1 || len(units) != 1 || events == 0 {
		t.Fatalf("after install: cursors %v units %v events %d", cursors, units, events)
	}
	e.waitTasks(e.devToken(), onbRepoKey, "team-a", 3)

	e.relay(clone, "", "install", "--json").want(t, "ready", 0)

	if got := e.units(); strings.Join(got, ",") != strings.Join(units, ",") {
		t.Fatalf("units %v, want %v", got, units)
	}
	if n := e.count(`select count(*) from tokens where name = $1 and revoked_at is null`, name); n != 1 {
		t.Fatalf("%d live tokens named %s, want 1", n, name)
	}
	if got := e.count(`select count(*) from events`); got != events {
		t.Fatalf("server holds %d events after the rerun, want %d", got, events)
	}
	after := e.cursors(clone)
	for f, c := range cursors {
		if after[f] != c {
			t.Fatalf("checkpoint %s changed: %q -> %q", f, c, after[f])
		}
	}
	if len(after) != len(cursors) {
		t.Fatalf("checkpoints %v, want %v", after, cursors)
	}
	// A service token is the clone's, and the old one is gone for good.
	if n := e.count(`select count(*) from tokens where name = $1`, name); n < 2 {
		t.Fatalf("rerun did not renew the service token (%d rows)", n)
	}
}

// TestOnboardingE2ERecovery covers AC5, one subtest per clause, in order.
func TestOnboardingE2ERecovery(t *testing.T) {
	e := newOnb(t)
	e.admin("team", "create", "team-a")
	invite := e.invite("team-a", "dev")
	clone := e.newClone(onbRepoURL, 2)
	e.relay(clone, invite+"\n", "install", "--invite", "-", "--json").want(t, "ready", 0)
	id := e.cloneID(clone)
	svcAccount := "svc:" + id + "@" + e.server

	t.Run("sync_failed then ready", func(t *testing.T) {
		e.stopHQ()
		e.relay(clone, "", "install", "--json").want(t, "sync_failed", 5)
		e.startHQ()
		e.relay(clone, "", "install", "--json").want(t, "ready", 0)
	})

	t.Run("ready_empty", func(t *testing.T) {
		empty := e.newClone("https://github.com/example/empty.git", 0)
		e.relay(empty, "", "install", "--json").want(t, "ready_empty", 0)
	})

	t.Run("ambiguous remote", func(t *testing.T) {
		two := e.newClone("https://github.com/example/two.git", 0, "up", "fork")
		r := e.relay(two, "", "install", "--server", e.server)
		if r.code != 2 || !strings.Contains(r.stderr, "--remote") {
			t.Fatalf("exit %d, stderr %q: want 2 naming --remote", r.code, r.stderr)
		}
	})

	t.Run("uninstall retry revokes", func(t *testing.T) {
		svc, ok := e.storedCred(svcAccount)
		if !ok || svc.ID == "" {
			t.Fatalf("no service token stored under %s", svcAccount)
		}
		e.stopHQ()
		t.Cleanup(func() {
			if e.srv == nil {
				e.startHQ()
			}
		})
		r := e.relay(clone, "", "uninstall")
		if r.code != 1 {
			t.Fatalf("uninstall with HQ down: exit %d, want 1\n%s\n%s", r.code, r.stdout, r.stderr)
		}
		if !strings.Contains(r.stdout+r.stderr, svc.ID) || !strings.Contains(r.stdout+r.stderr, "rig-hq admin token revoke "+svc.ID) {
			t.Fatalf("uninstall did not name the token and the admin command: %s %s", r.stdout, r.stderr)
		}
		if _, ok := e.storedCred(svcAccount); !ok {
			t.Fatal("uninstall with HQ down dropped the service-token entry")
		}
		e.startHQ()
		if r := e.relay(clone, "", "uninstall"); r.code != 0 {
			t.Fatalf("uninstall rerun: exit %d\n%s\n%s", r.code, r.stdout, r.stderr)
		}
		if _, ok := e.storedCred(svcAccount); ok {
			t.Fatal("uninstall rerun kept the service-token entry")
		}
		revoked := false
		for _, line := range strings.Split(e.admin("token", "list"), "\n") {
			f := strings.Split(line, "\t")
			if len(f) >= 7 && f[0] == svc.ID {
				revoked = f[6] == "revoked"
			}
		}
		if !revoked {
			t.Fatalf("admin token list does not show %s revoked:\n%s", svc.ID, e.admin("token", "list"))
		}
	})

	t.Run("expired developer token", func(t *testing.T) {
		n := e.count(`with u as (update tokens set expires_at = now() - interval '1 hour' where subject = 'dev' and repo_key is null returning 1) select count(*) from u`)
		if n != 1 {
			t.Fatalf("expired %d developer tokens, want 1", n)
		}
		e.relay(clone, "", "install", "--json").want(t, "sign_in_required", 4)
	})
}

// TestOnboardingE2ENoSecrets covers AC6: install, status and uninstall, as
// text and as --json, with HQ up and down, leak no invite, token or hash.
// relayRaw checks every call's output; the end of this test plants secrets in
// output and runs that same check on it.
func TestOnboardingE2ENoSecrets(t *testing.T) {
	e := newOnb(t)
	e.admin("team", "create", "team-a")
	invite := e.invite("team-a", "dev")
	clone := e.newClone(onbRepoURL, 2)

	step := func(r relOut, code int, stateWord string) {
		t.Helper()
		if r.code != code || !strings.Contains(r.stdout, stateWord) {
			t.Fatalf("exit %d, want %d with %q\nstdout: %s\nstderr: %s", r.code, code, stateWord, r.stdout, r.stderr)
		}
	}
	step(e.relay(clone, invite+"\n", "install", "--invite", "-"), 0, "ready") // text
	step(e.relay(clone, "", "status"), 0, "ready")
	e.relay(clone, "", "status", "--json").want(t, "ready", 0)
	e.relay(clone, "", "install", "--json").want(t, "ready", 0)

	// Learn the real secrets while they are stored: uninstall drops them.
	code := invite[strings.Index(invite, "#")+1:]
	dev, _ := e.storedCred(e.server)
	svc, _ := e.storedCred("svc:" + e.cloneID(clone) + "@" + e.server)
	if dev.Token == "" || svc.Token == "" {
		t.Fatalf("scenario did not store a developer token (%q) and a service token (%q)", dev.Token, svc.Token)
	}
	e.stopHQ()
	e.relay(clone, "", "install", "--json").want(t, "sync_failed", 5)
	if r := e.relay(clone, "", "uninstall"); r.code != 1 {
		t.Fatalf("uninstall with HQ down: exit %d, want 1\n%s\n%s", r.code, r.stdout, r.stderr)
	}
	e.startHQ()
	if r := e.relay(clone, "", "uninstall"); r.code != 0 {
		t.Fatalf("uninstall rerun: exit %d\n%s\n%s", r.code, r.stdout, r.stderr)
	}

	// Planted leaks go through the check relayRaw runs; each must be caught.
	for _, secret := range []string{invite, code, dev.Token, svc.Token} {
		sum := sha256.Sum256([]byte(secret))
		for _, p := range []string{secret, hex.EncodeToString(sum[:]), strings.ToUpper(hex.EncodeToString(sum[:]))} {
			if l := e.leaksIn(relOut{stdout: "status: ready\n", stderr: "note: " + p + "\n"}); len(l) == 0 {
				t.Errorf("a planted %d-char leak was not detected", len(p))
			}
		}
	}
	if l := e.leaksIn(relOut{stdout: "status: ready\nrepo: " + onbRepoKey + "\n"}); len(l) != 0 {
		t.Errorf("clean output flagged: %v", l)
	}
}
