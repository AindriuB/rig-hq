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

// Folder returns the fold every caller uses. The row does not yet depend on
// fs; closed_at will.
func Folder(fs config.FinalStates) postgres.FoldFunc {
	return func(events []eventlog.Event, developers []string) (postgres.TaskRow, bool) {
		return fold(fs, events, developers)
	}
}

// Fold is Folder with the default final states.
func Fold(events []eventlog.Event, developers []string) (postgres.TaskRow, bool) {
	return fold(config.FinalStates{}, events, developers)
}

// fold folds a task log to its row. It reports false when the log has no
// task (the repository notes log).
func fold(_ config.FinalStates, events []eventlog.Event, developers []string) (postgres.TaskRow, bool) {
	task, findings, notes, _ := eventlog.Fold(events)
	if task.ID == "" {
		return postgres.TaskRow{}, false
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
	}{task, findings, notes})
	if err != nil {
		return postgres.TaskRow{}, false
	}
	return postgres.TaskRow{
		Short: task.Short, Slug: task.Slug, Title: task.Title, State: task.State, Previous: task.Previous,
		WorkflowName: task.Workflow.Name, WorkflowVersion: task.Workflow.Version, Parent: task.Parent,
		External: ext, PR: task.PR, OpenFindings: task.OpenFindings, OpenBlocking: openBlocking,
		Rounds: task.Counters["rounds"], Developers: developers,
		Created: task.Created, Updated: task.Updated, Doc: doc,
	}, true
}
