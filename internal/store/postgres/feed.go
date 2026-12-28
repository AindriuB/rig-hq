package postgres

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"time"
)

// FeedCursor is a position in the event feed: the writing transaction and the
// row's pos. The zero value is the start.
type FeedCursor struct {
	Xact uint64
	Pos  int64
}

// FeedFilter selects a page of the feed. Teams nil means unrestricted; Kinds
// empty means every kind.
type FeedFilter struct {
	Teams []string
	Kinds []string
	After FeedCursor
	Limit int
}

// FeedItem is one event of the feed with its cursor.
type FeedItem struct {
	RepoKey, TaskID, Developer, CloneID string
	ReceivedAt                          time.Time
	// The task's workflow as read now; the name is empty when there is none.
	WorkflowName    string
	WorkflowVersion int
	Raw             json.RawMessage
	Cursor          FeedCursor
}

const feedDefaultLimit = 100

const feedQuery = `select e.repo_key, e.task_id, e.developer, e.clone_id, e.received_at, e.raw,
		e.xact::text, e.pos, coalesce(t.workflow_name, ''), coalesce(t.workflow_version, 0)
	from events e
	left join tasks t on t.realm_id = e.realm_id and t.repo_key = e.repo_key and t.task_id = e.task_id
	where e.realm_id = $1
	  and (e.xact, e.pos) > ($2::text::xid8, $3::bigint)
	  and e.xact < pg_snapshot_xmin(pg_current_snapshot())
	  and (cardinality($4::text[]) = 0 or e.kind = any($4::text[]))
	  and ($5::text[] is null or exists (
	      select 1 from team_repos tr
	      where tr.realm_id = e.realm_id and tr.repo_key = e.repo_key and tr.team = any($5::text[])))
	order by e.xact, e.pos
	limit $6`

// Feed returns events after f.After in (xact, pos) order, limited to
// transactions older than every in-flight one so a later poll cannot miss a
// row that commits after a higher one.
func (s *Store) Feed(ctx context.Context, realm int64, f FeedFilter) ([]FeedItem, error) {
	limit := f.Limit
	if limit <= 0 {
		limit = feedDefaultLimit
	}
	kinds := f.Kinds
	if kinds == nil {
		kinds = []string{}
	}
	rows, err := s.pool.Query(ctx, feedQuery, realm,
		strconv.FormatUint(f.After.Xact, 10), f.After.Pos, kinds, f.Teams, limit)
	if err != nil {
		return nil, fmt.Errorf("feed: %w", err)
	}
	defer rows.Close()
	var out []FeedItem
	for rows.Next() {
		var it FeedItem
		var raw []byte
		var xact string
		if err := rows.Scan(&it.RepoKey, &it.TaskID, &it.Developer, &it.CloneID, &it.ReceivedAt, &raw, &xact, &it.Cursor.Pos,
			&it.WorkflowName, &it.WorkflowVersion); err != nil {
			return nil, fmt.Errorf("feed: %w", err)
		}
		if it.Cursor.Xact, err = strconv.ParseUint(xact, 10, 64); err != nil {
			return nil, fmt.Errorf("feed: xact %q: %w", xact, err)
		}
		it.Raw = json.RawMessage(raw)
		out = append(out, it)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("feed: %w", err)
	}
	return out, nil
}

// FeedHead returns the cursor a live reader starts after: one below the oldest
// in-flight transaction, so it skips only events already visible to Feed.
func (s *Store) FeedHead(ctx context.Context) (FeedCursor, error) {
	var x string
	if err := s.pool.QueryRow(ctx,
		`select (pg_snapshot_xmin(pg_current_snapshot())::text::bigint - 1)::text`).Scan(&x); err != nil {
		return FeedCursor{}, fmt.Errorf("feed head: %w", err)
	}
	xact, err := strconv.ParseUint(x, 10, 64)
	if err != nil {
		return FeedCursor{}, fmt.Errorf("feed head: xact %q: %w", x, err)
	}
	return FeedCursor{Xact: xact, Pos: math.MaxInt64}, nil
}
