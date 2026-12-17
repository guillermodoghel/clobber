package gateway

import (
	"context"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/clobberhq/clobber/internal/otlp"
)

// Tracing on the request path. One root span per HTTP request, sampled at the edge, with the
// cell's spans (submit, journal append, engine apply) hung under it. See internal/otlp for what
// it costs and DECISIONS 2026-08-26 for why the spans stop at the engine's door.

// WithTracer turns request tracing on for the public server. A nil tracer leaves the middleware
// out entirely.
func WithTracer(t *otlp.Tracer) ServerOption {
	return func(s *Server) { s.tracer = t }
}

// WithMetrics wires the cell's counters into the request path, so clobber_http_requests_total
// and clobber_http_status_total count every request the public server serves. A nil metrics
// leaves the middleware out entirely.
func WithMetrics(m *Metrics) ServerOption {
	return func(s *Server) { s.metrics = m }
}

// SpanOf returns the span the request is running under, or nil, on which every span method is a
// no-op. Handlers and the cell use it to attach attributes and children.
//
// The span rides in internal/otlp's own context key rather than one of the gateway's, so that
// the layers below (the pgx tracer in store/, the object store decorator in blob/) find the same
// parent without importing this package.
func SpanOf(ctx context.Context) *otlp.Span { return otlp.SpanFrom(ctx) }

// withTrace opens the root span and closes it with the route, the status and the request id.
// The route pattern is only known after chi has matched, so the span is renamed at the end;
// the intake reads resource.name for the resource and the span name for the operation.
func (s *Server) withTrace(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		root := s.tracer.Start("http.request", otlp.KindServer)
		if root == nil {
			next.ServeHTTP(w, r)
			return
		}
		sw := &statusWriter{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(sw, r.WithContext(otlp.WithSpan(r.Context(), root)))
		route := r.URL.Path
		if rctx := chi.RouteContext(r.Context()); rctx != nil && rctx.RoutePattern() != "" {
			route = rctx.RoutePattern()
		}
		resource := r.Method + " " + route
		root.Set(
			otlp.String("resource.name", resource),
			otlp.String("http.method", r.Method),
			otlp.String("http.route", route),
			otlp.Int("http.status_code", int64(sw.status)),
			otlp.String("request_id", RequestID(r)),
		)
		if sw.status >= 500 {
			root.Error(http.StatusText(sw.status))
		}
		root.End()
	})
}

// withMetrics increments the two HTTP counters at the end of each request: clobber_http_
// requests_total by the resolved chi route (independent of the tracer, so the counters exist
// with tracing off), and clobber_http_status_total by the status class. Same route resolution
// as withTrace, kept separate so each family stays a single dimension (DECISIONS 2026-08-26).
func (s *Server) withMetrics(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.metrics == nil {
			next.ServeHTTP(w, r)
			return
		}
		sw := &statusWriter{ResponseWriter: w, status: http.StatusOK}
		start := time.Now()
		next.ServeHTTP(sw, r)
		took := time.Since(start)
		route := r.URL.Path
		if rctx := chi.RouteContext(r.Context()); rctx != nil && rctx.RoutePattern() != "" {
			route = rctx.RoutePattern()
		}
		s.metrics.observeHTTP(r.Method+" "+route, sw.status)
		// The same request again, in the shape the OpenTelemetry conventions define, because the
		// vendor's APM experience is metrics first and reads nothing else (metrics.go).
		s.metrics.observeHTTPDuration(r.Method, route, sw.status, took)
	})
}

// statusWriter remembers the status the handler wrote. Unwrap keeps http.ResponseController
// (flush, hijack, deadlines) working through it.
type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(code int) {
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
