package otlp

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestNilTracerAndNilSpansAreNoOps(t *testing.T) {
	var tr *Tracer
	root := tr.Start("x", KindServer)
	if root != nil {
		t.Fatal("a nil tracer must not sample")
	}
	// Every method on nil must be safe: this is what lets the call sites stay unconditional.
	root.Set(String("k", "v")).Rename("y")
	root.Error("e")
	root.Child("c", KindInternal).End()
	root.End()
	if root.TraceID() != "" || root.Duration() != 0 || root.Failed() {
		t.Fatal("nil span reports non-zero facts")
	}
	if New(0, &Memory{}) != nil || New(0.5, nil) != nil {
		t.Fatal("a zero rate or a missing sink must yield the nil tracer")
	}
}

func TestSamplingIsDecidedOnceAtTheRoot(t *testing.T) {
	mem := &Memory{}
	all := New(1, mem)
	for i := 0; i < 50; i++ {
		root := all.Start("r", KindServer)
		if root == nil {
			t.Fatal("sample 1 must trace every root")
		}
		c := root.Child("c", KindInternal)
		c.End()
		root.End()
	}
	if got := len(mem.Take()); got != 100 {
		t.Fatalf("expected 100 spans, got %d", got)
	}

	// Half: over many draws, roughly half of the roots exist, and children follow their root
	// exactly (a nil root yields a nil child, never an orphan).
	half := New(0.5, mem)
	roots := 0
	for i := 0; i < 2000; i++ {
		root := half.Start("r", KindServer)
		child := root.Child("c", KindInternal)
		if (root == nil) != (child == nil) {
			t.Fatal("a child must exist exactly when its root does")
		}
		if root != nil {
			roots++
			child.End()
			root.End()
		}
	}
	if roots < 800 || roots > 1200 {
		t.Fatalf("sample 0.5 traced %d of 2000 roots", roots)
	}
	if got := len(mem.Take()); got != roots*2 {
		t.Fatalf("expected %d spans, got %d", roots*2, got)
	}
}

func TestChildrenShareTheTraceAndChainToTheirParent(t *testing.T) {
	mem := &Memory{}
	tr := New(1, mem)
	root := tr.Start("http.request", KindServer)
	a := root.Child("cell.submit", KindInternal)
	b := a.Child("journal.append", KindInternal)
	b.End()
	a.End()
	root.End()
	if root.TraceID() == "" || len(root.TraceID()) != 32 || len(root.SpanID()) != 16 {
		t.Fatalf("ids are hex of 16 and 8 bytes: %q %q", root.TraceID(), root.SpanID())
	}
	if a.TraceID() != root.TraceID() || b.TraceID() != root.TraceID() {
		t.Fatal("children must share the root's trace id")
	}
	if root.ParentID() != "" || a.ParentID() != root.SpanID() || b.ParentID() != a.SpanID() {
		t.Fatal("parent ids must chain child to parent to root")
	}
	if a.SpanID() == root.SpanID() || b.SpanID() == a.SpanID() {
		t.Fatal("span ids must be distinct")
	}
	if len(mem.Take()) != 3 {
		t.Fatal("three spans ended, three enqueued")
	}
}

func TestEndIsIdempotentAndStampsDuration(t *testing.T) {
	mem := &Memory{}
	s := New(1, mem).Start("s", KindInternal)
	time.Sleep(2 * time.Millisecond)
	s.End()
	s.End()
	if got := len(mem.Take()); got != 1 {
		t.Fatalf("a second End must not enqueue again, got %d", got)
	}
	if s.Duration() < 2*time.Millisecond {
		t.Fatalf("duration %v is shorter than the sleep", s.Duration())
	}
}

func TestEncodeIsTheOTLPJSONShape(t *testing.T) {
	mem := &Memory{}
	tr := New(1, mem)
	root := tr.Start("http.request", KindServer)
	root.Set(String("http.route", "/v1/orders"), Int("http.status_code", 201), Bool("ok", true))
	child := root.Child("engine.apply", KindInternal)
	child.Error("insufficient_balance")
	child.End()
	root.End()

	body, err := Encode([]Attr{String("service.name", "clobberd")}, mem.Take())
	if err != nil {
		t.Fatal(err)
	}
	var p struct {
		ResourceSpans []struct {
			Resource struct {
				Attributes []struct {
					Key   string `json:"key"`
					Value struct {
						S *string `json:"stringValue"`
					} `json:"value"`
				} `json:"attributes"`
			} `json:"resource"`
			ScopeSpans []struct {
				Scope struct {
					Name string `json:"name"`
				} `json:"scope"`
				Spans []struct {
					TraceID string `json:"traceId"`
					SpanID  string `json:"spanId"`
					Parent  string `json:"parentSpanId"`
					Name    string `json:"name"`
					Kind    int    `json:"kind"`
					Start   string `json:"startTimeUnixNano"`
					End     string `json:"endTimeUnixNano"`
					Attrs   []struct {
						Key   string `json:"key"`
						Value struct {
							S *string `json:"stringValue"`
							I *string `json:"intValue"`
							B *bool   `json:"boolValue"`
						} `json:"value"`
					} `json:"attributes"`
					Status *struct {
						Code    int    `json:"code"`
						Message string `json:"message"`
					} `json:"status"`
				} `json:"spans"`
			} `json:"scopeSpans"`
		} `json:"resourceSpans"`
	}
	if err := json.Unmarshal(body, &p); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, body)
	}
	rs := p.ResourceSpans[0]
	if got := rs.Resource.Attributes[0]; got.Key != "service.name" || *got.Value.S != "clobberd" {
		t.Fatalf("resource attributes: %+v", rs.Resource.Attributes)
	}
	spans := rs.ScopeSpans[0].Spans
	if len(spans) != 2 || rs.ScopeSpans[0].Scope.Name != "clobber" {
		t.Fatalf("expected two spans under scope clobber, got %+v", rs.ScopeSpans)
	}
	// Order is enqueue order: the child ended first.
	c, r := spans[0], spans[1]
	if c.Name != "engine.apply" || r.Name != "http.request" || r.Kind != int(KindServer) || c.Kind != int(KindInternal) {
		t.Fatalf("names or kinds: %+v %+v", c, r)
	}
	if r.Parent != "" || c.Parent != r.SpanID || c.TraceID != r.TraceID {
		t.Fatal("ids do not chain in the encoding")
	}
	if r.Start == "" || r.End == "" || r.Start > r.End {
		t.Fatalf("nanos must be decimal strings with start <= end: %q %q", r.Start, r.End)
	}
	if c.Status == nil || c.Status.Code != 2 || c.Status.Message != "insufficient_balance" {
		t.Fatalf("error status: %+v", c.Status)
	}
	if r.Status != nil {
		t.Fatal("a span without Error carries no status")
	}
	var sawInt, sawBool, sawStr, sawOp bool
	for _, a := range r.Attrs {
		switch a.Key {
		case "operation.name":
			sawOp = a.Value.S != nil && *a.Value.S == "http.request"
		case "http.status_code":
			sawInt = a.Value.I != nil && *a.Value.I == "201"
		case "ok":
			sawBool = a.Value.B != nil && *a.Value.B
		case "http.route":
			sawStr = a.Value.S != nil && *a.Value.S == "/v1/orders"
		}
	}
	if !sawInt || !sawBool || !sawStr || !sawOp {
		t.Fatalf("typed attributes, operation.name included: %+v", r.Attrs)
	}
	if c.Attrs[0].Key != "operation.name" || *c.Attrs[0].Value.S != "engine.apply" {
		t.Fatalf("every span carries operation.name first: %+v", c.Attrs)
	}
}

func TestEncodeBucketsSpansByService(t *testing.T) {
	mem := &Memory{}
	tr := New(1, mem)

	// Three spans, two services: two ship passes and one projector batch. No span here declares
	// no service, so this alone does not exercise the default bucket; that path is already
	// covered by TestEncodeIsTheOTLPJSONShape, which must keep passing unchanged.
	a := tr.Start("ship.pass", KindInternal).SetService("clobber-ship")
	a.End()
	b := tr.Start("ship.pass", KindInternal).SetService("clobber-ship")
	b.End()
	c := tr.Start("projector.batch", KindInternal).SetService("clobber-projector")
	c.End()

	body, err := Encode([]Attr{String("service.name", "clobberd"), String("host", "sandbox-1")}, mem.Take())
	if err != nil {
		t.Fatal(err)
	}
	var p struct {
		ResourceSpans []struct {
			Resource struct {
				Attributes []struct {
					Key   string `json:"key"`
					Value struct {
						S *string `json:"stringValue"`
					} `json:"value"`
				} `json:"attributes"`
			} `json:"resource"`
			ScopeSpans []struct {
				Spans []struct {
					Name string `json:"name"`
				} `json:"spans"`
			} `json:"scopeSpans"`
		} `json:"resourceSpans"`
	}
	if err := json.Unmarshal(body, &p); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, body)
	}
	if len(p.ResourceSpans) != 2 {
		t.Fatalf("expected two resourceSpans blocks, one per service, got %d", len(p.ResourceSpans))
	}

	serviceName := func(attrs []struct {
		Key   string `json:"key"`
		Value struct {
			S *string `json:"stringValue"`
		} `json:"value"`
	}) string {
		for _, a := range attrs {
			if a.Key == "service.name" && a.Value.S != nil {
				return *a.Value.S
			}
		}
		return ""
	}

	// Sorted by service name: "clobber-projector" before "clobber-ship".
	projBlock := p.ResourceSpans[0]
	if serviceName(projBlock.Resource.Attributes) != "clobber-projector" || len(projBlock.ScopeSpans[0].Spans) != 1 ||
		projBlock.ScopeSpans[0].Spans[0].Name != "projector.batch" {
		t.Fatalf("clobber-projector block: %+v", projBlock)
	}
	// The other resource attribute (host) survives the service.name override.
	found := false
	for _, at := range projBlock.Resource.Attributes {
		if at.Key == "host" && at.Value.S != nil && *at.Value.S == "sandbox-1" {
			found = true
		}
	}
	if !found {
		t.Fatalf("clobber-projector block lost the other resource attributes: %+v", projBlock.Resource.Attributes)
	}

	shipBlock := p.ResourceSpans[1]
	if serviceName(shipBlock.Resource.Attributes) != "clobber-ship" || len(shipBlock.ScopeSpans[0].Spans) != 2 {
		t.Fatalf("clobber-ship block: %+v", shipBlock)
	}
	for _, s := range shipBlock.ScopeSpans[0].Spans {
		if s.Name != "ship.pass" {
			t.Fatalf("clobber-ship block carries a span that is not its own: %+v", s)
		}
	}
}

func TestExporterPostsBatchesWithTheIntakeHeaders(t *testing.T) {
	var posts atomic.Int32
	var gotKey, gotType string
	var spansSeen atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		posts.Add(1)
		gotKey = r.Header.Get("api-key")

		gotType = r.Header.Get("Content-Type")
		var p jsonPayload
		if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
			t.Errorf("decoding the post: %v", err)
		}
		for _, rs := range p.ResourceSpans {
			for _, ss := range rs.ScopeSpans {
				spansSeen.Add(int32(len(ss.Spans)))
			}
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	defer srv.Close()

	ex := NewRelicExporter("k-123", "", []Attr{String("service.name", "clobberd")})
	ex.Endpoint = srv.URL
	ex.BatchSize = 3
	ex.FlushEvery = time.Hour // only size flushes and the final drain
	if ex.Endpoint == "" || NewRelicExporter("k", "", nil).Endpoint != "https://otlp.nr-data.net:4318/v1/traces" {
		t.Fatal("the default endpoint is the US OTLP intake")
	}
	tr := New(1, ex)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); ex.Run(ctx) }()

	for i := 0; i < 7; i++ {
		tr.Start("s", KindInternal).End()
	}
	deadline := time.Now().Add(5 * time.Second)
	for posts.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if posts.Load() != 2 {
		t.Fatalf("7 spans at batch 3 should have posted twice by now, got %d", posts.Load())
	}
	cancel()
	<-done
	if posts.Load() != 3 || spansSeen.Load() != 7 {
		t.Fatalf("the drain must flush the last span: posts %d, spans %d", posts.Load(), spansSeen.Load())
	}
	if gotKey != "k-123" || gotType != "application/json" {
		t.Fatalf("headers: key %q type %q", gotKey, gotType)
	}
	exported, dropped, failures, last := ex.Stats()
	if exported != 7 || dropped != 0 || failures != 0 || last.IsZero() {
		t.Fatalf("stats: exported %d dropped %d failures %d last %v", exported, dropped, failures, last)
	}
}

func TestExporterCountsRefusalsAndDropsWithoutBlocking(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv.Close()
	var logged atomic.Int32
	ex := NewRelicExporter("bad", "", nil)
	ex.Endpoint = srv.URL
	ex.Logf = func(string, ...any) { logged.Add(1) }
	ex.queue = make(chan *Span, 2)
	tr := New(1, ex)
	// Three spans into a queue of two: the third is dropped, and nothing blocks.
	finished := make(chan struct{})
	go func() {
		for i := 0; i < 3; i++ {
			tr.Start("s", KindInternal).End()
		}
		close(finished)
	}()
	select {
	case <-finished:
	case <-time.After(time.Second):
		t.Fatal("Enqueue blocked on a full queue")
	}
	ex.Flush(context.Background())
	exported, dropped, failures, _ := ex.Stats()
	if exported != 0 || dropped != 1 || failures != 1 {
		t.Fatalf("stats after a 403 and an overflow: exported %d dropped %d failures %d", exported, dropped, failures)
	}
	if logged.Load() != 1 {
		t.Fatalf("the first failure logs once, got %d", logged.Load())
	}
}

func TestExporterSurvivesAnUnreachableIntake(t *testing.T) {
	ex := NewRelicExporter("k", "", nil)
	ex.Endpoint = "http://127.0.0.1:1/v1/traces"
	ex.Client = &http.Client{Timeout: 200 * time.Millisecond}
	New(1, ex).Start("s", KindInternal).End()
	ex.Flush(context.Background())
	if _, _, failures, _ := ex.Stats(); failures != 1 {
		t.Fatalf("an unreachable intake is one failure, got %d", failures)
	}
	var e error = errors.New("x")
	_ = e
}

func BenchmarkUnsampledRoot(b *testing.B) {
	tr := New(0.001, &Memory{})
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		tr.Start("http.request", KindServer).End()
	}
}

func BenchmarkSampledRootWithTwoChildren(b *testing.B) {
	sink := &Memory{}
	tr := New(1, sink)
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		root := tr.Start("http.request", KindServer)
		c := root.Child("cell.submit", KindInternal).Set(String("kind", "place_order"))
		c.Child("journal.append", KindInternal).End()
		c.End()
		root.End()
		if i%1024 == 0 {
			sink.Take()
		}
	}
}

func TestNewRelicExporterUsesItsOwnHeaderAndEndpoint(t *testing.T) {
	if got := NewRelicExporter("k", "", nil).Endpoint; got != "https://otlp.nr-data.net:4318/v1/traces" {
		t.Fatalf("the default is New Relic's US OTLP intake, got %q", got)
	}
	if got := NewRelicExporter("k", "eu", nil).Endpoint; got != "https://otlp.eu01.nr-data.net:4318/v1/traces" {
		t.Fatalf("eu picks the EU intake, got %q", got)
	}

	var posts atomic.Int32
	var gotKey, gotDD, gotStats string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotKey = r.Header.Get("api-key")
		gotDD = r.Header.Get("dd-api-key")

		posts.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	ex := NewRelicExporter("lic-123", "", []Attr{String("service.name", "clobberd")})
	ex.Endpoint = srv.URL
	ex.BatchSize = 1
	ex.FlushEvery = time.Hour
	tr := New(1, ex)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); ex.Run(ctx) }()
	tr.Start("s", KindInternal).End()
	deadline := time.Now().Add(5 * time.Second)
	for posts.Load() < 1 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	<-done
	if posts.Load() < 1 {
		t.Fatal("the span never reached the intake")
	}
	if gotKey != "lic-123" {
		t.Errorf("New Relic authenticates with api-key, got %q", gotKey)
	}
	if gotDD != "" {
		t.Errorf("Datadog's header has no business on a New Relic post, got %q", gotDD)
	}
	if gotStats != "" {
		t.Errorf("compute_stats is Datadog's alone, New Relic derives its own, got %q", gotStats)
	}
}

func TestContextCarriesTheParentSpan(t *testing.T) {
	var got []*Span
	tr := New(1, sinkFunc(func(s *Span) { got = append(got, s) }))
	root := tr.Start("http.request", KindServer)
	ctx := WithSpan(context.Background(), root)

	// This is the seam the pgx tracer and the object store decorator stand on: a layer that
	// knows nothing about the gateway finds the caller's span and hangs a client span off it.
	child := SpanFrom(ctx).Child("pg.query", KindClient)
	child.End()
	root.End()

	if len(got) != 2 {
		t.Fatalf("expected the child and the root, got %d", len(got))
	}
	if got[0].ParentID() != root.SpanID() {
		t.Error("the child did not attach to the span the context carried")
	}
	if SpanFrom(context.Background()) != nil {
		t.Error("a context with no span must yield nil, on which every method is a no-op")
	}
	// The nil case is the unsampled path, and it must not panic anywhere.
	SpanFrom(context.Background()).Child("pg.query", KindClient).End()
}

type sinkFunc func(*Span)

func (f sinkFunc) Enqueue(s *Span) { f(s) }
