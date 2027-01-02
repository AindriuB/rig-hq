package relay

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/AindriuB/rig-hq/internal/relay/source"
)

func TestSpoolOrderAndShortRead(t *testing.T) {
	items := []source.Item{{EventID: "1", Event: []byte("{   }")}, {EventID: "2", Task: "t", Event: []byte("{\n}")}, {EventID: "3", Event: []byte("{}")}}
	for _, short := range []bool{false, true} {
		s := scanSpool{remaining: 80}
		defer s.close()
		for _, it := range items {
			if err := s.add(it); err != nil {
				t.Fatal(err)
			}
		}
		if len(s.memory) != 1 || s.count != 2 {
			t.Fatal("expected spill")
		}
		if short {
			s.count++
		}
		var got []source.Item
		o, err := s.drain(func(it source.Item) outcome { got = append(got, it); return committed })
		if !reflect.DeepEqual(items, got) || (err != nil) != short || (o == committed) == short {
			t.Fatal(got, o, err)
		}
		path := s.file.Name()
		s.close()
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatal(err)
		}
	}
}

func TestSpoolFailureAbortsCursor(t *testing.T) {
	for _, key := range []string{"TMPDIR", "TMP", "TEMP"} {
		t.Setenv(key, filepath.Join(t.TempDir(), "missing"))
	}
	r := newRig(2)
	for i := range r.sc.items {
		r.sc.items[i].Event = bytes.Repeat([]byte(" "), 2<<20)
	}
	if code := r.loop.Run(context.Background()); code != 1 || r.st.commits != 0 || r.st.aborts != 1 || len(r.po.batches) != 0 {
		t.Fatalf("exit %d state %+v posts %d", code, r.st, len(r.po.batches))
	}
}
