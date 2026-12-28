package postgres

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// WorkflowState is how many visible tasks of a workflow version are now in a state.
type WorkflowState struct {
	Workflow string
	Version  int64
	State    string
	Count    int64
}

// WorkflowEdge counts the visible transition rows of a workflow version between two
// states. From is ” for the created row.
type WorkflowEdge struct {
	Workflow string
	Version  int64
	From, To string
	Count    int64
}

// WorkflowVersion is one workflow version visible tasks recorded; 0 is none.
type WorkflowVersion struct {
	Workflow string
	Version  int64
}

// WorkflowDefinition is the stored definition for one reported workflow
// version, as the canonical bytes ingest stored.
type WorkflowDefinition struct {
	Workflow string
	Version  int64
	Raw      []byte
}

// WorkflowObservations is what the visible tasks show of their workflows.
// Definitions holds the realm's stored definition, if any, for each visible
// workflow version.
type WorkflowObservations struct {
	Versions    []WorkflowVersion
	Definitions []WorkflowDefinition
	States      []WorkflowState
	Edges       []WorkflowEdge
}

// workflowTaskVersion folds every version below 1 into the one reported as null.
const workflowTaskVersion = `greatest(t.workflow_version, 0)::bigint`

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

	rows, err := tx.Query(ctx, `select distinct t.workflow_name, `+workflowTaskVersion+` from tasks t
		where t.realm_id = $1 and t.workflow_name <> '' and `+taskQueryVisible, args...)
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

	if len(out.Versions) > 0 {
		names := make([]string, 0, len(out.Versions))
		vers := make([]int64, 0, len(out.Versions))
		for _, v := range out.Versions {
			if v.Version > 0 {
				names = append(names, v.Workflow)
				vers = append(vers, v.Version)
			}
		}
		rows, err = tx.Query(ctx, `select d.workflow_name, d.workflow_version, d.definition
			from workflow_definitions d
			join unnest($2::text[], $3::bigint[]) as w(name, version)
			  on d.workflow_name = w.name and d.workflow_version = w.version
			where d.realm_id = $1 order by d.workflow_name`, realm, names, vers)
		if err != nil {
			return out, fmt.Errorf("workflows: %w", err)
		}
		for rows.Next() {
			var v WorkflowDefinition
			var raw string
			if err := rows.Scan(&v.Workflow, &v.Version, &raw); err != nil {
				rows.Close()
				return out, fmt.Errorf("workflows: %w", err)
			}
			v.Raw = []byte(raw)
			out.Definitions = append(out.Definitions, v)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return out, fmt.Errorf("workflows: %w", err)
		}
	}

	rows, err = tx.Query(ctx, `select t.workflow_name, `+workflowTaskVersion+`, t.state, count(*) from tasks t
		where t.realm_id = $1 and t.workflow_name <> '' and t.state <> '' and `+taskQueryVisible+`
		group by 1, 2, 3`, args...)
	if err != nil {
		return out, fmt.Errorf("workflows: %w", err)
	}
	for rows.Next() {
		var v WorkflowState
		if err := rows.Scan(&v.Workflow, &v.Version, &v.State, &v.Count); err != nil {
			rows.Close()
			return out, fmt.Errorf("workflows: %w", err)
		}
		out.States = append(out.States, v)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return out, fmt.Errorf("workflows: %w", err)
	}

	rows, err = tx.Query(ctx, `select t.workflow_name, `+workflowTaskVersion+`, x.from_state, x.to_state, count(*)
		from task_transitions x
		join tasks t on t.realm_id = x.realm_id and t.repo_key = x.repo_key and t.task_id = x.task_id
		where t.realm_id = $1 and t.workflow_name <> '' and `+taskQueryVisible+`
		group by 1, 2, 3, 4`, args...)
	if err != nil {
		return out, fmt.Errorf("workflows: %w", err)
	}
	for rows.Next() {
		var v WorkflowEdge
		if err := rows.Scan(&v.Workflow, &v.Version, &v.From, &v.To, &v.Count); err != nil {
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
