// Package meapi serves GET /v1/me (who the caller is, its teams and pending
// join requests, and optionally a repo's visibility) and POST
// /v1/repo-registrations (map a repo to a team, or record a request).
package meapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"

	"github.com/AindriuB/rig-hq/internal/access"
	"github.com/AindriuB/rig-hq/internal/admin"
	"github.com/AindriuB/rig-hq/internal/api"
	"github.com/AindriuB/rig-hq/internal/auth"
	"github.com/AindriuB/rig-hq/internal/httpx"
	"github.com/AindriuB/rig-hq/internal/repokey"
	"github.com/AindriuB/rig-hq/internal/store/postgres"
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
	p, _ := auth.FromContext(r.Context())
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
	jr := make([]map[string]any, 0, len(pend))
	for _, j := range pend {
		jr = append(jr, map[string]any{"id": j.ID, "team": j.Team, "requested_at": j.RequestedAt})
	}
	slices.SortStableFunc(jr, func(a, b map[string]any) int {
		return compareStr(a["team"].(string), b["team"].(string))
	})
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
	}
	httpx.JSON(w, http.StatusOK, out)
}

func compareStr(a, b string) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

type regBody struct {
	Repo string `json:"repo"`
	Team string `json:"team"`
}

// atEOF reports whether nothing but whitespace follows the decoded value;
// dec.More() misses a stray } or ].
func atEOF(dec *json.Decoder) bool {
	_, err := dec.Token()
	return err == io.EOF
}

func invalid(w http.ResponseWriter, detail string) {
	httpx.Problem(w, http.StatusUnprocessableEntity, "INVALID_REGISTRATION", detail, nil)
}

func (h *handler) register(w http.ResponseWriter, r *http.Request) {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, MaxBody))
	if err != nil {
		invalid(w, "body unreadable or over 4 KiB")
		return
	}
	var b regBody
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&b); err != nil || !atEOF(dec) {
		invalid(w, "body must be one JSON object with only repo and team")
		return
	}
	if err := repokey.Valid(b.Repo); err != nil {
		invalid(w, "repo: "+err.Error())
		return
	}
	if err := admin.ValidTeamName(b.Team); err != nil {
		invalid(w, "team: "+err.Error())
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
	default: // already mapped
		body["state"] = postgres.OutcomeMapped
		httpx.JSON(w, http.StatusOK, body)
	}
}

// shQuote wraps s in single quotes for a POSIX shell, writing each ' as '\”.
func shQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
