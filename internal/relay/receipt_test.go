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
