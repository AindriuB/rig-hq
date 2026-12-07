package admin

import (
	"context"
	"errors"
	"fmt"

	"github.com/AindriuB/rig-hq/internal/auth"
	"github.com/AindriuB/rig-hq/internal/repokey"
	"github.com/AindriuB/rig-hq/internal/store/postgres"
)

// ApproverActor is recorded as the decider of CLI approvals; the CLI has no
// authenticated identity.
const ApproverActor = "admin-cli"

// RegistrationStore is the part of the Postgres store that approval needs.
type RegistrationStore interface {
	ApproveRegistration(ctx context.Context, realm int64, team, repoKey, actor string) (postgres.Registration, error)
}

// ValidApproval checks the team name and repo key of an approval.
func ValidApproval(team, key string) error {
	if err := ValidTeamName(team); err != nil {
		return err
	}
	return repokey.Valid(key)
}

// ApproveRegistration maps the repo of team's pending registration of key.
func ApproveRegistration(ctx context.Context, s RegistrationStore, team, key string) error {
	if err := ValidApproval(team, key); err != nil {
		return err
	}
	_, err := s.ApproveRegistration(ctx, auth.DefaultRealmID, team, key, ApproverActor)
	if errors.Is(err, postgres.ErrNotFound) {
		return fmt.Errorf("no pending registration of repo %q for team %s", key, team)
	}
	return err
}
