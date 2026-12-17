package otlp

// The Go runtime family, in two conventions at once, on purpose.
//
// MODERN (go.*) is the current OpenTelemetry semantic convention for Go runtime metrics, read
// from the standard library's runtime/metrics rather than from MemStats: it is what any Go
// service instrumented today publishes, it is what our own dashboards and queries should be
// written against, and it is where this ends up alone once the vendor catches up.
//
// LEGACY (process.runtime.go.*) exists for exactly one reason: New Relic's curated Go runtime
// page reads it. Their documentation is explicit that the page "targets an older version of the
// conventions" and that a Go service has to enable the deprecated set to light it up. That page
// is not ours to write and it is the first place anyone looks at clobberd in APM, so the older
// names ride along until the vendor moves. The day their page reads go.*, delete goRuntimeLegacy
// and its half of the test, and nothing else changes.
//
// Both families report under the instrumentation scope the OpenTelemetry runtime library uses,
// because curated pages are allowed to filter by it and being indistinguishable from the library
// costs one string.
//
// process.runtime.go.gc.pause_ns is deliberately absent: it is a histogram, and a histogram
// encoder for one metric is not worth the wire code. The GC story is told by pause_total_ns as a
// rate, and by go.memory.gc.goal on the modern side.

import (
	"math"
	"runtime"
	"runtime/metrics"
	"time"
)

// RuntimeScope is the instrumentation scope name the OpenTelemetry Go runtime library reports
// under. Ours says the same thing because the data is the same data.
const RuntimeScope = "go.opentelemetry.io/contrib/instrumentation/runtime"

// GoRuntime reads the runtime once and returns both families: the modern convention first, the
// deprecated one the vendor's page still reads after it. start is the process start, which is
// what makes the cumulative sums cumulative FROM something; now stamps the points.
//
// runtime.ReadMemStats stops the world for the duration of the read, tens of microseconds on this
// heap. That is why this is called on the export cadence and never per request.
func GoRuntime(start, now time.Time) []Metric {
	return append(goRuntimeModern(), goRuntimeLegacy(start, now)...)
}

// The runtime/metrics names the modern convention is built from. Read in one pass, because
// runtime/metrics guarantees a consistent snapshot per Read and nine separate reads would not be
// one moment.
var modernSamples = []string{
	"/memory/classes/total:bytes",
	"/memory/classes/heap/released:bytes",
	"/gc/heap/allocs:bytes",
	"/gc/heap/allocs:objects",
	"/gc/heap/goal:bytes",
	"/gc/gogc:percent",
	"/gc/gomemlimit:bytes",
	"/sched/goroutines:goroutines",
	"/sched/gomaxprocs:threads",
}

// supportedModern is the subset this toolchain actually has. runtime/metrics is versioned by the
// Go release, so a name that arrives in a later Go is skipped here rather than published as zero,
// which is the difference between "no reading" and "a reading of nothing".
var supportedModern = func() map[string]bool {
	all := map[string]bool{}
	for _, d := range metrics.All() {
		all[d.Name] = true
	}
	out := map[string]bool{}
	for _, name := range modernSamples {
		if all[name] {
			out[name] = true
		}
	}
	return out
}()

func goRuntimeModern() []Metric {
	samples := make([]metrics.Sample, 0, len(modernSamples))
	for _, name := range modernSamples {
		if supportedModern[name] {
			samples = append(samples, metrics.Sample{Name: name})
		}
	}
	metrics.Read(samples)

	read := map[string]uint64{}
	for _, s := range samples {
		if s.Value.Kind() == metrics.KindUint64 {
			read[s.Name] = s.Value.Uint64()
		}
	}
	have := func(name string) (int64, bool) {
		v, ok := read[name]
		if !ok || v > math.MaxInt64 {
			return 0, false
		}
		return int64(v), true
	}

	out := make([]Metric, 0, len(modernSamples))
	add := func(name, unit string, kind MetricKind, value int64) {
		out = append(out, Metric{Name: name, Unit: unit, Kind: kind, Value: value})
	}

	// go.memory.used is everything the runtime holds minus what it has handed back to the OS,
	// which is the number that answers "how much memory is this process actually using".
	total, okTotal := have("/memory/classes/total:bytes")
	released, okReleased := have("/memory/classes/heap/released:bytes")
	if okTotal && okReleased {
		add("go.memory.used", "By", MetricUpDown, total-released)
	}
	// Only when a limit exists, which is what the convention says. GOMEMLIMIT unset reads as
	// MaxInt64 and is not a limit, it is the absence of one.
	if limit, ok := have("/gc/gomemlimit:bytes"); ok && limit != math.MaxInt64 {
		add("go.memory.limit", "By", MetricUpDown, limit)
	}
	if v, ok := have("/gc/heap/allocs:bytes"); ok {
		add("go.memory.allocated", "By", MetricSum, v)
	}
	if v, ok := have("/gc/heap/allocs:objects"); ok {
		add("go.memory.allocations", "{allocation}", MetricSum, v)
	}
	if v, ok := have("/gc/heap/goal:bytes"); ok {
		add("go.memory.gc.goal", "By", MetricUpDown, v)
	}
	if v, ok := have("/sched/goroutines:goroutines"); ok {
		add("go.goroutine.count", "{goroutine}", MetricUpDown, v)
	}
	if v, ok := have("/sched/gomaxprocs:threads"); ok {
		add("go.processor.limit", "{thread}", MetricUpDown, v)
	}
	if v, ok := have("/gc/gogc:percent"); ok {
		add("go.config.gogc", "%", MetricUpDown, v)
	}
	return out
}

// goRuntimeLegacy is the deprecated convention, name for name and instrument for instrument from
// the OpenTelemetry runtime library's own source. It is a contract with a page we do not own, so
// nothing here is a judgement call: a counter published as a gauge charts as a staircase instead
// of a rate, and a renamed metric is a page that quietly goes blank.
func goRuntimeLegacy(start, now time.Time) []Metric {
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)

	uptimeMS := now.Sub(start).Milliseconds()
	if uptimeMS < 0 {
		uptimeMS = 0
	}

	return []Metric{
		{Name: "runtime.uptime", Unit: "ms", Kind: MetricSum, Value: uptimeMS},

		{Name: "process.runtime.go.goroutines", Kind: MetricUpDown, Value: int64(runtime.NumGoroutine())},
		{Name: "process.runtime.go.cgo.calls", Kind: MetricUpDown, Value: runtime.NumCgoCall()},

		{Name: "process.runtime.go.mem.heap_alloc", Unit: "By", Kind: MetricUpDown, Value: int64(ms.HeapAlloc)},
		{Name: "process.runtime.go.mem.heap_idle", Unit: "By", Kind: MetricUpDown, Value: int64(ms.HeapIdle)},
		{Name: "process.runtime.go.mem.heap_inuse", Unit: "By", Kind: MetricUpDown, Value: int64(ms.HeapInuse)},
		{Name: "process.runtime.go.mem.heap_objects", Kind: MetricUpDown, Value: int64(ms.HeapObjects)},
		{Name: "process.runtime.go.mem.heap_released", Unit: "By", Kind: MetricUpDown, Value: int64(ms.HeapReleased)},
		{Name: "process.runtime.go.mem.heap_sys", Unit: "By", Kind: MetricUpDown, Value: int64(ms.HeapSys)},
		{Name: "process.runtime.go.mem.live_objects", Kind: MetricUpDown, Value: int64(ms.Mallocs - ms.Frees)},

		{Name: "process.runtime.go.mem.lookups", Kind: MetricSum, Value: int64(ms.Lookups)},
		{Name: "process.runtime.go.gc.count", Kind: MetricSum, Value: int64(ms.NumGC)},
		{Name: "process.runtime.go.gc.pause_total_ns", Unit: "ns", Kind: MetricSum, Value: int64(ms.PauseTotalNs)},
	}
}
