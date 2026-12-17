package otlp

// OTLP metrics, on the same wire and into the same intake as the spans next door.
//
// Why this exists when the cell already pushes metrics: the metrics push (gateway/metricspush.go)
// speaks New Relic's own Metric API and its numbers land as plain dimensional metrics with a
// `cell` tag. That is the right home for `clobber_*`, and the wrong home for anything the vendor's
// curated pages read, because those pages find their data through the OpenTelemetry SERVICE entity,
// and an entity is synthesised from OTLP resource attributes. Sending the Go runtime family here,
// with the identical resource the spans carry, is what puts it on the entity that already exists
// rather than beside it.
//
// The encoder is the OTLP/JSON mapping, hand written for the same reason the span encoder is: the
// intake answers 200 to exactly this, and an SDK would cost more than the two hundred lines it
// would save. Only what the runtime family needs is here: number data points as sums, monotonic
// or not, plus gauges. No histograms, no exemplars, no delta temporality.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/clobberhq/clobber/internal/useragent"
)

// MetricKind is which OTLP shape a Metric takes on the wire. It mirrors the instrument the
// OpenTelemetry Go runtime library uses for each reading, because New Relic's Go runtime page is
// written against that library's output and a counter read as a gauge charts differently.
type MetricKind int

const (
	// MetricSum is a monotonic cumulative counter: uptime, GC cycles, pointer lookups.
	MetricSum MetricKind = iota
	// MetricUpDown is a cumulative sum that can fall: goroutines, heap bytes, live objects.
	MetricUpDown
	// MetricGauge is an instantaneous reading with no accumulation behind it.
	MetricGauge
	// MetricHistogram is a bucketed distribution, which is the only shape the vendor's APM
	// experience accepts for a latency: its charts are percentiles, and a percentile cannot be
	// recovered from a sum and a count.
	MetricHistogram
)

// Histogram is the payload of a MetricHistogram: cumulative bucket counts under Bounds, plus the
// sum and the total count. len(Buckets) is len(Bounds)+1, the last one being everything above the
// highest bound, which is the OTLP shape and also the one gateway/metrics.go already uses.
type Histogram struct {
	Count   uint64
	Sum     float64
	Bounds  []float64
	Buckets []uint64
}

// Metric is one reading. Int64 only: everything the runtime reports is a count or a byte size,
// and the engine's no-floats rule is a good habit to keep even out here where it does not bind.
type Metric struct {
	Name  string
	Unit  string // UCUM, as OTLP wants it: "By" for bytes, "ms", "ns", "s", "" for a plain count
	Kind  MetricKind
	Value int64
	Attrs []Attr
	// Hist carries the distribution when Kind is MetricHistogram, and is nil otherwise.
	Hist *Histogram
}

// The OTLP/JSON shapes for metrics. Int64s are decimal strings, as in the span mapping.

type jsonMetricsPayload struct {
	ResourceMetrics []jsonResourceMetrics `json:"resourceMetrics"`
}

type jsonResourceMetrics struct {
	Resource     jsonResource       `json:"resource"`
	ScopeMetrics []jsonScopeMetrics `json:"scopeMetrics"`
}

type jsonScopeMetrics struct {
	Scope   jsonScope    `json:"scope"`
	Metrics []jsonMetric `json:"metrics"`
}

type jsonMetric struct {
	Name      string         `json:"name"`
	Unit      string         `json:"unit,omitempty"`
	Sum       *jsonSum       `json:"sum,omitempty"`
	Gauge     *jsonPoints    `json:"gauge,omitempty"`
	Histogram *jsonHistogram `json:"histogram,omitempty"`
}

type jsonHistogram struct {
	DataPoints             []jsonHistPoint `json:"dataPoints"`
	AggregationTemporality int             `json:"aggregationTemporality"`
}

type jsonHistPoint struct {
	Attributes        []jsonKV  `json:"attributes,omitempty"`
	StartTimeUnixNano string    `json:"startTimeUnixNano"`
	TimeUnixNano      string    `json:"timeUnixNano"`
	Count             string    `json:"count"`
	Sum               float64   `json:"sum"`
	BucketCounts      []string  `json:"bucketCounts"`
	ExplicitBounds    []float64 `json:"explicitBounds"`
}

type jsonSum struct {
	DataPoints             []jsonNumberPoint `json:"dataPoints"`
	AggregationTemporality int               `json:"aggregationTemporality"`
	IsMonotonic            bool              `json:"isMonotonic"`
}

type jsonPoints struct {
	DataPoints []jsonNumberPoint `json:"dataPoints"`
}

type jsonNumberPoint struct {
	Attributes        []jsonKV `json:"attributes,omitempty"`
	StartTimeUnixNano string   `json:"startTimeUnixNano,omitempty"`
	TimeUnixNano      string   `json:"timeUnixNano"`
	AsInt             string   `json:"asInt"`
}

// aggregationTemporalityCumulative is OTLP's enum value 2. Everything here is cumulative since
// the process started, which is what start is for: a counter with no start time is a counter the
// backend cannot tell apart from a reset.
const aggregationTemporalityCumulative = 2

// EncodeMetrics writes one resourceMetrics block: one resource, one scope, every metric under it.
// scope is the instrumentation scope name (otel.library.name on the way out); empty means the
// package default, which is what everything that is not a copied convention should use.
func EncodeMetrics(resource []Attr, scope string, start, now time.Time, metrics []Metric) ([]byte, error) {
	if scope == "" {
		scope = "clobber"
	}
	startNano := strconv.FormatInt(start.UnixNano(), 10)
	nowNano := strconv.FormatInt(now.UnixNano(), 10)

	out := make([]jsonMetric, 0, len(metrics))
	for _, m := range metrics {
		point := jsonNumberPoint{
			Attributes:   kvs(m.Attrs),
			TimeUnixNano: nowNano,
			AsInt:        strconv.FormatInt(m.Value, 10),
		}
		jm := jsonMetric{Name: m.Name, Unit: m.Unit}
		switch m.Kind {
		case MetricHistogram:
			if m.Hist == nil {
				continue // a histogram with no distribution is not a reading, it is a bug
			}
			buckets := make([]string, len(m.Hist.Buckets))
			for i, c := range m.Hist.Buckets {
				buckets[i] = strconv.FormatUint(c, 10)
			}
			jm.Histogram = &jsonHistogram{
				AggregationTemporality: aggregationTemporalityCumulative,
				DataPoints: []jsonHistPoint{{
					Attributes:        kvs(m.Attrs),
					StartTimeUnixNano: startNano,
					TimeUnixNano:      nowNano,
					Count:             strconv.FormatUint(m.Hist.Count, 10),
					Sum:               m.Hist.Sum,
					BucketCounts:      buckets,
					ExplicitBounds:    m.Hist.Bounds,
				}},
			}
		case MetricGauge:
			jm.Gauge = &jsonPoints{DataPoints: []jsonNumberPoint{point}}
		default:
			// A cumulative sum carries the instant the accumulation began.
			point.StartTimeUnixNano = startNano
			jm.Sum = &jsonSum{
				DataPoints:             []jsonNumberPoint{point},
				AggregationTemporality: aggregationTemporalityCumulative,
				IsMonotonic:            m.Kind == MetricSum,
			}
		}
		out = append(out, jm)
	}

	return json.Marshal(jsonMetricsPayload{ResourceMetrics: []jsonResourceMetrics{{
		Resource:     jsonResource{Attributes: kvs(resource)},
		ScopeMetrics: []jsonScopeMetrics{{Scope: jsonScope{Name: scope}, Metrics: out}},
	}}})
}

// PostMetrics sends one reading of every metric, synchronously. Unlike spans there is no queue
// and no batching: this is called on a cadence measured in tens of seconds with a dozen points,
// so a failure is worth returning to the caller rather than counting silently, and a slow intake
// delays nothing but the next reading.
func (e *Exporter) PostMetrics(ctx context.Context, scope string, start, now time.Time, metrics []Metric) error {
	if len(metrics) == 0 {
		return nil
	}
	body, err := EncodeMetrics(e.resource, scope, start, now, metrics)
	if err != nil {
		return fmt.Errorf("encoding: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.MetricsEndpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("api-key", e.apiKey)
	useragent.Set(req)
	resp, err := e.Client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("newrelic answered %d", resp.StatusCode)
	}
	return nil
}
