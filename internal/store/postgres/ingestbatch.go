package postgres

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5"
)

// IngestBatch writes recs and refolds changed or missing tasks in one
// transaction. It locks each distinct non-empty task log first, in ascending
// key order, so concurrent batches cannot deadlock; inserts the events (an
// event id already stored in the realm counts as a duplicate); notifies when
// anything was accepted; then refolds each changed task. Any error rolls everything
// back: no event, no projection row and no notification.
func (s *Store) IngestBatch(ctx context.Context, realmID int64, recs []EventRecord, fold FoldFunc) (accepted, duplicates int, err error) {
	if err := validate(recs); err != nil {
		return 0, 0, err
	}

	type logID struct{ repo, task string }
	keys := map[int64]bool{}
	var order []int64
	for _, r := range recs {
		if r.TaskID == "" {
			continue
		}
		k := projLockKey(realmID, r.RepoKey, r.TaskID)
		if !keys[k] {
			keys[k] = true
			order = append(order, k)
		}
	}
	slices.Sort(order)
	seen := map[logID]bool{}
	var tasks []logID

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, 0, fmt.Errorf("ingest batch: %w", err)
	}
	defer tx.Rollback(ctx)

	for _, key := range order {
		if _, err := tx.Exec(ctx, `select pg_advisory_xact_lock($1)`, key); err != nil {
			return 0, 0, fmt.Errorf("ingest batch: lock: %w", err)
		}
	}
	for _, r := range recs {
		raw := []byte(r.Raw)
		if raw == nil {
			if raw, err = json.Marshal(r.Event); err != nil {
				return 0, 0, fmt.Errorf("ingest batch: marshal %s: %w", r.Event.ID, err)
			}
		}
		n, err := insertOne(ctx, tx, realmID, r, raw)
		if err != nil {
			return 0, 0, fmt.Errorf("ingest batch: %s: %w", r.Event.ID, err)
		}
		if n == 1 {
			accepted++
			id := logID{r.RepoKey, r.TaskID}
			if id.task != "" && !seen[id] {
				seen[id] = true
				tasks = append(tasks, id)
			}
		} else {
			duplicates++
		}
	}
	if accepted > 0 {
		if _, err := tx.Exec(ctx, `select pg_notify('righq_events', '')`); err != nil {
			return 0, 0, fmt.Errorf("ingest batch: notify: %w", err)
		}
	}
	// Replays also repair a missing projection. Check all duplicate-only
	// keys together under their locks, without refolding healthy rows.
	if duplicates > 0 {
		var repos, ids []string
		for _, r := range recs {
			id := logID{r.RepoKey, r.TaskID}
			if id.task != "" && !seen[id] {
				seen[id] = true
				repos = append(repos, id.repo)
				ids = append(ids, id.task)
			}
		}
		if len(ids) > 0 {
			rows, err := tx.Query(ctx, `select k.repo,k.task from unnest($2::text[],$3::text[]) k(repo,task)
				where not exists (select 1 from tasks t where t.realm_id=$1 and t.repo_key=k.repo and t.task_id=k.task)`, realmID, repos, ids)
			if err != nil {
				return 0, 0, fmt.Errorf("ingest batch: check projections: %w", err)
			}
			var id logID
			if _, err := pgx.ForEachRow(rows, []any{&id.repo, &id.task}, func() error { tasks = append(tasks, id); return nil }); err != nil {
				return 0, 0, fmt.Errorf("ingest batch: missing projections: %w", err)
			}
		}
	}
	for _, id := range tasks {
		if err := refreshTx(ctx, tx, realmID, id.repo, id.task, fold); err != nil {
			return 0, 0, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, 0, fmt.Errorf("ingest batch: %w", err)
	}
	return accepted, duplicates, nil
}
