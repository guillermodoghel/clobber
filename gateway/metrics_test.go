package gateway

import (
	"fmt"
	"testing"
	"time"

	"github.com/clobberhq/clobber/internal/otlp"
)

// The convention is a contract with a UI we do not own: the metric name, the unit, and the two
// attributes it matches on. Get any of them wrong and the service page says "required metrics are
// missing" while every number behind it is fine, which is the failure this test exists to stop.
func TestHTTPServerDurationsSpeakTheConvention(t *testing.T) {
	m := newMetrics()
	m.observeHTTPDuration("GET", "/v1/markets", 200, 3*time.Millisecond)  // first bucket
	m.observeHTTPDuration("GET", "/v1/markets", 200, 30*time.Millisecond) // 0.025 < d <= 0.05
	m.observeHTTPDuration("POST", "/v1/orders", 500, 2*time.Second)
	m.observeHTTPDuration("POST", "/v1/orders", 429, 1*time.Millisecond)

	byKey := map[string]otlp.Metric{}
	for _, got := range m.HTTPServerDurations() {
		if got.Name != "http.server.request.duration" || got.Unit != "s" {
			t.Fatalf("name/unit: %q %q", got.Name, got.Unit)
		}
		attrs := map[string]string{}
		for _, a := range got.Attrs {
			attrs[a.Key] = a.Str
			if a.Key == "http.response.status_code" {
				attrs[a.Key] = fmt.Sprint(a.Int)
			}
		}
		for _, required := range []string{"http.request.method", "http.route", "http.response.status_code"} {
			if attrs[required] == "" {
				t.Fatalf("%q is missing from %+v", required, attrs)
			}
		}
		byKey[attrs["http.request.method"]+" "+attrs["http.route"]+" "+attrs["http.response.status_code"]] = got
	}

	ok := byKey["GET /v1/markets 200"]
	if ok.Hist == nil || ok.Hist.Count != 2 {
		t.Fatalf("two requests on one route are one point of two: %+v", ok.Hist)
	}
	if ok.Hist.Buckets[0] != 1 {
		t.Errorf("3ms belongs in the first bucket: %v", ok.Hist.Buckets)
	}
	// Bounds are 0.005, 0.01, 0.025, 0.05: bucket 3 is the half open (0.025, 0.05] that 30ms
	// falls in. Off by one here would be a percentile chart that is wrong and looks right.
	if ok.Hist.Buckets[3] != 1 {
		t.Errorf("30ms landed in the wrong bucket: %v", ok.Hist.Buckets)
	}
	if len(ok.Hist.Buckets) != len(ok.Hist.Bounds)+1 {
		t.Errorf("buckets must be bounds+1: %d vs %d", len(ok.Hist.Buckets), len(ok.Hist.Bounds))
	}

	// error.type is what the vendor builds its error rate on, and it belongs on a failure of
	// OURS. A refusal the contract defines is the API working, not a service error.
	hasError := func(m otlp.Metric) bool {
		for _, a := range m.Attrs {
			if a.Key == "error.type" {
				return true
			}
		}
		return false
	}
	if !hasError(byKey["POST /v1/orders 500"]) {
		t.Error("a 500 must carry error.type")
	}
	if hasError(byKey["POST /v1/orders 429"]) {
		t.Error("a 429 is a documented refusal, not an error of the service")
	}
}

// The cardinality guard: routes and methods are closed sets, status codes are not, and an
// unbounded map behind a metric is how a cell starts paying for its own instrumentation.
func TestHTTPServerDurationsAreBounded(t *testing.T) {
	m := newMetrics()
	for i := 0; i < httpDurMaxKeys+50; i++ {
		m.observeHTTPDuration("GET", "/v1/markets", 200+i, time.Millisecond)
	}
	if got := len(m.HTTPServerDurations()); got != httpDurMaxKeys {
		t.Fatalf("the map grew to %d, the cap is %d", got, httpDurMaxKeys)
	}
}
