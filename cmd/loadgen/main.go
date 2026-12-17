// Command loadgen is the end to end HTTP load generator for the M1 gate measurement: real
// clobberd, real sockets, real journal fsyncs, measured from the client side of the wire.
//
// It speaks only the documented API. Setup creates one binary market and a set of funded
// accounts through the same endpoints a customer would use; the load phase is a closed loop of
// POST /v1/orders per worker (or a paced open-ish loop with -rate), and the report is the latency
// distribution of complete request round trips, send to response fully read.
//
// Two flows, named the same way difftest/perf_test.go names them, so the numbers line up with the
// engine-only and journal-only measurements:
//
//	matching   buys at 0.50 to 0.53, sells at 0.47 to 0.50, alternating: the ranges overlap, so
//	           orders cross, fill, retire, and the book stays shallow. This is the flow the gate
//	           quotes.
//	nocross    buys at 0.21 to 0.30, sells at 0.70 to 0.79: nothing ever matches, every order
//	           rests, the book grows for the whole run. Honest ceiling for pure insertion.
//
// Orders deliberately carry no Idempotency-Key: the header is optional per the gateway (an empty
// key is a plain submit), and a unique key per order would grow the tenant's idempotency state for
// the whole 24h window during a long campaign, which is not what this tool is measuring.
//
// The run needs the edge rate limiter out of the way: start clobberd with -rate-limit 0, or the
// default 100 req/s per key throttles every level above conc 1.
package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"os"
	"runtime"
	"runtime/debug"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type config struct {
	url      string
	key      string
	accounts int
	conc     []int
	duration time.Duration
	rate     int
	workers  int
	flow     string
}

func main() {
	var cfg config
	var concList string
	flag.StringVar(&cfg.url, "url", "http://127.0.0.1:8080", "base URL of the clobberd gateway")
	flag.StringVar(&cfg.key, "key", "", "admin API key (the line clobberd -bootstrap prints)")
	flag.IntVar(&cfg.accounts, "accounts", 8, "accounts to create and fund; workers share them round robin")
	flag.StringVar(&concList, "conc", "1,8,32,64", "comma list of concurrency levels for closed loop mode")
	flag.DurationVar(&cfg.duration, "duration", 20*time.Second, "measured duration per level")
	flag.IntVar(&cfg.rate, "rate", 0, "paced mode: fixed target orders/s instead of the closed loop levels")
	flag.IntVar(&cfg.workers, "rate-workers", 16, "workers serving the paced rate (paced mode only)")
	flag.StringVar(&cfg.flow, "flow", "matching", "order flow: matching or nocross")
	flag.Parse()

	if cfg.key == "" {
		fatalf("loadgen: -key is required (capture the line clobberd -bootstrap prints)")
	}
	if cfg.flow != "matching" && cfg.flow != "nocross" {
		fatalf("loadgen: -flow must be matching or nocross, not %q", cfg.flow)
	}
	for _, part := range strings.Split(concList, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		n, err := strconv.Atoi(part)
		if err != nil || n < 1 {
			fatalf("loadgen: bad -conc entry %q", part)
		}
		cfg.conc = append(cfg.conc, n)
	}
	if len(cfg.conc) == 0 && cfg.rate == 0 {
		fatalf("loadgen: nothing to run: empty -conc and no -rate")
	}

	setup := newClient()
	configureCurrency(&cfg, setup)
	marketID, symbol := createMarket(&cfg, setup)
	accts := createAccounts(&cfg, setup)

	fmt.Printf("=== loadgen: flow=%s accounts=%d duration=%v url=%s ===\n",
		cfg.flow, cfg.accounts, cfg.duration, cfg.url)
	fmt.Printf("market %s (%s), %d accounts credited %s USDC each\n\n", marketID, symbol, cfg.accounts, fundAmount)

	fmt.Printf("%-8s %10s %10s %8s %10s %10s %10s %10s %10s\n",
		"conc", "reqs", "req/s", "errs", "p50", "p90", "p99", "p999", "max")
	if cfg.rate > 0 {
		res := runLevel(&cfg, marketID, accts, cfg.workers, cfg.rate)
		res.printRow(fmt.Sprintf("%d@%d/s", cfg.workers, cfg.rate))
		res.printErrors()
		if res.dropped > 0 {
			fmt.Printf("  pacing: %d ticks dropped, workers could not hold the target rate\n", res.dropped)
		}
	} else {
		for _, workers := range cfg.conc {
			res := runLevel(&cfg, marketID, accts, workers, 0)
			res.printRow(strconv.Itoa(workers))
			res.printErrors()
		}
	}

	commit := "unknown"
	if info, ok := debug.ReadBuildInfo(); ok {
		for _, s := range info.Settings {
			if s.Key == "vcs.revision" && len(s.Value) >= 12 {
				commit = s.Value[:12]
			}
		}
	}
	fmt.Printf("\nbox: <instance type>, <disk: gp3|io2|laptop-nvme>, <filesystem>, %s/%s, %d cores, %s, clobber %s\n",
		runtime.GOOS, runtime.GOARCH, runtime.NumCPU(), runtime.Version(), commit)
	fmt.Printf("clobberd flags: <record -rate-limit and journal disk here>\n")
}

// fundAmount is deliberately huge: the matching flow spends real balance on every fill, and an
// account that runs dry turns the measurement into a measurement of the rejection path, same
// lesson as perfFunding in difftest/perf_test.go.
const fundAmount = "100000000.00"

func fatalf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, format+"\n", args...)
	os.Exit(1)
}

// newClient builds a client with its own transport, so each worker owns its own keep-alive
// connection pool and levels do not share sockets.
func newClient() *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			MaxIdleConns:        4,
			MaxIdleConnsPerHost: 4,
			IdleConnTimeout:     90 * time.Second,
		},
		Timeout: 30 * time.Second,
	}
}

// post sends one JSON POST with the auth headers and returns status plus the fully read body.
func post(cfg *config, client *http.Client, path, account, body string) (int, []byte, error) {
	req, err := http.NewRequest(http.MethodPost, cfg.url+path, bytes.NewReader([]byte(body)))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+cfg.key)
	req.Header.Set("Content-Type", "application/json")
	if account != "" {
		req.Header.Set("Clobber-Account", account)
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	raw, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		return resp.StatusCode, nil, err
	}
	return resp.StatusCode, raw, nil
}

// mustPost is the setup path: anything but success is fatal, with the body printed, because a
// load run against a half-built world measures nothing.
func mustPost(cfg *config, client *http.Client, path, account, body string) []byte {
	status, raw, err := post(cfg, client, path, account, body)
	if err != nil {
		fatalf("loadgen: setup POST %s: %v", path, err)
	}
	if status < 200 || status > 299 {
		fatalf("loadgen: setup POST %s: status %d: %s", path, status, raw)
	}
	return raw
}

// configureCurrency defines USDC at 2 decimals, the quickstart's own first call: tenants start
// with zero currencies, and an unconfigured settlement currency refuses the market below. A 409
// is tolerated: the market symbol is unique per run, but a rerun against a reused journal finds
// the currency already configured, which is exactly the state this needs.
func configureCurrency(cfg *config, client *http.Client) {
	status, raw, err := post(cfg, client, "/v1/currencies", "", `{"code":"USDC","scale":2}`)
	if err != nil {
		fatalf("loadgen: setup POST /v1/currencies: %v", err)
	}
	if status != http.StatusCreated && status != http.StatusConflict {
		fatalf("loadgen: setup POST /v1/currencies: status %d: %s", status, raw)
	}
}

// createMarket makes one binary market on the contract's quickstart shape: tick 0.01, lot 1,
// bounds defaulting to 0.00 and 1.00. The symbol carries a timestamp so reruns against the same
// journal directory do not collide.
func createMarket(cfg *config, client *http.Client) (id, symbol string) {
	symbol = fmt.Sprintf("LOADGEN-%d", time.Now().Unix())
	raw := mustPost(cfg, client, "/v1/markets", "", fmt.Sprintf(
		`{"symbol":%q,"kind":"binary","tick_size":"0.01","settlement_currency":"USDC"}`, symbol))
	var market struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(raw, &market); err != nil || market.ID == "" {
		fatalf("loadgen: undecodable market response: %s", raw)
	}
	return market.ID, symbol
}

func createAccounts(cfg *config, client *http.Client) []string {
	accts := make([]string, 0, cfg.accounts)
	for i := 0; i < cfg.accounts; i++ {
		raw := mustPost(cfg, client, "/v1/accounts", "",
			fmt.Sprintf(`{"reference":"loadgen_%d_%d"}`, time.Now().Unix(), i))
		var acc struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(raw, &acc); err != nil || acc.ID == "" {
			fatalf("loadgen: undecodable account response: %s", raw)
		}
		mustPost(cfg, client, "/v1/accounts/"+acc.ID+"/credits", "",
			`{"currency":"USDC","amount":"`+fundAmount+`"}`)
		accts = append(accts, acc.ID)
	}
	return accts
}

// orderBody builds the i-th order for a worker. Decimal strings only, per the contract; prices
// are cents on the 0.01 grid.
func orderBody(flow, marketID string, rng *rand.Rand, i int) string {
	var side string
	var cents int
	switch flow {
	case "matching":
		if i%2 == 0 {
			side, cents = "buy", 50+rng.Intn(4) // 0.50 to 0.53
		} else {
			side, cents = "sell", 47+rng.Intn(4) // 0.47 to 0.50
		}
	default: // nocross
		if i%2 == 0 {
			side, cents = "buy", 21+rng.Intn(10) // 0.21 to 0.30
		} else {
			side, cents = "sell", 70+rng.Intn(10) // 0.70 to 0.79
		}
	}
	qty := 1 + rng.Intn(20)
	return fmt.Sprintf(`{"market":%q,"side":%q,"type":"limit","price":"0.%02d","qty":"%d"}`,
		marketID, side, cents, qty)
}

type levelResult struct {
	label   string
	reqs    int
	elapsed time.Duration
	lats    []time.Duration
	errs    map[int]int    // non-2xx counts by HTTP status
	samples map[int]string // first body seen per status
	dropped int64          // paced mode: ticks nobody was free to serve
}

func (r *levelResult) printRow(conc string) {
	errTotal := 0
	for _, n := range r.errs {
		errTotal += n
	}
	sort.Slice(r.lats, func(i, j int) bool { return r.lats[i] < r.lats[j] })
	at := func(q float64) time.Duration {
		if len(r.lats) == 0 {
			return 0
		}
		i := int(float64(len(r.lats)) * q)
		if i >= len(r.lats) {
			i = len(r.lats) - 1
		}
		return r.lats[i].Truncate(10 * time.Microsecond)
	}
	var max time.Duration
	if len(r.lats) > 0 {
		max = r.lats[len(r.lats)-1].Truncate(10 * time.Microsecond)
	}
	fmt.Printf("%-8s %10d %10.1f %8d %10v %10v %10v %10v %10v\n",
		conc, r.reqs, float64(r.reqs)/r.elapsed.Seconds(), errTotal,
		at(0.50), at(0.90), at(0.99), at(0.999), max)
}

func (r *levelResult) printErrors() {
	statuses := make([]int, 0, len(r.errs))
	for s := range r.errs {
		statuses = append(statuses, s)
	}
	sort.Ints(statuses)
	for _, s := range statuses {
		fmt.Printf("  errors: %d x %d (sample: %s)\n", s, r.errs[s], r.samples[s])
	}
}

// runLevel drives one measurement: workers goroutines in a closed loop for cfg.duration, or, when
// rate > 0, pulling from a paced token channel at the target rate. Every latency is one complete
// round trip: build, send, response fully read.
func runLevel(cfg *config, marketID string, accts []string, workers, rate int) *levelResult {
	type workerOut struct {
		lats    []time.Duration
		reqs    int
		errs    map[int]int
		samples map[int]string
	}

	var hardErr atomic.Value // string; first transport-level failure aborts the run
	var dropped int64
	deadline := make(chan struct{})

	// Paced mode: one pacer goroutine owns the token channel. A tick nobody is free to take is
	// counted rather than queued forever; the buffer holds at most one second of backlog.
	var tokens chan struct{}
	if rate > 0 {
		tokens = make(chan struct{}, rate)
		go func() {
			tick := time.NewTicker(time.Second / time.Duration(rate))
			defer tick.Stop()
			for {
				select {
				case <-deadline:
					close(tokens)
					return
				case <-tick.C:
					select {
					case tokens <- struct{}{}:
					default:
						atomic.AddInt64(&dropped, 1)
					}
				}
			}
		}()
	}

	outs := make([]workerOut, workers)
	var wg sync.WaitGroup
	start := time.Now()
	stopAt := start.Add(cfg.duration)

	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			client := newClient()
			account := accts[w%len(accts)]
			rng := rand.New(rand.NewSource(int64(w) + 1))
			out := workerOut{errs: map[int]int{}, samples: map[int]string{}}

			// Warmup, untimed: establishes the keep-alive connection so the table measures the
			// steady state, not the first dial.
			for i := 0; i < 3; i++ {
				if _, _, err := post(cfg, client, "/v1/orders", account,
					orderBody(cfg.flow, marketID, rng, i)); err != nil {
					hardErr.CompareAndSwap(nil, fmt.Sprintf("warmup: %v", err))
					return
				}
			}

			for i := 3; ; i++ {
				if rate > 0 {
					if _, ok := <-tokens; !ok {
						break
					}
				} else if !time.Now().Before(stopAt) {
					break
				}
				if hardErr.Load() != nil {
					return
				}
				body := orderBody(cfg.flow, marketID, rng, i)
				t0 := time.Now()
				status, raw, err := post(cfg, client, "/v1/orders", account, body)
				lat := time.Since(t0)
				if err != nil {
					hardErr.CompareAndSwap(nil, fmt.Sprintf("worker %d: %v (last body: %s)", w, err, body))
					return
				}
				out.reqs++
				out.lats = append(out.lats, lat)
				if status < 200 || status > 299 {
					out.errs[status]++
					if _, seen := out.samples[status]; !seen {
						out.samples[status] = string(raw)
					}
				}
			}
			outs[w] = out
		}(w)
	}

	// The deadline channel drives the pacer; the closed loop workers watch the clock themselves.
	go func() {
		time.Sleep(time.Until(stopAt))
		close(deadline)
	}()
	wg.Wait()
	elapsed := time.Since(start)

	if msg := hardErr.Load(); msg != nil {
		fatalf("loadgen: hard failure, aborting level: %s", msg)
	}

	res := &levelResult{
		label:   strconv.Itoa(workers),
		elapsed: elapsed,
		errs:    map[int]int{},
		samples: map[int]string{},
		dropped: atomic.LoadInt64(&dropped),
	}
	for _, out := range outs {
		res.reqs += out.reqs
		res.lats = append(res.lats, out.lats...)
		for s, n := range out.errs {
			res.errs[s] += n
			if _, seen := res.samples[s]; !seen {
				res.samples[s] = out.samples[s]
			}
		}
	}
	return res
}
