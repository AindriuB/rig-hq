// Package metricsapi serves the flow metrics (throughput, cycle time, lead
// time, time in state, and the age of open work) over the task_transitions
// projection, scoped to the caller's teams unless it holds org-wide read.
package metricsapi

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/AindriuB/rig-hq/internal/access"
	"github.com/AindriuB/rig-hq/internal/api"
	"github.com/AindriuB/rig-hq/internal/auth"
	"github.com/AindriuB/rig-hq/internal/config"
	"github.com/AindriuB/rig-hq/internal/httpx"
	"github.com/AindriuB/rig-hq/internal/store/postgres"
	"github.com/jackc/pgx/v5/pgconn"
)

const (
	// DefaultWindow is the window length when only one end is given.
	DefaultWindow = 30 * 24 * time.Hour
	// MaxWindow is the longest window a request may ask for.
	MaxWindow = 366 * 24 * time.Hour
)

// Store is the part of the Postgres store the handlers need.
type Store interface {
	TeamsOf(ctx context.Context, realm int64, subject string) ([]string, error)
	TeamExists(ctx context.Context, realm int64, name string) (bool, error)
	FlowMetrics(ctx context.Context, realm int64, f postgres.FlowFilter) (postgres.FlowResult, error)
	OpenStateAges(ctx context.Context, realm int64, f postgres.StateFilter, now time.Time,
		isFinal func(workflow, state string) bool) ([]postgres.StateAge, error)
}

// Deps are the handlers' dependencies.
type Deps struct {
	Store Store
	Log   *slog.Logger
	Now   func() time.Time
	// FinalStates says which states count as finished; the zero value is merged, done.
	FinalStates config.FinalStates
}

// Routes returns the two flow metrics routes.
func Routes(d Deps) []api.Route {
	h := &handler{d}
	wrap := func(f http.HandlerFunc) http.Handler { return auth.RequireScope(auth.ScopeRead, f) }
	return []api.Route{
		{Pattern: "GET /v1/metrics/flow", Handler: wrap(h.flow)},
		{Pattern: "GET /v1/metrics/flow/states", Handler: wrap(h.states)},
	}
}

type handler struct{ d Deps }

// queryError answers a failed metrics query: a statement timeout (SQLSTATE
// 57014) is a 503 so the caller retries later; anything else is httpx.StoreError.
func (h *handler) queryError(w http.ResponseWriter, route string, err error) {
	var pe *pgconn.PgError
	if errors.As(err, &pe) && pe.Code == "57014" {
		h.d.Log.Warn("metrics query timed out", "route", route)
		httpx.Problem(w, http.StatusServiceUnavailable, "STORE_UNAVAILABLE", "store unavailable", nil)
		return
	}
	httpx.StoreError(w, h.d.Log, err)
}

// filters holds the scope and the team, repo and developer filters both routes share.
type filters struct {
	teams                 []string
	team, repo, developer string
	realm                 int64
}

// params validates the query: every present parameter is single and
// non-empty. On failure it has answered.
func params(w http.ResponseWriter, q url.Values) bool {
	for k, v := range q {
		if len(v) > 1 {
			httpx.InvalidParam(w, k, k+" must be given once")
			return false
		}
		if v[0] == "" {
			httpx.InvalidParam(w, k, k+" must not be empty")
			return false
		}
	}
	return true
}

// resolve fills the scope and checks team against it; on failure it has answered.
func (h *handler) resolve(w http.ResponseWriter, r *http.Request, q url.Values) (filters, bool) {
	p, _ := auth.FromContext(r.Context())
	sc, err := access.Resolve(r.Context(), h.d.Store.TeamsOf, p)
	if err != nil {
		httpx.StoreError(w, h.d.Log, err)
		return filters{}, false
	}
	f := filters{teams: sc.TeamFilter(), team: q.Get("team"), repo: q.Get("repo"),
		developer: q.Get("developer"), realm: p.RealmID}
	if q.Has("team") {
		found := f.teams == nil || slices.Contains(f.teams, f.team)
		if found {
			if found, err = h.d.Store.TeamExists(r.Context(), p.RealmID, f.team); err != nil {
				httpx.StoreError(w, h.d.Log, err)
				return filters{}, false
			}
		}
		if !found {
			httpx.Problem(w, http.StatusNotFound, "TEAM_NOT_FOUND", "team not found", nil)
			return filters{}, false
		}
	}
	return f, true
}

// instant parses an RFC 3339 time with the Z offset.
func instant(s string) (time.Time, bool) {
	if !strings.HasSuffix(s, "Z") {
		return time.Time{}, false
	}
	t, err := time.Parse(time.RFC3339, s)
	return t.UTC(), err == nil
}

// window resolves from and to; on failure it has answered.
func (h *handler) window(w http.ResponseWriter, q url.Values) (from, to time.Time, ok bool) {
	to = h.d.Now().UTC().Truncate(time.Second)
	if q.Has("to") {
		if to, ok = instant(q.Get("to")); !ok {
			httpx.InvalidParam(w, "to", "to must be an RFC 3339 time with the Z offset")
			return
		}
	}
	from = to.Add(-DefaultWindow)
	if q.Has("from") {
		if from, ok = instant(q.Get("from")); !ok {
			httpx.InvalidParam(w, "from", "from must be an RFC 3339 time with the Z offset")
			return
		}
	}
	switch {
	case !from.Before(to):
		httpx.InvalidParam(w, "from", "from must be before to")
	case to.Sub(from) > MaxWindow:
		httpx.InvalidParam(w, "from", "the window must not exceed 366 days")
	default:
		return from, to, true
	}
	return from, to, false
}

func (h *handler) flow(w http.ResponseWriter, r *http.Request) {
	q, ok := httpx.Query(w, r, "from", "to", "group_by", "team", "repo", "developer", "bucket")
	if !ok || !params(w, q) {
		return
	}
	groupBy, bucket := q.Get("group_by"), q.Get("bucket")
	if q.Has("group_by") && !slices.Contains([]string{"team", "repo", "developer"}, groupBy) {
		httpx.InvalidParam(w, "group_by", "group_by must be one of team, repo, developer")
		return
	}
	if q.Has("bucket") && bucket != "day" && bucket != "week" {
		httpx.InvalidParam(w, "bucket", "bucket must be day or week")
		return
	}
	from, to, ok := h.window(w, q)
	if !ok {
		return
	}
	f, ok := h.resolve(w, r, q)
	if !ok {
		return
	}
	res, err := h.d.Store.FlowMetrics(r.Context(), f.realm, postgres.FlowFilter{FinalStates: h.d.FinalStates,
		Teams: f.teams, Team: f.team, Repo: f.repo, Developer: f.developer,
		From: from, To: to, GroupBy: groupBy, Bucket: bucket})
	if err != nil {
		h.queryError(w, "/v1/metrics/flow", err)
		return
	}
	groups := []map[string]any{}
	for _, key := range groupKeys(res.Groups) {
		g := members(rowsOf(res.Groups, key), true)
		g["key"] = key
		groups = append(groups, g)
	}
	buckets := []map[string]any{}
	if bucket != "" {
		for _, b := range bucketSpans(from, to, bucket) {
			m := members(rowsOf(res.Buckets, b.key.Format(bucketKey)), false)
			m["start"], m["end"] = b.start.Format(time.RFC3339), b.end.Format(time.RFC3339)
			buckets = append(buckets, m)
		}
	}
	httpx.JSONWithETag(w, r, map[string]any{
		"window":  map[string]any{"from": from.Format(time.RFC3339), "to": to.Format(time.RFC3339)},
		"total":   members(rowsOf(res.Total, ""), true),
		"groups":  groups,
		"buckets": buckets,
	})
}

func (h *handler) states(w http.ResponseWriter, r *http.Request) {
	q, ok := httpx.Query(w, r, "team", "repo", "developer")
	if !ok || !params(w, q) {
		return
	}
	f, ok := h.resolve(w, r, q)
	if !ok {
		return
	}
	now := h.d.Now().UTC().Truncate(time.Second)
	ages, err := h.d.Store.OpenStateAges(r.Context(), f.realm, postgres.StateFilter{
		Teams: f.teams, Team: f.team, Repo: f.repo, Developer: f.developer}, now, h.d.FinalStates.IsFinal)
	if err != nil {
		h.queryError(w, "/v1/metrics/flow/states", err)
		return
	}
	states := make([]map[string]any, 0, len(ages))
	for _, a := range ages {
		states = append(states, map[string]any{"state": a.State, "count": a.Count,
			"age": map[string]any{"p50": a.P50, "p85": a.P85, "p95": a.P95, "max": a.Max}})
	}
	httpx.JSONWithETag(w, r, map[string]any{"generatedAt": now.Format(time.RFC3339), "states": states})
}
