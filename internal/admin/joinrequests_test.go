package admin

import (
	"context"
	"strings"
	"testing"

	"github.com/AindriuB/rig-hq/internal/auth"
	"github.com/AindriuB/rig-hq/internal/store/postgres"
	"github.com/AindriuB/rig-hq/internal/store/postgres/pgtest"
)

func TestApproveJoinAndReject(t *testing.T) {
	s := pgtest.New(t)
	ctx := context.Background()
	if err := CreateTeam(ctx, s, "core"); err != nil {
		t.Fatal(err)
	}
	err := ApproveJoin(ctx, s, "core", "ann")
	if err == nil || !strings.Contains(err.Error(), "core") || !strings.Contains(err.Error(), "ann") {
		t.Fatalf("nothing pending: %v", err)
	}
	if err := RejectJoin(ctx, s, "core", "ann"); err == nil {
		t.Error("reject with nothing pending succeeded")
	}
	if err := ApproveJoin(ctx, nil, "Bad", "ann"); err == nil {
		t.Error("bad team accepted")
	}
	if err := RejectJoin(ctx, nil, "core", ""); err == nil {
		t.Error("bad subject accepted")
	}
	for _, sub := range []string{"ann", "bob"} {
		if _, err := s.RequestJoin(ctx, auth.DefaultRealmID, postgres.JoinInput{Team: "core", Subject: sub}); err != nil {
			t.Fatal(err)
		}
	}
	if err := ApproveJoin(ctx, s, "core", "ann"); err != nil {
		t.Fatal(err)
	}
	if err := RejectJoin(ctx, s, "core", "bob"); err != nil {
		t.Fatal(err)
	}
	ts, _ := ShowTeam(ctx, s, "core")
	if len(ts.Members) != 1 || ts.Members[0] != "ann" {
		t.Fatalf("members %v", ts.Members)
	}
	if p, _ := PendingJoins(ctx, s); len(p) != 0 {
		t.Fatalf("pending %v", p)
	}
}

func TestPendingJoins(t *testing.T) {
	s := pgtest.New(t)
	ctx := context.Background()
	if err := CreateTeam(ctx, s, "core"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RequestJoin(ctx, auth.DefaultRealmID, postgres.JoinInput{Team: "core", Subject: "ann"}); err != nil {
		t.Fatal(err)
	}
	p, err := PendingJoins(ctx, s)
	if err != nil || len(p) != 1 || p[0].RequestedBy != "ann" {
		t.Fatalf("pending %v %v", p, err)
	}
}
