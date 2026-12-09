// Package meapi serves GET /v1/me (who the caller is, its teams and pending
// join requests, and optionally a repo's visibility) and POST
// /v1/repo-registrations (map a repo to a team, or record a request).
package meapi

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/AindriuB/rig-hq/internal/access"
	"github.com/AindriuB/rig-hq/internal/api"
	"github.com/AindriuB/rig-hq/internal/auth"
	"github.com/AindriuB/rig-hq/internal/httpx"
	"github.com/AindriuB/rig-hq/internal/repokey"
	"github.com/AindriuB/rig-hq/internal/store/postgres"
	"github.com/AindriuB/rig-hq/internal/teamname"
)

// MaxBody is the largest accepted registration body.
const MaxBody = 4 << 10

// Store is the part of the Postgres store the handlers need.
type Store interface {
	TeamsOf(ctx context.Context, realm int64, subject string) ([]string, error)
	RepoVisibility(ctx context.Context, realm int64, repoKey, subject string, teams []string) (postgres.Visibility, error)
	PendingJoinRequests(ctx context.Context, realm int64, subject string) ([]postgres.JoinRequest, error)
	RegisterRepo(ctx context.Context, realm int64, in postgres.RegisterInput) (postgres.Registration, error)
}

// Deps are the handlers' dependencies.
type Deps struct {
	Store Store
	Log   *slog.Logger
	// UIURL is the Rig UI base address; empty omits ui_url from /v1/me.
	UIURL string
}

// Routes returns the two routes.
func Routes(d Deps) []api.Route {
	h := &handler{d}
	return []api.Route{
		{Pattern: "GET /v1/me", Handler: auth.RequireScope(auth.ScopeRead, http.HandlerFunc(h.me))},
		{Pattern: "POST /v1/repo-registrations", Handler: auth.RequireScope(auth.ScopeReposRegister, http.HandlerFunc(h.register))},
	}
}

type handler struct{ d Deps }

func nz(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

func (h *handler) me(w http.ResponseWriter, r *http.Request) {
	p, _ := auth.FromContext(r.Context())
	if p.Subject == "" { // an empty subject would list every subject's join requests
		httpx.Problem(w, http.StatusForbidden, "INVALID_PRINCIPAL", "principal subject is not usable", nil)
		return
	}
	q, ok := httpx.Query(w, r, "repo")
	if !ok {
		return
	}
	key := q.Get("repo")
	if q.Has("repo") {
		if err := repokey.Valid(key); err != nil {
			httpx.InvalidParam(w, "repo", err.Error())
			return
		}
	}
	ctx := r.Context()
	sc, err := access.Resolve(ctx, h.d.Store.TeamsOf, p)
	if err != nil {
		httpx.StoreError(w, h.d.Log, err)
		return
	}
	teams, err := h.d.Store.TeamsOf(ctx, p.RealmID, p.Subject)
	if err != nil {
		httpx.StoreError(w, h.d.Log, err)
		return
	}
	teams = nz(slices.Sorted(slices.Values(teams)))
	pend, err := h.d.Store.PendingJoinRequests(ctx, p.RealmID, p.Subject)
	if err != nil {
		httpx.StoreError(w, h.d.Log, err)
		return
	}
	jr := make([]map[string]any, 0, len(pend)) // the store returns them ordered by team
	for _, j := range pend {
		jr = append(jr, map[string]any{"id": j.ID, "team": j.Team, "requested_at": j.RequestedAt})
	}
	out := map[string]any{
		"subject": p.Subject, "realm": p.RealmID, "mode": p.Mode,
		"scopes": nz(slices.Sorted(slices.Values(p.Scopes))), "teams": teams, "join_requests": jr,
	}
	if q.Has("repo") {
		v, err := h.d.Store.RepoVisibility(ctx, p.RealmID, key, p.Subject, sc.TeamFilter())
		if err != nil {
			httpx.StoreError(w, h.d.Log, err)
			return
		}
		var pending any
		if v.PendingTeam != "" {
			pending = v.PendingTeam
		}
		out["repo"] = map[string]any{"key": key, "state": v.State, "teams": nz(v.Teams), "pending_team": pending}
		if h.d.UIURL != "" {
			out["ui_url"] = strings.TrimRight(h.d.UIURL, "/") + "/?repo=" + url.QueryEscape(key)
		}
	}
	httpx.JSON(w, http.StatusOK, out)
}

type regBody struct {
	Repo string `json:"repo"`
	Team string `json:"team"`
}

func invalid(w http.ResponseWriter, detail string, ext map[string]any) {
	httpx.Problem(w, http.StatusUnprocessableEntity, "INVALID_REGISTRATION", detail, ext)
}

func (h *handler) register(w http.ResponseWriter, r *http.Request) {
	var b regBody
	if err := httpx.DecodeBody(w, r, MaxBody, false, &b); err != nil {
		switch {
		case errors.Is(err, httpx.ErrBodyUnreadable):
			invalid(w, "body unreadable or over 4 KiB", nil)
		case errors.Is(err, httpx.ErrBodyShape):
			var ext map[string]any
			if k, ok := httpx.UnknownKey(err); ok {
				ext = map[string]any{"field": k}
			}
			invalid(w, "body must be one JSON object with only repo and team", ext)
		case errors.Is(err, httpx.ErrBodyTrailing):
			invalid(w, "body must be one JSON object with only repo and team", nil)
		default:
			httpx.StoreError(w, h.d.Log, err)
		}
		return
	}
	if err := repokey.Valid(b.Repo); err != nil {
		invalid(w, "repo: "+err.Error(), nil)
		return
	}
	if err := teamname.Valid(b.Team); err != nil {
		invalid(w, "team: "+err.Error(), nil)
		return
	}
	p, _ := auth.FromContext(r.Context())
	in := postgres.RegisterInput{Team: b.Team, RepoKey: b.Repo, Subject: p.Subject}
	if p.TokenID != "" {
		in.TokenID = &p.TokenID
	}
	reg, err := h.d.Store.RegisterRepo(r.Context(), p.RealmID, in)
	if errors.Is(err, postgres.ErrNotFound) {
		httpx.Problem(w, http.StatusNotFound, "TEAM_NOT_FOUND", "team not found", nil)
		return
	}
	if err != nil {
		httpx.StoreError(w, h.d.Log, err)
		return
	}
	body := map[string]any{"state": reg.Outcome, "repo": b.Repo, "team": b.Team}
	switch reg.Outcome {
	case postgres.OutcomeMapped:
		body["id"] = reg.ID
		httpx.JSON(w, http.StatusCreated, body)
	case postgres.OutcomePending:
		body["id"] = reg.ID
		body["approve_command"] = "rig-hq admin repo approve " + shQuote(b.Team) + " " + shQuote(b.Repo)
		httpx.JSON(w, http.StatusAccepted, body)
	case postgres.OutcomeAlreadyMapped:
		body["state"] = postgres.OutcomeMapped
		httpx.JSON(w, http.StatusOK, body)
	default:
		h.d.Log.Error("unknown register outcome", "outcome", reg.Outcome)
		httpx.Problem(w, http.StatusInternalServerError, "INTERNAL", "internal error", nil)
	}
}

// shQuote wraps s in single quotes for a POSIX shell. It writes each single
// quote in s as these four characters (a code block, because gofmt rewrites two
// quotes in a row in prose):
//
//	'\''
func shQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
