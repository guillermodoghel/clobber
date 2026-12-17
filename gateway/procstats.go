package gateway

import (
	"os"
	"runtime"
	"strconv"
	"strings"
	"syscall"
)

// Process and host gauges for the admin /metrics, the M5.4 "process" row. The staff fleet view
// and the OOM postmortems both need the same numbers: what the process holds, what the box has
// left, and whether swap is absorbing anything. Everything here is sampled at scrape time; the
// hot path never sees it.
//
// The host samplers read /proc, so on non-Linux builds (a laptop running tests) they emit
// nothing rather than a guess: a metric that is absent reads as "not measured here", a zero
// would read as a fact.

// registerProcessGauges wires the samplers onto a cell's metrics. Called once at composition.
// RegisterProcessGauges puts this process's own CPU, goroutine and heap readings on m. The
// compositions call it once per registry: Open for the one-process cell, cmd/clobberd for
// each half of a split one.
func RegisterProcessGauges(m *Metrics) { registerProcessGauges(m) }

func registerProcessGauges(m *Metrics) {
	// Cumulative CPU seconds, user plus system, from getrusage. A gauge in exposition type
	// because the renderer samples at scrape, but semantically a total: two scrapes bracket a
	// window and the delta over the wall time is the process's CPU utilization.
	m.AddGauge("clobber_process_cpu_seconds",
		"Cumulative process CPU seconds, user plus system. Rate it across two scrapes for utilization.",
		func() []Sample {
			var ru syscall.Rusage
			if err := syscall.Getrusage(syscall.RUSAGE_SELF, &ru); err != nil {
				return nil
			}
			secs := float64(ru.Utime.Sec) + float64(ru.Utime.Usec)/1e6 +
				float64(ru.Stime.Sec) + float64(ru.Stime.Usec)/1e6
			return []Sample{{Value: secs}}
		})
	m.AddGauge("clobber_process_goroutines",
		"Goroutines alive in the cell process.",
		func() []Sample {
			return []Sample{{Value: float64(runtime.NumGoroutine())}}
		})
	// HeapAlloc rather than Sys: the number that grows when state grows, which is the number
	// the idempotency OOMs would have shown climbing for days.
	m.AddGauge("clobber_process_heap_bytes",
		"Live heap bytes (runtime HeapAlloc): the engine state plus everything around it.",
		func() []Sample {
			var ms runtime.MemStats
			runtime.ReadMemStats(&ms)
			return []Sample{{Value: float64(ms.HeapAlloc)}}
		})
	m.AddGauge("clobber_process_rss_bytes",
		"Resident set size of the cell process. Linux only; absent means not measured.",
		func() []Sample {
			rss, ok := readRSSBytes()
			if !ok {
				return nil
			}
			return []Sample{{Value: rss}}
		})
	m.AddGauge("clobber_host_memory_total_bytes",
		"Host memory total, from /proc/meminfo. Linux only.",
		meminfoSampler("MemTotal:"))
	m.AddGauge("clobber_host_memory_available_bytes",
		"Host memory available before reclaim hurts, from /proc/meminfo. Linux only.",
		meminfoSampler("MemAvailable:"))
	m.AddGauge("clobber_host_swap_total_bytes",
		"Host swap total, from /proc/meminfo. Linux only.",
		meminfoSampler("SwapTotal:"))
	m.AddGauge("clobber_host_swap_free_bytes",
		"Host swap free, from /proc/meminfo. Total minus free is what the box is paging.",
		meminfoSampler("SwapFree:"))
	m.AddGauge("clobber_host_load1",
		"Host one minute load average, from /proc/loadavg. Linux only.",
		func() []Sample {
			b, err := os.ReadFile("/proc/loadavg")
			if err != nil {
				return nil
			}
			fields := strings.Fields(string(b))
			if len(fields) == 0 {
				return nil
			}
			v, err := strconv.ParseFloat(fields[0], 64)
			if err != nil {
				return nil
			}
			return []Sample{{Value: v}}
		})
}

// hostMemoryHeadroomBytes is the capacity reading /healthz and clobber_capacity_memory_headroom_bytes
// share: host memory available before reclaim hurts, minus this process's own resident floor, so
// the number answers "how much room is left before reclaim comes for THIS process" rather than
// the raw host figure clobber_host_memory_available_bytes already publishes on its own. It reuses
// the two samplers above, meminfoSampler("MemAvailable:") and readRSSBytes, rather than reading
// /proc a third time; false (never a fabricated zero) whenever either underlying read is
// unavailable, the same Linux-only rule every host gauge in this file keeps.
func hostMemoryHeadroomBytes() (uint64, bool) {
	avail := meminfoSampler("MemAvailable:")()
	if len(avail) == 0 {
		return 0, false
	}
	rss, ok := readRSSBytes()
	if !ok {
		return 0, false
	}
	a := avail[0].Value
	if a < rss {
		return 0, true
	}
	return uint64(a - rss), true
}

// readRSSBytes reads the resident page count from /proc/self/statm. The second field is
// resident pages; pages times the page size is bytes.
func readRSSBytes() (float64, bool) {
	b, err := os.ReadFile("/proc/self/statm")
	if err != nil {
		return 0, false
	}
	fields := strings.Fields(string(b))
	if len(fields) < 2 {
		return 0, false
	}
	pages, err := strconv.ParseFloat(fields[1], 64)
	if err != nil {
		return 0, false
	}
	return pages * float64(os.Getpagesize()), true
}

// meminfoSampler samples one /proc/meminfo row. The values there are kB (kibibytes, despite
// the label); the sampler converts to bytes so every memory gauge speaks one unit.
func meminfoSampler(key string) func() []Sample {
	return func() []Sample {
		b, err := os.ReadFile("/proc/meminfo")
		if err != nil {
			return nil
		}
		for _, line := range strings.Split(string(b), "\n") {
			if !strings.HasPrefix(line, key) {
				continue
			}
			fields := strings.Fields(line[len(key):])
			if len(fields) == 0 {
				return nil
			}
			kb, err := strconv.ParseFloat(fields[0], 64)
			if err != nil {
				return nil
			}
			return []Sample{{Value: kb * 1024}}
		}
		return nil
	}
}
