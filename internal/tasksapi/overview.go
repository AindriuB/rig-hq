package tasksapi

import (
	"crypto/sha256"
	"fmt"
	"net/http"

	"github.com/AindriuB/rig-hq/internal/httpx"
	"github.com/AindriuB/rig-hq/internal/store/postgres"
)

func (h *handler) overview(w http.ResponseWriter, r *http.Request) {
	q, ok := httpx.Query(w, r, "queue", "workflow", "repo", "team", "developer", "state", "limit", "cursor")
	if !ok || !noEmpty(w, q) {
		return
	}
	limit, ok := httpx.Limit(w, q, 40, 200)
	if !ok {
		return
	}
	p, teams, ok := h.scope(w, r)
	if !ok {
		return
	}
	f := postgres.OverviewFilter{Teams: teams, Viewer: p.Subject, Team: q.Get("team"), Repos: q["repo"], Developers: q["developer"], States: q["state"], Workflow: q.Get("workflow"), Queue: q.Get("queue"), Limit: limit + 1}
	switch f.Queue {
	case "":
		f.Queue = "attention"
	case "all", "attention", "blocked", "blocking", "mine", "unknown":
	default:
		httpx.InvalidParam(w, "queue", "unknown queue")
		return
	}
	if q.Has("cursor") {
		var c postgres.TaskCursor
		if httpx.DecodeCursor(q.Get("cursor"), &c) != nil {
			invalidCursor(w)
			return
		}
		f.After = &c
	}
	result, err := h.d.Store.ReadOverview(r.Context(), p.RealmID, f)
	if err != nil {
		httpx.StoreError(w, h.d.Log, err)
		return
	}
	digest := sha256.New()
	for _, g := range result.Groups {
		fmt.Fprintf(digest, "%q/%d/%s", g.Name, g.Version, g.Fingerprint)
	}
	var next any
	rows := result.Rows
	if len(rows) > limit {
		rows = rows[:limit]
		last := rows[limit-1]
		next = httpx.EncodeCursor(postgres.TaskCursor{Updated: last.Updated, Repo: last.RepoKey, ID: last.TaskID})
	}
	items := make([]summary, len(rows))
	for i, row := range rows {
		items[i] = summaryAt(row, p.Subject, result.At)
	}
	w.Header().Set("Cache-Control", "private, no-store")
	httpx.JSON(w, 200, map[string]any{"asOf": result.At, "revision": fmt.Sprintf("%x", digest.Sum(nil)), "groups": result.Groups, "items": items, "next": next})
}
