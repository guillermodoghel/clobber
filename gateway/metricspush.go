package gateway

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/clobberhq/clobber/internal/clog"
	"github.com/clobberhq/clobber/internal/useragent"
)

// Datadog export. The cell already renders its own metrics in the Prometheus text format
// (metrics.go); this file pushes that same reading to New Relic's Metric API on a cadence, from
// inside the process, so a small box carries no agent. The Datadog Agent wants 150 to 300 MiB
// resident, which on the 1 GiB sandbox is the next OOM; this exporter costs one goroutine, one
// HTTP request every interval, and the stdlib. Nothing here touches the hot path: it reads the
// exposition the way a scraper would and never blocks a command.
//
// Translation follows what Datadog's own OpenMetrics check would do, so the metric names read
// the same to anyone who knows both conventions:
//
//	clobber_commands_total{tenant,kind}  counter    -> clobber.commands.count (count, delta per interval, tags tenant:x kind:place_order)
//	clobber_refusals_total{tenant,code}  counter    -> clobber.refusals.count (count, delta per interval, tags tenant:x code:insufficient_balance)
//	clobber_journal_seq                  gauge      -> clobber.journal_seq (gauge)
//	clobber_ack_seconds                  histogram  -> clobber.ack_seconds.count / .sum (count, deltas)
//	                                                   clobber.ack_seconds.bucket (count, tag upper_bound:<le>)
//	                                                   clobber.ack_seconds.avg / .p99 (gauge, over the interval)
//
// Every label becomes a tag, and the delta bookkeeping keys on the full tag set, so a labelled
// counter ships one independent series per label combination. Nothing in this file enumerates
// labels: the cardinality decision lives where the labels are set, in metrics.go.
//
// Counters ship as the delta since the previous push, which is what Datadog's count type
// means, so as_rate() in a query gives commands per second directly. Summing a labelled counter
// over its label (sum:clobber.commands.count{tenant:x}) gives back the per tenant total the
// unlabelled series used to carry, so a query written before the labels existed still reads
// true. The first push after a start carries gauges only: there is no previous reading to diff
// against, and a lifetime total submitted as a count would draw a spike the size of the cell's
// history.
//
// Two readings are derived because the exposition types them as gauges while they are
// semantically totals: clobber.process_cpu_percent (CPU seconds diffed over wall time, the
// same arithmetic the operator admin does) and clobber.host_swap_used_bytes (total minus
// free, the number the OOM postmortems asked for).

// datadogInterval is the push cadence. Datadog's native resolution is 10 to 15 seconds; more
// often buys nothing, less often smears the rates.
const datadogInterval = 15 * time.Second

// datadogTimeout bounds one push. A slow Datadog must never pile up requests.
const datadogTimeout = 10 * time.Second

// Metric intake types. The numbers are historical, from Datadog's v2 series API that this
// collector was first written against; the New Relic encoder maps them onto its own names.
const (
	typeCount = 1
	typeGauge = 3
)

// Datadog pushes a cell's metrics to Datadog. Build with NewDatadog at composition, then Run
// once the listeners are up.
type MetricsPush struct {
	metrics *Metrics
	apiKey  string
	tags    []string

	// Endpoint is the series intake URL, derived from the site by NewDatadog; tests point it
	// at a local server.
	Endpoint string
	// Interval between pushes; datadogInterval unless a test shortens it.
	Interval time.Duration
	// Client performs the pushes. Defaults to one with datadogTimeout.
	Client *http.Client
	// Log receives one line per state change (first failure, every Nth, recovery). The zero
	// value is a working no-op.
	Log clog.Logger
	// Now is the clock; tests fix it.
	Now func() time.Time

	// prev holds the previous push's counter readings by series key, for the deltas. prevAt is
	// when they were read, for the CPU percent derivation.
	prev   map[string]float64
	prevAt time.Time

	mu          sync.Mutex
	lastPush    time.Time // zero until the first accepted push
	failures    uint64    // lifetime count of refused or failed pushes
	consecutive int       // failures since the last success, for the gauges
	fails       clog.Streak
}

// NewDatadog builds the exporter and registers its two status gauges on the metrics it reads
// (clobber_newrelic_last_push_unix, clobber_newrelic_push_failures), so the operator admin can
// tell "configured and shipping" from "configured and failing" off the same /metrics. Site is
// the Datadog site (datadoghq.com, datadoghq.eu, us5.datadoghq.com, ...); empty means the
// default US site. Tags ride on every series; the caller passes cell:<id> at least.
// newPush builds the push: the collector, the delta ledger, the clock and the two status gauges
// (clobber_newrelic_last_push_unix, clobber_newrelic_push_failures), so the operator admin can
// tell "configured and shipping" from "configured and failing" off the same /metrics. Tags ride
// on every series; the caller passes cell:<id> at least.
func newPush(m *Metrics, apiKey, endpoint string, interval time.Duration, tags []string) *MetricsPush {
	d := &MetricsPush{
		metrics:  m,
		apiKey:   apiKey,
		tags:     append([]string(nil), tags...),
		Endpoint: endpoint,
		Interval: interval,
		Client:   &http.Client{Timeout: datadogTimeout},
		Now:      time.Now,
		prev:     make(map[string]float64),
	}
	sort.Strings(d.tags)
	// The streak reads the same clock the push does, through the field rather than a copy of
	// it, so a test that freezes time freezes the failure spacing with it.
	d.fails.Clock = func() time.Time { return d.Now() }
	m.AddGauge("clobber_newrelic_last_push_unix",
		"Unix time of the last push the intake accepted; 0 until the first one.",
		func() []Sample {
			d.mu.Lock()
			defer d.mu.Unlock()
			if d.lastPush.IsZero() {
				return []Sample{{Value: 0}}
			}
			return []Sample{{Value: float64(d.lastPush.Unix())}}
		})
	m.AddGauge("clobber_newrelic_push_failures",
		"Pushes the intake refused or that failed to reach it, lifetime.",
		func() []Sample {
			d.mu.Lock()
			defer d.mu.Unlock()
			return []Sample{{Value: float64(d.failures)}}
		})
	return d
}

// Run pushes on the interval until ctx ends. The first push happens immediately, so a fresh
// cell shows up in Datadog within seconds of starting rather than one interval later.
func (d *MetricsPush) Run(ctx context.Context) {
	t := time.NewTicker(d.Interval)
	defer t.Stop()
	for {
		d.push(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// push is one cycle: read, translate, send, account. It never returns an error to Run, since
// there is nothing Run could do with one; the log and the failure gauge carry the news.
func (d *MetricsPush) push(ctx context.Context) {
	now := d.Now()
	series := d.collect(now)
	if len(series) == 0 {
		return
	}
	err := d.send(ctx, series)
	d.mu.Lock()
	defer d.mu.Unlock()
	if err == nil {
		if n, since, ok := d.fails.Recovered(); ok {
			d.Log.Info().Int("failed_pushes", n).Float64("failing_for_ms", clog.MS(since)).
				Msg("✅ newrelic: export recovered")
		}
		d.consecutive = 0
		d.lastPush = now
		return
	}
	d.failures++
	d.consecutive++
	// The hand rolled version of this counted pushes ("every first and every tenth"), which
	// makes the volume a function of the cadence rather than of time, and never said how long
	// the export had been down. clog.Streak is the same idea with both fixed, and it is the
	// vocabulary every other loop in the process now uses.
	if rep := d.fails.Fail(err.Error()); rep.Say {
		d.Log.At(rep.Level).Int("consecutive_failures", rep.N).
			Float64("failing_for_ms", clog.MS(rep.Since)).Err(err).
			Msg("❌ newrelic: push failed")
	}
}

// Push is one cycle, for tests and for anyone who wants to drive the cadence themselves.
func (d *MetricsPush) Push(ctx context.Context) { d.push(ctx) }

// metricSeries is one series in the v2 intake payload.
type metricSeries struct {
	Metric   string        `json:"metric"`
	Type     int           `json:"type"`
	Points   []metricPoint `json:"points"`
	Interval int64         `json:"interval,omitempty"`
	Tags     []string      `json:"tags,omitempty"`
	Unit     string        `json:"unit,omitempty"`
}

type metricPoint struct {
	Timestamp int64   `json:"timestamp"`
	Value     float64 `json:"value"`
}

// send posts one payload. Anything but 202 is a failure, with the start of the body in the
// error so an invalid key reads as such in the log.
func (d *MetricsPush) send(ctx context.Context, series []metricSeries) error {
	body, err := encodeNewRelic(series, d.tags)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.Endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Api-Key", d.apiKey)
	useragent.Set(req)
	res, err := d.Client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusAccepted {
		snippet, _ := io.ReadAll(io.LimitReader(res.Body, 200))
		return fmt.Errorf("newrelic answered %d: %s", res.StatusCode, strings.TrimSpace(string(snippet)))
	}
	return nil
}

// histAcc gathers one histogram's interval deltas, keyed by its non-le labels, for the
// derived average and p99.
type histAcc struct {
	name    string // the Datadog base name, e.g. clobber.ack_seconds
	tags    []string
	buckets []struct{ le, cum float64 }
	sum     float64
	count   float64
	sumOK   bool
	countOK bool
}

// collect renders the exposition and translates it. Counter deltas are against the previous
// collect; the previous readings advance whether or not the send succeeds, because a delta
// re-sent over a doubled interval would draw a rate twice the truth, and a gap is honest.
func (d *MetricsPush) collect(now time.Time) []metricSeries {
	var buf bytes.Buffer
	d.metrics.Render(&buf)
	families, samples := parseExposition(buf.String())

	ts := now.Unix()
	interval := int64(d.Interval / time.Second)
	next := make(map[string]float64, len(d.prev))
	var out []metricSeries
	hists := make(map[string]*histAcc)
	var histOrder []string
	var swapTotal, swapFree float64
	var swapTotalOK, swapFreeOK bool

	// delta looks up the previous reading for a counter-like sample and records the current
	// one for the next cycle. ok is false on the first sight of a series and on a reset.
	delta := func(key string, v float64) (float64, bool) {
		next[key] = v
		p, ok := d.prev[key]
		if !ok || v < p {
			return 0, false
		}
		return v - p, true
	}

	for _, s := range samples {
		if strings.HasPrefix(s.name, "clobber_newrelic_") {
			continue // the exporter's own status, meaningful on /metrics, noise in the intake
		}
		if math.IsNaN(s.value) || math.IsInf(s.value, 0) {
			continue // Datadog refuses the whole payload over one non-finite point
		}
		tags := d.tagsFor(s.labels, "le")
		key := s.name + "|" + strings.Join(tags, ",")
		family, kind := s.name, families[s.name]
		if kind == "" {
			// Histogram children carry a suffix the TYPE line does not.
			for _, suffix := range []string{"_bucket", "_sum", "_count"} {
				if base := strings.TrimSuffix(s.name, suffix); base != s.name && families[base] == "histogram" {
					family, kind = base, "histogram"
					break
				}
			}
		}
		switch kind {
		case "counter":
			v, ok := delta(key, s.value)
			if !ok {
				continue
			}
			out = append(out, metricSeries{
				Metric: ddCounterName(family), Type: typeCount, Interval: interval,
				Points: []metricPoint{{ts, v}}, Tags: tags,
			})
		case "histogram":
			hkey := family + "|" + strings.Join(tags, ",")
			h := hists[hkey]
			if h == nil {
				h = &histAcc{name: ddName(family), tags: tags}
				hists[hkey] = h
				histOrder = append(histOrder, hkey)
			}
			switch {
			case strings.HasSuffix(s.name, "_bucket"):
				le, err := strconv.ParseFloat(s.labels["le"], 64)
				if err != nil {
					continue
				}
				bkey := key + "|le=" + s.labels["le"]
				v, ok := delta(bkey, s.value)
				if !ok {
					continue
				}
				h.buckets = append(h.buckets, struct{ le, cum float64 }{le, v})
				out = append(out, metricSeries{
					Metric: h.name + ".bucket", Type: typeCount, Interval: interval,
					Points: []metricPoint{{ts, v}},
					Tags:   append(append([]string(nil), tags...), "upper_bound:"+s.labels["le"]),
				})
			case strings.HasSuffix(s.name, "_sum"):
				v, ok := delta(key, s.value)
				if !ok {
					continue
				}
				h.sum, h.sumOK = v, true
				out = append(out, metricSeries{
					Metric: h.name + ".sum", Type: typeCount, Interval: interval,
					Points: []metricPoint{{ts, v}}, Tags: tags,
				})
			case strings.HasSuffix(s.name, "_count"):
				v, ok := delta(key, s.value)
				if !ok {
					continue
				}
				h.count, h.countOK = v, true
				out = append(out, metricSeries{
					Metric: h.name + ".count", Type: typeCount, Interval: interval,
					Points: []metricPoint{{ts, v}}, Tags: tags,
				})
			}
		default: // gauge, or untyped: ship the reading as it stands
			out = append(out, metricSeries{
				Metric: ddName(s.name), Type: typeGauge,
				Points: []metricPoint{{ts, s.value}}, Tags: tags,
			})
			switch s.name {
			case "clobber_process_cpu_seconds":
				// Cumulative CPU over wall time between two collects: utilization of one
				// core, in percent, the number the operator admin shows.
				if v, ok := delta(key, s.value); ok && !d.prevAt.IsZero() {
					if wall := now.Sub(d.prevAt).Seconds(); wall > 0 {
						out = append(out, metricSeries{
							Metric: "clobber.process_cpu_percent", Type: typeGauge,
							Points: []metricPoint{{ts, v / wall * 100}}, Tags: tags, Unit: "percent",
						})
					}
				}
			case "clobber_host_swap_total_bytes":
				swapTotal, swapTotalOK = s.value, true
			case "clobber_host_swap_free_bytes":
				swapFree, swapFreeOK = s.value, true
			}
		}
	}

	// The derived histogram readings: the interval's average and the bucket bound that covers
	// 99% of it. The p99 is an upper bound by construction (the honest reading of buckets);
	// when only +Inf covers, there is no finite bound to report and nothing ships.
	for _, hkey := range histOrder {
		h := hists[hkey]
		if !h.sumOK || !h.countOK || h.count <= 0 {
			continue
		}
		out = append(out, metricSeries{
			Metric: h.name + ".avg", Type: typeGauge,
			Points: []metricPoint{{ts, h.sum / h.count}}, Tags: h.tags,
		})
		sort.Slice(h.buckets, func(i, j int) bool { return h.buckets[i].le < h.buckets[j].le })
		for _, b := range h.buckets {
			if b.cum >= 0.99*h.count {
				if !math.IsInf(b.le, 0) {
					out = append(out, metricSeries{
						Metric: h.name + ".p99", Type: typeGauge,
						Points: []metricPoint{{ts, b.le}}, Tags: h.tags,
					})
				}
				break
			}
		}
	}
	if swapTotalOK && swapFreeOK {
		out = append(out, metricSeries{
			Metric: "clobber.host_swap_used_bytes", Type: typeGauge,
			Points: []metricPoint{{ts, swapTotal - swapFree}}, Tags: d.tags, Unit: "byte",
		})
	}

	d.prev = next
	d.prevAt = now
	return out
}

// tagsFor merges the exporter's tags with a sample's labels, skipping the named label
// (le, which becomes upper_bound on bucket series instead). Sorted, so series keys are stable.
func (d *MetricsPush) tagsFor(labels map[string]string, skip string) []string {
	tags := append([]string(nil), d.tags...)
	for k, v := range labels {
		if k == skip {
			continue
		}
		tags = append(tags, k+":"+v)
	}
	sort.Strings(tags)
	return tags
}

// ddName maps a Prometheus name to the dotted namespace the intake and the dashboards use:
// clobber_x_y becomes clobber.x_y, the rest of the name intact so it reads the same in both.
func ddName(prom string) string {
	return "clobber." + strings.TrimPrefix(prom, "clobber_")
}

// ddCounterName drops the Prometheus _total convention and adds the .count one the
// dashboards query.
func ddCounterName(prom string) string {
	return ddName(strings.TrimSuffix(prom, "_total")) + ".count"
}

// promSample is one line of the exposition.
type promSample struct {
	name   string
	labels map[string]string
	value  float64
}

// parseExposition reads the text format Render writes: the TYPE lines into families (name to
// type) and every sample line into samples, in order. Lines it does not understand are
// skipped rather than fatal; the exposition is this process's own output, but a translator
// that panics on its own metrics is worse than one that drops a line.
func parseExposition(text string) (families map[string]string, samples []promSample) {
	families = make(map[string]string)
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "#") {
			fields := strings.Fields(line)
			if len(fields) == 4 && fields[1] == "TYPE" {
				families[fields[2]] = fields[3]
			}
			continue
		}
		sp := strings.LastIndexByte(line, ' ')
		if sp < 0 {
			continue
		}
		value, err := strconv.ParseFloat(line[sp+1:], 64)
		if err != nil {
			continue
		}
		head := line[:sp]
		s := promSample{value: value, labels: map[string]string{}}
		if brace := strings.IndexByte(head, '{'); brace >= 0 {
			if !strings.HasSuffix(head, "}") {
				continue
			}
			s.name = head[:brace]
			if !parseLabels(head[brace+1:len(head)-1], s.labels) {
				continue
			}
		} else {
			s.name = head
		}
		samples = append(samples, s)
	}
	return families, samples
}

// parseLabels reads k="v",k2="v2" with the exposition's escapes (\\, \", \n) into into.
func parseLabels(body string, into map[string]string) bool {
	i := 0
	for i < len(body) {
		eq := strings.IndexByte(body[i:], '=')
		if eq < 0 {
			return false
		}
		key := strings.TrimSpace(body[i : i+eq])
		i += eq + 1
		if i >= len(body) || body[i] != '"' {
			return false
		}
		i++
		var val strings.Builder
		closed := false
		for i < len(body) {
			c := body[i]
			if c == '\\' && i+1 < len(body) {
				switch body[i+1] {
				case 'n':
					val.WriteByte('\n')
				default:
					val.WriteByte(body[i+1])
				}
				i += 2
				continue
			}
			if c == '"' {
				closed = true
				i++
				break
			}
			val.WriteByte(c)
			i++
		}
		if !closed {
			return false
		}
		into[key] = val.String()
		if i < len(body) && body[i] == ',' {
			i++
		}
	}
	return true
}
