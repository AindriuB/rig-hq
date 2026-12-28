package feedapi_test

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AindriuB/rig-hq/internal/auth"
	"github.com/AindriuB/rig-hq/internal/feedapi"
	"github.com/AindriuB/rig-hq/internal/store/postgres"
	"github.com/AindriuB/rig-hq/internal/store/postgres/pgtest"
)

type headStore struct {
	*postgres.Store
	head postgres.FeedCursor
	err  error
}

func (h *headStore) FeedHead(context.Context) (postgres.FeedCursor, error) { return h.head, h.err }

type fakeWake struct {
	ch         chan struct{}
	cancelled  atomic.Int32
	subscribed atomic.Int32
}

func newWake() *fakeWake { return &fakeWake{ch: make(chan struct{}, 1)} }

func (f *fakeWake) Subscribe() (<-chan struct{}, func()) {
	f.subscribed.Add(1)
	return f.ch, func() { f.cancelled.Add(1) }
}

func (f *fakeWake) wake() {
	select {
	case f.ch <- struct{}{}:
	default:
	}
}

type streamEnv struct {
	s    *headStore
	wake *fakeWake
	srv  *httptest.Server
	feed http.Handler
	n    int
}

func streamSetup(t *testing.T, mod func(*feedapi.StreamDeps)) *streamEnv {
	t.Helper()
	pg := pgtest.New(t)
	e := &streamEnv{s: &headStore{Store: pg}, wake: newWake()}
	d := feedapi.StreamDeps{Store: e.s, Wake: e.wake, Log: slog.Default(), Poll: time.Hour, Heartbeat: time.Hour, MaxDuration: time.Hour}
	if mod != nil {
		mod(&d)
	}
	mux := http.NewServeMux()
	for _, rt := range feedapi.StreamRoutes(d) {
		mux.Handle(rt.Pattern, rt.Handler)
	}
	for _, rt := range feedapi.Routes(feedapi.Deps{Store: pg, Log: slog.Default()}) {
		mux.Handle(rt.Pattern, rt.Handler)
	}
	e.feed = auth.Middleware(fakeAuth{})(mux)
	e.srv = httptest.NewServer(e.feed)
	t.Cleanup(e.srv.Close)
	return e
}

type sseMsg struct {
	id   string
	data string // data lines joined with \n
	raw  string
}

type sseConn struct {
	resp   *http.Response
	msgs   chan sseMsg
	done   chan struct{}
	cancel context.CancelFunc
}

func (e *streamEnv) open(t *testing.T, tok, target string, hdr map[string]string) *sseConn {
	t.Helper()
	cctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(cctx, "GET", e.srv.URL+target, nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	t.Cleanup(cancel)
	c := &sseConn{resp: resp, msgs: make(chan sseMsg, 100), done: make(chan struct{}), cancel: cancel}
	go func() {
		defer close(c.done)
		defer close(c.msgs)
		sc := bufio.NewScanner(resp.Body)
		sc.Buffer(make([]byte, 1<<20), 1<<20)
		var m sseMsg
		var data []string
		for sc.Scan() {
			l := sc.Text()
			m.raw += l + "\n"
			switch {
			case l == "":
				if m.id != "" || data != nil {
					m.data = strings.Join(data, "\n")
					c.msgs <- m
				}
				m, data = sseMsg{}, nil
			case strings.HasPrefix(l, "id: "):
				m.id = l[4:]
			case strings.HasPrefix(l, "data: "):
				data = append(data, l[6:])
			}
		}
	}()
	return c
}

func (c *sseConn) next(t *testing.T) sseMsg {
	t.Helper()
	select {
	case m, ok := <-c.msgs:
		if !ok {
			t.Fatal("stream ended")
		}
		return m
	case <-time.After(30 * time.Second):
		t.Fatal("no message")
	}
	return sseMsg{}
}

// feedItems returns the feed's items and cursors for comparison.
func feedItems(t *testing.T, e *streamEnv, n int) (items []string, cursors []string) {
	t.Helper()
	var b struct {
		Items []json.RawMessage `json:"items"`
		Next  string            `json:"next"`
	}
	cur := ""
	for i := 0; i < n; i++ {
		target := "/v1/events?limit=1"
		if cur != "" {
			target += "&since=" + cur
		}
		w := get(e.feed, "admin", target)
		if err := json.Unmarshal(w.Body.Bytes(), &b); err != nil || len(b.Items) != 1 {
			t.Fatalf("feed page %d: %s", i, w.Body)
		}
		items = append(items, string(b.Items[0]))
		cursors = append(cursors, b.Next)
		cur = b.Next
	}
	return
}

func appendN(t *testing.T, e *streamEnv, recs ...postgres.EventRecord) {
	t.Helper()
	if _, _, err := e.s.AppendEvents(ctx, 1, recs); err != nil {
		t.Fatal(err)
	}
	e.n += len(recs)
	feedSettle(t, e.s.Store, e.n)
}

func TestStreamDelivers(t *testing.T) {
	e := streamSetup(t, func(d *feedapi.StreamDeps) { d.Poll = 20 * time.Millisecond })
	c := e.open(t, "admin", "/v1/events/stream", nil)
	if h := c.resp.Header; h.Get("Content-Type") != "text/event-stream" || h.Get("Cache-Control") != "no-cache" || h.Get("X-Accel-Buffering") != "no" {
		t.Fatalf("headers %v", h)
	}
	appendN(t, e, rec("r", "t1", "01A", "note", ""), rec("r", "", "01B", "note", ""), rec("r", "t1", "01C", "note", ""))
	items, cursors := feedItems(t, e, 3)
	for i := range items {
		m := c.next(t)
		if m.id != cursors[i] || m.data != items[i] {
			t.Fatalf("item %d: id %q data %q; want %q %q", i, m.id, m.data, cursors[i], items[i])
		}
	}
}

func TestStreamResume(t *testing.T) {
	e := streamSetup(t, nil)
	appendN(t, e, rec("r", "", "01A", "note", ""), rec("r", "", "01B", "note", ""), rec("r", "", "01C", "note", ""))
	items, cursors := feedItems(t, e, 3)
	check := func(c *sseConn, from int) {
		t.Helper()
		for i := from; i < 3; i++ {
			if m := c.next(t); m.id != cursors[i] || m.data != items[i] {
				t.Fatalf("want item %d, got %q", i, m.id)
			}
		}
	}
	check(e.open(t, "admin", "/v1/events/stream", map[string]string{"Last-Event-ID": cursors[0]}), 1)
	check(e.open(t, "admin", "/v1/events/stream?since="+cursors[0], nil), 1)
	check(e.open(t, "admin", "/v1/events/stream?since="+cursors[0], map[string]string{"Last-Event-ID": cursors[1]}), 2)
}

func TestStreamStartsAtHead(t *testing.T) {
	e := streamSetup(t, func(d *feedapi.StreamDeps) { d.Poll = 20 * time.Millisecond })
	appendN(t, e, rec("r", "", "01A", "note", ""), rec("r", "", "01B", "note", ""))
	_, cursors := feedItems(t, e, 2)
	last := e.s.Store
	rows, err := last.Feed(ctx, 1, postgres.FeedFilter{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	e.s.head = rows[1].Cursor
	c := e.open(t, "admin", "/v1/events/stream", nil)
	appendN(t, e, rec("r", "", "01C", "note", ""))
	m := c.next(t)
	if m.id == cursors[0] || m.id == cursors[1] || !strings.Contains(m.data, `"01C"`) {
		t.Fatalf("got %q %q", m.id, m.data)
	}
}

func TestStreamWakeAndPoll(t *testing.T) {
	e := streamSetup(t, nil) // Poll 1h: only a wake reads
	c := e.open(t, "admin", "/v1/events/stream", nil)
	appendN(t, e, rec("r", "", "01A", "note", ""))
	e.wake.wake()
	if m := c.next(t); !strings.Contains(m.data, `"01A"`) {
		t.Fatalf("%q", m.data)
	}

	e2 := streamSetup(t, func(d *feedapi.StreamDeps) { d.Poll = 50 * time.Millisecond })
	c2 := e2.open(t, "admin", "/v1/events/stream", nil)
	appendN(t, e2, rec("r", "", "01B", "note", ""))
	if m := c2.next(t); !strings.Contains(m.data, `"01B"`) {
		t.Fatalf("%q", m.data)
	}
}

func TestStreamHeartbeat(t *testing.T) {
	e := streamSetup(t, func(d *feedapi.StreamDeps) { d.Heartbeat = 20 * time.Millisecond })
	rec := httptest.NewRecorder()
	ctx2, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	req := httptest.NewRequest("GET", "/v1/events/stream", nil).WithContext(ctx2)
	req.Header.Set("Authorization", "Bearer admin")
	e.feed.ServeHTTP(rec, req)
	if !strings.Contains(rec.Body.String(), ": keepalive\n\n") || !strings.HasPrefix(rec.Body.String(), "retry: 2000\n\n") {
		t.Fatalf("body %q", rec.Body)
	}
}

func TestStreamEnds(t *testing.T) {
	run := func(name string, mod func(*feedapi.StreamDeps), trigger func(*streamEnv, context.CancelFunc)) {
		t.Run(name, func(t *testing.T) {
			e := streamSetup(t, mod)
			rctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			req := httptest.NewRequest("GET", "/v1/events/stream", nil).WithContext(rctx)
			req.Header.Set("Authorization", "Bearer admin")
			w := httptest.NewRecorder()
			done := make(chan struct{})
			go func() { e.feed.ServeHTTP(w, req); close(done) }()
			time.Sleep(100 * time.Millisecond)
			trigger(e, cancel)
			select {
			case <-done:
			case <-time.After(time.Second):
				t.Fatal("handler did not return within 1s")
			}
			if n := e.wake.cancelled.Load(); n != 1 {
				t.Fatalf("subscription cancelled %d times", n)
			}
		})
	}
	run("wake closed", nil, func(e *streamEnv, _ context.CancelFunc) { close(e.wake.ch) })
	run("ctx cancelled", nil, func(_ *streamEnv, cancel context.CancelFunc) { cancel() })
	run("max duration", func(d *feedapi.StreamDeps) { d.MaxDuration = 100 * time.Millisecond }, func(*streamEnv, context.CancelFunc) {})
}

func TestStreamMultilineRaw(t *testing.T) {
	e := streamSetup(t, func(d *feedapi.StreamDeps) { d.Poll = 20 * time.Millisecond })
	c := e.open(t, "admin", "/v1/events/stream", nil)
	raw := "{\"v\":1,\r\n\"id\":\"01A\",\n\"seq\":1,\"time\":\"2026-11-28T10:00:00Z\",\"actor\":\"a\",\"kind\":\"note\"}"
	appendN(t, e, rec("r", "", "01A", "note", raw))
	m := c.next(t)
	if strings.Count(m.raw, "data: ") < 3 {
		t.Fatalf("not split: %q", m.raw)
	}
	var it struct {
		Event json.RawMessage `json:"event"`
	}
	if err := json.Unmarshal([]byte(m.data), &it); err != nil {
		t.Fatal(err)
	}
	var got, want any
	if json.Unmarshal(it.Event, &got) != nil || json.Unmarshal([]byte(raw), &want) != nil {
		t.Fatal("decode")
	}
	g, _ := json.Marshal(got)
	wnt, _ := json.Marshal(want)
	if string(g) != string(wnt) {
		t.Fatalf("%s != %s", g, wnt)
	}
}

func TestStreamErrors(t *testing.T) {
	e := streamSetup(t, nil)
	for _, c := range []struct {
		tok, target, lei, code string
		status                 int
	}{
		{"admin", "/v1/events/stream?bogus=1", "", "UNKNOWN_PARAMETER", 400},
		{"admin", "/v1/events/stream?since=", "", "INVALID_PARAMETER", 400},
		{"admin", "/v1/events/stream?kind=", "", "INVALID_PARAMETER", 400},
		{"admin", "/v1/events/stream?since=%25%25", "", "INVALID_CURSOR", 400},
		{"admin", "/v1/events/stream", "%%", "INVALID_CURSOR", 400},
		{"admin", "/v1/events/stream?limit=1", "", "UNKNOWN_PARAMETER", 400},
		{"noread", "/v1/events/stream", "", "", 403},
	} {
		req := httptest.NewRequest("GET", c.target, nil)
		req.Header.Set("Authorization", "Bearer "+c.tok)
		if c.lei != "" {
			req.Header.Set("Last-Event-ID", c.lei)
		}
		w := httptest.NewRecorder()
		e.feed.ServeHTTP(w, req)
		if w.Code != c.status || !strings.Contains(w.Body.String(), c.code) || strings.Contains(w.Header().Get("Content-Type"), "text/event-stream") {
			t.Errorf("%s %q: %d %s %s", c.target, c.lei, w.Code, w.Header().Get("Content-Type"), w.Body)
		}
	}
	e.s.err = errors.New("boom")
	w := get(e.feed, "admin", "/v1/events/stream")
	if w.Code < 500 || strings.Contains(w.Header().Get("Content-Type"), "text/event-stream") ||
		!strings.Contains(w.Header().Get("Content-Type"), "problem+json") {
		t.Fatalf("FeedHead error: %d %s %s", w.Code, w.Header().Get("Content-Type"), w.Body)
	}
}

func TestStreamCursorErrorNames(t *testing.T) {
	e := streamSetup(t, nil)
	for _, c := range []struct{ target, lei, want, not string }{
		{"/v1/events/stream", "%%", "Last-Event-ID", "since"},
		{"/v1/events/stream?since=%25%25", "", "since", "Last-Event-ID"},
	} {
		req := httptest.NewRequest("GET", c.target, nil)
		req.Header.Set("Authorization", "Bearer admin")
		if c.lei != "" {
			req.Header.Set("Last-Event-ID", c.lei)
		}
		w := httptest.NewRecorder()
		e.feed.ServeHTTP(w, req)
		if b := w.Body.String(); w.Code != 400 || !strings.Contains(b, c.want) || strings.Contains(b, c.not) {
			t.Errorf("%s: %d %s", c.target, w.Code, b)
		}
	}
}

func TestStreamScope(t *testing.T) {
	e := streamSetup(t, func(d *feedapi.StreamDeps) { d.Poll = 20 * time.Millisecond })
	for _, f := range []func() error{
		func() error { return e.s.CreateTeam(ctx, 1, "a") },
		func() error { return e.s.AddMember(ctx, 1, "a", "ann") },
		func() error { return e.s.MapRepo(ctx, 1, "a", "ra") },
	} {
		if err := f(); err != nil {
			t.Fatal(err)
		}
	}
	ann := e.open(t, "ann", "/v1/events/stream", nil)
	kind := e.open(t, "admin", "/v1/events/stream?kind=transition", nil)
	appendN(t, e, rec("rb", "", "01X", "note", ""), rec("ra", "", "01A", "note", ""),
		rec("rb", "", "01Y", "transition", ""), rec("ra", "", "01B", "transition", ""))
	for _, id := range []string{`"01A"`, `"01B"`} {
		if m := ann.next(t); !strings.Contains(m.data, id) {
			t.Fatalf("ann want %s got %q", id, m.data)
		}
	}
	for _, id := range []string{`"01Y"`, `"01B"`} {
		if m := kind.next(t); !strings.Contains(m.data, id) {
			t.Fatalf("kind want %s got %q", id, m.data)
		}
	}
	select {
	case m := <-ann.msgs:
		t.Fatalf("ann extra %q", m.data)
	case <-time.After(150 * time.Millisecond):
	}
}

func TestStreamHead(t *testing.T) {
	e := streamSetup(t, nil)
	req, _ := http.NewRequest("HEAD", e.srv.URL+"/v1/events/stream", nil)
	req.Header.Set("Authorization", "Bearer admin")
	done := make(chan struct{})
	var resp *http.Response
	var err error
	go func() { resp, err = http.DefaultClient.Do(req); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("HEAD waited")
	}
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("%d %v", resp.StatusCode, resp.Header)
	}
	if b := make([]byte, 1); func() bool { n, _ := resp.Body.Read(b); return n > 0 }() {
		t.Fatal("HEAD had a body")
	}
	if n := e.wake.subscribed.Load(); n != 0 {
		t.Fatalf("HEAD subscribed to wake %d times; handler must return before streaming", n)
	}
}

func TestStreamWorkflowMatchesPage(t *testing.T) {
	e := streamSetup(t, func(d *feedapi.StreamDeps) { d.Poll = 20 * time.Millisecond })
	feedWorkflowAppend(t, e.s.Store,
		rec("r", "t1", "01A", "created", feedWorkflowRaw("01A", `{"name":"wf","version":4}`)),
		rec("r", "", "01B", "note", ""),
	)
	feedWorkflowRefresh(t, e.s.Store, "r", "t1")
	feedSettle(t, e.s.Store, 2)
	items, _ := feedItems(t, e, 2)
	c := e.open(t, "admin", "/v1/events/stream", nil)
	for i, want := range []string{`{"name":"wf","version":4}`, `null`} {
		m := c.next(t)
		var it feedWorkflowItem
		if err := json.Unmarshal([]byte(m.data), &it); err != nil {
			t.Fatal(err)
		}
		if m.data != items[i] || string(it.Workflow) != want {
			t.Fatalf("frame %d: %q page %q want workflow %s", i, m.data, items[i], want)
		}
	}
}
