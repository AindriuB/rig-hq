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
