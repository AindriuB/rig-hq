package ingest_test

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AindriuB/rig-hq/internal/auth"
	"github.com/AindriuB/rig-hq/internal/ingest"
	"github.com/AindriuB/rig-hq/internal/relay"
	"github.com/AindriuB/rig-hq/internal/relay/client"
	"github.com/AindriuB/rig-hq/internal/relay/source"
	"github.com/AindriuB/rig-hq/internal/relay/state"
	"github.com/AindriuB/rig-hq/internal/tasksapi"
)

// The spacing and <&> would not survive a re-encoding anywhere on the way.
func TestUsageEventBytesSurviveRelayAndIngest(t *testing.T) {
	s := newStore(t)
	srv := newServer(t, ingest.Deps{Store: s}, writer)
	mux := http.NewServeMux()
	for _, r := range tasksapi.Routes(tasksapi.Deps{Store: s, Log: slog.Default()}) {
		mux.Handle(r.Pattern, r.Handler)
	}
	reader := auth.Principal{Subject: "root", RealmID: 1, Scopes: []string{auth.ScopeRead, auth.ScopeAdmin}}
	api := auth.Middleware(stubAuth{"tok": reader})(mux)

	usage := `{"v":1, "id":"U1",  "seq":2,"time":"2026-11-28T10:02:00Z","actor":"a","kind":"usage",` +
		`"data":{"source":"claude-code", "model":"m<&>","session":"s1","tokens":{"input":1, "output":2}}}`
	lines := `{"format":1,"event":` + ev(1, "T1", "created", created) + `,"task":{"id":"T1"}}` + "\n" +
		`{"format":1,"event":` + usage + `,"task":{"id":"T1"}}` + "\n"
	dir := t.TempDir()
	out, bin := filepath.Join(dir, "out.txt"), filepath.Join(dir, "rig")
	if err := os.WriteFile(out, []byte(lines), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bin, []byte("#!/bin/sh\ncat '"+out+"'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	st, err := state.Open(filepath.Join(dir, "git"), srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	loop := relay.Loop{Once: true, State: st, Scanner: source.Runner{Bin: bin, Repo: dir},
		Source: client.Source{Repo: repo, Clone: "c1", WorkflowName: "kit-loop", WorkflowVersion: 1},
		Poster: &client.Client{HTTP: srv.Client(), BaseURL: srv.URL, Tokens: testWriter{}}}
	if code := loop.Run(ctx); code != 0 {
		t.Fatalf("relay exit %d", code)
	}

	req := httptest.NewRequest("GET", "/v1/tasks/T1/events", nil)
	req.Header.Set("Authorization", "Bearer tok")
	w := httptest.NewRecorder()
	api.ServeHTTP(w, req)
	if w.Code != 200 || !strings.Contains(w.Body.String(), ","+usage+"]") {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
}
