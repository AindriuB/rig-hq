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
	groups, err := s.GapsForLogs(ctx, realm, repoKey, []string{taskID}, 0)
	if err != nil {
		return nil, err
	}
	if len(groups) == 0 {
		return []SeqRange{}, nil
	}
	return groups[0].Missing, nil
}

type LogGaps struct {
	Task    string
	Missing []SeqRange
}

// GapsForLogs returns ranges in the caller's distinct log order. Zero
// means unlimited. Ingest asks for one extra range to detect truncation.
func (s *Store) GapsForLogs(ctx context.Context, realm int64, repoKey string, tasks []string, limit int) ([]LogGaps, error) {
	if len(tasks) == 0 {
		return nil, nil
	}
	rows, err := s.pool.Query(ctx, `with seqs as (
 select distinct task_id,seq from events
 where realm_id=$1 and repo_key=$2 and task_id=any($3::text[]) and seq>=1
 ), gaps as (
 select task_id,seq,lag(seq,1,0) over(partition by task_id order by seq) as prev from seqs
 )
 select task_id,prev+1,seq-1 from gaps
 where seq-prev>1 order by array_position($3::text[],task_id),seq
 limit nullif($4::int,0)`, realm, repoKey, tasks, limit)
	if err != nil {
		return nil, fmt.Errorf("gaps: %w", err)
	}
	defer rows.Close()
	var out []LogGaps
	for rows.Next() {
		var task string
		var r SeqRange
		if err := rows.Scan(&task, &r.From, &r.To); err != nil {
			return nil, fmt.Errorf("gaps: %w", err)
		}
		if len(out) == 0 || out[len(out)-1].Task != task {
			out = append(out, LogGaps{Task: task})
		}
		group := &out[len(out)-1]
		group.Missing = append(group.Missing, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("gaps: %w", err)
	}
	return out, nil
}
