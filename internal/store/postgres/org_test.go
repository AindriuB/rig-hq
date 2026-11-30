package postgres_test

import (
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/AindriuB/rig-hq/internal/store/postgres"
	"github.com/AindriuB/rig-hq/internal/store/postgres/pgtest"
	"github.com/jackc/pgx/v5"
)

func orgEq(t *testing.T, what string, got, want []string) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%s: got %#v want %#v", what, got, want)
	}
}

func TestTeamLifecycle(t *testing.T) {
	s := pgtest.New(t)
	if err := s.CreateTeam(ctx, 1, "a"); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateTeam(ctx, 1, "a"); !errors.Is(err, postgres.ErrExists) {
		t.Fatalf("duplicate: %v", err)
	}
	if err := s.AddMember(ctx, 1, "a", "ann"); err != nil {
		t.Fatal(err)
	}
	if err := s.MapRepo(ctx, 1, "a", "h/x"); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteTeam(ctx, 1, "a"); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteTeam(ctx, 1, "a"); !errors.Is(err, postgres.ErrNotFound) {
		t.Fatalf("delete absent: %v", err)
	}
	// cascade: members and mappings are gone, so re-creating gives an empty team.
	if err := s.CreateTeam(ctx, 1, "a"); err != nil {
		t.Fatal(err)
	}
	ts, err := s.ListTeams(ctx, 1, nil)
	if err != nil || len(ts) != 1 || len(ts[0].Members) != 0 || len(ts[0].Repos) != 0 {
		t.Fatalf("%+v %v", ts, err)
	}
	if got, _ := s.TeamsOf(ctx, 1, "ann"); len(got) != 0 {
		t.Fatalf("member survived delete: %v", got)
	}
}

func TestMembership(t *testing.T) {
	s := pgtest.New(t)
	if err := s.AddMember(ctx, 1, "nope", "ann"); !errors.Is(err, postgres.ErrNotFound) {
		t.Fatalf("unknown team: %v", err)
	}
	if err := s.CreateTeam(ctx, 1, "a"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := s.AddMember(ctx, 1, "a", "ann"); err != nil {
			t.Fatalf("add #%d: %v", i, err)
		}
	}
	ts, _ := s.ListTeams(ctx, 1, nil)
	orgEq(t, "members", ts[0].Members, []string{"ann"})
	if err := s.RemoveMember(ctx, 1, "a", "ann"); err != nil {
		t.Fatal(err)
	}
	if err := s.RemoveMember(ctx, 1, "a", "ann"); !errors.Is(err, postgres.ErrNotFound) {
		t.Fatalf("remove absent: %v", err)
	}
	if err := s.RemoveMember(ctx, 1, "nope", "ann"); !errors.Is(err, postgres.ErrNotFound) {
		t.Fatalf("remove unknown team: %v", err)
	}
}

func TestRepoMapping(t *testing.T) {
	s := pgtest.New(t)
	if err := s.MapRepo(ctx, 1, "nope", "h/x"); !errors.Is(err, postgres.ErrNotFound) {
		t.Fatalf("unknown team: %v", err)
	}
	for _, n := range []string{"a", "b"} {
		if err := s.CreateTeam(ctx, 1, n); err != nil {
			t.Fatal(err)
		}
	}
	for _, n := range []string{"a", "b", "a"} { // one repo, several teams; repeat is a no-op
		if err := s.MapRepo(ctx, 1, n, "h/x"); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.MapRepo(ctx, 1, "a", "h/w"); err != nil {
		t.Fatal(err)
	}
	ts, _ := s.ListTeams(ctx, 1, nil)
	orgEq(t, "a repos", ts[0].Repos, []string{"h/w", "h/x"})
	orgEq(t, "b repos", ts[1].Repos, []string{"h/x"})
	if err := s.UnmapRepo(ctx, 1, "a", "h/x"); err != nil {
		t.Fatal(err)
	}
	if err := s.UnmapRepo(ctx, 1, "a", "h/x"); !errors.Is(err, postgres.ErrNotFound) {
		t.Fatalf("unmap absent: %v", err)
	}
	if err := s.UnmapRepo(ctx, 1, "nope", "h/x"); !errors.Is(err, postgres.ErrNotFound) {
		t.Fatalf("unmap unknown team: %v", err)
	}
}

func TestListTeamsOnly(t *testing.T) {
	s := pgtest.New(t)
	for _, n := range []string{"c", "a", "b"} {
		if err := s.CreateTeam(ctx, 1, n); err != nil {
			t.Fatal(err)
		}
	}
	for _, m := range []string{"zed", "ann"} {
		if err := s.AddMember(ctx, 1, "a", m); err != nil {
			t.Fatal(err)
		}
	}
	names := func(only []string) []string {
		ts, err := s.ListTeams(ctx, 1, only)
		if err != nil {
			t.Fatal(err)
		}
		out := []string{}
		for _, x := range ts {
			out = append(out, x.Name)
		}
		return out
	}
	orgEq(t, "nil", names(nil), []string{"a", "b", "c"})
	orgEq(t, "empty", names([]string{}), []string{})
	orgEq(t, "subset", names([]string{"c", "a", "ghost"}), []string{"a", "c"})
	ts, _ := s.ListTeams(ctx, 1, []string{"a"})
	orgEq(t, "members sorted", ts[0].Members, []string{"ann", "zed"})
	if ts[0].CreatedAt.IsZero() {
		t.Fatal("created_at unset")
	}
	if other, _ := s.ListTeams(ctx, 2, nil); len(other) != 0 {
		t.Fatalf("other realm: %v", other)
	}
}

func TestTeamsOf(t *testing.T) {
	s := pgtest.New(t)
	for _, n := range []string{"b", "a", "c"} {
		if err := s.CreateTeam(ctx, 1, n); err != nil {
			t.Fatal(err)
		}
	}
	for _, n := range []string{"b", "a"} {
		if err := s.AddMember(ctx, 1, n, "ann"); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.AddMember(ctx, 1, "c", "bob"); err != nil {
		t.Fatal(err)
	}
	got, err := s.TeamsOf(ctx, 1, "ann")
	if err != nil {
		t.Fatal(err)
	}
	orgEq(t, "ann", got, []string{"a", "b"})
	got, err = s.TeamsOf(ctx, 1, "nobody")
	if err != nil || got == nil || len(got) != 0 {
		t.Fatalf("nobody: %#v %v", got, err)
	}
}

func TestTouchSource(t *testing.T) {
	dsn := pgtest.DSN(t)
	s := pgtest.Open(t, dsn)
	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	t0 := time.Date(2026, 11, 28, 10, 0, 0, 0, time.UTC)
	src := postgres.Source{RepoKey: "h/x", CloneID: "c1", Developer: "ann", WorkflowName: "w1", WorkflowVersion: 1}
	type row struct {
		dev, wf                  string
		ver                      int64
		first, last              time.Time
		devF, devL, repoF, repoL time.Time
	}
	read := func() row {
		var r row
		conn, err := pgx.Connect(ctx, dsn)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close(ctx)
		err = conn.QueryRow(ctx, `select so.developer, so.workflow_name, so.workflow_version, so.first_seen, so.last_seen,
			d.first_seen, d.last_seen, r.first_seen, r.last_seen
			from sources so, developers d, repos r
			where so.realm_id=1 and so.repo_key='h/x' and so.clone_id='c1' and d.subject='ann' and r.repo_key='h/x'`).
			Scan(&r.dev, &r.wf, &r.ver, &r.first, &r.last, &r.devF, &r.devL, &r.repoF, &r.repoL)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	if err := s.TouchSource(ctx, 1, src, t0); err != nil {
		t.Fatal(err)
	}
	// later sighting: new developer and workflow win, first_seen stays
	src2 := src
	src2.Developer, src2.WorkflowName, src2.WorkflowVersion = "bob", "w2", 2
	if err := s.TouchSource(ctx, 1, src2, t0.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	// earlier sighting: first_seen moves back, last_seen and latest workflow stay
	src3 := src
	src3.WorkflowName, src3.WorkflowVersion = "w0", 0
	if err := s.TouchSource(ctx, 1, src3, t0.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	r := read()
	if r.dev != "bob" || r.wf != "w2" || r.ver != 2 {
		t.Fatalf("latest not kept: %+v", r)
	}
	if !r.first.Equal(t0.Add(-time.Hour)) || !r.last.Equal(t0.Add(time.Hour)) {
		t.Fatalf("source times: %+v", r)
	}
	if !r.devF.Equal(t0.Add(-time.Hour)) || !r.devL.Equal(t0) {
		t.Fatalf("developer times: %+v", r)
	}
	if !r.repoF.Equal(t0.Add(-time.Hour)) || !r.repoL.Equal(t0.Add(time.Hour)) {
		t.Fatalf("repo times: %+v", r)
	}
}

func TestMigration0007BackfillsLastEventAt(t *testing.T) {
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
	// Put the database back as it was before 0007.
	for _, q := range []string{
		`alter table developers drop column last_event_at`,
		`delete from schema_migrations where version=7`,
	} {
		if _, err := c.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	t1 := time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC)
	t2 := t1.Add(48 * time.Hour)
	for i, at := range []time.Time{t2, t1} {
		e := ev(fmt.Sprintf("0%d", i), i+1)
		e.Time = at
		r := rec(e)
		r.Developer = "ann"
		if _, _, err := s.AppendEvents(ctx, 1, []postgres.EventRecord{r}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := c.Exec(ctx, `insert into developers (realm_id, subject, first_seen, last_seen)
		values (1,'ann',$1,$1),(1,'idle',$1,$1)`, t1); err != nil {
		t.Fatal(err)
	}
	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	var ann, idle *time.Time
	if err := c.QueryRow(ctx, `select (select last_event_at from developers where subject='ann'),
		(select last_event_at from developers where subject='idle')`).Scan(&ann, &idle); err != nil {
		t.Fatal(err)
	}
	if ann == nil || !ann.Equal(t2) || idle != nil {
		t.Fatalf("ann=%v idle=%v", ann, idle)
	}
}

func TestTouchSourceLastEventAt(t *testing.T) {
	dsn := pgtest.DSN(t)
	s := pgtest.Open(t, dsn)
	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	t0 := time.Date(2026, 11, 28, 10, 0, 0, 0, time.UTC)
	at := func(h int) *time.Time { v := t0.Add(time.Duration(h) * time.Hour); return &v }
	src := postgres.Source{RepoKey: "h/x", CloneID: "c1", Developer: "ann"}
	read := func() (last time.Time, ev *time.Time) {
		c, err := pgx.Connect(ctx, dsn)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close(ctx)
		if err := c.QueryRow(ctx, `select last_seen, last_event_at from developers where subject='ann'`).Scan(&last, &ev); err != nil {
			t.Fatal(err)
		}
		return
	}
	// empty first batch: row is created with a null event time
	if err := s.TouchSource(ctx, 1, src, t0); err != nil {
		t.Fatal(err)
	}
	if _, e := read(); e != nil {
		t.Fatalf("empty batch set %v", e)
	}
	src.LastEventAt = at(5)
	if err := s.TouchSource(ctx, 1, src, t0.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	// older event: last_seen advances, last_event_at stays
	src.LastEventAt = at(4)
	if err := s.TouchSource(ctx, 1, src, t0.Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	// empty batch: unchanged
	src.LastEventAt = nil
	if err := s.TouchSource(ctx, 1, src, t0.Add(3*time.Hour)); err != nil {
		t.Fatal(err)
	}
	last, e := read()
	if !last.Equal(t0.Add(3*time.Hour)) || e == nil || !e.Equal(t0.Add(5*time.Hour)) {
		t.Fatalf("last_seen=%v last_event_at=%v", last, e)
	}
}

func TestTouchSourceEnvironment(t *testing.T) {
	dsn := pgtest.DSN(t)
	s := pgtest.Open(t, dsn)
	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	t0 := time.Date(2026, 11, 28, 10, 0, 0, 0, time.UTC)
	str := func(v string) *string { return &v }
	touch := func(key string, env *string, h int) {
		t.Helper()
		src := postgres.Source{RepoKey: "h/x", CloneID: key, Developer: "ann", WorkflowName: "w", WorkflowVersion: 1, Environment: env}
		if err := s.TouchSource(ctx, 1, src, t0.Add(time.Duration(h)*time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	read := func(key string) (env *string, last time.Time) {
		t.Helper()
		c, err := pgx.Connect(ctx, dsn)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close(ctx)
		if err := c.QueryRow(ctx, `select environment, last_seen from sources where clone_id=$1`, key).Scan(&env, &last); err != nil {
			t.Fatal(err)
		}
		return
	}
	want := func(key, w string) {
		t.Helper()
		if e, _ := read(key); w == "" && e != nil || w != "" && (e == nil || *e != w) {
			t.Fatalf("%s environment %v, want %q", key, e, w)
		}
	}
	// AC4: a null touch keeps the label while last_seen advances
	touch("a", str("homelab"), 0)
	touch("a", nil, 1)
	if e, last := read("a"); e == nil || *e != "homelab" || !last.Equal(t0.Add(time.Hour)) {
		t.Fatalf("a: %v %v", e, last)
	}
	// AC5: an older label never replaces a newer one; a newer one does
	touch("b", str("homelab"), 2)
	touch("b", str("laptop"), 1)
	want("b", "homelab")
	touch("b", str("laptop"), 3)
	want("b", "laptop")
	// a label fills a null even from an older sighting
	touch("c", nil, 5)
	want("c", "")
	touch("c", str("homelab"), 1)
	want("c", "homelab")
}

func TestMigration0008(t *testing.T) {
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
	for _, q := range []string{
		`drop index events_clone_idx`,
		`alter table sources drop column environment`,
		`delete from schema_migrations where version=8`,
	} {
		if _, err := c.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := c.Exec(ctx, `insert into sources (realm_id, repo_key, clone_id, developer, workflow_name, workflow_version, first_seen, last_seen)
		values (1,'h/x','c1','ann','w',1,now(),now())`); err != nil {
		t.Fatal(err)
	}
	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	var nonNull int
	var idx bool
	if err := c.QueryRow(ctx, `select (select count(*) from sources where environment is not null),
		exists (select 1 from pg_indexes where indexname='events_clone_idx')`).Scan(&nonNull, &idx); err != nil {
		t.Fatal(err)
	}
	if nonNull != 0 || !idx {
		t.Fatalf("non-null %d, index %v", nonNull, idx)
	}
}
