package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	righq "github.com/AindriuB/rig-hq"
)

func get(h http.Handler, method, path string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(method, path, nil))
	return w
}

func TestHealthz(t *testing.T) {
	w := get(NewServer(Options{}).Handler(), "GET", "/healthz")
	if w.Code != 200 || strings.TrimSpace(w.Body.String()) != `{"status":"ok","version":""}` {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
}

func TestHealthzVersion(t *testing.T) {
	w := get(NewServer(Options{Version: "v9"}).Handler(), "GET", "/healthz")
	if w.Code != 200 || strings.TrimSpace(w.Body.String()) != `{"status":"ok","version":"v9"}` {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
}

func TestReadyzOK(t *testing.T) {
	s := NewServer(Options{Ready: []ReadyCheck{{"db", func(context.Context) error { return nil }}}})
	w := get(s.Handler(), "GET", "/readyz")
	if w.Code != 200 || strings.TrimSpace(w.Body.String()) != `{"status":"ready"}` {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
}

func failed(t *testing.T, w *httptest.ResponseRecorder) []string {
	t.Helper()
	var b struct {
		Status string   `json:"status"`
		Failed []string `json:"failed"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &b); err != nil || w.Code != 503 || b.Status != "not ready" {
		t.Fatalf("%d %s %v", w.Code, w.Body, err)
	}
	return b.Failed
}

func TestReadyzFailingCheck(t *testing.T) {
	s := NewServer(Options{Ready: []ReadyCheck{
		{"ok", func(context.Context) error { return nil }},
		{"db", func(context.Context) error { return errors.New("down") }},
	}})
	f := failed(t, get(s.Handler(), "GET", "/readyz"))
	if len(f) != 1 || f[0] != "db" {
		t.Fatalf("%v", f)
	}
}

func TestReadyzCheckTimesOut(t *testing.T) {
	block := make(chan struct{})
	defer close(block)
	s := NewServer(Options{Ready: []ReadyCheck{{"slow", func(context.Context) error { <-block; return nil }}}})
	start := time.Now()
	f := failed(t, get(s.Handler(), "GET", "/readyz"))
	if len(f) != 1 || f[0] != "slow" || time.Since(start) > 4*time.Second {
		t.Fatalf("%v after %v", f, time.Since(start))
	}
}

func TestReadyzAfterDrain(t *testing.T) {
	s := NewServer(Options{})
	s.Drain()
	f := failed(t, get(s.Handler(), "GET", "/readyz"))
	if len(f) != 1 || f[0] != "draining" {
		t.Fatalf("%v", f)
	}
}

func TestMetricsCountByRoutePattern(t *testing.T) {
	s := NewServer(Options{Version: "v9"})
	get(s.Handler(), "GET", "/healthz")
	get(s.Handler(), "GET", "/no/such")
	body := get(s.Handler(), "GET", "/metrics").Body.String()
	for _, want := range []string{
		`righq_http_requests_total{code="200",method="GET",route="GET /healthz"} 1`,
		`righq_http_requests_total{code="404",method="GET",route="unmatched"} 1`,
		`righq_build_info{version="v9"} 1`,
		`righq_http_request_duration_seconds_count{method="GET",route="GET /healthz"} 1`,
		`go_goroutines`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("metrics missing %q", want)
		}
	}
	if strings.Contains(body, "/no/such") {
		t.Error("raw path leaked into labels")
	}
}

func TestOpenAPIServed(t *testing.T) {
	w := get(NewServer(Options{}).Handler(), "GET", "/openapi.json")
	if w.Code != 200 || w.Header().Get("Content-Type") != "application/json" || w.Body.String() != string(righq.OpenAPI) {
		t.Fatalf("%d %q", w.Code, w.Header().Get("Content-Type"))
	}
}

func TestOpenAPIDocument(t *testing.T) {
	var d struct {
		OpenAPI    string         `json:"openapi"`
		Paths      map[string]any `json:"paths"`
		Components struct {
			SecuritySchemes map[string]map[string]string `json:"securitySchemes"`
		} `json:"components"`
	}
	if err := json.Unmarshal(righq.OpenAPI, &d); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(d.OpenAPI, "3.1.") {
		t.Fatal(d.OpenAPI)
	}
	for _, p := range []string{"/healthz", "/readyz", "/metrics", "/openapi.json"} {
		if _, ok := d.Paths[p]; !ok {
			t.Errorf("missing path %s", p)
		}
	}
	b := d.Components.SecuritySchemes["bearer"]
	if b["type"] != "http" || b["scheme"] != "bearer" {
		t.Fatalf("%v", b)
	}
}

func TestV1NilIs404(t *testing.T) {
	w := get(NewServer(Options{}).Handler(), "GET", "/v1/anything")
	if w.Code != 404 || !strings.Contains(w.Body.String(), `"code":"NOT_FOUND"`) {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
}

func TestV1Mounted(t *testing.T) {
	v1 := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) })
	if w := get(NewServer(Options{V1: v1}).Handler(), "GET", "/v1/x"); w.Code != 204 {
		t.Fatal(w.Code)
	}
}

func TestMetricsMethodLabelBounded(t *testing.T) {
	s := NewServer(Options{Version: "v9"})
	for _, m := range []string{"X0", "X1", "X2"} {
		get(s.Handler(), m, "/healthz")
	}
	body := get(s.Handler(), "GET", "/metrics").Body.String()
	if strings.Contains(body, `method="X0"`) {
		t.Error("raw method leaked into labels")
	}
	if !strings.Contains(body, `method="OTHER"`) {
		t.Error("expected OTHER method label")
	}
}

func routed(patterns ...string) *Server {
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) })
	var rs []Route
	for _, p := range patterns {
		rs = append(rs, Route{Pattern: p, Handler: h})
	}
	return NewServer(Options{Routes: rs})
}

func TestRouteLabel(t *testing.T) {
	s := routed("GET /v1/things/{id}")
	if w := get(s.Handler(), "GET", "/v1/things/7"); w.Code != 204 {
		t.Fatal(w.Code)
	}
	body := get(s.Handler(), "GET", "/metrics").Body.String()
	if !strings.Contains(body, `route="GET /v1/things/{id}"`) {
		t.Fatalf("route label missing:\n%s", body)
	}
}

func TestMethodNotAllowed(t *testing.T) {
	s := routed("GET /v1/things/{id}", "PUT /v1/things/{id}")
	w := get(s.Handler(), "DELETE", "/v1/things/1")
	if w.Code != 405 || w.Header().Get("Allow") != "GET, HEAD, PUT" ||
		w.Header().Get("Content-Type") != "application/problem+json" || !strings.Contains(w.Body.String(), `"code":"METHOD_NOT_ALLOWED"`) {
		t.Fatalf("%d %v %s", w.Code, w.Header(), w.Body)
	}
	w = get(routed("GET /v1/things/{id}").Handler(), "DELETE", "/v1/things/1")
	if w.Header().Get("Allow") != "GET, HEAD" {
		t.Fatal(w.Header().Get("Allow"))
	}
	if w := get(s.Handler(), "HEAD", "/v1/things/1"); w.Code != 204 {
		t.Fatal(w.Code)
	}
}

func TestV1Fallback(t *testing.T) {
	var hit bool
	v1 := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hit = true; w.WriteHeader(204) })
	s := NewServer(Options{V1: v1, Routes: []Route{{Pattern: "GET /v1/things/{id}", Handler: v1}}})
	hit = false
	if w := get(s.Handler(), "GET", "/v1/x"); w.Code != 204 || !hit {
		t.Fatal(w.Code)
	}
	w := get(routed("GET /v1/a").Handler(), "GET", "/v1/x")
	if w.Code != 404 || w.Header().Get("Content-Type") != "application/problem+json" {
		t.Fatalf("%d %v", w.Code, w.Header())
	}
}

func TestMalformedRoutePanics(t *testing.T) {
	for _, p := range []string{"/v1/x", "GET /x", "GET v1/x"} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("no panic for %q", p)
				}
			}()
			routed(p)
		}()
	}
}

func TestMethodNotAllowedAcrossPatterns(t *testing.T) {
	s := routed("GET /v1/things/{id}", "POST /v1/things/new")
	w := get(s.Handler(), "DELETE", "/v1/things/new")
	if w.Code != 405 || w.Header().Get("Allow") != "GET, HEAD, POST" {
		t.Fatalf("%d %q", w.Code, w.Header().Get("Allow"))
	}
}

func TestEmptyMethodRoutePanics(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Error("no panic for empty method")
		}
	}()
	routed(" /v1/any")
}

func TestReadyzOneCheckInFlight(t *testing.T) {
	block := make(chan struct{})
	var cur, max, calls atomic.Int32
	s := NewServer(Options{Ready: []ReadyCheck{{"stuck", func(context.Context) error {
		calls.Add(1)
		n := cur.Add(1)
		for {
			m := max.Load()
			if n <= m || max.CompareAndSwap(m, n) {
				break
			}
		}
		<-block
		cur.Add(-1)
		return nil
	}}}})
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			start := time.Now()
			f := failed(t, get(s.Handler(), "GET", "/readyz"))
			if len(f) != 1 || time.Since(start) > 4*time.Second {
				t.Errorf("%v after %v", f, time.Since(start))
			}
		}()
	}
	wg.Wait()
	close(block)
	if max.Load() > 1 || calls.Load() != 1 {
		t.Fatalf("max in flight %d, calls %d", max.Load(), calls.Load())
	}
}
