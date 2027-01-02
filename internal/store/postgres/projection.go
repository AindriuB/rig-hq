package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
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
	Transitions                                                                          []TransitionRow
	WorkflowCheck                                                                        []byte
	ReviewEventID, ReviewHead                                                            string
	ReviewObservedAt                                                                     *time.Time
	// StateEnteredAt is read from accepted transitions at query time.
	StateEnteredAt *time.Time
	// Coordinates, read at query time by the task queries (not stored):
	// the latest event's developer, its clone's label (nil when none) and
	// the trail of labels by first appearance.
	CoordDeveloper   string
	CoordEnvironment *string
	Environments     []string
	Counters         map[string]int
	// Set only on request: the status ("" once finished) and why it is stuck.
	Status  string
	Reasons []TaskReason
}

// TransitionRow is one accepted created or transition event of a task. Time
// is the writer's clock; the store clamps it to the event's received_at.
// Start and Close mark the rows that set started_at and closed_at.
type TransitionRow struct {
	Seq          int
	EventID      string
	From, To     string
	Time         time.Time
	Start, Close bool
}

// FoldFunc folds a task log and its distinct developers to a row. It returns
// false with no error only for a log without a task. An error aborts the transaction.
type FoldFunc func(events []eventlog.Event, developers []string) (TaskRow, bool, error)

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

	if err := refreshTx(ctx, tx, realm, repoKey, taskID, fold); err != nil {
		return err
	}
	return projCommit(ctx, tx)
}

// refreshTx refolds one task log inside tx, which must hold the log's advisory
// lock, and upserts or deletes its row. It does not commit.
func refreshTx(ctx context.Context, tx pgx.Tx, realm int64, repoKey, taskID string, fold FoldFunc) error {
	events, developers, count, lastPos, meta, err := projEvents(ctx, tx, realm, repoKey, taskID)
	if err != nil {
		return err
	}

	row, ok, err := fold(events, developers)
	if err != nil {
		return fmt.Errorf("refresh task: realm %d repo %q task %q: fold: %w", realm, repoKey, taskID, err)
	}
	if !ok {
		if _, err := tx.Exec(ctx, `delete from task_transitions where realm_id=$1 and repo_key=$2 and task_id=$3`,
			realm, repoKey, taskID); err != nil {
			return fmt.Errorf("refresh task: delete transitions: %w", err)
		}
		if _, err := tx.Exec(ctx, `delete from task_counters where realm_id=$1 and repo_key=$2 and task_id=$3`,
			realm, repoKey, taskID); err != nil {
			return fmt.Errorf("refresh task: delete counters: %w", err)
		}
		if _, err := tx.Exec(ctx, `delete from tasks where realm_id=$1 and repo_key=$2 and task_id=$3`,
			realm, repoKey, taskID); err != nil {
			return fmt.Errorf("refresh task: delete: %w", err)
		}
		return nil
	}

	devs := make([]string, len(row.Developers))
	for i, d := range row.Developers {
		devs[i] = projClean(d)
	}
	doc := row.Doc
	if doc == nil {
		doc = []byte{}
	}
	var startedAt, closedAt *time.Time
	n := len(row.Transitions)
	seqs, ids, froms, tos, devsT, ats := make([]int32, n), make([]string, n), make([]string, n),
		make([]string, n), make([]string, n), make([]time.Time, n)
	for i, tr := range row.Transitions {
		at := tr.Time
		if m, ok := meta[tr.EventID]; ok && m.received.Before(at) {
			at = m.received
		}
		seqs[i], ids[i], froms[i], tos[i] = int32(tr.Seq), projClean(tr.EventID), projClean(tr.From), projClean(tr.To)
		devsT[i], ats[i] = projClean(meta[tr.EventID].developer), at.Truncate(time.Microsecond)
		if tr.Start && startedAt == nil {
			startedAt = &ats[i]
		}
		if tr.Close && closedAt == nil {
			closedAt = &ats[i]
		}
	}
	if err := projSyncTransitions(ctx, tx, realm, repoKey, taskID, seqs, ids, ats, froms, tos, devsT); err != nil {
		return err
	}
	if err := projSyncCounters(ctx, tx, realm, repoKey, taskID, row.Counters); err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `insert into tasks (realm_id, repo_key, task_id, short, slug, title, state, previous,
			workflow_name, workflow_version, parent, external, pr, open_findings, open_blocking, rounds,
			developers, event_count, last_pos, created, updated, ingested_at, doc, started_at, closed_at)
		values ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,nullif($12,''),$13,$14,$15,$16,$17,$18,$19,$20,$21,now(),$22,$23,$24)
		on conflict (realm_id, repo_key, task_id) do update set
			short=excluded.short, slug=excluded.slug, title=excluded.title, state=excluded.state,
			previous=excluded.previous, workflow_name=excluded.workflow_name,
			workflow_version=excluded.workflow_version, parent=excluded.parent, external=excluded.external,
			pr=excluded.pr, open_findings=excluded.open_findings, open_blocking=excluded.open_blocking,
			rounds=excluded.rounds, developers=excluded.developers, event_count=excluded.event_count,
			last_pos=excluded.last_pos, created=excluded.created, updated=excluded.updated,
			ingested_at=excluded.ingested_at, doc=excluded.doc,
			started_at=excluded.started_at, closed_at=excluded.closed_at`,
		realm, repoKey, taskID, projClean(row.Short), projClean(row.Slug), projClean(row.Title),
		projClean(row.State), projClean(row.Previous), projClean(row.WorkflowName), row.WorkflowVersion,
		projClean(row.Parent), projClean(row.External), row.PR, row.OpenFindings, row.OpenBlocking,
		row.Rounds, devs, count, lastPos, row.Created, row.Updated, doc, startedAt, closedAt)
	if err != nil {
		return fmt.Errorf("refresh task: upsert: %w", err)
	}
	return nil
}

// projSyncTransitions makes the task's task_transitions rows equal the given
// rows: rows the fold no longer yields are deleted, new ones inserted and
// changed ones updated. A refresh after one appended event therefore leaves
// the unchanged rows alone instead of rewriting every row and index entry.
func projSyncTransitions(ctx context.Context, tx pgx.Tx, realm int64, repoKey, taskID string,
	seqs []int32, ids []string, ats []time.Time, froms, tos, devs []string) error {
	type have struct {
		seq           int32
		at            time.Time
		from, to, dev string
	}
	rows, err := tx.Query(ctx, `select event_id, seq, at, from_state, to_state, developer from task_transitions
		where realm_id=$1 and repo_key=$2 and task_id=$3`, realm, repoKey, taskID)
	if err != nil {
		return fmt.Errorf("refresh task: transitions: %w", err)
	}
	existing := map[string]have{}
	for rows.Next() {
		var id string
		var h have
		if err := rows.Scan(&id, &h.seq, &h.at, &h.from, &h.to, &h.dev); err != nil {
			rows.Close()
			return fmt.Errorf("refresh task: transitions: %w", err)
		}
		existing[id] = h
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return fmt.Errorf("refresh task: transitions: %w", err)
	}
	keep := make(map[string]bool, len(ids))
	var ins []int
	for i, id := range ids {
		keep[id] = true
		h, ok := existing[id]
		switch {
		case !ok:
			ins = append(ins, i)
		case h.seq != seqs[i] || !h.at.Equal(ats[i]) || h.from != froms[i] || h.to != tos[i] || h.dev != devs[i]:
			if _, err := tx.Exec(ctx, `update task_transitions set seq=$5, at=$6, from_state=$7, to_state=$8, developer=$9
				where realm_id=$1 and repo_key=$2 and task_id=$3 and event_id=$4`,
				realm, repoKey, taskID, id, seqs[i], ats[i], froms[i], tos[i], devs[i]); err != nil {
				return fmt.Errorf("refresh task: update transition: %w", err)
			}
		}
	}
	var gone []string
	for id := range existing {
		if !keep[id] {
			gone = append(gone, id)
		}
	}
	if len(gone) > 0 {
		if _, err := tx.Exec(ctx, `delete from task_transitions where realm_id=$1 and repo_key=$2 and task_id=$3
			and event_id = any($4::text[])`, realm, repoKey, taskID, gone); err != nil {
			return fmt.Errorf("refresh task: delete transitions: %w", err)
		}
	}
	if len(ins) == 0 {
		return nil
	}
	n := len(ins)
	is, ii, ia, iff, it, id := make([]int32, n), make([]string, n), make([]time.Time, n),
		make([]string, n), make([]string, n), make([]string, n)
	for k, i := range ins {
		is[k], ii[k], ia[k], iff[k], it[k], id[k] = seqs[i], ids[i], ats[i], froms[i], tos[i], devs[i]
	}
	if _, err := tx.Exec(ctx, `insert into task_transitions (realm_id, repo_key, task_id, seq, event_id, at,
			from_state, to_state, developer)
		select $1, $2, $3, * from unnest($4::int[], $5::text[], $6::timestamptz[], $7::text[], $8::text[], $9::text[])`,
		realm, repoKey, taskID, is, ii, ia, iff, it, id); err != nil {
		return fmt.Errorf("refresh task: insert transitions: %w", err)
	}
	return nil
}

// projSyncCounters makes the task's task_counters rows equal counters, writing
// only the rows that are new or changed and deleting those no longer folded.
func projSyncCounters(ctx context.Context, tx pgx.Tx, realm int64, repoKey, taskID string, counters map[string]int) error {
	rows, err := tx.Query(ctx, `select name, value from task_counters
		where realm_id=$1 and repo_key=$2 and task_id=$3`, realm, repoKey, taskID)
	if err != nil {
		return fmt.Errorf("refresh task: counters: %w", err)
	}
	existing := map[string]int64{}
	for rows.Next() {
		var n string
		var v int64
		if err := rows.Scan(&n, &v); err != nil {
			rows.Close()
			return fmt.Errorf("refresh task: counters: %w", err)
		}
		existing[n] = v
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return fmt.Errorf("refresh task: counters: %w", err)
	}
	want := make(map[string]int64, len(counters))
	for n, v := range counters {
		want[projClean(n)] += int64(v)
	}
	var names []string
	var vals []int64
	for n, v := range want {
		if old, ok := existing[n]; !ok || old != v {
			names, vals = append(names, n), append(vals, v)
		}
	}
	var gone []string
	for n := range existing {
		if _, ok := want[n]; !ok {
			gone = append(gone, n)
		}
	}
	if len(gone) > 0 {
		if _, err := tx.Exec(ctx, `delete from task_counters where realm_id=$1 and repo_key=$2 and task_id=$3
			and name = any($4::text[])`, realm, repoKey, taskID, gone); err != nil {
			return fmt.Errorf("refresh task: delete counters: %w", err)
		}
	}
	if len(names) == 0 {
		return nil
	}
	if _, err := tx.Exec(ctx, `insert into task_counters (realm_id, repo_key, task_id, name, value)
		select $1, $2, $3, * from unnest($4::text[], $5::bigint[])
		on conflict (realm_id, repo_key, task_id, name) do update set value=excluded.value`,
		realm, repoKey, taskID, names, vals); err != nil {
		return fmt.Errorf("refresh task: insert counters: %w", err)
	}
	return nil
}

func projCommit(ctx context.Context, tx pgx.Tx) error {
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("refresh task: %w", err)
	}
	return nil
}

// projMeta is the relaying developer and arrival time of one event.
type projMeta struct {
	developer string
	received  time.Time
}

// projEvents reads a log's events in (seq, id) order inside tx, together with
// the developers, event count and last position of the same log. One
// statement means one snapshot, so the stats always describe the events.
func projEvents(ctx context.Context, tx pgx.Tx, realm int64, repoKey, taskID string) (out []eventlog.Event, developers []string, count, lastPos int64, meta map[string]projMeta, err error) {
	rows, err := tx.Query(ctx, `select raw,id,developer,received_at,pos from events
 where realm_id=$1 and repo_key=$2 and task_id=$3 order by seq,id collate "C"`, realm, repoKey, taskID)
	if err != nil {
		return nil, nil, 0, 0, nil, fmt.Errorf("refresh task: events: %w", err)
	}
	defer rows.Close()
	meta = map[string]projMeta{}
	// The scan already visits every row in the same snapshot. Avoid sending
	// the whole developer list and aggregate values back with every event.
	devs := map[string]struct{}{}
	for rows.Next() {
		var raw []byte
		var id string
		var m projMeta
		var pos int64
		if err := rows.Scan(&raw, &id, &m.developer, &m.received, &pos); err != nil {
			return nil, nil, 0, 0, nil, fmt.Errorf("refresh task: events: %w", err)
		}
		var ev eventlog.Event
		if err := json.Unmarshal(raw, &ev); err != nil {
			return nil, nil, 0, 0, nil, fmt.Errorf("refresh task: decode: %w", err)
		}
		devs[m.developer] = struct{}{}
		lastPos = max(lastPos, pos)
		count++
		meta[id] = m
		out = append(out, ev)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, 0, 0, nil, fmt.Errorf("refresh task: events: %w", err)
	}
	developers = slices.Sorted(maps.Keys(devs))
	return out, developers, count, lastPos, meta, nil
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
