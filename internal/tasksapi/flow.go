package tasksapi

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/AindriuB/rig-hq/internal/httpx"
	"github.com/AindriuB/rig-hq/internal/store/postgres"
)

type flowThresholds struct {
	InactiveDays int `json:"inactiveDays"`
	OldDays      int `json:"oldDays"`
	FinishedDays int `json:"finishedDays"`
}

type flowResponse struct {
	AsOf       time.Time               `json:"asOf"`
	NextExpiry *time.Time              `json:"nextExpiry"`
	Thresholds flowThresholds          `json:"thresholds"`
	Totals     postgres.FlowTotals     `json:"totals"`
	Workflows  []postgres.FlowWorkflow `json:"workflows"`
	People     []postgres.FlowPerson   `json:"people"`
	Reasons    []postgres.FlowReason   `json:"reasons"`
	Yours      []summary               `json:"yours"`
}

// flowStatus are the summary members present only where the store classified
// the task.
type flowStatus struct {
	Status  *string               `json:"status"`
	Reasons []postgres.TaskReason `json:"reasons"`
}

// addStatus sets the classification, and drops or clamps the times JSON cannot
// carry, which would otherwise leave the whole answer with an empty body.
func (s *summary) addStatus(r postgres.TaskRow) {
	s.flowStatus = &flowStatus{Reasons: r.Reasons}
	if r.Status != "" {
		s.flowStatus.Status = &r.Status
	}
	if at := s.StateEnteredAt; at != nil {
		s.StateEnteredAt = nil
		if u := jsonClamp(*at); u.Equal(*at) {
			s.StateEnteredAt = &u
		}
	}
	s.Created, s.Updated, s.IngestedAt = jsonClamp(s.Created), jsonClamp(s.Updated), jsonClamp(s.IngestedAt)
}

// jsonClamp is t in UTC, held within the years 0 to 9999.
func jsonClamp(t time.Time) time.Time {
	first := time.Date(0, 1, 1, 0, 0, 0, 0, time.UTC)
	end := time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC)
	switch {
	case t.Before(first):
		return first
	case !t.Before(end):
		return end.Add(-time.Microsecond)
	}
	return t.UTC()
}

// multiValue reports whether q uses a parameter that makes repo and developer
// repeat.
func multiValue(q map[string][]string) bool {
	return slices.ContainsFunc([]string{"status", "reason", "waiting_on", "workflow", "with_status"},
		func(k string) bool { _, ok := q[k]; return ok })
}

// statusParams reads the list's status parameters into f, answering 400 itself.
func statusParams(w http.ResponseWriter, q map[string][]string, f *postgres.TaskFilter) bool {
	for _, v := range q["status"] {
		switch v {
		case postgres.StatusYours, postgres.StatusStuck, postgres.StatusUnassessed, postgres.StatusOnTrack:
		default:
			httpx.InvalidParam(w, "status", "unknown status")
			return false
		}
	}
	for _, v := range q["reason"] {
		switch kind, _, _ := strings.Cut(v, ":"); kind {
		case "waiting_on", "human_action", "limit_reached", "blocking_findings", "inactive":
		default:
			httpx.InvalidParam(w, "reason", "unknown reason kind")
			return false
		}
	}
	if v, ok := q["with_status"]; ok {
		if v[0] != "true" && v[0] != "false" {
			httpx.InvalidParam(w, "with_status", "with_status must be true or false")
			return false
		}
		f.WithStatus = v[0] == "true"
	}
	f.Statuses, f.Reasons, f.WaitingOn = q["status"], q["reason"], q["waiting_on"]
	return true
}

func (h *handler) flow(w http.ResponseWriter, r *http.Request) {
	q, ok := httpx.Query(w, r, "team", "repo", "developer", "state", "workflow")
	if !ok || !noEmpty(w, q) {
		return
	}
	p, teams, ok := h.scope(w, r)
	if !ok {
		return
	}
	result, err := h.d.Store.ReadFlow(r.Context(), p.RealmID, postgres.FlowReadFilter{
		Teams: teams, Viewer: p.Subject, Team: q.Get("team"), Repos: q["repo"], Developers: q["developer"],
		States: q["state"], Workflow: q.Get("workflow"), FinalStates: h.d.FinalStates,
	})
	if err != nil {
		httpx.StoreError(w, h.d.Log, err)
		return
	}
	yours := make([]summary, len(result.Yours))
	for i, row := range result.Yours {
		yours[i] = summaryAt(row, p.Subject, result.AsOf)
	}
	// Not httpx.JSON, which replaces the cache header.
	body, err := json.Marshal(flowResponse{
		AsOf: result.AsOf, NextExpiry: result.NextExpiry,
		Thresholds: flowThresholds{postgres.FlowInactiveDays, postgres.FlowOldDays, postgres.FlowFinishedDays},
		Totals:     result.Totals, Workflows: result.Workflows, People: result.People, Reasons: result.Reasons, Yours: yours,
	})
	if err != nil {
		httpx.StoreError(w, h.d.Log, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "private, no-store")
	_, _ = w.Write(append(body, '\n'))
}
