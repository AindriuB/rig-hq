package postgres

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
)

// IngestBatch writes recs and refolds every task log they touch in one
// transaction. It locks each distinct non-empty task log first, in ascending
// key order, so concurrent batches cannot deadlock; inserts the events (an
// event id already stored in the realm counts as a duplicate); notifies when
// anything was accepted; then refolds each task. Any error rolls everything
// back: no event, no projection row and no notification.
func (s *Store) IngestBatch(ctx context.Context, realmID int64, recs []EventRecord, fold FoldFunc) (accepted, duplicates int, err error) {
	if err := validate(recs); err != nil {
		return 0, 0, err
	}

	type logID struct{ repo, task string }
	keys := map[int64]logID{}
	var order []logID
	for _, r := range recs {
		if r.TaskID == "" {
			continue
		}
		id := logID{r.RepoKey, r.TaskID}
		k := projLockKey(realmID, id.repo, id.task)
		if _, ok := keys[k]; ok {
			continue
		}
		keys[k] = id
		order = append(order, id)
	}
	sort.Slice(order, func(i, j int) bool {
		return projLockKey(realmID, order[i].repo, order[i].task) < projLockKey(realmID, order[j].repo, order[j].task)
	})

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, 0, fmt.Errorf("ingest batch: %w", err)
	}
	defer tx.Rollback(ctx)

	for _, id := range order {
		if _, err := tx.Exec(ctx, `select pg_advisory_xact_lock($1)`, projLockKey(realmID, id.repo, id.task)); err != nil {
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
		} else {
			duplicates++
		}
	}
	if accepted > 0 {
		if _, err := tx.Exec(ctx, `select pg_notify('righq_events', '')`); err != nil {
			return 0, 0, fmt.Errorf("ingest batch: notify: %w", err)
		}
	}
	for _, id := range order {
		if err := refreshTx(ctx, tx, realmID, id.repo, id.task, fold); err != nil {
			return 0, 0, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, 0, fmt.Errorf("ingest batch: %w", err)
	}
	return accepted, duplicates, nil
}
