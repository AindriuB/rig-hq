// Package topicapi serves the topic list and the subscribe and unsubscribe
// routes for the caller and for a team the caller belongs to.
package topicapi

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"time"

	"github.com/AindriuB/rig-hq/internal/api"
	"github.com/AindriuB/rig-hq/internal/auth"
	"github.com/AindriuB/rig-hq/internal/httpx"
	"github.com/AindriuB/rig-hq/internal/store/postgres"
	"github.com/AindriuB/rig-hq/internal/topicname"
)

// Store is the part of the Postgres store the handlers need.
type Store interface {
	TeamsOf(ctx context.Context, realm int64, subject string) ([]string, error)
	ListTopics(ctx context.Context, realm int64, subject string, teams []string) ([]postgres.Topic, error)
	SubscribeSelf(ctx context.Context, realm int64, topic, subject string) error
	UnsubscribeSelf(ctx context.Context, realm int64, topic, subject string) error
	SubscribeTeam(ctx context.Context, realm int64, team, topic, by string) error
	UnsubscribeTeam(ctx context.Context, realm int64, team, topic string) error
}

// Deps are the handlers' dependencies.
type Deps struct {
	Store Store
	Log   *slog.Logger
}

// Routes returns the five topic routes.
func Routes(d Deps) []api.Route {
	h := &handler{d}
	w := func(f http.HandlerFunc) http.Handler { return auth.RequireScope(auth.ScopeNoticesWrite, f) }
	return []api.Route{
		{Pattern: "GET /v1/topics", Handler: auth.RequireScope(auth.ScopeRead, http.HandlerFunc(h.list))},
		{Pattern: "PUT /v1/me/topics/{name...}", Handler: w(h.self(true))},
		{Pattern: "DELETE /v1/me/topics/{name...}", Handler: w(h.self(false))},
		{Pattern: "PUT /v1/teams/{team}/topics/{name...}", Handler: w(h.team(true))},
		{Pattern: "DELETE /v1/teams/{team}/topics/{name...}", Handler: w(h.team(false))},
	}
}

type handler struct{ d Deps }

func unknownTopic(w http.ResponseWriter) {
	httpx.Problem(w, http.StatusNotFound, "UNKNOWN_TOPIC", "no such topic", nil)
}

// notMember is the one 403 for "not a member" and "no such team".
func notMember(w http.ResponseWriter) {
	httpx.Problem(w, http.StatusForbidden, "NOT_A_TEAM_MEMBER", "not a member of the addressed team", nil)
}

func (h *handler) done(w http.ResponseWriter, err error) {
	switch {
	case err == nil:
		w.WriteHeader(http.StatusNoContent)
	case errors.Is(err, postgres.ErrUnknownTopic):
		unknownTopic(w)
	default:
		httpx.StoreError(w, h.d.Log, err)
	}
}

type topicItem struct {
	Name       string `json:"name"`
	CreatedAt  string `json:"created_at"`
	Subscribed struct {
		Self  bool     `json:"self"`
		Teams []string `json:"teams"`
	} `json:"subscribed"`
}

func (h *handler) list(w http.ResponseWriter, r *http.Request) {
	p, _ := auth.FromContext(r.Context())
	teams, err := h.d.Store.TeamsOf(r.Context(), p.RealmID, p.Subject)
	if err != nil {
		httpx.StoreError(w, h.d.Log, err)
		return
	}
	ts, err := h.d.Store.ListTopics(r.Context(), p.RealmID, p.Subject, teams)
	if err != nil {
		httpx.StoreError(w, h.d.Log, err)
		return
	}
	items := make([]topicItem, 0, len(ts))
	for _, t := range ts {
		it := topicItem{Name: t.Name, CreatedAt: t.CreatedAt.UTC().Format(time.RFC3339Nano)}
		it.Subscribed.Self = t.Self
		it.Subscribed.Teams = t.Teams
		if it.Subscribed.Teams == nil {
			it.Subscribed.Teams = []string{}
		}
		items = append(items, it)
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"items": items})
}

func (h *handler) self(sub bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		p, _ := auth.FromContext(r.Context())
		name := r.PathValue("name")
		if topicname.Valid(name) != nil {
			unknownTopic(w)
			return
		}
		var err error
		if sub {
			err = h.d.Store.SubscribeSelf(r.Context(), p.RealmID, name, p.Subject)
		} else {
			err = h.d.Store.UnsubscribeSelf(r.Context(), p.RealmID, name, p.Subject)
		}
		h.done(w, err)
	}
}

func (h *handler) team(sub bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		p, _ := auth.FromContext(r.Context())
		team, name := r.PathValue("team"), r.PathValue("name")
		teams, err := h.d.Store.TeamsOf(r.Context(), p.RealmID, p.Subject)
		if err != nil {
			httpx.StoreError(w, h.d.Log, err)
			return
		}
		if !slices.Contains(teams, team) {
			notMember(w)
			return
		}
		if topicname.Valid(name) != nil {
			unknownTopic(w)
			return
		}
		if sub {
			err = h.d.Store.SubscribeTeam(r.Context(), p.RealmID, team, name, p.Subject)
		} else {
			err = h.d.Store.UnsubscribeTeam(r.Context(), p.RealmID, team, name)
		}
		if errors.Is(err, postgres.ErrNotFound) { // team deleted after the TeamsOf check
			notMember(w)
			return
		}
		h.done(w, err)
	}
}
