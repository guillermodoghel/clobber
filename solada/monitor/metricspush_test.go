package monitor

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/clobberhq/clobber/solada"
	"github.com/clobberhq/clobber/solada/swap"
)

// ddCapture is a fake intake: it records every payload and answers what it is
// told to, the same shape gateway/metricspush_test.go uses for the cell.
type ddCapture struct {
	mu       sync.Mutex
	status   int
	payloads [][]metricSeries
	keys     []string
}

func (c *ddCapture) handler(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	var blocks []nrPayload
	if err := json.Unmarshal(body, &blocks); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	// Se traduce de vuelta a la forma interna para que las aserciones lean el cable real
	// sin repetir la forma del payload en cada test.
	var series []metricSeries
	for _, b := range blocks {
		for _, m := range b.Metrics {
			ms := metricSeries{Metric: m.Name, Type: typeGauge,
				Points: []metricPoint{{m.Timestamp, m.Value}}}
			if m.Type == "count" {
				ms.Type = typeCount
				ms.Interval = m.IntervalMs / 1000
			}
			for k, v := range b.Common.Attributes {
				ms.Tags = append(ms.Tags, k+":"+v)
			}
			for k, v := range m.Attributes {
				ms.Tags = append(ms.Tags, k+":"+v)
			}
			sort.Strings(ms.Tags)
			series = append(series, ms)
		}
	}
	c.mu.Lock()
	c.payloads = append(c.payloads, series)
	c.keys = append(c.keys, r.Header.Get("Api-Key"))
	status := c.status
	c.mu.Unlock()
	if status == 0 {
		status = http.StatusAccepted
	}
	w.WriteHeader(status)
}

func (c *ddCapture) last() []metricSeries {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.payloads) == 0 {
		return nil
	}
	return c.payloads[len(c.payloads)-1]
}

func (c *ddCapture) pushes() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.payloads)
}

// findDD returns the series with that metric and exactly those tags, or nil.
func findDD(series []metricSeries, metric string, tags ...string) *metricSeries {
	for i := range series {
		s := series[i]
		if s.Metric != metric || len(s.Tags) != len(tags) {
			continue
		}
		match := true
		for j := range tags {
			if s.Tags[j] != tags[j] {
				match = false
			}
		}
		if match {
			return &series[i]
		}
	}
	return nil
}

// newTestPush wires an exporter against the capture with a clock the test
// advances.
func newTestPush(t *testing.T, m *Monitor, cap *ddCapture) (*MetricsPush, func(time.Duration)) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(cap.handler))
	t.Cleanup(srv.Close)
	d := NewNewRelic(m, "key-under-test", "", []string{"env:sandbox"})
	if d == nil {
		t.Fatal("NewNewRelic returned nil with a key")
	}
	d.Endpoint = srv.URL
	d.Interval = 15 * time.Second // la cadencia real es 60s; el test la acorta + "/api/v2/series"
	now := testNow
	d.Now = func() time.Time { return now }
	return d, func(step time.Duration) { now = now.Add(step) }
}

func TestPushShipsGaugesAsGaugesAndCountersAsDeltas(t *testing.T) {
	m, _ := corridorFixture(t)
	cap := &ddCapture{}
	d, advance := newTestPush(t, m, cap)

	// First push: gauges only. A lifetime total has no previous reading to diff
	// against, and shipping it as a count would draw a spike the size of the
	// corridor's history.
	d.Push(context.Background())
	first := cap.last()
	if first == nil {
		t.Fatal("the first push sent nothing")
	}
	if cap.keys[0] != "key-under-test" {
		t.Fatalf("DD-API-KEY = %q", cap.keys[0])
	}
	for _, s := range first {
		if s.Type == typeCount {
			t.Fatalf("the first push shipped a count: %+v", s)
		}
		if !strings.HasPrefix(s.Metric, "solada.") {
			t.Fatalf("a series outside the solada namespace: %s", s.Metric)
		}
	}
	// The exporter's own tags ride alongside the reading's, sorted.
	vault := findDD(first, "solada.vault_onchain", "chain:solana", "corridor:SOL-ADA", "currency:SOL", "env:sandbox")
	if vault == nil || vault.Type != typeGauge || vault.Points[0].Value != 0.09 {
		t.Fatalf("vault gauge wrong: %+v", vault)
	}
	if vault.Points[0].Timestamp != testNow.Unix() {
		t.Fatalf("timestamp = %d", vault.Points[0].Timestamp)
	}
	if margin := findDD(first, "solada.por_margin", "corridor:SOL-ADA", "currency:SOL", "env:sandbox"); margin == nil || margin.Points[0].Value != -0.06 {
		t.Fatalf("margin wrong: %+v", margin)
	}
	if age := findDD(first, "solada.watcher_last_success_age_seconds", "chain:cardano", "corridor:SOL-ADA", "env:sandbox"); age == nil {
		t.Fatalf("watcher age wrong: %+v", age)
	}

	// Three swaps created and one payout later, the deltas are what ships.
	m.SwapCreated()
	m.SwapCreated()
	m.SwapCreated()
	m.PayoutSent(solada.ChainCardano)
	advance(15 * time.Second)
	d.Push(context.Background())
	second := cap.last()

	created := findDD(second, "solada.swaps_created.count", "corridor:SOL-ADA", "env:sandbox")
	if created == nil || created.Type != typeCount || created.Interval != 15 || created.Points[0].Value != 3 {
		t.Fatalf("swaps_created delta wrong: %+v", created)
	}
	if created.Points[0].Timestamp != testNow.Add(15*time.Second).Unix() {
		t.Fatalf("timestamp = %d", created.Points[0].Timestamp)
	}
	if payouts := findDD(second, "solada.payouts.count", "chain:cardano", "corridor:SOL-ADA", "env:sandbox"); payouts == nil || payouts.Points[0].Value != 1 {
		t.Fatalf("cardano payouts delta wrong: %+v", payouts)
	}
	// A quiet series still ships its zero, so the graph stays continuous.
	if idle := findDD(second, "solada.payouts.count", "chain:solana", "corridor:SOL-ADA", "env:sandbox"); idle == nil || idle.Points[0].Value != 0 {
		t.Fatalf("an idle counter must still ship a zero delta: %+v", idle)
	}

	// Nothing happens in the third interval: every delta is zero again, and the
	// gauges repeat the collection between collections.
	advance(15 * time.Second)
	d.Push(context.Background())
	third := cap.last()
	if created := findDD(third, "solada.swaps_created.count", "corridor:SOL-ADA", "env:sandbox"); created == nil || created.Points[0].Value != 0 {
		t.Fatalf("a delta must not repeat itself: %+v", created)
	}
	if vault := findDD(third, "solada.vault_onchain", "chain:solana", "corridor:SOL-ADA", "currency:SOL", "env:sandbox"); vault == nil || vault.Points[0].Value != 0.09 {
		t.Fatalf("a gauge between collections repeats the last reading: %+v", vault)
	}
}

func TestPushPushesEveryIntervalAndCollectsLessOften(t *testing.T) {
	api, client := newFakeClobber(t)
	api.account("solada-mm", "acct_mm")
	now := testNow
	m, err := New(Config{
		Corridor:     "SOL-ADA",
		Currencies:   []Currency{{Code: "SOL", Chain: solada.ChainSolana, Scale: 3}},
		MMRefs:       []string{"solada-mm"},
		Ledger:       client,
		CollectEvery: 60 * time.Second,
		Now:          func() time.Time { return now },
		Log:          quiet(),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	cap := &ddCapture{}
	srv := httptest.NewServer(http.HandlerFunc(cap.handler))
	t.Cleanup(srv.Close)
	d := NewNewRelic(m, "key", "", nil)
	d.Endpoint = srv.URL
	d.Interval = 15 * time.Second // la cadencia real es 60s; el test la acorta
	d.Now = func() time.Time { return now }

	// Four pushes across one collection window, then one past it.
	for i := 0; i < 4; i++ {
		d.Push(context.Background())
		now = now.Add(15 * time.Second)
	}
	if got := api.count("/v1/accounts/acct_mm/balances"); got != 1 {
		t.Fatalf("four pushes inside one window read the ledger %d times, want 1", got)
	}
	d.Push(context.Background())
	if got := api.count("/v1/accounts/acct_mm/balances"); got != 2 {
		t.Fatalf("past the window the ledger was read %d times, want 2", got)
	}
	if cap.pushes() != 5 {
		t.Fatalf("pushes = %d, want 5", cap.pushes())
	}
}

func TestPushCountsFailuresRecoversAndSaysSoOnMetrics(t *testing.T) {
	m, _ := corridorFixture(t)
	cap := &ddCapture{status: http.StatusForbidden}
	d, advance := newTestPush(t, m, cap)
	var logged []string
	d.Logf = func(format string, args ...any) { logged = append(logged, format) }

	for i := 0; i < 3; i++ {
		d.Push(context.Background())
		advance(15 * time.Second)
	}
	body := render(t, m)
	if !strings.Contains(body, "solada_newrelic_push_failures 3") {
		t.Fatalf("failures not reported:\n%s", body)
	}
	if !strings.Contains(body, "solada_newrelic_last_push_unix 0") {
		t.Fatalf("a run of failures must leave the last push at zero:\n%s", body)
	}
	if len(logged) != 1 {
		t.Fatalf("expected one log line for three consecutive failures, got %d: %v", len(logged), logged)
	}

	cap.mu.Lock()
	cap.status = http.StatusAccepted
	cap.mu.Unlock()
	d.Push(context.Background())
	body = render(t, m)
	if strings.Contains(body, "solada_newrelic_last_push_unix 0") {
		t.Fatalf("recovery did not stamp the last push:\n%s", body)
	}
	if !strings.Contains(body, "solada_newrelic_push_failures 3") {
		t.Fatalf("failures moved on a success:\n%s", body)
	}
	if len(logged) != 2 || !strings.Contains(logged[1], "recovered") {
		t.Fatalf("expected a recovery line, got %v", logged)
	}
}

func TestWithoutAnAPIKeyNothingRunsAndNothingIsAsked(t *testing.T) {
	m, api := corridorFixture(t)
	// The fixture's own httptest servers are up and idle; from here on, a
	// monitor with no Datadog key must add nothing that runs.
	before := runtime.NumGoroutine()
	if d := NewNewRelic(m, "", "eu", []string{"env:sandbox"}); d != nil {
		t.Fatal("an empty key must mean no exporter at all")
	}
	_ = mustMonitor(t)
	if got := runtime.NumGoroutine(); got > before {
		t.Fatalf("goroutines went from %d to %d without an exporter", before, got)
	}
	if got := api.count("/v1/accounts/acct_mm/balances"); got != 0 {
		t.Fatalf("a monitor nobody asked made %d requests", got)
	}
	// A nil exporter is still safe to drive, so the caller needs no branch.
	var nilExporter *MetricsPush
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	nilExporter.Run(ctx)

	// The free path still carries every number.
	if !strings.Contains(render(t, m), "solada_por_margin") {
		t.Fatal("/metrics lost the margin without Datadog")
	}
}

func TestPushRunStopsWithContext(t *testing.T) {
	m, _ := corridorFixture(t)
	cap := &ddCapture{}
	d, _ := newTestPush(t, m, cap)
	d.Interval = 5 * time.Millisecond
	d.Now = time.Now
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { d.Run(ctx); close(done) }()
	time.Sleep(30 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not return after cancel")
	}
	if cap.pushes() < 2 {
		t.Fatalf("Run pushed %d times on a 5ms cadence over 30ms", cap.pushes())
	}
}

func TestTheExporterStatusNeverReachesDatadog(t *testing.T) {
	m, _ := corridorFixture(t)
	cap := &ddCapture{}
	d, _ := newTestPush(t, m, cap)
	d.Push(context.Background())
	for _, s := range cap.last() {
		if strings.HasPrefix(s.Metric, "solada.datadog_") {
			t.Fatalf("the exporter's own status leaked into the payload: %s", s.Metric)
		}
	}
}

func TestASwapMachineHookCountsWhatItSays(t *testing.T) {
	// The Events surface is what the orchestrator calls; a monitor must satisfy
	// it, and the states that are not an ending must count nothing.
	var events swap.Events = mustMonitor(t)
	events.SwapEntered(swap.StateCredited)
	events.SwapEntered(swap.StateDone)
	m := events.(*Monitor)
	all := m.readings(context.Background())
	if got := value(t, all, MetricSwapsDone, "corridor:SOL-ADA"); got != 1 {
		t.Fatalf("done = %v, want 1", got)
	}
	if got := value(t, all, MetricSwapsFailed, "corridor:SOL-ADA"); got != 0 {
		t.Fatalf("failed = %v, want 0", got)
	}
}

func mustMonitor(t *testing.T) *Monitor {
	t.Helper()
	m, err := New(Config{Corridor: "SOL-ADA", Now: func() time.Time { return testNow }, Log: quiet()})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return m
}

func render(t *testing.T, m *Monitor) string {
	t.Helper()
	rec := httptest.NewRecorder()
	m.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	return rec.Body.String()
}
