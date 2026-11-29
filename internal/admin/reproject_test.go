package admin

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/AindriuB/rig-hq/internal/store/postgres"
)

type fakeRS struct {
	logs []postgres.TaskLog
	err  error
	got  []postgres.TaskLog
}

func (f *fakeRS) TaskLogs(_ context.Context, _ int64, repo string) ([]postgres.TaskLog, error) {
	var out []postgres.TaskLog
	for _, l := range f.logs {
		if repo == "" || l.RepoKey == repo {
			out = append(out, l)
		}
	}
	return out, nil
}

func (f *fakeRS) RefreshTask(_ context.Context, _ int64, r, id string, _ postgres.FoldFunc) error {
	if f.err != nil {
		return f.err
	}
	f.got = append(f.got, postgres.TaskLog{RepoKey: r, TaskID: id})
	return nil
}

func TestReproject(t *testing.T) {
	f := &fakeRS{logs: []postgres.TaskLog{{RepoKey: "a", TaskID: "1"}, {RepoKey: "b", TaskID: "2"}}}
	n, err := Reproject(context.Background(), f, nil, "")
	if err != nil || n != 2 || len(f.got) != 2 {
		t.Fatalf("%d %v", n, err)
	}
	if _, err := Reproject(context.Background(), f, nil, "nosuch/repo"); err == nil || err.Error() != `no task logs for repo "nosuch/repo"` {
		t.Fatal(err)
	}
	f.err = errors.New("boom")
	_, err = Reproject(context.Background(), f, nil, "b")
	if err == nil || !strings.Contains(err.Error(), "b task 2") {
		t.Fatal(err)
	}
}
