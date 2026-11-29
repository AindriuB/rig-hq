package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/AindriuB/rig-hq/internal/auth"
	"github.com/AindriuB/rig-hq/internal/auth/builtin"
	"github.com/AindriuB/rig-hq/internal/auth/oidc/oidctest"
	"github.com/AindriuB/rig-hq/internal/store/postgres"
	"github.com/AindriuB/rig-hq/internal/store/postgres/pgtest"
)

func envOf(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

// cli runs a non-serve command and returns its exit code and output.
func cli(t *testing.T, env map[string]string, args ...string) (int, string, string) {
	t.Helper()
	var out, errb bytes.Buffer
	c := run(context.Background(), args, envOf(env), &out, &errb)
	return c, out.String(), errb.String()
}

// startServe runs serve until the test ends and returns its base URL.
func startServe(t *testing.T, env map[string]string) (string, *syncBuf) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	logs := newSyncBuf()
	full := map[string]string{"RIGHQ_LISTEN": "127.0.0.1:0"}
	for k, v := range env {
		full[k] = v
	}
	done := make(chan int, 1)
	go func() { done <- run(ctx, []string{"serve"}, envOf(full), io.Discard, logs) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Error("serve did not stop")
		}
	})
	re := regexp.MustCompile(`"addr":"([^"]+)"`)
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if m := re.FindStringSubmatch(logs.String()); m != nil {
			return "http://" + m[1], logs
		}
	}
	t.Fatalf("serve never listened: %s", logs.String())
	return "", nil
}

func get(t *testing.T, url, token string) (int, map[string]string, http.Header) {
	t.Helper()
	req, _ := http.NewRequest("GET", url, nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var body map[string]string
	_ = json.NewDecoder(resp.Body).Decode(&body)
	return resp.StatusCode, body, resp.Header
}

func expect(t *testing.T, base, token string, status int, code string) http.Header {
	t.Helper()
	got, body, h := get(t, base+"/v1/x", token)
	if got != status || body["code"] != code {
		t.Fatalf("got %d %v, want %d %s", got, body, status, code)
	}
	return h
}

func createToken(t *testing.T, env map[string]string, extra ...string) (plain, id string) {
	t.Helper()
	args := append([]string{"admin", "token", "create", "--subject", "alice", "--scope", auth.ScopeRead}, extra...)
	c, out, errs := cli(t, env, args...)
	if c != 0 {
		t.Fatalf("create: %d %s", c, errs)
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) != 3 || !strings.HasPrefix(lines[0], builtin.Prefix) || !strings.HasPrefix(lines[1], "id: ") || !strings.HasPrefix(lines[2], "expires: ") {
		t.Fatalf("create output %q", out)
	}
	return lines[0], strings.TrimPrefix(lines[1], "id: ")
}

func TestBuiltinEndToEnd(t *testing.T) {
	env := map[string]string{"RIGHQ_DATABASE_URL": pgtest.DSN(t)}
	base, _ := startServe(t, env)
	expect(t, base, "", 401, "UNAUTHENTICATED")
	plain, id := createToken(t, env)
	expect(t, base, plain, 404, "NOT_FOUND")
	if c, _, errs := cli(t, env, "admin", "token", "revoke", id); c != 0 {
		t.Fatalf("revoke: %d %s", c, errs)
	}
	expect(t, base, plain, 401, "INVALID_TOKEN")
}

func TestBuiltinExpiredTokenRejected(t *testing.T) {
	dsn := pgtest.DSN(t)
	env := map[string]string{"RIGHQ_DATABASE_URL": dsn}
	base, _ := startServe(t, env)
	s := pgtest.Open(t, dsn)
	plain, hash, _ := builtin.Generate()
	now := time.Now()
	err := s.CreateToken(context.Background(), postgres.Token{
		ID: builtin.NewID(), RealmID: auth.DefaultRealmID, Subject: "a", Scopes: []string{auth.ScopeRead},
		Hash: hash, CreatedAt: now.Add(-2 * time.Hour), ExpiresAt: now.Add(-time.Hour),
	})
	if err != nil {
		t.Fatal(err)
	}
	expect(t, base, plain, 401, "INVALID_TOKEN")
}

func oidcEnv(dsn string, iss *oidctest.Issuer) map[string]string {
	return map[string]string{
		"RIGHQ_DATABASE_URL": dsn, "RIGHQ_AUTH_MODE": "oidc",
		"RIGHQ_OIDC_ISSUER": iss.URL(), "RIGHQ_OIDC_AUDIENCES": "rig",
	}
}

func oidcToken(iss *oidctest.Issuer, aud string) string {
	return iss.Sign(map[string]any{"iss": iss.URL(), "sub": "u1", "aud": aud, "scope": auth.ScopeRead,
		"exp": time.Now().Add(time.Hour).Unix(), "iat": time.Now().Unix()})
}

func TestOIDCEndToEnd(t *testing.T) {
	iss := oidctest.NewIssuer(t)
	base, _ := startServe(t, oidcEnv(pgtest.DSN(t), iss))
	expect(t, base, oidcToken(iss, "rig"), 404, "NOT_FOUND")
	expect(t, base, oidcToken(iss, "other"), 401, "INVALID_TOKEN")
}

func TestOIDCUnreachableIssuerExits1NamingIssuer(t *testing.T) {
	env := map[string]string{
		"RIGHQ_DATABASE_URL": pgtest.DSN(t), "RIGHQ_AUTH_MODE": "oidc",
		"RIGHQ_OIDC_ISSUER": "http://127.0.0.1:1", "RIGHQ_OIDC_AUDIENCES": "rig",
	}
	c, _, errs := cli(t, env, "serve")
	if c != 1 || !strings.Contains(errs, "http://127.0.0.1:1") {
		t.Fatalf("%d %s", c, errs)
	}
}

func TestOIDCKeyOutageIs503WithRetryAfter(t *testing.T) {
	iss := oidctest.NewIssuer(t)
	iss.BreakKeys("status")
	base, _ := startServe(t, oidcEnv(pgtest.DSN(t), iss))
	h := expect(t, base, oidcToken(iss, "rig"), 503, "AUTH_UNAVAILABLE")
	if h.Get("Retry-After") != "5" {
		t.Fatalf("Retry-After %q", h.Get("Retry-After"))
	}
	if h := expect(t, base, "", 401, "UNAUTHENTICATED"); h.Get("Retry-After") != "" {
		t.Fatal("401 carries Retry-After")
	}
}

func TestReadyzAndOpsNeedNoToken(t *testing.T) {
	base, _ := startServe(t, map[string]string{"RIGHQ_DATABASE_URL": pgtest.DSN(t)})
	for _, p := range []string{"/readyz", "/healthz", "/metrics", "/openapi.json"} {
		if c, _, _ := get(t, base+p, ""); c != 200 {
			t.Errorf("%s: %d", p, c)
		}
	}
}

func TestTokenListStatusesAndNoSecrets(t *testing.T) {
	dsn := pgtest.DSN(t)
	env := map[string]string{"RIGHQ_DATABASE_URL": dsn}
	activeP, activeID := createToken(t, env)
	revP, revID := createToken(t, env)
	if c, _, _ := cli(t, env, "admin", "token", "revoke", revID); c != 0 {
		t.Fatal(c)
	}
	s := pgtest.Open(t, dsn)
	expP, expHash, _ := builtin.Generate()
	expID := builtin.NewID()
	now := time.Now()
	if err := s.CreateToken(context.Background(), postgres.Token{ID: expID, RealmID: auth.DefaultRealmID, Subject: "a",
		Scopes: []string{auth.ScopeRead}, Hash: expHash, CreatedAt: now.Add(-2 * time.Hour), ExpiresAt: now.Add(-time.Hour)}); err != nil {
		t.Fatal(err)
	}
	c, out, errs := cli(t, env, "admin", "token", "list")
	if c != 0 {
		t.Fatalf("%d %s", c, errs)
	}
	for _, p := range []string{activeP, revP, expP, builtin.Hash(activeP), builtin.Hash(revP), expHash} {
		if strings.Contains(out, p) {
			t.Fatalf("list leaks a secret: %s", out)
		}
	}
	want := map[string]string{activeID: "active", revID: "revoked", expID: "expired"}
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		f := strings.Split(line, "\t")
		if len(f) != 7 || want[f[0]] != f[6] {
			t.Fatalf("bad line %q", line)
		}
		delete(want, f[0])
	}
	if len(want) != 0 {
		t.Fatalf("missing %v in %s", want, out)
	}
}

func TestCreateRejectsBadInputWritesNothing(t *testing.T) {
	env := map[string]string{"RIGHQ_DATABASE_URL": pgtest.DSN(t)}
	for name, args := range map[string][]string{
		"unknown scope": {"--subject", "a", "--scope", "nope"},
		"no scope":      {"--subject", "a"},
		"ttl 0":         {"--subject", "a", "--scope", auth.ScopeRead, "--ttl", "0"},
		"ttl 0d":        {"--subject", "a", "--scope", auth.ScopeRead, "--ttl", "0d"},
		"ttl 400d":      {"--subject", "a", "--scope", auth.ScopeRead, "--ttl", "400d"},
		"bad ttl":       {"--subject", "a", "--scope", auth.ScopeRead, "--ttl", "soon"},
	} {
		t.Run(name, func(t *testing.T) {
			c, out, _ := cli(t, env, append([]string{"admin", "token", "create"}, args...)...)
			if c != 1 || out != "" {
				t.Fatalf("%d %q", c, out)
			}
		})
	}
	if _, out, _ := cli(t, env, "admin", "token", "list"); out != "" {
		t.Fatalf("rows written: %s", out)
	}
}

func TestRevokeUnknownIDExits1(t *testing.T) {
	env := map[string]string{"RIGHQ_DATABASE_URL": pgtest.DSN(t)}
	if c, _, errs := cli(t, env, "admin", "token", "revoke", "nope"); c != 1 || !strings.Contains(errs, "nope") {
		t.Fatalf("%d %s", c, errs)
	}
}

func TestMigrateTwiceSameVersion(t *testing.T) {
	env := map[string]string{"RIGHQ_DATABASE_URL": pgtest.DSN(t)}
	c1, o1, e1 := cli(t, env, "migrate")
	c2, o2, _ := cli(t, env, "migrate")
	if c1 != 0 || c2 != 0 || o1 != o2 || !regexp.MustCompile(`^migrations up to date \(version [1-9]\d*\)\n$`).MatchString(o1) {
		t.Fatalf("%d %q %s / %d %q", c1, o1, e1, c2, o2)
	}
}

func TestMissingDatabaseURLExits2(t *testing.T) {
	for _, args := range [][]string{{"serve"}, {"migrate"}, {"admin", "token", "list"}, {"admin", "token", "revoke", "x"},
		{"admin", "token", "create", "--subject", "a", "--scope", auth.ScopeRead}} {
		c, _, errs := cli(t, nil, args...)
		if c != 2 || !strings.Contains(errs, "RIGHQ_DATABASE_URL") {
			t.Errorf("%v: %d %s", args, c, errs)
		}
	}
}

func TestNoCommandOutputContainsDSN(t *testing.T) {
	good := pgtest.DSN(t)
	const pw = "s3cretpw"
	withPW := strings.Replace(good, "postgres@", "postgres:"+pw+"@", 1)
	bad := "postgres://postgres:" + pw + "@127.0.0.1:1/x?sslmode=disable&connect_timeout=2"
	check := func(name, s string) {
		t.Helper()
		for _, bannedStr := range []string{pw, withPW, bad} {
			if strings.Contains(s, bannedStr) {
				t.Errorf("%s leaks %q: %s", name, bannedStr, s)
			}
		}
	}
	for _, dsn := range []string{withPW, bad} {
		env := map[string]string{"RIGHQ_DATABASE_URL": dsn}
		for _, args := range [][]string{{"migrate"}, {"admin", "token", "list"}} {
			_, o, e := cli(t, env, args...)
			check(strings.Join(args, " "), o+e)
		}
		if dsn == bad {
			_, o, e := cli(t, env, "serve")
			check("serve", o+e)
		}
	}
	_, logs := startServe(t, map[string]string{"RIGHQ_DATABASE_URL": withPW})
	check("serve logs", logs.String())
}

func TestAdminUsageErrorsExit2(t *testing.T) {
	env := map[string]string{"RIGHQ_DATABASE_URL": "postgres://x@127.0.0.1:1/x"}
	for _, args := range [][]string{{"admin"}, {"admin", "token"}, {"admin", "token", "bogus"}, {"admin", "token", "revoke"}} {
		if c, _, _ := cli(t, env, args...); c != 2 {
			t.Errorf("%v: %d", args, c)
		}
	}
}
