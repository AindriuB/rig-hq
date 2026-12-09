package relayconf

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestSavedKeepsOtherMembers(t *testing.T) {
	p := write(t, t.TempDir(), `{"server":"https://a.example","interval":"5s","environment":"lab"}`)
	err := UpdateSaved(p, "", func(s *Saved) error {
		s.Team = "t-1"
		s.Clones = map[string]Clone{"c-1": {Path: "/x", ServiceID: "s", Remote: "origin", Team: "t-1", ServiceTokenID: "k"}}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	c, err := Load(p, Overrides{}, env(nil), "")
	if err != nil || c.Server != "https://a.example" || c.Interval != 5*time.Second || c.Environment != "lab" {
		t.Fatalf("%+v %v", c, err)
	}
	s, err := ReadSaved(p, "")
	if err != nil || s.Team != "t-1" || s.Clones["c-1"].ServiceTokenID != "k" || s.Server != "https://a.example" {
		t.Fatalf("%+v %v", s, err)
	}
}

func TestSavedConcurrentUpdatesLoseNothing(t *testing.T) {
	p := filepath.Join(t.TempDir(), "cfg", "config.json")
	var wg sync.WaitGroup
	for g := 0; g < 2; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 50; i++ {
				id := fmt.Sprintf("c-%d-%d", g, i)
				if err := UpdateSaved(p, "", func(s *Saved) error {
					if s.Clones == nil {
						s.Clones = map[string]Clone{}
					}
					s.Clones[id] = Clone{Path: id}
					return nil
				}); err != nil {
					t.Error(err)
					return
				}
			}
		}()
	}
	wg.Wait()
	if s, err := ReadSaved(p, ""); err != nil || len(s.Clones) != 100 {
		t.Fatalf("%d clones, %v", len(s.Clones), err)
	}
}

func TestSavedRefusesPathInRepoAndWritesMode0600(t *testing.T) {
	repo := t.TempDir()
	if err := os.Mkdir(filepath.Join(repo, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(repo, "config.json")
	_, lerr := Load(p, Overrides{}, env(nil), repo)
	if err := UpdateSaved(p, repo, func(*Saved) error { return nil }); err == nil || err.Error() != lerr.Error() {
		t.Fatalf("UpdateSaved: %v, Load: %v", err, lerr)
	}
	if _, err := ReadSaved(p, repo); err == nil || err.Error() != lerr.Error() {
		t.Fatalf("ReadSaved: %v", err)
	}
	if _, err := os.Stat(p); err == nil {
		t.Fatal("file written in repo")
	}
	ok := filepath.Join(t.TempDir(), "config.json")
	if err := UpdateSaved(ok, "", func(s *Saved) error { s.Team = "t"; return nil }); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(ok); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v %v", fi, err)
	}
}

func TestSavedLoadAcceptsTeamAndClonesRefusesUnknown(t *testing.T) {
	p := write(t, t.TempDir(), `{"server":"https://a.example","team":"t","clones":{"c-1":{"path":"/x"}}}`)
	if _, err := Load(p, Overrides{}, env(nil), ""); err != nil {
		t.Fatal(err)
	}
	p = write(t, t.TempDir(), `{"server":"https://a.example","team":"t","bogus":1}`)
	if _, err := Load(p, Overrides{}, env(nil), ""); err == nil || !strings.Contains(err.Error(), "bogus") {
		t.Fatalf("got %v", err)
	}
}

func TestSavedAcceptsPathInUnrelatedRepo(t *testing.T) {
	other := t.TempDir()
	if err := os.Mkdir(filepath.Join(other, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(other, "config.json")
	if err := UpdateSaved(p, t.TempDir(), func(s *Saved) error { s.Team = "t"; return nil }); err != nil {
		t.Fatal(err)
	}
	if s, err := ReadSaved(p, t.TempDir()); err != nil || s.Team != "t" {
		t.Fatalf("%+v %v", s, err)
	}
}
