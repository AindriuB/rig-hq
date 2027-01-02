package multi

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/AindriuB/rig-hq/internal/relay/state"
)

func TestNewIDCannotSkipBusyDirectory(t *testing.T) {
	common := t.TempDir()
	const server = "https://hq.example"
	d, err := state.Open(common, server)
	if err != nil {
		t.Fatal(err)
	}
	unlock, err := d.Lock()
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	marker := filepath.Join(d.Path(), "server")
	for _, text := range []string{server, "", "https://other.example", "missing"} {
		if text == "missing" {
			err = os.Remove(marker)
		} else {
			err = os.WriteFile(marker, []byte(text), 0600)
		}
		if err != nil {
			t.Fatal(err)
		}
		release, err := lockServers(common, nil)
		if release != nil {
			release()
			t.Fatalf("busy directory skipped with marker %q", text)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
}

func TestBusyWhileServerMarkerIsReplaced(t *testing.T) {
	common := t.TempDir()
	const server = "https://hq.example"
	d, err := state.Open(common, server)
	must(t, err)
	unlock, err := d.Lock()
	must(t, err)
	defer unlock()
	marker := filepath.Join(d.Path(), "server")
	before, err := os.Stat(marker)
	must(t, err)
	_, err = state.Open(common, server)
	must(t, err)
	after, err := os.Stat(marker)
	must(t, err)
	if !os.SameFile(before, after) {
		t.Fatal("unchanged marker replaced")
	}
	done := make(chan error, 1)
	go func() {
		for range 20 {
			if err := os.Remove(marker); err != nil {
				done <- err
				return
			}
			if _, err := state.Open(common, server); err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()
	for range 100 {
		release, err := lockServers(common, nil)
		if err != nil {
			t.Error(err)
			break
		}
		if release != nil {
			release()
			t.Error("missed busy directory")
			break
		}
	}
	must(t, <-done)
}
