package gateway

// New Relic's half of the metrics push. The collector, the delta ledger and the histogram
// accumulator live in datadog.go and are shared; what is here is the four values that differ
// (the URL, the header, the payload shape and the cadence) plus the encoder that turns a
// collected series into New Relic's Metric API shape.

import (
	"encoding/json"
	"strings"
	"time"
)

// newRelicInterval is the push cadence for New Relic, four times Datadog's, and the reason is
// arithmetic rather than taste. Measured on the live intake, a push costs 12,513 bytes, so a
// cell costs 0.54 GB a month here and 2.16 GB at Datadog's 15 seconds. Across twenty cells that
// is the difference between 48 GB of the free tier left over and 16, and the leftover is what a
// load test is paid out of (DECISIONS 2026-08-31, "The ingest budget is a cadence problem").
const newRelicInterval = 60 * time.Second

// NewNewRelic builds the push against New Relic's Metric API. Region is "eu" for the EU data
// centre, anything else (including empty) for the US one; it is fixed when the account is
// created, not later. The key is an ingest licence key, the same one the tracer uses, not a
// user key.
func NewNewRelic(m *Metrics, licenseKey, region string, tags []string) *MetricsPush {
	host := "metric-api.newrelic.com"
	if region == "eu" {
		host = "metric-api.eu.newrelic.com"
	}
	return newPush(m, licenseKey, "https://"+host+"/metric/v1", newRelicInterval, tags)
}

// The Metric API shape: an array of blocks, each a set of metrics under one common attribute
// set. One block is enough here, since every series in a push shares the cell's tags.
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

// encodeNewRelic translates the collected series. The mapping is direct: a count is a count and
// must carry the interval it covers, a gauge is a gauge and must not. The exporter's own tags
// go in the common block instead of onto every metric, which is worth doing rather than tidy:
// with two hundred series in a push, repeating cell and env on each one is the difference
// between a payload and a bill.
//
// The unit is dropped on purpose. The Metric API has no field for it, the names already end in
// _bytes and _seconds, and an extra attribute on every point is a cost the budget notices.
func encodeNewRelic(batch []metricSeries, common []string) ([]byte, error) {
	shared := attrsOf(common, nil)
	metrics := make([]nrMetric, 0, len(batch))
	for _, s := range batch {
		if len(s.Points) == 0 {
			continue
		}
		m := nrMetric{
			Name:       s.Metric,
			Type:       "gauge",
			Value:      s.Points[0].Value,
			Timestamp:  s.Points[0].Timestamp,
			Attributes: attrsOf(s.Tags, shared),
		}
		if s.Type == typeCount {
			m.Type = "count"
			m.IntervalMs = s.Interval * 1000
		}
		metrics = append(metrics, m)
	}
	return json.Marshal([]nrPayload{{Common: nrCommon{Attributes: shared}, Metrics: metrics}})
}

// attrsOf splits k:v tags into attributes, leaving out any pair already carried by shared. A
// tag with no colon is dropped rather than guessed at: every tag this exporter builds has one,
// and a malformed one out of the environment should not become an attribute named after itself.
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
