package postgres_test

import (
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/AindriuB/rig-hq/internal/store/postgres"
	"github.com/AindriuB/rig-hq/internal/store/postgres/pgtest"
	"github.com/jackc/pgx/v5"
)

// regSetup returns a migrated store with teams a (member ann) and b, and a
// counter over repo_registrations rows matching a where clause.
func regSetup(t *testing.T) (*postgres.Store, func(where string) int) {
	t.Helper()
	s, _, count := regSetupDSN(t)
	return s, count
}

func regSetupDSN(t *testing.T) (*postgres.Store, string, func(where string) int) {
	t.Helper()
	dsn := pgtest.DSN(t)
	s := pgtest.Open(t, dsn)
	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	c, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close(ctx) })
	count := func(where string) int {
		var n int
		if err := c.QueryRow(ctx, `select count(*) from repo_registrations where `+where).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	for _, tm := range []string{"a", "b"} {
		if err := s.CreateTeam(ctx, 1, tm); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.AddMember(ctx, 1, "a", "ann"); err != nil {
		t.Fatal(err)
	}
	return s, dsn, count
}

func regTeams(t *testing.T, s *postgres.Store, team string) []string {
	t.Helper()
	ts, err := s.ListTeams(ctx, 1, []string{team})
	if err != nil || len(ts) != 1 {
		t.Fatalf("%v %v", ts, err)
	}
	return ts[0].Repos
}

func TestRepoRegistrationMemberMaps(t *testing.T) {
	s, count := regSetup(t)
	r, err := s.RegisterRepo(ctx, 1, postgres.RegisterInput{Team: "a", RepoKey: "h/x", Subject: "ann"})
	if err != nil || r.Outcome != postgres.OutcomeMapped || r.Status != "mapped" || r.DecidedBy == nil || *r.DecidedBy != "ann" {
		t.Fatalf("%+v %v", r, err)
	}
	orgEq(t, "repos", regTeams(t, s, "a"), []string{"h/x"})
	again, err := s.RegisterRepo(ctx, 1, postgres.RegisterInput{Team: "a", RepoKey: "h/x", Subject: "ann"})
	if err != nil || again.Outcome != postgres.OutcomeAlreadyMapped {
		t.Fatalf("%+v %v", again, err)
	}
	if n := count("true"); n != 1 {
		t.Fatalf("rows %d", n)
	}
}

// A concurrent mapper that commits between the pre-check and the insert makes
// the member call already_mapped with no audit row. The commit waits until the
// call is blocked on the mapper's row.
func TestRepoRegistrationMemberRaceAlreadyMapped(t *testing.T) {
	s, dsn, count := regSetupDSN(t)
	c, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(ctx)
	tx, err := c.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `insert into team_repos (realm_id, team, repo_key) values (1,'a','h/x')`); err != nil {
		t.Fatal(err)
	}
	type res struct {
		r   postgres.Registration
		err error
	}
	done := make(chan res, 1)
	go func() {
		r, err := s.RegisterRepo(ctx, 1, postgres.RegisterInput{Team: "a", RepoKey: "h/x", Subject: "ann"})
		done <- res{r, err}
	}()
	waitBlocked(t, dsn, "team_repos") // the call is waiting on our uncommitted row
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	got := <-done
	if got.err != nil || got.r.Outcome != postgres.OutcomeAlreadyMapped {
		t.Fatalf("%+v %v", got.r, got.err)
	}
	if n := count("true"); n != 0 {
		t.Fatalf("rows %d", n)
	}
}

func TestRepoRegistrationNonMemberPending(t *testing.T) {
	s, count := regSetup(t)
	r, err := s.RegisterRepo(ctx, 1, postgres.RegisterInput{Team: "a", RepoKey: "h/x", Subject: "bob"})
	if err != nil || r.Outcome != postgres.OutcomePending || r.Status != "pending" {
		t.Fatalf("%+v %v", r, err)
	}
	if got := regTeams(t, s, "a"); len(got) != 0 {
		t.Fatalf("mapped: %v", got)
	}
	r2, err := s.RegisterRepo(ctx, 1, postgres.RegisterInput{Team: "a", RepoKey: "h/x", Subject: "cat"})
	if err != nil || r2.ID != r.ID || r2.Outcome != postgres.OutcomePending {
		t.Fatalf("%+v %v", r2, err)
	}
	if n := count("true"); n != 1 {
		t.Fatalf("rows %d", n)
	}
}

func TestRepoRegistrationNonMemberOfMappedRepoPending(t *testing.T) {
	s, _ := regSetup(t)
	if _, err := s.RegisterRepo(ctx, 1, postgres.RegisterInput{Team: "a", RepoKey: "h/x", Subject: "ann"}); err != nil {
		t.Fatal(err)
	}
	r, err := s.RegisterRepo(ctx, 1, postgres.RegisterInput{Team: "a", RepoKey: "h/x", Subject: "bob"})
	if err != nil || r.Outcome != postgres.OutcomePending {
		t.Fatalf("%+v %v", r, err)
	}
}

func TestRepoRegistrationUnknownTeam(t *testing.T) {
	s, count := regSetup(t)
	if _, err := s.RegisterRepo(ctx, 1, postgres.RegisterInput{Team: "zz", RepoKey: "h/x", Subject: "ann"}); !errors.Is(err, postgres.ErrNotFound) {
		t.Fatalf("got %v", err)
	}
	if n := count("true"); n != 0 {
		t.Fatalf("rows %d", n)
	}
}

func TestRepoRegistrationApprove(t *testing.T) {
	s, _ := regSetup(t)
	if _, err := s.ApproveRegistration(ctx, 1, "a", "h/x", "root"); !errors.Is(err, postgres.ErrNotFound) {
		t.Fatalf("no pending: %v", err)
	}
	if got := regTeams(t, s, "a"); len(got) != 0 {
		t.Fatalf("mapped: %v", got)
	}
	if _, err := s.RegisterRepo(ctx, 1, postgres.RegisterInput{Team: "a", RepoKey: "h/x", Subject: "bob"}); err != nil {
		t.Fatal(err)
	}
	r, err := s.ApproveRegistration(ctx, 1, "a", "h/x", "root")
	if err != nil || r.Status != "approved" || r.DecidedBy == nil || *r.DecidedBy != "root" || r.DecidedAt == nil {
		t.Fatalf("%+v %v", r, err)
	}
	orgEq(t, "repos", regTeams(t, s, "a"), []string{"h/x"})
}

func TestRepoRegistrationMemberResolvesPending(t *testing.T) {
	s, count := regSetup(t)
	if _, err := s.RegisterRepo(ctx, 1, postgres.RegisterInput{Team: "a", RepoKey: "h/x", Subject: "bob"}); err != nil {
		t.Fatal(err)
	}
	r, err := s.RegisterRepo(ctx, 1, postgres.RegisterInput{Team: "a", RepoKey: "h/x", Subject: "ann"})
	if err != nil || r.Status != "mapped" {
		t.Fatalf("%+v %v", r, err)
	}
	if n := count("status='pending'"); n != 0 {
		t.Fatalf("rows %d", n)
	}
}

func TestRepoRegistrationVisibility(t *testing.T) {
	s, _ := regSetup(t)
	vis := func(repo, subj string, teams []string) postgres.Visibility {
		t.Helper()
		v, err := s.RepoVisibility(ctx, 1, repo, subj, teams)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	if v := vis("h/none", "ann", nil); v.State != postgres.VisNotRegistered {
		t.Fatalf("%+v", v)
	}
	if _, err := s.RegisterRepo(ctx, 1, postgres.RegisterInput{Team: "a", RepoKey: "h/x", Subject: "ann"}); err != nil {
		t.Fatal(err)
	}
	if v := vis("h/x", "ann", []string{"a"}); v.State != postgres.VisRegisteredEmpty || !reflect.DeepEqual(v.Teams, []string{"a"}) {
		t.Fatalf("%+v", v)
	}
	if _, _, err := s.AppendEvents(ctx, 1, []postgres.EventRecord{feedRec("h/x", "01A", "note")}); err != nil {
		t.Fatal(err)
	}
	if v := vis("h/x", "ann", []string{"a"}); v.State != postgres.VisVisible {
		t.Fatalf("%+v", v)
	}
	// Mapped only to team a: a caller scoped to b sees nothing, and no team leaks.
	if v := vis("h/x", "bob", []string{"b"}); v.State != postgres.VisNotRegistered || len(v.Teams) != 0 {
		t.Fatalf("leak: %+v", v)
	}
	// Pending: visible to the team in scope and to the requester only.
	if _, err := s.RegisterRepo(ctx, 1, postgres.RegisterInput{Team: "b", RepoKey: "h/y", Subject: "cat"}); err != nil {
		t.Fatal(err)
	}
	if v := vis("h/y", "dan", []string{"b"}); v.State != postgres.VisPending || v.PendingTeam != "b" {
		t.Fatalf("%+v", v)
	}
	if v := vis("h/y", "cat", []string{"a"}); v.State != postgres.VisPending {
		t.Fatalf("requester: %+v", v)
	}
	if v := vis("h/y", "dan", []string{"a"}); v.State != postgres.VisNotRegistered {
		t.Fatalf("other: %+v", v)
	}
}

func TestRepoRegistrationPendingAndReject(t *testing.T) {
	s, _ := regSetup(t)
	if _, err := s.RejectRegistration(ctx, 1, "a", "h/x", "root"); !errors.Is(err, postgres.ErrNotFound) {
		t.Fatalf("no pending: %v", err)
	}
	for _, k := range []string{"h/x", "h/y"} {
		if _, err := s.RegisterRepo(ctx, 1, postgres.RegisterInput{Team: "a", RepoKey: k, Subject: "bob"}); err != nil {
			t.Fatal(err)
		}
	}
	p, err := s.PendingRegistrations(ctx, 1)
	if err != nil || len(p) != 2 || p[0].RepoKey != "h/x" || p[1].RepoKey != "h/y" {
		t.Fatalf("%+v %v", p, err)
	}
	r, err := s.RejectRegistration(ctx, 1, "a", "h/x", "root")
	if err != nil || r.Status != "rejected" || r.DecidedBy == nil || *r.DecidedBy != "root" || r.DecidedAt == nil {
		t.Fatalf("%+v %v", r, err)
	}
	if got := regTeams(t, s, "a"); len(got) != 0 {
		t.Fatalf("mapped: %v", got)
	}
	if p, _ := s.PendingRegistrations(ctx, 1); len(p) != 1 || p[0].RepoKey != "h/y" {
		t.Fatalf("%+v", p)
	}
	if v, err := s.RepoVisibility(ctx, 1, "h/x", "ann", nil); err != nil || v.State != postgres.VisNotRegistered {
		t.Fatalf("%+v %v", v, err)
	}
}

// waitBlocked polls until a backend whose query mentions frag waits on a lock.
func waitBlocked(t *testing.T, dsn, frag string) {
	t.Helper()
	c, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(ctx)
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		var n int
		if err := c.QueryRow(ctx, `select count(*) from pg_stat_activity
			where datname=current_database() and wait_event_type='Lock'
			and query like '%'||$1||'%' and pid<>pg_backend_pid()`, frag).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n > 0 {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("no backend blocked on %q", frag)
}

// raceGate installs a statement-level AFTER INSERT trigger on table that waits
// for an advisory lock the test holds, and returns the lock's release. The
// trigger also fires when "on conflict do nothing" inserts no row, which parks
// the call between its insert and its read.
func raceGate(t *testing.T, dsn, table string) (release func()) {
	t.Helper()
	c, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close(ctx) })
	for _, q := range []string{
		`create function race_gate() returns trigger language plpgsql as
			$$ begin perform pg_advisory_xact_lock(105); return null; end $$`,
		`create trigger race_gate after insert on ` + table + ` for each statement execute function race_gate()`,
		`select pg_advisory_lock(105)`,
	} {
		if _, err := c.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	return func() {
		if _, err := c.Exec(ctx, `select pg_advisory_unlock(105)`); err != nil {
			t.Fatal(err)
		}
	}
}

// A pending row decided between a non-member's insert and read still yields a
// pending registration with an ID.
func TestRepoRegistrationNonMemberRaceDecided(t *testing.T) {
	s, dsn, _ := regSetupDSN(t)
	if _, err := s.RegisterRepo(ctx, 1, postgres.RegisterInput{Team: "a", RepoKey: "h/x", Subject: "bob"}); err != nil {
		t.Fatal(err)
	}
	release := raceGate(t, dsn, "repo_registrations")
	type res struct {
		r   postgres.Registration
		err error
	}
	done := make(chan res, 1)
	go func() {
		r, err := s.RegisterRepo(ctx, 1, postgres.RegisterInput{Team: "a", RepoKey: "h/x", Subject: "cat"})
		done <- res{r, err}
	}()
	waitBlocked(t, dsn, "repo_registrations")
	if _, err := s.ApproveRegistration(ctx, 1, "a", "h/x", "admin"); err != nil {
		t.Fatal(err)
	}
	release()
	got := <-done
	if got.err != nil || got.r.Outcome != postgres.OutcomePending || got.r.ID == 0 {
		t.Fatalf("%+v %v", got.r, got.err)
	}
}

func regMapped(t *testing.T, s *postgres.Store, repo string) []string {
	t.Helper()
	var out []string
	for _, tm := range []string{"a", "b", "x"} {
		ts, err := s.ListTeams(ctx, 1, []string{tm})
		if err != nil {
			t.Fatal(err)
		}
		for _, row := range ts {
			for _, r := range row.Repos {
				if r == repo {
					out = append(out, tm)
				}
			}
		}
	}
	return out
}

// regMappedToX returns a store where h/x is mapped to team x only.
func regMappedToX(t *testing.T) *postgres.Store {
	t.Helper()
	s, _ := regSetup(t)
	if err := s.CreateTeam(ctx, 1, "x"); err != nil {
		t.Fatal(err)
	}
	if err := s.AddMember(ctx, 1, "x", "xan"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RegisterRepo(ctx, 1, postgres.RegisterInput{Team: "x", RepoKey: "h/x", Subject: "xan"}); err != nil {
		t.Fatal(err)
	}
	// ann is in a only; xan is in both a and x.
	if err := s.AddMember(ctx, 1, "a", "xan"); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestRepoRegistrationCrossTeamPending(t *testing.T) {
	s := regMappedToX(t)
	r, err := s.RegisterRepo(ctx, 1, postgres.RegisterInput{Team: "a", RepoKey: "h/x", Subject: "ann"})
	if err != nil || r.Outcome != postgres.OutcomePending {
		t.Fatalf("%+v %v", r, err)
	}
	if got := regMapped(t, s, "h/x"); !reflect.DeepEqual(got, []string{"x"}) {
		t.Fatalf("mapped to %v", got)
	}
}

func TestRepoRegistrationMemberOfBothPending(t *testing.T) {
	s := regMappedToX(t)
	r, err := s.RegisterRepo(ctx, 1, postgres.RegisterInput{Team: "a", RepoKey: "h/x", Subject: "xan"})
	if err != nil || r.Outcome != postgres.OutcomePending {
		t.Fatalf("%+v %v", r, err)
	}
	if got := regMapped(t, s, "h/x"); !reflect.DeepEqual(got, []string{"x"}) {
		t.Fatalf("mapped to %v", got)
	}
}

func TestRepoRegistrationConcurrentUnmapped(t *testing.T) {
	s, _ := regSetup(t)
	if err := s.AddMember(ctx, 1, "b", "bea"); err != nil {
		t.Fatal(err)
	}
	type res struct {
		r   postgres.Registration
		err error
	}
	ch := make(chan res, 2)
	for _, in := range []postgres.RegisterInput{
		{Team: "a", RepoKey: "h/y", Subject: "ann"},
		{Team: "b", RepoKey: "h/y", Subject: "bea"},
	} {
		go func() {
			r, err := s.RegisterRepo(ctx, 1, in)
			ch <- res{r, err}
		}()
	}
	mapped, pending := 0, 0
	for range 2 {
		g := <-ch
		if g.err != nil {
			t.Fatal(g.err)
		}
		switch g.r.Outcome {
		case postgres.OutcomeMapped:
			mapped++
		case postgres.OutcomePending:
			pending++
		}
	}
	if mapped != 1 || pending != 1 {
		t.Fatalf("mapped %d pending %d", mapped, pending)
	}
	if got := regMapped(t, s, "h/y"); len(got) != 1 {
		t.Fatalf("mapped to %v", got)
	}
}

func TestCanWriteRepo(t *testing.T) {
	s, _ := regSetup(t)
	can := func(sub, repo string, want bool) {
		t.Helper()
		got, err := s.CanWriteRepo(ctx, 1, sub, repo)
		if err != nil || got != want {
			t.Fatalf("%s %s: %v %v, want %v", sub, repo, got, err, want)
		}
	}
	if _, err := s.RegisterRepo(ctx, 1, postgres.RegisterInput{Team: "a", RepoKey: "h/m", Subject: "ann"}); err != nil {
		t.Fatal(err)
	}
	can("ann", "h/m", true)
	// A pending registration does not help once the repo is mapped elsewhere.
	if _, err := s.RegisterRepo(ctx, 1, postgres.RegisterInput{Team: "b", RepoKey: "h/m", Subject: "bob"}); err != nil {
		t.Fatal(err)
	}
	can("bob", "h/m", false)
	can("ann", "h/none", false)
	if _, err := s.RegisterRepo(ctx, 1, postgres.RegisterInput{Team: "b", RepoKey: "h/p", Subject: "bob"}); err != nil {
		t.Fatal(err)
	}
	can("bob", "h/p", true)
	can("cat", "h/p", false)
}
