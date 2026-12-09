package main

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/AindriuB/rig-hq/internal/auth/builtin"
	"github.com/AindriuB/rig-hq/internal/store/postgres"
	"github.com/AindriuB/rig-hq/internal/store/postgres/pgtest"
	"github.com/jackc/pgx/v5"
)

func inviteRun(t *testing.T, dsn string, env map[string]string, args ...string) (int, string, string) {
	t.Helper()
	getenv := func(k string) string {
		if k == "RIGHQ_DATABASE_URL" {
			return dsn
		}
		return env[k]
	}
	var out, errb bytes.Buffer
	c := run(context.Background(), append([]string{"admin"}, args...), getenv, &out, &errb)
	return c, out.String(), errb.String()
}

func inviteRows(t *testing.T, dsn string) []postgres.Invite {
	t.Helper()
	st, err := postgres.Open(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	rows, err := st.ListInvites(context.Background(), 1)
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

func TestInviteCreatePrintsInvite(t *testing.T) {
	dsn := pgtest.DSN(t)
	orgWant(t, dsn, 0, "created team t\n", "team", "create", "t")
	before := time.Now()
	c, out, e := inviteRun(t, dsn, map[string]string{"USER": "ann"}, "team", "invite", "t", "--subject", "s", "--public-url", "https://h")
	if c != 0 || e != "" {
		t.Fatalf("code=%d err=%q", c, e)
	}
	rows := inviteRows(t, dsn)
	if len(rows) != 1 {
		t.Fatalf("rows %d", len(rows))
	}
	inv := strings.SplitN(out, "\n", 2)[0]
	code, ok := strings.CutPrefix(inv, "https://h#")
	if !ok || !builtin.ValidInviteCode(code) || builtin.Hash(code) != rows[0].CodeHash {
		t.Fatalf("invite %q does not match stored hash", inv)
	}
	for _, want := range []string{"rig relay install --invite -", "RIGHQ_RELAY_INVITE=" + inv + " rig relay install", "id: " + rows[0].ID, "expires: "} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in %q", want, out)
		}
	}
	_, exp, _ := strings.Cut(out, "expires: ")
	printed, err := time.Parse(time.RFC3339, strings.TrimSpace(exp))
	if err != nil {
		t.Fatalf("printed expiry %q: %v", exp, err)
	}
	if d := printed.Sub(before); d < 72*time.Hour-time.Second || d > 72*time.Hour+time.Minute {
		t.Fatalf("printed expiry %v ahead", d)
	}
	if d := rows[0].ExpiresAt.Sub(before); d < 72*time.Hour || d > 72*time.Hour+time.Minute {
		t.Fatalf("expiry %v ahead", d)
	}
	if rows[0].CreatedBy != "ann" || rows[0].Subject != "s" {
		t.Fatalf("row %+v", rows[0])
	}
}

func TestInviteCreateURLAndInputs(t *testing.T) {
	dsn := pgtest.DSN(t)
	orgWant(t, dsn, 0, "created team t\n", "team", "create", "t")
	c, out, _ := inviteRun(t, dsn, map[string]string{"RIGHQ_PUBLIC_URL": "https://env.example"}, "team", "invite", "t", "--subject", "s")
	if c != 0 || !strings.HasPrefix(out, "https://env.example#rhqi_") {
		t.Fatalf("env url: %d %q", c, out)
	}
	if c, _, e := inviteRun(t, dsn, nil, "team", "invite", "t", "--subject", "s"); c != 2 || !strings.Contains(e, "RIGHQ_PUBLIC_URL") || !strings.Contains(e, "--public-url") {
		t.Fatalf("no url: %d %q", c, e)
	}
	if c, o, e := inviteRun(t, dsn, nil, "team", "invite", "t", "--subject", "s", "--public-url", "http://127.0.0.1:8080"); c != 0 || !strings.HasPrefix(o, "http://127.0.0.1:8080#rhqi_") {
		t.Fatalf("loopback http: %d %q %q", c, o, e)
	}
	for _, u := range []string{"http://127.0.0.2:8080", "http://LOCALHOST:8080", "http://[::1]:8080"} {
		if c, _, e := inviteRun(t, dsn, nil, "team", "invite", "t", "--subject", "s", "--public-url", u); c != 0 {
			t.Fatalf("loopback %s: %d %q", u, c, e)
		}
	}
	n := len(inviteRows(t, dsn))
	for _, u := range []string{"https://u:p@h", "https://u@h", "http://u@127.0.0.1", "http://h", "https://h#x", "https://h?a=1", "ftp://h", "h"} {
		if c, _, _ := inviteRun(t, dsn, nil, "team", "invite", "t", "--subject", "s", "--public-url", u); c != 2 {
			t.Fatalf("url %s: %d", u, c)
		}
	}
	if c, _, _ := inviteRun(t, dsn, map[string]string{"RIGHQ_PUBLIC_URL": "http://example.com"}, "team", "invite", "t", "--subject", "s"); c != 2 {
		t.Fatalf("env http: %d", c)
	}
	if c, out, _ := inviteRun(t, dsn, map[string]string{"RIGHQ_PUBLIC_URL": "https://u:p@h"}, "team", "invite", "t", "--subject", "s"); c != 2 || out != "" {
		t.Fatalf("env userinfo: %d %q", c, out)
	}
	if c, _, _ := inviteRun(t, dsn, nil, "team", "invite", "nope", "--subject", "s", "--public-url", "https://h"); c != 1 {
		t.Fatalf("unknown team: %d", c)
	}
	for _, x := range []string{"0s", "367d", "-1h", "junk"} {
		if c, _, _ := inviteRun(t, dsn, nil, "team", "invite", "t", "--subject", "s", "--public-url", "https://h", "--expires", x); c != 1 && c != 2 {
			t.Fatalf("expires %s: %d", x, c)
		}
	}
	for _, s := range []string{"a\x01b", strings.Repeat("x", 300)} {
		if c, _, _ := inviteRun(t, dsn, nil, "team", "invite", "t", "--subject", s, "--public-url", "https://h"); c != 1 && c != 2 {
			t.Fatalf("subject %.8q: %d", s, c)
		}
	}
	if got := len(inviteRows(t, dsn)); got != n {
		t.Fatalf("rows %d, want %d", got, n)
	}
	if c, _, _ := inviteRun(t, dsn, nil, "team", "invite", "t", "--subject", "s", "--public-url", "https://h", "--expires", "366d"); c != 0 {
		t.Fatalf("366d: %d", c)
	}
}

func TestInviteListStatuses(t *testing.T) {
	dsn := pgtest.DSN(t)
	orgWant(t, dsn, 0, "created team t\n", "team", "create", "t")
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	now := time.Now().UTC()
	ins := func(id string, exp time.Time, used, revoked bool) {
		var u, r *time.Time
		if used {
			u = &now
		}
		if revoked {
			r = &now
		}
		if _, err := conn.Exec(ctx, `insert into invites (id, realm_id, team, subject, code_hash, created_by, created_at, expires_at, used_at, revoked_at)
			values ($1,1,'t','s',$2,'ann',$3,$4,$5,$6)`, id, "hash-"+id, now.Add(-time.Hour), exp, u, r); err != nil {
			t.Fatal(err)
		}
	}
	ins("i-pending", now.Add(time.Hour), false, false)
	ins("i-used", now.Add(time.Hour), true, false)
	ins("i-expired", now.Add(-time.Minute), false, false)
	ins("i-revoked", now.Add(time.Hour), false, true)
	c, out, e := inviteRun(t, dsn, nil, "invite", "list")
	if c != 0 {
		t.Fatalf("%d %q", c, e)
	}
	got := map[string]string{}
	for _, l := range strings.Split(strings.TrimSpace(out), "\n") {
		f := strings.Split(l, "\t")
		if len(f) != 8 {
			t.Fatalf("fields %d in %q", len(f), l)
		}
		got[f[0]] = f[6]
		if f[7] != "-" {
			t.Fatalf("used token %q", f[7])
		}
	}
	want := map[string]string{"i-pending": "pending", "i-used": "used", "i-expired": "expired", "i-revoked": "revoked"}
	for k, v := range want {
		if got[k] != v {
			t.Fatalf("%s: %q, want %q (%v)", k, got[k], v, got)
		}
	}
	if strings.Contains(out, "hash-") || strings.Contains(out, "rhqi_") {
		t.Fatalf("list leaks code or hash: %q", out)
	}
}

func TestInviteRevoke(t *testing.T) {
	dsn := pgtest.DSN(t)
	orgWant(t, dsn, 0, "created team t\n", "team", "create", "t")
	if c, _, _ := inviteRun(t, dsn, nil, "team", "invite", "t", "--subject", "s", "--public-url", "https://h"); c != 0 {
		t.Fatal(c)
	}
	id := inviteRows(t, dsn)[0].ID
	if c, o, _ := inviteRun(t, dsn, nil, "invite", "revoke", id); c != 0 || o != "revoked "+id+"\n" {
		t.Fatalf("%d %q", c, o)
	}
	if _, o, _ := inviteRun(t, dsn, nil, "invite", "list"); !strings.Contains(o, "\trevoked\t") {
		t.Fatalf("list %q", o)
	}
	if c, _, _ := inviteRun(t, dsn, nil, "invite", "revoke", "nope"); c != 1 {
		t.Fatalf("unknown: %d", c)
	}
}

func TestInviteTokenRevokeCascadesToServiceTokens(t *testing.T) {
	dsn := pgtest.DSN(t)
	ctx := context.Background()
	inviteRun(t, dsn, nil, "token", "list") // migrates
	st, err := postgres.Open(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Now().UTC()
	if err := st.CreateToken(ctx, postgres.Token{ID: "dev", RealmID: 1, Subject: "s", Name: "d", Scopes: []string{"read"},
		Hash: "h1", CreatedAt: now, ExpiresAt: now.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if err := st.MintRelayToken(ctx, 1, postgres.Token{ID: "svc", Subject: "s", Name: "r", Scopes: []string{"read"},
		Hash: "h2", CreatedAt: now, ExpiresAt: now.Add(time.Hour), RepoKey: "r", ParentTokenID: "dev"}); err != nil {
		t.Fatal(err)
	}
	if c, _, e := inviteRun(t, dsn, nil, "token", "revoke", "dev"); c != 0 {
		t.Fatalf("%d %q", c, e)
	}
	_, out, _ := inviteRun(t, dsn, nil, "token", "list")
	for _, l := range strings.Split(strings.TrimSpace(out), "\n") {
		if !strings.HasSuffix(l, "\trevoked") {
			t.Fatalf("not revoked: %q", l)
		}
	}
	if strings.Count(out, "\n") != 2 {
		t.Fatalf("list %q", out)
	}
}
