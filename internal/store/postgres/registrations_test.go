package postgres_test

import (
	"errors"
	"reflect"
	"testing"

	"github.com/AindriuB/rig-hq/internal/store/postgres"
	"github.com/AindriuB/rig-hq/internal/store/postgres/pgtest"
	"github.com/jackc/pgx/v5"
)

// regSetup returns a migrated store with teams a (member ann) and b, and a
// counter over repo_registrations rows matching a where clause.
func regSetup(t *testing.T) (*postgres.Store, func(where string) int) {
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
	return s, count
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
