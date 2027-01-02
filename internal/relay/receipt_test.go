package relay

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/AindriuB/rig-hq/internal/relay/client"
)

func TestCursorRequiresCompleteReceipt(t *testing.T) {
	for b, want := range map[string]int{
		"null": 0, "{}": 0, `{"accepted":0,"duplicates":0,"gaps":[]}`: 0,
		`{"accepted":1,"duplicates":0,"gaps":[]}`:                      1,
		`{"accepted":0,"duplicates":1,"gaps":[],"gapsTruncated":true}`: 1,
	} {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(b)) }))
		r := newRig(1)
		r.loop.Poster = &client.Client{BaseURL: s.URL, Tokens: staticToken{}}
		r.loop.Wait = func(context.Context, time.Duration) error { return context.Canceled }
		code := r.loop.Run(context.Background())
		s.Close()
		if r.st.commits != want || (code == 0) != (want == 1) {
			t.Fatalf("%s exit=%d commits=%d", b, code, r.st.commits)
		}
	}
}

func TestContinuousRunRetriesInvalidReceipt(t *testing.T) {
	r := newRig(1)
	r.loop.Once = false
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		calls++
		switch calls {
		case 1:
			w.Write([]byte("<html>temporary proxy error</html>"))
		case 2:
			w.Write([]byte(`{"accepted":0,"duplicates":0,"gaps":[]}`))
		default:
			w.Write([]byte(`{"accepted":0,"duplicates":1,"gaps":[]}`))
		}
	}))
	defer srv.Close()
	r.loop.Poster = &client.Client{BaseURL: srv.URL, Tokens: staticToken{}}
	waits := 0
	r.loop.Wait = func(_ context.Context, d time.Duration) error {
		waits++
		if waits > 2 {
			return context.Canceled
		}
		if r.st.commits != 0 || d != minBackoff<<uint(waits-1) {
			t.Fatalf("wait %d, %s, commits %d", waits, d, r.st.commits)
		}
		return nil
	}
	if code := r.loop.Run(context.Background()); code != 0 || calls != 3 || r.sc.calls != 1 || r.st.commits != 1 {
		t.Fatalf("exit %d requests %d scans %d commits %d: %s", code, calls, r.sc.calls, r.st.commits, r.logs)
	}
}
