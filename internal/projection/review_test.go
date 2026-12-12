package projection

import (
	"github.com/AindriuB/rig-eventlog"
	"testing"
)

func TestReviewChecks(t *testing.T) {
	evals := []eventlog.Eval{
		{EvalData: eventlog.EvalData{ID: "first", Stage: "test", Sha: "target"}},
		{EvalData: eventlog.EvalData{ID: "second", Stage: "test", Sha: "target"}},
		{EvalData: eventlog.EvalData{ID: "third", Stage: "test", Sha: "other"}},
		{EvalData: eventlog.EvalData{ID: "lint", Stage: "lint", Sha: "other"}},
	}
	for _, tc := range []struct {
		check ReviewCheck
		ok    bool
	}{
		{ReviewCheck{"test", "pass", "second"}, true},
		{ReviewCheck{"test", "fail", "second"}, true},
		{ReviewCheck{"test", "pass", "first"}, false},
		{ReviewCheck{"test", "stale", "third"}, false},
		{ReviewCheck{"test", "missing", ""}, false},
		{ReviewCheck{"lint", "stale", "lint"}, true},
		{ReviewCheck{"lint", "pass", "lint"}, false},
		{ReviewCheck{"build", "missing", ""}, true},
		{ReviewCheck{"build", "unknown", ""}, false},
	} {
		if validChecks(Review{Revision: "target", Checks: []ReviewCheck{tc.check}}, evals) != tc.ok {
			t.Errorf("%v", tc.check)
		}
	}
}
