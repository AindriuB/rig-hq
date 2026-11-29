package main

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/AindriuB/rig-hq/internal/store/postgres/pgtest"
)

// orgRun runs `rig-hq admin …` against dsn and returns exit code, stdout, stderr.
func orgRun(t *testing.T, dsn string, args ...string) (int, string, string) {
	t.Helper()
	env := func(k string) string {
		if k == "RIGHQ_DATABASE_URL" {
			return dsn
		}
		return ""
	}
	var out, errb bytes.Buffer
	c := run(context.Background(), append([]string{"admin"}, args...), env, &out, &errb)
	return c, out.String(), errb.String()
}

func orgWant(t *testing.T, dsn string, code int, out string, args ...string) {
	t.Helper()
	c, o, e := orgRun(t, dsn, args...)
	if c != code || o != out {
		t.Fatalf("%v: code=%d out=%q err=%q; want %d %q", args, c, o, e, code, out)
	}
}

func TestAdminTeamCreateDelete(t *testing.T) {
	dsn := pgtest.DSN(t)
	orgWant(t, dsn, 0, "created team core\n", "team", "create", "core")
	orgWant(t, dsn, 0, "deleted team core\n", "team", "delete", "core")
	orgWant(t, dsn, 0, "", "team", "list")
}

func TestAdminTeamListShow(t *testing.T) {
	dsn := pgtest.DSN(t)
	orgWant(t, dsn, 0, "created team b\n", "team", "create", "b")
	orgWant(t, dsn, 0, "created team a\n", "team", "create", "a")
	orgWant(t, dsn, 0, "added zed to a\n", "member", "add", "a", "zed")
	orgWant(t, dsn, 0, "added ann to a\n", "member", "add", "a", "ann")
	orgWant(t, dsn, 0, "mapped h.io/x/y to a\n", "repo", "map", "a", "h.io/x/y")
	orgWant(t, dsn, 0, "a\tmembers=2\trepos=1\nb\tmembers=0\trepos=0\n", "team", "list")
	orgWant(t, dsn, 0, "member\tann\nmember\tzed\nrepo\th.io/x/y\n", "team", "show", "a")
}

func TestAdminMemberAddRemove(t *testing.T) {
	dsn := pgtest.DSN(t)
	orgWant(t, dsn, 0, "created team a\n", "team", "create", "a")
	orgWant(t, dsn, 0, "added ann to a\n", "member", "add", "a", "ann")
	orgWant(t, dsn, 0, "removed ann from a\n", "member", "remove", "a", "ann")
	if c, _, e := orgRun(t, dsn, "member", "remove", "a", "ann"); c != 1 || e == "" {
		t.Fatalf("remove absent: %d %q", c, e)
	}
}

func TestAdminRepoMapUnmap(t *testing.T) {
	dsn := pgtest.DSN(t)
	orgWant(t, dsn, 0, "created team a\n", "team", "create", "a")
	orgWant(t, dsn, 0, "mapped github.com/acme/rig to a\n", "repo", "map", "a", "github.com/acme/rig")
	orgWant(t, dsn, 0, "unmapped github.com/acme/rig from a\n", "repo", "unmap", "a", "github.com/acme/rig")
	if c, _, e := orgRun(t, dsn, "repo", "unmap", "a", "github.com/acme/rig"); c != 1 || e == "" {
		t.Fatalf("unmap absent: %d %q", c, e)
	}
}

func TestAdminOrgRefusals(t *testing.T) {
	dsn := pgtest.DSN(t)
	orgWant(t, dsn, 0, "created team a\n", "team", "create", "a")
	for _, c := range []struct {
		args []string
		code int
		msg  string
	}{
		{[]string{"team", "create", "a"}, 1, "already exists"},
		{[]string{"team", "delete", "ghost"}, 1, "unknown team ghost"},
		{[]string{"member", "add", "ghost", "ann"}, 1, "unknown team ghost"},
		{[]string{"repo", "map", "ghost", "h/x"}, 1, "unknown team ghost"},
		{[]string{"team", "show", "ghost"}, 1, "unknown team ghost"},
		{[]string{"team", "create", "Bad_Name"}, 1, "invalid team name"},
		{[]string{"repo", "map", "a", "GitHub.com/x/y"}, 1, "upper-case"},
		{[]string{"repo", "map", "a", "h/x.git"}, 1, ".git"},
		{[]string{"team", "create"}, 2, "usage:"},
		{[]string{"member", "add", "a"}, 2, "usage:"},
		{[]string{"team", "list", "extra"}, 2, "usage:"},
		{[]string{"team", "bogus"}, 2, "unknown"},
		{[]string{"team"}, 2, "usage:"},
	} {
		code, out, e := orgRun(t, dsn, c.args...)
		if code != c.code || out != "" || !strings.Contains(e, c.msg) {
			t.Errorf("%v: code=%d out=%q err=%q", c.args, code, out, e)
		}
	}
}

func TestHelpListsOrgCommands(t *testing.T) {
	var out bytes.Buffer
	run(context.Background(), []string{"help"}, noEnv, &out, &bytes.Buffer{})
	for _, w := range []string{"admin team create", "admin team delete", "admin team list", "admin team show",
		"admin member add", "admin member remove", "admin repo map", "admin repo unmap"} {
		if !strings.Contains(out.String(), w) {
			t.Errorf("help lacks %q", w)
		}
	}
}
