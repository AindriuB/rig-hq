package secret

import (
	"strings"
	"testing"
)

func TestWorstCaseAddLineFits(t *testing.T) {
	account := strings.Repeat(`"`, maxAccount)
	// "#64" is the longest chunk suffix; quote doubles each quote.
	quoted := `"` + strings.ReplaceAll(account, `"`, `\"`) + `#64"`
	line := addPrefix + quoted + addMid + `"` + strings.Repeat("A", chunkSize) + `"` + "\n"
	if len(line) > maxCommandLine {
		t.Errorf("worst-case add line is %d bytes, over %d", len(line), maxCommandLine)
	}
	if len(line) < maxCommandLine-8 {
		t.Errorf("chunkSize %d leaves %d spare bytes; it should use the budget", chunkSize, maxCommandLine-len(line))
	}
}

func TestChunkCount(t *testing.T) {
	for _, c := range []struct{ n, want int }{{782, 1}, {800, 1}, {2000, 2}, {1, 1}} {
		if got := chunkCount(c.n); got != c.want {
			t.Errorf("chunkCount(%d) = %d, want %d", c.n, got, c.want)
		}
	}
}
