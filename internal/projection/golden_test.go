package projection_test

import (
	"bytes"
	"flag"
	"os"
	"testing"

	"github.com/AindriuB/rig-eventlog"
	"github.com/AindriuB/rig-hq/internal/projection"
)

var update = flag.Bool("update", false, "rewrite the golden files")

// The golden file was made with rig-eventlog v0.3.0: a log with nothing from a
// later version must keep the same document bytes. Do not regenerate it.
func TestGoldenDocUnchangedForOldLog(t *testing.T) {
	row, ok, foldErr := projection.Fold([]eventlog.Event{
		pev(1, "T1", "created", `{"short":"t-1","slug":"s","title":"T","state":"new","workflow":{"name":"wf","version":1}}`),
		pev(2, "E2", "external", `{"kind":"github","host":"github.com","project":"o/r","key":"7","url":"https://github.com/o/r/issues/7","owned":["title"]}`),
		pev(3, "E3", "tracker-sync", `{"at":"2026-11-28T10:03:00Z","rev":"r1","values":{"title":"T"}}`),
		pev(4, "F1", "finding", `{"id":"F1","short":"f-1","severity":"P2","key":"k1","summary":"x"}`),
		pev(5, "E5", "finding-status", `{"finding":"F1","status":"fixed"}`),
		pev(6, "E6", "eval", `{"id":"V1","stage":"test","verdict":"pass","sha":"abc"}`),
		pev(7, "E7", "claim", `{"action":"claim","id":"c1","holder":"worker"}`),
	}, []string{"dev"})
	if foldErr != nil || !ok {
		t.Fatal("want ok")
	}
	const path = "testdata/golden_doc.json"
	if *update {
		if err := os.WriteFile(path, row.Doc, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(row.Doc, want) {
		t.Fatalf("doc differs:\n%s\n%s", row.Doc, want)
	}
}
