package admin

import (
	"context"
	"errors"
	"fmt"

	"github.com/AindriuB/rig-hq/internal/auth"
	"github.com/AindriuB/rig-hq/internal/store/postgres"
)

// JoinStore is the part of the Postgres store that join decisions need.
type JoinStore interface {
	PendingJoinRequests(ctx context.Context, realm int64, subject string) ([]postgres.JoinRequest, error)
	ApproveJoinRequest(ctx context.Context, realm int64, team, subject, actor string) (postgres.JoinRequest, error)
	RejectJoinRequest(ctx context.Context, realm int64, team, subject, actor string) (postgres.JoinRequest, error)
}

// ValidJoinDecision checks the team name and subject of a join decision.
func ValidJoinDecision(team, subject string) error {
	if err := ValidTeamName(team); err != nil {
		return err
	}
	return ValidSubject(subject)
}

// PendingJoins lists every pending join request.
func PendingJoins(ctx context.Context, s JoinStore) ([]postgres.JoinRequest, error) {
	return s.PendingJoinRequests(ctx, auth.DefaultRealmID, "")
}

// ApproveJoin makes subject a member of team and settles their pending request.
func ApproveJoin(ctx context.Context, s JoinStore, team, subject string) error {
	if err := ValidJoinDecision(team, subject); err != nil {
		return err
	}
	return decideJoin(ctx, s.ApproveJoinRequest, team, subject)
}

// RejectJoin settles subject's pending request to join team without adding them.
func RejectJoin(ctx context.Context, s JoinStore, team, subject string) error {
	if err := ValidJoinDecision(team, subject); err != nil {
		return err
	}
	return decideJoin(ctx, s.RejectJoinRequest, team, subject)
}

func decideJoin(ctx context.Context, f func(context.Context, int64, string, string, string) (postgres.JoinRequest, error), team, subject string) error {
	_, err := f(ctx, auth.DefaultRealmID, team, subject, ApproverActor)
	if errors.Is(err, postgres.ErrNotFound) {
		return fmt.Errorf("no pending join request by %s for team %s", subject, team)
	}
	return err
}
