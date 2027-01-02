package postgres_test

import (
	"reflect"
	"testing"
	"time"

	"github.com/AindriuB/rig-eventlog"
	"github.com/AindriuB/rig-hq/internal/store/postgres"
	"github.com/AindriuB/rig-hq/internal/store/postgres/pgtest"
)

func orgQueryTask(t *testing.T, s *postgres.Store, repo, id, state string, devs ...string) {
	t.Helper()
	fold := func([]eventlog.Event, []string) (postgres.TaskRow, bool, error) {
		now := time.Date(2026, 11, 28, 0, 0, 0, 0, time.UTC)
		return postgres.TaskRow{State: state, Developers: devs, Created: now, Updated: now}, true, nil
	}
	if err := s.RefreshTask(ctx, 1, repo, id, fold); err != nil {
		t.Fatal(err)
	}
}

func TestOrgQuerySummaryTasks(t *testing.T) {
	s := pgtest.New(t)
	for _, n := range []string{"a", "b"} {
		if err := s.CreateTeam(ctx, 1, n); err != nil {
			t.Fatal(err)
		}
	}
	_ = s.MapRepo(ctx, 1, "a", "ra")
	_ = s.MapRepo(ctx, 1, "b", "rb")
	orgQueryTask(t, s, "ra", "T1", "doing", "x")
	orgQueryTask(t, s, "rb", "T2", "doing", "y")
	orgQueryTask(t, s, "rc", "T3", "doing", "z")
	count := func(teams []string, team string) int {
		rows, err := s.SummaryTasks(ctx, 1, teams, team)
		if err != nil {
			t.Fatal(err)
		}
		return len(rows)
	}
	if n := count(nil, ""); n != 3 {
		t.Errorf("all: %d", n)
	}
	if n := count([]string{"a"}, ""); n != 1 {
		t.Errorf("a: %d", n)
	}
	if n := count([]string{}, ""); n != 0 {
		t.Errorf("none: %d", n)
	}
	if n := count(nil, "b"); n != 1 {
		t.Errorf("team b: %d", n)
	}
	if n := count([]string{"a"}, "b"); n != 0 {
		t.Errorf("hidden team b: %d", n)
	}
}

func TestOrgQueryTeamExists(t *testing.T) {
	s := pgtest.New(t)
	_ = s.CreateTeam(ctx, 1, "a")
	if ok, err := s.TeamExists(ctx, 1, "a"); err != nil || !ok {
		t.Fatalf("a: %v %v", ok, err)
	}
	if ok, err := s.TeamExists(ctx, 1, "zz"); err != nil || ok {
		t.Fatalf("zz: %v %v", ok, err)
	}
}

func TestOrgQueryListDevelopersRepos(t *testing.T) {
	s := pgtest.New(t)
	_ = s.CreateTeam(ctx, 1, "a")
	_ = s.CreateTeam(ctx, 1, "b")
	_ = s.AddMember(ctx, 1, "a", "ann")
	_ = s.AddMember(ctx, 1, "b", "ann")
	_ = s.AddMember(ctx, 1, "b", "bob")
	_ = s.MapRepo(ctx, 1, "a", "ra")
	_ = s.MapRepo(ctx, 1, "b", "ra")
	at := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	if err := s.TouchSource(ctx, 1, postgres.Source{RepoKey: "free", CloneID: "c", Developer: "solo"}, at); err != nil {
		t.Fatal(err)
	}
	all, err := s.ListDevelopers(ctx, 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	var subs []string
	for _, d := range all {
		subs = append(subs, d.Subject)
	}
	if !reflect.DeepEqual(subs, []string{"ann", "bob", "solo"}) || all[0].FirstSeen != nil || all[2].FirstSeen == nil {
		t.Fatalf("all developers %+v", all)
	}
	a, _ := s.ListDevelopers(ctx, 1, []string{"a"})
	if len(a) != 1 || a[0].Subject != "ann" || !reflect.DeepEqual(a[0].Teams, []string{"a"}) {
		t.Fatalf("a developers %+v", a)
	}
	rs, err := s.ListRepos(ctx, 1, nil)
	if err != nil || len(rs) != 2 || rs[0].Key != "free" || len(rs[0].Teams) != 0 || !reflect.DeepEqual(rs[1].Teams, []string{"a", "b"}) {
		t.Fatalf("repos %+v %v", rs, err)
	}
	if rs, _ := s.ListRepos(ctx, 1, []string{}); len(rs) != 0 {
		t.Fatalf("empty scope %+v", rs)
	}
}

func TestOrgQueryListDevelopersLastEventAt(t *testing.T) {
	s := pgtest.New(t)
	_ = s.CreateTeam(ctx, 1, "a")
	_ = s.AddMember(ctx, 1, "a", "ann")
	_ = s.AddMember(ctx, 1, "a", "new")
	at := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	ev := at.Add(-72 * time.Hour)
	if err := s.TouchSource(ctx, 1, postgres.Source{RepoKey: "r", CloneID: "c", Developer: "ann", LastEventAt: &ev}, at); err != nil {
		t.Fatal(err)
	}
	ds, err := s.ListDevelopers(ctx, 1, nil)
	if err != nil || len(ds) != 2 {
		t.Fatalf("%+v %v", ds, err)
	}
	if ds[0].LastEventAt == nil || !ds[0].LastEventAt.Equal(ev) || !ds[0].LastSeen.Equal(at) {
		t.Fatalf("ann %+v", ds[0])
	}
	if ds[1].LastEventAt != nil || ds[1].LastSeen != nil {
		t.Fatalf("never seen %+v", ds[1])
	}
}
