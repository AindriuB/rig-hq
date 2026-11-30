package postgres

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// WorkflowState is how many visible tasks of a workflow are now in a state.
type WorkflowState struct {
	Workflow string
	State    string
	Count    int64
}

// WorkflowEdge counts the visible transition rows of a workflow between two
// states. From is ” for the created row.
type WorkflowEdge struct {
	Workflow string
	From, To string
	Count    int64
}

// WorkflowVersion is the highest version a visible task of a workflow recorded.
type WorkflowVersion struct {
	Workflow string
	Version  int64
}

// WorkflowObservations is what the visible tasks show of their workflows.
type WorkflowObservations struct {
	Versions []WorkflowVersion
	States   []WorkflowState
	Edges    []WorkflowEdge
}

// WorkflowObservations reads, on one snapshot, the workflows of the tasks
// visible to teams (nil: all), their current state counts and their
// transition counts. Tasks with an empty workflow name are ignored.
func (s *Store) WorkflowObservations(ctx context.Context, realm int64, teams []string) (WorkflowObservations, error) {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return WorkflowObservations{}, fmt.Errorf("workflows: %w", err)
	}
	defer tx.Rollback(ctx)
	restrict, tm := taskQueryTeams(teams)
	args := []any{realm, restrict, tm}
	var out WorkflowObservations

	rows, err := tx.Query(ctx, `select t.workflow_name, max(t.workflow_version)::bigint from tasks t
		where t.realm_id = $1 and t.workflow_name <> '' and `+taskQueryVisible+`
		group by t.workflow_name order by t.workflow_name`, args...)
	if err != nil {
		return out, fmt.Errorf("workflows: %w", err)
	}
	for rows.Next() {
		var v WorkflowVersion
		if err := rows.Scan(&v.Workflow, &v.Version); err != nil {
			rows.Close()
			return out, fmt.Errorf("workflows: %w", err)
		}
		out.Versions = append(out.Versions, v)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return out, fmt.Errorf("workflows: %w", err)
	}

	rows, err = tx.Query(ctx, `select t.workflow_name, t.state, count(*) from tasks t
		where t.realm_id = $1 and t.workflow_name <> '' and t.state <> '' and `+taskQueryVisible+`
		group by t.workflow_name, t.state`, args...)
	if err != nil {
		return out, fmt.Errorf("workflows: %w", err)
	}
	for rows.Next() {
		var v WorkflowState
		if err := rows.Scan(&v.Workflow, &v.State, &v.Count); err != nil {
			rows.Close()
			return out, fmt.Errorf("workflows: %w", err)
		}
		out.States = append(out.States, v)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return out, fmt.Errorf("workflows: %w", err)
	}

	rows, err = tx.Query(ctx, `select t.workflow_name, x.from_state, x.to_state, count(*)
		from task_transitions x
		join tasks t on t.realm_id = x.realm_id and t.repo_key = x.repo_key and t.task_id = x.task_id
		where t.realm_id = $1 and t.workflow_name <> '' and `+taskQueryVisible+`
		group by t.workflow_name, x.from_state, x.to_state`, args...)
	if err != nil {
		return out, fmt.Errorf("workflows: %w", err)
	}
	for rows.Next() {
		var v WorkflowEdge
		if err := rows.Scan(&v.Workflow, &v.From, &v.To, &v.Count); err != nil {
			rows.Close()
			return out, fmt.Errorf("workflows: %w", err)
		}
		out.Edges = append(out.Edges, v)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return out, fmt.Errorf("workflows: %w", err)
	}
	return out, nil
}
