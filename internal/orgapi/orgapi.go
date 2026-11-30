// Package orgapi serves the summary and the org listings (teams, developers,
// repos), each scoped to the caller's teams unless it holds org-wide read.
package orgapi

import (
	"context"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"time"

	"github.com/AindriuB/rig-hq/internal/access"
	"github.com/AindriuB/rig-hq/internal/api"
	"github.com/AindriuB/rig-hq/internal/auth"
	"github.com/AindriuB/rig-hq/internal/config"
	"github.com/AindriuB/rig-hq/internal/httpx"
	"github.com/AindriuB/rig-hq/internal/store/postgres"
)

const (
	// StoppedState is a terminal state that is not a completion.
	StoppedState = "stopped"
	// StaleAfter is how long an in-flight task may go without an update.
	StaleAfter = 72 * time.Hour
	// RoundsNearLimit is the review round count that flags a task.
	RoundsNearLimit = 3
	// ItemCap bounds each summary item list.
	ItemCap = 50
)

// Store is the part of the Postgres store the handlers need.
type Store interface {
	TeamsOf(ctx context.Context, realm int64, subject string) ([]string, error)
	ListTeams(ctx context.Context, realm int64, only []string) ([]postgres.Team, error)
	SummaryTasks(ctx context.Context, realm int64, teams []string, team string) ([]postgres.TaskRow, error)
	TeamExists(ctx context.Context, realm int64, name string) (bool, error)
	ListDevelopers(ctx context.Context, realm int64, teams []string) ([]postgres.OrgDeveloper, error)
	ListRepos(ctx context.Context, realm int64, teams []string) ([]postgres.OrgRepo, error)
}

// Deps are the handlers' dependencies.
type Deps struct {
	Store Store
	Log   *slog.Logger
	Now   func() time.Time
	// FinalStates says which states count as finished; the zero value is merged, done.
	FinalStates config.FinalStates
}

// Routes returns the four read routes.
func Routes(d Deps) []api.Route {
	h := &handler{d}
	wrap := func(f http.HandlerFunc) http.Handler { return auth.RequireScope(auth.ScopeRead, f) }
	return []api.Route{
		{Pattern: "GET /v1/summary", Handler: wrap(h.summary)},
		{Pattern: "GET /v1/teams", Handler: wrap(h.teams)},
		{Pattern: "GET /v1/developers", Handler: wrap(h.developers)},
		{Pattern: "GET /v1/repos", Handler: wrap(h.repos)},
	}
}

type handler struct{ d Deps }

// scope resolves the caller's read scope; on failure it has answered.
func (h *handler) scope(w http.ResponseWriter, r *http.Request) (auth.Principal, access.Scope, bool) {
	p, _ := auth.FromContext(r.Context())
	sc, err := access.Resolve(r.Context(), h.d.Store.TeamsOf, p)
	if err != nil {
		httpx.StoreError(w, h.d.Log, err)
		return p, sc, false
	}
	return p, sc, true
}

func ref(t postgres.TaskRow) map[string]any {
	return map[string]any{
		"id": t.TaskID, "repo": t.RepoKey, "slug": t.Slug, "state": t.State, "updated": t.Updated,
		"href": "/v1/tasks/" + url.PathEscape(t.TaskID) + "?repo=" + url.QueryEscape(t.RepoKey),
	}
}

type flagList struct {
	rows []postgres.TaskRow
	asc  bool
}

func (f flagList) json() map[string]any {
	sort.SliceStable(f.rows, func(i, j int) bool {
		a, b := f.rows[i], f.rows[j]
		if !a.Updated.Equal(b.Updated) {
			return a.Updated.Before(b.Updated) == f.asc
		}
		if a.RepoKey != b.RepoKey {
			return a.RepoKey < b.RepoKey
		}
		return a.TaskID < b.TaskID
	})
	items := []map[string]any{}
	for i, t := range f.rows {
		if i == ItemCap {
			break
		}
		items = append(items, ref(t))
	}
	return map[string]any{"count": len(f.rows), "items": items}
}

func (h *handler) summary(w http.ResponseWriter, r *http.Request) {
	q, ok := httpx.Query(w, r, "team")
	if !ok {
		return
	}
	p, sc, ok := h.scope(w, r)
	if !ok {
		return
	}
	filter := sc.TeamFilter()
	team := q.Get("team")
	if q.Has("team") {
		if team == "" {
			httpx.InvalidParam(w, "team", "team must not be empty")
			return
		}
		found := filter == nil || slices.Contains(filter, team)
		if found {
			var err error
			if found, err = h.d.Store.TeamExists(r.Context(), p.RealmID, team); err != nil {
				httpx.StoreError(w, h.d.Log, err)
				return
			}
		}
		if !found {
			httpx.Problem(w, http.StatusNotFound, "TEAM_NOT_FOUND", "team not found", nil)
			return
		}
	}
	tasks, err := h.d.Store.SummaryTasks(r.Context(), p.RealmID, filter, team)
	if err != nil {
		httpx.StoreError(w, h.d.Log, err)
		return
	}
	now := h.d.Now()
	byState := map[string]int{}
	byDev := map[string]int{}
	inFlight := 0
	var blocked, stale, near flagList
	stale.asc = true
	for _, t := range tasks {
		byState[t.State]++
		if h.d.FinalStates.IsFinal(t.WorkflowName, t.State) || t.State == StoppedState {
			continue
		}
		inFlight++
		for _, d := range t.Developers {
			byDev[d]++
		}
		if t.OpenBlocking > 0 {
			blocked.rows = append(blocked.rows, t)
		}
		if t.Updated.Before(now.Add(-StaleAfter)) {
			stale.rows = append(stale.rows, t)
		}
		if t.Rounds >= RoundsNearLimit {
			near.rows = append(near.rows, t)
		}
	}
	var teamOut any
	if team != "" {
		teamOut = team
	}
	httpx.JSON(w, http.StatusOK, map[string]any{
		"team": teamOut, "generatedAt": now, "total": len(tasks), "inFlight": inFlight,
		"byState": byState, "inFlightByDeveloper": byDev,
		"blocked": blocked.json(), "stale": stale.json(), "nearRoundLimit": near.json(),
	})
}

func (h *handler) teams(w http.ResponseWriter, r *http.Request) {
	if _, ok := httpx.Query(w, r); !ok {
		return
	}
	p, sc, ok := h.scope(w, r)
	if !ok {
		return
	}
	ts, err := h.d.Store.ListTeams(r.Context(), p.RealmID, sc.TeamFilter())
	if err != nil {
		httpx.StoreError(w, h.d.Log, err)
		return
	}
	items := make([]map[string]any, 0, len(ts))
	for _, t := range ts {
		items = append(items, map[string]any{"name": t.Name, "members": nz(t.Members),
			"repos": nz(t.Repos), "createdAt": t.CreatedAt})
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"items": items})
}

func (h *handler) developers(w http.ResponseWriter, r *http.Request) {
	if _, ok := httpx.Query(w, r); !ok {
		return
	}
	p, sc, ok := h.scope(w, r)
	if !ok {
		return
	}
	ds, err := h.d.Store.ListDevelopers(r.Context(), p.RealmID, sc.TeamFilter())
	if err != nil {
		httpx.StoreError(w, h.d.Log, err)
		return
	}
	items := make([]map[string]any, 0, len(ds))
	for _, d := range ds {
		items = append(items, map[string]any{"subject": d.Subject, "teams": nz(d.Teams),
			"firstSeen": d.FirstSeen, "lastSeen": d.LastSeen, "lastEventAt": d.LastEventAt})
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"items": items})
}

func (h *handler) repos(w http.ResponseWriter, r *http.Request) {
	if _, ok := httpx.Query(w, r); !ok {
		return
	}
	p, sc, ok := h.scope(w, r)
	if !ok {
		return
	}
	rs, err := h.d.Store.ListRepos(r.Context(), p.RealmID, sc.TeamFilter())
	if err != nil {
		httpx.StoreError(w, h.d.Log, err)
		return
	}
	items := make([]map[string]any, 0, len(rs))
	for _, d := range rs {
		items = append(items, map[string]any{"key": d.Key, "teams": nz(d.Teams),
			"firstSeen": d.FirstSeen, "lastSeen": d.LastSeen})
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"items": items})
}

func nz(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}
