package admin

import (
	"context"
	"strings"
	"testing"

	"github.com/AindriuB/rig-hq/internal/auth"
	"github.com/AindriuB/rig-hq/internal/store/postgres"
	"github.com/AindriuB/rig-hq/internal/store/postgres/pgtest"
)

func TestApproveRegistration(t *testing.T) {
	s := pgtest.New(t)
	ctx := context.Background()
	if err := CreateTeam(ctx, s, "core"); err != nil {
		t.Fatal(err)
	}
	err := ApproveRegistration(ctx, s, "core", "example.com/x")
	if err == nil || !strings.Contains(err.Error(), "core") || !strings.Contains(err.Error(), "example.com/x") {
		t.Fatalf("nothing pending: %v", err)
	}
	if err := ApproveRegistration(ctx, nil, "Bad", "example.com/x"); err == nil {
		t.Error("bad team accepted")
	}
	if err := ApproveRegistration(ctx, nil, "core", "no key"); err == nil {
		t.Error("bad key accepted")
	}
	if _, err := s.RegisterRepo(ctx, auth.DefaultRealmID, postgres.RegisterInput{Team: "core", RepoKey: "example.com/x", Subject: "stranger"}); err != nil {
		t.Fatal(err)
	}
	if err := ApproveRegistration(ctx, s, "core", "example.com/x"); err != nil {
		t.Fatal(err)
	}
	ts, _ := ShowTeam(ctx, s, "core")
	if len(ts.Repos) != 1 {
		t.Fatalf("repos %v", ts.Repos)
	}
}

func TestPendingAndRejectRegistration(t *testing.T) {
	s := pgtest.New(t)
	ctx := context.Background()
	if err := CreateTeam(ctx, s, "core"); err != nil {
		t.Fatal(err)
	}
	err := RejectRegistration(ctx, s, "core", "example.com/x")
	if err == nil || !strings.Contains(err.Error(), "core") || !strings.Contains(err.Error(), "example.com/x") {
		t.Fatalf("nothing pending: %v", err)
	}
	if err := RejectRegistration(ctx, nil, "core", "no key"); err == nil {
		t.Error("bad key accepted")
	}
	if _, err := s.RegisterRepo(ctx, auth.DefaultRealmID, postgres.RegisterInput{Team: "core", RepoKey: "example.com/x", Subject: "stranger"}); err != nil {
		t.Fatal(err)
	}
	p, err := PendingRegistrations(ctx, s)
	if err != nil || len(p) != 1 {
		t.Fatalf("pending %v %v", p, err)
	}
	if err := RejectRegistration(ctx, s, "core", "example.com/x"); err != nil {
		t.Fatal(err)
	}
	if p, _ := PendingRegistrations(ctx, s); len(p) != 0 {
		t.Fatalf("still pending %v", p)
	}
	if ts, _ := ShowTeam(ctx, s, "core"); len(ts.Repos) != 0 {
		t.Fatalf("repos %v", ts.Repos)
	}
}
