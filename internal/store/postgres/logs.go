package postgres

import (
	"context"
	"fmt"
)

// TaskLog names one task log.
type TaskLog struct{ RepoKey, TaskID string }

// TaskLogs returns the distinct task logs of a realm with a non-empty task
// id, ordered by repo key then task id. An empty repo means every repo.
func (s *Store) TaskLogs(ctx context.Context, realm int64, repo string) ([]TaskLog, error) {
	rows, err := s.pool.Query(ctx, `select repo_key, task_id from events
		where realm_id=$1 and task_id <> '' and ($2 = '' or repo_key = $2)
		group by repo_key, task_id
		order by repo_key collate "C", task_id collate "C"`, realm, repo)
	if err != nil {
		return nil, fmt.Errorf("task logs: %w", err)
	}
	defer rows.Close()
	out := []TaskLog{}
	for rows.Next() {
		var l TaskLog
		if err := rows.Scan(&l.RepoKey, &l.TaskID); err != nil {
			return nil, fmt.Errorf("task logs: %w", err)
		}
		out = append(out, l)
	}
	return out, rows.Err()
}
