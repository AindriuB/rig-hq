package ingest_test

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/AindriuB/rig-eventlog"
	"github.com/AindriuB/rig-hq/internal/auth"
	"github.com/AindriuB/rig-hq/internal/ingest"
	"github.com/AindriuB/rig-hq/internal/projection"
	"github.com/AindriuB/rig-hq/internal/store/postgres"
	"github.com/AindriuB/rig-hq/internal/store/postgres/pgtest"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

var ctx = context.Background()

const repo = "example.com/org/repo"

type stubAuth map[string]auth.Principal

func (a stubAuth) Authenticate(_ context.Context, tok string) (auth.Principal, error) {
	if p, ok := a[tok]; ok {
		return p, nil
	}
	return auth.Principal{}, auth.ErrInvalidToken
}

var writer = auth.Principal{Subject: "alice", RealmID: 1, Scopes: []string{auth.ScopeEventsWrite}}

func newServer(t *testing.T, d ingest.Deps, p auth.Principal) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	for _, r := range ingest.Routes(d) {
		mux.Handle(r.Pattern, r.Handler)
	}
	srv := httptest.NewServer(auth.Middleware(stubAuth{"tok": p})(mux))
	t.Cleanup(srv.Close)
	return srv
}

type resp struct {
	Status int
	Header http.Header
	Body   []byte
}

func (r resp) json(t *testing.T) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(r.Body, &m); err != nil {
		t.Fatalf("body %q: %v", r.Body, err)
	}
	return m
}

func post(t *testing.T, srv *httptest.Server, body string, hdr map[string]string) resp {
	t.Helper()
	req, _ := http.NewRequest("POST", srv.URL+"/v1/events", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer tok")
	req.Header.Set("Content-Type", "application/json")
	for k, v := range hdr {
		if v == "" {
			req.Header.Del(k)
		} else {
			req.Header.Set(k, v)
		}
	}
	res, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return resp{res.StatusCode, res.Header, b}
}

func ev(seq int, id, kind, data string) string {
	return fmt.Sprintf(`{"v":1,"id":%q,"seq":%d,"time":"2026-11-28T10:%02d:00Z","actor":"a","kind":%q,"data":%s}`,
		id, seq, seq%60, kind, data)
}

func item(task, event string) string {
	tb, _ := json.Marshal(task)
	return fmt.Sprintf(`{"task":%s,"event":%s}`, tb, event)
}

func batch(items ...string) string {
	return `{"source":{"repo":"` + repo + `","clone":"c1","workflow":{"name":"kit-loop","version":1}},"events":[` +
		strings.Join(items, ",") + `]}`
}

const created = `{"short":"t-1","slug":"s","title":"T","state":"new","workflow":{"name":"kit-loop","version":1}}`

func threeEvents() string {
	return batch(
		item("T1", ev(1, "T1", "created", created)),
		item("T1", ev(2, "E2", "transition", `{"from":"new","to":"doing"}`)),
		item("", ev(1, "N1", "note", `{"text":"hi"}`)),
	)
}

func count(t *testing.T, s *postgres.Store) int {
	t.Helper()
	evs, err := s.TaskEvents(ctx, 1, repo, "T1")
	if err != nil {
		t.Fatal(err)
	}
	notes, _ := s.TaskEvents(ctx, 1, repo, "")
	return len(evs) + len(notes)
}

func TestIngestAccepts(t *testing.T) {
	s := newStore(t)
	srv := newServer(t, ingest.Deps{Store: s}, writer)
	r := post(t, srv, threeEvents(), nil)
	if r.Status != 200 {
		t.Fatalf("%d %s", r.Status, r.Body)
	}
	if got := strings.TrimSpace(string(r.Body)); got != `{"accepted":3,"duplicates":0,"gaps":[]}` {
		t.Fatalf("body %s", got)
	}
	row, err := s.TaskRowByKey(ctx, 1, repo, "T1")
	if err != nil || row.State != "doing" || row.EventCount != 2 || !reflect.DeepEqual(row.Developers, []string{"alice"}) {
		t.Fatalf("row %+v %v", row, err)
	}
	// Events carry the principal's subject, realm and the source's clone;
	// developers, repos and sources rows exist.
	pool := rawPool(t, s)
	var n int
	if err := pool.QueryRow(ctx, `select count(*) from events where realm_id=1 and developer='alice' and clone_id='c1' and repo_key=$1`, repo).Scan(&n); err != nil || n != 3 {
		t.Fatalf("events %d %v", n, err)
	}
	for _, q := range []string{
		`select count(*) from developers where realm_id=1 and subject='alice'`,
		`select count(*) from repos where realm_id=1 and repo_key='` + repo + `'`,
		`select count(*) from sources where realm_id=1 and repo_key='` + repo + `' and clone_id='c1' and developer='alice' and workflow_name='kit-loop' and workflow_version=1`,
	} {
		if err := pool.QueryRow(ctx, q).Scan(&n); err != nil || n != 1 {
			t.Fatalf("%s: %d %v", q, n, err)
		}
	}
}

func TestIngestFoldOncePerTask(t *testing.T) {
	s := newStore(t)
	var mu sync.Mutex
	calls := 0
	fold := func(e []eventlog.Event, d []string) (postgres.TaskRow, bool, error) {
		mu.Lock()
		calls++
		mu.Unlock()
		return projection.Fold(e, d)
	}
	srv := newServer(t, ingest.Deps{Store: s, Fold: fold}, writer)
	r := post(t, srv, batch(
		item("T1", ev(1, "T1", "created", created)),
		item("T1", ev(2, "E2", "transition", `{"from":"new","to":"doing"}`)),
		item("T2", ev(1, "T2", "created", created)),
		item("", ev(1, "N1", "note", `{"text":"hi"}`)),
	), nil)
	if r.Status != 200 {
		t.Fatalf("%d %s", r.Status, r.Body)
	}
	if calls != 2 {
		t.Fatalf("fold calls %d, want 2", calls)
	}
}

func TestIngestIdempotent(t *testing.T) {
	s := newStore(t)
	srv := newServer(t, ingest.Deps{Store: s}, writer)
	post(t, srv, threeEvents(), nil)
	r := post(t, srv, threeEvents(), nil)
	if got := strings.TrimSpace(string(r.Body)); r.Status != 200 || got != `{"accepted":0,"duplicates":3,"gaps":[]}` {
		t.Fatalf("%d %s", r.Status, r.Body)
	}
	t.Run("refreshes", func(t *testing.T) {
		if _, err := rawPool(t, s).Exec(ctx, `delete from tasks`); err != nil {
			t.Fatal(err)
		}
		if r := post(t, srv, threeEvents(), nil); r.Status != 200 {
			t.Fatalf("%d %s", r.Status, r.Body)
		}
		if row, err := s.TaskRowByKey(ctx, 1, repo, "T1"); err != nil || row.State != "doing" {
			t.Fatalf("%+v %v", row, err)
		}
	})
}

func TestIngestPoison(t *testing.T) {
	good := ev(1, "OK", "note", `{}`)
	with := func(old, new string) string {
		e := strings.Replace(ev(2, "BAD", "note", `{}`), old, new, 1)
		if e == ev(2, "BAD", "note", `{}`) {
			t.Fatalf("no replacement %q", old)
		}
		return e
	}
	cases := []struct{ name, event, field string }{
		{"NUL in actor", with(`"actor":"a"`, `"actor":"a\u0000"`), "actor"},
		{"NUL in id", with(`"id":"BAD"`, `"id":"B\u0000D"`), "id"},
		{"NUL in kind", with(`"kind":"note"`, `"kind":"no\u0000te"`), "kind"},
		{"seq too big", with(`"seq":2`, `"seq":2147483648`), "seq"},
		{"seq zero", with(`"seq":2`, `"seq":0`), "seq"},
		{"seq negative", with(`"seq":2`, `"seq":-5`), "seq"},
		{"v too big", with(`"v":1`, `"v":2147483648`), "v"},
		{"id 129 bytes", with(`"id":"BAD"`, `"id":"`+strings.Repeat("x", 129)+`"`), "id"},
		{"empty id", with(`"id":"BAD"`, `"id":""`), "id"},
		{"kind 129 bytes", with(`"kind":"note"`, `"kind":"`+strings.Repeat("k", 129)+`"`), "kind"},
		{"actor 1025 bytes", with(`"actor":"a"`, `"actor":"`+strings.Repeat("a", 1025)+`"`), "actor"},
		{"seq as string", with(`"seq":2`, `"seq":"2"`), "seq"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := newStore(t)
			srv := newServer(t, ingest.Deps{Store: s}, writer)
			r := post(t, srv, batch(item("", good), item("", c.event)), nil)
			assertProblem(t, r, 422, "INVALID_EVENTS")
			errs := r.json(t)["errors"].([]any)
			if len(errs) != 1 {
				t.Fatalf("errors %v", errs)
			}
			e := errs[0].(map[string]any)
			if e["index"] != float64(1) || e["field"] != c.field {
				t.Fatalf("error %v", e)
			}
			if n := count(t, s); n != 0 {
				t.Fatalf("%d events written", n)
			}
		})
	}
	t.Run("NUL in task", func(t *testing.T) {
		s := newStore(t)
		srv := newServer(t, ingest.Deps{Store: s}, writer)
		r := post(t, srv, batch(item("", good), item("T\u0000", ev(2, "BAD", "note", `{}`))), nil)
		assertProblem(t, r, 422, "INVALID_EVENTS")
		e := r.json(t)["errors"].([]any)[0].(map[string]any)
		if e["index"] != float64(1) || e["field"] != "task" {
			t.Fatalf("error %v", e)
		}
		if n := count(t, s); n != 0 {
			t.Fatalf("%d events written", n)
		}
	})
	t.Run("task 129 bytes", func(t *testing.T) {
		s := newStore(t)
		srv := newServer(t, ingest.Deps{Store: s}, writer)
		r := post(t, srv, batch(item(strings.Repeat("t", 129), ev(2, "BAD", "note", `{}`))), nil)
		assertProblem(t, r, 422, "INVALID_EVENTS")
	})
	t.Run("accepted oddities", func(t *testing.T) {
		s := newStore(t)
		srv := newServer(t, ingest.Deps{Store: s}, writer)
		odd := []string{
			ev(1, "U1", "mystery-kind", `{}`),
			strings.Replace(ev(2, "U2", "note", `{}`), `"v":1`, `"v":99`, 1),
			strings.Replace(ev(3, "U3", "note", `{}`), `"v":1`, `"v":-2147483648`, 1),
			strings.Replace(ev(4, "U4", "note", `{}`), `"time":"2026`, `"time":"0001`, 1),
			strings.Replace(ev(5, "U5", "note", `{}`), `"time":"2026`, `"time":"9999`, 1),
			strings.Replace(ev(6, "U6", "note", `{}`), `{}`, `{"x":"\u0000"}`, 1),
			ev(2147483647, "U7", "note", `{}`),
		}
		var items []string
		for _, e := range odd {
			items = append(items, item("", e))
		}
		r := post(t, srv, batch(items...), nil)
		if r.Status != 200 || r.json(t)["accepted"] != float64(len(odd)) {
			t.Fatalf("%d %s", r.Status, r.Body)
		}
	})
}

func TestIngestPoisonListsAll(t *testing.T) {
	s := newStore(t)
	srv := newServer(t, ingest.Deps{Store: s}, writer)
	r := post(t, srv, batch(
		item("", ev(0, "A", "note", `{}`)),
		item("", ev(1, "B", "note", `{}`)),
		item("", ev(2147483648, "C", "note", `{}`)),
	), nil)
	assertProblem(t, r, 422, "INVALID_EVENTS")
	errs := r.json(t)["errors"].([]any)
	if len(errs) != 2 {
		t.Fatalf("errors %v", errs)
	}
	a, c := errs[0].(map[string]any), errs[1].(map[string]any)
	if a["index"] != float64(0) || a["id"] != "A" || c["index"] != float64(2) || c["id"] != "C" {
		t.Fatalf("errors %v", errs)
	}
	if n := count(t, s); n != 0 {
		t.Fatalf("%d events written", n)
	}
}

func assertProblem(t *testing.T, r resp, status int, code string) {
	t.Helper()
	if r.Status != status {
		t.Fatalf("status %d want %d: %s", r.Status, status, r.Body)
	}
	if ct := r.Header.Get("Content-Type"); ct != "application/problem+json" {
		t.Fatalf("content type %q", ct)
	}
	if got := r.json(t)["code"]; got != code {
		t.Fatalf("code %v want %s: %s", got, code, r.Body)
	}
}

func TestIngestEnvelope(t *testing.T) {
	okEvent := item("", ev(1, "N1", "note", `{}`))
	withSource := func(src string) string { return `{"source":` + src + `,"events":[` + okEvent + `]}` }
	const goodSrc = `{"repo":"` + repo + `","clone":"c1","workflow":{"name":"w","version":1}}`
	cases := []struct {
		name   string
		body   string
		hdr    map[string]string
		scopes []string
		status int
		code   string
		header [2]string
	}{
		{name: "no scope", body: batch(okEvent), scopes: []string{auth.ScopeRead}, status: 403, code: "INSUFFICIENT_SCOPE"},
		{name: "empty subject", body: batch(okEvent), status: 403, code: "INVALID_PRINCIPAL"},
		{name: "subject over 256", body: batch(okEvent), status: 403, code: "INVALID_PRINCIPAL"},
		{name: "subject with NUL", body: batch(okEvent), status: 403, code: "INVALID_PRINCIPAL"},
		{name: "wrong content type", body: batch(okEvent), hdr: map[string]string{"Content-Type": "text/plain"}, status: 415, code: "UNSUPPORTED_MEDIA_TYPE", header: [2]string{"Accept", "application/json"}},
		{name: "missing content type", body: batch(okEvent), hdr: map[string]string{"Content-Type": ""}, status: 415, code: "UNSUPPORTED_MEDIA_TYPE", header: [2]string{"Accept", "application/json"}},
		{name: "gzip", body: batch(okEvent), hdr: map[string]string{"Content-Encoding": "gzip"}, status: 415, code: "UNSUPPORTED_MEDIA_TYPE", header: [2]string{"Accept-Encoding", "identity"}},
		{name: "not json", body: `nope`, status: 400, code: "MALFORMED_BODY"},
		{name: "empty body", body: ``, status: 400, code: "MALFORMED_BODY"},
		{name: "trailing data", body: batch(okEvent) + ` {}`, status: 400, code: "MALFORMED_BODY"},
		{name: "array body", body: `[]`, status: 400, code: "MALFORMED_BODY"},
		{name: "missing source", body: `{"events":[]}`, status: 400, code: "MALFORMED_BODY"},
		{name: "missing events", body: `{"source":` + goodSrc + `}`, status: 400, code: "MALFORMED_BODY"},
		{name: "unknown source member", body: withSource(`{"repo":"` + repo + `","clone":"c","workflow":{"name":"w","version":1},"x":1}`), status: 400, code: "MALFORMED_BODY"},
		{name: "unknown item member", body: `{"source":` + goodSrc + `,"events":[{"task":"","event":{},"developer":"x"}]}`, status: 400, code: "MALFORMED_BODY"},
		{name: "event not object", body: `{"source":` + goodSrc + `,"events":[{"task":"","event":"x"}]}`, status: 400, code: "MALFORMED_BODY"},
		{name: "event missing", body: `{"source":` + goodSrc + `,"events":[{"task":""}]}`, status: 400, code: "MALFORMED_BODY"},
		{name: "bad repo", body: withSource(`{"repo":"Example.com/x","clone":"c","workflow":{"name":"w","version":1}}`), status: 422, code: "INVALID_SOURCE"},
		{name: "empty clone", body: withSource(`{"repo":"` + repo + `","clone":"","workflow":{"name":"w","version":1}}`), status: 422, code: "INVALID_SOURCE"},
		{name: "clone over 128", body: withSource(`{"repo":"` + repo + `","clone":"` + strings.Repeat("c", 129) + `","workflow":{"name":"w","version":1}}`), status: 422, code: "INVALID_SOURCE"},
		{name: "clone with NUL", body: withSource(`{"repo":"` + repo + `","clone":"a\u0000","workflow":{"name":"w","version":1}}`), status: 422, code: "INVALID_SOURCE"},
		{name: "empty workflow name", body: withSource(`{"repo":"` + repo + `","clone":"c","workflow":{"name":"","version":1}}`), status: 422, code: "INVALID_SOURCE"},
		{name: "workflow version 0", body: withSource(`{"repo":"` + repo + `","clone":"c","workflow":{"name":"w","version":0}}`), status: 422, code: "INVALID_SOURCE"},
		{name: "missing workflow", body: withSource(`{"repo":"` + repo + `","clone":"c"}`), status: 422, code: "INVALID_SOURCE"},
	}
	s := newStore(t)
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p := writer
			switch c.name {
			case "empty subject":
				p.Subject = ""
			case "subject over 256":
				p.Subject = strings.Repeat("s", 257)
			case "subject with NUL":
				p.Subject = "a\x00b"
			}
			if c.scopes != nil {
				p.Scopes = c.scopes
			}
			srv := newServer(t, ingest.Deps{Store: s}, p)
			r := post(t, srv, c.body, c.hdr)
			assertProblem(t, r, c.status, c.code)
			if c.header[0] != "" && r.Header.Get(c.header[0]) != c.header[1] {
				t.Fatalf("header %s = %q", c.header[0], r.Header.Get(c.header[0]))
			}
			if c.status == 422 {
				e := r.json(t)["errors"].([]any)[0].(map[string]any)
				if e["field"] == "" || e["reason"] == "" {
					t.Fatalf("error %v", e)
				}
			}
		})
	}
	t.Run("content type parameters allowed", func(t *testing.T) {
		srv := newServer(t, ingest.Deps{Store: s}, writer)
		r := post(t, srv, batch(okEvent), map[string]string{"Content-Type": "application/json; charset=utf-8"})
		if r.Status != 200 {
			t.Fatalf("%d %s", r.Status, r.Body)
		}
	})
	t.Run("identity encoding allowed", func(t *testing.T) {
		srv := newServer(t, ingest.Deps{Store: s}, writer)
		r := post(t, srv, batch(okEvent), map[string]string{"Content-Encoding": "identity"})
		if r.Status != 200 {
			t.Fatalf("%d %s", r.Status, r.Body)
		}
	})
	t.Run("empty batch", func(t *testing.T) {
		srv := newServer(t, ingest.Deps{Store: s}, writer)
		r := post(t, srv, batch(), nil)
		if got := strings.TrimSpace(string(r.Body)); r.Status != 200 || got != `{"accepted":0,"duplicates":0,"gaps":[]}` {
			t.Fatalf("%d %s", r.Status, r.Body)
		}
	})
}

func TestIngestIdentityFromToken(t *testing.T) {
	s := newStore(t)
	srv := newServer(t, ingest.Deps{Store: s}, writer)
	body := `{"developer":"mallory",` + strings.TrimPrefix(threeEvents(), "{")
	assertProblem(t, post(t, srv, body, nil), 400, "MALFORMED_BODY")
	body = `{"realm":7,` + strings.TrimPrefix(threeEvents(), "{")
	assertProblem(t, post(t, srv, body, nil), 400, "MALFORMED_BODY")
	if n := count(t, s); n != 0 {
		t.Fatalf("%d events written", n)
	}
	if r := post(t, srv, threeEvents(), nil); r.Status != 200 {
		t.Fatalf("%d %s", r.Status, r.Body)
	}
	var n int
	if err := rawPool(t, s).QueryRow(ctx, `select count(*) from events where developer<>'alice' or realm_id<>1`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("%d %v", n, err)
	}
}

func TestIngestGaps(t *testing.T) {
	s := newStore(t)
	srv := newServer(t, ingest.Deps{Store: s}, writer)
	send := func(seqs ...int) string {
		var items []string
		for _, q := range seqs {
			items = append(items, item("", ev(q, "N"+strconv.Itoa(q), "note", `{}`)))
		}
		r := post(t, srv, batch(items...), nil)
		if r.Status != 200 {
			t.Fatalf("%d %s", r.Status, r.Body)
		}
		return strings.TrimSpace(string(r.Body))
	}
	want := `{"accepted":4,"duplicates":0,"gaps":[{"repo":"` + repo + `","task":"","missing":[{"from":3,"to":4},{"from":6,"to":8}]}]}`
	if got := send(1, 2, 5, 9); got != want {
		t.Fatalf("got %s", got)
	}
	want = `{"accepted":2,"duplicates":0,"gaps":[{"repo":"` + repo + `","task":"","missing":[{"from":6,"to":8}]}]}`
	if got := send(3, 4); got != want {
		t.Fatalf("got %s", got)
	}
}

type fakeStore struct {
	appendErr error
	putErr    error
	calls     []string
	canWrite  bool
	canErr    error
	canCalls  int
}

func (f *fakeStore) CanWriteRepo(context.Context, int64, string, string) (bool, error) {
	f.canCalls++
	return f.canWrite, f.canErr
}

func (f *fakeStore) PutWorkflowDefinition(context.Context, int64, string, int, []byte, time.Time) error {
	f.calls = append(f.calls, "put")
	return f.putErr
}

func (f *fakeStore) IngestBatch(context.Context, int64, []postgres.EventRecord, postgres.FoldFunc) (int, int, error) {
	f.calls = append(f.calls, "ingest")
	return 0, 0, f.appendErr
}
func (f *fakeStore) TouchSource(context.Context, int64, postgres.Source, time.Time) error {
	f.calls = append(f.calls, "touch")
	return nil
}
func (f *fakeStore) GapsForLogs(context.Context, int64, string, []string, int) ([]postgres.LogGaps, error) {
	f.calls = append(f.calls, "gaps")
	return nil, nil
}

func TestIngestStoreDown(t *testing.T) {
	body := batch(item("", ev(1, "N1", "note", `{}`)))
	t.Run("transient", func(t *testing.T) {
		srv := newServer(t, ingest.Deps{Store: &fakeStore{appendErr: &pgconn.PgError{Code: "08006", Message: "secret detail"}}}, writer)
		r := post(t, srv, body, nil)
		assertProblem(t, r, 503, "STORE_UNAVAILABLE")
		if r.Header.Get("Retry-After") != "5" {
			t.Fatalf("Retry-After %q", r.Header.Get("Retry-After"))
		}
	})
	t.Run("other", func(t *testing.T) {
		srv := newServer(t, ingest.Deps{Store: &fakeStore{appendErr: &pgconn.PgError{Code: "23505", Message: "secret detail"}}}, writer)
		r := post(t, srv, body, nil)
		assertProblem(t, r, 500, "INTERNAL")
		if strings.Contains(string(r.Body), "secret") || strings.Contains(string(r.Body), "23505") {
			t.Fatalf("body leaks: %s", r.Body)
		}
	})
	t.Run("order", func(t *testing.T) {
		f := &fakeStore{}
		srv := newServer(t, ingest.Deps{Store: f}, writer)
		post(t, srv, batch(item("T1", ev(1, "T1", "created", created)), item("", ev(1, "N1", "note", `{}`))), nil)
		if got := strings.Join(f.calls, ","); got != "ingest,touch,gaps" {
			t.Fatalf("calls %s", got)
		}
	})
}

func TestIngestLimits(t *testing.T) {
	s := newStore(t)
	t.Run("bytes", func(t *testing.T) {
		srv := newServer(t, ingest.Deps{Store: s, MaxBytes: 1024}, writer)
		r := post(t, srv, batch(item("", ev(1, "N1", "note", `{"pad":"`+strings.Repeat("x", 2048)+`"}`))), nil)
		assertProblem(t, r, 413, "BODY_TOO_LARGE")
		if r.json(t)["limit"] != float64(1024) {
			t.Fatalf("%s", r.Body)
		}
	})
	t.Run("events", func(t *testing.T) {
		srv := newServer(t, ingest.Deps{Store: s, MaxEvents: 2}, writer)
		r := post(t, srv, batch(item("", ev(1, "A", "note", `{}`)), item("", ev(2, "B", "note", `{}`)), item("", ev(3, "C", "note", `{}`))), nil)
		assertProblem(t, r, 413, "TOO_MANY_EVENTS")
		if r.json(t)["limit"] != float64(2) {
			t.Fatalf("%s", r.Body)
		}
	})
	t.Run("nothing written", func(t *testing.T) {
		if n := count(t, s); n != 0 {
			t.Fatalf("%d events written", n)
		}
	})
	t.Run("at the limit", func(t *testing.T) {
		srv := newServer(t, ingest.Deps{Store: s, MaxEvents: 2}, writer)
		r := post(t, srv, batch(item("", ev(1, "A", "note", `{}`)), item("", ev(2, "B", "note", `{}`))), nil)
		if r.Status != 200 {
			t.Fatalf("%d %s", r.Status, r.Body)
		}
	})
}

var dsns = map[*postgres.Store]string{}
var dsnMu sync.Mutex

// newStore is pgtest.New that remembers the DSN so tests can run raw SQL.
func newStore(t *testing.T) *postgres.Store {
	t.Helper()
	dsn := pgtest.DSN(t)
	s := pgtest.Open(t, dsn)
	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	dsnMu.Lock()
	dsns[s] = dsn
	dsnMu.Unlock()
	return s
}

func rawPool(t *testing.T, s *postgres.Store) *pgx.Conn {
	t.Helper()
	dsnMu.Lock()
	dsn := dsns[s]
	dsnMu.Unlock()
	c, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close(ctx) })
	return c
}

func TestIngestNullTask(t *testing.T) {
	s := newStore(t)
	srv := newServer(t, ingest.Deps{Store: s}, writer)
	r := post(t, srv, batch(
		item("T1", ev(1, "T1", "created", created)),
		fmt.Sprintf(`{"task":null,"event":%s}`, ev(2, "E2", "transition", `{"from":"new","to":"doing"}`)),
	), nil)
	assertProblem(t, r, 422, "INVALID_EVENTS")
	errs := r.json(t)["errors"].([]any)
	if len(errs) != 1 {
		t.Fatalf("errors %v", errs)
	}
	e := errs[0].(map[string]any)
	if e["index"] != float64(1) || e["id"] != "E2" || e["field"] != "task" {
		t.Fatalf("error %v", e)
	}
	if n := count(t, s); n != 0 {
		t.Fatalf("%d events written", n)
	}
}

func TestIngestAbsentTask(t *testing.T) {
	s := newStore(t)
	srv := newServer(t, ingest.Deps{Store: s}, writer)
	r := post(t, srv, batch(
		fmt.Sprintf(`{"event":%s}`, ev(1, "N1", "note", `{"text":"hi"}`)),
	), nil)
	if r.Status != 200 {
		t.Fatalf("status %d: %s", r.Status, r.Body)
	}
	notes, err := s.TaskEvents(ctx, 1, repo, "")
	if err != nil || len(notes) != 1 {
		t.Fatalf("notes %v err %v", notes, err)
	}
}

func TestIngestNullTaskAndBadEvent(t *testing.T) {
	s := newStore(t)
	srv := newServer(t, ingest.Deps{Store: s}, writer)
	r := post(t, srv, batch(`{"task":null,"event":{"seq":"x"}}`), nil)
	assertProblem(t, r, 422, "INVALID_EVENTS")
	errs := r.json(t)["errors"].([]any)
	fields := map[any]bool{}
	for _, e := range errs {
		fields[e.(map[string]any)["field"]] = true
	}
	if len(errs) != 2 || !fields["task"] || !fields["seq"] {
		t.Fatalf("errors %v", errs)
	}
	if n := count(t, s); n != 0 {
		t.Fatalf("%d events written", n)
	}
}

// Counter names and workflow states are btree keys in the projection tables,
// so ingest bounds them at 256 bytes.
func TestIngestBoundsNamesAndStates(t *testing.T) {
	long := func(n int) string { return strings.Repeat("x", n) }
	mkCreated := func(state string) string {
		return `{"short":"t-1","slug":"s","title":"T","state":"` + state + `","workflow":{"name":"kit-loop","version":1}}`
	}
	cases := []struct {
		name  string
		build func(n int) string
		field string
	}{
		{"counter", func(n int) string {
			return batch(item("T1", ev(1, "T1", "created", created)),
				item("T1", ev(2, "E2", "count", `{"counter":"`+long(n)+`","by":1}`)))
		}, "data.counter"},
		{"created state", func(n int) string {
			return batch(item("T1", ev(1, "T1", "created", mkCreated(long(n)))))
		}, "data.state"},
		{"transition to", func(n int) string {
			return batch(item("T1", ev(1, "T1", "created", created)),
				item("T1", ev(2, "E2", "transition", `{"from":"new","to":"`+long(n)+`"}`)))
		}, "data.to"},
		{"transition from", func(n int) string {
			return batch(item("T1", ev(1, "T1", "created", created)),
				item("T1", ev(2, "E2", "transition", `{"from":"`+long(n)+`","to":"doing"}`)))
		}, "data.from"},
	}
	for _, c := range cases {
		t.Run(c.name+" 257 rejected", func(t *testing.T) {
			s := newStore(t)
			srv := newServer(t, ingest.Deps{Store: s}, writer)
			r := post(t, srv, c.build(257), nil)
			assertProblem(t, r, 422, "INVALID_EVENTS")
			errs := r.json(t)["errors"].([]any)
			if len(errs) != 1 || errs[0].(map[string]any)["field"] != c.field {
				t.Fatalf("errors %v", errs)
			}
			if n := count(t, s); n != 0 {
				t.Fatalf("%d events written", n)
			}
		})
		t.Run(c.name+" 256 accepted and projected", func(t *testing.T) {
			s := newStore(t)
			srv := newServer(t, ingest.Deps{Store: s}, writer)
			if r := post(t, srv, c.build(256), nil); r.Status != 200 {
				t.Fatalf("%d %s", r.Status, r.Body)
			}
			if _, err := s.TaskRowByKey(ctx, 1, repo, "T1"); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func devTimes(t *testing.T, s *postgres.Store) (lastSeen time.Time, lastEvent *time.Time) {
	t.Helper()
	c := rawPool(t, s)
	if err := c.QueryRow(ctx, `select last_seen, last_event_at from developers where subject='alice'`).Scan(&lastSeen, &lastEvent); err != nil {
		t.Fatal(err)
	}
	return
}

func TestIngestLastEventAt(t *testing.T) {
	s := newStore(t)
	srv := newServer(t, ingest.Deps{Store: s}, writer)
	want := func(minute int) {
		t.Helper()
		_, e := devTimes(t, s)
		if e == nil || !e.Equal(time.Date(2026, 11, 28, 10, minute, 0, 0, time.UTC)) {
			t.Fatalf("last_event_at %v, want minute %d", e, minute)
		}
	}
	if r := post(t, srv, batch(item("", ev(3, "N3", "note", `{}`)), item("", ev(5, "N5", "note", `{}`))), nil); r.Status != 200 {
		t.Fatalf("%d %s", r.Status, r.Body)
	}
	want(5)
	seen1, _ := devTimes(t, s)
	if r := post(t, srv, batch(item("", ev(4, "N4", "note", `{}`))), nil); r.Status != 200 {
		t.Fatalf("%d %s", r.Status, r.Body)
	}
	want(5)
	seen2, _ := devTimes(t, s)
	if !seen2.After(seen1) {
		t.Fatalf("last_seen did not advance: %v %v", seen1, seen2)
	}
}

func TestIngestEmptyBatchKeepsLastEventAt(t *testing.T) {
	s := newStore(t)
	srv := newServer(t, ingest.Deps{Store: s}, writer)
	if r := post(t, srv, batch(), nil); r.Status != 200 {
		t.Fatalf("%d %s", r.Status, r.Body)
	}
	if _, e := devTimes(t, s); e != nil {
		t.Fatalf("empty first batch set %v", e)
	}
	if r := post(t, srv, batch(item("", ev(5, "N5", "note", `{}`))), nil); r.Status != 200 {
		t.Fatalf("%d %s", r.Status, r.Body)
	}
	if r := post(t, srv, batch(), nil); r.Status != 200 {
		t.Fatalf("%d %s", r.Status, r.Body)
	}
	if _, e := devTimes(t, s); e == nil || !e.Equal(time.Date(2026, 11, 28, 10, 5, 0, 0, time.UTC)) {
		t.Fatalf("last_event_at %v", e)
	}
}

func TestIngestDuplicateBatchKeepsLastEventAt(t *testing.T) {
	s := newStore(t)
	srv := newServer(t, ingest.Deps{Store: s}, writer)
	b := batch(item("", ev(5, "N5", "note", `{}`)))
	post(t, srv, b, nil)
	if r := post(t, srv, b, nil); r.Status != 200 {
		t.Fatalf("%d %s", r.Status, r.Body)
	}
	if _, e := devTimes(t, s); e == nil || !e.Equal(time.Date(2026, 11, 28, 10, 5, 0, 0, time.UTC)) {
		t.Fatalf("last_event_at %v", e)
	}
}

func TestIngestLastEventAtIsMaxNotLast(t *testing.T) {
	s := newStore(t)
	srv := newServer(t, ingest.Deps{Store: s}, writer)
	if r := post(t, srv, batch(item("", ev(5, "N5", "note", `{}`)), item("", ev(3, "N3", "note", `{}`))), nil); r.Status != 200 {
		t.Fatalf("%d %s", r.Status, r.Body)
	}
	if _, e := devTimes(t, s); e == nil || !e.Equal(time.Date(2026, 11, 28, 10, 5, 0, 0, time.UTC)) {
		t.Fatalf("last_event_at %v, want minute 5", e)
	}
}

func envBody(envMember string) string {
	return `{"source":{"repo":"` + repo + `","clone":"c1",` + envMember + `"workflow":{"name":"kit-loop","version":1}},"events":[` +
		item("", ev(1, "N1", "note", `{}`)) + `]}`
}

func storedEnv(t *testing.T, s *postgres.Store) (env *string, rows int) {
	t.Helper()
	c := rawPool(t, s)
	if err := c.QueryRow(ctx, `select count(*) from sources`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows > 0 {
		if err := c.QueryRow(ctx, `select environment from sources where clone_id='c1'`).Scan(&env); err != nil {
			t.Fatal(err)
		}
	}
	return
}

func TestIngestSourceEnvironmentStored(t *testing.T) {
	s := newStore(t)
	srv := newServer(t, ingest.Deps{Store: s}, writer)
	if r := post(t, srv, envBody(`"environment":"homelab",`), nil); r.Status != 200 {
		t.Fatalf("%d %s", r.Status, r.Body)
	}
	if e, _ := storedEnv(t, s); e == nil || *e != "homelab" {
		t.Fatalf("environment %v", e)
	}
	// absent and null are accepted and keep the label
	for _, m := range []string{``, `"environment":null,`} {
		if r := post(t, srv, envBody(m), nil); r.Status != 200 {
			t.Fatalf("%q: %d %s", m, r.Status, r.Body)
		}
	}
	if e, _ := storedEnv(t, s); e == nil || *e != "homelab" {
		t.Fatalf("label lost: %v", e)
	}
}

func TestIngestSourceEnvironmentAbsentIsNull(t *testing.T) {
	s := newStore(t)
	srv := newServer(t, ingest.Deps{Store: s}, writer)
	for _, m := range []string{``, `"environment":null,`, `"environment":"` + strings.Repeat("e", 128) + `",`} {
		if r := post(t, srv, envBody(m), nil); r.Status != 200 {
			t.Fatalf("%q: %d %s", m, r.Status, r.Body)
		}
	}
	if e, _ := storedEnv(t, s); e == nil || len(*e) != 128 {
		t.Fatalf("128 bytes not stored: %v", e)
	}
	s2 := newStore(t)
	srv2 := newServer(t, ingest.Deps{Store: s2}, writer)
	if r := post(t, srv2, envBody(``), nil); r.Status != 200 {
		t.Fatalf("%d %s", r.Status, r.Body)
	}
	if e, rows := storedEnv(t, s2); e != nil || rows != 1 {
		t.Fatalf("env %v rows %d", e, rows)
	}
}

func TestIngestSourceEnvironmentReplacesBadUTF8(t *testing.T) {
	cases := []struct{ name, member string }{
		{"lone surrogate escape", `"environment":"a\ud800b",`},
		{"raw 0xff byte", "\"environment\":\"a\xffb\","},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := newStore(t)
			srv := newServer(t, ingest.Deps{Store: s}, writer)
			if r := post(t, srv, envBody(c.member), nil); r.Status != 200 {
				t.Fatalf("%d %s", r.Status, r.Body)
			}
			if e, _ := storedEnv(t, s); e == nil || *e != "a�b" {
				t.Fatalf("environment %q", func() string {
					if e == nil {
						return "<nil>"
					}
					return *e
				}())
			}
		})
	}
}

func TestIngestSourceEnvironmentInvalid(t *testing.T) {
	cases := []struct{ name, member, reason string }{
		{"empty", `"environment":"",`, "is empty"},
		{"129 bytes", `"environment":"` + strings.Repeat("e", 129) + `",`, "is over 128 bytes"},
		{"NUL", `"environment":"a\u0000b",`, "holds NUL or invalid UTF-8"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := newStore(t)
			srv := newServer(t, ingest.Deps{Store: s}, writer)
			r := post(t, srv, envBody(c.member), nil)
			assertProblem(t, r, 422, "INVALID_SOURCE")
			e := r.json(t)["errors"].([]any)[0].(map[string]any)
			if e["field"] != "source.environment" || e["reason"] != c.reason {
				t.Fatalf("error %v", e)
			}
			if _, rows := storedEnv(t, s); rows != 0 || count(t, s) != 0 {
				t.Fatalf("stored something: sources %d", rows)
			}
		})
	}
}

func TestIngestLogCap(t *testing.T) {
	logs := func(n int) string {
		items := []string{item("", ev(1, "N0", "note", `{}`))}
		for i := 1; i < n; i++ {
			id := fmt.Sprintf("L%03d", i)
			items = append(items, item(id, ev(1, id, "created", created)))
		}
		return batch(items...)
	}
	t.Run("at the cap", func(t *testing.T) {
		s := newStore(t)
		srv := newServer(t, ingest.Deps{Store: s}, writer)
		if r := post(t, srv, logs(256), nil); r.Status != 200 {
			t.Fatalf("%d %s", r.Status, r.Body)
		}
	})
	t.Run("over the cap", func(t *testing.T) {
		s := newStore(t)
		srv := newServer(t, ingest.Deps{Store: s}, writer)
		r := post(t, srv, logs(257), nil)
		assertProblem(t, r, 413, "TOO_MANY_LOGS")
		if r.json(t)["limit"] != float64(256) {
			t.Fatalf("%s", r.Body)
		}
		if n := count(t, s); n != 0 {
			t.Fatalf("%d events written", n)
		}
	})
}

func defBody(def string) string {
	m := ""
	if def != "" {
		m = `"definition":` + def + `,`
	}
	return `{"source":{"repo":"` + repo + `","clone":"c1","workflow":{` + m + `"name":"kit-loop","version":1}},"events":[` +
		item("", ev(1, "N1", "note", `{}`)) + `]}`
}

type defRow struct {
	def string
	at  time.Time
}

func defRows(t *testing.T, s *postgres.Store) map[string]defRow {
	t.Helper()
	rows, err := rawPool(t, s).Query(ctx, `select workflow_name||'/'||workflow_version, definition, updated_at from workflow_definitions`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]defRow{}
	for rows.Next() {
		var k string
		var r defRow
		if err := rows.Scan(&k, &r.def, &r.at); err != nil {
			t.Fatal(err)
		}
		out[k] = r
	}
	return out
}

const defA = `{"initial":"a","transitions":[{"from":["b","a","a"],"to":"c"},{"from":["*"],"to":"s"}],"final":["c"],"extra":1}`
const defAReordered = `{"final":["c"],"transitions":[{"to":"s","from":["*"]},{"to":"c","from":["a","b"]}],"initial":"a"}`

func TestIngestWorkflowDefinitionStored(t *testing.T) {
	s := newStore(t)
	srv := newServer(t, ingest.Deps{Store: s}, writer)
	plain := post(t, newServer(t, ingest.Deps{Store: newStore(t)}, writer), defBody(""), nil)
	r := post(t, srv, defBody(defA), nil)
	if r.Status != 200 || string(r.Body) != string(plain.Body) {
		t.Fatalf("%d %s vs %s", r.Status, r.Body, plain.Body)
	}
	rows := defRows(t, s)
	var want map[string]any
	_ = json.Unmarshal([]byte(`{"initial":"a","transitions":[{"from":["a","b"],"to":"c"},{"from":["*"],"to":"s"}],"final":["c"]}`), &want)
	var got map[string]any
	if row, ok := rows["kit-loop/1"]; !ok || len(rows) != 1 || json.Unmarshal([]byte(row.def), &got) != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("%+v", rows)
	}
	first := rows["kit-loop/1"].at
	if r := post(t, srv, defBody(defAReordered), nil); r.Status != 200 {
		t.Fatalf("%d %s", r.Status, r.Body)
	}
	if at := defRows(t, s)["kit-loop/1"].at; !at.Equal(first) {
		t.Fatalf("updated_at moved: %v -> %v", first, at)
	}
	if r := post(t, srv, defBody(`{"initial":"z"}`), nil); r.Status != 200 {
		t.Fatalf("%d %s", r.Status, r.Body)
	}
	row := defRows(t, s)["kit-loop/1"]
	if !strings.Contains(row.def, `"z"`) || !row.at.After(first) {
		t.Fatalf("not replaced: %+v", row)
	}
	// Another version is a separate row.
	other := strings.Replace(defBody(defA), `"version":1`, `"version":2`, 1)
	if r := post(t, srv, other, nil); r.Status != 200 {
		t.Fatalf("%d %s", r.Status, r.Body)
	}
	if rows := defRows(t, s); len(rows) != 2 || rows["kit-loop/2"].def == "" {
		t.Fatalf("%+v", rows)
	}
	// Another realm is a separate row.
	p2 := auth.Principal{Subject: "bob", RealmID: 2, Scopes: []string{auth.ScopeEventsWrite}}
	if _, err := rawPool(t, s).Exec(ctx, `insert into realms (id, name) values (2, 'other')`); err != nil {
		t.Fatal(err)
	}
	srv2 := newServer(t, ingest.Deps{Store: s}, p2)
	if r := post(t, srv2, defBody(defA), nil); r.Status != 200 {
		t.Fatalf("%d %s", r.Status, r.Body)
	}
	var n int
	if err := rawPool(t, s).QueryRow(ctx, `select count(*) from workflow_definitions where realm_id=2`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("realm 2 rows %d %v", n, err)
	}
}

type lockedBuf struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *lockedBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func TestIngestWorkflowDefinitionDropped(t *testing.T) {
	over := `{"initial":"a","pad":"` + strings.Repeat("x", 16400) + `"}`
	for _, c := range []struct{ name, def string }{
		{"number", `5`}, {"empty initial", `{"initial":""}`}, {"over 16384", over}, {"string", `"x"`},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := newStore(t)
			var buf lockedBuf
			log := slog.New(slog.NewTextHandler(&buf, nil))
			srv := newServer(t, ingest.Deps{Store: s, Log: log}, writer)
			r := post(t, srv, defBody(c.def), nil)
			if r.Status != 200 || strings.TrimSpace(string(r.Body)) != `{"accepted":1,"duplicates":0,"gaps":[]}` {
				t.Fatalf("%d %s", r.Status, r.Body)
			}
			if n := len(defRows(t, s)); n != 0 {
				t.Fatalf("%d rows", n)
			}
			if got, _ := s.TaskEvents(ctx, 1, repo, ""); len(got) != 1 {
				t.Fatalf("%d events stored", len(got))
			}
			buf.mu.Lock()
			out := buf.b.String()
			buf.mu.Unlock()
			if strings.Count(out, "level=WARN") != 1 || strings.Count(strings.TrimSpace(out), "\n") != 0 {
				t.Fatalf("log: %q", out)
			}
			for _, w := range []string{"realm=1", "repo=" + repo, "workflow=kit-loop", "version=1", "reason="} {
				if !strings.Contains(out, w) {
					t.Fatalf("log lacks %s: %q", w, out)
				}
			}
		})
	}
}

func TestIngestWorkflowDefinitionLongNameDropped(t *testing.T) {
	var name strings.Builder
	for i := 0; name.Len() < 2800; i++ {
		sum := md5.Sum([]byte{byte(i)})
		name.WriteString(hex.EncodeToString(sum[:]))
	}
	s := newStore(t)
	var buf lockedBuf
	srv := newServer(t, ingest.Deps{Store: s, Log: slog.New(slog.NewTextHandler(&buf, nil))}, writer)
	body := strings.Replace(defBody(defA), `"name":"kit-loop"`, `"name":"`+name.String()+`"`, 1)
	r := post(t, srv, body, nil)
	if r.Status != 200 || strings.TrimSpace(string(r.Body)) != `{"accepted":1,"duplicates":0,"gaps":[]}` {
		t.Fatalf("%d %s", r.Status, r.Body)
	}
	if n := len(defRows(t, s)); n != 0 {
		t.Fatalf("%d rows", n)
	}
	if got, _ := s.TaskEvents(ctx, 1, repo, ""); len(got) != 1 {
		t.Fatalf("%d events stored", len(got))
	}
	buf.mu.Lock()
	out := buf.b.String()
	buf.mu.Unlock()
	if strings.Count(out, "level=WARN") != 1 || strings.Count(strings.TrimSpace(out), "\n") != 0 || len(out) > 1000 {
		t.Fatalf("log: %q", out)
	}
}

func TestIngestWorkflowDefinitionNullAndAbsentQuiet(t *testing.T) {
	s := newStore(t)
	var buf lockedBuf
	srv := newServer(t, ingest.Deps{Store: s, Log: slog.New(slog.NewTextHandler(&buf, nil))}, writer)
	for _, d := range []string{``, `null`} {
		if r := post(t, srv, defBody(d), nil); r.Status != 200 {
			t.Fatalf("%d %s", r.Status, r.Body)
		}
	}
	buf.mu.Lock()
	out := buf.b.String()
	buf.mu.Unlock()
	if out != "" || len(defRows(t, s)) != 0 {
		t.Fatalf("log %q rows %v", out, defRows(t, s))
	}
}

func TestIngestWorkflowDefinitionStoreError(t *testing.T) {
	f := &fakeStore{putErr: &pgconn.PgError{Code: "08006", Message: "down"}}
	srv := newServer(t, ingest.Deps{Store: f}, writer)
	assertProblem(t, post(t, srv, defBody(`{"initial":"a"}`), nil), 503, "STORE_UNAVAILABLE")
	if got := strings.Join(f.calls, ","); got != "ingest,touch,put" {
		t.Fatalf("calls %s", got)
	}
}

func bound(key string) auth.Principal {
	p := writer
	p.RepoKey = key
	return p
}

var twoLogs = batch(item("T1", ev(1, "T1", "created", created)), item("", ev(1, "N1", "note", `{}`)))

func TestIngestRepoBoundOtherRepo(t *testing.T) {
	f := &fakeStore{canWrite: true}
	r := post(t, newServer(t, ingest.Deps{Store: f}, bound("example.com/org/other")), twoLogs, nil)
	assertProblem(t, r, 403, "REPO_NOT_ALLOWED")
	if len(f.calls) != 0 {
		t.Fatalf("calls %v", f.calls)
	}
}

func TestIngestRepoBoundSameRepoRefused(t *testing.T) {
	f := &fakeStore{}
	r := post(t, newServer(t, ingest.Deps{Store: f}, bound(repo)), twoLogs, nil)
	assertProblem(t, r, 403, "REPO_NOT_ALLOWED")
	if len(f.calls) != 0 || f.canCalls != 1 {
		t.Fatalf("calls %v can %d", f.calls, f.canCalls)
	}
}

func TestIngestRepoBoundSameRepoAllowed(t *testing.T) {
	f := &fakeStore{canWrite: true}
	r := post(t, newServer(t, ingest.Deps{Store: f}, bound(repo)), twoLogs, nil)
	if r.Status != 200 || f.canCalls != 1 {
		t.Fatalf("%d %s can %d", r.Status, r.Body, f.canCalls)
	}
}

func TestIngestRepoBoundStoreError(t *testing.T) {
	f := &fakeStore{canErr: &pgconn.PgError{Code: "08006", Message: "down"}}
	r := post(t, newServer(t, ingest.Deps{Store: f}, bound(repo)), twoLogs, nil)
	assertProblem(t, r, 503, "STORE_UNAVAILABLE")
}

func TestIngestRepoBoundUnbound(t *testing.T) {
	f := &fakeStore{}
	r := post(t, newServer(t, ingest.Deps{Store: f}, writer), twoLogs, nil)
	if r.Status != 200 || f.canCalls != 0 {
		t.Fatalf("%d can %d", r.Status, f.canCalls)
	}
}
