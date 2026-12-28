// Package tasksapi serves the task read endpoints: the list, one task with
// its children, and a task's raw events.
package tasksapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/AindriuB/rig-hq/internal/access"
	"github.com/AindriuB/rig-hq/internal/api"
	"github.com/AindriuB/rig-hq/internal/auth"
	"github.com/AindriuB/rig-hq/internal/config"
	"github.com/AindriuB/rig-hq/internal/httpx"
	"github.com/AindriuB/rig-hq/internal/projection"
	"github.com/AindriuB/rig-hq/internal/reviewhead"
	"github.com/AindriuB/rig-hq/internal/store/postgres"
	"github.com/AindriuB/rig-hq/internal/workflowcheck"
)

// Store is the part of the Postgres store the task read endpoints need.
type Store interface {
	TeamsOf(ctx context.Context, realm int64, subject string) ([]string, error)
	ReadOverview(context.Context, int64, postgres.OverviewFilter) (postgres.Overview, error)
	ReadFlow(context.Context, int64, postgres.FlowReadFilter) (postgres.Flow, error)
	ListTasks(ctx context.Context, realm int64, f postgres.TaskFilter) ([]postgres.TaskRow, error)
	TasksByID(ctx context.Context, realm int64, teams []string, id, repo string) ([]postgres.TaskRow, error)
	ChildTasks(ctx context.Context, realm int64, teams []string, repo, parent string) ([]postgres.TaskRow, error)
	TaskEventsRaw(ctx context.Context, realm int64, repo, task string, afterSeq int, afterID string, limit int) ([]json.RawMessage, error)
}

// Deps are the handlers' dependencies.
type Deps struct {
	Store       Store
	Log         *slog.Logger
	FinalStates config.FinalStates
}

// Routes returns the task read routes.
func Routes(d Deps) []api.Route {
	h := &handler{d}
	wrap := func(f http.HandlerFunc) http.Handler { return auth.RequireScope(auth.ScopeRead, f) }
	return []api.Route{
		{Pattern: "GET /v1/flow", Handler: wrap(h.flow)},
		{Pattern: "GET /v1/overview", Handler: wrap(h.overview)},
		{Pattern: "GET /v1/tasks", Handler: wrap(h.list)},
		{Pattern: "GET /v1/tasks/{id}", Handler: wrap(h.detail)},
		{Pattern: "GET /v1/tasks/{id}/events", Handler: wrap(h.events)},
	}
}

type handler struct{ d Deps }

type workflow struct {
	Name    string `json:"name"`
	Version int    `json:"version"`
}

type coordinates struct {
	Developer   string  `json:"developer"`
	Environment *string `json:"environment"`
}

type attention struct {
	Head            string                   `json:"head,omitempty"`
	HeadObservedAt  *time.Time               `json:"headObservedAt,omitempty"`
	HeadExpiresAt   *time.Time               `json:"headExpiresAt,omitempty"`
	Freshness       string                   `json:"freshness"`
	V               int                      `json:"v"`
	State           string                   `json:"state"`
	Status          string                   `json:"status"`
	Reason          string                   `json:"reason"`
	WaitingOn       string                   `json:"waitingOn"`
	WaitingOnViewer bool                     `json:"waitingOnViewer"`
	WaitingSince    time.Time                `json:"waitingSince"`
	ReviewRevision  string                   `json:"reviewRevision"`
	Checks          []projection.ReviewCheck `json:"checks,omitempty"`
}

type summary struct {
	Guidance       *workflowcheck.Guidance `json:"guidance,omitempty"`
	Attention      *attention              `json:"attention,omitempty"`
	ID             string                  `json:"id"`
	Repo           string                  `json:"repo"`
	Short          string                  `json:"short"`
	Slug           string                  `json:"slug"`
	Title          string                  `json:"title"`
	State          string                  `json:"state"`
	StateEnteredAt *time.Time              `json:"stateEnteredAt"`
	Previous       string                  `json:"previous"`
	Workflow       workflow                `json:"workflow"`
	Parent         *string                 `json:"parent"`
	External       *string                 `json:"external"`
	PR             *int                    `json:"pr"`
	OpenFindings   int                     `json:"openFindings"`
	OpenBlocking   int                     `json:"openBlocking"`
	Rounds         int                     `json:"rounds"`
	Developers     []string                `json:"developers"`
	Coordinates    coordinates             `json:"coordinates"`
	Environments   []string                `json:"environments"`
	Created        time.Time               `json:"created"`
	Updated        time.Time               `json:"updated"`
	IngestedAt     time.Time               `json:"ingestedAt"`
	Href           string                  `json:"href"`
	*flowStatus
}

func taskHref(id, repo string) string {
	return "/v1/tasks/" + url.PathEscape(id) + "?repo=" + url.QueryEscape(repo)
}

func toSummary(r postgres.TaskRow, viewer string) summary {
	return summaryAt(r, viewer, time.Now())
}

func summaryAt(r postgres.TaskRow, viewer string, at time.Time) summary {
	s := summary{
		ID: r.TaskID, Repo: r.RepoKey, Short: r.Short, Slug: r.Slug, Title: r.Title, State: r.State,
		StateEnteredAt: r.StateEnteredAt, Previous: r.Previous, Workflow: workflow{r.WorkflowName, r.WorkflowVersion},
		OpenFindings: r.OpenFindings, OpenBlocking: r.OpenBlocking, Rounds: r.Rounds,
		Developers: r.Developers, Created: r.Created, Updated: r.Updated, IngestedAt: r.IngestedAt,
		Href:         taskHref(r.TaskID, r.RepoKey),
		Coordinates:  coordinates{r.CoordDeveloper, r.CoordEnvironment},
		Environments: r.Environments,
	}
	if len(r.WorkflowCheck) > 0 {
		var o workflowcheck.Observation
		var doc struct{ Task struct{ Skipped int } }
		if json.Unmarshal(r.WorkflowCheck, &o) == nil && o.Valid(at) && o.State == r.State && o.Task == r.TaskID && json.Unmarshal(r.Doc, &doc) == nil && doc.Task.Skipped == 0 {
			g := o.Guidance()
			s.Guidance = &g
		}
	}
	// Compute the viewer flag after applying task visibility, never in the shared projection.
	if bytes.Contains(r.Doc, []byte(`"review"`)) {
		var doc struct{ Review *projection.Review }
		if json.Unmarshal(r.Doc, &doc) == nil && doc.Review != nil {
			req := doc.Review
			s.Attention = &attention{V: 1, State: r.State, Status: "waiting", Reason: "Review requested",
				WaitingOn: req.Subject, WaitingOnViewer: viewer != "" && viewer == req.Subject, WaitingSince: req.Since, ReviewRevision: req.Revision, Checks: req.Checks, Freshness: "unknown"}
			if req.EventID != "" && req.EventID == r.ReviewEventID && r.ReviewObservedAt != nil && r.ReviewHead != "" {
				expires := r.ReviewObservedAt.Add(reviewhead.TTL)
				if at.Before(expires) {
					a := s.Attention
					a.Head, a.HeadObservedAt, a.HeadExpiresAt = r.ReviewHead, r.ReviewObservedAt, &expires
					a.Freshness = "current"
					if a.Head != req.Revision {
						a.Freshness = "stale"
					}
				}
			}
		}
	}
	if s.Environments == nil {
		s.Environments = []string{}
	}
	if s.Developers == nil {
		s.Developers = []string{}
	}
	if r.Parent != "" {
		s.Parent = &r.Parent
	}
	if r.External != "" {
		s.External = &r.External
	}
	if r.PR != 0 {
		s.PR = &r.PR
	}
	if r.Reasons != nil {
		s.addStatus(r)
	}
	return s
}

// scope resolves the caller's team filter; it answers the error itself.
func (h *handler) scope(w http.ResponseWriter, r *http.Request) (auth.Principal, []string, bool) {
	p, _ := auth.FromContext(r.Context())
	sc, err := access.Resolve(r.Context(), h.d.Store.TeamsOf, p)
	if err != nil {
		httpx.StoreError(w, h.d.Log, err)
		return p, nil, false
	}
	return p, sc.TeamFilter(), true
}

func invalidCursor(w http.ResponseWriter) {
	httpx.Problem(w, http.StatusBadRequest, "INVALID_CURSOR", "invalid cursor", map[string]any{"param": "cursor"})
}

// noEmpty answers 400 INVALID_PARAMETER for the first parameter sent with an
// empty value.
func noEmpty(w http.ResponseWriter, q url.Values) bool {
	keys := make([]string, 0, len(q))
	for k := range q {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		for _, v := range q[k] {
			if v == "" {
				httpx.InvalidParam(w, k, k+" must not be empty")
				return false
			}
		}
	}
	return true
}

func (h *handler) list(w http.ResponseWriter, r *http.Request) {
	q, ok := httpx.Query(w, r, "team", "developer", "environment", "address", "repo", "state", "external", "updated_since", "limit", "cursor", "with_checks",
		"status", "reason", "waiting_on", "workflow", "with_status")
	if !ok || !noEmpty(w, q) {
		return
	}
	limit, ok := httpx.Limit(w, q, 50, 200)
	if !ok {
		return
	}
	f := postgres.TaskFilter{
		Team: q.Get("team"), Developer: q.Get("developer"), Repo: q.Get("repo"),
		External: q.Get("external"), States: q["state"], Environment: q.Get("environment"),
		Workflow: q.Get("workflow"), FinalStates: h.d.FinalStates,
	}
	if multiValue(q) {
		f.Repo, f.Developer, f.Repos, f.Developers = "", "", q["repo"], q["developer"]
	}
	if !statusParams(w, q, &f) {
		return
	}
	if q.Has("address") {
		a := q.Get("address")
		if !strings.Contains(a, "@") || !strings.Contains(a, ":") || !strings.Contains(a, "/") {
			httpx.InvalidParam(w, "address", "address must be developer@environment:repo/slug")
			return
		}
		f.Address = a
	}
	if q.Has("with_checks") {
		if q.Get("with_checks") != "true" && q.Get("with_checks") != "false" {
			httpx.InvalidParam(w, "with_checks", "with_checks must be true or false")
			return
		}
		f.WithChecks = q.Get("with_checks") == "true"
	}
	if q.Has("updated_since") {
		t, err := time.Parse(time.RFC3339, q.Get("updated_since"))
		if err != nil {
			httpx.InvalidParam(w, "updated_since", "updated_since must be an RFC 3339 time")
			return
		}
		f.UpdatedSince = t
	}
	if q.Has("cursor") {
		c, err := decodeListCursor(q.Get("cursor"))
		if err != nil {
			invalidCursor(w)
			return
		}
		f.After = &c
	}
	p, teams, ok := h.scope(w, r)
	if !ok {
		return
	}
	f.Teams, f.Viewer = teams, p.Subject
	f.Limit = limit + 1
	rows, err := h.d.Store.ListTasks(r.Context(), p.RealmID, f)
	if err != nil {
		httpx.StoreError(w, h.d.Log, err)
		return
	}
	var next any
	if len(rows) > limit {
		rows = rows[:limit]
		last := rows[limit-1]
		c := encodeListCursor(postgres.TaskCursor{Updated: last.Updated, Repo: last.RepoKey, ID: last.TaskID})
		next = c
		httpx.SetNextLink(w, r, "cursor", c)
	}
	items := make([]summary, len(rows))
	for i, row := range rows {
		items[i] = toSummary(row, p.Subject)
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"items": items, "next": next})
}

// listCursor is postgres.TaskCursor on the wire. A time JSON cannot carry
// travels as Unix microseconds in "um" instead of "u".
type listCursor struct {
	Updated *time.Time `json:"u,omitempty"`
	Repo    string     `json:"r"`
	ID      string     `json:"i"`
	Micros  *int64     `json:"um,omitempty"`
}

func encodeListCursor(c postgres.TaskCursor) string {
	out := listCursor{Repo: c.Repo, ID: c.ID}
	// JSON refuses the year in the time's own zone, so check that and UTC.
	outside := func(y int) bool { return y < 0 || y > 9999 }
	if outside(c.Updated.Year()) || outside(c.Updated.UTC().Year()) {
		us := c.Updated.UnixMicro()
		out.Micros = &us
	} else {
		out.Updated = &c.Updated
	}
	return httpx.EncodeCursor(out)
}

func decodeListCursor(s string) (postgres.TaskCursor, error) {
	var in listCursor
	if err := httpx.DecodeCursor(s, &in); err != nil {
		return postgres.TaskCursor{}, err
	}
	c := postgres.TaskCursor{Repo: in.Repo, ID: in.ID}
	switch {
	case in.Updated != nil && in.Micros != nil:
		return c, errors.New("cursor has two times")
	case in.Updated != nil:
		c.Updated = *in.Updated
	case in.Micros != nil:
		c.Updated = time.UnixMicro(*in.Micros)
	}
	return c, nil
}

// find resolves {id} to one visible task, answering 404 or 300 itself.
func (h *handler) find(w http.ResponseWriter, r *http.Request, repo string, p auth.Principal, teams []string) (postgres.TaskRow, bool) {
	id := r.PathValue("id")
	rows, err := h.d.Store.TasksByID(r.Context(), p.RealmID, teams, id, repo)
	if err != nil {
		httpx.StoreError(w, h.d.Log, err)
		return postgres.TaskRow{}, false
	}
	switch len(rows) {
	case 0:
		httpx.Problem(w, http.StatusNotFound, "TASK_NOT_FOUND", "task not found", nil)
		return postgres.TaskRow{}, false
	case 1:
		return rows[0], true
	}
	choices := make([]map[string]string, len(rows))
	for i, row := range rows {
		choices[i] = map[string]string{"repo": row.RepoKey, "href": taskHref(row.TaskID, row.RepoKey)}
	}
	httpx.Problem(w, http.StatusMultipleChoices, "AMBIGUOUS_TASK",
		"task id exists in several repos; pass repo", map[string]any{"choices": choices})
	return postgres.TaskRow{}, false
}

func (h *handler) detail(w http.ResponseWriter, r *http.Request) {
	q, ok := httpx.Query(w, r, "repo")
	if !ok || !noEmpty(w, q) {
		return
	}
	p, teams, ok := h.scope(w, r)
	if !ok {
		return
	}
	row, ok := h.find(w, r, q.Get("repo"), p, teams)
	if !ok {
		return
	}
	kids, err := h.d.Store.ChildTasks(r.Context(), p.RealmID, teams, row.RepoKey, row.TaskID)
	if err != nil {
		httpx.StoreError(w, h.d.Log, err)
		return
	}
	children := make([]summary, len(kids))
	for i, k := range kids {
		children[i] = toSummary(k, p.Subject)
	}
	var doc struct {
		Task     json.RawMessage `json:"task"`
		Findings json.RawMessage `json:"findings"`
		Notes    json.RawMessage `json:"notes"`
	}
	if err := json.Unmarshal(row.Doc, &doc); err != nil {
		httpx.StoreError(w, h.d.Log, err)
		return
	}
	httpx.JSONWithETag(w, r, struct {
		summary
		Task     json.RawMessage `json:"task"`
		Findings json.RawMessage `json:"findings"`
		Notes    json.RawMessage `json:"notes"`
		Children []summary       `json:"children"`
	}{toSummary(row, p.Subject), doc.Task, doc.Findings, doc.Notes, children})
}

type eventCursor struct {
	Seq int    `json:"s"`
	ID  string `json:"i"`
}

func (h *handler) events(w http.ResponseWriter, r *http.Request) {
	q, ok := httpx.Query(w, r, "repo", "limit", "cursor")
	if !ok || !noEmpty(w, q) {
		return
	}
	limit, ok := httpx.Limit(w, q, 500, 1000)
	if !ok {
		return
	}
	after := eventCursor{Seq: -1}
	if q.Has("cursor") {
		if err := httpx.DecodeCursor(q.Get("cursor"), &after); err != nil {
			invalidCursor(w)
			return
		}
	}
	p, teams, ok := h.scope(w, r)
	if !ok {
		return
	}
	row, ok := h.find(w, r, q.Get("repo"), p, teams)
	if !ok {
		return
	}
	items, err := h.d.Store.TaskEventsRaw(r.Context(), p.RealmID, row.RepoKey, row.TaskID, after.Seq, after.ID, limit+1)
	if err != nil {
		httpx.StoreError(w, h.d.Log, err)
		return
	}
	var next any
	if len(items) > limit {
		items = items[:limit]
		var last struct {
			Seq int    `json:"seq"`
			ID  string `json:"id"`
		}
		if err := json.Unmarshal(items[limit-1], &last); err != nil {
			httpx.StoreError(w, h.d.Log, err)
			return
		}
		c := httpx.EncodeCursor(eventCursor{Seq: last.Seq, ID: last.ID})
		next = c
		httpx.SetNextLink(w, r, "cursor", c)
	}
	nb, err := json.Marshal(next)
	if err != nil {
		httpx.StoreError(w, h.d.Log, err)
		return
	}
	body := append([]byte(`{"items":[`), bytes.Join(rawItems(items), []byte(","))...)
	body = append(body, `],"next":`...)
	body = append(body, nb...)
	body = append(body, "}\n"...)
	httpx.RawJSONWithETag(w, r, http.StatusOK, body)
}

func rawItems(items []json.RawMessage) [][]byte {
	out := make([][]byte, len(items))
	for i, it := range items {
		out[i] = it
	}
	return out
}
