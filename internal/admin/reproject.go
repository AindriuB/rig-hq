package admin

import (
	"context"
	"fmt"

	"github.com/AindriuB/rig-hq/internal/auth"
	"github.com/AindriuB/rig-hq/internal/store/postgres"
)

// ReprojectStore is the part of the Postgres store that reproject needs.
type ReprojectStore interface {
	TaskLogs(ctx context.Context, realm int64, repo string) ([]postgres.TaskLog, error)
	RefreshTask(ctx context.Context, realm int64, repoKey, taskID string, fold postgres.FoldFunc) error
}

// Reproject refolds every task log of the default realm, or only those of
// repo when it is not empty, and returns how many it refolded. A repo with no
// logs is an error.
func Reproject(ctx context.Context, s ReprojectStore, fold postgres.FoldFunc, repo string) (int, error) {
	logs, err := s.TaskLogs(ctx, auth.DefaultRealmID, repo)
	if err != nil {
		return 0, err
	}
	if repo != "" && len(logs) == 0 {
		return 0, fmt.Errorf("no task logs for repo %q", repo)
	}
	for i, l := range logs {
		if err := s.RefreshTask(ctx, auth.DefaultRealmID, l.RepoKey, l.TaskID, fold); err != nil {
			return i, fmt.Errorf("reproject %s task %s: %w", l.RepoKey, l.TaskID, err)
		}
	}
	return len(logs), nil
}
