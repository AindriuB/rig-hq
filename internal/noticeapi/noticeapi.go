// Package noticeapi serves the notice publish, inbox and ack routes. Notices
// are advisory: nothing here writes events or task state.
package noticeapi

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/AindriuB/rig-hq/internal/access"
	"github.com/AindriuB/rig-hq/internal/address"
	"github.com/AindriuB/rig-hq/internal/api"
	"github.com/AindriuB/rig-hq/internal/auth"
	"github.com/AindriuB/rig-hq/internal/httpx"
	"github.com/AindriuB/rig-hq/internal/repokey"
	"github.com/AindriuB/rig-hq/internal/store/postgres"
	"github.com/AindriuB/rig-hq/internal/teamname"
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
	AddressSet(ctx context.Context, realm int64, subject string, teams []string) ([]string, error)
	ListNotices(ctx context.Context, realm int64, all bool, addrs, teams []string, subject string, since int64, limit int) ([]postgres.Notice, error)
	ListNoticesAt(ctx context.Context, realm int64, addr string, all bool, teams []string, subject string, since int64, limit int) ([]postgres.Notice, error)
	TopicLive(ctx context.Context, realm int64, name string) (bool, error)
	TeamAddressKnown(ctx context.Context, realm int64, team string) (bool, error)
	AckNotice(ctx context.Context, realm int64, id string, all bool, addrs []string, in postgres.AckInput) (postgres.Ack, bool, error)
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
	To       []string `json:"to"`
	Title    string   `json:"title"`
	Body     string   `json:"body"`
	Subject  struct {
		Repo       string `json:"repo"`
		Dependency string `json:"dependency"`
		Version    string `json:"version"`
		Task       string `json:"task"`
	} `json:"subject"`
}

// decodeDetail maps a DecodeBody sentinel to the detail sent to the client.
func decodeDetail(err error) string {
	switch {
	case errors.Is(err, httpx.ErrBodyUnreadable):
		return "body unreadable or too large"
	case errors.Is(err, httpx.ErrBodyTrailing):
		return "trailing data after body"
	default:
		return "body is not a valid JSON object of the expected shape"
	}
}

func noControl(s string) bool {
	return utf8.ValidString(s) && !slices.ContainsFunc([]rune(s), unicode.IsControl)
}

// notMember is the one 403 for "not a member" and "no such team"; its body must
// not differ between the two.
func notMember(w http.ResponseWriter) {
	httpx.Problem(w, http.StatusForbidden, "NOT_A_TEAM_MEMBER", "not a member of the addressed team", nil)
}

func invalid(w http.ResponseWriter, code, detail string) {
	httpx.Problem(w, http.StatusUnprocessableEntity, code, detail, nil)
}

func (h *handler) publish(w http.ResponseWriter, r *http.Request) {
	p, _ := auth.FromContext(r.Context())
	var req publishReq
	if err := httpx.DecodeBody(w, r, maxPublishBody, false, &req); err != nil {
		invalid(w, "INVALID_NOTICE", decodeDetail(err))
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
	case len(req.Audience) > 0 && len(req.To) > 0:
		invalid(w, "INVALID_NOTICE", "give either to or audience, not both")
		return
	case len(req.Audience) > maxAudience || len(req.To) > maxAudience:
		invalid(w, "INVALID_NOTICE", "to and audience hold at most 20 entries")
		return
	}
	to := []string{}
	for _, a := range req.To {
		if _, _, err := address.Parse(a); err != nil {
			httpx.Problem(w, http.StatusUnprocessableEntity, "INVALID_ADDRESS", err.Error(), map[string]any{"field": a})
			return
		}
		to = append(to, a)
	}
	for _, t := range req.Audience {
		if err := teamname.Valid(t); err != nil {
			invalid(w, "INVALID_NOTICE", err.Error())
			return
		}
		to = append(to, address.Team(t))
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
	n, err := h.d.Store.PublishNotice(r.Context(), p.RealmID, postgres.NoticeInput{
		Sender: p.Subject, TokenID: p.TokenID, Title: req.Title, Body: req.Body,
		SubjectRepo: sub.Repo, SubjectDependency: sub.Dependency, SubjectVersion: sub.Version, SubjectTask: sub.Task,
		To: to,
	})
	switch {
	case errors.Is(err, postgres.ErrNotMember):
		notMember(w)
		return
	case errors.Is(err, postgres.ErrUnknownTopic):
		invalid(w, "UNKNOWN_TOPIC", "to names a topic that does not exist")
		return
	case errors.Is(err, postgres.ErrAudienceRequired):
		invalid(w, "AUDIENCE_REQUIRED", "to is required when the destination is ambiguous")
		return
	case err != nil:
		httpx.StoreError(w, h.d.Log, err)
		return
	}
	httpx.JSON(w, http.StatusCreated, map[string]any{"id": n.ID, "pos": n.Pos, "created_at": n.CreatedAt.UTC().Format(time.RFC3339Nano), "to": n.To})
}

// callerScope loads the caller's teams once (org-wide readers included) and
// resolves the read scope from them.
func (h *handler) callerScope(w http.ResponseWriter, r *http.Request) (auth.Principal, access.Scope, []string, bool) {
	p, _ := auth.FromContext(r.Context())
	teams, err := h.d.Store.TeamsOf(r.Context(), p.RealmID, p.Subject)
	if err == nil {
		var sc access.Scope
		sc, err = access.Resolve(r.Context(), func(context.Context, int64, string) ([]string, error) { return teams, nil }, p)
		if err == nil {
			return p, sc, teams, true
		}
	}
	httpx.StoreError(w, h.d.Log, err)
	return p, access.Scope{}, nil, false
}

func (h *handler) inbox(w http.ResponseWriter, r *http.Request) {
	q, ok := httpx.Query(w, r, "since", "limit", "address")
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
	p, sc, teams, ok := h.callerScope(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	var ns []postgres.Notice
	var addrs []string
	var err error
	if q.Has("address") {
		ns, ok = h.readAddress(w, r, q.Get("address"), sc, teams, p, since, limit)
		if !ok {
			return
		}
	} else {
		if addrs, err = h.d.Store.AddressSet(ctx, p.RealmID, p.Subject, teams); err == nil {
			ns, err = h.d.Store.ListNotices(ctx, p.RealmID, sc.All, addrs, teams, p.Subject, since, limit)
		}
		if err != nil {
			httpx.StoreError(w, h.d.Log, err)
			return
		}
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
		aud, to, via := []string{}, n.To, n.Via
		for _, a := range n.To {
			if k, name, err := address.Parse(a); err == nil && k == address.KindTeam {
				aud = append(aud, name)
			}
		}
		if to == nil {
			to = []string{}
		}
		if via == nil {
			via = []string{}
		}
		var acked any
		if n.AckedAt != nil {
			acked = n.AckedAt.UTC().Format(time.RFC3339Nano)
		}
		items = append(items, map[string]any{"id": n.ID, "pos": n.Pos, "sender": n.Sender,
			"created_at": n.CreatedAt.UTC().Format(time.RFC3339Nano), "title": n.Title, "body": n.Body, "subject": subj,
			"audience": aud, "to": to, "via": via, "acked_at": acked})
		next = n.Pos
	}
	resp := map[string]any{"items": items, "next_since": next}
	if !q.Has("address") {
		resp["addresses"] = addrs
	}
	httpx.JSON(w, http.StatusOK, resp)
}

// readAddress serves the single-address read (spec section 5). It writes the
// error response itself and reports false.
func (h *handler) readAddress(w http.ResponseWriter, r *http.Request, addr string, sc access.Scope, teams []string, p auth.Principal, since int64, limit int) ([]postgres.Notice, bool) {
	ctx := r.Context()
	kind, name, err := address.Parse(addr)
	if err != nil {
		httpx.InvalidParam(w, "address", err.Error())
		return nil, false
	}
	switch kind {
	case address.KindTopic:
		live, err := h.d.Store.TopicLive(ctx, p.RealmID, name)
		if err != nil {
			httpx.StoreError(w, h.d.Log, err)
			return nil, false
		}
		if !live {
			httpx.Problem(w, http.StatusNotFound, "UNKNOWN_TOPIC", "no such topic", nil)
			return nil, false
		}
	case address.KindTeam:
		if !sc.All && !slices.Contains(teams, name) {
			notMember(w)
			return nil, false
		}
		if sc.All {
			known, err := h.d.Store.TeamAddressKnown(ctx, p.RealmID, name)
			if err != nil {
				httpx.StoreError(w, h.d.Log, err)
				return nil, false
			}
			if !known {
				httpx.Problem(w, http.StatusNotFound, "UNKNOWN_TEAM", "no such team", nil)
				return nil, false
			}
		}
	}
	ns, err := h.d.Store.ListNoticesAt(ctx, p.RealmID, addr, sc.All, teams, p.Subject, since, limit)
	if err != nil {
		httpx.StoreError(w, h.d.Log, err)
		return nil, false
	}
	return ns, true
}

func (h *handler) ack(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Task string `json:"task"`
	}
	if err := httpx.DecodeBody(w, r, maxAckBody, true, &req); err != nil {
		invalid(w, "INVALID_ACK", decodeDetail(err))
		return
	}
	if len(req.Task) > maxAckBody || !noControl(req.Task) {
		invalid(w, "INVALID_ACK", "task must be at most 4 KiB with no control characters")
		return
	}
	p, sc, teams, ok := h.callerScope(w, r)
	if !ok {
		return
	}
	addrs, err := h.d.Store.AddressSet(r.Context(), p.RealmID, p.Subject, teams)
	if err != nil {
		httpx.StoreError(w, h.d.Log, err)
		return
	}
	a, created, err := h.d.Store.AckNotice(r.Context(), p.RealmID, r.PathValue("id"), sc.All, addrs,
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
