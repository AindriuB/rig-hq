// Package feedapi serves GET /v1/events, the org event feed.
package feedapi

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"time"

	"github.com/AindriuB/rig-hq/internal/access"
	"github.com/AindriuB/rig-hq/internal/api"
	"github.com/AindriuB/rig-hq/internal/auth"
	"github.com/AindriuB/rig-hq/internal/httpx"
	"github.com/AindriuB/rig-hq/internal/store/postgres"
)

const (
	defaultLimit = 100
	maxLimit     = 1000
)

// Store is the part of the Postgres store the feed needs.
type Store interface {
	Feed(ctx context.Context, realm int64, f postgres.FeedFilter) ([]postgres.FeedItem, error)
	TeamsOf(ctx context.Context, realm int64, subject string) ([]string, error)
}

// Deps are the feed handler's dependencies.
type Deps struct {
	Store Store
	Log   *slog.Logger
}

// wireCursor is the JSON inside the opaque cursor string.
type wireCursor struct {
	X uint64 `json:"x"`
	P int64  `json:"p"`
}

// head is an item's members other than the event, which is spliced in raw:
// json encoders compact a RawMessage, and the feed serves it byte-for-byte.
type head struct {
	Repo       string    `json:"repo"`
	Task       *string   `json:"task"`
	Developer  string    `json:"developer"`
	Clone      string    `json:"clone"`
	ReceivedAt time.Time `json:"receivedAt"`
}

func writePage(w http.ResponseWriter, rows []postgres.FeedItem, next string) error {
	var buf bytes.Buffer
	buf.WriteString(`{"items":[`)
	for i, it := range rows {
		var task *string
		if it.TaskID != "" {
			task = &it.TaskID
		}
		h, err := json.Marshal(head{it.RepoKey, task, it.Developer, it.CloneID, it.ReceivedAt})
		if err != nil {
			return err
		}
		if i > 0 {
			buf.WriteByte(',')
		}
		buf.Write(h[:len(h)-1])
		buf.WriteString(`,"event":`)
		buf.Write(it.Raw)
		buf.WriteByte('}')
	}
	n, _ := json.Marshal(next)
	buf.WriteString(`],"next":`)
	buf.Write(n)
	buf.WriteString("}\n")
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "private, no-cache")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(buf.Bytes())
	return nil
}

// Routes returns the feed routes, readable with rig.read.
func Routes(d Deps) []api.Route {
	return []api.Route{{
		Pattern: "GET /v1/events",
		Handler: auth.RequireScope(auth.ScopeRead, http.HandlerFunc(d.events)),
	}}
}

func (d Deps) events(w http.ResponseWriter, r *http.Request) {
	q, ok := httpx.Query(w, r, "since", "kind", "limit")
	if !ok {
		return
	}
	limit, ok := httpx.Limit(w, q, defaultLimit, maxLimit)
	if !ok {
		return
	}
	if q.Has("since") && q.Get("since") == "" {
		httpx.InvalidParam(w, "since", "since must not be empty")
		return
	}
	for _, k := range q["kind"] {
		if k == "" {
			httpx.InvalidParam(w, "kind", "kind must not be empty")
			return
		}
	}
	since := q.Get("since")
	var after wireCursor
	if q.Has("since") && since != "" {
		if err := httpx.DecodeCursor(since, &after); err != nil || after.P < 0 {
			httpx.Problem(w, http.StatusBadRequest, "INVALID_CURSOR", "since is not a valid cursor", nil)
			return
		}
	} else {
		since = httpx.EncodeCursor(wireCursor{})
	}
	p, ok := auth.FromContext(r.Context())
	if !ok {
		httpx.Problem(w, http.StatusUnauthorized, "UNAUTHENTICATED", "authentication required", nil)
		return
	}
	scope, err := access.Resolve(r.Context(), d.Store.TeamsOf, p)
	if err != nil {
		httpx.StoreError(w, d.Log, err)
		return
	}
	rows, err := d.Store.Feed(r.Context(), p.RealmID, postgres.FeedFilter{
		Teams: scope.TeamFilter(),
		Kinds: q["kind"],
		After: postgres.FeedCursor{Xact: after.X, Pos: after.P},
		Limit: limit,
	})
	if err != nil {
		httpx.StoreError(w, d.Log, err)
		return
	}
	next := since
	if n := len(rows); n > 0 {
		last := rows[n-1].Cursor
		next = httpx.EncodeCursor(wireCursor{X: last.Xact, P: last.Pos})
		if n == limit {
			httpx.SetNextLink(w, r, "since", next)
		}
	}
	if err := writePage(w, rows, next); err != nil {
		httpx.StoreError(w, d.Log, err)
	}
}
