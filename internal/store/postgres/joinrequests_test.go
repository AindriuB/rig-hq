package postgres_test

import (
	"errors"
	"testing"

	"github.com/AindriuB/rig-hq/internal/store/postgres"
	"github.com/AindriuB/rig-hq/internal/store/postgres/pgtest"
)

func TestJoinRequestPendingChangesNoMembership(t *testing.T) {
	s := pgtest.New(t)
	if _, err := s.RequestJoin(ctx, 1, postgres.JoinInput{Team: "nope", Subject: "bob"}); !errors.Is(err, postgres.ErrNotFound) {
		t.Fatalf("unknown team: %v", err)
	}
	if err := s.CreateTeam(ctx, 1, "a"); err != nil {
		t.Fatal(err)
	}
	if err := s.AddMember(ctx, 1, "a", "ann"); err != nil {
		t.Fatal(err)
	}
	m, err := s.RequestJoin(ctx, 1, postgres.JoinInput{Team: "a", Subject: "ann"})
	if err != nil || m.Outcome != "member" {
		t.Fatalf("member: %+v %v", m, err)
	}
	j1, err := s.RequestJoin(ctx, 1, postgres.JoinInput{Team: "a", Subject: "bob", TokenID: "t1"})
	if err != nil || j1.Outcome != "pending" || j1.ID == 0 {
		t.Fatalf("request: %+v %v", j1, err)
	}
	j2, err := s.RequestJoin(ctx, 1, postgres.JoinInput{Team: "a", Subject: "bob"})
	if err != nil || j2.ID != j1.ID {
		t.Fatalf("repeat: %+v %v", j2, err)
	}
	if got, _ := s.TeamsOf(ctx, 1, "bob"); len(got) != 0 {
		t.Fatalf("pending granted membership: %v", got)
	}
	all, _ := s.PendingJoinRequests(ctx, 1, "")
	if len(all) != 1 {
		t.Fatalf("rows after member+repeat: %+v", all)
	}
}

func TestJoinRequestPendingFilter(t *testing.T) {
	s := pgtest.New(t)
	for _, n := range []string{"a", "b"} {
		if err := s.CreateTeam(ctx, 1, n); err != nil {
			t.Fatal(err)
		}
	}
	for _, r := range [][2]string{{"b", "bob"}, {"a", "bob"}, {"a", "cy"}} {
		if _, err := s.RequestJoin(ctx, 1, postgres.JoinInput{Team: r[0], Subject: r[1]}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.RejectJoinRequest(ctx, 1, "a", "cy", "admin"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ApproveJoinRequest(ctx, 1, "b", "bob", "admin"); err != nil {
		t.Fatal(err)
	}
	bob, _ := s.PendingJoinRequests(ctx, 1, "bob")
	if len(bob) != 1 || bob[0].Team != "a" {
		t.Fatalf("bob: %+v", bob)
	}
	all, _ := s.PendingJoinRequests(ctx, 1, "")
	if len(all) != 1 || all[0].RequestedBy != "bob" {
		t.Fatalf("all: %+v", all)
	}
}

func TestJoinRequestApprove(t *testing.T) {
	s := pgtest.New(t)
	if _, err := s.ApproveJoinRequest(ctx, 1, "a", "bob", "admin"); !errors.Is(err, postgres.ErrNotFound) {
		t.Fatalf("no row: %v", err)
	}
	if err := s.CreateTeam(ctx, 1, "a"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RequestJoin(ctx, 1, postgres.JoinInput{Team: "a", Subject: "bob"}); err != nil {
		t.Fatal(err)
	}
	j, err := s.ApproveJoinRequest(ctx, 1, "a", "bob", "admin")
	if err != nil || j.Status != "approved" || j.DecidedBy != "admin" || j.DecidedAt == nil {
		t.Fatalf("approve: %+v %v", j, err)
	}
	if got, _ := s.TeamsOf(ctx, 1, "bob"); len(got) != 1 || got[0] != "a" {
		t.Fatalf("teams: %v", got)
	}
	if _, err := s.ApproveJoinRequest(ctx, 1, "a", "bob", "admin"); !errors.Is(err, postgres.ErrNotFound) {
		t.Fatalf("decided twice: %v", err)
	}
}

func TestJoinRequestApproveDeletedTeam(t *testing.T) {
	s := pgtest.New(t)
	if err := s.CreateTeam(ctx, 1, "a"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RequestJoin(ctx, 1, postgres.JoinInput{Team: "a", Subject: "bob"}); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteTeam(ctx, 1, "a"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ApproveJoinRequest(ctx, 1, "a", "bob", "admin"); !errors.Is(err, postgres.ErrNotFound) {
		t.Fatalf("deleted team: %v", err)
	}
	// Nothing changed: the request is still pending.
	if p, _ := s.PendingJoinRequests(ctx, 1, "bob"); len(p) != 1 {
		t.Fatalf("approve not rolled back: %+v", p)
	}
}

func TestJoinRequestReject(t *testing.T) {
	s := pgtest.New(t)
	if err := s.CreateTeam(ctx, 1, "a"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RejectJoinRequest(ctx, 1, "a", "bob", "admin"); !errors.Is(err, postgres.ErrNotFound) {
		t.Fatalf("no row: %v", err)
	}
	if _, err := s.RequestJoin(ctx, 1, postgres.JoinInput{Team: "a", Subject: "bob"}); err != nil {
		t.Fatal(err)
	}
	j, err := s.RejectJoinRequest(ctx, 1, "a", "bob", "admin")
	if err != nil || j.Status != "rejected" || j.DecidedBy != "admin" || j.DecidedAt == nil {
		t.Fatalf("reject: %+v %v", j, err)
	}
	if got, _ := s.TeamsOf(ctx, 1, "bob"); len(got) != 0 {
		t.Fatalf("teams: %v", got)
	}
}

func TestJoinRequestAfterReject(t *testing.T) {
	s := pgtest.New(t)
	if err := s.CreateTeam(ctx, 1, "a"); err != nil {
		t.Fatal(err)
	}
	j1, _ := s.RequestJoin(ctx, 1, postgres.JoinInput{Team: "a", Subject: "bob"})
	if _, err := s.RejectJoinRequest(ctx, 1, "a", "bob", "admin"); err != nil {
		t.Fatal(err)
	}
	j2, err := s.RequestJoin(ctx, 1, postgres.JoinInput{Team: "a", Subject: "bob"})
	if err != nil || j2.ID == j1.ID || j2.Outcome != "pending" {
		t.Fatalf("re-request: %+v %v", j2, err)
	}
}
