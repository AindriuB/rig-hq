// Package joinapi serves POST /v1/join-requests: a pending request to join a
// team, recorded for the token's own subject. It never grants membership.
package joinapi

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"regexp"
	"strings"

	"github.com/AindriuB/rig-hq/internal/api"
	"github.com/AindriuB/rig-hq/internal/auth"
	"github.com/AindriuB/rig-hq/internal/httpx"
	"github.com/AindriuB/rig-hq/internal/store/postgres"
	"github.com/AindriuB/rig-hq/internal/teamname"
)

// MaxBody is the largest accepted request body.
const MaxBody = 4 << 10

// Store is the part of the Postgres store the handler needs.
type Store interface {
	RequestJoin(ctx context.Context, realm int64, in postgres.JoinInput) (postgres.JoinRequest, error)
}

// Deps are the handler's dependencies.
type Deps struct {
	Store Store
	Log   *slog.Logger
}

// Routes returns the join request route.
func Routes(d Deps) []api.Route {
	h := &handler{d}
	return []api.Route{{Pattern: "POST /v1/join-requests",
		Handler: auth.RequireScope(auth.ScopeTeamsJoin, http.HandlerFunc(h.join))}}
}

type handler struct{ d Deps }

type body struct {
	Team string `json:"team"`
}

func invalid(w http.ResponseWriter, field, detail string) {
	httpx.Problem(w, http.StatusUnprocessableEntity, "INVALID_JOIN_REQUEST", detail, map[string]any{"field": field})
}

func (h *handler) join(w http.ResponseWriter, r *http.Request) {
	var b body
	const shape = "body must be a JSON object with only a team field, at most 4 KiB"
	switch err := httpx.DecodeBody(w, r, MaxBody, false, &b); {
	case err == nil:
	case errors.Is(err, httpx.ErrBodyTrailing):
		invalid(w, "body", "body must be a single JSON object")
		return
	case errors.Is(err, httpx.ErrBodyShape):
		field := "body"
		if k, ok := httpx.UnknownKey(err); ok {
			field = k
		}
		invalid(w, field, shape)
		return
	default: // ErrBodyUnreadable, ErrBodyShape
		invalid(w, "body", shape)
		return
	}
	if teamname.Valid(b.Team) != nil {
		invalid(w, "team", "team is not a valid team name")
		return
	}
	p, _ := auth.FromContext(r.Context())
	j, err := h.d.Store.RequestJoin(r.Context(), p.RealmID, postgres.JoinInput{Team: b.Team, Subject: p.Subject, TokenID: p.TokenID})
	if errors.Is(err, postgres.ErrNotFound) {
		httpx.Problem(w, http.StatusNotFound, "TEAM_NOT_FOUND", "team not found", nil)
		return
	}
	if err != nil {
		httpx.StoreError(w, h.d.Log, err)
		return
	}
	if j.Outcome == postgres.JoinOutcomeMember {
		httpx.JSON(w, http.StatusOK, map[string]any{"state": "member", "team": b.Team})
		return
	}
	httpx.JSON(w, http.StatusAccepted, map[string]any{
		"state": "pending", "team": j.Team, "id": j.ID, "requested_at": j.RequestedAt,
		"approve_command": command("approve", j.Team, p.Subject),
		"reject_command":  command("reject", j.Team, p.Subject),
	})
}

var safe = regexp.MustCompile(`^[A-Za-z0-9@._+:-]+$`)

func command(verb, team, subject string) string {
	if !safe.MatchString(subject) {
		subject = "'" + strings.ReplaceAll(subject, "'", `'\''`) + "'"
	}
	return "rig-hq admin join " + verb + " " + team + " " + subject
}
