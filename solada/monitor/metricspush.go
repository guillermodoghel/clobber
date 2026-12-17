package monitor

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
)

// The Datadog export, mirroring gateway/datadog.go line for line where it can.
// The cell taught this shape and an operator should not have to learn a second
// one: one goroutine, one HTTP request every interval, the stdlib and nothing
// else, because the box this runs on has a gigabyte of RAM and an OOM history
// and the Datadog Agent alone wants 150 to 300 MiB of it.
//
// Counters ship as the delta since the previous push, which is what Datadog's
// count type means, so as_rate() in a query gives swaps per second directly.
// The first push after a start carries gauges only: there is no previous
// reading to diff against, and a lifetime total submitted as a count would draw
// a spike the size of the daemon's history.

// pushInterval is the push cadence, matching the cell's: at 60 seconds the whole fleet fits in
// New Relic's free tier, which is the constraint that picked it (DECISIONS 2026-08-31, "The
// ingest budget is a cadence problem"). The old comment about Datadog's native resolution is 10 to 15
// seconds; more often buys nothing, less often smears the rates. Collection is
// slower than this on purpose (see DefaultCollectEvery): between collections a
// push repeats the last reading, which is what a gauge means.
const pushInterval = 60 * time.Second

// datadogTimeout bounds one push. A slow Datadog must never pile up requests.
const datadogTimeout = 10 * time.Second

// datadogLogEvery spaces the failure log lines: one at the first failure, then
// one every this many consecutive failures, then one on recovery. A Datadog
// outage must not fill a 1 GiB box's log at four lines a minute.
const datadogLogEvery = 20

// Datadog metric intake types, from the v2 series API.
const (
	typeCount = 1
	typeGauge = 3
)

// Datadog pushes a corridor's readings to Datadog.
type MetricsPush struct {
	mon        *Monitor
	licenseKey string
	tags       []string

	// Endpoint is the Metric API URL, derived from the region by NewNewRelic;
	// tests point it at a local server.
	Endpoint string
	// Interval between pushes; pushInterval unless a test shortens it.
	Interval time.Duration
	// Client performs the pushes. Defaults to one with datadogTimeout.
	Client *http.Client
	// Logf receives one line per state change (first failure, every Nth,
	// recovery).
	Logf func(format string, args ...any)
	// Now is the clock; tests fix it.
	Now func() time.Time

	// prev holds the previous push's counter readings by series key, for the
	// deltas.
	prev map[string]float64

	mu          sync.Mutex
	lastPush    time.Time // zero until the first accepted push
	failures    uint64    // lifetime count of refused or failed pushes
	consecutive int       // failures since the last success, for the log spacing
}

// NewNewRelic builds the exporter, or returns nil when licenseKey is empty: off
// means off, no goroutine and no request, and the /metrics path still carries
// every number for whoever wants it free. Site is the Datadog site
// (datadoghq.com, datadoghq.eu, ...); empty means the default US site. Tags
// ride on every series on top of the corridor tag the readings already carry.
func NewNewRelic(m *Monitor, licenseKey, region string, tags []string) *MetricsPush {
	if m == nil || licenseKey == "" {
		return nil
	}
	d := &MetricsPush{
		mon:        m,
		licenseKey: licenseKey,
		tags:       append([]string(nil), tags...),
		Endpoint:   "https://" + metricHost(region) + "/metric/v1",
		Interval:   pushInterval,
		Client:     &http.Client{Timeout: datadogTimeout},
		Now:        time.Now,
		prev:       make(map[string]float64),
	}
	sort.Strings(d.tags)
	// The monitor renders the exporter's own status on /metrics, so "configured
	// and shipping" reads differently from "configured and failing" without a
	// Datadog account to check it in.
	m.push = d
	return d
}

// Run pushes on the interval until ctx ends. The first push happens
// immediately, so a fresh corridor shows up in Datadog within seconds of
// starting rather than one interval later.
func (d *MetricsPush) Run(ctx context.Context) {
	if d == nil {
		return
	}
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

// Push is one cycle, for tests and for anyone who wants to drive the cadence
// themselves.
func (d *MetricsPush) Push(ctx context.Context) { d.push(ctx) }

// push is one cycle: read, translate, send, account. It never returns an error
// to Run, since there is nothing Run could do with one; the log and the failure
// gauge carry the news.
func (d *MetricsPush) push(ctx context.Context) {
	now := d.Now()
	series := d.collect(ctx, now)
	if len(series) == 0 {
		return
	}
	err := d.send(ctx, series)
	d.mu.Lock()
	defer d.mu.Unlock()
	if err == nil {
		if d.consecutive > 0 {
			d.logf("datadog: export recovered after %d failed pushes", d.consecutive)
		}
		d.consecutive = 0
		d.lastPush = now
		return
	}
	d.failures++
	d.consecutive++
	if d.consecutive == 1 || d.consecutive%datadogLogEvery == 0 {
		d.logf("datadog: push failed (%d in a row): %v", d.consecutive, err)
	}
}

// status is what /metrics reports about the export itself.
func (d *MetricsPush) status() (lastPush time.Time, failures uint64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.lastPush, d.failures
}

func (d *MetricsPush) logf(format string, args ...any) {
	if d.Logf != nil {
		d.Logf(format, args...)
	}
}

// metricSeries is one series in the v2 intake payload.
type metricSeries struct {
	Metric   string        `json:"metric"`
	Type     int           `json:"type"`
	Points   []metricPoint `json:"points"`
	Interval int64         `json:"interval,omitempty"`
	Tags     []string      `json:"tags,omitempty"`
}

type metricPoint struct {
	Timestamp int64   `json:"timestamp"`
	Value     float64 `json:"value"`
}

// collect translates the monitor's readings into the intake payload. Counter
// deltas are against the previous collect; the previous readings advance
// whether or not the send succeeds, because a delta re-sent over a doubled
// interval would draw a rate twice the truth, and a gap is honest.
func (d *MetricsPush) collect(ctx context.Context, now time.Time) []metricSeries {
	ts := now.Unix()
	interval := int64(d.Interval / time.Second)
	next := make(map[string]float64, len(d.prev))
	var out []metricSeries

	for _, s := range d.mon.readings(ctx) {
		if math.IsNaN(s.value) || math.IsInf(s.value, 0) {
			continue // Datadog refuses the whole payload over one non-finite point
		}
		tags := d.tagsFor(s.tags)
		key := s.name + "|" + strings.Join(tags, ",")
		if s.kind == kindCounter {
			next[key] = s.value
			prev, ok := d.prev[key]
			if !ok || s.value < prev {
				// First sight, or a reset: no honest delta to report.
				continue
			}
			out = append(out, metricSeries{
				Metric: ddName(s), Type: typeCount, Interval: interval,
				Points: []metricPoint{{ts, s.value - prev}}, Tags: tags,
			})
			continue
		}
		out = append(out, metricSeries{
			Metric: ddName(s), Type: typeGauge,
			Points: []metricPoint{{ts, s.value}}, Tags: tags,
		})
	}

	d.prev = next
	return out
}

// tagsFor merges the exporter's own tags with a series' tags, sorted, so series
// keys are stable.
func (d *MetricsPush) tagsFor(tags []string) []string {
	out := make([]string, 0, len(tags)+len(d.tags))
	out = append(out, tags...)
	out = append(out, d.tags...)
	sort.Strings(out)
	return out
}

// send posts one payload. Anything but 202 is a failure, with the start of the
// body in the error so an invalid key reads as such in the log.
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
	req.Header.Set("Api-Key", d.licenseKey)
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

// metricHost picks the data centre. Region is "eu" for the EU one, anything else for the US.
func metricHost(region string) string {
	if region == "eu" {
		return "metric-api.eu.newrelic.com"
	}
	return "metric-api.newrelic.com"
}

// The Metric API shape, the same one the cell's exporter builds: one block of metrics under a
// common attribute set, so the corridor's own tags are not repeated on every point.
type nrPayload struct {
	Common  nrCommon   `json:"common,omitempty"`
	Metrics []nrMetric `json:"metrics"`
}

type nrCommon struct {
	Attributes map[string]string `json:"attributes,omitempty"`
}

type nrMetric struct {
	Name       string            `json:"name"`
	Type       string            `json:"type"`
	Value      float64           `json:"value"`
	Timestamp  int64             `json:"timestamp"`
	IntervalMs int64             `json:"interval.ms,omitempty"`
	Attributes map[string]string `json:"attributes,omitempty"`
}

func encodeNewRelic(batch []metricSeries, common []string) ([]byte, error) {
	shared := attrsOf(common, nil)
	metrics := make([]nrMetric, 0, len(batch))
	for _, s := range batch {
		if len(s.Points) == 0 {
			continue
		}
		m := nrMetric{Name: s.Metric, Type: "gauge", Value: s.Points[0].Value,
			Timestamp: s.Points[0].Timestamp, Attributes: attrsOf(s.Tags, shared)}
		if s.Type == typeCount {
			m.Type = "count"
			m.IntervalMs = s.Interval * 1000
		}
		metrics = append(metrics, m)
	}
	return json.Marshal([]nrPayload{{Common: nrCommon{Attributes: shared}, Metrics: metrics}})
}

// attrsOf splits k:v tags into attributes, leaving out any pair shared already carries.
func attrsOf(tags []string, shared map[string]string) map[string]string {
	attrs := make(map[string]string, len(tags))
	for _, t := range tags {
		k, v, ok := strings.Cut(t, ":")
		if !ok {
			continue
		}
		if sv, dup := shared[k]; dup && sv == v {
			continue
		}
		attrs[k] = v
	}
	if len(attrs) == 0 {
		return nil
	}
	return attrs
}
