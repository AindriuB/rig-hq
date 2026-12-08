package postgres

import (
	"context"
	"time"
)

// SetMetricsTimeout sets the statement timeout of the flow metrics queries
// (minimum 1 ms) and returns a function that restores the old value. It is not
// safe to call while queries run.
func SetMetricsTimeout(d time.Duration) (restore func()) {
	old := metricsTimeout
	metricsTimeout = d
	return func() { metricsTimeout = old }
}

// PooledStatementTimeout reports statement_timeout as a pooled connection sees
// it, so tests can check that the metrics timeout does not leak.
func (s *Store) PooledStatementTimeout(ctx context.Context) (string, error) {
	var v string
	err := s.pool.QueryRow(ctx, `select current_setting('statement_timeout')`).Scan(&v)
	return v, err
}

// ExplainTaskQuery returns the EXPLAIN (FORMAT JSON) plan of the task list
// query (taskQueryCols+taskQueryFrom) for one task, with sequential scans off.
// With dropIndex it first drops events_task_pos_idx; the transaction is always
// rolled back.
func (s *Store) ExplainTaskQuery(ctx context.Context, dropIndex bool) (string, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return "", err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `set local enable_seqscan = off`); err != nil {
		return "", err
	}
	if dropIndex {
		if _, err := tx.Exec(ctx, `drop index events_task_pos_idx`); err != nil {
			return "", err
		}
	}
	var plan string
	err = tx.QueryRow(ctx, `explain (format json) select `+taskQueryCols+taskQueryFrom+
		` where t.realm_id = 1 and t.repo_key = 'r' and t.task_id = 'T'`).Scan(&plan)
	return plan, err
}

// MigrateTo applies the migrations up to and including version.
func (s *Store) MigrateTo(ctx context.Context, version int) error { return s.migrate(ctx, version) }

// NoticeLockKey is the publish lock key, for the 0014 literal check.
const NoticeLockKey = noticeLockKey

// PoolExec runs a statement on the pool, for test fixtures.
func (s *Store) PoolExec(ctx context.Context, sql string, args ...any) (int64, error) {
	tag, err := s.pool.Exec(ctx, sql, args...)
	return tag.RowsAffected(), err
}
