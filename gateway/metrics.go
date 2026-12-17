package gateway

import (
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/errors"
	"github.com/clobberhq/clobber/internal/otlp"
)

// Prometheus metrics, hand rendered in the text exposition format. The client library would be
// the module's biggest dependency after pgx, pulled in for three counters and a histogram; the
// format is a line protocol and the scrape path is nowhere near hot. Cardinality follows the
// M5.4 rule: tenant level labels only, never per market.
//
// Two more dimensions were added on 2026-08-26, for one reason: the sandbox cell sustains around
// 24 commands a second, and shipping one log line per command to answer "what is this cell doing
// and what is it rejecting" would cost about two orders of magnitude more than the journal
// shipping that already keeps the same data with better fidelity. Labels on counters that
// already exist answer the same question in a couple of dozen series.
//
// The dimensions are kind (which command) on the command and engine time counters, and code
// (which catalog error) on the refusal counter. Both are closed sets, so they multiply the
// tenant count by a constant and never by traffic: CommandKind is an enum the journal format
// freezes, and the refusal code is the error catalog, with anything outside it folded into
// "other". They are deliberately NOT crossed. A tenant x kind x code product would put the
// cartesian product of two constants on every series, and neither question needs it: "what is
// the cell doing" is answered by the kind, and "what is it rejecting" by the code, which in
// this catalog nearly always implies its kind anyway (insufficient_balance is a placement,
// order_not_cancellable is a cancel). The error rate still divides cleanly, because summing
// either counter over its second label gives the per tenant total the ratio needs.

// ackBuckets are the histogram bounds for a durable ack, in seconds. The published claim is
// single digit milliseconds at p99 on io2; the buckets bracket it on both sides.
var ackBuckets = []float64{0.0005, 0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 1}

// codeOther is the code label for a refusal the error catalog does not name: an uncatalogued
// code, or an error carrying none at all. The catalog is the whitelist, and this is the single
// bucket everything else falls into, so a stray code can never mint a series. It is also a
// signal in itself: a nonzero other means a refusal is escaping the catalog, which the errors
// package says is a bug.
const codeOther = errors.Code("other")

// cmdKey keys the per command counters. Tenant first, as every key in Clobber is.
type cmdKey struct {
	tenant engine.TenantID
	kind   engine.CommandKind
}

// refusalKey keys the refusal counter: tenant, then the catalog code of the refusal.
type refusalKey struct {
	tenant engine.TenantID
	code   errors.Code
}

// EngineMarketKey names one tenant's market for the per market engine time accumulator (see
// ROADMAP.md, "The three per tenant numbers, with their roles kept separate": engine
// nanoseconds are a placement signal and never a meter). It never reaches /metrics: the
// cardinality rule is tenant level labels only, no market ever gets one. It exists so the
// sampled total can still answer "which market is this" somewhere, which is the store
// projector's market_minutes rollup (store/rollups.go), not a Prometheus series.
type EngineMarketKey struct {
	Tenant engine.TenantID
	Market engine.MarketID
}

// commandMarket names the market a command acts on, or "" for a command that names none
// (account and key management, a cancel_order by order id, a cancel_all across every market of
// an account). It is the sampled call site's only use: attributing an engine time sample to a
// market when the command has one.
func commandMarket(body engine.CommandBody) engine.MarketID {
	switch b := body.(type) {
	case engine.CreateMarket:
		return b.Market
	case engine.UpdateMarket:
		return b.Market
	case engine.PlaceOrder:
		return b.Market
	case engine.CancelAll:
		return b.Market
	case engine.ResolveMarket:
		return b.Market
	default:
		return ""
	}
}

// refusalCode is the code label for one refused command. Anything the catalog does not know
// becomes codeOther rather than a label value of its own.
func refusalCode(err error) errors.Code {
	c := errors.CodeOf(err)
	if !errors.Known(c) {
		return codeOther
	}
	return c
}

// Metrics is one cell's counters. The Cell writes; the admin listener's /metrics reads.
type Metrics struct {
	mu sync.Mutex
	// commands counts applied commands per tenant and command kind, refusals included: a
	// refusal costs the same journal write and engine turn an acceptance does.
	commands map[cmdKey]uint64
	// The ack histogram: journal append through engine apply, the latency the contract talks
	// about. Cumulative counts per bucket, plus sum and count for the average.
	ackCounts [11]uint64 // len(ackBuckets) + 1, the overflow bucket last
	ackSum    float64
	ackN      uint64

	// refusals counts refused commands per tenant and catalog code: the numerator of an error
	// rate whose denominator is commands summed over its own second label, and the answer to
	// "what is this cell rejecting" without opening a log.
	refusals map[refusalKey]uint64
	// engineNanos is the sampled engine time per tenant and command kind, scaled to estimate
	// the whole. The capacity gauge and the placement signal read it; nothing bills from it, by
	// decision. The kind is what turns it into "which handler is slow" without a profiler.
	engineNanos map[cmdKey]uint64
	// engineNanosByMarket is the same sampled total, additionally keyed by market for commands
	// that name one. It is NEVER rendered by Render: no per market label reaches /metrics
	// (the cardinality rule). It exists only for DrainEngineNanosByMarket, which the store
	// projector polls once per flush and folds into market_minutes instead.
	engineNanosByMarket map[EngineMarketKey]uint64

	// trades counts matches per tenant: the meter the invoice reads. One match is ONE trade,
	// both legs together, so this counts EvTrade and never EvFill (the engine mints one Trade
	// and two Fills per match, so counting fills would bill double). It is counted on the
	// gateway side, in Submit, rather than in Cell.loop: a split cell runs the engine and the
	// gateway as two processes with two Metrics registries, and the control plane scrapes the
	// gateway half's admin listener, so a counter in the engine loop is a counter nobody reads.
	// This number is the screen's, not the invoice's: a restart zeroes it, and what the invoice
	// stands on is the journal recompute. Tenant is the only label, per the cardinality rule
	// above; the per market trade count already lives in the projection's market_minutes.
	trades map[engine.TenantID]uint64

	// httpRequests counts requests per resolved chi route ("METHOD /v1/pattern"). httpStatus
	// counts them per status class ("2xx", "4xx", ...). Two independent families rather than
	// one crossing route x status, per DECISIONS 2026-08-26 (dimensions do not cross): a route
	// almost never needs its status split, and a status class total never needs the route.
	httpRequests map[string]uint64
	httpStatus   map[string]uint64
	// httpDurations is the same requests again, bucketed, keyed the way the OpenTelemetry HTTP
	// server convention keys them. It exists beside the counters above rather than replacing
	// them because they answer different questions to different readers: the counters render on
	// /metrics as single dimension families (DECISIONS 2026-08-26), and this renders as one OTLP
	// histogram, which is the only thing the vendor's APM experience will read.
	httpDurations map[httpDurKey]*httpDurHist

	// gauges are computed at scrape: name, help, and the sampler. Registered at composition.
	gauges []gaugeReg
	// histograms are computed at scrape too, rendered as _bucket/_sum/_count exactly like
	// clobber_ack_seconds. Registered at composition.
	histograms []histReg
}

type gaugeReg struct {
	name   string
	help   string
	sample func() []Sample
}

// Sample is one gauge reading, with optional tenant label.
type Sample struct {
	Tenant string
	Value  float64
}

// Histogram is one bucketed reading, taken at scrape time. Counts are per bucket (not
// cumulative), with the overflow bucket last, so len(Counts) is len(Bounds)+1: the same shape
// journal.FsyncStats keeps, so feeding one in is a field copy, not an adapter.
type Histogram struct {
	Bounds []float64
	Counts []uint64
	Sum    float64
	Count  uint64
}

type histReg struct {
	name   string
	help   string
	sample func() Histogram
}

// NewMetricsRegistry is a Metrics for a process that only registers gauges of its own:
// the router, which has no cell behind it. Render still emits the cell's own families
// as zeros, which is accepted: a scrape of the router is read by name, not by absence.
func NewMetricsRegistry() *Metrics { return newMetrics() }

func newMetrics() *Metrics {
	return &Metrics{
		commands:            make(map[cmdKey]uint64),
		refusals:            make(map[refusalKey]uint64),
		engineNanos:         make(map[cmdKey]uint64),
		engineNanosByMarket: make(map[EngineMarketKey]uint64),
		trades:              make(map[engine.TenantID]uint64),
		httpRequests:        make(map[string]uint64),
		httpStatus:          make(map[string]uint64),
		httpDurations:       make(map[httpDurKey]*httpDurHist),
	}
}

// observeHTTP records one finished HTTP request: its resolved route ("METHOD /v1/pattern") and
// the class of its status code ("2xx", "4xx", ...). Called once per request, after the handler
// has written its status and chi has resolved the route pattern.
func (m *Metrics) observeHTTP(route string, status int) {
	class := fmt.Sprintf("%dxx", status/100)
	m.mu.Lock()
	m.httpRequests[route]++
	m.httpStatus[class]++
	m.mu.Unlock()
}

// httpDurBuckets is the OpenTelemetry convention's own advice for http.server.request.duration,
// in SECONDS, which is also the unit the convention specifies. Ours are faster than most of these
// boundaries, and that is fine: the boundaries are a contract with the vendor's percentile charts,
// not a description of us, and changing them would make our latency incomparable with everyone
// else's for no gain.
var httpDurBuckets = []float64{0.005, 0.01, 0.025, 0.05, 0.075, 0.1, 0.25, 0.5, 0.75, 1, 2.5, 5, 7.5, 10}

// httpDurMaxKeys caps the cardinality. Route patterns are a closed set (chi resolved them, so a
// path parameter is already a pattern and not a value) and so are methods, which leaves the status
// code as the only thing that can surprise us. The cap is the guard against a surprise, not
// against the normal case: at the cell's surface this map settles around a hundred keys.
const httpDurMaxKeys = 512

type httpDurKey struct {
	method string
	route  string
	status int
}

type httpDurHist struct {
	counts []uint64 // len(httpDurBuckets)+1, the overflow last
	sum    float64
	n      uint64
}

// observeHTTPDuration records one finished request into the convention's histogram.
func (m *Metrics) observeHTTPDuration(method, route string, status int, d time.Duration) {
	secs := d.Seconds()
	key := httpDurKey{method: method, route: route, status: status}
	m.mu.Lock()
	defer m.mu.Unlock()
	h := m.httpDurations[key]
	if h == nil {
		if len(m.httpDurations) >= httpDurMaxKeys {
			return
		}
		h = &httpDurHist{counts: make([]uint64, len(httpDurBuckets)+1)}
		m.httpDurations[key] = h
	}
	i := 0
	for i < len(httpDurBuckets) && secs > httpDurBuckets[i] {
		i++
	}
	h.counts[i]++
	h.sum += secs
	h.n++
}

// HTTPServerDurations renders what has been recorded as OTLP metrics: one cumulative histogram
// point per method, route and status, named and attributed exactly as the OpenTelemetry HTTP
// server convention says.
//
// Exactly as it says is the whole point. This is not a metric anybody reads directly: it is what
// makes the vendor's APM experience light up at all, and that experience matches on the metric
// name and on http.request.method plus http.route being present. Without it the service page says
// "required metrics are missing", throughput reads 0 rpm forever, and the language specific
// runtime page does not render either.
func (m *Metrics) HTTPServerDurations() []otlp.Metric {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]otlp.Metric, 0, len(m.httpDurations))
	for k, h := range m.httpDurations {
		attrs := []otlp.Attr{
			otlp.String("http.request.method", k.method),
			otlp.String("http.route", k.route),
			otlp.Int("http.response.status_code", int64(k.status)),
		}
		// The convention sets error.type on a failed request, and the vendor's error rate is
		// built on its presence. A 5xx is ours; a 4xx is the caller being refused, which is the
		// contract working and not an error of the service.
		if k.status >= 500 {
			attrs = append(attrs, otlp.String("error.type", strconv.Itoa(k.status)))
		}
		buckets := make([]uint64, len(h.counts))
		copy(buckets, h.counts)
		out = append(out, otlp.Metric{
			Name: "http.server.request.duration", Unit: "s", Kind: otlp.MetricHistogram,
			Attrs: attrs,
			Hist: &otlp.Histogram{
				Count: h.n, Sum: h.sum,
				Bounds: httpDurBuckets, Buckets: buckets,
			},
		})
	}
	return out
}

// observeEngineTime accumulates one scaled engine-time sample against its command kind, and, for
// a command that names a market, against that market too. The per market total never renders on
// /metrics (DrainEngineNanosByMarket is its only reader): a placement signal, never a meter, and
// never a label.
func (m *Metrics) observeEngineTime(t engine.TenantID, k engine.CommandKind, market engine.MarketID, d time.Duration) {
	ns := uint64(d.Nanoseconds())
	m.mu.Lock()
	m.engineNanos[cmdKey{t, k}] += ns
	if market != "" {
		m.engineNanosByMarket[EngineMarketKey{t, market}] += ns
	}
	m.mu.Unlock()
}

// DrainEngineNanosByMarket returns the sampled engine time accumulated per tenant and market
// since the last drain (nanoseconds, already scaled by the sampling stride like the per tenant
// series), and resets the accumulator to zero. It is polled once per flush by the store
// projector, never by /metrics: the cardinality rule keeps market off every Prometheus series,
// so this is the only way the number leaves the cell.
func (m *Metrics) DrainEngineNanosByMarket() map[EngineMarketKey]int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make(map[EngineMarketKey]int64, len(m.engineNanosByMarket))
	for k, v := range m.engineNanosByMarket {
		out[k] = int64(v)
	}
	m.engineNanosByMarket = make(map[EngineMarketKey]uint64)
	return out
}

// observeAck records one submission: which tenant, what kind of command, how long the ack took,
// the engine's answer, and the events it emitted. A nil err is an acceptance; anything else is a
// refusal, counted under its catalog code.
//
// The events are here for the trades meter, and they carry the one rule that keeps an invoice
// honest: trades are counted ONLY when err is nil. engine.ErrIdemReplay answers a retry with the
// events of the original occurrence, so counting them unconditionally would bill a client's
// retry a second time. Walking the slice costs a type check per event on a slice Submit already
// holds and is about to return, and it happens on the request's own goroutine: the engine
// goroutine, which is the scarce one, pays nothing.
func (m *Metrics) observeAck(t engine.TenantID, k engine.CommandKind, d time.Duration, err error, events []engine.Event) {
	secs := d.Seconds()
	var code errors.Code
	if err != nil {
		code = refusalCode(err)
	}
	var trades uint64
	if err == nil {
		for i := range events {
			if events[i].Kind() == engine.EvTrade {
				trades++
			}
		}
	}
	m.mu.Lock()
	m.commands[cmdKey{t, k}]++
	if trades > 0 {
		m.trades[t] += trades
	}
	if err != nil {
		m.refusals[refusalKey{t, code}]++
	}
	i := 0
	for i < len(ackBuckets) && secs > ackBuckets[i] {
		i++
	}
	m.ackCounts[i]++
	m.ackSum += secs
	m.ackN++
	m.mu.Unlock()
}

// AddGauge registers a sampler evaluated at scrape time. Composition only, before serving.
func (m *Metrics) AddGauge(name, help string, sample func() []Sample) {
	m.gauges = append(m.gauges, gaugeReg{name, help, sample})
}

// AddHistogram registers a bucketed sampler evaluated at scrape time, rendered as
// _bucket{le=...}, _sum and _count exactly like clobber_ack_seconds. Composition only, before
// serving.
func (m *Metrics) AddHistogram(name, help string, sample func() Histogram) {
	m.histograms = append(m.histograms, histReg{name, help, sample})
}

// sortedCmdKeys orders a per command map for a stable exposition: tenant, then kind by name, so
// two scrapes of the same state produce byte-identical text and a diff of two scrapes reads.
func sortedCmdKeys[V any](byKey map[cmdKey]V) []cmdKey {
	keys := make([]cmdKey, 0, len(byKey))
	for k := range byKey {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].tenant != keys[j].tenant {
			return keys[i].tenant < keys[j].tenant
		}
		return keys[i].kind.String() < keys[j].kind.String()
	})
	return keys
}

// sortedRefusalKeys does the same for the refusal counter: tenant, then code.
func sortedRefusalKeys(byKey map[refusalKey]uint64) []refusalKey {
	keys := make([]refusalKey, 0, len(byKey))
	for k := range byKey {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].tenant != keys[j].tenant {
			return keys[i].tenant < keys[j].tenant
		}
		return keys[i].code < keys[j].code
	})
	return keys
}

// sortedTenantKeys does the same for a counter whose only label is the tenant.
func sortedTenantKeys(byKey map[engine.TenantID]uint64) []engine.TenantID {
	keys := make([]engine.TenantID, 0, len(byKey))
	for k := range byKey {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })
	return keys
}

// sortedStringKeys orders a plain string-keyed map for a stable exposition, same reason as
// sortedCmdKeys: two scrapes of the same state produce byte-identical text.
func sortedStringKeys(byKey map[string]uint64) []string {
	keys := make([]string, 0, len(byKey))
	for k := range byKey {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// Render writes the exposition text.
func (m *Metrics) Render(w io.Writer) {
	m.mu.Lock()
	fmt.Fprintf(w, "# HELP clobber_commands_total Commands journaled and applied, per tenant and kind, refusals included.\n")
	fmt.Fprintf(w, "# TYPE clobber_commands_total counter\n")
	for _, k := range sortedCmdKeys(m.commands) {
		fmt.Fprintf(w, "clobber_commands_total{tenant=%q,kind=%q} %d\n",
			string(k.tenant), k.kind.String(), m.commands[k])
	}
	fmt.Fprintf(w, "# HELP clobber_ack_seconds Durable acknowledgement latency: journal fsync through engine apply.\n")
	fmt.Fprintf(w, "# TYPE clobber_ack_seconds histogram\n")
	var cum uint64
	for i, b := range ackBuckets {
		cum += m.ackCounts[i]
		fmt.Fprintf(w, "clobber_ack_seconds_bucket{le=\"%g\"} %d\n", b, cum)
	}
	cum += m.ackCounts[len(ackBuckets)]
	fmt.Fprintf(w, "clobber_ack_seconds_bucket{le=\"+Inf\"} %d\n", cum)
	fmt.Fprintf(w, "clobber_ack_seconds_sum %g\n", m.ackSum)
	fmt.Fprintf(w, "clobber_ack_seconds_count %d\n", m.ackN)
	fmt.Fprintf(w, "# HELP clobber_trades_total Matches per tenant, both legs counted as one trade. The meter the invoice reads; the authority for a month is the journal recompute, clobberd -meter.\n")
	fmt.Fprintf(w, "# TYPE clobber_trades_total counter\n")
	for _, t := range sortedTenantKeys(m.trades) {
		fmt.Fprintf(w, "clobber_trades_total{tenant=%q} %d\n", string(t), m.trades[t])
	}
	fmt.Fprintf(w, "# HELP clobber_refusals_total Commands the engine refused, per tenant and error catalog code; %q covers anything outside the catalog.\n", string(codeOther))
	fmt.Fprintf(w, "# TYPE clobber_refusals_total counter\n")
	for _, k := range sortedRefusalKeys(m.refusals) {
		fmt.Fprintf(w, "clobber_refusals_total{tenant=%q,code=%q} %d\n",
			string(k.tenant), string(k.code), m.refusals[k])
	}
	fmt.Fprintf(w, "# HELP clobber_engine_seconds_total Estimated engine time per tenant and command kind, sampled 1 in %d and scaled. A placement signal and a slow-handler signal, never a meter.\n", engineTimeSampleEvery)
	fmt.Fprintf(w, "# TYPE clobber_engine_seconds_total counter\n")
	for _, k := range sortedCmdKeys(m.engineNanos) {
		fmt.Fprintf(w, "clobber_engine_seconds_total{tenant=%q,kind=%q} %g\n",
			string(k.tenant), k.kind.String(), float64(m.engineNanos[k])/1e9)
	}
	fmt.Fprintf(w, "# HELP clobber_http_requests_total HTTP requests handled, per resolved route.\n")
	fmt.Fprintf(w, "# TYPE clobber_http_requests_total counter\n")
	for _, route := range sortedStringKeys(m.httpRequests) {
		fmt.Fprintf(w, "clobber_http_requests_total{route=%q} %d\n", route, m.httpRequests[route])
	}
	fmt.Fprintf(w, "# HELP clobber_http_status_total HTTP requests handled, per status class.\n")
	fmt.Fprintf(w, "# TYPE clobber_http_status_total counter\n")
	for _, class := range sortedStringKeys(m.httpStatus) {
		fmt.Fprintf(w, "clobber_http_status_total{class=%q} %d\n", class, m.httpStatus[class])
	}
	m.mu.Unlock()

	for _, g := range m.gauges {
		fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s gauge\n", g.name, g.help, g.name)
		for _, s := range g.sample() {
			if s.Tenant == "" {
				fmt.Fprintf(w, "%s %g\n", g.name, s.Value)
			} else {
				fmt.Fprintf(w, "%s{tenant=%q} %g\n", g.name, s.Tenant, s.Value)
			}
		}
	}

	for _, h := range m.histograms {
		fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s histogram\n", h.name, h.help, h.name)
		hv := h.sample()
		var cum uint64
		for i, b := range hv.Bounds {
			if i < len(hv.Counts) {
				cum += hv.Counts[i]
			}
			fmt.Fprintf(w, "%s_bucket{le=\"%g\"} %d\n", h.name, b, cum)
		}
		if len(hv.Counts) > len(hv.Bounds) {
			cum += hv.Counts[len(hv.Bounds)]
		}
		fmt.Fprintf(w, "%s_bucket{le=\"+Inf\"} %d\n", h.name, cum)
		fmt.Fprintf(w, "%s_sum %g\n", h.name, hv.Sum)
		fmt.Fprintf(w, "%s_count %d\n", h.name, hv.Count)
	}
}

// Metrics exposes the engine process's counters, for composition to register gauges on.
func (c *Cell) Metrics() *Metrics { return c.metrics }

// MetricsHandler serves GET /metrics for the engine process.
func (c *Cell) MetricsHandler() http.HandlerFunc { return c.metrics.Handler() }

// Metrics exposes the gateway's counters, for the admin surface and for composition to
// register gauges on. In one process (Open) the engine shares this registry.
func (g *Gateway) Metrics() *Metrics { return g.metrics }

// MetricsHandler serves GET /metrics.
func (g *Gateway) MetricsHandler() http.HandlerFunc { return g.metrics.Handler() }

// Handler serves the registry as a Prometheus exposition.
func (m *Metrics) Handler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4")
		m.Render(w)
	}
}

// engineGauges are the gateway's scrape-time samples of the engine: the journal's position and
// the five per tenant gauges. One typed read per gauge per scrape (metrics_wire.go), over the
// boundary, bounded work.
func (g *Gateway) registerEngineGauges() {
	g.metrics.AddGauge("clobber_journal_seq", "Last sequence the journal holds durably.",
		func() []Sample {
			j := g.jr()
			if j == nil {
				return nil
			}
			return []Sample{{Value: float64(j.LastSeq())}}
		})
	// How many tenants this cell holds, which is the number the fleet's ceiling is compared
	// against (CLO-258). Self-serve signup made it a number worth watching: it used to move
	// when an operator decided it should, and now it moves when a stranger signs in.
	//
	// Counted from the resting-orders read, which walks st.Tenants() and emits one sample per
	// tenant whether or not that tenant has an order, so the count is exact. One more read per
	// scrape rather than a new engine query for a number the engine already walks.
	g.metrics.AddGauge("clobber_tenants", "Tenants this cell holds.",
		func() []Sample {
			got, err := g.TenantGauge(TenantGaugeReq{Gauge: GaugeRestingOrders})
			if err != nil {
				return nil
			}
			return []Sample{{Value: float64(len(got.Samples))}}
		})
	g.metrics.AddGauge("clobber_resting_orders", "Orders resting on the books, per tenant.",
		func() []Sample { return g.tenantGauge(GaugeRestingOrders) })
	// Live price levels: the cost driver KNOWN-ISSUES 12 names. Cost per command scales with
	// levels rather than orders, so two tenants with identical order counts can be orders of
	// magnitude apart in what they cost a cell; this is the number that says so.
	g.metrics.AddGauge("clobber_price_levels", "Live price levels across the tenant's books.",
		func() []Sample { return g.tenantGauge(GaugePriceLevels) })
	// The idempotency window's occupancy and the retired order queue: the numbers the 2026-08-28
	// collector incident had to diagnose off a snapshot's size on disk, because nothing published
	// the shape of engine state. All three are cheap reads off state the engine already holds,
	// never a measurement on the command path. See DECISIONS.md, "The idempotency window stops
	// costing the collector".
	g.metrics.AddGauge("clobber_idem_records", "Idempotency keys held in the replay window, per tenant.",
		func() []Sample { return g.tenantGauge(GaugeIdemRecords) })
	g.metrics.AddGauge("clobber_idem_bytes", "Bytes of encoded events held in the idempotency arena's live chunks, per tenant.",
		func() []Sample { return g.tenantGauge(GaugeIdemBytes) })
	g.metrics.AddGauge("clobber_retired_orders", "Finished orders retained in the eviction window, per tenant.",
		func() []Sample { return g.tenantGauge(GaugeRetiredOrders) })
	// The other two caps an environment is admitted against. clobber_resting_orders above was
	// the only one of the three with a reading, so "how close is this tenant to its plan" could
	// be answered for one cap and guessed at for two. That is not an abstraction: on 2026-09-14
	// every environment created before that day was found sitting on Basic, and deciding whether
	// lowering one to its real plan would freeze it needed exactly these two numbers.
	g.metrics.AddGauge("clobber_markets", "Markets the tenant holds, in any status, per tenant.",
		func() []Sample { return g.tenantGauge(GaugeMarkets) })
	g.metrics.AddGauge("clobber_accounts", "End user accounts the tenant holds, per tenant.",
		func() []Sample { return g.tenantGauge(GaugeAccounts) })
	g.registerJournalGauges() // the group commit, measured; see journalgauges.go
}

// tenantGauge is the scrape callback the five engine gauges share: one typed read over the
// boundary, each tenant's count rendered as a sample. A read that fails (no engine right now)
// samples nothing, exactly as the discarded error did before.
func (g *Gateway) tenantGauge(kind GaugeKind) []Sample {
	got, err := g.TenantGauge(TenantGaugeReq{Gauge: kind})
	if err != nil {
		return nil
	}
	var out []Sample
	for _, s := range got.Samples {
		out = append(out, Sample{Tenant: string(s.Tenant), Value: float64(s.Value)})
	}
	return out
}
