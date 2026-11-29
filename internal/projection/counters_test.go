package projection_test

import (
	"testing"

	"github.com/AindriuB/rig-hq/internal/projection"
)

func TestIsReservedCounter(t *testing.T) {
	for name, want := range map[string]bool{
		"usage.x.y": true, "cost.eur.claude-code": true, "rounds": false, "usage": false, "usagex.y": false,
	} {
		if got := projection.IsReservedCounter(name); got != want {
			t.Errorf("%q: %v", name, got)
		}
	}
}
