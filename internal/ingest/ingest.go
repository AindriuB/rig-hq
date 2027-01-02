// Package ingest serves POST /v1/events: a relay sends batches of rig events,
// which are stored verbatim and idempotently, with the source recorded, the
// changed or missing task projections refreshed and a bounded gap summary returned.
package ingest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/AindriuB/rig-eventlog"
	"github.com/AindriuB/rig-hq/internal/api"
	"github.com/AindriuB/rig-hq/internal/auth"
	"github.com/AindriuB/rig-hq/internal/httpx"
	"github.com/AindriuB/rig-hq/internal/projection"
	"github.com/AindriuB/rig-hq/internal/repokey"
	"github.com/AindriuB/rig-hq/internal/reviewhead"
	"github.com/AindriuB/rig-hq/internal/store/postgres"
	"github.com/AindriuB/rig-hq/internal/workflowcheck"
	"github.com/AindriuB/rig-hq/internal/workflowdef"
)

const (
	defaultMaxBytes  = 8 << 20
	defaultMaxEvents = 1000
	maxSubject       = 256
	maxName          = 256 // counter names and workflow states, in bytes
	maxInt4          = 1<<31 - 1
	minInt4          = -(1 << 31)
	maxLogs          = 256 // distinct task logs in one batch
)

// Store is the part of the store that ingest uses.
type Store interface {
	IngestBatch(ctx context.Context, realm int64, recs []postgres.EventRecord, fold postgres.FoldFunc) (accepted, duplicates int, err error)
	TouchSource(ctx context.Context, realm int64, src postgres.Source, at time.Time) error
	PutWorkflowDefinition(ctx context.Context, realm int64, name string, version int, def []byte, at time.Time) error
	GapsForLogs(ctx context.Context, realm int64, repoKey string, tasks []string, limit int) ([]postgres.LogGaps, error)
	CanWriteRepo(ctx context.Context, realm int64, subject, repoKey string) (bool, error)
}

// Deps are the handler's dependencies. Zero limits mean 8 MiB and 1000 events.
type Deps struct {
	Store     Store
	Log       *slog.Logger
	MaxBytes  int64
	MaxEvents int
	// Fold rebuilds a changed or missing task projection; nil means projection.Fold.
	Fold postgres.FoldFunc
}

// Routes returns POST /v1/events behind the rig.events:write scope.
func Routes(d Deps) []api.Route {
	if d.Log == nil {
		d.Log = slog.New(slog.DiscardHandler)
	}
	if d.Fold == nil {
		d.Fold = projection.Fold
	}
	if d.MaxBytes <= 0 {
		d.MaxBytes = defaultMaxBytes
	}
	if d.MaxEvents <= 0 {
		d.MaxEvents = defaultMaxEvents
	}
	h := &handler{d}
	return []api.Route{{
		Pattern: "POST /v1/events",
		Handler: auth.RequireScope(auth.ScopeEventsWrite, http.HandlerFunc(h.serve)),
	}}
}

type handler struct{ Deps }

type envelope struct {
	Source *struct {
		WorkflowChecks []workflowcheck.Observation `json:"workflowChecks"`
		ReviewHeads    []reviewhead.Observation    `json:"reviewHeads"`
		Repo           string                      `json:"repo"`
		Clone          string                      `json:"clone"`
		// Environment is optional; absent and null both leave it nil.
		Environment *string `json:"environment"`
		Workflow    struct {
			Name    string `json:"name"`
			Version int    `json:"version"`
			// Definition is optional advisory metadata; absent and null both
			// mean not given. It is parsed only after the batch is accepted.
			Definition json.RawMessage `json:"definition"`
		} `json:"workflow"`
	} `json:"source"`
	Events []struct {
		Task  taskField       `json:"task"`
		Event json.RawMessage `json:"event"`
	} `json:"events"`
}

// taskField tells an explicit JSON null from an absent member; V is "" for both.
type taskField struct {
	V    string
	Null bool
}

func (t *taskField) UnmarshalJSON(b []byte) error {
	if bytes.Equal(bytes.TrimSpace(b), []byte("null")) {
		t.Null = true
		return nil
	}
	return json.Unmarshal(b, &t.V)
}

type fieldError struct {
	Field  string `json:"field"`
	Reason string `json:"reason"`
}

type eventError struct {
	Index  int    `json:"index"`
	ID     string `json:"id"`
	Field  string `json:"field"`
	Reason string `json:"reason"`
}

type missing struct {
	From int `json:"from"`
	To   int `json:"to"`
}

type logGaps struct {
	Repo    string    `json:"repo"`
	Task    string    `json:"task"`
	Missing []missing `json:"missing"`
}

type result struct {
	Accepted      int       `json:"accepted"`
	Duplicates    int       `json:"duplicates"`
	Gaps          []logGaps `json:"gaps"`
	GapsTruncated bool      `json:"gapsTruncated,omitempty"`
}

func (h *handler) serve(w http.ResponseWriter, r *http.Request) {
	p, _ := auth.FromContext(r.Context())
	if p.Subject == "" || len(p.Subject) > maxSubject || strings.ContainsRune(p.Subject, 0) || !utf8.ValidString(p.Subject) {
		httpx.Problem(w, http.StatusForbidden, "INVALID_PRINCIPAL", "principal subject is not usable", nil)
		return
	}
	if mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mt != "application/json" {
		w.Header().Set("Accept", "application/json")
		httpx.Problem(w, http.StatusUnsupportedMediaType, "UNSUPPORTED_MEDIA_TYPE", "Content-Type must be application/json", nil)
		return
	}
	if ce := strings.TrimSpace(r.Header.Get("Content-Encoding")); ce != "" && !strings.EqualFold(ce, "identity") {
		w.Header().Set("Accept-Encoding", "identity")
		httpx.Problem(w, http.StatusUnsupportedMediaType, "UNSUPPORTED_MEDIA_TYPE", "Content-Encoding must be identity", nil)
		return
	}

	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, h.MaxBytes))
	if err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			httpx.Problem(w, http.StatusRequestEntityTooLarge, "BODY_TOO_LARGE", "request body is too large", map[string]any{"limit": h.MaxBytes})
			return
		}
		malformed(w, "request body could not be read")
		return
	}
	var env envelope
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&env); err != nil {
		malformed(w, "body is not a valid ingest envelope")
		return
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		malformed(w, "trailing data after the envelope")
		return
	}
	if env.Source == nil || env.Events == nil {
		malformed(w, "source and events are required")
		return
	}
	for _, it := range env.Events {
		if t := bytes.TrimSpace(it.Event); len(t) == 0 || t[0] != '{' {
			malformed(w, "every event must be a JSON object")
			return
		}
	}
	if len(env.Events) > h.MaxEvents {
		httpx.Problem(w, http.StatusRequestEntityTooLarge, "TOO_MANY_EVENTS", "too many events in one batch", map[string]any{"limit": h.MaxEvents})
		return
	}
	var logs []string
	seen := map[string]bool{}
	for _, it := range env.Events {
		if seen[it.Task.V] {
			continue
		}
		seen[it.Task.V] = true
		logs = append(logs, it.Task.V)
	}
	if len(logs) > maxLogs {
		httpx.Problem(w, http.StatusRequestEntityTooLarge, "TOO_MANY_LOGS", "too many task logs in one batch", map[string]any{"limit": maxLogs})
		return
	}

	if len(env.Source.WorkflowChecks) > workflowcheck.BatchSize {
		malformed(w, "too many workflow checks")
		return
	}
	if len(env.Source.ReviewHeads) > reviewhead.BatchSize {
		malformed(w, "too many review head observations")
		return
	}
	if errs := checkSource(env); len(errs) > 0 {
		httpx.Problem(w, http.StatusUnprocessableEntity, "INVALID_SOURCE", "source is invalid", map[string]any{"errors": errs})
		return
	}
	src := env.Source
	if p.RepoKey != "" {
		ok := p.RepoKey == src.Repo
		if ok {
			var err error
			if ok, err = h.Store.CanWriteRepo(r.Context(), p.RealmID, p.Subject, src.Repo); err != nil {
				httpx.StoreError(w, h.Log, err)
				return
			}
		}
		if !ok {
			httpx.Problem(w, http.StatusForbidden, "REPO_NOT_ALLOWED", "this token may not write events for that repo", nil)
			return
		}
	}
	recs := make([]postgres.EventRecord, len(env.Events))
	var bad []eventError
	for i, it := range env.Events {
		var ev eventlog.Event
		errs := checkEvent(i, it.Task, it.Event, &ev)
		bad = append(bad, errs...)
		recs[i] = postgres.EventRecord{RepoKey: src.Repo, TaskID: it.Task.V, CloneID: src.Clone,
			Developer: p.Subject, Event: ev, Raw: it.Event}
	}
	if len(bad) > 0 {
		invalidEvents(w, bad)
		return
	}

	ctx := r.Context()
	accepted, dups, err := h.Store.IngestBatch(ctx, p.RealmID, recs, h.Fold)
	if err != nil {
		var ie *postgres.InvalidEventsError
		if errors.As(err, &ie) {
			var out []eventError
			for _, e := range ie.Events {
				out = append(out, eventError{Index: e.Index, ID: clip(e.ID), Field: "event", Reason: e.Reason})
			}
			invalidEvents(w, out)
			return
		}
		httpx.StoreError(w, h.Log, err)
		return
	}
	var newest *time.Time
	for i := range recs {
		if t := recs[i].Event.Time; newest == nil || t.After(*newest) {
			newest = &t
		}
	}
	now := time.Now()
	err = h.Store.TouchSource(ctx, p.RealmID, postgres.Source{
		RepoKey: src.Repo, CloneID: src.Clone, Developer: p.Subject,
		WorkflowName: src.Workflow.Name, WorkflowVersion: src.Workflow.Version,
		WorkflowChecks: src.WorkflowChecks, ReviewHeads: src.ReviewHeads, LastEventAt: newest, Environment: src.Environment,
	}, now)
	if err != nil {
		httpx.StoreError(w, h.Log, err)
		return
	}
	if raw := bytes.TrimSpace(src.Workflow.Definition); len(raw) > 0 && !bytes.Equal(raw, []byte("null")) {
		// An invalid definition is dropped, never an error: the events are
		// committed and a 4xx would stop the relay loop.
		var def workflowdef.Definition
		var perr error
		var enc []byte
		if len(src.Workflow.Name) > workflowdef.MaxName {
			// The name is a key of the definitions table; an over-long one
			// would fail the insert and wedge the relay's retry loop.
			perr = fmt.Errorf("workflow name is over %d bytes", workflowdef.MaxName)
		} else if def, perr = workflowdef.Parse(raw); perr == nil {
			enc, perr = def.Encode()
		}
		if perr != nil {
			h.Log.Warn("ingest: workflow definition dropped", "realm", p.RealmID, "repo", src.Repo,
				"workflow", clip(src.Workflow.Name), "version", src.Workflow.Version, "reason", perr.Error())
		} else if err := h.Store.PutWorkflowDefinition(ctx, p.RealmID, src.Workflow.Name, src.Workflow.Version, enc, now); err != nil {
			httpx.StoreError(w, h.Log, err)
			return
		}
	}
	res := result{Accepted: accepted, Duplicates: dups, Gaps: []logGaps{}}
	if len(logs) > 0 {
		groups, err := h.Store.GapsForLogs(ctx, p.RealmID, src.Repo, logs, maxGapRanges+1)
		if err != nil {
			httpx.StoreError(w, h.Log, err)
			return
		}
		res.summarize(src.Repo, groups)
	}
	httpx.JSON(w, http.StatusOK, res)
}

func malformed(w http.ResponseWriter, detail string) {
	httpx.Problem(w, http.StatusBadRequest, "MALFORMED_BODY", detail, nil)
}

func invalidEvents(w http.ResponseWriter, errs []eventError) {
	httpx.Problem(w, http.StatusUnprocessableEntity, "INVALID_EVENTS", "one or more events are invalid; nothing was written", map[string]any{"errors": errs})
}

func checkSource(env envelope) []fieldError {
	s := env.Source
	var errs []fieldError
	if err := repokey.Valid(s.Repo); err != nil {
		errs = append(errs, fieldError{"source.repo", err.Error()})
	}
	switch {
	case s.Clone == "":
		errs = append(errs, fieldError{"source.clone", "is empty"})
	case len(s.Clone) > 128:
		errs = append(errs, fieldError{"source.clone", "is over 128 bytes"})
	case !storable(s.Clone):
		errs = append(errs, fieldError{"source.clone", "holds NUL or invalid UTF-8"})
	}
	if s.Environment != nil {
		switch env := *s.Environment; {
		case env == "":
			errs = append(errs, fieldError{"source.environment", "is empty"})
		case len(env) > 128:
			errs = append(errs, fieldError{"source.environment", "is over 128 bytes"})
		case !storable(env):
			errs = append(errs, fieldError{"source.environment", "holds NUL or invalid UTF-8"})
		}
	}
	switch {
	case s.Workflow.Name == "":
		errs = append(errs, fieldError{"source.workflow.name", "is empty"})
	case !storable(s.Workflow.Name):
		errs = append(errs, fieldError{"source.workflow.name", "holds NUL or invalid UTF-8"})
	}
	if s.Workflow.Version < 1 {
		errs = append(errs, fieldError{"source.workflow.version", "is below 1"})
	}
	return errs
}

// storable reports whether s can sit in a Postgres text column.
func storable(s string) bool { return !strings.ContainsRune(s, 0) && utf8.ValidString(s) }

// clip shortens an id echoed back in an error.
func clip(s string) string {
	if len(s) <= 128 {
		return s
	}
	s = s[:128]
	for !utf8.ValidString(s) {
		s = s[:len(s)-1]
	}
	return s
}

// checkEvent applies the per-event rules. It decodes raw into ev.
func checkEvent(i int, task taskField, raw json.RawMessage, ev *eventlog.Event) []eventError {
	var errs []eventError
	add := func(field, reason string) {
		errs = append(errs, eventError{Index: i, ID: clip(ev.ID), Field: field, Reason: reason})
	}
	if err := json.Unmarshal(raw, ev); err != nil {
		if task.Null {
			add("task", "must not be null")
		}
		field := "event"
		var ute *json.UnmarshalTypeError
		if errors.As(err, &ute) && ute.Field != "" {
			field = ute.Field
		}
		add(field, "does not decode as a rig event")
		return errs
	}
	if task.Null {
		add("task", "must not be null")
	}
	text := func(field, s string, min, max int) {
		switch {
		case len(s) < min:
			add(field, "is empty")
		case len(s) > max:
			add(field, "is over the length limit")
		case !storable(s):
			add(field, "holds NUL or invalid UTF-8")
		}
	}
	text("id", ev.ID, 1, 128)
	text("kind", ev.Kind, 1, 128)
	text("actor", ev.Actor, 0, 1024)
	text("task", task.V, 0, 128)
	// Counter names and workflow states are btree index keys in the
	// projection tables; one over the index row limit would fail every later
	// refresh of the task. Bound them (bytes) before anything is stored.
	if ev.V == eventlog.Version {
		bound := func(field, s string) {
			if len(s) > maxName {
				add(field, "is over the length limit")
			}
		}
		switch ev.Kind {
		case eventlog.KindCreated:
			var d eventlog.CreatedData
			if json.Unmarshal(ev.Data, &d) == nil {
				bound("data.state", d.State)
			}
		case eventlog.KindTransition:
			var d eventlog.TransitionData
			if json.Unmarshal(ev.Data, &d) == nil {
				bound("data.from", d.From)
				bound("data.to", d.To)
			}
		case eventlog.KindCount:
			var d eventlog.CountData
			if json.Unmarshal(ev.Data, &d) == nil {
				bound("data.counter", d.Counter)
			}
		}
	}
	if ev.Seq < 1 || ev.Seq > maxInt4 {
		add("seq", "is outside 1..2147483647")
	}
	if ev.V < minInt4 || ev.V > maxInt4 {
		add("v", "is outside the int4 range")
	}
	return errs
}

const maxGapRanges = 4096

// Reserve room for counts, brackets, the truncation flag and newline
// under the relay's 1 MiB response limit. Count escaped strings on the wire.
func (r *result) summarize(repo string, groups []postgres.LogGaps) {
	budget, left := (1<<20)-256, maxGapRanges
	for _, g := range groups {
		n := min(left, len(g.Missing))
		if n == 0 {
			r.GapsTruncated = true
			return
		}
		lg := logGaps{Repo: repo, Task: g.Task, Missing: make([]missing, n)}
		for i, m := range g.Missing[:n] {
			lg.Missing[i] = missing{m.From, m.To}
		}
		encoded, _ := json.Marshal(lg) // strings and integers only
		budget -= len(encoded) + 1
		if budget < 0 {
			r.GapsTruncated = true
			return
		}
		r.Gaps = append(r.Gaps, lg)
		left -= n
		if n < len(g.Missing) {
			r.GapsTruncated = true
			return
		}
	}
}
