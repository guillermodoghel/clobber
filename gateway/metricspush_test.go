package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/errors"
	"github.com/clobberhq/clobber/internal/clog"
)

// ddCapture is a fake intake: it records every payload and answers what it is told to.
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
			s := metricSeries{Metric: m.Name, Type: typeGauge,
				Points: []metricPoint{{m.Timestamp, m.Value}}}
			if m.Type == "count" {
				s.Type = typeCount
				s.Interval = m.IntervalMs / 1000
			}
			for k, v := range b.Common.Attributes {
				s.Tags = append(s.Tags, k+":"+v)
			}
			for k, v := range m.Attributes {
				s.Tags = append(s.Tags, k+":"+v)
			}
			sort.Strings(s.Tags)
			series = append(series, s)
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

// find returns the series with that metric and exactly those tags, or nil.
func find(series []metricSeries, metric string, tags ...string) *metricSeries {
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

// newTestPush wires an exporter against the capture with a fixed clock the test advances.
func newTestPush(t *testing.T, m *Metrics, cap *ddCapture) (*MetricsPush, func(time.Duration)) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(cap.handler))
	t.Cleanup(srv.Close)
	d := NewNewRelic(m, "key-under-test", "", []string{"cell:test"})
	d.Endpoint = srv.URL + "/metric/v1"
	d.Interval = 15 * time.Second // la cadencia de New Relic es 60s; el test la acorta
	now := time.Unix(1_700_000_000, 0)
	d.Now = func() time.Time { return now }
	return d, func(step time.Duration) { now = now.Add(step) }
}

func gaugeValue(m *Metrics, name string) float64 {
	var b strings.Builder
	m.Render(&b)
	_, samples := parseExposition(b.String())
	for _, s := range samples {
		if s.name == name {
			return s.value
		}
	}
	return -1
}

func TestPushShipsCountersAsDeltasAndGaugesAsGauges(t *testing.T) {
	m := newMetrics()
	seq := 100.0
	m.AddGauge("clobber_journal_seq", "test", func() []Sample { return []Sample{{Value: seq}} })
	tenant := engine.TenantID("ten_a")
	m.observeAck(tenant, engine.CmdPlaceOrder, 3*time.Millisecond, nil, nil)
	m.observeAck(tenant, engine.CmdPlaceOrder, 4*time.Millisecond,
		errors.New(errors.CodeInsufficientBalance, "not enough"), nil)

	cap := &ddCapture{}
	d, advance := newTestPush(t, m, cap)

	// First push: gauges only. A lifetime total has no previous reading to diff against.
	d.Push(context.Background())
	first := cap.last()
	if first == nil {
		t.Fatal("first push sent nothing")
	}
	if cap.keys[0] != "key-under-test" {
		t.Fatalf("Api-Key = %q", cap.keys[0])
	}
	if s := find(first, "clobber.journal_seq", "cell:test"); s == nil || s.Type != typeGauge || s.Points[0].Value != 100 {
		t.Fatalf("journal_seq gauge missing or wrong: %+v", s)
	}
	for _, s := range first {
		if s.Type == typeCount {
			t.Fatalf("first push shipped a count: %+v", s)
		}
		if strings.HasPrefix(s.Metric, "clobber.newrelic_") {
			t.Fatalf("exporter status leaked into the payload: %s", s.Metric)
		}
	}
	if got := gaugeValue(m, "clobber_newrelic_last_push_unix"); got != 1_700_000_000 {
		t.Fatalf("last push gauge = %v", got)
	}

	// Three more acks, 2 within 5ms and one at 30ms; the p99 bound over the interval lands
	// on the 0.05 bucket. Two kinds, so the command deltas have to split between them.
	m.observeAck(tenant, engine.CmdPlaceOrder, 2*time.Millisecond, nil, nil)
	m.observeAck(tenant, engine.CmdPlaceOrder, 5*time.Millisecond, nil, nil)
	m.observeAck(tenant, engine.CmdCancelOrder, 30*time.Millisecond, nil, nil)
	seq = 160
	advance(15 * time.Second)
	d.Push(context.Background())
	second := cap.last()

	cmds := find(second, "clobber.commands.count", "cell:test", "kind:place_order", "tenant:ten_a")
	if cmds == nil || cmds.Type != typeCount || cmds.Interval != 15 || cmds.Points[0].Value != 2 {
		t.Fatalf("place_order commands count wrong: %+v", cmds)
	}
	if cmds.Points[0].Timestamp != 1_700_000_015 {
		t.Fatalf("timestamp = %d", cmds.Points[0].Timestamp)
	}
	// A kind first seen inside this interval has no previous reading, so its first delta is
	// skipped exactly like any other new series; the histogram below still counts all three.
	if c := find(second, "clobber.commands.count", "cell:test", "kind:cancel_order", "tenant:ten_a"); c != nil {
		t.Fatalf("a kind's first sighting must not ship a lifetime total as a delta: %+v", c)
	}
	ref := find(second, "clobber.refusals.count", "cell:test", "code:insufficient_balance", "tenant:ten_a")
	if ref == nil || ref.Points[0].Value != 0 {
		t.Fatalf("a zero delta must still ship, so the series stays continuous: %+v", ref)
	}
	if n := find(second, "clobber.ack_seconds.count", "cell:test"); n == nil || n.Points[0].Value != 3 {
		t.Fatalf("ack count wrong: %+v", n)
	}
	sum := find(second, "clobber.ack_seconds.sum", "cell:test")
	if sum == nil || sum.Points[0].Value < 0.0369 || sum.Points[0].Value > 0.0371 {
		t.Fatalf("ack sum wrong: %+v", sum)
	}
	if avg := find(second, "clobber.ack_seconds.avg", "cell:test"); avg == nil || avg.Type != typeGauge ||
		avg.Points[0].Value < 0.0123 || avg.Points[0].Value > 0.01234 {
		t.Fatalf("ack avg wrong: %+v", avg)
	}
	if p99 := find(second, "clobber.ack_seconds.p99", "cell:test"); p99 == nil || p99.Points[0].Value != 0.05 {
		t.Fatalf("ack p99 bound wrong: %+v", p99)
	}
	if b := find(second, "clobber.ack_seconds.bucket", "cell:test", "upper_bound:0.005"); b == nil || b.Points[0].Value != 2 {
		t.Fatalf("bucket delta wrong: %+v", b)
	}
	if b := find(second, "clobber.ack_seconds.bucket", "cell:test", "upper_bound:+Inf"); b == nil || b.Points[0].Value != 3 {
		t.Fatalf("+Inf bucket delta wrong: %+v", b)
	}
	if s := find(second, "clobber.journal_seq", "cell:test"); s == nil || s.Points[0].Value != 160 {
		t.Fatalf("journal_seq did not follow the reading: %+v", s)
	}
}

// A histogram fed through Metrics.AddHistogram (T10: clobber_fsync_seconds) has to come out
// through Datadog exactly like clobber_ack_seconds does, with no change to datadog.go: the
// exporter finds histogram children by TYPE line plus suffix, not by a name it knows in
// advance.
func TestPushHandlesAddHistogramChildrenLikeAck(t *testing.T) {
	m := newMetrics()
	bounds := []float64{0.001, 0.005}
	var counts [3]uint64 // len(bounds)+1, overflow last
	var sum float64
	var count uint64
	m.AddHistogram("clobber_fsync_seconds", "test fsync histogram", func() Histogram {
		return Histogram{
			Bounds: bounds,
			Counts: append([]uint64(nil), counts[:]...),
			Sum:    sum,
			Count:  count,
		}
	})

	cap := &ddCapture{}
	d, advance := newTestPush(t, m, cap)

	// First push: nothing observed yet, just establishes the baseline for the deltas below.
	d.Push(context.Background())

	// Three fsyncs: two under the first bound, one under the second, none in the overflow
	// bucket, so 99% of them falls inside a finite bound and a p99 ships.
	counts[0] = 2
	counts[1] = 1
	sum = 0.0005 + 0.0006 + 0.003
	count = 3
	advance(10 * time.Second)
	d.Push(context.Background())
	second := cap.last()

	if n := find(second, "clobber.fsync_seconds.count", "cell:test"); n == nil || n.Points[0].Value != 3 {
		t.Fatalf("fsync_seconds count wrong: %+v", n)
	}
	if s := find(second, "clobber.fsync_seconds.sum", "cell:test"); s == nil ||
		s.Points[0].Value < 0.0040 || s.Points[0].Value > 0.0042 {
		t.Fatalf("fsync_seconds sum wrong: %+v", s)
	}
	if p99 := find(second, "clobber.fsync_seconds.p99", "cell:test"); p99 == nil || p99.Type != typeGauge ||
		p99.Points[0].Value != 0.005 {
		t.Fatalf("fsync_seconds p99 missing or wrong: %+v", p99)
	}
	if b := find(second, "clobber.fsync_seconds.bucket", "cell:test", "upper_bound:0.001"); b == nil || b.Points[0].Value != 2 {
		t.Fatalf("fsync_seconds bucket delta wrong: %+v", b)
	}
	if b := find(second, "clobber.fsync_seconds.bucket", "cell:test", "upper_bound:+Inf"); b == nil || b.Points[0].Value != 3 {
		t.Fatalf("fsync_seconds +Inf bucket delta wrong: %+v", b)
	}
}

func TestPushDerivesCPUPercentAndSwapUsed(t *testing.T) {
	m := newMetrics()
	cpu := 10.0
	m.AddGauge("clobber_process_cpu_seconds", "test", func() []Sample { return []Sample{{Value: cpu}} })
	m.AddGauge("clobber_host_swap_total_bytes", "test", func() []Sample { return []Sample{{Value: 2048}} })
	m.AddGauge("clobber_host_swap_free_bytes", "test", func() []Sample { return []Sample{{Value: 1536}} })

	cap := &ddCapture{}
	d, advance := newTestPush(t, m, cap)
	d.Push(context.Background())
	if s := find(cap.last(), "clobber.process_cpu_percent", "cell:test"); s != nil {
		t.Fatalf("cpu percent needs two readings, got one on the first push: %+v", s)
	}
	if s := find(cap.last(), "clobber.host_swap_used_bytes", "cell:test"); s == nil || s.Points[0].Value != 512 {
		t.Fatalf("swap used wrong: %+v", s)
	}

	cpu = 12 // two CPU seconds over ten wall seconds: 20% of one core
	advance(10 * time.Second)
	d.Push(context.Background())
	s := find(cap.last(), "clobber.process_cpu_percent", "cell:test")
	if s == nil || s.Points[0].Value < 19.99 || s.Points[0].Value > 20.01 {
		t.Fatalf("cpu percent wrong: %+v", s)
	}
}

func TestPushCountsFailuresAndRecovers(t *testing.T) {
	m := newMetrics()
	m.AddGauge("clobber_journal_seq", "test", func() []Sample { return []Sample{{Value: 1}} })
	cap := &ddCapture{status: http.StatusForbidden}
	d, advance := newTestPush(t, m, cap)
	var buf bytes.Buffer
	d.Log = clog.New(&buf, clog.Options{Level: clog.LevelInfo})

	for i := 0; i < 3; i++ {
		d.Push(context.Background())
		advance(15 * time.Second)
	}
	if got := gaugeValue(m, "clobber_newrelic_push_failures"); got != 3 {
		t.Fatalf("failures = %v, want 3", got)
	}
	if got := gaugeValue(m, "clobber_newrelic_last_push_unix"); got != 0 {
		t.Fatalf("last push should stay 0 while every push fails, got %v", got)
	}
	logged := ddLogLines(t, &buf)
	if len(logged) != 1 {
		t.Fatalf("expected one log line for three consecutive failures, got %d: %+v", len(logged), logged)
	}
	// The first failure is a warning, because one refused push is normal and self healing
	// (internal/clog/streak.go). What makes it an error is surviving a whole quiet window.
	if logged[0]["level"] != "warn" {
		t.Fatalf("expected the first failure line at warn, got %+v", logged[0])
	}
	advance(clog.DefaultStreakQuiet)
	d.Push(context.Background())
	logged = ddLogLines(t, &buf)
	if len(logged) != 2 || logged[1]["level"] != "error" {
		t.Fatalf("an export still down a minute later has to escalate: %+v", logged)
	}
	if logged[1]["consecutive_failures"] != float64(4) {
		t.Fatalf("the escalated line does not carry the count: %+v", logged[1])
	}

	cap.mu.Lock()
	cap.status = http.StatusAccepted
	cap.mu.Unlock()
	d.Push(context.Background())
	if got := gaugeValue(m, "clobber_newrelic_last_push_unix"); got == 0 {
		t.Fatal("recovery did not stamp the last push")
	}
	if got := gaugeValue(m, "clobber_newrelic_push_failures"); got != 4 {
		t.Fatalf("failures moved on a success: %v", got)
	}
	logged = ddLogLines(t, &buf)
	if len(logged) != 3 || !strings.Contains(fmt.Sprint(logged[2]["message"]), "recovered") {
		t.Fatalf("expected a recovery line, got %+v", logged)
	}
}

// ddLogLines decodes every JSON line a test logger has written so far.
func ddLogLines(t *testing.T, buf *bytes.Buffer) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimRight(buf.String(), "\n"), "\n") {
		if line == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("log line is not JSON: %v\n%s", err, line)
		}
		out = append(out, m)
	}
	return out
}

func TestPushRunStopsWithContext(t *testing.T) {
	m := newMetrics()
	cap := &ddCapture{}
	d, _ := newTestPush(t, m, cap)
	d.Interval = 5 * time.Millisecond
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
	// Even a bare Metrics renders the ack histogram, so from the second cycle on there are
	// zero deltas to ship: Run pushed on its cadence and stopped when told.
	cap.mu.Lock()
	n := len(cap.payloads)
	cap.mu.Unlock()
	if n < 2 {
		t.Fatalf("expected the cadence to push at least twice in 30ms at 5ms, got %d", n)
	}
}

func TestPushNames(t *testing.T) {
	cases := []struct{ prom, counter, gauge string }{
		{"clobber_commands_total", "clobber.commands.count", "clobber.commands_total"},
		{"clobber_engine_seconds_total", "clobber.engine_seconds.count", "clobber.engine_seconds_total"},
		{"clobber_host_load1", "clobber.host_load1.count", "clobber.host_load1"},
		{"other_thing", "clobber.other_thing.count", "clobber.other_thing"},
	}
	for _, c := range cases {
		if got := ddCounterName(c.prom); got != c.counter {
			t.Errorf("counter %s: got %s want %s", c.prom, got, c.counter)
		}
		if got := ddName(c.prom); got != c.gauge {
			t.Errorf("gauge %s: got %s want %s", c.prom, got, c.gauge)
		}
	}
}

func TestParseExposition(t *testing.T) {
	text := `# HELP x_total help
# TYPE x_total counter
x_total{tenant="a\"b",kind="q\\r"} 5
x_total 7
# TYPE h histogram
h_bucket{le="0.5"} 1
h_bucket{le="+Inf"} 2
h_sum 0.75
h_count 2
bad line here
also_bad{unterminated 3
`
	families, samples := parseExposition(text)
	if families["x_total"] != "counter" || families["h"] != "histogram" {
		t.Fatalf("families = %v", families)
	}
	if len(samples) != 6 {
		t.Fatalf("got %d samples: %+v", len(samples), samples)
	}
	if samples[0].labels["tenant"] != `a"b` || samples[0].labels["kind"] != `q\r` || samples[0].value != 5 {
		t.Fatalf("escapes: %+v", samples[0])
	}
	if samples[1].name != "x_total" || len(samples[1].labels) != 0 || samples[1].value != 7 {
		t.Fatalf("plain sample: %+v", samples[1])
	}
	if samples[3].labels["le"] != "+Inf" {
		t.Fatalf("+Inf label: %+v", samples[3])
	}
}

// The dimensions on the command counters (2026-08-26): kind on commands and engine time, code
// on refusals. The properties worth holding are not the counts, which are arithmetic, but the
// shape: which labels a series carries, that the two dimensions never cross, that an
// uncatalogued code cannot mint a series of its own, and that a tenant's labels stay its own.

// sampleWith returns the exposition sample with that name and exactly those labels, or nil.
func sampleWith(samples []promSample, name string, labels map[string]string) *promSample {
	for i := range samples {
		s := samples[i]
		if s.name != name || len(s.labels) != len(labels) {
			continue
		}
		match := true
		for k, v := range labels {
			if s.labels[k] != v {
				match = false
			}
		}
		if match {
			return &samples[i]
		}
	}
	return nil
}

// renderSamples parses one scrape of m.
func renderSamples(t *testing.T, m *Metrics) []promSample {
	t.Helper()
	var b strings.Builder
	m.Render(&b)
	_, samples := parseExposition(b.String())
	return samples
}

// namedKinds walks every command kind the engine names. The kinds are contiguous from 1, so
// the first unnamed value ends the walk; a kind added to the engine joins this test for free.
func namedKinds() []engine.CommandKind {
	var out []engine.CommandKind
	for i := 1; ; i++ {
		k := engine.CommandKind(i)
		if k.String() == "invalid" {
			return out
		}
		out = append(out, k)
	}
}

func TestMetricsCountsCommandsByKindAndRefusalsByCode(t *testing.T) {
	m := newMetrics()
	ten := engine.TenantID("ten_a")
	m.observeAck(ten, engine.CmdPlaceOrder, time.Millisecond, nil, nil)
	m.observeAck(ten, engine.CmdPlaceOrder, time.Millisecond,
		errors.New(errors.CodeInsufficientBalance, "no funds"), nil)
	m.observeAck(ten, engine.CmdPlaceOrder, time.Millisecond,
		errors.New(errors.CodeInsufficientBalance, "still no funds"), nil)
	m.observeAck(ten, engine.CmdCancelOrder, time.Millisecond,
		errors.New(errors.CodeOrderNotCancellable, "already filled"), nil)
	m.observeEngineTime(ten, engine.CmdPlaceOrder, "", 320*time.Millisecond)
	m.observeEngineTime(ten, engine.CmdCancelOrder, "", 80*time.Millisecond)

	samples := renderSamples(t, m)
	for _, want := range []struct {
		name   string
		labels map[string]string
		value  float64
	}{
		{"clobber_commands_total", map[string]string{"tenant": "ten_a", "kind": "place_order"}, 3},
		{"clobber_commands_total", map[string]string{"tenant": "ten_a", "kind": "cancel_order"}, 1},
		{"clobber_refusals_total", map[string]string{"tenant": "ten_a", "code": "insufficient_balance"}, 2},
		{"clobber_refusals_total", map[string]string{"tenant": "ten_a", "code": "order_not_cancellable"}, 1},
		{"clobber_engine_seconds_total", map[string]string{"tenant": "ten_a", "kind": "place_order"}, 0.32},
		{"clobber_engine_seconds_total", map[string]string{"tenant": "ten_a", "kind": "cancel_order"}, 0.08},
	} {
		got := sampleWith(samples, want.name, want.labels)
		if got == nil {
			t.Fatalf("no %s%v in the exposition", want.name, want.labels)
		}
		if got.value != want.value {
			t.Errorf("%s%v = %v, want %v", want.name, want.labels, got.value, want.value)
		}
	}
	// The ack histogram stays undimensioned: eleven buckets times kinds times tenants is the
	// one place where a label would actually cost, and the latency question is per cell.
	for _, s := range samples {
		if !strings.HasPrefix(s.name, "clobber_ack_seconds") || len(s.labels) == 0 {
			continue
		}
		if _, isBucket := s.labels["le"]; !isBucket || len(s.labels) > 1 {
			t.Errorf("the ack histogram grew a label: %+v", s)
		}
	}
}

func TestMetricsFoldsUncataloguedRefusalCodesIntoOther(t *testing.T) {
	m := newMetrics()
	ten := engine.TenantID("ten_a")
	// A code the catalog does not name, an error carrying no code at all, and one the catalog
	// does name. Only the last earns a series of its own.
	m.observeAck(ten, engine.CmdPlaceOrder, time.Millisecond, errors.New(errors.Code("invented_code"), "nope"), nil)
	m.observeAck(ten, engine.CmdPlaceOrder, time.Millisecond, stderrors.New("an error from somewhere else"), nil)
	m.observeAck(ten, engine.CmdPlaceOrder, time.Millisecond, errors.New(errors.CodeMarketHalted, "halted"), nil)

	samples := renderSamples(t, m)
	other := sampleWith(samples, "clobber_refusals_total", map[string]string{"tenant": "ten_a", "code": "other"})
	if other == nil || other.value != 2 {
		t.Fatalf("uncatalogued and untyped refusals must share the other bucket: %+v", other)
	}
	if s := sampleWith(samples, "clobber_refusals_total", map[string]string{"tenant": "ten_a", "code": "invented_code"}); s != nil {
		t.Fatalf("a code outside the catalog minted its own series: %+v", s)
	}
	if s := sampleWith(samples, "clobber_refusals_total", map[string]string{"tenant": "ten_a", "code": "market_halted"}); s == nil || s.value != 1 {
		t.Fatalf("a catalog code must keep its own series: %+v", s)
	}
}

func TestMetricsDimensionsDoNotCross(t *testing.T) {
	m := newMetrics()
	ten := engine.TenantID("ten_a")
	codes := []errors.Code{
		errors.CodeAccountRequired, errors.CodeInvalidTick, errors.CodeInvalidLot,
		errors.CodePriceOutOfBounds, errors.CodeInsufficientBalance, errors.CodeMarketHalted,
		errors.CodeWouldTakeLiquidity, errors.CodeSelfTradeBlocked, errors.CodeOrderNotCancellable,
		errors.CodeIdempotencyKeyReused, errors.CodeMarketNotResolvable, errors.CodeNotImplemented,
		errors.CodeNotFound, errors.CodeAlreadyExists, errors.CodeInvalidRequest,
		errors.CodeRateLimited, errors.CodeLimitExceeded, errors.CodeInvalidAPIKey,
		errors.CodeInsufficientRole, errors.CodeInternal,
	}
	kinds := namedKinds()
	// The worst case one tenant can reach: every kind refused under every code. Were the two
	// dimensions crossed, this would be len(kinds) x len(codes) series on each counter.
	for _, k := range kinds {
		for _, c := range codes {
			m.observeAck(ten, k, time.Millisecond, errors.New(c, "refused"), nil)
		}
		m.observeEngineTime(ten, k, "", time.Millisecond)
	}

	counts := map[string]int{}
	for _, s := range renderSamples(t, m) {
		switch s.name {
		case "clobber_commands_total", "clobber_engine_seconds_total":
			counts[s.name]++
			if len(s.labels) != 2 || s.labels["tenant"] == "" || s.labels["kind"] == "" {
				t.Fatalf("%s must carry exactly tenant and kind: %+v", s.name, s)
			}
		case "clobber_refusals_total":
			counts[s.name]++
			if len(s.labels) != 2 || s.labels["tenant"] == "" || s.labels["code"] == "" {
				t.Fatalf("clobber_refusals_total must carry exactly tenant and code: %+v", s)
			}
		}
	}
	if counts["clobber_commands_total"] != len(kinds) {
		t.Errorf("commands series = %d, want one per kind (%d)", counts["clobber_commands_total"], len(kinds))
	}
	if counts["clobber_engine_seconds_total"] != len(kinds) {
		t.Errorf("engine seconds series = %d, want one per kind (%d)", counts["clobber_engine_seconds_total"], len(kinds))
	}
	if counts["clobber_refusals_total"] != len(codes) {
		t.Errorf("refusals series = %d, want one per code (%d)", counts["clobber_refusals_total"], len(codes))
	}
	// The whole point of the decision: a constant per tenant, never a product.
	total := counts["clobber_commands_total"] + counts["clobber_engine_seconds_total"] + counts["clobber_refusals_total"]
	if total > 2*len(kinds)+len(codes) {
		t.Errorf("one tenant reached %d series, past the closed-set bound", total)
	}
}

func TestMetricsKeepsTenantsApartAcrossLabels(t *testing.T) {
	m := newMetrics()
	a, b := engine.TenantID("ten_a"), engine.TenantID("ten_b")
	m.observeAck(a, engine.CmdPlaceOrder, time.Millisecond, errors.New(errors.CodeInsufficientBalance, "no funds"), nil)
	m.observeEngineTime(a, engine.CmdPlaceOrder, "", time.Millisecond)
	m.observeAck(b, engine.CmdCancelOrder, time.Millisecond, nil, nil)
	m.observeEngineTime(b, engine.CmdCancelOrder, "", time.Millisecond)

	// Neither tenant's series may carry the other's kind or code: a label leak would let one
	// tenant infer what its neighbour is doing off a shared scrape.
	samples := renderSamples(t, m)
	for _, s := range samples {
		switch s.labels["tenant"] {
		case "ten_a":
			if s.labels["kind"] == "cancel_order" {
				t.Errorf("tenant b's kind appeared on tenant a: %+v", s)
			}
		case "ten_b":
			if s.labels["kind"] == "place_order" || s.labels["code"] == "insufficient_balance" {
				t.Errorf("tenant a's labels appeared on tenant b: %+v", s)
			}
		}
	}
	if s := sampleWith(samples, "clobber_refusals_total", map[string]string{"tenant": "ten_b", "code": "insufficient_balance"}); s != nil {
		t.Errorf("a tenant with no refusals grew a refusal series: %+v", s)
	}
}

func TestPushTagsCommandKindAndRefusalCode(t *testing.T) {
	m := newMetrics()
	ten := engine.TenantID("ten_a")
	m.observeAck(ten, engine.CmdPlaceOrder, time.Millisecond, nil, nil)
	m.observeAck(ten, engine.CmdPlaceOrder, time.Millisecond, errors.New(errors.CodeSelfTradeBlocked, "crossed itself"), nil)
	m.observeEngineTime(ten, engine.CmdPlaceOrder, "", time.Millisecond)

	cap := &ddCapture{}
	d, advance := newTestPush(t, m, cap)
	d.Push(context.Background()) // gauges only, and it seeds the deltas

	m.observeAck(ten, engine.CmdPlaceOrder, time.Millisecond, nil, nil)
	m.observeAck(ten, engine.CmdPlaceOrder, time.Millisecond, errors.New(errors.CodeSelfTradeBlocked, "crossed itself"), nil)
	m.observeAck(ten, engine.CmdPlaceOrder, time.Millisecond, errors.New(errors.CodeMarketHalted, "halted"), nil)
	m.observeEngineTime(ten, engine.CmdPlaceOrder, "", 500*time.Millisecond)
	advance(15 * time.Second)
	d.Push(context.Background())
	got := cap.last()

	if s := find(got, "clobber.commands.count", "cell:test", "kind:place_order", "tenant:ten_a"); s == nil || s.Points[0].Value != 3 {
		t.Fatalf("commands delta by kind wrong: %+v", s)
	}
	if s := find(got, "clobber.refusals.count", "cell:test", "code:self_trade_blocked", "tenant:ten_a"); s == nil || s.Points[0].Value != 1 {
		t.Fatalf("refusals delta by code wrong: %+v", s)
	}
	// market_halted is first seen inside this interval, so like any new series it ships no
	// delta yet; what matters here is that it did not land on the self_trade_blocked series.
	if s := find(got, "clobber.refusals.count", "cell:test", "code:market_halted", "tenant:ten_a"); s != nil {
		t.Fatalf("a code's first sighting must not ship a lifetime total as a delta: %+v", s)
	}
	s := find(got, "clobber.engine_seconds.count", "cell:test", "kind:place_order", "tenant:ten_a")
	if s == nil || s.Points[0].Value != 0.5 {
		t.Fatalf("engine seconds delta by kind wrong: %+v", s)
	}
}
