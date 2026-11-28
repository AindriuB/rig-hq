// Package api serves the unauthenticated ops endpoints and mounts /v1.
package api

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	righq "github.com/AindriuB/rig-hq"
	"github.com/AindriuB/rig-hq/internal/httpx"
)

const readyTimeout = 2 * time.Second

type ReadyCheck struct {
	Name  string
	Check func(context.Context) error
}

// Route is a method-qualified /v1 pattern, e.g. "GET /v1/tasks/{id}".
type Route struct {
	Pattern string
	Handler http.Handler
}

type Options struct {
	Version  string
	Ready    []ReadyCheck
	V1       http.Handler
	Routes   []Route
	Registry *prometheus.Registry
	Logger   *slog.Logger
}

type Server struct {
	opts     Options
	handler  http.Handler
	draining atomic.Bool
	requests *prometheus.CounterVec
	duration *prometheus.HistogramVec
}

func NewServer(opts Options) *Server {
	if opts.Registry == nil {
		opts.Registry = prometheus.NewRegistry()
	}
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	s := &Server{opts: opts}
	s.requests = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "righq_http_requests_total", Help: "HTTP requests by method, route pattern and status code.",
	}, []string{"method", "route", "code"})
	s.duration = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name: "righq_http_request_duration_seconds", Help: "HTTP request duration by method and route pattern.",
		Buckets: prometheus.DefBuckets,
	}, []string{"method", "route"})
	build := prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "righq_build_info", Help: "Build information.", ConstLabels: prometheus.Labels{"version": opts.Version},
	})
	build.Set(1)
	opts.Registry.MustRegister(
		collectorsGo(), collectorsProcess(), s.requests, s.duration, build,
	)

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"status": "ok"})
	})
	mux.HandleFunc("GET /readyz", s.readyz)
	mux.Handle("GET /metrics", promhttp.HandlerFor(opts.Registry, promhttp.HandlerOpts{}))
	mux.HandleFunc("GET /openapi.json", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(righq.OpenAPI)
	})
	allowed := http.NewServeMux() // path patterns, to find the methods a path accepts
	methods := map[string][]string{}
	for _, rt := range opts.Routes {
		method, path, ok := strings.Cut(rt.Pattern, " ")
		if !ok || !strings.HasPrefix(path, "/v1/") || strings.ContainsAny(method, " /") {
			panic("api: malformed route pattern " + strconv.Quote(rt.Pattern))
		}
		mux.Handle(rt.Pattern, rt.Handler)
		if _, seen := methods[path]; !seen {
			allowed.Handle(path, http.NotFoundHandler())
		}
		methods[path] = append(methods[path], method)
	}
	fallback := opts.V1
	if fallback == nil {
		fallback = httpx.NotFound
	}
	mux.HandleFunc("/v1/", func(w http.ResponseWriter, r *http.Request) {
		if _, path := allowed.Handler(r); path != "" {
			set := map[string]bool{}
			for _, m := range methods[path] {
				set[m] = true
				if m == http.MethodGet {
					set[http.MethodHead] = true
				}
			}
			list := make([]string, 0, len(set))
			for m := range set {
				list = append(list, m)
			}
			sort.Strings(list)
			w.Header().Set("Allow", strings.Join(list, ", "))
			httpx.Problem(w, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "method not allowed", nil)
			return
		}
		fallback.ServeHTTP(w, r)
	})
	s.handler = s.instrument(mux)
	return s
}

func (s *Server) Handler() http.Handler { return s.handler }

// Drain makes /readyz fail so traffic moves away before shutdown.
func (s *Server) Drain() { s.draining.Store(true) }

func (s *Server) readyz(w http.ResponseWriter, r *http.Request) {
	failed := []string{}
	if s.draining.Load() {
		failed = append(failed, "draining")
	}
	for _, c := range s.opts.Ready {
		ctx, cancel := context.WithTimeout(r.Context(), readyTimeout)
		done := make(chan error, 1)
		go func() { done <- c.Check(ctx) }()
		var err error
		select {
		case err = <-done:
		case <-ctx.Done():
			err = ctx.Err()
		}
		cancel()
		if err != nil {
			s.opts.Logger.Warn("readiness check failed", "check", c.Name, "err", err)
			failed = append(failed, c.Name)
		}
	}
	if len(failed) > 0 {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"status": "not ready", "failed": failed})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "ready"})
}

type statusWriter struct {
	http.ResponseWriter
	code int
}

func (w *statusWriter) WriteHeader(c int) {
	if w.code == 0 {
		w.code = c
	}
	w.ResponseWriter.WriteHeader(c)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	if w.code == 0 {
		w.code = http.StatusOK
	}
	return w.ResponseWriter.Write(b)
}

func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (s *Server) instrument(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		sw := &statusWriter{ResponseWriter: w}
		next.ServeHTTP(sw, r)
		pattern := r.Pattern // the mux sets it on this same request
		if pattern == "" {
			pattern = "unmatched"
		}
		if sw.code == 0 {
			sw.code = http.StatusOK
		}
		method := metricMethod(r.Method)
		s.requests.WithLabelValues(method, pattern, strconv.Itoa(sw.code)).Inc()
		s.duration.WithLabelValues(method, pattern).Observe(time.Since(start).Seconds())
	})
}

// metricMethod bounds the method label: client-supplied methods outside the
// standard set collapse to OTHER.
func metricMethod(m string) string {
	switch m {
	case http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut,
		http.MethodPatch, http.MethodDelete, http.MethodConnect,
		http.MethodOptions, http.MethodTrace:
		return m
	}
	return "OTHER"
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
