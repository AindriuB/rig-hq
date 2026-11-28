package postgres

import (
	"context"
	"fmt"
)

// SeqRange is an inclusive range of seq values.
type SeqRange struct{ From, To int }

// Gaps returns the inclusive ranges of seq in 1..max(seq) that have no stored
// event in one log, ascending. taskID is "" for the repo notes log. A log with
// no events has none.
func (s *Store) Gaps(ctx context.Context, realm int64, repoKey, taskID string) ([]SeqRange, error) {
	rows, err := s.pool.Query(ctx, `select prev + 1, seq - 1 from (
			select seq, coalesce(lag(seq) over (order by seq), 0) as prev
			from (select distinct seq from events where realm_id=$1 and repo_key=$2 and task_id=$3 and seq >= 1) d
		) g where seq - prev > 1 order by seq`, realm, repoKey, taskID)
	if err != nil {
		return nil, fmt.Errorf("gaps: %w", err)
	}
	defer rows.Close()
	out := []SeqRange{}
	for rows.Next() {
		var r SeqRange
		if err := rows.Scan(&r.From, &r.To); err != nil {
			return nil, fmt.Errorf("gaps: %w", err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("gaps: %w", err)
	}
	return out, nil
}
