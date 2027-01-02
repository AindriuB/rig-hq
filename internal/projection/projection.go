// Package projection folds a task log to a tasks-table row, using only
// eventlog.Fold so rig-hq cannot disagree with `rig task show`.
package projection

import (
	"encoding/json"

	"github.com/AindriuB/rig-eventlog"
	"github.com/AindriuB/rig-hq/internal/config"
	"github.com/AindriuB/rig-hq/internal/store/postgres"
)

// BlockingSeverities are the finding severities that block a task.
var BlockingSeverities = []string{"P1", "P2"}

func blocking(sev string) bool {
	for _, b := range BlockingSeverities {
		if sev == b {
			return true
		}
	}
	return false
}

// Folder returns the fold every caller uses. fs decides which transition
// closes a task.
func Folder(fs config.FinalStates) postgres.FoldFunc {
	return func(events []eventlog.Event, developers []string) (postgres.TaskRow, bool, error) {
		return fold(fs, events, developers)
	}
}

// Fold is Folder with the default final states.
func Fold(events []eventlog.Event, developers []string) (postgres.TaskRow, bool, error) {
	return fold(config.FinalStates{}, events, developers)
}

// fold folds a task log to its row. It reports false when the log has no
// task (the repository notes log).
func fold(fs config.FinalStates, events []eventlog.Event, developers []string) (postgres.TaskRow, bool, error) {
	task, findings, notes, _ := eventlog.Fold(events)
	if task.ID == "" {
		return postgres.TaskRow{}, false, nil
	}
	if findings == nil {
		findings = []eventlog.Finding{}
	}
	if notes == nil {
		notes = []eventlog.Note{}
	}
	var ext string
	if task.External != nil {
		ext = task.External.Kind + ":" + task.External.Key
	}
	openBlocking := 0
	for _, f := range findings {
		if f.Status == eventlog.StatusOpen && blocking(f.Severity) {
			openBlocking++
		}
	}
	doc, err := json.Marshal(struct {
		Task     eventlog.Task      `json:"task"`
		Findings []eventlog.Finding `json:"findings"`
		Notes    []eventlog.Note    `json:"notes"`
		Review   *Review            `json:"review,omitempty"`
	}{task, findings, notes, reviewRequest(task, events)})
	if err != nil {
		return postgres.TaskRow{}, false, err
	}
	return postgres.TaskRow{
		Transitions: transitions(fs, task.Workflow.Name, events),
		Short:       task.Short, Slug: task.Slug, Title: task.Title, State: task.State, Previous: task.Previous,
		WorkflowName: task.Workflow.Name, WorkflowVersion: task.Workflow.Version, Parent: task.Parent,
		External: ext, PR: task.PR, OpenFindings: task.OpenFindings, OpenBlocking: openBlocking,
		Rounds: task.Counters["rounds"], Counters: task.Counters, Developers: developers,
		Created: task.Created, Updated: task.Updated, Doc: doc,
	}, true, nil
}

// transitions lists the events eventlog.Fold applies as a created or
// transition, in (seq, id) order, using the same acceptance rules as Fold.
// Start marks the first non-created row that leaves the created state, Close
// the first row (the created one included) that enters a final state.
func transitions(fs config.FinalStates, workflow string, events []eventlog.Event) []postgres.TransitionRow {
	sorted := append([]eventlog.Event(nil), events...)
	eventlog.SortEvents(sorted)
	var (
		out                []postgres.TransitionRow
		createdID, initial string
		started, closed    bool
	)
	for _, e := range sorted {
		if e.V != eventlog.Version {
			continue
		}
		var r postgres.TransitionRow
		switch e.Kind {
		case eventlog.KindCreated:
			var d eventlog.CreatedData
			if json.Unmarshal(e.Data, &d) != nil || createdID != "" {
				continue
			}
			createdID, initial = e.ID, d.State
			r = postgres.TransitionRow{To: d.State}
		case eventlog.KindTransition:
			var d eventlog.TransitionData
			if json.Unmarshal(e.Data, &d) != nil || createdID == "" || d.To == "" {
				continue
			}
			r = postgres.TransitionRow{From: d.From, To: d.To}
			if !started && d.To != initial {
				r.Start, started = true, true
			}
		default:
			continue
		}
		r.Seq, r.EventID, r.Time = e.Seq, e.ID, e.Time
		if !closed && fs.IsFinal(workflow, r.To) {
			r.Close, closed = true, true
		}
		out = append(out, r)
	}
	return out
}
