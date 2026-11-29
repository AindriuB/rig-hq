package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/AindriuB/rig-eventlog"
	"github.com/jackc/pgx/v5"
)

// TaskRow is one row of the tasks projection: a task log folded to typed
// columns plus the verbatim folded document.
type TaskRow struct {
	RepoKey, TaskID, Short, Slug, Title, State, Previous, WorkflowName, Parent, External string
	WorkflowVersion, PR, OpenFindings, OpenBlocking, Rounds, EventCount                  int
	LastPos                                                                              int64
	Developers                                                                           []string
	Created, Updated, IngestedAt                                                         time.Time
	Doc                                                                                  []byte
}

// FoldFunc folds a task log and its distinct developers to a row. It returns
// false when the log is not a task (no created event).
type FoldFunc func(events []eventlog.Event, developers []string) (TaskRow, bool)

// projLockKey derives the advisory lock key for one task log.
func projLockKey(realm int64, repoKey, taskID string) int64 {
	h := sha256.New()
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], uint64(realm))
	h.Write(b[:])
	h.Write([]byte(repoKey))
	h.Write([]byte{0})
	h.Write([]byte(taskID))
	return int64(binary.BigEndian.Uint64(h.Sum(nil)[:8]))
}

// projClean makes s storable in a Postgres text column.
func projClean(s string) string {
	s = strings.ReplaceAll(s, "\x00", "�")
	return strings.ToValidUTF8(s, "�")
}

// RefreshTask refolds one task log and upserts, or deletes, its row, in one
// transaction serialised per log by an advisory lock.
func (s *Store) RefreshTask(ctx context.Context, realm int64, repoKey, taskID string, fold FoldFunc) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("refresh task: %w", err)
	}
	defer tx.Rollback(ctx)

	if _, err := tx.Exec(ctx, `select pg_advisory_xact_lock($1)`, projLockKey(realm, repoKey, taskID)); err != nil {
		return fmt.Errorf("refresh task: lock: %w", err)
	}

	events, developers, count, lastPos, err := projEvents(ctx, tx, realm, repoKey, taskID)
	if err != nil {
		return err
	}

	row, ok := fold(events, developers)
	if !ok {
		if _, err := tx.Exec(ctx, `delete from tasks where realm_id=$1 and repo_key=$2 and task_id=$3`,
			realm, repoKey, taskID); err != nil {
			return fmt.Errorf("refresh task: delete: %w", err)
		}
		return projCommit(ctx, tx)
	}

	devs := make([]string, len(row.Developers))
	for i, d := range row.Developers {
		devs[i] = projClean(d)
	}
	doc := row.Doc
	if doc == nil {
		doc = []byte{}
	}
	_, err = tx.Exec(ctx, `insert into tasks (realm_id, repo_key, task_id, short, slug, title, state, previous,
			workflow_name, workflow_version, parent, external, pr, open_findings, open_blocking, rounds,
			developers, event_count, last_pos, created, updated, ingested_at, doc)
		values ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,nullif($12,''),$13,$14,$15,$16,$17,$18,$19,$20,$21,now(),$22)
		on conflict (realm_id, repo_key, task_id) do update set
			short=excluded.short, slug=excluded.slug, title=excluded.title, state=excluded.state,
			previous=excluded.previous, workflow_name=excluded.workflow_name,
			workflow_version=excluded.workflow_version, parent=excluded.parent, external=excluded.external,
			pr=excluded.pr, open_findings=excluded.open_findings, open_blocking=excluded.open_blocking,
			rounds=excluded.rounds, developers=excluded.developers, event_count=excluded.event_count,
			last_pos=excluded.last_pos, created=excluded.created, updated=excluded.updated,
			ingested_at=excluded.ingested_at, doc=excluded.doc`,
		realm, repoKey, taskID, projClean(row.Short), projClean(row.Slug), projClean(row.Title),
		projClean(row.State), projClean(row.Previous), projClean(row.WorkflowName), row.WorkflowVersion,
		projClean(row.Parent), projClean(row.External), row.PR, row.OpenFindings, row.OpenBlocking,
		row.Rounds, devs, count, lastPos, row.Created, row.Updated, doc)
	if err != nil {
		return fmt.Errorf("refresh task: upsert: %w", err)
	}
	return projCommit(ctx, tx)
}

func projCommit(ctx context.Context, tx pgx.Tx) error {
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("refresh task: %w", err)
	}
	return nil
}

// projEvents reads a log's events in (seq, id) order inside tx, together with
// the developers, event count and last position of the same log. One
// statement means one snapshot, so the stats always describe the events.
func projEvents(ctx context.Context, tx pgx.Tx, realm int64, repoKey, taskID string) (out []eventlog.Event, developers []string, count, lastPos int64, err error) {
	rows, err := tx.Query(ctx, `with e as (
			select raw, seq, id, developer, pos from events where realm_id=$1 and repo_key=$2 and task_id=$3)
		select raw,
			coalesce((select array_agg(d order by d collate "C") from (select distinct developer d from e) x), '{}'),
			(select count(*) from e), (select coalesce(max(pos), 0) from e)
		from e order by seq, id`, realm, repoKey, taskID)
	if err != nil {
		return nil, nil, 0, 0, fmt.Errorf("refresh task: events: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw, &developers, &count, &lastPos); err != nil {
			return nil, nil, 0, 0, fmt.Errorf("refresh task: events: %w", err)
		}
		var ev eventlog.Event
		if err := json.Unmarshal(raw, &ev); err != nil {
			return nil, nil, 0, 0, fmt.Errorf("refresh task: decode: %w", err)
		}
		out = append(out, ev)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, 0, 0, fmt.Errorf("refresh task: events: %w", err)
	}
	return out, developers, count, lastPos, nil
}

// TaskRowByKey returns one task's row, or ErrNotFound.
func (s *Store) TaskRowByKey(ctx context.Context, realm int64, repoKey, taskID string) (TaskRow, error) {
	var r TaskRow
	err := s.pool.QueryRow(ctx, `select repo_key, task_id, short, slug, title, state, previous, workflow_name,
			workflow_version, parent, coalesce(external,''), pr, open_findings, open_blocking, rounds,
			event_count, last_pos, developers, created, updated, ingested_at, doc
		from tasks where realm_id=$1 and repo_key=$2 and task_id=$3`, realm, repoKey, taskID).Scan(
		&r.RepoKey, &r.TaskID, &r.Short, &r.Slug, &r.Title, &r.State, &r.Previous, &r.WorkflowName,
		&r.WorkflowVersion, &r.Parent, &r.External, &r.PR, &r.OpenFindings, &r.OpenBlocking, &r.Rounds,
		&r.EventCount, &r.LastPos, &r.Developers, &r.Created, &r.Updated, &r.IngestedAt, &r.Doc)
	if errors.Is(err, pgx.ErrNoRows) {
		return TaskRow{}, ErrNotFound
	}
	if err != nil {
		return TaskRow{}, fmt.Errorf("task row: %w", err)
	}
	return r, nil
}
