package multi

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// move is mv: the folder keeps its clone id, its cursor and what it delivered.
func (h *harness) move(r *testRepo, name string) *testRepo {
	h.t.Helper()
	dir := filepath.Join(filepath.Dir(r.path), name)
	must(h.t, os.Rename(r.path, dir))
	return &testRepo{t: h.t, name: name, path: dir, commonDir: filepath.Join(dir, ".git"), n: r.n + 100}
}

func TestServeAFolderWhoseEntryAnotherRecordNamesEndsNoToken(t *testing.T) {
	t.Parallel()
	h, s, app := original(t)
	old := h.move(app, "app-old")
	old.git("remote", "set-url", "origin", origin("fork"))
	old.record(h.home)
	// Cloned again at the old path, whose record names the entry of app-old's id.
	fresh := h.repo("app", origin("app"))
	fresh.n = 200
	h.start()
	h.bothArrive(s, fresh, old)
	h.stop()
	h.start()
	h.bothArrive(s, fresh, old)
	if n := s.ended(); n != 0 {
		t.Fatalf("%d tokens ended", n)
	}
}

func TestServeACopyThatJoinsWhileTheOriginalIsAwayLeavesItsLogin(t *testing.T) {
	t.Parallel()
	h, s, app := original(t)
	two := h.copyRepo(app, "app2", origin("app2"))
	two.record(h.home)
	away := filepath.Join(t.TempDir(), "away")
	must(t, os.Rename(app.path, away))
	h.start()
	h.arrives(s, two.event(), 15*time.Second)
	must(t, os.Rename(away, app.path))
	h.arrives(s, app.event(), 25*time.Second)
	if n := s.ended(); n != 0 {
		t.Fatalf("%d tokens ended", n)
	}
}
