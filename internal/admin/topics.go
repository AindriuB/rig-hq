package admin

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/AindriuB/rig-hq/internal/auth"
	"github.com/AindriuB/rig-hq/internal/store/postgres"
)

// TopicStore is the part of the Postgres store that topic management needs.
type TopicStore interface {
	CreateTopic(ctx context.Context, realm int64, name string) error
	RetireTopic(ctx context.Context, realm int64, name string) error
	ListTopics(ctx context.Context, realm int64, subject string, teams []string) ([]postgres.Topic, error)
	SubscribeTeam(ctx context.Context, realm int64, team, topic, by string) error
	UnsubscribeTeam(ctx context.Context, realm int64, team, topic string) error
	TeamTopics(ctx context.Context, realm int64, team string) ([]string, error)
}

// CreateTopic creates a topic; a live or retired name is refused.
func CreateTopic(ctx context.Context, s TopicStore, name string) error {
	if err := ValidTopicName(name); err != nil {
		return err
	}
	err := s.CreateTopic(ctx, auth.DefaultRealmID, name)
	if errors.Is(err, postgres.ErrExists) {
		if strings.Contains(err.Error(), "retired") {
			return fmt.Errorf("topic %s is retired and cannot be re-created", name)
		}
		return fmt.Errorf("topic %s already exists", name)
	}
	return err
}

// DeleteTopic retires a topic and drops its subscriptions.
func DeleteTopic(ctx context.Context, s TopicStore, name string) error {
	return topicErr(s.RetireTopic(ctx, auth.DefaultRealmID, name), "", name)
}

// ListTopics returns the live topic names, sorted.
func ListTopics(ctx context.Context, s TopicStore) ([]string, error) {
	ts, err := s.ListTopics(ctx, auth.DefaultRealmID, "", nil)
	if err != nil {
		return nil, err
	}
	out := make([]string, len(ts))
	for i, t := range ts {
		out[i] = t.Name
	}
	return out, nil
}

// SubscribeTeam subscribes a team to a topic, recorded as subscribed by admin.
func SubscribeTeam(ctx context.Context, s TopicStore, team, topic string) error {
	return topicErr(s.SubscribeTeam(ctx, auth.DefaultRealmID, team, topic, "admin"), team, topic)
}

// UnsubscribeTeam removes a team's topic subscription.
func UnsubscribeTeam(ctx context.Context, s TopicStore, team, topic string) error {
	return topicErr(s.UnsubscribeTeam(ctx, auth.DefaultRealmID, team, topic), team, topic)
}

// TeamTopics lists the live topics a team subscribes.
func TeamTopics(ctx context.Context, s TopicStore, team string) ([]string, error) {
	return s.TeamTopics(ctx, auth.DefaultRealmID, team)
}

func topicErr(err error, team, topic string) error {
	switch {
	case errors.Is(err, postgres.ErrUnknownTopic):
		return fmt.Errorf("unknown topic %s", topic)
	case errors.Is(err, postgres.ErrNotFound) && team != "":
		return fmt.Errorf("unknown team %s", team)
	}
	return err
}
