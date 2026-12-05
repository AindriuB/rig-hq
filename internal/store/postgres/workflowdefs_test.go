package postgres_test

import (
	"testing"
	"time"

	"github.com/AindriuB/rig-hq/internal/store/postgres/pgtest"
	"github.com/jackc/pgx/v5"
)

func TestMigration0010(t *testing.T) {
	dsn := pgtest.DSN(t)
	s := pgtest.Open(t, dsn)
	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	c, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(ctx)
	count := func() (n int) {
		if err := c.QueryRow(ctx, `select count(*) from workflow_definitions`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return
	}
	if n := count(); n != 0 {
		t.Fatalf("%d rows", n)
	}
	for _, q := range []string{`drop table workflow_definitions`, `delete from schema_migrations where version=10`} {
		if _, err := c.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if n := count(); n != 0 {
		t.Fatalf("%d rows after re-migrate", n)
	}
	if _, err := c.Exec(ctx, `insert into workflow_definitions values (1,'w',0,'{}',now())`); err == nil {
		t.Fatal("version 0 accepted")
	}
}

func TestPutWorkflowDefinition(t *testing.T) {
	dsn := pgtest.DSN(t)
	s := pgtest.Open(t, dsn)
	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	c, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(ctx)
	if _, err := c.Exec(ctx, `insert into realms (id, name) values (2, 'other')`); err != nil {
		t.Fatal(err)
	}
	row := func(realm int64, name string, v int) (def string, at time.Time, n int) {
		if err := c.QueryRow(ctx, `select count(*) from workflow_definitions where realm_id=$1 and workflow_name=$2 and workflow_version=$3`, realm, name, v).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n == 1 {
			if err := c.QueryRow(ctx, `select definition::text, updated_at from workflow_definitions where realm_id=$1 and workflow_name=$2 and workflow_version=$3`, realm, name, v).Scan(&def, &at); err != nil {
				t.Fatal(err)
			}
		}
		return
	}
	t0 := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	a := []byte(`{"initial":"a","transitions":[],"final":[]}`)
	b := []byte(`{"initial":"b","transitions":[],"final":[]}`)
	if err := s.PutWorkflowDefinition(ctx, 1, "w", 1, a, t0); err != nil {
		t.Fatal(err)
	}
	if err := s.PutWorkflowDefinition(ctx, 1, "w", 1, a, t0.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if def, at, n := row(1, "w", 1); n != 1 || !at.Equal(t0) || def == "" {
		t.Fatalf("same content: %q %v %d", def, at, n)
	}
	if err := s.PutWorkflowDefinition(ctx, 1, "w", 1, b, t0.Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if def, at, _ := row(1, "w", 1); !at.Equal(t0.Add(2*time.Hour)) || def != `{"final": [], "initial": "b", "transitions": []}` {
		t.Fatalf("different content: %q %v", def, at)
	}
	for _, k := range []struct {
		realm int64
		v     int
	}{{2, 1}, {1, 2}} {
		if err := s.PutWorkflowDefinition(ctx, k.realm, "w", k.v, a, t0); err != nil {
			t.Fatal(err)
		}
		if _, _, n := row(k.realm, "w", k.v); n != 1 {
			t.Fatalf("%+v missing", k)
		}
	}
	if _, _, n := row(1, "w", 1); n != 1 {
		t.Fatal("original row gone")
	}
}
