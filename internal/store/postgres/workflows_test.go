package postgres_test

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/AindriuB/rig-hq/internal/projection"
)

func TestWorkflowObservations(t *testing.T) {
	s := metricsTask(t)
	if err := s.RefreshTask(ctx, 1, "r", "T1", projection.Fold); err != nil {
		t.Fatal(err)
	}
	obs, err := s.WorkflowObservations(ctx, 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(obs.Versions) != 1 || len(obs.States) != 1 || obs.States[0].State != "merged" || obs.States[0].Count != 1 {
		t.Fatalf("%+v", obs)
	}
	var created, edges int
	for _, e := range obs.Edges {
		if e.From == "" {
			created++
		} else {
			edges++
		}
	}
	if created != 1 || edges != 2 {
		t.Fatalf("%+v", obs.Edges)
	}
	none, err := s.WorkflowObservations(ctx, 1, []string{})
	if err != nil || len(none.Versions) != 0 || len(none.Edges) != 0 {
		t.Fatalf("%+v %v", none, err)
	}
}

func TestWorkflowsSourceShape(t *testing.T) {
	b, err := os.ReadFile("workflows.go")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), "taskQueryVisible") || !strings.Contains(string(b), "RepeatableRead") {
		t.Fatal("workflows.go must use the team_repos visibility predicate in a repeatable-read transaction")
	}
}

func TestWorkflowObservationsDefinitions(t *testing.T) {
	s := metricsTask(t)
	if err := s.PutWorkflowDefinition(ctx, 1, "kit-loop", 1, []byte(`{"initial":"a"}`), time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := s.PutWorkflowDefinition(ctx, 1, "kit-loop", 2, []byte(`{"initial":"b"}`), time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := s.PutWorkflowDefinition(ctx, 1, "other", 1, []byte(`{}`), time.Now()); err != nil {
		t.Fatal(err)
	}
	obs, err := s.WorkflowObservations(ctx, 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(obs.Versions) != 1 || obs.Versions[0].Workflow != "kit-loop" || obs.Versions[0].Version != 1 {
		t.Fatalf("%+v", obs.Versions)
	}
	if len(obs.Definitions) != 1 || obs.Definitions[0].Version != 1 || string(obs.Definitions[0].Raw) != `{"initial":"a"}` {
		t.Fatalf("%+v", obs.Definitions)
	}
}
