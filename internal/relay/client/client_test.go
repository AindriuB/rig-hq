package client_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/AindriuB/rig-hq/internal/auth"
	"github.com/AindriuB/rig-hq/internal/ingest"
	"github.com/AindriuB/rig-hq/internal/relay/client"
	"github.com/AindriuB/rig-hq/internal/store/postgres/pgtest"
	"github.com/AindriuB/rig-hq/internal/workflowdef"
)

var ctx = context.Background()

const sentinel = "SENTINEL-TOKEN-xyz"

var src = client.Source{Repo: "example.com/org/repo", Clone: "c1", WorkflowName: "kit-loop", WorkflowVersion: 1}

type tokens struct{ tok string }

func (t *tokens) Token(context.Context) (string, error) { return t.tok, nil }

type refreshing struct {
	tokens
	mu    sync.Mutex
	calls int
}

func (r *refreshing) Refresh(context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls++
	r.tok = "fresh"
	return nil
}

func newClient(url string, ts client.TokenSource) *client.Client {
	return &client.Client{BaseURL: url, Tokens: ts, UserAgent: "rig-test/1"}
}

func problem(w http.ResponseWriter, status int, code string, ext map[string]any) {
	b := map[string]any{"status": status, "code": code, "detail": "d-" + code}
	for k, v := range ext {
		b[k] = v
	}
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(b)
}

func TestRequestShape(t *testing.T) {
	ev := json.RawMessage(`{ "id": "a<&>", "x" : "é" }`)
	var gotPath, gotCT, gotAuth, gotUA, gotMethod string
	var gotBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotCT, gotAuth, gotUA, gotMethod = r.URL.Path, r.Header.Get("Content-Type"), r.Header.Get("Authorization"), r.Header.Get("User-Agent"), r.Method
		gotBody, _ = io.ReadAll(r.Body)
		_, _ = w.Write([]byte(`{"accepted":2,"duplicates":0,"gaps":[{"repo":"r","task":"T","missing":[{"from":2,"to":3}]}]}`))
	}))
	defer srv.Close()
	res, err := newClient(srv.URL+"/", &tokens{"tok"}).Post(ctx, src, []client.Item{{Task: "T1", Event: ev}, {Event: ev}})
	if err != nil {
		t.Fatal(err)
	}
	if gotMethod != "POST" || gotPath != "/v1/events" || gotCT != "application/json" || gotAuth != "Bearer tok" || gotUA != "rig-test/1" {
		t.Fatalf("request: %s %s %s %s %s", gotMethod, gotPath, gotCT, gotAuth, gotUA)
	}
	if res.Accepted != 2 || len(res.Gaps) != 1 || res.Gaps[0].Missing[0] != (client.Range{From: 2, To: 3}) || res.Gaps[0].Task != "T" {
		t.Fatalf("result %+v", res)
	}
	var env struct {
		Source struct {
			Repo, Clone string
			Workflow    struct {
				Name    string
				Version int
			}
		}
		Events []map[string]json.RawMessage
	}
	if err := json.Unmarshal(gotBody, &env); err != nil {
		t.Fatal(err)
	}
	if env.Source.Repo != src.Repo || env.Source.Clone != "c1" || env.Source.Workflow.Name != "kit-loop" || env.Source.Workflow.Version != 1 || len(env.Events) != 2 {
		t.Fatalf("envelope %s", gotBody)
	}
	// AC2: bytes untouched; repo note has no task member.
	if !bytes.Contains(gotBody, []byte(`"event":`+string(ev)+`}`)) {
		t.Fatalf("event bytes changed: %s", gotBody)
	}
	if string(env.Events[0]["task"]) != `"T1"` {
		t.Fatalf("task: %s", env.Events[0]["task"])
	}
	if _, ok := env.Events[1]["task"]; ok {
		t.Fatalf("repo note has task member: %s", gotBody)
	}
	if !bytes.Equal(env.Events[0]["event"], ev) {
		t.Fatalf("event mismatch %s", env.Events[0]["event"])
	}
}

func TestBaseURLSlash(t *testing.T) {
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		_, _ = w.Write([]byte(`{"accepted":0,"duplicates":0,"gaps":[]}`))
	}))
	defer srv.Close()
	for _, u := range []string{srv.URL, srv.URL + "/"} {
		if _, err := newClient(u, &tokens{"t"}).Post(ctx, src, nil); err != nil {
			t.Fatal(err)
		}
	}
	if len(paths) != 2 || paths[0] != paths[1] || paths[0] != "/v1/events" {
		t.Fatalf("paths %v", paths)
	}
}

func TestBatchLimits(t *testing.T) {
	it := client.Item{Task: "T", Event: json.RawMessage(`{"a":1}`)}
	b := client.NewBatch(src, 2, 0)
	for i := 0; i < 2; i++ {
		if !b.Fits(it) {
			t.Fatalf("item %d should fit", i)
		}
		b.Add(it)
	}
	if b.Fits(it) || b.Len() != 2 || len(b.Items()) != 2 {
		t.Fatal("third item must not fit")
	}
	b.Reset()
	if b.Len() != 0 || !b.Fits(it) {
		t.Fatal("reset")
	}
}

func TestBatchBytesExact(t *testing.T) {
	it := client.Item{Task: "T", Event: json.RawMessage(`{"a":1}`)}
	// Measure the exact body for two items by capturing a post.
	var n int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		n = len(b)
		_, _ = w.Write([]byte(`{"accepted":2,"duplicates":0,"gaps":[]}`))
	}))
	defer srv.Close()
	if _, err := newClient(srv.URL, &tokens{"t"}).Post(ctx, src, []client.Item{it, it}); err != nil {
		t.Fatal(err)
	}
	b := client.NewBatch(src, 0, n)
	b.Add(it)
	if !b.Fits(it) {
		t.Fatal("exact size must fit")
	}
	b = client.NewBatch(src, 0, n-1)
	b.Add(it)
	if b.Fits(it) {
		t.Fatal("one byte over must not fit")
	}
}

func TestBatchCheck(t *testing.T) {
	b := client.NewBatch(src, 0, 200)
	if err := b.Check(client.Item{Event: json.RawMessage(`{"a":1}`)}); err != nil {
		t.Fatal(err)
	}
	big := client.Item{Event: json.RawMessage(`{"a":"` + strings.Repeat("x", 300) + `"}`)}
	if err := b.Check(big); !errors.Is(err, client.ErrItemTooLarge) {
		t.Fatalf("got %v", err)
	}
	if b.Fits(big) {
		t.Fatal("big must not fit")
	}
}

func TestSplitOn413(t *testing.T) {
	var sizes []int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var env struct{ Events []json.RawMessage }
		_ = json.NewDecoder(r.Body).Decode(&env)
		sizes = append(sizes, len(env.Events))
		if len(env.Events) > 2 {
			problem(w, 413, "BODY_TOO_LARGE", nil)
			return
		}
		_, _ = fmt.Fprintf(w, `{"accepted":%d,"duplicates":1,"gaps":[]}`, len(env.Events)-1)
	}))
	defer srv.Close()
	items := make([]client.Item, 4)
	for i := range items {
		items[i] = client.Item{Event: json.RawMessage(`{}`)}
	}
	res, err := newClient(srv.URL, &tokens{"t"}).Post(ctx, src, items)
	if err != nil {
		t.Fatal(err)
	}
	if res.Accepted != 2 || res.Duplicates != 2 {
		t.Fatalf("result %+v", res)
	}
	if fmt.Sprint(sizes) != "[4 2 2]" {
		t.Fatalf("posts %v", sizes)
	}
}

func TestSplitOn413OffsetsEventIndexes(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var env struct{ Events []json.RawMessage }
		_ = json.NewDecoder(r.Body).Decode(&env)
		switch {
		case len(env.Events) > 2:
			problem(w, 413, "BODY_TOO_LARGE", nil)
		case len(env.Events) == 2 && strings.Contains(string(env.Events[1]), "bad"):
			problem(w, 422, "INVALID_EVENTS", map[string]any{"errors": []map[string]any{{"index": 1, "id": "E3", "field": "event", "reason": "bad"}}})
		default:
			_, _ = fmt.Fprintf(w, `{"accepted":%d,"duplicates":0,"gaps":[]}`, len(env.Events))
		}
	}))
	defer srv.Close()
	items := []client.Item{{Event: json.RawMessage(`{}`)}, {Event: json.RawMessage(`{}`)}, {Event: json.RawMessage(`{}`)}, {Event: json.RawMessage(`{"x":"bad"}`)}}
	_, err := newClient(srv.URL, &tokens{"t"}).Post(ctx, src, items)
	var e *client.Error
	if !errors.As(err, &e) || len(e.Events) != 1 || e.Events[0].Index != 3 {
		t.Fatalf("got %#v", err)
	}
}

func TestSingleItem413Rejected(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		problem(w, 413, "TOO_MANY_EVENTS", nil)
	}))
	defer srv.Close()
	_, err := newClient(srv.URL, &tokens{"t"}).Post(ctx, src, []client.Item{{Event: json.RawMessage(`{}`)}})
	var e *client.Error
	if !errors.As(err, &e) || e.Class != client.Rejected || e.Status != 413 || e.Code != "TOO_MANY_EVENTS" {
		t.Fatalf("got %v", err)
	}
}

func TestErrorClasses(t *testing.T) {
	cases := []struct {
		status int
		code   string
		class  client.Class
	}{
		{400, "MALFORMED_BODY", client.Rejected},
		{415, "UNSUPPORTED_MEDIA_TYPE", client.Rejected},
		{422, "INVALID_SOURCE", client.Rejected},
		{404, "NOT_FOUND", client.Rejected},
		{401, "UNAUTHENTICATED", client.Unauthorized},
		{403, "FORBIDDEN", client.Forbidden},
		{429, "RATE", client.Retryable},
		{500, "INTERNAL", client.Retryable},
		{503, "UNAVAILABLE", client.Retryable},
	}
	for _, c := range cases {
		t.Run(fmt.Sprint(c.status), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Retry-After", "7")
				problem(w, c.status, c.code, nil)
			}))
			defer srv.Close()
			_, err := newClient(srv.URL, &tokens{"t"}).Post(ctx, src, nil)
			var e *client.Error
			if !errors.As(err, &e) || e.Class != c.class || e.Status != c.status || e.Code != c.code || e.Detail != "d-"+c.code || e.RetryAfter != 7*time.Second {
				t.Fatalf("got %#v", err)
			}
		})
	}
}

func TestRetryAfterDateIgnored(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "Wed, 21 Oct 2026 07:28:00 GMT")
		problem(w, 503, "UNAVAILABLE", nil)
	}))
	defer srv.Close()
	_, err := newClient(srv.URL, &tokens{"t"}).Post(ctx, src, nil)
	var e *client.Error
	if !errors.As(err, &e) || e.RetryAfter != 0 || e.Class != client.Retryable {
		t.Fatalf("got %#v", err)
	}
}

func TestInvalidEventsAndUnreadable(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		problem(w, 422, "INVALID_EVENTS", map[string]any{"errors": []map[string]any{{"index": 3, "id": "E3", "field": "event", "reason": "bad"}}})
	}))
	defer srv.Close()
	_, err := newClient(srv.URL, &tokens{"t"}).Post(ctx, src, nil)
	var e *client.Error
	if !errors.As(err, &e) || len(e.Events) != 1 || e.Events[0] != (client.EventError{Index: 3, ID: "E3", Field: "event", Reason: "bad"}) {
		t.Fatalf("got %#v", err)
	}
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(`not json`)) }))
	defer bad.Close()
	_, err = newClient(bad.URL, &tokens{"t"}).Post(ctx, src, nil)
	if !errors.As(err, &e) || e.Class != client.Rejected {
		t.Fatalf("got %#v", err)
	}
}

func TestTransportErrorRetryable(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close()
	_, err := newClient(url, &tokens{sentinel}).Post(ctx, src, nil)
	var e *client.Error
	if !errors.As(err, &e) || e.Class != client.Retryable {
		t.Fatalf("got %#v", err)
	}
	if strings.Contains(err.Error(), sentinel) {
		t.Fatal("token leaked")
	}
}

func TestRefreshOnce(t *testing.T) {
	var auths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auths = append(auths, r.Header.Get("Authorization"))
		if r.Header.Get("Authorization") != "Bearer fresh" {
			problem(w, 401, "UNAUTHENTICATED", nil)
			return
		}
		_, _ = w.Write([]byte(`{"accepted":0,"duplicates":0,"gaps":[]}`))
	}))
	defer srv.Close()
	rf := &refreshing{tokens: tokens{"old"}}
	res, err := newClient(srv.URL, rf).Post(ctx, src, nil)
	if err != nil || res.Accepted != 0 || rf.calls != 1 || len(auths) != 2 {
		t.Fatalf("res=%+v err=%v calls=%d auths=%v", res, err, rf.calls, auths)
	}
}

func TestSecond401Unauthorized(t *testing.T) {
	n := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n++
		problem(w, 401, "UNAUTHENTICATED", nil)
	}))
	defer srv.Close()
	rf := &refreshing{tokens: tokens{sentinel}}
	_, err := newClient(srv.URL, rf).Post(ctx, src, nil)
	var e *client.Error
	if !errors.As(err, &e) || e.Class != client.Unauthorized || rf.calls != 1 || n != 2 {
		t.Fatalf("err=%v calls=%d n=%d", err, rf.calls, n)
	}
	if strings.Contains(err.Error(), sentinel) {
		t.Fatal("token leaked")
	}
}

func TestNoRefresherNoRetry(t *testing.T) {
	n := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n++
		problem(w, 401, "UNAUTHENTICATED", nil)
	}))
	defer srv.Close()
	_, err := newClient(srv.URL, &tokens{sentinel}).Post(ctx, src, nil)
	var e *client.Error
	if !errors.As(err, &e) || e.Class != client.Unauthorized || n != 1 {
		t.Fatalf("err=%v n=%d", err, n)
	}
	if strings.Contains(err.Error(), sentinel) {
		t.Fatal("token leaked")
	}
}

type stubAuth struct{}

func (stubAuth) Authenticate(_ context.Context, tok string) (auth.Principal, error) {
	if tok == "tok" {
		return auth.Principal{Subject: "alice", RealmID: 1, Scopes: []string{auth.ScopeEventsWrite}}, nil
	}
	return auth.Principal{}, auth.ErrInvalidToken
}

func TestRealIngestHandler(t *testing.T) {
	s := pgtest.New(t)
	mux := http.NewServeMux()
	for _, r := range ingest.Routes(ingest.Deps{Store: s}) {
		mux.Handle(r.Pattern, r.Handler)
	}
	srv := httptest.NewServer(auth.Middleware(stubAuth{})(mux))
	defer srv.Close()
	created := `{"short":"t-1","slug":"s","title":"T","state":"new","workflow":{"name":"kit-loop","version":1}}`
	items := []client.Item{
		{Task: "T1", Event: json.RawMessage(`{"v":1,"id":"T1","seq":1,"time":"2026-11-28T10:01:00Z","actor":"a","kind":"created","data":` + created + `}`)},
		{Task: "T1", Event: json.RawMessage(`{"v":1,"id":"E2","seq":2,"time":"2026-11-28T10:02:00Z","actor":"a","kind":"transition","data":{"from":"new","to":"doing"}}`)},
		{Event: json.RawMessage(`{"v":1,"id":"N1","seq":1,"time":"2026-11-28T10:03:00Z","actor":"a","kind":"note","data":{"text":"hi <&>"}}`)},
	}
	c := newClient(srv.URL, &tokens{"tok"})
	res, err := c.Post(ctx, src, items)
	if err != nil || res.Accepted != 3 || res.Duplicates != 0 {
		t.Fatalf("first: %+v %v", res, err)
	}
	res, err = c.Post(ctx, src, items)
	if err != nil || res.Accepted != 0 || res.Duplicates != 3 {
		t.Fatalf("second: %+v %v", res, err)
	}
}

func TestRetryAfterClampedToMax(t *testing.T) {
	for _, v := range []string{"10000000000", "99999999999999999999999", "301"} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Retry-After", v)
			problem(w, 503, "UNAVAILABLE", nil)
		}))
		_, err := newClient(srv.URL, &tokens{"t"}).Post(ctx, src, nil)
		srv.Close()
		var e *client.Error
		if !errors.As(err, &e) || e.RetryAfter != 5*time.Minute {
			t.Fatalf("%s: got %#v", v, err)
		}
	}
}

func TestEmptyTokenNotRedactedInTransportError(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close()
	_, err := newClient(url, &tokens{""}).Post(ctx, src, nil)
	var e *client.Error
	if !errors.As(err, &e) || e.Class != client.Retryable || strings.Contains(e.Detail, "[redacted]") || !strings.Contains(e.Detail, "connection refused") {
		t.Fatalf("got %#v", err)
	}
}

func TestSourceEnvironmentMember(t *testing.T) {
	var got []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, _ = io.ReadAll(r.Body)
		_, _ = w.Write([]byte(`{"accepted":1,"duplicates":0,"gaps":[]}`))
	}))
	defer srv.Close()
	it := client.Item{Event: json.RawMessage(`{"a":1}`)}
	withEnv := src
	withEnv.Environment = "homelab"
	if _, err := newClient(srv.URL, &tokens{"t"}).Post(ctx, withEnv, []client.Item{it}); err != nil {
		t.Fatal(err)
	}
	var m struct{ Source map[string]json.RawMessage }
	if err := json.Unmarshal(got, &m); err != nil || string(m.Source["environment"]) != `"homelab"` {
		t.Fatalf("body %s (%v)", got, err)
	}
	if _, err := newClient(srv.URL, &tokens{"t"}).Post(ctx, src, []client.Item{it}); err != nil {
		t.Fatal(err)
	}
	m = struct{ Source map[string]json.RawMessage }{}
	if err := json.Unmarshal(got, &m); err != nil {
		t.Fatal(err)
	}
	if _, ok := m.Source["environment"]; ok {
		t.Fatalf("member present without a label: %s", got)
	}
}

func TestBatchSizeIncludesEnvironment(t *testing.T) {
	var n int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		n = len(b)
		_, _ = w.Write([]byte(`{"accepted":1,"duplicates":0,"gaps":[]}`))
	}))
	defer srv.Close()
	it := client.Item{Event: json.RawMessage(`{"a":1}`)}
	s := src
	s.Environment = "homelab"
	if _, err := newClient(srv.URL, &tokens{"t"}).Post(ctx, s, []client.Item{it}); err != nil {
		t.Fatal(err)
	}
	b := client.NewBatch(s, 0, n)
	b.Add(it)
	if b.Fits(it) {
		t.Fatal("second item must not fit when the limit equals one item's body")
	}
	b = client.NewBatch(s, 0, n)
	if !b.Fits(it) {
		t.Fatal("body of exactly the limit must fit")
	}
	b = client.NewBatch(s, 0, n-1)
	if b.Fits(it) {
		t.Fatal("one byte over must not fit")
	}
}

func TestSourceDefinitionMember(t *testing.T) {
	var got []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, _ = io.ReadAll(r.Body)
		_, _ = w.Write([]byte(`{"accepted":1,"duplicates":0,"gaps":[]}`))
	}))
	defer srv.Close()
	it := client.Item{Event: json.RawMessage(`{"a":1}`)}
	def := json.RawMessage(`{"initial":"<a&b>","transitions":[],"final":[]}`)
	for _, d := range []json.RawMessage{def, nil} {
		s := src
		s.Definition = d
		if _, err := newClient(srv.URL, &tokens{"t"}).Post(ctx, s, []client.Item{it}); err != nil {
			t.Fatal(err)
		}
		var m struct {
			Source struct{ Workflow map[string]json.RawMessage }
		}
		if err := json.Unmarshal(got, &m); err != nil {
			t.Fatal(err)
		}
		gd, has := m.Source.Workflow["definition"]
		if d == nil && has {
			t.Fatalf("member present without a definition: %s", got)
		}
		if d != nil && string(gd) != string(d) {
			t.Fatalf("definition %s, want %s", gd, d)
		}
		b := client.NewBatch(s, 0, len(got))
		if !b.Fits(it) {
			t.Fatalf("prefix accounting short of the body")
		}
		b = client.NewBatch(s, 0, len(got)-1)
		if b.Fits(it) {
			t.Fatalf("prefix accounting over the body")
		}
	}
}

// AC7: a near-limit definition full of <, > and & arrives byte-identical.
func TestNearLimitDefinitionUnescaped(t *testing.T) {
	names := make([]string, 64)
	for i := range names {
		names[i] = fmt.Sprintf("<>&%02d", i) + strings.Repeat("x", 25)
	}
	d := workflowdef.Definition{Initial: names[0], Final: []string{}}
	var enc []byte
	for n := 0; n < 256 && len(enc) < 16284; n++ {
		d.Transitions = append(d.Transitions, workflowdef.Transition{From: []string{names[n%64]}, To: names[(n/64+1+n)%64]})
		var err error
		if enc, err = d.Encode(); err != nil {
			t.Fatalf("transition %d: %v", n, err)
		}
	}
	if len(enc) < 16284 || len(enc) > 16384 || bytes.Count(enc, []byte("<"))+bytes.Count(enc, []byte(">"))+bytes.Count(enc, []byte("&")) < 40 {
		t.Fatalf("fixture is %d bytes", len(enc))
	}
	var got []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, _ = io.ReadAll(r.Body)
		_, _ = w.Write([]byte(`{"accepted":1,"duplicates":0,"gaps":[]}`))
	}))
	defer srv.Close()
	s := src
	s.Definition = enc
	if _, err := newClient(srv.URL, &tokens{"t"}).Post(ctx, s, []client.Item{{Event: json.RawMessage(`{"a":1}`)}}); err != nil {
		t.Fatal(err)
	}
	var m struct {
		Source struct {
			Workflow struct{ Definition json.RawMessage }
		}
	}
	if err := json.Unmarshal(got, &m); err != nil {
		t.Fatal(err)
	}
	raw := m.Source.Workflow.Definition
	if !bytes.Equal(raw, enc) {
		t.Fatalf("definition differs from Encode output (%d vs %d bytes)", len(raw), len(enc))
	}
	for _, esc := range []string{`\u003c`, `\u003e`, `\u0026`} {
		if bytes.Contains(got, []byte(esc)) {
			t.Fatalf("body holds %s", esc)
		}
	}
	if _, err := workflowdef.Parse(raw); err != nil {
		t.Fatal(err)
	}
}

type failingSource struct{ err error }

func (f failingSource) Token(context.Context) (string, error) { return "", f.err }

func TestSharedLoginTokenErrorCarriesItsCause(t *testing.T) {
	why := errors.New("issuer said invalid_grant")
	_, err := newClient("http://127.0.0.1:1", failingSource{why}).Post(ctx, src, nil)
	if !errors.Is(err, why) || err.Error() != "relay ingest unauthorized: no token available" {
		t.Fatalf("token: %v (cause %v)", err, errors.Unwrap(err))
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		problem(w, 401, "UNAUTHENTICATED", nil)
	}))
	defer srv.Close()
	_, err = newClient(srv.URL, &failingRefresh{tokens{sentinel}, why}).Post(ctx, src, nil)
	if !errors.Is(err, why) || err.Error() != "relay ingest unauthorized: status 401 UNAUTHENTICATED: token refresh failed" {
		t.Fatalf("refresh: %v (cause %v)", err, errors.Unwrap(err))
	}
}

type failingRefresh struct {
	tokens
	err error
}

func (f *failingRefresh) Refresh(context.Context) error { return f.err }

func TestSharedLoginServerCannotEchoToken(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		problem(w, 500, "BAD_"+sentinel, map[string]any{"detail": "you sent " + r.Header.Get("Authorization")})
	}))
	defer srv.Close()
	_, err := newClient(srv.URL, &tokens{sentinel}).Post(ctx, src, nil)
	var e *client.Error
	if !errors.As(err, &e) || e.Code != "BAD_[redacted]" || strings.Contains(err.Error(), sentinel) {
		t.Fatalf("err = %v", err)
	}
}

// waitingSource gets no token before the context ends, as one waiting for a
// renewal lock does.
type waitingSource struct {
	why       error
	refreshes int
}

func (w *waitingSource) Token(ctx context.Context) (string, error) {
	<-ctx.Done()
	return "", w.why
}

func (w *waitingSource) Refresh(ctx context.Context) error {
	w.refreshes++
	return ctx.Err()
}

func TestSharedLoginEndedContextKeepsTheFirstCause(t *testing.T) {
	src := &waitingSource{why: errors.New("waiting for another process")}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	_, err := newClient("http://127.0.0.1:0", src).Post(ctx, client.Source{}, nil)
	if !errors.Is(err, src.why) || src.refreshes != 0 {
		t.Fatalf("err %v, cause %v, refreshes %d", err, errors.Unwrap(err), src.refreshes)
	}
}

func TestReceiptMustAccountForEveryEvent(t *testing.T) {
	for _, body := range []string{"null", "{}", `{"accepted":1,"duplicates":0}`, `{"accepted":1,"duplicates":null,"gaps":[]}`, `{"accepted":0,"duplicates":0,"gaps":[]}`, `{"accepted":2,"duplicates":-1,"gaps":[]}`, strings.Repeat(" ", 1<<20) + "{}"} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, body) }))
		_, err := newClient(srv.URL, &tokens{"t"}).Post(ctx, src, []client.Item{{Event: json.RawMessage("{}")}})
		srv.Close()
		var e *client.Error
		if !errors.As(err, &e) || e.Class != client.Rejected {
			t.Fatalf("length %d: %v", len(body), err)
		}
	}
}

func TestInvalidSecondSplitReceipt(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct{ Events []struct{ Task string } }
		json.NewDecoder(r.Body).Decode(&body)
		if len(body.Events) > 1 {
			w.WriteHeader(413)
			return
		}
		if body.Events[0].Task == "b" {
			io.WriteString(w, "{}")
			return
		}
		io.WriteString(w, `{"accepted":0,"duplicates":1,"gaps":[]}`)
	}))
	defer srv.Close()
	_, err := newClient(srv.URL, &tokens{"t"}).Post(ctx, src, []client.Item{{Task: "a", Event: json.RawMessage("{}")}, {Task: "b", Event: json.RawMessage("{}")}})
	if err == nil {
		t.Fatal("accepted invalid second receipt")
	}
}
