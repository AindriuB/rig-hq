package postgres_test

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/AindriuB/rig-hq/internal/store/postgres/pgtest"
	"github.com/AindriuB/rig-hq/internal/workflowdef"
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
			if err := c.QueryRow(ctx, `select definition, updated_at from workflow_definitions where realm_id=$1 and workflow_name=$2 and workflow_version=$3`, realm, name, v).Scan(&def, &at); err != nil {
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
	if def, at, _ := row(1, "w", 1); !at.Equal(t0.Add(2*time.Hour)) || def != string(b) {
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

// nearLimit builds a definition whose canonical encoding is 16284 to 16384
// bytes.
func nearLimit(t *testing.T) []byte {
	t.Helper()
	name := func(i, n int) string { return fmt.Sprintf("%03d", i) + strings.Repeat("x", n-3) }
	d := workflowdef.Definition{Initial: name(0, 128)}
	var all []string
	for i := 0; i < 20; i++ {
		all = append(all, name(i, 128))
	}
	// Each transition lists all 20 states; the 6th is filled one name at a
	// time until the next name would pass the limit.
	for i := 0; i < 5; i++ {
		d.Transitions = append(d.Transitions, workflowdef.Transition{From: all, To: all[i]})
	}
	d.Transitions = append(d.Transitions, workflowdef.Transition{To: all[5]})
	last := &d.Transitions[len(d.Transitions)-1]
	for _, n := range all {
		last.From = append(last.From, n)
		if encLen(t, d) > 16384-130 {
			break
		}
	}
	if gap := 16384 - encLen(t, d); gap >= 8 {
		n := gap - 4
		if n > 128 {
			n = 128
		}
		d.Final = append(d.Final, name(30, n))
	}
	enc, err := d.Encode()
	if err != nil || len(enc) < 16284 || len(enc) > 16384 {
		t.Fatalf("len %d err %v", len(enc), err)
	}
	return enc
}

func encLen(t *testing.T, d workflowdef.Definition) int {
	enc, err := d.Encode()
	if err != nil {
		t.Fatal(err)
	}
	return len(enc)
}

func TestWorkflowDefinitionRoundTripNearLimit(t *testing.T) {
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
	enc := nearLimit(t)
	if err := s.PutWorkflowDefinition(ctx, 1, "big", 1, enc, time.Now()); err != nil {
		t.Fatal(err)
	}
	var got string
	if err := c.QueryRow(ctx, `select definition from workflow_definitions where workflow_name='big'`).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != string(enc) {
		t.Fatalf("read back differs: %d vs %d bytes", len(got), len(enc))
	}
	if _, err := workflowdef.Parse([]byte(got)); err != nil {
		t.Fatal(err)
	}
	if err := s.PutWorkflowDefinition(ctx, 1, "over", 1, append(enc, []byte(strings.Repeat(" ", 101))...), time.Now()); err == nil {
		t.Fatal("over-limit bytes accepted")
	}
}
