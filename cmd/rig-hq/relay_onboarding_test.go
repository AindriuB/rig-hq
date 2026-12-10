package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/AindriuB/rig-hq/internal/store/postgres/pgtest"
	"github.com/jackc/pgx/v5"
)

const roRepo = "example.com/acme/ro"

var roClone = "c-" + strings.Repeat("a", 26)

func roBatch(repo string) string { return strings.ReplaceAll(v1Batch(), v1Repo, repo) }

func roEnv(t *testing.T) (map[string]string, string) {
	t.Helper()
	dsn := pgtest.DSN(t)
	return map[string]string{"RIGHQ_DATABASE_URL": dsn, "RIGHQ_PUBLIC_URL": "https://hq.example"}, dsn
}

// roInvite issues an invite and returns its code.
func roInvite(t *testing.T, env map[string]string, team, subject string) string {
	t.Helper()
	out := mustCLI(t, env, "admin", "team", "invite", team, "--subject", subject)
	_, code, ok := strings.Cut(strings.SplitN(out, "\n", 2)[0], "#")
	if !ok {
		t.Fatalf("no code in %q", out)
	}
	return code
}

func roJSON(t *testing.T, b []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("%v: %s", err, b)
	}
	return m
}

// roRedeem redeems a code with no Authorization header.
func roRedeem(t *testing.T, base, code string) (int, map[string]any) {
	t.Helper()
	c, _, b := call(t, "POST", base+"/v1/invites/redeem", "", fmt.Sprintf(`{"code":%q}`, code))
	return c, roJSON(t, b)
}

// roMint redeems a fresh invite for subject and mints a service token for repo.
// It returns the developer token, the service token and its id.
func roMint(t *testing.T, env map[string]string, base, team, subject, repo, clone string) (dev, svc, id string) {
	t.Helper()
	c, m := roRedeem(t, base, roInvite(t, env, team, subject))
	if c != 200 {
		t.Fatalf("redeem: %d %v", c, m)
	}
	dev = m["token"].(string)
	c, _, b := call(t, "POST", base+"/v1/relay-tokens", dev, fmt.Sprintf(`{"repo":%q,"clone_id":%q}`, repo, clone))
	if c != 201 {
		t.Fatalf("mint: %d %s", c, b)
	}
	m = roJSON(t, b)
	return dev, m["token"].(string), m["id"].(string)
}

func TestRelayOnboardingRedeemIsPublic(t *testing.T) {
	env, _ := roEnv(t)
	mustCLI(t, env, "admin", "team", "create", "t")
	base, _ := startServe(t, env)
	c, m := roRedeem(t, base, roInvite(t, env, "t", "ann"))
	if c != 200 || m["subject"] != "ann" || m["team"] != "t" || m["server_url"] != "https://hq.example" {
		t.Fatalf("redeem: %d %v", c, m)
	}
	c, m = roRedeem(t, base, "rhqi_"+strings.Repeat("A", 26))
	if c != 404 || m["code"] != "INVITE_NOT_FOUND" {
		t.Fatalf("bad code: %d %v", c, m)
	}
	// Every other route still needs a bearer.
	if c, _, _ := call(t, "POST", base+"/v1/relay-tokens", "", `{}`); c != 401 {
		t.Fatalf("mint without bearer: %d", c)
	}
}

func TestRelayOnboardingServiceTokenIsConfined(t *testing.T) {
	env, _ := roEnv(t)
	mustCLI(t, env, "admin", "team", "create", "t")
	mustCLI(t, env, "admin", "repo", "map", "t", roRepo)
	base, _ := startServe(t, env)
	_, svc, id := roMint(t, env, base, "t", "ann", roRepo, roClone)

	if c, _, b := call(t, "POST", base+"/v1/events", svc, roBatch(roRepo)); c != 200 {
		t.Fatalf("own repo: %d %s", c, b)
	}
	c, _, b := call(t, "POST", base+"/v1/events", svc, roBatch("example.com/acme/other"))
	if c != 403 || roJSON(t, b)["code"] != "REPO_NOT_ALLOWED" {
		t.Fatalf("other repo: %d %s", c, b)
	}
	c, _, b = call(t, "GET", base+"/v1/me", svc, "")
	if c != 403 || roJSON(t, b)["code"] != "REPO_TOKEN_RESTRICTED" {
		t.Fatalf("me: %d %s", c, b)
	}
	if c, _, b := call(t, "DELETE", base+"/v1/relay-tokens/"+id, svc, ""); c != 204 {
		t.Fatalf("self delete: %d %s", c, b)
	}
}

func TestRelayOnboardingInviteErrors(t *testing.T) {
	env, dsn := roEnv(t)
	mustCLI(t, env, "admin", "team", "create", "t")
	base, _ := startServe(t, env)

	code := roInvite(t, env, "t", "ann")
	var wg sync.WaitGroup
	got := make([]int, 2)
	for i := range got {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got[i], _ = roRedeem(t, base, code)
		}()
	}
	wg.Wait()
	if got[0]+got[1] != 200+410 {
		t.Fatalf("concurrent redeems: %v", got)
	}
	if n := roCount(t, dsn, "select count(*) from tokens where name like 'invite:%'"); n != 1 {
		t.Fatalf("invite tokens: %d", n)
	}
	if c, m := roRedeem(t, base, code); c != 410 || m["code"] != "INVITE_USED" {
		t.Fatalf("used: %d %v", c, m)
	}

	expired := roInvite(t, env, "t", "bob")
	roExec(t, dsn, "update invites set expires_at = now() - interval '1 hour' where subject = 'bob'")
	if c, m := roRedeem(t, base, expired); c != 410 || m["code"] != "INVITE_EXPIRED" {
		t.Fatalf("expired: %d %v", c, m)
	}
	revoked := roInvite(t, env, "t", "cat")
	roExec(t, dsn, "update invites set revoked_at = now() where subject = 'cat'")
	if c, m := roRedeem(t, base, revoked); c != 410 || m["code"] != "INVITE_REVOKED" {
		t.Fatalf("revoked: %d %v", c, m)
	}
}

func TestRelayOnboardingRevokeCascadesDownOnly(t *testing.T) {
	env, dsn := roEnv(t)
	mustCLI(t, env, "admin", "team", "create", "t")
	mustCLI(t, env, "admin", "repo", "map", "t", roRepo)
	base, _ := startServe(t, env)

	dev, svc, _ := roMint(t, env, base, "t", "ann", roRepo, roClone)
	if c, _, b := call(t, "POST", base+"/v1/events", svc, roBatch(roRepo)); c != 200 {
		t.Fatalf("before: %d %s", c, b)
	}
	mustCLI(t, env, "admin", "token", "revoke", roStr(t, dsn, "select id from tokens where name like 'invite:%'"))
	if c, _, b := call(t, "POST", base+"/v1/events", svc, roBatch(roRepo)); c != 401 {
		t.Fatalf("service token after parent revoke: %d %s", c, b)
	}
	if c, _, _ := call(t, "GET", base+"/v1/me", dev, ""); c != 401 {
		t.Fatalf("developer token still works")
	}

	dev, svc, id := roMint(t, env, base, "t", "bob", roRepo, roClone)
	if c, _, b := call(t, "DELETE", base+"/v1/relay-tokens/"+id, dev, ""); c != 204 {
		t.Fatalf("revoke service token: %d %s", c, b)
	}
	if c, _, _ := call(t, "POST", base+"/v1/events", svc, roBatch(roRepo)); c != 401 {
		t.Fatalf("revoked service token works")
	}
	if c, _, b := call(t, "GET", base+"/v1/me", dev, ""); c != 200 {
		t.Fatalf("developer token after child revoke: %d %s", c, b)
	}
}

func TestRelayOnboardingAdminTokenNotRevocable(t *testing.T) {
	env, dsn := roEnv(t)
	mustCLI(t, env, "admin", "team", "create", "t")
	mustCLI(t, env, "admin", "repo", "map", "t", roRepo)
	mustCLI(t, env, "admin", "member", "add", "t", "ann")
	adm := mkToken(t, env, "root", "rig.admin", "rig.repos:register")
	own := mkToken(t, env, "ann", "rig.read", "rig.repos:register")
	base, _ := startServe(t, env)
	id := roStr(t, dsn, "select id from tokens where subject = 'ann'")
	for _, tok := range []string{adm, own} {
		c, _, b := call(t, "DELETE", base+"/v1/relay-tokens/"+id, tok, "")
		if c != 404 {
			t.Fatalf("delete admin-created token: %d %s", c, b)
		}
	}
	if c, _, _ := call(t, "GET", base+"/v1/me", own, ""); c != 200 {
		t.Fatalf("token was revoked")
	}
	// Control: the route is served, and a minted token is revocable.
	c, _, b := call(t, "POST", base+"/v1/relay-tokens", own, fmt.Sprintf(`{"repo":%q,"clone_id":%q}`, roRepo, roClone))
	if c != 201 {
		t.Fatalf("mint: %d %s", c, b)
	}
	if c, _, b := call(t, "DELETE", base+"/v1/relay-tokens/"+roJSON(t, b)["id"].(string), adm, ""); c != 204 {
		t.Fatalf("admin revoke of service token: %d %s", c, b)
	}
}

func TestRelayOnboardingRuleBLosesWriteWhenMappedElsewhere(t *testing.T) {
	env, _ := roEnv(t)
	mustCLI(t, env, "admin", "team", "create", "t")
	mustCLI(t, env, "admin", "team", "create", "x")
	repo := "example.com/acme/pending"
	eve := mkToken(t, env, "eve", "rig.read", "rig.repos:register")
	base, _ := startServe(t, env)
	if c, _, b := call(t, "POST", base+"/v1/repo-registrations", eve, `{"repo":"`+repo+`","team":"x"}`); c != 202 {
		t.Fatalf("register: %d %s", c, b)
	}
	c, _, b := call(t, "POST", base+"/v1/relay-tokens", eve, fmt.Sprintf(`{"repo":%q,"clone_id":%q}`, repo, roClone))
	if c != 201 {
		t.Fatalf("mint under rule (b): %d %s", c, b)
	}
	svc := roJSON(t, b)["token"].(string)
	if c, _, b := call(t, "POST", base+"/v1/events", svc, roBatch(repo)); c != 200 {
		t.Fatalf("batch while unmapped: %d %s", c, b)
	}
	mustCLI(t, env, "admin", "repo", "map", "t", repo)
	c, _, b = call(t, "POST", base+"/v1/events", svc, roBatch(repo))
	if c != 403 || roJSON(t, b)["code"] != "REPO_NOT_ALLOWED" {
		t.Fatalf("batch after map: %d %s", c, b)
	}
}

func TestRelayOnboardingStoresNoPlaintext(t *testing.T) {
	env, dsn := roEnv(t)
	mustCLI(t, env, "admin", "team", "create", "t")
	mustCLI(t, env, "admin", "repo", "map", "t", roRepo)
	base, _ := startServe(t, env)
	code := roInvite(t, env, "t", "ann")
	c, m := roRedeem(t, base, code)
	if c != 200 {
		t.Fatalf("redeem: %d %v", c, m)
	}
	dev := m["token"].(string)
	c, _, b := call(t, "POST", base+"/v1/relay-tokens", dev, fmt.Sprintf(`{"repo":%q,"clone_id":%q}`, roRepo, roClone))
	if c != 201 {
		t.Fatalf("mint: %d %s", c, b)
	}
	svc := roJSON(t, b)["token"].(string)
	for _, secret := range []string{code, dev, svc} {
		for _, tbl := range []string{"invites", "tokens"} {
			q := fmt.Sprintf("select count(*) from %s x where strpos(x::text, '%s') > 0", tbl, secret)
			if n := roCount(t, dsn, q); n != 0 {
				t.Errorf("%s holds a plaintext secret", tbl)
			}
		}
	}
}

func TestRelayOnboardingMeCarriesUIURL(t *testing.T) {
	env, _ := roEnv(t)
	env["RIGHQ_UI_URL"] = "https://ui.example/"
	mustCLI(t, env, "admin", "team", "create", "t")
	tok := mkToken(t, env, "ann", "rig.read")
	base, _ := startServe(t, env)
	m := getJSON(t, base+"/v1/me?repo="+roRepo, tok, http.StatusOK)
	if m["ui_url"] != "https://ui.example/?repo=example.com%2Facme%2Fro" {
		t.Fatalf("ui_url %v", m["ui_url"])
	}
}

func roExec(t *testing.T, dsn, q string) {
	t.Helper()
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	if _, err := conn.Exec(ctx, q); err != nil {
		t.Fatal(err)
	}
}

func roCount(t *testing.T, dsn, q string) int {
	t.Helper()
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	var n int
	if err := conn.QueryRow(ctx, q).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func roStr(t *testing.T, dsn, q string) string {
	t.Helper()
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	var v string
	if err := conn.QueryRow(ctx, q).Scan(&v); err != nil {
		t.Fatal(err)
	}
	return v
}
