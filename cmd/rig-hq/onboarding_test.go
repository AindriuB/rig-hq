package main

import (
	"strings"
	"testing"

	"github.com/AindriuB/rig-hq/internal/store/postgres/pgtest"
)

const onbRepo = "example.com/acme/onb"

func onbBatch() string {
	return strings.ReplaceAll(v1Batch(), v1Repo, onbRepo)
}

func repoState(t *testing.T, base, tok string) string {
	t.Helper()
	m := getJSON(t, base+"/v1/me?repo="+onbRepo, tok, 200)
	return m["repo"].(map[string]any)["state"].(string)
}

func TestOnboardingMemberRegisters(t *testing.T) {
	env := map[string]string{"RIGHQ_DATABASE_URL": pgtest.DSN(t)}
	mustCLI(t, env, "admin", "team", "create", "t")
	mustCLI(t, env, "admin", "member", "add", "t", "ann")
	tok := mkToken(t, env, "ann", "rig.read", "rig.events:write", "rig.repos:register")
	base, _ := startServe(t, env)

	if s := repoState(t, base, tok); s != "not_registered" {
		t.Fatalf("before: %s", s)
	}
	c, _, b := call(t, "POST", base+"/v1/repo-registrations", tok, `{"repo":"`+onbRepo+`","team":"t"}`)
	if c != 201 {
		t.Fatalf("register: %d %s", c, b)
	}
	if s := repoState(t, base, tok); s != "registered_empty" {
		t.Fatalf("after register: %s", s)
	}
	if c, _, b := call(t, "POST", base+"/v1/events", tok, onbBatch()); c != 200 {
		t.Fatalf("ingest: %d %s", c, b)
	}
	if s := repoState(t, base, tok); s != "visible" {
		t.Fatalf("after ingest: %s", s)
	}
	if n := len(items(t, getJSON(t, base+"/v1/tasks", tok, 200))); n != 1 {
		t.Fatalf("tasks: %d", n)
	}
}

func TestOnboardingNonMemberPendingThenApproved(t *testing.T) {
	env := map[string]string{"RIGHQ_DATABASE_URL": pgtest.DSN(t)}
	mustCLI(t, env, "admin", "team", "create", "t")
	mustCLI(t, env, "admin", "team", "create", "u")
	mustCLI(t, env, "admin", "member", "add", "t", "ann")
	mustCLI(t, env, "admin", "member", "add", "u", "bob")
	ann := mkToken(t, env, "ann", "rig.read")
	bob := mkToken(t, env, "bob", "rig.read")
	eve := mkToken(t, env, "eve", "rig.read", "rig.events:write", "rig.repos:register")
	base, _ := startServe(t, env)

	// Ingest alone never maps the repo.
	if c, _, b := call(t, "POST", base+"/v1/events", eve, onbBatch()); c != 200 {
		t.Fatalf("ingest: %d %s", c, b)
	}
	if s := repoState(t, base, ann); s != "not_registered" {
		t.Fatalf("after ingest: %s", s)
	}
	c, _, b := call(t, "POST", base+"/v1/repo-registrations", eve, `{"repo":"`+onbRepo+`","team":"t"}`)
	if c != 202 || !strings.Contains(string(b), "approve_command") {
		t.Fatalf("register: %d %s", c, b)
	}
	if s := repoState(t, base, eve); s != "pending" {
		t.Fatalf("requester: %s", s)
	}
	if s := repoState(t, base, bob); s != "not_registered" {
		t.Fatalf("other team: %s", s)
	}
	if out := mustCLI(t, env, "admin", "repo", "approve", "t", onbRepo); out != "approved "+onbRepo+" for t\n" {
		t.Fatalf("approve output %q", out)
	}
	if s := repoState(t, base, ann); s != "visible" {
		t.Fatalf("after approve: %s", s)
	}
	if s := repoState(t, base, bob); s != "not_registered" {
		t.Fatalf("other team after approve: %s", s)
	}
}

func TestOnboardingRegisterNeedsScope(t *testing.T) {
	env := map[string]string{"RIGHQ_DATABASE_URL": pgtest.DSN(t)}
	mustCLI(t, env, "admin", "team", "create", "t")
	mustCLI(t, env, "admin", "member", "add", "t", "ann")
	tok := mkToken(t, env, "ann", "rig.read")
	base, _ := startServe(t, env)

	if c, _, b := call(t, "POST", base+"/v1/repo-registrations", tok, `{"repo":"`+onbRepo+`","team":"t"}`); c != 403 {
		t.Fatalf("register without scope: %d %s", c, b)
	}
	if s := repoState(t, base, tok); s != "not_registered" {
		t.Fatalf("state: %s", s)
	}
}

func TestApproveCLIExitCodes(t *testing.T) {
	env := map[string]string{"RIGHQ_DATABASE_URL": pgtest.DSN(t)}
	mustCLI(t, env, "admin", "team", "create", "t")
	c, _, errs := cli(t, env, "admin", "repo", "approve", "t", onbRepo)
	if c != 1 || !strings.Contains(errs, "for team t") || !strings.Contains(errs, onbRepo) {
		t.Errorf("nothing pending: %d %q", c, errs)
	}
	bad := map[string]string{"RIGHQ_DATABASE_URL": "postgres://127.0.0.1:1/none"}
	// An unreachable DSN proves validation runs before the store opens.
	if c, _, e := cli(t, bad, "admin", "repo", "approve", "Bad", onbRepo); c != 1 || strings.Contains(e, "connect") {
		t.Errorf("bad team: %d %q", c, e)
	}
	if c, _, e := cli(t, bad, "admin", "repo", "approve", "t", "no key"); c != 1 || strings.Contains(e, "connect") {
		t.Errorf("bad key: %d %q", c, e)
	}
	if c, _, _ := cli(t, env, "admin", "repo", "approve", "t"); c != 2 {
		t.Errorf("arg count: %d", c)
	}
}
