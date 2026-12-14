package projection

import (
	"encoding/json"
	"regexp"
	"strings"
	"time"

	"github.com/AindriuB/rig-eventlog"
)

// Review is a revision-specific request. Checks are Rig's assessment at
// request time. Never use them to grant permission to advance a workflow.
type Review struct {
	EventID  string        `json:"eventId"`
	Subject  string        `json:"subject"`
	Revision string        `json:"revision"`
	Since    time.Time     `json:"since"`
	Checks   []ReviewCheck `json:"checks,omitempty"`
}

type ReviewCheck struct {
	Stage  string `json:"stage"`
	Status string `json:"status"`
	EvalID string `json:"evalId,omitempty"`
}

var revision = regexp.MustCompile("^[0-9a-f]{40}([0-9a-f]{24})?$")

func reviewRequest(task eventlog.Task, events []eventlog.Event) *Review {
	raw, ok := task.Fields["reviewRequest"].(string)
	if !ok || task.Skipped != 0 || len(raw) > 16384 || raw == "" {
		return nil
	}
	var req struct {
		V           int
		Task, State string
		Review
	}
	if json.Unmarshal([]byte(raw), &req) != nil || req.V != 1 || req.Task != task.ID || req.State != task.State ||
		req.Subject == "" || strings.ContainsRune(req.Subject, 0) || strings.TrimSpace(req.Subject) != req.Subject || len(req.Subject) > 256 || !revision.MatchString(req.Revision) {
		return nil
	}
	// A field survives state changes in the folded task. A request does not,
	// even on re-entry to the same state. Only explicit field writes count.
	sorted := append([]eventlog.Event(nil), events...)
	eventlog.SortEvents(sorted)
	for i := len(sorted) - 1; i >= 0; i-- {
		e := sorted[i]
		switch e.Kind {
		case eventlog.KindTransition, eventlog.KindCreated:
			return nil
		case eventlog.KindEval:
			req.Checks = nil
		case eventlog.KindField:
			var field eventlog.FieldData
			if json.Unmarshal(e.Data, &field) != nil || field.Name != "reviewRequest" {
				continue
			}
			if e.Time.IsZero() {
				return nil
			}
			req.EventID = e.ID
			req.Since = e.Time
			if !validChecks(req.Review, task.Evals) {
				req.Checks = nil
			}
			return &req.Review
		}
	}
	return nil
}

// Validate references and revision coverage, retaining Rig's own verdict.
func validChecks(req Review, evals []eventlog.Eval) bool {
	if len(req.Checks) > 64 {
		return false
	}
	seen := map[string]bool{}
	for _, c := range req.Checks {
		if strings.TrimSpace(c.Stage) == "" || seen[c.Stage] {
			return false
		}
		seen[c.Stage] = true
		var latest, atRevision string
		for _, e := range evals {
			if e.Stage != c.Stage {
				continue
			}
			latest = e.ID
			if e.Sha == req.Revision {
				atRevision = e.ID
			}
		}
		switch c.Status {
		case "missing":
			if latest != "" || c.EvalID != "" {
				return false
			}
		case "stale":
			if atRevision != "" || latest == "" || c.EvalID != latest {
				return false
			}
		case "pass", "fail":
			if atRevision == "" || c.EvalID != atRevision {
				return false
			}
		default:
			return false
		}
	}
	return true
}
