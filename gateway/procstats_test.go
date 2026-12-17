package gateway

import (
	"bytes"
	"runtime"
	"strings"
	"testing"
)

// The portable process gauges must render with real values on every platform; the /proc host
// gauges must render on Linux and be ABSENT elsewhere, never zero, because an absent metric
// reads as "not measured here" and a zero would read as a fact. Samples are matched on line
// prefix: the HELP and TYPE lines always render, only a sample line proves a measurement.
func TestProcessGaugesRender(t *testing.T) {
	m := newMetrics()
	registerProcessGauges(m)
	var buf bytes.Buffer
	m.Render(&buf)

	samples := map[string]string{}
	for _, line := range strings.Split(buf.String(), "\n") {
		if strings.HasPrefix(line, "#") {
			continue
		}
		if name, value, ok := strings.Cut(line, " "); ok {
			samples[name] = value
		}
	}

	for _, name := range []string{
		"clobber_process_cpu_seconds",
		"clobber_process_goroutines",
		"clobber_process_heap_bytes",
	} {
		if _, ok := samples[name]; !ok {
			t.Errorf("metrics output is missing a %s sample", name)
		}
	}

	hostGauges := []string{
		"clobber_process_rss_bytes",
		"clobber_host_memory_total_bytes",
		"clobber_host_memory_available_bytes",
		"clobber_host_swap_total_bytes",
		"clobber_host_swap_free_bytes",
		"clobber_host_load1",
	}
	for _, name := range hostGauges {
		_, got := samples[name]
		if runtime.GOOS == "linux" && !got {
			t.Errorf("on linux, metrics output is missing a %s sample", name)
		}
		if runtime.GOOS != "linux" && got {
			t.Errorf("on %s, %s should be absent, not guessed", runtime.GOOS, name)
		}
	}

	// A sanity floor on the portable values: a test process has at least one goroutine and a
	// nonzero heap. Read the rendered samples rather than re-sampling, so the assertion covers
	// the render path too.
	if samples["clobber_process_goroutines"] == "0" {
		t.Errorf("goroutines rendered as 0")
	}
	if samples["clobber_process_heap_bytes"] == "0" {
		t.Errorf("heap bytes rendered as 0")
	}
}
