package main

import (
	"context"
	"strings"
	"testing"

	"github.com/AindriuB/rig-hq/internal/store/postgres/pgtest"
	"github.com/jackc/pgx/v5"
)

func TestAdminTopicCreateListDelete(t *testing.T) {
	dsn := pgtest.DSN(t)
	orgWant(t, dsn, 0, "created topic a/b\n", "topic", "create", "a/b")
	orgWant(t, dsn, 0, "a/b\n", "topic", "list")
	if c, _, e := orgRun(t, dsn, "topic", "create", "a/b"); c != 1 || !strings.Contains(e, "already exists") {
		t.Fatalf("dup: %d %q", c, e)
	}
	if c, o, e := orgRun(t, dsn, "topic", "create", "A"); c == 0 || o != "" || !strings.Contains(e, `"A"`) {
		t.Fatalf("bad name: %d %q %q", c, o, e)
	}
}

func TestAdminTopicDeleteRetires(t *testing.T) {
	dsn := pgtest.DSN(t)
	orgWant(t, dsn, 0, "created topic a/b\n", "topic", "create", "a/b")
	orgWant(t, dsn, 0, "deleted topic a/b\n", "topic", "delete", "a/b")
	orgWant(t, dsn, 0, "", "topic", "list")
	if c, _, e := orgRun(t, dsn, "topic", "create", "a/b"); c != 1 || !strings.Contains(e, "retired") {
		t.Fatalf("recreate: %d %q", c, e)
	}
}

func TestAdminTopicTeamSubscribe(t *testing.T) {
	dsn := pgtest.DSN(t)
	orgWant(t, dsn, 0, "created team t\n", "team", "create", "t")
	orgWant(t, dsn, 0, "created topic a/b\n", "topic", "create", "a/b")
	orgWant(t, dsn, 0, "subscribed t to a/b\n", "team", "topic", "add", "t", "a/b")
	orgWant(t, dsn, 0, "subscribed t to a/b\n", "team", "topic", "add", "t", "a/b")
	orgWant(t, dsn, 0, "topic\ta/b\n", "team", "show", "t")
	var by string
	conn, err := pgx.Connect(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(context.Background())
	if err := conn.QueryRow(context.Background(), `select subscribed_by from team_topics`).Scan(&by); err != nil || by != "admin" {
		t.Fatalf("subscribed_by %q %v", by, err)
	}
	orgWant(t, dsn, 0, "unsubscribed t from a/b\n", "team", "topic", "remove", "t", "a/b")
	orgWant(t, dsn, 0, "unsubscribed t from a/b\n", "team", "topic", "remove", "t", "a/b")
	orgWant(t, dsn, 0, "", "team", "show", "t")
	if c, _, e := orgRun(t, dsn, "team", "topic", "add", "nope", "a/b"); c != 1 || !strings.Contains(e, "nope") {
		t.Fatalf("unknown team: %d %q", c, e)
	}
	if c, _, e := orgRun(t, dsn, "team", "topic", "remove", "nope", "a/b"); c != 1 || !strings.Contains(e, "nope") {
		t.Fatalf("remove unknown team: %d %q", c, e)
	}
	if c, _, e := orgRun(t, dsn, "team", "topic", "remove", "t", "x/y"); c != 1 || !strings.Contains(e, "x/y") {
		t.Fatalf("remove unknown topic: %d %q", c, e)
	}
	if c, _, e := orgRun(t, dsn, "team", "topic", "add", "t", "x/y"); c != 1 || !strings.Contains(e, "x/y") {
		t.Fatalf("unknown topic: %d %q", c, e)
	}
}

func TestAdminTopicUsage(t *testing.T) {
	dsn := pgtest.DSN(t)
	for _, a := range [][]string{
		{"team", "topic"}, {"team", "topic", "add", "t"}, {"team", "topic", "add", "t", "a", "b"},
		{"team", "topic", "bogus", "t", "a"}, {"topic", "create"}, {"topic", "list", "x"}, {"topic", "bogus"},
	} {
		if c, _, e := orgRun(t, dsn, a...); c != 2 || !strings.Contains(e, "usage") {
			t.Fatalf("%v: %d %q", a, c, e)
		}
	}
}

func TestAdminTopicHelp(t *testing.T) {
	for _, w := range []string{"admin topic create NAME", "admin topic delete NAME", "admin topic list",
		"admin team topic add TEAM TOPIC", "admin team topic remove TEAM TOPIC"} {
		if !strings.Contains(usage, w) {
			t.Errorf("usage lacks %q", w)
		}
	}
}
