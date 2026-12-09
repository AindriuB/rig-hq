package admin

import (
	"context"
	"errors"
	"fmt"
	"unicode"

	"github.com/AindriuB/rig-hq/internal/auth"
	"github.com/AindriuB/rig-hq/internal/repokey"
	"github.com/AindriuB/rig-hq/internal/store/postgres"
	"github.com/AindriuB/rig-hq/internal/teamname"
	"github.com/AindriuB/rig-hq/internal/topicname"
)

// OrgStore is the part of the Postgres store that org management needs.
type OrgStore interface {
	CreateTeam(ctx context.Context, realm int64, name string) error
	DeleteTeam(ctx context.Context, realm int64, name string) error
	AddMember(ctx context.Context, realm int64, team, subject string) error
	RemoveMember(ctx context.Context, realm int64, team, subject string) error
	MapRepo(ctx context.Context, realm int64, team, repoKey string) error
	UnmapRepo(ctx context.Context, realm int64, team, repoKey string) error
	ListTeams(ctx context.Context, realm int64, only []string) ([]postgres.Team, error)
}

// ValidTeamName checks name against ^[a-z0-9][a-z0-9-]{0,62}$.
func ValidTeamName(name string) error { return teamname.Valid(name) }

// ValidTopicName checks name against the topic name rules.
func ValidTopicName(name string) error { return topicname.Valid(name) }

// ValidSubject checks a subject is 1-256 bytes with no control characters.
func ValidSubject(s string) error {
	if s == "" || len(s) > 256 {
		return errors.New("invalid subject: want 1-256 bytes")
	}
	for _, r := range s {
		if unicode.IsControl(r) {
			return errors.New("invalid subject: contains a control character")
		}
	}
	return nil
}

func orgErr(err error, team string) error {
	if errors.Is(err, postgres.ErrExists) {
		return fmt.Errorf("team %s already exists", team)
	}
	return err
}

// CreateTeam creates a team in the default realm.
func CreateTeam(ctx context.Context, s OrgStore, name string) error {
	if err := ValidTeamName(name); err != nil {
		return err
	}
	return orgErr(s.CreateTeam(ctx, auth.DefaultRealmID, name), name)
}

// DeleteTeam deletes a team and its members and mappings.
func DeleteTeam(ctx context.Context, s OrgStore, name string) error {
	if err := s.DeleteTeam(ctx, auth.DefaultRealmID, name); err != nil {
		if errors.Is(err, postgres.ErrNotFound) {
			return fmt.Errorf("unknown team %s", name)
		}
		return err
	}
	return nil
}

// ListTeams returns every team in the default realm.
func ListTeams(ctx context.Context, s OrgStore) ([]postgres.Team, error) {
	return s.ListTeams(ctx, auth.DefaultRealmID, nil)
}

// ShowTeam returns one team.
func ShowTeam(ctx context.Context, s OrgStore, name string) (postgres.Team, error) {
	ts, err := s.ListTeams(ctx, auth.DefaultRealmID, []string{name})
	if err != nil {
		return postgres.Team{}, err
	}
	if len(ts) == 0 {
		return postgres.Team{}, fmt.Errorf("unknown team %s", name)
	}
	return ts[0], nil
}

// orgChange runs op, turning a missing team into a message that names it.
func orgChange(ctx context.Context, s OrgStore, team, what string, op func() error) error {
	err := op()
	if !errors.Is(err, postgres.ErrNotFound) {
		return err
	}
	if _, serr := ShowTeam(ctx, s, team); serr != nil {
		return serr
	}
	if what == "" {
		return err
	}
	return fmt.Errorf("%s: nothing to remove", what)
}

// AddMember adds subject to team.
func AddMember(ctx context.Context, s OrgStore, team, subject string) error {
	if err := ValidSubject(subject); err != nil {
		return err
	}
	return orgChange(ctx, s, team, "", func() error { return s.AddMember(ctx, auth.DefaultRealmID, team, subject) })
}

// RemoveMember removes subject from team.
func RemoveMember(ctx context.Context, s OrgStore, team, subject string) error {
	return orgChange(ctx, s, team, fmt.Sprintf("%q is not a member of team %s", subject, team), func() error { return s.RemoveMember(ctx, auth.DefaultRealmID, team, subject) })
}

// MapRepo maps a repo key to team.
func MapRepo(ctx context.Context, s OrgStore, team, key string) error {
	if err := repokey.Valid(key); err != nil {
		return err
	}
	return orgChange(ctx, s, team, "", func() error { return s.MapRepo(ctx, auth.DefaultRealmID, team, key) })
}

// UnmapRepo removes a repo mapping from team.
func UnmapRepo(ctx context.Context, s OrgStore, team, key string) error {
	if err := repokey.Valid(key); err != nil {
		return err
	}
	return orgChange(ctx, s, team, fmt.Sprintf("repo %q is not mapped to team %s", key, team), func() error { return s.UnmapRepo(ctx, auth.DefaultRealmID, team, key) })
}
