package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/AindriuB/rig-eventlog"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// EventRecord is one event with the place it belongs. Raw is the event as
// received; when nil, the store writes json.Marshal(Event).
type EventRecord struct {
	RepoKey, TaskID, CloneID, Developer string
	Event                               eventlog.Event
	Raw                                 json.RawMessage
}

// ErrInvalidEvent is matched by *InvalidEventsError.
var ErrInvalidEvent = errors.New("postgres: invalid event")

// InvalidEvent names one rejected record: its position in the batch and id.
type InvalidEvent struct {
	Index  int
	ID     string
	Reason string
}

// InvalidEventsError lists every invalid record of a rejected batch.
type InvalidEventsError struct{ Events []InvalidEvent }

func (e *InvalidEventsError) Error() string {
	parts := make([]string, len(e.Events))
	for i, ev := range e.Events {
		parts[i] = fmt.Sprintf("record %d (id %q): %s", ev.Index, ev.ID, ev.Reason)
	}
	return "append events: invalid events: " + strings.Join(parts, "; ")
}

func (e *InvalidEventsError) Unwrap() error { return ErrInvalidEvent }

// validate checks every record before any SQL runs.
func validate(recs []EventRecord) error {
	var bad []InvalidEvent
	for i, r := range recs {
		reason := ""
		switch {
		case r.Event.ID == "":
			reason = "empty event id"
		case r.Raw != nil:
			var got eventlog.Event
			if len(r.Raw) == 0 {
				reason = "empty raw"
			} else if err := json.Unmarshal(r.Raw, &got); err != nil {
				reason = "raw does not decode: " + err.Error()
			} else if got.ID != r.Event.ID {
				reason = fmt.Sprintf("raw id %q differs from event id", got.ID)
			}
		}
		if reason != "" {
			bad = append(bad, InvalidEvent{Index: i, ID: r.Event.ID, Reason: reason})
		}
	}
	if len(bad) > 0 {
		return &InvalidEventsError{Events: bad}
	}
	return nil
}

// jsonbRefusal reports whether err is one of Postgres's jsonb input refusals.
func jsonbRefusal(err error) bool {
	var pe *pgconn.PgError
	if !errors.As(err, &pe) {
		return false
	}
	switch pe.Code {
	case "22P02", "22003", "22P05", "22021", "54000", "54001":
		return true
	}
	return false
}

const insertEvent = `insert into events
	(realm_id, id, repo_key, task_id, clone_id, developer, seq, v, kind, actor, time, data, raw)
	values ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12::text::jsonb,$13)
	on conflict (realm_id, id) do nothing`

// insertOne inserts r under its own savepoint. When Postgres refuses data as
// jsonb, it retries once with data NULL.
func insertOne(ctx context.Context, tx pgx.Tx, realmID int64, r EventRecord, raw []byte) (int64, error) {
	var data any
	if len(r.Event.Data) > 0 {
		data = string(r.Event.Data)
	}
	run := func(data any) (int64, error) {
		sp, err := tx.Begin(ctx)
		if err != nil {
			return 0, err
		}
		tag, err := sp.Exec(ctx, insertEvent,
			realmID, r.Event.ID, r.RepoKey, r.TaskID, r.CloneID, r.Developer,
			r.Event.Seq, r.Event.V, r.Event.Kind, r.Event.Actor, r.Event.Time, data, raw)
		if err != nil {
			sp.Rollback(ctx)
			return 0, err
		}
		return tag.RowsAffected(), sp.Commit(ctx)
	}
	n, err := run(data)
	if err != nil && data != nil && jsonbRefusal(err) {
		n, err = run(nil)
	}
	return n, err
}

// AppendEvents writes recs in one transaction, skipping events whose id is
// already stored in the realm. A repeat inside the batch counts as a duplicate.
// An invalid record rejects the whole batch with *InvalidEventsError and writes
// nothing. A payload Postgres refuses as jsonb is stored with data NULL.
func (s *Store) AppendEvents(ctx context.Context, realmID int64, recs []EventRecord) (accepted, duplicates int, err error) {
	if err := validate(recs); err != nil {
		return 0, 0, err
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
		n, err := insertOne(ctx, tx, realmID, r, raw)
		if err != nil {
			return 0, 0, fmt.Errorf("append events: %s: %w", r.Event.ID, err)
		}
		if n == 1 {
			accepted++
		} else {
			duplicates++
		}
	}
	if accepted > 0 {
		// Delivered only on commit; a wake-up with no payload.
		if _, err := tx.Exec(ctx, `select pg_notify('righq_events', '')`); err != nil {
			return 0, 0, fmt.Errorf("append events: notify: %w", err)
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
