package postgres

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/AindriuB/rig-eventlog"
	"github.com/jackc/pgx/v5"
)

// EventRecord is one event with the place it belongs. Raw is the event as
// received; when nil, the store writes json.Marshal(Event).
type EventRecord struct {
	RepoKey, TaskID, CloneID, Developer string
	Event                               eventlog.Event
	Raw                                 json.RawMessage
}

// queryData returns the payload for the jsonb column, or nil when jsonb cannot
// hold it (a NUL escape) or it is not JSON.
func queryData(d json.RawMessage) any {
	if len(d) == 0 || !json.Valid(d) || bytes.Contains(bytes.ToLower(d), []byte(`\u0000`)) {
		return nil
	}
	return []byte(d)
}

// AppendEvents writes recs in one transaction, skipping events whose id is
// already stored in the realm. A repeat inside the batch counts as a duplicate.
// An empty Event.ID fails the batch and writes nothing.
func (s *Store) AppendEvents(ctx context.Context, realmID int64, recs []EventRecord) (accepted, duplicates int, err error) {
	for i, r := range recs {
		if r.Event.ID == "" {
			return 0, 0, fmt.Errorf("append events: record %d has an empty event id", i)
		}
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, 0, fmt.Errorf("append events: %w", err)
	}
	defer tx.Rollback(ctx)
	for _, r := range recs {
		raw := []byte(r.Raw)
		if raw == nil {
			if raw, err = json.Marshal(r.Event); err != nil {
				return 0, 0, fmt.Errorf("append events: marshal %s: %w", r.Event.ID, err)
			}
		}
		tag, err := tx.Exec(ctx, `insert into events
			(realm_id, id, repo_key, task_id, clone_id, developer, seq, v, kind, actor, time, data, raw)
			values ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13)
			on conflict (realm_id, id) do nothing`,
			realmID, r.Event.ID, r.RepoKey, r.TaskID, r.CloneID, r.Developer,
			r.Event.Seq, r.Event.V, r.Event.Kind, r.Event.Actor, r.Event.Time,
			queryData(r.Event.Data), raw)
		if err != nil {
			return 0, 0, fmt.Errorf("append events: %s: %w", r.Event.ID, err)
		}
		if tag.RowsAffected() == 1 {
			accepted++
		} else {
			duplicates++
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, 0, fmt.Errorf("append events: %w", err)
	}
	return accepted, duplicates, nil
}

// TaskEvents returns a task's events in (seq, id) order, decoded from raw.
// taskID is "" for the repo notes log.
func (s *Store) TaskEvents(ctx context.Context, realmID int64, repoKey, taskID string) ([]eventlog.Event, error) {
	rows, err := s.pool.Query(ctx, `select raw from events
		where realm_id=$1 and repo_key=$2 and task_id=$3 order by seq, id`, realmID, repoKey, taskID)
	if err != nil {
		return nil, fmt.Errorf("task events: %w", err)
	}
	defer rows.Close()
	var out []eventlog.Event
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return nil, fmt.Errorf("task events: %w", err)
		}
		var ev eventlog.Event
		if err := json.Unmarshal(raw, &ev); err != nil {
			return nil, fmt.Errorf("task events: decode: %w", err)
		}
		out = append(out, ev)
	}
	if err := rows.Err(); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("task events: %w", err)
	}
	return out, nil
}
