package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// Topic is a live topic with the subscriptions relevant to one caller.
type Topic struct {
	Name      string
	CreatedAt time.Time
	Self      bool
	Teams     []string
}

// CreateTopic adds a topic. A live name is ErrExists; a retired name is an
// ErrExists error whose text mentions "retired".
func (s *Store) CreateTopic(ctx context.Context, realm int64, name string) error {
	tag, err := s.pool.Exec(ctx, `insert into topics (realm_id, name) values ($1,$2)
		on conflict do nothing`, realm, name)
	if err != nil {
		return fmt.Errorf("create topic: %w", err)
	}
	if tag.RowsAffected() == 1 {
		return nil
	}
	var retired bool
	err = s.pool.QueryRow(ctx, `select deleted_at is not null from topics
		where realm_id=$1 and name=$2`, realm, name).Scan(&retired)
	if err != nil {
		return fmt.Errorf("create topic: %w", err)
	}
	if retired {
		return fmt.Errorf("topic %q is retired: %w", name, ErrExists)
	}
	return ErrExists
}

// RetireTopic marks a topic retired and removes its subscriptions. Notices are
// kept. It takes only the topic row lock, never the publish lock.
func (s *Store) RetireTopic(ctx context.Context, realm int64, name string) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("retire topic: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	var got string
	err = tx.QueryRow(ctx, `select name from topics
		where realm_id=$1 and name=$2 and deleted_at is null for update`, realm, name).Scan(&got)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrUnknownTopic
	}
	if err != nil {
		return fmt.Errorf("retire topic: %w", err)
	}
	for _, q := range []string{
		`update topics set deleted_at=now() where realm_id=$1 and name=$2`,
		`delete from topic_subscriptions where realm_id=$1 and topic=$2`,
		`delete from team_topics where realm_id=$1 and topic=$2`,
	} {
		if _, err := tx.Exec(ctx, q, realm, name); err != nil {
			return fmt.Errorf("retire topic: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("retire topic: %w", err)
	}
	return nil
}

// ListTopics returns live topics by name. Self is whether subject subscribes;
// Teams holds those of teams that subscribe, sorted.
func (s *Store) ListTopics(ctx context.Context, realm int64, subject string, teams []string) ([]Topic, error) {
	if teams == nil {
		teams = []string{}
	}
	rows, err := s.pool.Query(ctx, `
select p.name, p.created_at,
  exists (select 1 from topic_subscriptions s where s.realm_id=p.realm_id and s.topic=p.name and s.subject=$2),
  coalesce((select array_agg(t.team order by t.team) from team_topics t
    where t.realm_id=p.realm_id and t.topic=p.name and t.team = any($3)), '{}')
from topics p where p.realm_id=$1 and p.deleted_at is null order by p.name`, realm, subject, teams)
	if err != nil {
		return nil, fmt.Errorf("list topics: %w", err)
	}
	defer rows.Close()
	out := []Topic{}
	for rows.Next() {
		var t Topic
		if err := rows.Scan(&t.Name, &t.CreatedAt, &t.Self, &t.Teams); err != nil {
			return nil, fmt.Errorf("list topics: %w", err)
		}
		if t.Teams == nil {
			t.Teams = []string{}
		}
		out = append(out, t)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list topics: %w", err)
	}
	return out, nil
}

func (s *Store) topicLive(ctx context.Context, realm int64, topic string) error {
	var ok bool
	if err := s.pool.QueryRow(ctx, `select exists (select 1 from topics
		where realm_id=$1 and name=$2 and deleted_at is null)`, realm, topic).Scan(&ok); err != nil {
		return fmt.Errorf("topic lookup: %w", err)
	}
	if !ok {
		return ErrUnknownTopic
	}
	return nil
}

// SubscribeSelf subscribes subject to a live topic; repeating it is a no-op.
func (s *Store) SubscribeSelf(ctx context.Context, realm int64, topic, subject string) error {
	// for share makes the insert re-check deleted_at after a concurrent retire commits.
	tag, err := s.pool.Exec(ctx, `insert into topic_subscriptions (realm_id, topic, subject)
		select realm_id, name, $3 from topics
		where realm_id=$1 and name=$2 and deleted_at is null for share
		on conflict do nothing`, realm, topic, subject)
	if err != nil {
		return fmt.Errorf("subscribe self: %w", err)
	}
	if tag.RowsAffected() == 1 {
		return nil
	}
	return s.topicLive(ctx, realm, topic)
}

// UnsubscribeSelf removes subject's subscription to a live topic.
func (s *Store) UnsubscribeSelf(ctx context.Context, realm int64, topic, subject string) error {
	if err := s.topicLive(ctx, realm, topic); err != nil {
		return err
	}
	if _, err := s.pool.Exec(ctx, `delete from topic_subscriptions
		where realm_id=$1 and topic=$2 and subject=$3`, realm, topic, subject); err != nil {
		return fmt.Errorf("unsubscribe self: %w", err)
	}
	return nil
}

func (s *Store) teamExists(ctx context.Context, realm int64, team string) error {
	var ok bool
	if err := s.pool.QueryRow(ctx, `select exists (select 1 from teams
		where realm_id=$1 and name=$2)`, realm, team).Scan(&ok); err != nil {
		return fmt.Errorf("team lookup: %w", err)
	}
	if !ok {
		return ErrNotFound
	}
	return nil
}

// SubscribeTeam subscribes a team to a live topic, recording by on first insert.
func (s *Store) SubscribeTeam(ctx context.Context, realm int64, team, topic, by string) error {
	tag, err := s.pool.Exec(ctx, `insert into team_topics (realm_id, team, topic, subscribed_by)
		select realm_id, $3, name, $4 from topics
		where realm_id=$1 and name=$2 and deleted_at is null for share
		on conflict do nothing`, realm, topic, team, by)
	if orgCode(err) == orgFKViolation {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("subscribe team: %w", err)
	}
	if tag.RowsAffected() == 1 {
		return nil
	}
	return s.topicLive(ctx, realm, topic)
}

// UnsubscribeTeam removes a team's subscription to a live topic.
func (s *Store) UnsubscribeTeam(ctx context.Context, realm int64, team, topic string) error {
	if err := s.topicLive(ctx, realm, topic); err != nil {
		return err
	}
	if err := s.teamExists(ctx, realm, team); err != nil {
		return err
	}
	if _, err := s.pool.Exec(ctx, `delete from team_topics
		where realm_id=$1 and team=$2 and topic=$3`, realm, team, topic); err != nil {
		return fmt.Errorf("unsubscribe team: %w", err)
	}
	return nil
}

// TeamTopics lists the live topics a team subscribes, sorted.
func (s *Store) TeamTopics(ctx context.Context, realm int64, team string) ([]string, error) {
	rows, err := s.pool.Query(ctx, `select t.topic from team_topics t
		join topics p on p.realm_id=t.realm_id and p.name=t.topic
		where t.realm_id=$1 and t.team=$2 and p.deleted_at is null order by t.topic`, realm, team)
	if err != nil {
		return nil, fmt.Errorf("team topics: %w", err)
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, fmt.Errorf("team topics: %w", err)
		}
		out = append(out, n)
	}
	return out, rows.Err()
}
