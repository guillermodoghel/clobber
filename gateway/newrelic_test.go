package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/clobberhq/clobber/engine"
)

// nrCapture is a fake Metric API: it records every payload and both key headers, so a test can
// prove that Datadog's header does not ride along.
type nrCapture struct {
	mu       sync.Mutex
	payloads [][]nrPayload
	keys     []string
	ddKeys   []string
}

func (c *nrCapture) handler(w http.ResponseWriter, r *http.Request) {
	var payload []nrPayload
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	c.mu.Lock()
	c.payloads = append(c.payloads, payload)
	c.keys = append(c.keys, r.Header.Get("Api-Key"))
	c.ddKeys = append(c.ddKeys, r.Header.Get("DD-API-KEY"))
	c.mu.Unlock()
	w.WriteHeader(http.StatusAccepted)
}

func (c *nrCapture) lastBlock(t *testing.T) nrPayload {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.payloads) == 0 {
		t.Fatal("nothing was posted")
	}
	last := c.payloads[len(c.payloads)-1]
	if len(last) != 1 {
		t.Fatalf("one block per push, got %d", len(last))
	}
	return last[0]
}

func findNR(ms []nrMetric, name string) *nrMetric {
	for i := range ms {
		if ms[i].Name == name {
			return &ms[i]
		}
	}
	return nil
}

func TestNewRelicPicksItsIntakeAndTheSlowerCadence(t *testing.T) {
	if d := NewNewRelic(newMetrics(), "lic", "", nil); d.Endpoint != "https://metric-api.newrelic.com/metric/v1" {
		t.Fatalf("the default is the US Metric API, got %q", d.Endpoint)
	}
	if d := NewNewRelic(newMetrics(), "lic", "eu", nil); d.Endpoint != "https://metric-api.eu.newrelic.com/metric/v1" {
		t.Fatalf("eu picks the EU intake, got %q", d.Endpoint)
	}
	// The cadence is the whole reason twenty cells fit in the free tier; a change here is a
	// change to the ingest budget, not a preference.
	if d := NewNewRelic(newMetrics(), "lic", "", nil); d.Interval != 60*time.Second {
		t.Fatalf("the New Relic cadence is 60s, got %v", d.Interval)
	}
}

func TestNewRelicShipsCountsWithTheirIntervalAndSharesTagsOnce(t *testing.T) {
	m := newMetrics()
	seq := 100.0
	m.AddGauge("clobber_journal_seq", "test", func() []Sample { return []Sample{{Value: seq}} })
	tenant := engine.TenantID("ten_a")
	m.observeAck(tenant, engine.CmdPlaceOrder, 3*time.Millisecond, nil, nil)

	cap := &nrCapture{}
	srv := httptest.NewServer(http.HandlerFunc(cap.handler))
	t.Cleanup(srv.Close)
	d := NewNewRelic(m, "lic-under-test", "", []string{"cell:test", "env:sandbox"})
	d.Endpoint = srv.URL
	now := time.Unix(1_700_000_000, 0)
	d.Now = func() time.Time { return now }

	d.Push(context.Background()) // gauges only: a lifetime total has nothing to diff against
	m.observeAck(tenant, engine.CmdPlaceOrder, 5*time.Millisecond, nil, nil)
	now = now.Add(60 * time.Second)
	d.Push(context.Background())

	if cap.keys[0] != "lic-under-test" {
		t.Fatalf("New Relic authenticates with Api-Key, got %q", cap.keys[0])
	}
	if cap.ddKeys[0] != "" {
		t.Errorf("Datadog's header has no business on a New Relic post, got %q", cap.ddKeys[0])
	}

	block := cap.lastBlock(t)
	if block.Common.Attributes["cell"] != "test" || block.Common.Attributes["env"] != "sandbox" {
		t.Fatalf("the cell's own tags belong in the common block: %+v", block.Common.Attributes)
	}

	g := findNR(block.Metrics, "clobber.journal_seq")
	if g == nil || g.Type != "gauge" || g.Value != 100 {
		t.Fatalf("journal_seq should be a gauge reading 100: %+v", g)
	}
	if g.IntervalMs != 0 {
		t.Errorf("a gauge covers no interval, got %d", g.IntervalMs)
	}
	if _, dup := g.Attributes["cell"]; dup {
		t.Error("the shared cell tag was repeated on a metric, which is the payload cost this avoids")
	}

	var count *nrMetric
	for i := range block.Metrics {
		if block.Metrics[i].Type == "count" {
			count = &block.Metrics[i]
			break
		}
	}
	if count == nil {
		t.Fatal("the second push shipped no count, so the deltas never made it across")
	}
	if count.IntervalMs != 60_000 {
		t.Errorf("a count must carry the interval it covers in ms, got %d", count.IntervalMs)
	}
	if count.Attributes["tenant"] != string(tenant) {
		t.Errorf("a per sample label stays on the metric, got %+v", count.Attributes)
	}
}

func TestThePushRegistersItsOwnStatusGauges(t *testing.T) {
	m := newMetrics()
	NewNewRelic(m, "lic", "", []string{"cell:test"})
	for _, name := range []string{"clobber_newrelic_last_push_unix", "clobber_newrelic_push_failures"} {
		if got := gaugeValue(m, name); got < 0 {
			t.Errorf("%s is missing, so an operator cannot tell shipping from failing", name)
		}
	}
}
