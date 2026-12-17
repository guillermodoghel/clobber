package main

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestParseStages(t *testing.T) {
	got, err := parseStages(" 30, 60,120 ")
	if err != nil || len(got) != 3 || got[0] != 30 || got[2] != 120 {
		t.Fatalf("parse: %v %v", got, err)
	}
	for _, bad := range []string{"", "0", "-5", "x", "10,,-1"} {
		if _, err := parseStages(bad); err == nil {
			t.Fatalf("%q must be refused", bad)
		}
	}
}

func TestPercentileByNearestRank(t *testing.T) {
	var durs []time.Duration
	for i := 1; i <= 100; i++ {
		durs = append(durs, time.Duration(i)*time.Millisecond)
	}
	if p := percentile(durs, 0.50); p != 50*time.Millisecond {
		t.Fatalf("p50 = %v", p)
	}
	if p := percentile(durs, 0.99); p != 99*time.Millisecond {
		t.Fatalf("p99 = %v", p)
	}
	if p := percentile(nil, 0.99); p != 0 {
		t.Fatalf("empty p99 = %v", p)
	}
}

// A fake cell: accepts everything, rests every order, and can be told to answer 503 or stall.
func fakeCell(fail *atomic.Bool, delay *atomic.Int64) *httptest.Server {
	var orders atomic.Uint64
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if d := delay.Load(); d > 0 {
			time.Sleep(time.Duration(d))
		}
		if fail.Load() && strings.HasPrefix(r.URL.Path, "/v1/orders") {
			w.WriteHeader(503)
			w.Write([]byte(`{"error":{"code":"internal"}}`))
			return
		}
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/orders":
			n := orders.Add(1)
			w.WriteHeader(201)
			json.NewEncoder(w).Encode(map[string]any{"id": "ord_" + itoa(n), "status": "open"})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/accounts":
			w.WriteHeader(201)
			w.Write([]byte(`{"id":"acc_1"}`))
		case r.Method == http.MethodPost:
			w.WriteHeader(201)
			w.Write([]byte(`{}`))
		case r.Method == http.MethodDelete:
			w.WriteHeader(200)
			w.Write([]byte(`{}`))
		default:
			w.WriteHeader(200)
			w.Write([]byte(`{"bids":[],"asks":[]}`))
		}
	}))
}

func itoa(n uint64) string {
	if n == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}

func appendFile(t *testing.T, path, content string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(content); err != nil {
		t.Fatal(err)
	}
}

func baseConfig(url string) config {
	return config{
		url: url, keys: []string{"k1", "k2"}, stages: []float64{200}, stageDur: 700 * time.Millisecond,
		pause: 0, workers: 2, market: "LOAD-YES", currency: "USDC", bankroll: "100",
		p99Abort: time.Second, errAbort: 0.02, profile: "ramp",
	}
}

func TestARunPacesTheRateAndReportsAStage(t *testing.T) {
	var fail atomic.Bool
	var delay atomic.Int64
	srv := fakeCell(&fail, &delay)
	defer srv.Close()
	var out strings.Builder
	cfg := baseConfig(srv.URL)
	if err := run(context.Background(), cfg, &out); err != nil {
		t.Fatal(err)
	}
	text := out.String()
	if !strings.Contains(text, "bootstrap: LOAD-YES USDC, 2 accounts") {
		t.Fatalf("no bootstrap line:\n%s", text)
	}
	var r stageReport
	line := text[strings.Index(text, "RESULT ")+len("RESULT "):]
	line = line[:strings.Index(line, "\n")]
	if err := json.Unmarshal([]byte(line), &r); err != nil {
		t.Fatalf("result line: %v\n%s", err, text)
	}
	// 200 req/s for 0.7 s is about 140 requests; the pacing must land near it, never far over.
	if r.Sent < 80 || r.Sent > 170 {
		t.Fatalf("sent %d, pacing is off: %s", r.Sent, line)
	}
	if r.OK != r.Sent || r.Server5xx != 0 || r.Transport != 0 || r.Aborted != "" {
		t.Fatalf("a healthy fake must be all ok: %s", line)
	}
	if !strings.Contains(text, "DONE all stages") {
		t.Fatalf("no DONE:\n%s", text)
	}
}

func TestServerErrorsAbortTheRunWithTheReason(t *testing.T) {
	var fail atomic.Bool
	var delay atomic.Int64
	srv := fakeCell(&fail, &delay)
	defer srv.Close()
	fail.Store(true)
	var out strings.Builder
	cfg := baseConfig(srv.URL)
	cfg.stageDur = 12 * time.Second // long enough for one 10 s watch tick
	cfg.stages = []float64{50, 100}
	// bootstrap must still succeed: the fake only fails order paths.
	done := make(chan error, 1)
	go func() { done <- run(context.Background(), cfg, &out) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the run did not abort on a wall of 503s")
	}
	text := out.String()
	if !strings.Contains(text, "ABORT stage 1: error share") {
		t.Fatalf("expected an abort on the error share:\n%s", text)
	}
	if strings.Contains(text, "stage 2:") {
		t.Fatal("an aborted run must not start the next stage")
	}
}

func TestASignalStopsTheRunCleanly(t *testing.T) {
	var fail atomic.Bool
	var delay atomic.Int64
	srv := fakeCell(&fail, &delay)
	defer srv.Close()
	var out strings.Builder
	cfg := baseConfig(srv.URL)
	cfg.stageDur = 30 * time.Second
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- run(ctx, cfg, &out) }()
	time.Sleep(300 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cancel did not stop the run")
	}
	if !strings.Contains(out.String(), "STOPPED by signal") {
		t.Fatalf("expected the stop line:\n%s", out.String())
	}
}

func TestPickRespectsTheWeights(t *testing.T) {
	mix := profiles["api"]
	rng := rand.New(rand.NewPCG(1, 2))
	counts := map[string]int{}
	for i := 0; i < 20000; i++ {
		counts[pick(mix, rng)]++
	}
	if counts["POST /v1/orders"] < 7000 || counts["POST /v1/orders"] > 9000 {
		t.Fatalf("place should be about 40%% of the api mix, got %d of 20000", counts["POST /v1/orders"])
	}
	if counts["POST /v1/orders/cancel_all"] == 0 || counts["GET /v1/markets"] == 0 {
		t.Fatalf("every op in the mix must be drawn: %v", counts)
	}
	for _, o := range mix {
		if counts[o.name] == 0 {
			t.Fatalf("%s never drawn", o.name)
		}
	}
}

func TestTheAPIProfileReportsPerEndpoint(t *testing.T) {
	var fail atomic.Bool
	var delay atomic.Int64
	srv := fakeCell(&fail, &delay)
	defer srv.Close()
	var out strings.Builder
	cfg := baseConfig(srv.URL)
	cfg.profile = "api"
	cfg.stages = []float64{300}
	cfg.stageDur = time.Second
	if err := run(context.Background(), cfg, &out); err != nil {
		t.Fatal(err)
	}
	text := out.String()
	line := text[strings.Index(text, "RESULT ")+len("RESULT "):]
	line = line[:strings.Index(line, "\n")]
	var r stageReport
	if err := json.Unmarshal([]byte(line), &r); err != nil {
		t.Fatalf("result: %v\n%s", err, text)
	}
	if r.Server5xx != 0 || r.Transport != 0 || r.Aborted != "" {
		t.Fatalf("a healthy fake must be all ok: %s", line)
	}
	if len(r.Endpoints) < 6 {
		t.Fatalf("the api profile should exercise many endpoints in a second at 300 req/s, got %v", r.Endpoints)
	}
	if e, ok := r.Endpoints["POST /v1/orders"]; !ok || e.N == 0 || e.P50ms <= 0 {
		t.Fatalf("per-endpoint stats for orders: %+v", r.Endpoints)
	}
}

// -idem puts a fresh key on every POST and on nothing else: the window measurement (CLO-66)
// needs every order to land in the tenant's 24 hour window the way a real client's would, and a
// repeated key would replay one ack instead of placing a second order.
func TestIdemPutsAFreshKeyOnEveryPostOnly(t *testing.T) {
	var mu sync.Mutex
	seen := map[string][]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen[r.Method] = append(seen[r.Method], r.Header.Get("Idempotency-Key"))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	c := newClient(srv.URL, "ck_test_key", 2, true)
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		if err := c.do(ctx, http.MethodPost, "/v1/orders", "acc", map[string]string{"a": "b"}, nil); err != nil {
			t.Fatalf("post %d: %v", i, err)
		}
	}
	if err := c.do(ctx, http.MethodGet, "/v1/markets", "", nil, nil); err != nil {
		t.Fatalf("get: %v", err)
	}
	if err := c.do(ctx, http.MethodDelete, "/v1/orders/x", "acc", nil, nil); err != nil {
		t.Fatalf("delete: %v", err)
	}

	// The control: without -idem a POST carries nothing. Sent before the lock below, since the
	// handler needs it to record the request.
	off := newClient(srv.URL, "ck_test_key", 2, false)
	if err := off.do(ctx, http.MethodPost, "/v1/orders", "acc", map[string]string{"a": "b"}, nil); err != nil {
		t.Fatalf("post without -idem: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	keys := seen[http.MethodPost][:3]
	if len(seen[http.MethodPost]) != 4 {
		t.Fatalf("saw %d posts, want 4", len(seen[http.MethodPost]))
	}
	uniq := map[string]bool{}
	for _, k := range keys {
		if !strings.HasPrefix(k, "load_") || len(k) != len("load_")+32 {
			t.Fatalf("post carried key %q, want load_ plus 32 hex", k)
		}
		uniq[k] = true
	}
	if len(uniq) != 3 {
		t.Fatalf("keys repeat across posts: %v", keys)
	}
	for _, m := range []string{http.MethodGet, http.MethodDelete} {
		for _, k := range seen[m] {
			if k != "" {
				t.Fatalf("%s carried an Idempotency-Key %q, want none", m, k)
			}
		}
	}

	if k := seen[http.MethodPost][3]; k != "" {
		t.Fatalf("without -idem a post carried %q, want none", k)
	}
}

// The event-file parser (CLO-158): well-formed pairs, a malformed line, an unterminated start.

func TestParseEventLineParsesStartAndEndAndRejectsMalformed(t *testing.T) {
	kind, ms, label, ok := parseEventLine("start 1000 engine-handover-1")
	if !ok || kind != "start" || ms != 1000 || label != "engine-handover-1" {
		t.Fatalf("start line: kind=%q ms=%d label=%q ok=%v", kind, ms, label, ok)
	}
	kind, ms, label, ok = parseEventLine("end 2000 engine-handover-1")
	if !ok || kind != "end" || ms != 2000 || label != "engine-handover-1" {
		t.Fatalf("end line: kind=%q ms=%d label=%q ok=%v", kind, ms, label, ok)
	}
	for _, bad := range []string{"", "start", "start abc label", "bogus 100 label", "start 100 label extra", "start 100"} {
		if _, _, _, ok := parseEventLine(bad); ok {
			t.Fatalf("%q must be refused", bad)
		}
	}
}

func TestHandleLineWarnsOnMalformedLineAndUnmatchedEnd(t *testing.T) {
	var out strings.Builder
	tracker := newEventTracker()
	recorder := newEventRecorder()
	handleLine("not a valid event line", tracker, recorder, &out)
	if !strings.Contains(out.String(), `WARN event-file: malformed line: "not a valid event line"`) {
		t.Fatalf("expected a malformed line warning: %s", out.String())
	}
	out.Reset()
	handleLine("end 500 nosuchlabel", tracker, recorder, &out)
	if !strings.Contains(out.String(), `WARN event-file: end "nosuchlabel" with no matching start`) {
		t.Fatalf("expected an unmatched end warning: %s", out.String())
	}
}

func TestFlushOpenReportsAnUnterminatedStartAsOpen(t *testing.T) {
	var out strings.Builder
	tracker := newEventTracker()
	recorder := newEventRecorder()
	tracker.open["dangling"] = time.Now().Add(-time.Second).UnixMilli()
	flushOpen(tracker, recorder, &out)
	text := out.String()
	if !strings.HasPrefix(text, "EVENT dangling ") || !strings.Contains(text, "(open)") {
		t.Fatalf("expected an open EVENT line: %s", text)
	}
}

// The window arithmetic (CLO-158): a hand built set of request records in, the expected EVENT
// line out.

func TestEventWindowArithmeticAndFormat(t *testing.T) {
	base := time.UnixMilli(1_000_000_000)
	inWindow := []eventRecord{
		{t: base.Add(1 * time.Second), s: sample{d: 10 * time.Millisecond, out: outOK}},
		{t: base.Add(2 * time.Second), s: sample{d: 20 * time.Millisecond, out: outOK}},
		{t: base.Add(3 * time.Second), s: sample{d: 3 * time.Second, out: outRefused, code: "market_halted"}},
		{t: base.Add(4 * time.Second), s: sample{d: 5 * time.Millisecond, out: outRateLimited}},
		{t: base.Add(5 * time.Second), s: sample{d: 500 * time.Millisecond, out: outServer}},
		{t: base.Add(6 * time.Second), s: sample{d: 1 * time.Millisecond, out: outTransport}},
	}
	// eventRecorder.window must exclude a record outside [start, end].
	r := newEventRecorder()
	for _, rec := range inWindow {
		r.add(rec.t, rec.s)
	}
	r.add(base.Add(20*time.Second), sample{d: time.Millisecond, out: outOK})
	startMs := base.Add(1 * time.Second).UnixMilli()
	endMs := base.Add(6 * time.Second).UnixMilli()
	got := r.window(base.Add(1*time.Second), base.Add(6*time.Second))
	if len(got) != len(inWindow) {
		t.Fatalf("window returned %d records, want %d (must exclude the one at t+20s)", len(got), len(inWindow))
	}

	stats := computeEventWindow(got)
	if stats.requests != 6 || stats.ok2xx != 2 || stats.err4xx != 1 || stats.err5xx != 1 ||
		stats.transport != 1 || stats.rl429 != 1 || stats.marketHalted != 1 || stats.heldOver2s != 1 {
		t.Fatalf("stats: %+v", stats)
	}

	line := formatEventLine("dep-1", startMs, endMs, stats, false)
	want := fmt.Sprintf("EVENT dep-1 %d..%d requests=6 2xx=2 4xx=1 5xx=1 transport=1 market_halted=1 429=1 p99_ms=%.1f max_ms=%.1f held_over_2s=1",
		startMs, endMs, stats.p99ms, stats.maxMs)
	if line != want {
		t.Fatalf("line = %q, want %q", line, want)
	}
	if strings.Contains(line, "(open)") {
		t.Fatalf("a completed pair must not be marked open: %s", line)
	}

	openLine := formatEventLine("dep-1", startMs, endMs, stats, true)
	if !strings.HasSuffix(openLine, "(open)") {
		t.Fatalf("an unterminated start must be marked open: %s", openLine)
	}
}

// The VOID threshold (CLO-158): a fabricated CPU reading above and below 60% of the generator's
// own cores.

func TestVoidPrefixThreshold(t *testing.T) {
	if p, void := voidPrefix(59.9); void || p != "" {
		t.Fatalf("59.9%% of cores must not be void: prefix=%q void=%v", p, void)
	}
	if p, void := voidPrefix(60.0); void || p != "" {
		t.Fatalf("exactly 60%% must not be void (the rule is \"above 60%%\"): prefix=%q void=%v", p, void)
	}
	if p, void := voidPrefix(60.1); !void || p != "VOID " {
		t.Fatalf("60.1%% of cores must be void: prefix=%q void=%v", p, void)
	}
}

// gencpu must be a real /proc/stat busy-percent between two jiffy snapshots, not load/vCPUs:
// a pair of fabricated snapshots either side of a 10 s window, one clearly under the VOID
// threshold, one clearly over, and one where idle accounts for the whole delta.
func TestCPUBusyPercentFromProcStatDeltasDrivesTheVoidThreshold(t *testing.T) {
	prev := cpuStat{idle: 1000, total: 5000}

	under := cpuStat{idle: 1500, total: 6000} // 1000 total jiffies elapsed, 500 of them idle
	if pct := cpuBusyPercent(prev, under); pct != 50 {
		t.Fatalf("under case: got %.1f%%, want 50%%", pct)
	}
	if _, void := voidPrefix(cpuBusyPercent(prev, under)); void {
		t.Fatalf("50%% busy must not be void")
	}

	over := cpuStat{idle: 1150, total: 6000} // 1000 total jiffies elapsed, 150 of them idle
	if pct := cpuBusyPercent(prev, over); pct != 85 {
		t.Fatalf("over case: got %.1f%%, want 85%%", pct)
	}
	if _, void := voidPrefix(cpuBusyPercent(prev, over)); !void {
		t.Fatalf("85%% busy must be void")
	}

	allIdle := cpuStat{idle: 2000, total: 6000} // idle delta equals the whole total delta
	if pct := cpuBusyPercent(prev, allIdle); pct != 0 {
		t.Fatalf("all-idle case: got %.1f%%, want 0%%", pct)
	}
	if _, void := voidPrefix(cpuBusyPercent(prev, allIdle)); void {
		t.Fatalf("0%% busy must not be void")
	}
}

// cpuSampler reports 0 on its first call (nothing to delta against yet), then a real delta on
// the next call once it has a previous snapshot; the sample method itself reads the live
// /proc/stat, so this only exercises the "have a previous sample" bookkeeping directly.
func TestCPUSamplerReportsZeroBeforeItHasAPreviousSample(t *testing.T) {
	var s cpuSampler
	if s.have {
		t.Fatal("a fresh sampler must not think it has a previous sample")
	}
}

// The markets/accounts spread (CLO-158): N distinct markets/accounts over M requests, and N=1
// unchanged.

func TestMarketSymbolAndAccountRefSpreadAndDefaultUnchanged(t *testing.T) {
	if s := marketSymbol("LOAD-YES", 3, 1); s != "LOAD-YES" {
		t.Fatalf("-markets 1 must leave the symbol unchanged: %q", s)
	}
	if r := accountRef(2, 5, 1); r != "load-02" {
		t.Fatalf("-accounts 1 must leave the reference unchanged: %q", r)
	}
	markets := map[string]bool{}
	for i := 0; i < 5; i++ {
		markets[marketSymbol("LOAD-YES", i, 5)] = true
	}
	if len(markets) != 5 {
		t.Fatalf("expected 5 distinct market symbols, got %v", markets)
	}
	refs := map[string]bool{}
	for i := 0; i < 4; i++ {
		refs[accountRef(1, i, 4)] = true
	}
	if len(refs) != 4 {
		t.Fatalf("expected 4 distinct account references, got %v", refs)
	}
}

func TestRunSpreadsOrdersAcrossMarkets(t *testing.T) {
	var mu sync.Mutex
	marketsSeen := map[string]bool{}
	var orders atomic.Uint64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/orders":
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			marketsSeen[body["market"]] = true
			mu.Unlock()
			n := orders.Add(1)
			w.WriteHeader(201)
			json.NewEncoder(w).Encode(map[string]any{"id": "ord_" + itoa(n), "status": "open"})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/accounts":
			w.WriteHeader(201)
			w.Write([]byte(`{"id":"acc_1"}`))
		case r.Method == http.MethodPost:
			w.WriteHeader(201)
			w.Write([]byte(`{}`))
		case r.Method == http.MethodDelete:
			w.WriteHeader(200)
			w.Write([]byte(`{}`))
		default:
			w.WriteHeader(200)
			w.Write([]byte(`{"bids":[],"asks":[]}`))
		}
	}))
	defer srv.Close()
	var out strings.Builder
	cfg := baseConfig(srv.URL)
	cfg.workers = 4
	cfg.stages = []float64{300}
	cfg.stageDur = time.Second
	cfg.markets = 3
	if err := run(context.Background(), cfg, &out); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(marketsSeen) < 2 {
		t.Fatalf("expected orders spread across multiple markets, saw only %v", marketsSeen)
	}
	if !strings.Contains(out.String(), "bootstrap: 3 markets (LOAD-YES base)") {
		t.Fatalf("expected the multi-market bootstrap line:\n%s", out.String())
	}
}

func TestTailEventsFollowsAFileAppendedLiveAndFlushesOnStop(t *testing.T) {
	path := t.TempDir() + "/events.log"
	if err := os.WriteFile(path, []byte("start 1000 dep-1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	recorder := newEventRecorder()
	recorder.add(time.UnixMilli(1500), sample{d: time.Millisecond, out: outOK})
	var out strings.Builder
	sw := &syncWriter{w: &out}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		tailEvents(ctx, path, recorder, sw)
	}()

	// give the first poll a chance to pick up the start line, then append a bad line and an end.
	time.Sleep(1200 * time.Millisecond)
	appendFile(t, path, "not an event line\n")
	appendFile(t, path, "end 2000 dep-1\n")
	time.Sleep(1200 * time.Millisecond)
	cancel()
	<-done

	text := out.String()
	if !strings.Contains(text, "WARN event-file: malformed line") {
		t.Fatalf("expected the malformed line to be warned about:\n%s", text)
	}
	if !strings.Contains(text, "EVENT dep-1 1000..2000 requests=1 2xx=1") {
		t.Fatalf("expected the completed pair's EVENT line:\n%s", text)
	}
}

// The regression behind CLO-184: N keys on N tickers created in the same instant fired N
// requests at once every N/target seconds, and the cell's cost of draining that burst read as a
// cost per key (400 keys at 100 req/s: p50 336 ms through the router, where 4 keys cost 7 ms).
// The tickers are phased now. This holds a run with many keys to a stream: every stage request's
// arrival at a fake cell goes into a 10 ms bin, and a bin that holds a burst's worth fails it.
func TestManyKeysArriveAsAStreamNotABurst(t *testing.T) {
	var mu sync.Mutex
	var arrivals []time.Time
	var orders atomic.Uint64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/v1/orders") || strings.HasSuffix(r.URL.Path, "/book") {
			mu.Lock()
			arrivals = append(arrivals, time.Now())
			mu.Unlock()
		}
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/orders":
			w.WriteHeader(201)
			json.NewEncoder(w).Encode(map[string]any{"id": "ord_" + itoa(orders.Add(1)), "status": "open"})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/accounts":
			w.WriteHeader(201)
			w.Write([]byte(`{"id":"acc_1"}`))
		default:
			w.WriteHeader(200)
			w.Write([]byte(`{}`))
		}
	}))
	defer srv.Close()

	// 40 keys at 400 req/s is 10 req/s per key: a 100 ms period per ticker, and a burst of 40
	// every 100 ms if the phases collapse. A stream puts about 4 requests in each 10 ms bin.
	const keys, target = 40, 400.0
	cfg := baseConfig(srv.URL)
	cfg.keys = nil
	for i := 0; i < keys; i++ {
		cfg.keys = append(cfg.keys, fmt.Sprintf("k%02d", i))
	}
	cfg.stages, cfg.stageDur, cfg.workers = []float64{target}, time.Second, 1
	var out strings.Builder
	if err := run(context.Background(), cfg, &out); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(arrivals) < 200 {
		t.Fatalf("only %d stage requests in a second at %.0f req/s:\n%s", len(arrivals), target, out.String())
	}
	bins := map[int64]int{}
	start := arrivals[0]
	for _, at := range arrivals {
		bins[int64(at.Sub(start)/(10*time.Millisecond))]++
	}
	widest := 0
	for _, n := range bins {
		if n > widest {
			widest = n
		}
	}
	if widest > 16 {
		t.Fatalf("%d of %d requests landed in one 10 ms bin; a stream puts about 4 there:\n%s", widest, len(arrivals), out.String())
	}
}
