package otlp

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"
)

// The wire shape, field by field, because the intake answers 200 to a payload it understood and
// 200 to nothing at all is not a thing it does: a wrong shape is a 400, and a wrong TYPE inside a
// right shape is silently the wrong chart. Both halves are asserted here.
func TestEncodeMetrics(t *testing.T) {
	start := time.Unix(1788200000, 0)
	now := time.Unix(1788200060, 500)
	body, err := EncodeMetrics(
		[]Attr{String("service.name", "clobberd"), String("cell", "sandbox-1")},
		RuntimeScope, start, now,
		[]Metric{
			{Name: "process.runtime.go.gc.count", Kind: MetricSum, Value: 12},
			{Name: "process.runtime.go.goroutines", Kind: MetricUpDown, Value: 108},
			{Name: "process.runtime.go.mem.heap_alloc", Unit: "By", Kind: MetricUpDown, Value: 42_000_000},
			{Name: "clobber.example.gauge", Kind: MetricGauge, Value: 7, Attrs: []Attr{String("kind", "demo")}},
		})
	if err != nil {
		t.Fatalf("EncodeMetrics: %v", err)
	}

	var got struct {
		ResourceMetrics []struct {
			Resource struct {
				Attributes []struct {
					Key   string `json:"key"`
					Value struct {
						StringValue string `json:"stringValue"`
					} `json:"value"`
				} `json:"attributes"`
			} `json:"resource"`
			ScopeMetrics []struct {
				Scope   struct{ Name string } `json:"scope"`
				Metrics []struct {
					Name string `json:"name"`
					Unit string `json:"unit"`
					Sum  *struct {
						AggregationTemporality int  `json:"aggregationTemporality"`
						IsMonotonic            bool `json:"isMonotonic"`
						DataPoints             []struct {
							AsInt             string `json:"asInt"`
							TimeUnixNano      string `json:"timeUnixNano"`
							StartTimeUnixNano string `json:"startTimeUnixNano"`
							Attributes        []struct {
								Key string `json:"key"`
							} `json:"attributes"`
						} `json:"dataPoints"`
					} `json:"sum"`
					Gauge *struct {
						DataPoints []struct {
							AsInt             string `json:"asInt"`
							StartTimeUnixNano string `json:"startTimeUnixNano"`
						} `json:"dataPoints"`
					} `json:"gauge"`
				} `json:"metrics"`
			} `json:"scopeMetrics"`
		} `json:"resourceMetrics"`
	}
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatalf("the payload is not the JSON it claims: %v\n%s", err, body)
	}

	if len(got.ResourceMetrics) != 1 || len(got.ResourceMetrics[0].ScopeMetrics) != 1 {
		t.Fatalf("expected one resource and one scope:\n%s", body)
	}
	// The scope is not decoration: a curated page is allowed to filter on otel.library.name, and
	// the runtime family claims the library's own name because it is the library's own data.
	if got.ResourceMetrics[0].ScopeMetrics[0].Scope.Name != RuntimeScope {
		t.Fatalf("scope is %q", got.ResourceMetrics[0].ScopeMetrics[0].Scope.Name)
	}
	res := got.ResourceMetrics[0].Resource.Attributes
	if len(res) != 2 || res[0].Key != "service.name" || res[0].Value.StringValue != "clobberd" {
		t.Fatalf("the resource is not the one that was passed in: %+v", res)
	}
	metrics := got.ResourceMetrics[0].ScopeMetrics[0].Metrics
	if len(metrics) != 4 {
		t.Fatalf("expected 4 metrics, got %d", len(metrics))
	}

	// A monotonic counter, cumulative, carrying the start of the accumulation.
	gc := metrics[0]
	if gc.Sum == nil || !gc.Sum.IsMonotonic || gc.Sum.AggregationTemporality != 2 {
		t.Fatalf("gc.count is not a cumulative monotonic sum: %+v", gc.Sum)
	}
	if gc.Sum.DataPoints[0].AsInt != "12" {
		t.Fatalf("gc.count value: %q", gc.Sum.DataPoints[0].AsInt)
	}
	if want := strconv.FormatInt(start.UnixNano(), 10); gc.Sum.DataPoints[0].StartTimeUnixNano != want {
		t.Fatalf("gc.count start: %q, want %q", gc.Sum.DataPoints[0].StartTimeUnixNano, want)
	}
	if want := strconv.FormatInt(now.UnixNano(), 10); gc.Sum.DataPoints[0].TimeUnixNano != want {
		t.Fatalf("gc.count time: %q, want %q", gc.Sum.DataPoints[0].TimeUnixNano, want)
	}

	// A gauge that can fall is a non-monotonic sum, not a counter: the difference is the whole
	// reason MetricUpDown exists, since goroutines charted as a counter only ever go up.
	if g := metrics[1]; g.Sum == nil || g.Sum.IsMonotonic {
		t.Fatalf("goroutines must be a non-monotonic sum: %+v", g.Sum)
	}
	if h := metrics[2]; h.Unit != "By" {
		t.Fatalf("heap_alloc lost its unit: %q", h.Unit)
	}

	// A true gauge has no start time and carries its own attributes.
	ex := metrics[3]
	if ex.Gauge == nil || ex.Sum != nil {
		t.Fatalf("the gauge encoded as %+v", ex)
	}
	if ex.Gauge.DataPoints[0].StartTimeUnixNano != "" {
		t.Fatalf("a gauge carried a start time: %+v", ex.Gauge.DataPoints[0])
	}
}

func TestPostMetrics(t *testing.T) {
	var gotPath, gotKey, gotType string
	var gotBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotKey, gotType = r.URL.Path, r.Header.Get("api-key"), r.Header.Get("Content-Type")
		gotBody, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	e := NewRelicExporter("lic_key", "", []Attr{String("service.name", "clobberd")})
	e.MetricsEndpoint = srv.URL + "/v1/metrics"
	now := time.Now()
	if err := e.PostMetrics(context.Background(), RuntimeScope, now.Add(-time.Minute), now,
		GoRuntime(now.Add(-time.Minute), now)); err != nil {
		t.Fatalf("PostMetrics: %v", err)
	}
	if gotPath != "/v1/metrics" || gotKey != "lic_key" || gotType != "application/json" {
		t.Fatalf("request was %s, key %q, type %q", gotPath, gotKey, gotType)
	}
	if len(gotBody) == 0 {
		t.Fatal("the intake got an empty body")
	}

	// Nothing to send is not a request.
	e.MetricsEndpoint = "http://127.0.0.1:1/should-not-be-called"
	if err := e.PostMetrics(context.Background(), "", now, now, nil); err != nil {
		t.Fatalf("an empty batch must be a no-op, got %v", err)
	}

	// A refusal is returned rather than swallowed: the caller counts it and the count is a gauge.
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	defer bad.Close()
	e.MetricsEndpoint = bad.URL
	if err := e.PostMetrics(context.Background(), "", now, now, GoRuntime(now, now)); err == nil {
		t.Fatal("a 403 must be an error")
	}
}

// Two conventions, both asserted. The modern go.* set is what the service should be judged on and
// what our own queries use; the deprecated process.runtime.go.* set is a contract with a page we do
// not own, so a rename there is the page going blank with nothing else to notice it. This test is
// that noticing, on both halves.
func TestGoRuntimeNamesAndKinds(t *testing.T) {
	start := time.Now().Add(-90 * time.Second)
	got := GoRuntime(start, time.Now())

	want := map[string]MetricKind{
		// Modern: the current OpenTelemetry semantic convention, read from runtime/metrics.
		"go.memory.used":        MetricUpDown,
		"go.memory.allocated":   MetricSum,
		"go.memory.allocations": MetricSum,
		"go.memory.gc.goal":     MetricUpDown,
		"go.goroutine.count":    MetricUpDown,
		"go.processor.limit":    MetricUpDown,
		"go.config.gogc":        MetricUpDown,
		// go.memory.limit is absent on purpose when GOMEMLIMIT is unset, which it is in a test
		// binary: the convention publishes it only when a limit exists. The sandbox sets one.

		"runtime.uptime":                       MetricSum,
		"process.runtime.go.goroutines":        MetricUpDown,
		"process.runtime.go.cgo.calls":         MetricUpDown,
		"process.runtime.go.mem.heap_alloc":    MetricUpDown,
		"process.runtime.go.mem.heap_idle":     MetricUpDown,
		"process.runtime.go.mem.heap_inuse":    MetricUpDown,
		"process.runtime.go.mem.heap_objects":  MetricUpDown,
		"process.runtime.go.mem.heap_released": MetricUpDown,
		"process.runtime.go.mem.heap_sys":      MetricUpDown,
		"process.runtime.go.mem.live_objects":  MetricUpDown,
		"process.runtime.go.mem.lookups":       MetricSum,
		"process.runtime.go.gc.count":          MetricSum,
		"process.runtime.go.gc.pause_total_ns": MetricSum,
	}
	seen := map[string]bool{}
	for _, m := range got {
		if m.Name == "go.memory.limit" {
			// Only present when GOMEMLIMIT is set, which the sandbox does and a test binary
			// does not. Its kind is checked when it shows up.
			if m.Kind != MetricUpDown {
				t.Errorf("go.memory.limit is kind %d", m.Kind)
			}
			continue
		}
		kind, ok := want[m.Name]
		if !ok {
			t.Errorf("unexpected metric %q: both conventions are fixed lists, so an extra name is dead weight", m.Name)
			continue
		}
		if m.Kind != kind {
			t.Errorf("%s is kind %d, the library makes it %d", m.Name, m.Kind, kind)
		}
		seen[m.Name] = true
	}
	for name := range want {
		if !seen[name] {
			t.Errorf("missing %q", name)
		}
	}

	byName := map[string]Metric{}
	for _, m := range got {
		byName[m.Name] = m
	}
	// The two conventions describe one process, so they have to agree about it, and the honest
	// version of "agree" is not "are equal". They come from two sources read at two different
	// moments: process.runtime.go.goroutines is runtime.NumGoroutine() (runtime.go:155), and
	// go.goroutine.count is /sched/goroutines:goroutines out of runtime/metrics (runtime.go:128).
	// Any goroutine that starts or finishes between the two reads moves one and not the other, and
	// a test binary is full of them: the httptest servers and the exporter's own goroutines live
	// in this package. Exact equality passed on a laptop, where the two reads land in the same
	// instant, and failed about half the time on a shared runner. See CLO-81.
	//
	// So the assertion is what is actually true of a live process: both conventions are populated,
	// and they are within a handful of goroutines of each other. Reading one source twice would
	// make it pass and would delete the test's reason to exist, which is that BOTH conventions are
	// wired and plausible.
	const goroutineSlack = 8
	legacy, modern := byName["process.runtime.go.goroutines"], byName["go.goroutine.count"]
	switch {
	case legacy.Value < 1 || modern.Value < 1:
		t.Errorf("a live process has goroutines, the two conventions read %d and %d",
			legacy.Value, modern.Value)
	case legacy.Value-modern.Value > goroutineSlack || modern.Value-legacy.Value > goroutineSlack:
		t.Errorf("the two conventions disagree on goroutines by more than %d: %d vs %d",
			goroutineSlack, legacy.Value, modern.Value)
	}
	if m := byName["go.memory.used"]; m.Value <= 0 || m.Unit != "By" {
		t.Errorf("go.memory.used reads %d %q", m.Value, m.Unit)
	}
	if m := byName["go.processor.limit"]; m.Value < 1 {
		t.Errorf("go.processor.limit reads %d", m.Value)
	}
	if u := byName["runtime.uptime"]; u.Value < 89_000 || u.Value > 95_000 {
		t.Errorf("uptime of a process started 90s ago reads %d ms", u.Value)
	}
	if g := byName["process.runtime.go.goroutines"]; g.Value < 1 {
		t.Errorf("goroutines reads %d in a running test binary", g.Value)
	}
	if h := byName["process.runtime.go.mem.heap_alloc"]; h.Value <= 0 || h.Unit != "By" {
		t.Errorf("heap_alloc reads %d %q", h.Value, h.Unit)
	}
	// Uptime cannot be negative even when a clock or a caller hands it a future start.
	future := GoRuntime(time.Now().Add(time.Hour), time.Now())
	for _, m := range future {
		if m.Name == "runtime.uptime" && m.Value != 0 {
			t.Errorf("a start in the future produced uptime %d", m.Value)
		}
	}
}

// The hourly loops do not draw. At the sandbox's 0.05 an hourly pass would produce a span every
// twenty hours, which reads exactly like a loop that has stopped, and a service whose evidence
// arrives once a day cannot carry an alert.
func TestStartAlwaysIgnoresTheSampleRate(t *testing.T) {
	mem := &Memory{}
	// The smallest rate New Relic's own sampling ever gets to, and small enough that a hundred
	// draws hitting is a lottery win rather than a flake.
	tr := New(0.000001, mem)
	for i := 0; i < 100; i++ {
		tr.StartAlways("snapshot.write", KindInternal).SetService("clobber-snapshot").End()
	}
	if got := len(mem.Take()); got != 100 {
		t.Fatalf("StartAlways produced %d spans out of 100 at sample 0.000001", got)
	}
	for i := 0; i < 100; i++ {
		tr.Start("http.request", KindServer).End()
	}
	if got := len(mem.Take()); got > 5 {
		t.Fatalf("Start ignored the sample rate: %d of 100 sampled at 0.000001", got)
	}
	// A nil tracer stays a working no-op on both paths.
	var off *Tracer
	off.StartAlways("snapshot.write", KindInternal).SetService("x").End()
}

// A latency is the one thing the vendor's APM experience will not accept as a sum and a count:
// its charts are percentiles, and a percentile cannot be recovered from an average. So the wire
// shape of a histogram is asserted the same way the sums are.
func TestEncodeHistogram(t *testing.T) {
	start, now := time.Unix(1788200000, 0), time.Unix(1788200060, 0)
	body, err := EncodeMetrics(nil, "", start, now, []Metric{{
		Name: "http.server.request.duration", Unit: "s", Kind: MetricHistogram,
		Attrs: []Attr{String("http.route", "/v1/orders"), Int("http.response.status_code", 200)},
		Hist: &Histogram{
			Count: 7, Sum: 0.42,
			Bounds:  []float64{0.005, 0.01},
			Buckets: []uint64{5, 1, 1},
		},
	}, {
		// A histogram with no distribution behind it is dropped rather than sent as an empty one.
		Name: "broken", Kind: MetricHistogram,
	}})
	if err != nil {
		t.Fatalf("EncodeMetrics: %v", err)
	}
	var got struct {
		ResourceMetrics []struct {
			ScopeMetrics []struct {
				Scope   struct{ Name string } `json:"scope"`
				Metrics []struct {
					Name      string `json:"name"`
					Unit      string `json:"unit"`
					Histogram *struct {
						AggregationTemporality int `json:"aggregationTemporality"`
						DataPoints             []struct {
							Count          string    `json:"count"`
							Sum            float64   `json:"sum"`
							BucketCounts   []string  `json:"bucketCounts"`
							ExplicitBounds []float64 `json:"explicitBounds"`
							Attributes     []struct {
								Key string `json:"key"`
							} `json:"attributes"`
						} `json:"dataPoints"`
					} `json:"histogram"`
				} `json:"metrics"`
			} `json:"scopeMetrics"`
		} `json:"resourceMetrics"`
	}
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, body)
	}
	ms := got.ResourceMetrics[0].ScopeMetrics[0].Metrics
	if len(ms) != 1 {
		t.Fatalf("the histogram with no distribution was not dropped: %d metrics", len(ms))
	}
	if got.ResourceMetrics[0].ScopeMetrics[0].Scope.Name != "clobber" {
		t.Fatalf("an empty scope should default to the package's own: %q",
			got.ResourceMetrics[0].ScopeMetrics[0].Scope.Name)
	}
	h := ms[0].Histogram
	if h == nil || h.AggregationTemporality != 2 {
		t.Fatalf("histogram temporality: %+v", h)
	}
	p := h.DataPoints[0]
	if p.Count != "7" || p.Sum != 0.42 {
		t.Fatalf("count/sum: %q %v", p.Count, p.Sum)
	}
	// The counts are strings and the bounds are numbers, which is the OTLP JSON mapping and the
	// one thing about this payload nobody would guess.
	if len(p.BucketCounts) != 3 || p.BucketCounts[0] != "5" {
		t.Fatalf("bucketCounts: %v", p.BucketCounts)
	}
	if len(p.ExplicitBounds) != 2 || p.ExplicitBounds[0] != 0.005 {
		t.Fatalf("explicitBounds: %v", p.ExplicitBounds)
	}
	if len(p.Attributes) != 2 {
		t.Fatalf("attributes: %v", p.Attributes)
	}
}
