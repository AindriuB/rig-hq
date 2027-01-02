package feedapi_test

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/AindriuB/rig-hq/internal/auth"
	"github.com/AindriuB/rig-hq/internal/feedapi"
	"github.com/AindriuB/rig-hq/internal/store/postgres"
)

type backlogStore struct {
	*headStore
	n int
}

func (s *backlogStore) Feed(ctx context.Context, _ int64, f postgres.FeedFilter) ([]postgres.FeedItem, error) {
	s.n++
	if s.n > 5 {
		return nil, nil
	}
	if s.n > 1 {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(25 * time.Millisecond):
		}
	}
	rows := make([]postgres.FeedItem, f.Limit)
	for i := range rows {
		rows[i].Raw = []byte("{}")
		rows[i].Cursor.Pos = f.After.Pos + int64(i) + 1
	}
	return rows, nil
}

func TestDurationWhileDraining(t *testing.T) {
	s := &backlogStore{headStore: &headStore{}}
	d := feedapi.StreamDeps{Store: s, Wake: newWake(), MaxDuration: 10 * time.Millisecond, Log: slog.Default()}
	m := http.NewServeMux()
	for _, r := range feedapi.StreamRoutes(d) {
		m.Handle(r.Pattern, r.Handler)
	}
	req := httptest.NewRequest("GET", "/v1/events/stream", nil)
	req.Header.Set("Authorization", "Bearer admin")
	w := httptest.NewRecorder()

	auth.Middleware(fakeAuth{})(m).ServeHTTP(w, req)
	if w.Code != 200 || s.n < 1 || s.n > 2 {
		t.Fatalf("status %d reads %d", w.Code, s.n)
	}
}

type shutdownStore struct {
	*headStore
	cancel      context.CancelFunc
	interrupted bool
}

func (s *shutdownStore) FeedHead(ctx context.Context) (postgres.FeedCursor, error) {
	s.cancel()
	select {
	case <-ctx.Done():
		s.interrupted = true
	case <-time.After(2 * time.Second):
	}
	return postgres.FeedCursor{}, context.Canceled
}

func TestShutdownInterruptsInitialHeadRead(t *testing.T) {
	shutdown, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := &shutdownStore{headStore: &headStore{}, cancel: cancel}
	d := feedapi.StreamDeps{Store: s, Wake: newWake(), Shutdown: shutdown, Log: slog.Default()}
	m := http.NewServeMux()
	for _, r := range feedapi.StreamRoutes(d) {
		m.Handle(r.Pattern, r.Handler)
	}
	req := httptest.NewRequest("GET", "/v1/events/stream", nil)
	req.Header.Set("Authorization", "Bearer admin")
	auth.Middleware(fakeAuth{})(m).ServeHTTP(httptest.NewRecorder(), req)
	if !s.interrupted {
		t.Fatal("feed head read outlived shutdown")
	}
}
