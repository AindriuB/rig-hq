// Package noticeapi serves the notice publish, inbox and ack routes. Notices
// are advisory: nothing here writes events or task state.
package noticeapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/AindriuB/rig-hq/internal/access"
	"github.com/AindriuB/rig-hq/internal/admin"
	"github.com/AindriuB/rig-hq/internal/api"
	"github.com/AindriuB/rig-hq/internal/auth"
	"github.com/AindriuB/rig-hq/internal/httpx"
	"github.com/AindriuB/rig-hq/internal/repokey"
	"github.com/AindriuB/rig-hq/internal/store/postgres"
)

const (
	maxPublishBody = 64 << 10
	maxAckBody     = 4 << 10
	maxTitle       = 200
	maxBody        = 8 << 10
	maxAudience    = 20
	maxSubject     = 200
	defaultLimit   = 100
	maxLimit       = 500
)

// Store is the part of the Postgres store the handlers need.
type Store interface {
	TeamsOf(ctx context.Context, realm int64, subject string) ([]string, error)
	PublishNotice(ctx context.Context, realm int64, in postgres.NoticeInput) (postgres.Notice, error)
	ListNotices(ctx context.Context, realm int64, teams []string, subject string, since int64, limit int) ([]postgres.Notice, error)
	AckNotice(ctx context.Context, realm int64, id string, teams []string, in postgres.AckInput) (postgres.Ack, bool, error)
}

// Deps are the handlers' dependencies.
type Deps struct {
	Store Store
	Log   *slog.Logger
}

// Routes returns the three notice routes.
func Routes(d Deps) []api.Route {
	h := &handler{d}
	return []api.Route{
		{Pattern: "POST /v1/notices", Handler: auth.RequireScope(auth.ScopeNoticesWrite, http.HandlerFunc(h.publish))},
		{Pattern: "GET /v1/notices", Handler: auth.RequireScope(auth.ScopeRead, http.HandlerFunc(h.inbox))},
		{Pattern: "POST /v1/notices/{id}/ack", Handler: auth.RequireScope(auth.ScopeNoticesWrite, http.HandlerFunc(h.ack))},
	}
}

type handler struct{ d Deps }

type publishReq struct {
	Audience []string `json:"audience"`
	Title    string   `json:"title"`
	Body     string   `json:"body"`
	Subject  struct {
		Repo       string `json:"repo"`
		Dependency string `json:"dependency"`
		Version    string `json:"version"`
		Task       string `json:"task"`
	} `json:"subject"`
}

// decode reads at most max bytes of JSON into v, rejecting unknown fields and
// trailing data. An empty body is accepted when allowEmpty.
func decode(r *http.Request, w http.ResponseWriter, max int64, allowEmpty bool, v any) error {
	b, err := io.ReadAll(http.MaxBytesReader(w, r.Body, max))
	if err != nil {
		return errors.New("body unreadable or too large")
	}
	if allowEmpty && len(bytes.TrimSpace(b)) == 0 {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return errors.New("body is not a valid JSON object of the expected shape")
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return errors.New("trailing data after body")
	}
	return nil
}

func noControl(s string) bool {
	return utf8.ValidString(s) && !slices.ContainsFunc([]rune(s), unicode.IsControl)
}

// resolveAudience is the interim sender rule: the sender must belong to a
// team; an empty audience means the sender's only team.
func resolveAudience(sender, requested []string) ([]string, string, string) {
	if len(sender) == 0 {
		return nil, "NOT_A_TEAM_MEMBER", "sender is not a member of any team"
	}
	if len(requested) > 0 {
		return requested, "", ""
	}
	if len(sender) > 1 {
		return nil, "AUDIENCE_REQUIRED", "audience is required when the sender is in several teams"
	}
	return sender, "", ""
}

func invalid(w http.ResponseWriter, code, detail string) {
	httpx.Problem(w, http.StatusUnprocessableEntity, code, detail, nil)
}

func (h *handler) publish(w http.ResponseWriter, r *http.Request) {
	p, _ := auth.FromContext(r.Context())
	var req publishReq
	if err := decode(r, w, maxPublishBody, false, &req); err != nil {
		invalid(w, "INVALID_NOTICE", err.Error())
		return
	}
	sub := req.Subject
	switch {
	case req.Title == "" || len(req.Title) > maxTitle || !noControl(req.Title):
		invalid(w, "INVALID_NOTICE", "title must be 1-200 bytes with no control characters")
		return
	case len(req.Body) > maxBody || !utf8.ValidString(req.Body):
		invalid(w, "INVALID_NOTICE", "body must be valid UTF-8 of at most 8 KiB")
		return
	case len(req.Audience) > maxAudience:
		invalid(w, "INVALID_NOTICE", "audience has more than 20 teams")
		return
	}
	for _, t := range req.Audience {
		if err := admin.ValidTeamName(t); err != nil {
			invalid(w, "INVALID_NOTICE", err.Error())
			return
		}
	}
	for _, s := range []string{sub.Repo, sub.Dependency, sub.Version, sub.Task} {
		if len(s) > maxSubject || !noControl(s) {
			invalid(w, "INVALID_NOTICE", "subject fields must be at most 200 bytes with no control characters")
			return
		}
	}
	if sub.Repo != "" {
		if err := repokey.Valid(sub.Repo); err != nil {
			invalid(w, "INVALID_NOTICE", "subject.repo: "+err.Error())
			return
		}
	}
	mine, err := h.d.Store.TeamsOf(r.Context(), p.RealmID, p.Subject)
	if err != nil {
		httpx.StoreError(w, h.d.Log, err)
		return
	}
	aud, code, detail := resolveAudience(mine, req.Audience)
	switch code {
	case "NOT_A_TEAM_MEMBER":
		httpx.Problem(w, http.StatusForbidden, code, detail, nil)
		return
	case "AUDIENCE_REQUIRED":
		invalid(w, code, detail)
		return
	}
	n, err := h.d.Store.PublishNotice(r.Context(), p.RealmID, postgres.NoticeInput{
		Sender: p.Subject, TokenID: p.TokenID, Title: req.Title, Body: req.Body,
		SubjectRepo: sub.Repo, SubjectDependency: sub.Dependency, SubjectVersion: sub.Version, SubjectTask: sub.Task,
		Audience: aud,
	})
	if errors.Is(err, postgres.ErrUnknownTeam) {
		invalid(w, "UNKNOWN_TEAM", "audience names a team that does not exist")
		return
	}
	if err != nil {
		httpx.StoreError(w, h.d.Log, err)
		return
	}
	httpx.JSON(w, http.StatusCreated, map[string]any{"id": n.ID, "pos": n.Pos, "created_at": n.CreatedAt.UTC().Format(time.RFC3339Nano)})
}

func (h *handler) scope(w http.ResponseWriter, r *http.Request) (auth.Principal, access.Scope, bool) {
	p, _ := auth.FromContext(r.Context())
	sc, err := access.Resolve(r.Context(), h.d.Store.TeamsOf, p)
	if err != nil {
		httpx.StoreError(w, h.d.Log, err)
		return p, sc, false
	}
	return p, sc, true
}

func (h *handler) inbox(w http.ResponseWriter, r *http.Request) {
	q, ok := httpx.Query(w, r, "since", "limit")
	if !ok {
		return
	}
	var since int64
	if q.Has("since") {
		var err error
		if since, err = strconv.ParseInt(q.Get("since"), 10, 64); err != nil || since < 0 {
			httpx.InvalidParam(w, "since", "since must be a non-negative integer")
			return
		}
	}
	limit, ok := httpx.Limit(w, q, defaultLimit, maxLimit)
	if !ok {
		return
	}
	p, sc, ok := h.scope(w, r)
	if !ok {
		return
	}
	ns, err := h.d.Store.ListNotices(r.Context(), p.RealmID, sc.TeamFilter(), p.Subject, since, limit)
	if err != nil {
		httpx.StoreError(w, h.d.Log, err)
		return
	}
	items := make([]map[string]any, 0, len(ns))
	next := since
	for _, n := range ns {
		subj := map[string]any{}
		for k, v := range map[string]string{"repo": n.SubjectRepo, "dependency": n.SubjectDependency,
			"version": n.SubjectVersion, "task": n.SubjectTask} {
			if v != "" {
				subj[k] = v
			}
		}
		aud := n.Audience
		if aud == nil {
			aud = []string{}
		}
		var acked any
		if n.AckedAt != nil {
			acked = n.AckedAt.UTC().Format(time.RFC3339Nano)
		}
		items = append(items, map[string]any{"id": n.ID, "pos": n.Pos, "sender": n.Sender,
			"created_at": n.CreatedAt.UTC().Format(time.RFC3339Nano), "title": n.Title, "body": n.Body, "subject": subj,
			"audience": aud, "acked_at": acked})
		next = n.Pos
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"items": items, "next_since": next})
}

func (h *handler) ack(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Task string `json:"task"`
	}
	if err := decode(r, w, maxAckBody, true, &req); err != nil {
		invalid(w, "INVALID_ACK", err.Error())
		return
	}
	if len(req.Task) > maxAckBody || !noControl(req.Task) {
		invalid(w, "INVALID_ACK", "task must be at most 4 KiB with no control characters")
		return
	}
	p, sc, ok := h.scope(w, r)
	if !ok {
		return
	}
	a, created, err := h.d.Store.AckNotice(r.Context(), p.RealmID, r.PathValue("id"), sc.TeamFilter(),
		postgres.AckInput{Subject: p.Subject, TokenID: p.TokenID, Task: req.Task})
	if errors.Is(err, postgres.ErrNotFound) {
		httpx.Problem(w, http.StatusNotFound, "NOT_FOUND", "not found", nil)
		return
	}
	if err != nil {
		httpx.StoreError(w, h.d.Log, err)
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	var task any
	if a.Task != "" {
		task = a.Task
	}
	httpx.JSON(w, status, map[string]any{"id": a.NoticeID, "acked_at": a.AckedAt.UTC().Format(time.RFC3339Nano), "task": task})
}
