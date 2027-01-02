package feedapi

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/AindriuB/rig-hq/internal/access"
	"github.com/AindriuB/rig-hq/internal/api"
	"github.com/AindriuB/rig-hq/internal/auth"
	"github.com/AindriuB/rig-hq/internal/httpx"
	"github.com/AindriuB/rig-hq/internal/store/postgres"
)

const streamPage = 500

// StreamStore is the store the stream needs: the feed plus its current head.
type StreamStore interface {
	Store
	FeedHead(ctx context.Context) (postgres.FeedCursor, error)
}

// Wakeups tells the stream that events may have been committed on any node.
type Wakeups interface {
	// Subscribe returns a wake channel and a cancel func. A closed channel
	// means the node is shutting down.
	Subscribe() (<-chan struct{}, func())
}

// StreamDeps are the stream handler's dependencies. A zero Poll, Heartbeat or
// MaxDuration means 5s, 15s or 15m.
type StreamDeps struct {
	Store                        StreamStore
	Wake                         Wakeups
	Shutdown                     context.Context
	Log                          *slog.Logger
	Poll, Heartbeat, MaxDuration time.Duration
}

// StreamRoutes returns GET /v1/events/stream, readable with rig.read. It is
// separate from Routes because streaming also needs wake subscriptions.
func StreamRoutes(d StreamDeps) []api.Route {
	if d.Poll <= 0 {
		d.Poll = 5 * time.Second
	}
	if d.Heartbeat <= 0 {
		d.Heartbeat = 15 * time.Second
	}
	if d.MaxDuration <= 0 {
		d.MaxDuration = 15 * time.Minute
	}
	return []api.Route{{
		Pattern: "GET /v1/events/stream",
		Handler: auth.RequireScope(auth.ScopeRead, http.HandlerFunc(d.stream)),
	}}
}

func (d StreamDeps) stream(w http.ResponseWriter, r *http.Request) {
	q, ok := httpx.Query(w, r, "since", "kind")
	if !ok || !checkEmpty(w, q) {
		return
	}
	// Last-Event-ID, sent by EventSource on reconnect, wins over since.
	start, from, name := q.Get("since"), q.Has("since"), "since"
	if id := r.Header.Get("Last-Event-ID"); id != "" {
		start, from, name = id, true, "Last-Event-ID"
	}
	var after wireCursor
	if from {
		if after, ok = decodeSince(w, name, start); !ok {
			return
		}
	}
	p, ok := auth.FromContext(r.Context())
	if !ok {
		httpx.Problem(w, http.StatusUnauthorized, "UNAUTHENTICATED", "authentication required", nil)
		return
	}
	ctx, stop := context.WithTimeout(r.Context(), d.MaxDuration)
	defer stop()
	rc := http.NewResponseController(w)
	deadline, _ := ctx.Deadline()
	if rc.SetWriteDeadline(deadline) == nil {
		defer rc.SetWriteDeadline(time.Time{})
	}
	if d.Shutdown != nil {
		done := make(chan struct{})
		detach := context.AfterFunc(d.Shutdown, func() { stop(); _ = rc.SetWriteDeadline(time.Now()); close(done) })
		defer func() {
			if !detach() {
				<-done
			}
		}()
	}
	scope, err := access.Resolve(ctx, d.Store.TeamsOf, p)
	if err != nil {
		httpx.StoreError(w, d.Log, err)
		return
	}
	if r.Method == http.MethodHead {
		setStreamHeaders(w)
		w.WriteHeader(http.StatusOK)
		return
	}

	// Subscribe before the first read so a notification during it is kept.
	wake, cancel := d.Wake.Subscribe()
	defer cancel()
	if !from {
		h, err := d.Store.FeedHead(ctx)
		if err != nil {
			httpx.StoreError(w, d.Log, err)
			return
		}
		after = wireCursor{X: h.Xact, P: h.Pos}
	}
	filter := postgres.FeedFilter{Teams: scope.TeamFilter(), Kinds: q["kind"], Limit: streamPage}
	read := func() ([]postgres.FeedItem, error) {
		filter.After = postgres.FeedCursor{Xact: after.X, Pos: after.P}
		return d.Store.Feed(ctx, p.RealmID, filter)
	}
	page, err := read()
	if err != nil {
		httpx.StoreError(w, d.Log, err)
		return
	}

	setStreamHeaders(w)
	w.WriteHeader(http.StatusOK)
	if _, err := w.Write([]byte("retry: 2000\n\n")); err != nil || rc.Flush() != nil {
		return
	}

	poll := time.NewTicker(d.Poll)
	defer poll.Stop()
	beat := time.NewTicker(d.Heartbeat)
	defer beat.Stop()

	for {
		// reading: drain pages until one is short.
		for {
			if ctx.Err() != nil {
				return
			}
			if len(page) > 0 {
				var buf bytes.Buffer
				for _, it := range page {
					if err := writeEvent(&buf, it); err != nil {
						d.Log.Error("events stream: encode", slog.Any("err", err))
						return
					}
				}
				if _, err := w.Write(buf.Bytes()); err != nil || rc.Flush() != nil {
					return
				}
				last := page[len(page)-1].Cursor
				after = wireCursor{X: last.Xact, P: last.Pos}
			}
			if len(page) < streamPage {
				break
			}
			// A full page already forces a read, so this wake is covered.
			select {
			case _, open := <-wake:
				if !open {
					return
				}
			default:
			}
			if ctx.Err() != nil {
				return
			}
			if page, err = read(); err != nil {
				d.logReadErr(ctx, err)
				return
			}
		}
		// waiting
		for waiting := true; waiting; {
			select {
			case <-ctx.Done():
				return

			case _, open := <-wake:
				if !open {
					return
				}
				waiting = false
			case <-poll.C:
				waiting = false
			case <-beat.C:
				if _, err := w.Write([]byte(": keepalive\n\n")); err != nil || rc.Flush() != nil {
					return
				}
			}
		}
		if page, err = read(); err != nil {
			d.logReadErr(ctx, err)
			return
		}
	}
}

func (d StreamDeps) logReadErr(ctx context.Context, err error) {
	if ctx.Err() == nil {
		d.Log.Error("events stream: feed read", slog.Any("err", err))
	}
}

func setStreamHeaders(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("X-Accel-Buffering", "no")
}

// writeEvent writes one SSE message: the cursor as id, the feed item as data.
func writeEvent(buf *bytes.Buffer, it postgres.FeedItem) error {
	var item bytes.Buffer
	if err := appendItem(&item, it); err != nil {
		return err
	}
	buf.WriteString("id: ")
	buf.WriteString(httpx.EncodeCursor(wireCursor{X: it.Cursor.Xact, P: it.Cursor.Pos}))
	buf.WriteByte('\n')
	// Raw events may hold line breaks: one data line per line, as SSE joins
	// them with \n.
	s := strings.ReplaceAll(item.String(), "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	for _, line := range strings.Split(s, "\n") {
		buf.WriteString("data: ")
		buf.WriteString(line)
		buf.WriteByte('\n')
	}
	buf.WriteByte('\n')
	return nil
}
