// Package otlp is the cell's tracer: spans on the request path, sampled once at the edge, and an
// OTLP/JSON exporter that posts them to New Relic's OTLP intake with net/http and nothing else.
// It is the third hand written exporter next to the S3 driver and the metrics push, for the same
// reason as those two: the module's dependency set is four entries, the OpenTelemetry SDK would
// multiply it by ten, and the wire format is a documented JSON shape that fits in a page. The
// intake accepts http/json, verified against it before the port (DECISIONS 2026-08-31,
// "Observability moves to New Relic's free tier").
//
// # What is traced, and what it costs
//
// A request is sampled or not exactly once, in the gateway's middleware, by one random draw
// against the configured rate. An unsampled request pays that draw and a handful of nil checks
// and nothing else: every method on a nil *Span is a no-op, so the call sites in the cell read
// the same whether tracing is on, off or missed. A sampled request pays a few allocations and
// two clock reads per span, and its spans leave through a bounded queue that the exporter
// drains off the ack path. A full queue drops the span and counts it; nothing here ever blocks
// a handler or the engine goroutine.
//
// The engine itself is never instrumented: the engine.apply span is measured by the cell around
// the call, on the engine goroutine, with the same clock reads the sampled engine time metric
// already makes. The engine reads no clock and knows nothing about spans, which is what keeps
// replay byte-identical with tracing on.
package otlp

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/clobberhq/clobber/internal/useragent"
)

// Kind is the OTLP span kind, with the numeric values the wire format uses.
type Kind int

const (
	KindInternal Kind = 1
	KindServer   Kind = 2
	KindClient   Kind = 3
)

// Attr is one span or resource attribute. Values are strings, integers or booleans; that is
// all the call sites need and all the JSON encoder below handles.
type Attr struct {
	Key string
	Str string
	Int int64
	// Type says which of the value fields is meant: 's', 'i' or 'b'.
	Type byte
	Bool bool
}

// String makes a string attribute.
func String(key, value string) Attr { return Attr{Key: key, Str: value, Type: 's'} }

// Int makes an integer attribute.
func Int(key string, value int64) Attr { return Attr{Key: key, Int: value, Type: 'i'} }

// Bool makes a boolean attribute.
func Bool(key string, value bool) Attr { return Attr{Key: key, Bool: value, Type: 'b'} }

// Sink is where ended spans go. The Exporter is the production sink; tests use a slice.
type Sink interface {
	Enqueue(*Span)
}

// Tracer decides sampling and mints spans. A nil *Tracer is a working tracer that samples
// nothing, so composition can hand one around unconditionally.
type Tracer struct {
	sample float64
	sink   Sink
}

// New returns a tracer sampling the given fraction of roots (0 traces nothing, 1 traces every
// request) into sink. Values outside [0, 1] are clamped.
func New(sample float64, sink Sink) *Tracer {
	if sample <= 0 || sink == nil {
		return nil
	}
	if sample > 1 {
		sample = 1
	}
	return &Tracer{sample: sample, sink: sink}
}

// Start begins a root span, or returns nil when this request is not sampled. The draw is the
// only per-request cost of an unsampled request.
func (t *Tracer) Start(name string, kind Kind) *Span {
	if t == nil {
		return nil
	}
	if t.sample < 1 && rand.Float64() >= t.sample {
		return nil
	}
	return t.root(name, kind)
}

// StartAlways begins a root span whatever the sample rate is. It exists for the loops that run on
// the hour rather than on the request: sampling is how the frequent is made affordable, and there
// is nothing frequent about an hourly pass. At 0.05 an hourly loop draws a span every twenty
// hours, which is indistinguishable from a loop that has stopped, and a service whose evidence
// arrives once a day cannot be alerted on at all.
func (t *Tracer) StartAlways(name string, kind Kind) *Span {
	if t == nil {
		return nil
	}
	return t.root(name, kind)
}

func (t *Tracer) root(name string, kind Kind) *Span {
	s := &Span{tracer: t, name: name, kind: kind, start: time.Now()}
	hi, lo := rand.Uint64(), rand.Uint64()
	putUint64(s.traceID[:8], hi)
	putUint64(s.traceID[8:], lo)
	putUint64(s.spanID[:], rand.Uint64())
	return s
}

func putUint64(b []byte, v uint64) {
	for i := 7; i >= 0; i-- {
		b[i] = byte(v)
		v >>= 8
	}
}

// Span is one timed operation. Every method is safe on a nil receiver and does nothing there,
// which is what makes tracing free to leave in place at the call sites.
type Span struct {
	tracer  *Tracer
	traceID [16]byte
	spanID  [8]byte
	parent  [8]byte
	name    string
	kind    Kind
	start   time.Time

	mu      sync.Mutex
	end     time.Time
	attrs   []Attr
	service string
	status  int // 0 unset, 2 error, as OTLP writes it
	msg     string
	ended   bool
}

// Child begins a span under s with the same trace id. Nil in, nil out.
func (s *Span) Child(name string, kind Kind) *Span {
	if s == nil {
		return nil
	}
	c := &Span{tracer: s.tracer, traceID: s.traceID, parent: s.spanID, name: name, kind: kind,
		start: time.Now()}
	putUint64(c.spanID[:], rand.Uint64())
	return c
}

// Set adds attributes. Safe to call from any goroutine until End.
func (s *Span) Set(attrs ...Attr) *Span {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	s.attrs = append(s.attrs, attrs...)
	s.mu.Unlock()
	return s
}

// SetService declares which APM service this span belongs to, so Encode buckets it into its own
// resourceSpans block with service.name set to name. Empty (the default) keeps today's behaviour:
// the span lands in the exporter's own resource, unchanged. Meant for a root span; a call on any
// span works the same way since bucketing only looks at each span's own service.
func (s *Span) SetService(name string) *Span {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	s.service = name
	s.mu.Unlock()
	return s
}

// Rename replaces the span's name, for a root whose route is only known after routing.
func (s *Span) Rename(name string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.name = name
	s.mu.Unlock()
}

// Error marks the span failed with a message. The intake shows the span red and counts it in the
// error rate; the message lands as the span's status message.
func (s *Span) Error(msg string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.status = 2
	s.msg = msg
	s.mu.Unlock()
}

// End stamps the end time and hands the span to the sink. A second End is ignored.
func (s *Span) End() {
	if s == nil {
		return
	}
	s.mu.Lock()
	if s.ended {
		s.mu.Unlock()
		return
	}
	s.ended = true
	s.end = time.Now()
	s.mu.Unlock()
	s.tracer.sink.Enqueue(s)
}

// TraceID is the hex trace id, for tests and for stamping a log line.
func (s *Span) TraceID() string {
	if s == nil {
		return ""
	}
	return hex.EncodeToString(s.traceID[:])
}

// SpanID is the hex span id.
func (s *Span) SpanID() string {
	if s == nil {
		return ""
	}
	return hex.EncodeToString(s.spanID[:])
}

// ParentID is the hex parent span id, empty for a root.
func (s *Span) ParentID() string {
	if s == nil || s.parent == [8]byte{} {
		return ""
	}
	return hex.EncodeToString(s.parent[:])
}

// Name is the span's current name.
func (s *Span) Name() string {
	if s == nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.name
}

// Attrs is a copy of the span's attributes, for tests.
func (s *Span) Attrs() []Attr {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Attr(nil), s.attrs...)
}

// Service is the service this span declared with SetService, empty for the default.
func (s *Span) Service() string {
	if s == nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.service
}

// Duration is end minus start, zero until End.
func (s *Span) Duration() time.Duration {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.end.IsZero() {
		return 0
	}
	return s.end.Sub(s.start)
}

// Failed reports whether Error was called.
func (s *Span) Failed() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.status == 2
}

// The exporter.

const (
	defaultQueue      = 4096
	defaultBatch      = 512
	defaultFlushEvery = 2 * time.Second
	defaultTimeout    = 10 * time.Second
	// maxBody is the intake's documented limit, 15 MiB uncompressed; a batch that would cross it
	// is split. At a few hundred bytes a span, 512 spans are far below it.
	maxBody = 15 << 20
)

// Exporter batches ended spans and posts them as OTLP/JSON. One per process.
type Exporter struct {
	apiKey   string
	resource []Attr

	// Endpoint is the traces intake URL, derived from the region by NewRelicExporter; tests
	// point it at a local server.
	Endpoint string
	// MetricsEndpoint is the same intake's metrics path, used by PostMetrics (metrics.go). It
	// is the same host and the same key: what makes a metric land on the service entity is the
	// resource this exporter already carries, not a second client.
	MetricsEndpoint string
	Client          *http.Client
	// Logf hears failed posts, once and then every 20th; nil is silence.
	Logf func(format string, args ...any)
	// BatchSize and FlushEvery bound how long a span waits in memory.
	BatchSize  int
	FlushEvery time.Duration

	queue chan *Span

	mu          sync.Mutex
	exported    uint64
	dropped     uint64
	failures    uint64
	consecutive int
	lastExport  time.Time
}

// NewRelicExporter makes an exporter for New Relic's OTLP intake, which speaks the same
// OTLP/JSON this package already encodes: verified against the live endpoint before this was
// written, it answers 200 to the exact payload Encode produces, so no protobuf encoder and no
// OpenTelemetry SDK come with the move. Region is "eu" for the EU data centre, anything else
// (including empty) for the US one, and it is fixed when the account is created, not later.
// The key is an ingest license key, not a user key.
func NewRelicExporter(licenseKey, region string, resource []Attr) *Exporter {
	host := "otlp.nr-data.net:4318"
	if region == "eu" {
		host = "otlp.eu01.nr-data.net:4318"
	}
	return &Exporter{
		apiKey:          licenseKey,
		resource:        append([]Attr(nil), resource...),
		Endpoint:        "https://" + host + "/v1/traces",
		MetricsEndpoint: "https://" + host + "/v1/metrics",
		Client:          &http.Client{Timeout: defaultTimeout},
		BatchSize:       defaultBatch,
		FlushEvery:      defaultFlushEvery,
		queue:           make(chan *Span, defaultQueue),
	}
}

// Enqueue accepts an ended span without blocking. A full queue means the exporter is behind
// (the intake is slow or down); the span is dropped and counted rather than making a handler
// wait for the intake.
func (e *Exporter) Enqueue(s *Span) {
	select {
	case e.queue <- s:
	default:
		e.mu.Lock()
		e.dropped++
		e.mu.Unlock()
	}
}

// Run drains the queue in batches until ctx ends, then flushes what is left once so a graceful
// drain does not lose the last spans.
func (e *Exporter) Run(ctx context.Context) {
	t := time.NewTicker(e.FlushEvery)
	defer t.Stop()
	batch := make([]*Span, 0, e.BatchSize)
	for {
		select {
		case <-ctx.Done():
			batch = e.drain(batch)
			if len(batch) > 0 {
				e.post(context.Background(), batch)
			}
			return
		case s := <-e.queue:
			batch = append(batch, s)
			if len(batch) >= e.BatchSize {
				e.post(ctx, batch)
				batch = batch[:0]
			}
		case <-t.C:
			if len(batch) > 0 {
				e.post(ctx, batch)
				batch = batch[:0]
			}
		}
	}
}

// Flush posts everything queued right now. Tests and the drain path use it.
func (e *Exporter) Flush(ctx context.Context) {
	batch := e.drain(nil)
	if len(batch) > 0 {
		e.post(ctx, batch)
	}
}

func (e *Exporter) drain(batch []*Span) []*Span {
	for {
		select {
		case s := <-e.queue:
			batch = append(batch, s)
		default:
			return batch
		}
	}
}

// Stats reports lifetime counts: spans the intake accepted, spans dropped at the queue, and
// posts that failed. The cell publishes them as gauges.
func (e *Exporter) Stats() (exported, dropped, failures uint64, lastExport time.Time) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.exported, e.dropped, e.failures, e.lastExport
}

func (e *Exporter) post(ctx context.Context, batch []*Span) {
	body, err := Encode(e.resource, batch)
	if err != nil {
		e.fail(len(batch), fmt.Errorf("encoding: %w", err))
		return
	}
	if len(body) > maxBody && len(batch) > 1 {
		half := len(batch) / 2
		e.post(ctx, batch[:half])
		e.post(ctx, batch[half:])
		return
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.Endpoint, bytes.NewReader(body))
	if err != nil {
		e.fail(len(batch), err)
		return
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("api-key", e.apiKey)
	useragent.Set(req)
	resp, err := e.Client.Do(req)
	if err != nil {
		e.fail(len(batch), err)
		return
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode/100 != 2 {
		e.fail(len(batch), fmt.Errorf("newrelic answered %d", resp.StatusCode))
		return
	}
	e.mu.Lock()
	e.exported += uint64(len(batch))
	e.consecutive = 0
	e.lastExport = time.Now()
	e.mu.Unlock()
}

func (e *Exporter) fail(n int, err error) {
	e.mu.Lock()
	e.failures++
	e.consecutive++
	c := e.consecutive
	e.mu.Unlock()
	if e.Logf != nil && (c == 1 || c%20 == 0) {
		e.Logf("trace export failed (%d in a row, %d spans): %v", c, n, err)
	}
}

// The OTLP/JSON shapes. Ids are hex strings and 64 bit integers are decimal strings, as the
// OTLP JSON mapping specifies.

type jsonPayload struct {
	ResourceSpans []jsonResourceSpans `json:"resourceSpans"`
}

type jsonResourceSpans struct {
	Resource   jsonResource     `json:"resource"`
	ScopeSpans []jsonScopeSpans `json:"scopeSpans"`
}

type jsonResource struct {
	Attributes []jsonKV `json:"attributes"`
}

type jsonScopeSpans struct {
	Scope jsonScope  `json:"scope"`
	Spans []jsonSpan `json:"spans"`
}

type jsonScope struct {
	Name string `json:"name"`
}

type jsonSpan struct {
	TraceID      string      `json:"traceId"`
	SpanID       string      `json:"spanId"`
	ParentSpanID string      `json:"parentSpanId,omitempty"`
	Name         string      `json:"name"`
	Kind         int         `json:"kind"`
	Start        string      `json:"startTimeUnixNano"`
	End          string      `json:"endTimeUnixNano"`
	Attributes   []jsonKV    `json:"attributes,omitempty"`
	Status       *jsonStatus `json:"status,omitempty"`
}

type jsonStatus struct {
	Code    int    `json:"code"`
	Message string `json:"message,omitempty"`
}

type jsonKV struct {
	Key   string    `json:"key"`
	Value jsonValue `json:"value"`
}

type jsonValue struct {
	Str  *string `json:"stringValue,omitempty"`
	Int  *string `json:"intValue,omitempty"`
	Bool *bool   `json:"boolValue,omitempty"`
}

func kvs(attrs []Attr) []jsonKV {
	out := make([]jsonKV, 0, len(attrs))
	for _, a := range attrs {
		kv := jsonKV{Key: a.Key}
		switch a.Type {
		case 'i':
			v := strconv.FormatInt(a.Int, 10)
			kv.Value.Int = &v
		case 'b':
			v := a.Bool
			kv.Value.Bool = &v
		default:
			v := a.Str
			kv.Value.Str = &v
		}
		out = append(out, kv)
	}
	return out
}

// Encode renders one batch as an OTLP/JSON ExportTraceServiceRequest. Exported so a test can
// check the exact wire shape without a server.
//
// Every span also carries operation.name equal to its name. The OTLP mapping reads the
// span name as the resource and derives the operation from the span kind, so without it every
// internal span shows up as "Internal"; with it the APM reads cell.submit, journal.append and
// engine.apply as operations and the resource.name attribute (the route, the command kind) as
// the resource, which is what an operator wants to group by.
//
// A span that never called SetService lands in one resourceSpans block carrying resource
// unchanged, exactly as before this could bucket by service. A span that did gets its own
// resourceSpans block, resource plus that service.name in place of the exporter's own. The batch
// is small (BatchSize defaults to 512), so bucketing into a map and sorting the bucket names for
// a stable, testable encoding costs nothing worth avoiding.
func Encode(resource []Attr, batch []*Span) ([]byte, error) {
	buckets := map[string][]*Span{}
	for _, s := range batch {
		s.mu.Lock()
		svc := s.service
		s.mu.Unlock()
		buckets[svc] = append(buckets[svc], s)
	}
	services := make([]string, 0, len(buckets))
	for svc := range buckets {
		services = append(services, svc)
	}
	sort.Strings(services)

	resourceSpans := make([]jsonResourceSpans, 0, len(services))
	for _, svc := range services {
		res := resource
		if svc != "" {
			res = withService(resource, svc)
		}
		resourceSpans = append(resourceSpans, jsonResourceSpans{
			Resource:   jsonResource{Attributes: kvs(res)},
			ScopeSpans: []jsonScopeSpans{{Scope: jsonScope{Name: "clobber"}, Spans: encodeSpans(buckets[svc])}},
		})
	}
	p := jsonPayload{ResourceSpans: resourceSpans}
	return json.Marshal(p)
}

func encodeSpans(batch []*Span) []jsonSpan {
	spans := make([]jsonSpan, 0, len(batch))
	for _, s := range batch {
		s.mu.Lock()
		attrs := make([]Attr, 0, len(s.attrs)+1)
		attrs = append(attrs, String("operation.name", s.name))
		attrs = append(attrs, s.attrs...)
		js := jsonSpan{
			TraceID:      hex.EncodeToString(s.traceID[:]),
			SpanID:       hex.EncodeToString(s.spanID[:]),
			ParentSpanID: s.ParentID(),
			Name:         s.name,
			Kind:         int(s.kind),
			Start:        strconv.FormatInt(s.start.UnixNano(), 10),
			End:          strconv.FormatInt(s.end.UnixNano(), 10),
			Attributes:   kvs(attrs),
		}
		if s.status != 0 {
			js.Status = &jsonStatus{Code: s.status, Message: s.msg}
		}
		s.mu.Unlock()
		spans = append(spans, js)
	}
	return spans
}

// withService returns a copy of resource with service.name set to service, replacing an existing
// service.name attribute or appending one.
func withService(resource []Attr, service string) []Attr {
	out := make([]Attr, 0, len(resource)+1)
	replaced := false
	for _, a := range resource {
		if a.Key == "service.name" {
			out = append(out, String("service.name", service))
			replaced = true
			continue
		}
		out = append(out, a)
	}
	if !replaced {
		out = append(out, String("service.name", service))
	}
	return out
}

// Memory is a Sink that keeps every span, for tests.
type Memory struct {
	mu    sync.Mutex
	Spans []*Span
}

// Enqueue appends.
func (m *Memory) Enqueue(s *Span) {
	m.mu.Lock()
	m.Spans = append(m.Spans, s)
	m.mu.Unlock()
}

// Take returns and clears what was collected.
func (m *Memory) Take() []*Span {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := m.Spans
	m.Spans = nil
	return out
}

// Context carriage. The gateway puts the request's span in the context and everything below it
// (the pgx tracer in store/, the object store decorator in blob/) picks the parent up from
// there, so a client span attaches to the work that caused it without every call site passing a
// span down by hand. A context with no span yields nil, and every method on a nil *Span is a
// no-op, so an unsampled request pays one type assertion and nothing else.
type spanKey struct{}

// WithSpan returns a context carrying span as the parent for the work below it.
func WithSpan(ctx context.Context, s *Span) context.Context {
	return context.WithValue(ctx, spanKey{}, s)
}

// SpanFrom returns the span the context carries, or nil.
func SpanFrom(ctx context.Context) *Span {
	s, _ := ctx.Value(spanKey{}).(*Span)
	return s
}
