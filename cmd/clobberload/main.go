// clobberload is the ramp: a load generator that drives one tenant of a cell through rising
// request rates, stage by stage, and reports what the client saw at each one. It is the tool
// for the question "how does this cell behave as traffic climbs", asked against a live cell
// from the outside, with the edge rate limit respected the way a real tenant would (many keys,
// each under its budget).
//
// It is a client of the public API and nothing else: it bootstraps a currency, a binary market
// and one funded account per key, then fires a mix of requests at the stage's rate, closed
// loop, and measures latency and outcomes on its own clock, per endpoint. Two profiles: "ramp"
// (orders, cancels, book reads: the write path under pressure) and "api" (every documented read
// alongside the writes: what a dashboard of endpoints should show). Every command travels
// without an Idempotency-Key unless -idem is set: the tenant's idempotency window is state the
// engine keeps for 24 hours, and a ramp that fattens it by half a million records would be
// measuring its own footprint. -idem puts a fresh key on every POST, which is what the docs tell
// a client to do, for the one run whose whole point is that footprint: the window measured at
// steady state, which takes 24 hours to reach (CLO-66).
//
// With -ws N it also holds N WebSocket feed connections on the load market (book and trades;
// the first one private, on the first key's account, with the orders channel) and reports what
// the feed did under the same load: frames per second, sequence gaps and resyncs, and the time
// from an order's acknowledgement to its fill frame arriving on the feed.
//
// Abort rules run every 10 seconds inside a stage: too many 5xx or transport errors, or a p99
// past the bound, ends the run with the reason printed. Box-side guards, when the generator
// runs on the cell's own box, live in the wrapper script; this binary only knows the client's
// view.
package main

import (
	"bytes"
	"context"
	crand "crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/clobberhq/clobber/feed/feedclient"
)

type config struct {
	url       string
	keys      []string
	stages    []float64
	stageDur  time.Duration
	pause     time.Duration
	workers   int
	market    string
	currency  string
	bankroll  string
	p99Abort  time.Duration
	errAbort  float64
	profile   string
	ws        int
	feedURL   string
	idem      bool
	eventFile string
	markets   int
	accounts  int
}

func main() {
	var cfg config
	var keys, stages string
	flag.StringVar(&cfg.url, "url", "http://127.0.0.1:8080", "base URL of the cell's public API")
	flag.StringVar(&keys, "keys", os.Getenv("CLOBBERLOAD_KEYS"),
		"comma separated admin API keys of the load tenant (or CLOBBERLOAD_KEYS); one key per 100 req/s of budget")
	flag.StringVar(&stages, "stages", "30,60,120,240,480,960", "target requests per second, one stage each")
	flag.DurationVar(&cfg.stageDur, "stage", 2*time.Minute, "how long each stage runs")
	flag.DurationVar(&cfg.pause, "pause", 10*time.Second, "idle gap between stages, so the boundaries show on a dashboard")
	flag.IntVar(&cfg.workers, "workers", 4, "closed loop workers per key")
	flag.StringVar(&cfg.market, "market", "LOAD-YES", "binary market symbol, created if absent")
	flag.StringVar(&cfg.currency, "currency", "USDC", "settlement currency, configured at scale 2 if absent")
	flag.StringVar(&cfg.bankroll, "bankroll", "10000000", "whole units credited to each account at start")
	flag.DurationVar(&cfg.p99Abort, "p99-abort", 250*time.Millisecond, "abort the run when a 10 s window's p99 exceeds this")
	flag.Float64Var(&cfg.errAbort, "err-abort", 0.02, "abort the run when a 10 s window's share of 5xx plus transport errors exceeds this")
	flag.StringVar(&cfg.profile, "profile", "ramp", "request mix: ramp (orders, cancels, book) or api (every documented read alongside the writes)")
	flag.IntVar(&cfg.ws, "ws", 0, "WebSocket feed connections to hold on the load market during the run (0 for none)")
	flag.BoolVar(&cfg.idem, "idem", false, "send a fresh Idempotency-Key on every POST, so the run fills the tenant's 24 hour window the way a real client does")
	flag.StringVar(&cfg.feedURL, "feed", "", "feed URL for -ws, e.g. wss://feed-sandbox.clobberhq.com (default: derived from -url as ws://host:8081)")
	flag.StringVar(&cfg.eventFile, "event-file", "", "file a deploy script appends start/end event lines to (\"start <unix_millis> <label>\", \"end <unix_millis> <label>\"); tailed while the run is active, one EVENT summary line per completed pair")
	flag.IntVar(&cfg.markets, "markets", 1, "spread requests over N markets (created if absent), so no single market meets a cap")
	flag.IntVar(&cfg.accounts, "accounts", 1, "spread requests over N accounts per key (created if absent), so no single account meets a cap")
	flag.Parse()

	for _, k := range strings.Split(keys, ",") {
		if k = strings.TrimSpace(k); k != "" {
			cfg.keys = append(cfg.keys, k)
		}
	}
	var err error
	if cfg.stages, err = parseStages(stages); err != nil {
		fatal(err)
	}
	if len(cfg.keys) == 0 {
		fatal(errors.New("no keys: pass -keys or CLOBBERLOAD_KEYS"))
	}
	if cfg.workers < 1 {
		fatal(errors.New("-workers must be at least 1"))
	}
	if cfg.markets < 1 {
		fatal(errors.New("-markets must be at least 1"))
	}
	if cfg.accounts < 1 {
		fatal(errors.New("-accounts must be at least 1"))
	}
	if _, ok := profiles[cfg.profile]; !ok {
		fatal(fmt.Errorf("unknown -profile %q: ramp or api", cfg.profile))
	}
	if cfg.ws > 0 && cfg.feedURL == "" {
		u, perr := url.Parse(cfg.url)
		if perr != nil {
			fatal(perr)
		}
		cfg.feedURL = "ws://" + u.Hostname() + ":8081"
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	if err := run(ctx, cfg, os.Stdout); err != nil {
		fatal(err)
	}
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "clobberload:", err)
	os.Exit(1)
}

// parseStages reads "30,60,120" into rates, refusing anything that is not a positive number.
func parseStages(s string) ([]float64, error) {
	var out []float64
	for _, p := range strings.Split(s, ",") {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		v, err := strconv.ParseFloat(p, 64)
		if err != nil || v <= 0 {
			return nil, fmt.Errorf("stage %q is not a positive rate", p)
		}
		out = append(out, v)
	}
	if len(out) == 0 {
		return nil, errors.New("no stages")
	}
	return out, nil
}

// The request mix. Weights are relative; the names are what the per-endpoint report keys on
// and what the cell's own traces call the resource, so the two reports line up.

type op struct {
	name   string
	weight int
}

var profiles = map[string][]op{
	"ramp": {
		{"POST /v1/orders", 55},
		{"DELETE /v1/orders/{id}", 35},
		{"GET /v1/markets/{symbol}/book", 10},
	},
	"api": {
		{"POST /v1/orders", 40},
		{"DELETE /v1/orders/{id}", 24},
		{"GET /v1/markets/{symbol}/book", 8},
		{"GET /v1/orders", 5},
		{"GET /v1/orders/{id}", 5},
		{"GET /v1/accounts/{id}/balances", 5},
		{"GET /v1/fills", 5},
		{"GET /v1/markets/{symbol}/trades", 4},
		{"GET /v1/markets", 2},
		{"GET /v1/markets/{symbol}", 1},
		{"POST /v1/orders/cancel_all", 1},
	},
}

// pick draws one op by weight.
func pick(mix []op, rng *rand.Rand) string {
	total := 0
	for _, o := range mix {
		total += o.weight
	}
	x := rng.IntN(total)
	for _, o := range mix {
		if x < o.weight {
			return o.name
		}
		x -= o.weight
	}
	return mix[0].name
}

// The client.

type apiError struct {
	// RetryAfter is the 429's Retry-After, so setup can pace itself at the plan rate (CLO-159).
	RetryAfter time.Duration
	Status     int
	Code       string
}

func (e *apiError) Error() string { return fmt.Sprintf("%d %s", e.Status, e.Code) }

type client struct {
	base string
	key  string
	http *http.Client
	// idem puts a fresh Idempotency-Key on every POST (the -idem flag).
	idem bool
}

func newClient(base, key string, conns int, idem bool) *client {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.MaxIdleConnsPerHost = conns
	t.MaxConnsPerHost = conns
	return &client{base: base, key: key, http: &http.Client{Timeout: 5 * time.Second, Transport: t}, idem: idem}
}

// newIdemKey mints one key per request. Random rather than derived from the body: two identical
// orders a second apart are two orders, and a key that repeated would replay the first one's
// ack instead of placing the second.
func newIdemKey() string {
	var b [16]byte
	if _, err := crand.Read(b[:]); err != nil {
		panic("clobberload: entropy unavailable: " + err.Error())
	}
	return "load_" + hex.EncodeToString(b[:])
}

// do runs one request and returns the decoded body. A non-2xx answer is an *apiError with the
// contract's code; a transport failure is any other error.
func (c *client) do(ctx context.Context, method, path, account string, body, out any) error {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.key)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.idem && method == http.MethodPost {
		req.Header.Set("Idempotency-Key", newIdemKey())
	}
	if account != "" {
		req.Header.Set("Clobber-Account", account)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode/100 != 2 {
		var e struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		_ = json.Unmarshal(data, &e)
		ae := &apiError{Status: resp.StatusCode, Code: e.Error.Code}
		if resp.StatusCode == http.StatusTooManyRequests {
			if n, err := strconv.Atoi(strings.TrimSpace(resp.Header.Get("Retry-After"))); err == nil && n > 0 {
				ae.RetryAfter = time.Duration(n) * time.Second
			}
		}
		return ae
	}
	if out != nil && len(data) > 0 {
		return json.Unmarshal(data, out)
	}
	return nil
}

// setupDo is do for the setup phase only: on a 429 it waits Retry-After (one second when the
// header is absent) and tries again, up to a minute, because since CLO-180 the router meters
// the tenant at its plan and 400 account creates in a tight loop exceed a production tenant's
// 100 other requests a second. The measured phase never goes through here: a 429 there is a
// result, not a retry.
func (c *client) setupDo(ctx context.Context, method, path, account string, body, out any) error {
	deadline := time.Now().Add(time.Minute)
	for {
		err := c.do(ctx, method, path, account, body, out)
		var ae *apiError
		if err == nil || !errors.As(err, &ae) || ae.Status != http.StatusTooManyRequests || time.Now().After(deadline) {
			return err
		}
		wait := ae.RetryAfter
		if wait <= 0 {
			wait = time.Second
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
	}
}

func alreadyExists(err error) bool {
	var ae *apiError
	return errors.As(err, &ae) && ae.Code == "already_exists"
}

// normInt returns n, or 1 when n is less than 1: config values built directly (as tests do)
// rather than through flag.Parse default to the single-market, single-account behaviour.
func normInt(n int) int {
	if n < 1 {
		return 1
	}
	return n
}

// marketSymbol names the idx-th of n markets. With n == 1 it is exactly base, so the
// default (-markets 1) is byte-identical to a run that never heard of the flag.
func marketSymbol(base string, idx, n int) string {
	if n <= 1 {
		return base
	}
	return fmt.Sprintf("%s-%03d", base, idx)
}

// accountRef names the idx-th of n accounts for the keyIdx-th key. With n == 1 it is exactly
// the pre-spread reference ("load-00", "load-01", ...), so -accounts 1 changes nothing.
func accountRef(keyIdx, idx, n int) string {
	if n <= 1 {
		return fmt.Sprintf("load-%02d", keyIdx)
	}
	return fmt.Sprintf("load-%02d-%02d", keyIdx, idx)
}

// bootstrap makes the tenant ready: currency, cfg.markets markets, cfg.accounts accounts per
// key, all funded. Returns the market symbols and, per key, its accounts.
func bootstrap(ctx context.Context, cfg config, clients []*client, w io.Writer) ([]string, [][]string, error) {
	numMarkets := normInt(cfg.markets)
	numAccounts := normInt(cfg.accounts)
	// The keys file may span several tenants (CLO-183: four production tenants on a shared cell),
	// and currencies and markets are per tenant, so every key makes sure its own tenant has them.
	// One GET per key tells whether this tenant is already set up; only the first key of each
	// tenant pays for the creates. Everything here goes through setupDo, which paces on 429.
	markets := make([]string, numMarkets)
	for m := 0; m < numMarkets; m++ {
		markets[m] = marketSymbol(cfg.market, m, numMarkets)
	}
	for _, admin := range clients {
		if err := admin.setupDo(ctx, http.MethodGet, "/v1/markets/"+markets[numMarkets-1], "", nil, nil); err == nil {
			continue
		}
		err := admin.setupDo(ctx, http.MethodPost, "/v1/currencies", "",
			map[string]any{"code": cfg.currency, "scale": 2}, nil)
		if err != nil && !alreadyExists(err) {
			return nil, nil, fmt.Errorf("configuring %s: %w", cfg.currency, err)
		}
		for _, symbol := range markets {
			err = admin.setupDo(ctx, http.MethodPost, "/v1/markets", "", map[string]any{
				"symbol": symbol, "kind": "binary", "tick_size": "0.01",
				"settlement_currency": cfg.currency,
			}, nil)
			if err != nil && !alreadyExists(err) {
				return nil, nil, fmt.Errorf("creating market %s: %w", symbol, err)
			}
		}
	}
	accounts := make([][]string, len(clients))
	total := 0
	for i, c := range clients {
		accounts[i] = make([]string, numAccounts)
		for a := 0; a < numAccounts; a++ {
			ref := accountRef(i, a, numAccounts)
			var acct struct {
				ID string `json:"id"`
			}
			err := c.setupDo(ctx, http.MethodPost, "/v1/accounts", "", map[string]string{"reference": ref}, &acct)
			if err != nil {
				if !alreadyExists(err) {
					return nil, nil, fmt.Errorf("creating account %s: %w", ref, err)
				}
				var page struct {
					Data []struct {
						ID string `json:"id"`
					} `json:"data"`
				}
				if err := c.setupDo(ctx, http.MethodGet, "/v1/accounts?limit=200&reference="+url.QueryEscape(ref), "", nil, &page); err != nil || len(page.Data) == 0 {
					return nil, nil, fmt.Errorf("finding account %s: %v", ref, err)
				}
				acct.ID = page.Data[0].ID
			}
			if err := c.setupDo(ctx, http.MethodPost, "/v1/accounts/"+acct.ID+"/credits", "",
				map[string]string{"currency": cfg.currency, "amount": cfg.bankroll}, nil); err != nil {
				return nil, nil, fmt.Errorf("funding %s: %w", ref, err)
			}
			accounts[i][a] = acct.ID
			total++
		}
	}
	if numMarkets == 1 && numAccounts == 1 {
		fmt.Fprintf(w, "bootstrap: %s %s, %d accounts funded %s %s each, profile %s\n",
			cfg.market, cfg.currency, total, cfg.bankroll, cfg.currency, cfg.profile)
	} else {
		fmt.Fprintf(w, "bootstrap: %d markets (%s base), %s, %d accounts funded %s %s each (%d per key), profile %s\n",
			numMarkets, cfg.market, cfg.currency, total, cfg.bankroll, cfg.currency, numAccounts, cfg.profile)
	}
	return markets, accounts, nil
}

// Outcomes and their tally.

type outcome int

const (
	outOK outcome = iota
	outRefused
	outRateLimited
	outServer
	outTransport
)

type sample struct {
	d    time.Duration
	out  outcome
	code string
	op   string
}

type epTally struct {
	durations []time.Duration
	counts    [5]int
}

type tally struct {
	mu        sync.Mutex
	durations []time.Duration
	counts    [5]int
	codes     map[string]int
	sent      int
	byOp      map[string]*epTally
}

func newTally() *tally { return &tally{codes: map[string]int{}, byOp: map[string]*epTally{}} }

func (t *tally) add(s sample) {
	t.mu.Lock()
	t.sent++
	t.durations = append(t.durations, s.d)
	t.counts[s.out]++
	if s.code != "" {
		t.codes[s.code]++
	}
	e := t.byOp[s.op]
	if e == nil {
		e = &epTally{}
		t.byOp[s.op] = e
	}
	e.durations = append(e.durations, s.d)
	e.counts[s.out]++
	t.mu.Unlock()
}

func (t *tally) snapshot() (sent int, counts [5]int, codes map[string]int, durs []time.Duration, byOp map[string]*epTally) {
	t.mu.Lock()
	defer t.mu.Unlock()
	codes = make(map[string]int, len(t.codes))
	for k, v := range t.codes {
		codes[k] = v
	}
	byOp = make(map[string]*epTally, len(t.byOp))
	for k, v := range t.byOp {
		byOp[k] = &epTally{durations: append([]time.Duration(nil), v.durations...), counts: v.counts}
	}
	return t.sent, t.counts, codes, append([]time.Duration(nil), t.durations...), byOp
}

func (t *tally) reset() {
	t.mu.Lock()
	t.durations = t.durations[:0]
	t.counts = [5]int{}
	t.codes = map[string]int{}
	t.sent = 0
	t.byOp = map[string]*epTally{}
	t.mu.Unlock()
}

// percentile returns the q-th percentile of durs by nearest rank; zero when empty.
func percentile(durs []time.Duration, q float64) time.Duration {
	if len(durs) == 0 {
		return 0
	}
	sorted := append([]time.Duration(nil), durs...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	i := int(q*float64(len(sorted))+0.5) - 1
	if i < 0 {
		i = 0
	}
	if i >= len(sorted) {
		i = len(sorted) - 1
	}
	return sorted[i]
}

// stageReport is one line of the run's output, JSON so a doc can quote it verbatim.
type stageReport struct {
	Stage       int                 `json:"stage"`
	TargetRPS   float64             `json:"target_rps"`
	Seconds     float64             `json:"seconds"`
	Sent        int                 `json:"sent"`
	AchievedRPS float64             `json:"achieved_rps"`
	OK          int                 `json:"ok"`
	Refused     int                 `json:"refused"`
	RateLimited int                 `json:"rate_limited"`
	Server5xx   int                 `json:"server_5xx"`
	Transport   int                 `json:"transport_errors"`
	Codes       map[string]int      `json:"refusal_codes,omitempty"`
	P50ms       float64             `json:"p50_ms"`
	P95ms       float64             `json:"p95_ms"`
	P99ms       float64             `json:"p99_ms"`
	MaxMs       float64             `json:"max_ms"`
	Endpoints   map[string]epReport `json:"endpoints,omitempty"`
	Feed        *feedReport         `json:"feed,omitempty"`
	Aborted     string              `json:"aborted,omitempty"`
}

type epReport struct {
	N       int     `json:"n"`
	P50ms   float64 `json:"p50_ms"`
	P99ms   float64 `json:"p99_ms"`
	MaxMs   float64 `json:"max_ms"`
	Refused int     `json:"refused"`
	Errors  int     `json:"errors"`
	RateLim int     `json:"rate_limited"`
}

func ms(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }

func maxOf(durs []time.Duration) time.Duration {
	var max time.Duration
	for _, d := range durs {
		if d > max {
			max = d
		}
	}
	return max
}

func report(stage int, target float64, elapsed time.Duration, t *tally, feed *feedReport, aborted string) stageReport {
	sent, counts, codes, durs, byOp := t.snapshot()
	secs := elapsed.Seconds()
	r := stageReport{
		Stage: stage, TargetRPS: target, Seconds: secs, Sent: sent,
		OK: counts[outOK], Refused: counts[outRefused], RateLimited: counts[outRateLimited],
		Server5xx: counts[outServer], Transport: counts[outTransport], Codes: codes,
		P50ms: ms(percentile(durs, 0.50)), P95ms: ms(percentile(durs, 0.95)),
		P99ms: ms(percentile(durs, 0.99)), MaxMs: ms(maxOf(durs)), Feed: feed, Aborted: aborted,
	}
	if secs > 0 {
		r.AchievedRPS = float64(sent) / secs
	}
	r.Endpoints = make(map[string]epReport, len(byOp))
	for name, e := range byOp {
		r.Endpoints[name] = epReport{
			N: len(e.durations), P50ms: ms(percentile(e.durations, 0.5)), P99ms: ms(percentile(e.durations, 0.99)),
			MaxMs: ms(maxOf(e.durations)), Refused: e.counts[outRefused],
			Errors: e.counts[outServer] + e.counts[outTransport], RateLim: e.counts[outRateLimited],
		}
	}
	return r
}

// The workers.

type worker struct {
	c       *client
	account string
	market  string
	resting []string
	rng     *rand.Rand
	mix     []op
	// acks, when set, hears every placed order's id and ack time, for the feed's fill latency.
	acks *ackBook
}

func (w *worker) op(ctx context.Context) sample {
	name := pick(w.mix, w.rng)
	if (name == "DELETE /v1/orders/{id}" || name == "GET /v1/orders/{id}") && len(w.resting) == 0 {
		name = "POST /v1/orders"
	}
	start := time.Now()
	var err error
	switch name {
	case "POST /v1/orders":
		err = w.place(ctx)
	case "DELETE /v1/orders/{id}":
		err = w.cancel(ctx)
	case "GET /v1/markets/{symbol}/book":
		err = w.c.do(ctx, http.MethodGet, "/v1/markets/"+w.market+"/book?depth=5", "", nil, nil)
	case "GET /v1/orders":
		err = w.c.do(ctx, http.MethodGet, "/v1/orders?market="+w.market+"&status=open&limit=50", w.account, nil, nil)
	case "GET /v1/orders/{id}":
		err = w.c.do(ctx, http.MethodGet, "/v1/orders/"+w.resting[w.rng.IntN(len(w.resting))], w.account, nil, nil)
	case "GET /v1/accounts/{id}/balances":
		err = w.c.do(ctx, http.MethodGet, "/v1/accounts/"+w.account+"/balances", "", nil, nil)
	case "GET /v1/fills":
		err = w.c.do(ctx, http.MethodGet, "/v1/fills?market="+w.market+"&limit=50", w.account, nil, nil)
	case "GET /v1/markets/{symbol}/trades":
		err = w.c.do(ctx, http.MethodGet, "/v1/markets/"+w.market+"/trades?limit=50", "", nil, nil)
	case "GET /v1/markets":
		err = w.c.do(ctx, http.MethodGet, "/v1/markets", "", nil, nil)
	case "GET /v1/markets/{symbol}":
		err = w.c.do(ctx, http.MethodGet, "/v1/markets/"+w.market, "", nil, nil)
	case "POST /v1/orders/cancel_all":
		err = w.c.do(ctx, http.MethodPost, "/v1/orders/cancel_all", w.account, map[string]string{"market": w.market}, nil)
		w.resting = w.resting[:0]
	}
	s := sample{d: time.Since(start), op: name}
	var ae *apiError
	switch {
	case err == nil:
		s.out = outOK
	case errors.As(err, &ae):
		s.code = ae.Code
		switch {
		case ae.Status == 429:
			s.out = outRateLimited
		case ae.Status >= 500:
			s.out = outServer
		default:
			s.out = outRefused
		}
	default:
		s.out = outTransport
	}
	return s
}

func (w *worker) place(ctx context.Context) error {
	side := "buy"
	if w.rng.IntN(2) == 0 {
		side = "sell"
	}
	// Prices between 0.30 and 0.70, so a good share of orders cross and the rest rest.
	price := fmt.Sprintf("0.%02d", 30+w.rng.IntN(41))
	qty := strconv.Itoa(1 + w.rng.IntN(5))
	var ack struct {
		ID     string `json:"id"`
		Status string `json:"status"`
	}
	err := w.c.do(ctx, http.MethodPost, "/v1/orders", w.account, map[string]string{
		"market": w.market, "side": side, "type": "limit", "price": price, "qty": qty,
		"time_in_force": "gtc",
	}, &ack)
	if err != nil {
		return err
	}
	if w.acks != nil && ack.ID != "" {
		w.acks.put(ack.ID, time.Now())
	}
	if ack.Status == "open" || ack.Status == "partially_filled" {
		if len(w.resting) >= 200 {
			w.resting = w.resting[1:]
		}
		w.resting = append(w.resting, ack.ID)
	}
	return nil
}

func (w *worker) cancel(ctx context.Context) error {
	i := w.rng.IntN(len(w.resting))
	id := w.resting[i]
	w.resting = append(w.resting[:i], w.resting[i+1:]...)
	return w.c.do(ctx, http.MethodDelete, "/v1/orders/"+id, w.account, nil, nil)
}

// The feed side.

// ackBook remembers when each of the private account's orders was acknowledged, so the fill
// frame that follows on the feed can be timed against it. Bounded: entries older than a minute
// are swept, and an order that never fills is simply never matched.
type ackBook struct {
	mu sync.Mutex
	at map[string]time.Time
}

func newAckBook() *ackBook { return &ackBook{at: map[string]time.Time{}} }

func (a *ackBook) put(id string, t time.Time) {
	a.mu.Lock()
	a.at[id] = t
	if len(a.at) > 20000 {
		cut := time.Now().Add(-time.Minute)
		for k, v := range a.at {
			if v.Before(cut) {
				delete(a.at, k)
			}
		}
	}
	a.mu.Unlock()
}

func (a *ackBook) take(id string) (time.Time, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	t, ok := a.at[id]
	if ok {
		delete(a.at, id)
	}
	return t, ok
}

// feedWatch holds the feed connections and what they saw.
type feedWatch struct {
	clients []*feedclient.Client
	frames  atomic.Int64
	fills   atomic.Int64
	acks    *ackBook

	mu       sync.Mutex
	fillLags []time.Duration
	// frame decoding for the private connection: only the orders channel's fill events count.
}

type feedReport struct {
	Connections int     `json:"connections"`
	Frames      int64   `json:"frames"`
	FramesPerS  float64 `json:"frames_per_s"`
	Gaps        int     `json:"gaps"`
	Resyncs     int     `json:"resyncs"`
	FillFrames  int64   `json:"fill_frames"`
	FillLagP50  float64 `json:"fill_to_feed_p50_ms"`
	FillLagP99  float64 `json:"fill_to_feed_p99_ms"`
	FillLagMax  float64 `json:"fill_to_feed_max_ms"`
}

func openFeed(ctx context.Context, cfg config, key, account string, w io.Writer) (*feedWatch, error) {
	fw := &feedWatch{acks: newAckBook()}
	for i := 0; i < cfg.ws; i++ {
		c := feedclient.Config{FeedURL: cfg.feedURL, RESTBase: cfg.url, Key: key}
		channels := []string{"book", "trades"}
		if i == 0 {
			c.Account = account
			channels = append(channels, "orders")
			c.OnFrame = func(raw []byte) {
				fw.frames.Add(1)
				var f struct {
					Channel string `json:"channel"`
					Event   string `json:"event"`
					Order   string `json:"order"`
				}
				if json.Unmarshal(raw, &f) == nil && f.Channel == "orders" && f.Event == "fill" && f.Order != "" {
					fw.fills.Add(1)
					if at, ok := fw.acks.take(f.Order); ok {
						fw.mu.Lock()
						fw.fillLags = append(fw.fillLags, time.Since(at))
						fw.mu.Unlock()
					}
				}
			}
		} else {
			c.OnFrame = func([]byte) { fw.frames.Add(1) }
		}
		cl, err := feedclient.Dial(ctx, c)
		if err != nil {
			return nil, fmt.Errorf("feed connection %d: %w", i, err)
		}
		go cl.Run(ctx)
		ack, err := cl.Subscribe(ctx, channels, []string{cfg.market})
		if err != nil {
			return nil, fmt.Errorf("feed subscribe %d: %w", i, err)
		}
		select {
		case <-ack:
		case <-time.After(10 * time.Second):
			return nil, fmt.Errorf("feed connection %d: no subscribed ack", i)
		}
		fw.clients = append(fw.clients, cl)
	}
	fmt.Fprintf(w, "feed: %d connections on %s at %s (connection 0 private, orders channel)\n", cfg.ws, cfg.market, cfg.feedURL)
	return fw, nil
}

// stageReport reads and resets the feed counters for one stage.
func (fw *feedWatch) stageReport(elapsed time.Duration) *feedReport {
	if fw == nil {
		return nil
	}
	frames := fw.frames.Swap(0)
	fills := fw.fills.Swap(0)
	fw.mu.Lock()
	lags := fw.fillLags
	fw.fillLags = nil
	fw.mu.Unlock()
	r := &feedReport{Connections: len(fw.clients), Frames: frames, FillFrames: fills,
		FillLagP50: ms(percentile(lags, 0.5)), FillLagP99: ms(percentile(lags, 0.99)), FillLagMax: ms(maxOf(lags))}
	if elapsed > 0 {
		r.FramesPerS = float64(frames) / elapsed.Seconds()
	}
	for _, c := range fw.clients {
		r.Gaps += c.Gaps()
		r.Resyncs += c.Resyncs()
	}
	return r
}

func (fw *feedWatch) close() {
	if fw == nil {
		return
	}
	for _, c := range fw.clients {
		c.Close()
	}
}

// syncWriter serializes writes across goroutines. fmt.Fprintf always performs exactly one
// Write call per invocation, so wrapping the run's output writer with this is enough to keep
// the stage loop's prints and the event tailer's prints from interleaving mid-line.
type syncWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (s *syncWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.w.Write(p)
}

// The generator's own load, read every 10 s alongside the abort watch (CLO-158, "the producer
// is never the limit"): a stage whose generator was itself pegged proves nothing about the
// cell and must be rerun with more generators.

// genLoad reads the 1 minute load average from /proc/loadavg. On a box without /proc (darwin,
// where this binary is developed but never run for real) the read fails and it comes back
// zero rather than aborting the run.
//
// This is deliberately a different signal from gencpu below: a generator blocked on 24,000
// open sockets can show a load of 6 on 8 cores while burning a fraction of the CPU, and a
// genuinely pegged generator can show a load average that has not caught up yet inside one
// 10 s window (it decays over a full minute). The VOID rule needs the real one, gencpu; load
// is reported alongside it so the two can be read against each other, not used to derive it.
func genLoad() float64 {
	data, err := os.ReadFile("/proc/loadavg")
	if err != nil {
		return 0
	}
	fields := strings.Fields(string(data))
	if len(fields) == 0 {
		return 0
	}
	l, err := strconv.ParseFloat(fields[0], 64)
	if err != nil {
		return 0
	}
	return l
}

// cpuStat is one sample of the aggregate "cpu" line of /proc/stat: cumulative jiffies since
// boot, split just enough to compute a busy share between two samples.
type cpuStat struct {
	idle  uint64 // idle + iowait: time counted as not busy
	total uint64 // sum of every field on the line
}

// readCPUStat reads the current aggregate CPU jiffy counters. On a box without /proc (darwin)
// it fails, same as genLoad.
func readCPUStat() (cpuStat, error) {
	data, err := os.ReadFile("/proc/stat")
	if err != nil {
		return cpuStat{}, err
	}
	line := string(data)
	if i := strings.IndexByte(line, '\n'); i >= 0 {
		line = line[:i]
	}
	fields := strings.Fields(line)
	if len(fields) < 5 || fields[0] != "cpu" {
		return cpuStat{}, fmt.Errorf("unexpected /proc/stat line: %q", line)
	}
	vals := make([]uint64, 0, len(fields)-1)
	for _, f := range fields[1:] {
		v, err := strconv.ParseUint(f, 10, 64)
		if err != nil {
			return cpuStat{}, err
		}
		vals = append(vals, v)
	}
	var total uint64
	for _, v := range vals {
		total += v
	}
	// fields, in order: user nice system idle iowait irq softirq steal guest guest_nice.
	idle := vals[3] + vals[4]
	return cpuStat{idle: idle, total: total}, nil
}

// cpuBusyPercent is the true share of all cores busy between two samples of the same counters:
// 100 * (total_delta - idle_delta) / total_delta. Exactly the arithmetic the card asked for in
// place of load/vCPUs, which the 2026-08-27 NVMe writeup used only because it had nothing
// better on hand (docs/measurements/2026-08-27-nvme-ceiling-loadtest.md).
func cpuBusyPercent(prev, cur cpuStat) float64 {
	totalDelta := cur.total - prev.total
	if totalDelta == 0 {
		return 0
	}
	idleDelta := cur.idle - prev.idle
	if idleDelta > totalDelta {
		idleDelta = totalDelta
	}
	return float64(totalDelta-idleDelta) / float64(totalDelta) * 100
}

// cpuSampler turns readCPUStat's cumulative counters into a busy percent per call, by keeping
// the previous sample. The first call in a run (or the first after a read failure) has nothing
// to delta against and reports 0, the same "not aborting, not yet measured" behaviour as the
// darwin fallback.
type cpuSampler struct {
	have bool
	prev cpuStat
}

func (c *cpuSampler) sample() float64 {
	cur, err := readCPUStat()
	if err != nil {
		c.have = false
		return 0
	}
	if !c.have {
		c.prev, c.have = cur, true
		return 0
	}
	pct := cpuBusyPercent(c.prev, cur)
	c.prev = cur
	return pct
}

// voidPrefix marks a window whose generator was above 60% of its own cores: the window still
// counts (nothing aborts), but the stage it belongs to does not, and must be rerun.
func voidPrefix(cpuPct float64) (prefix string, void bool) {
	if cpuPct > 60 {
		return "VOID ", true
	}
	return "", false
}

func printVoidSummary(w io.Writer, n int) {
	if n == 0 {
		return
	}
	fmt.Fprintf(w, "VOID windows: %d (a stage with any VOID window does not count and must be rerun with more generators)\n", n)
}

// The event file: a deploy script (or an operator) appends "start <unix_millis> <label>" and
// "end <unix_millis> <label>" lines while the run is in flight, and clobberload prints one
// EVENT line per completed pair, summarizing exactly the requests that landed in that window.

// eventRecord is one request, timestamped by when it completed, kept only while -event-file is
// set: the event windows are read from these after the fact, once a pair's end line arrives.
type eventRecord struct {
	t time.Time
	s sample
}

// eventRecorder is the run's request history, queried by time window. It is not pruned: a
// campaign's -event-file windows can arrive at any point in the run, same as the per-stage
// tally already keeps every sample for the whole stage.
type eventRecorder struct {
	mu      sync.Mutex
	records []eventRecord
}

func newEventRecorder() *eventRecorder { return &eventRecorder{} }

func (r *eventRecorder) add(t time.Time, s sample) {
	r.mu.Lock()
	r.records = append(r.records, eventRecord{t: t, s: s})
	r.mu.Unlock()
}

// window returns every record with a timestamp in [start, end].
func (r *eventRecorder) window(start, end time.Time) []eventRecord {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]eventRecord, 0, len(r.records))
	for _, rec := range r.records {
		if !rec.t.Before(start) && !rec.t.After(end) {
			out = append(out, rec)
		}
	}
	return out
}

// eventWindowStats is the arithmetic behind one EVENT line.
type eventWindowStats struct {
	requests     int
	ok2xx        int
	err4xx       int
	err5xx       int
	transport    int
	marketHalted int
	rl429        int
	p99ms        float64
	maxMs        float64
	heldOver2s   int
}

func computeEventWindow(records []eventRecord) eventWindowStats {
	var w eventWindowStats
	durs := make([]time.Duration, 0, len(records))
	for _, rec := range records {
		w.requests++
		durs = append(durs, rec.s.d)
		switch rec.s.out {
		case outOK:
			w.ok2xx++
		case outRateLimited:
			w.rl429++
		case outServer:
			w.err5xx++
		case outTransport:
			w.transport++
		case outRefused:
			w.err4xx++
		}
		if rec.s.code == "market_halted" {
			w.marketHalted++
		}
		if rec.s.d > 2*time.Second {
			w.heldOver2s++
		}
	}
	w.p99ms = ms(percentile(durs, 0.99))
	w.maxMs = ms(maxOf(durs))
	return w
}

// formatEventLine renders one EVENT line. open marks an unterminated start flushed at the run's
// end: the window still runs from startMs to endMs (the run's own end), it is just labeled so.
func formatEventLine(label string, startMs, endMs int64, w eventWindowStats, open bool) string {
	suffix := ""
	if open {
		suffix = " (open)"
	}
	return fmt.Sprintf(
		"EVENT %s %d..%d requests=%d 2xx=%d 4xx=%d 5xx=%d transport=%d market_halted=%d 429=%d p99_ms=%.1f max_ms=%.1f held_over_2s=%d%s",
		label, startMs, endMs, w.requests, w.ok2xx, w.err4xx, w.err5xx, w.transport, w.marketHalted, w.rl429, w.p99ms, w.maxMs, w.heldOver2s, suffix)
}

// parseEventLine parses one event-file line. A line that is not exactly "kind millis label"
// with kind one of start/end and millis a valid integer is refused.
func parseEventLine(line string) (kind string, millis int64, label string, ok bool) {
	fields := strings.Fields(line)
	if len(fields) != 3 {
		return "", 0, "", false
	}
	if fields[0] != "start" && fields[0] != "end" {
		return "", 0, "", false
	}
	v, err := strconv.ParseInt(fields[1], 10, 64)
	if err != nil {
		return "", 0, "", false
	}
	return fields[0], v, fields[2], true
}

func msToTime(millis int64) time.Time { return time.UnixMilli(millis) }

// eventTracker pairs start and end lines by label.
type eventTracker struct {
	open map[string]int64
}

func newEventTracker() *eventTracker { return &eventTracker{open: map[string]int64{}} }

// handleLine feeds one event-file line through the tracker, printing the EVENT line for a
// completed pair, or a warning for a malformed line or an end with no matching start.
func handleLine(line string, tracker *eventTracker, recorder *eventRecorder, out io.Writer) {
	if strings.TrimSpace(line) == "" {
		return
	}
	kind, millis, label, ok := parseEventLine(line)
	if !ok {
		fmt.Fprintf(out, "WARN event-file: malformed line: %q\n", line)
		return
	}
	switch kind {
	case "start":
		tracker.open[label] = millis
	case "end":
		startMs, had := tracker.open[label]
		if !had {
			fmt.Fprintf(out, "WARN event-file: end %q with no matching start\n", label)
			return
		}
		delete(tracker.open, label)
		stats := computeEventWindow(recorder.window(msToTime(startMs), msToTime(millis)))
		fmt.Fprintln(out, formatEventLine(label, startMs, millis, stats, false))
	}
}

// flushOpen reports every start that never saw a matching end, as of now: the run ended with
// the window still open.
func flushOpen(tracker *eventTracker, recorder *eventRecorder, out io.Writer) {
	now := time.Now()
	nowMs := now.UnixMilli()
	labels := make([]string, 0, len(tracker.open))
	for l := range tracker.open {
		labels = append(labels, l)
	}
	sort.Strings(labels)
	for _, label := range labels {
		startMs := tracker.open[label]
		stats := computeEventWindow(recorder.window(msToTime(startMs), now))
		fmt.Fprintln(out, formatEventLine(label, startMs, nowMs, stats, true))
	}
}

// tailEvents re-reads path once a second until ctx is done, feeding any newly complete lines
// (a line without a trailing newline is still being written and is left for the next read: the
// file is tiny, so re-reading it whole every second is simpler than tracking a byte offset
// against a concurrent writer) to the tracker, then flushes any window still open.
func tailEvents(ctx context.Context, path string, recorder *eventRecorder, out io.Writer) {
	tracker := newEventTracker()
	processed := 0
	process := func() {
		data, err := os.ReadFile(path)
		if err != nil {
			return
		}
		content := string(data)
		complete := content
		if !strings.HasSuffix(content, "\n") {
			if idx := strings.LastIndexByte(content, '\n'); idx >= 0 {
				complete = content[:idx+1]
			} else {
				complete = ""
			}
		}
		var lines []string
		if complete != "" {
			lines = strings.Split(strings.TrimRight(complete, "\n"), "\n")
		}
		for i := processed; i < len(lines); i++ {
			handleLine(lines[i], tracker, recorder, out)
		}
		processed = len(lines)
	}
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			process()
			flushOpen(tracker, recorder, out)
			return
		case <-ticker.C:
			process()
		}
	}
}

// run executes the stages. Rate is paced by one ticker per key handing permits to that key's
// workers, so no key exceeds its share of the stage's rate however fast the cell answers.
func run(ctx context.Context, cfg config, rawOut io.Writer) error {
	out := &syncWriter{w: rawOut}
	numMarkets := normInt(cfg.markets)
	numAccounts := normInt(cfg.accounts)
	conns := cfg.workers + 2
	clients := make([]*client, len(cfg.keys))
	for i, k := range cfg.keys {
		clients[i] = newClient(cfg.url, k, conns, cfg.idem)
	}
	markets, accounts, err := bootstrap(ctx, cfg, clients, out)
	if err != nil {
		return err
	}
	var fw *feedWatch
	if cfg.ws > 0 {
		fw, err = openFeed(ctx, cfg, cfg.keys[0], accounts[0][0], out)
		if err != nil {
			return err
		}
		defer fw.close()
	}
	mix := profiles[cfg.profile]

	var recorder *eventRecorder
	if cfg.eventFile != "" {
		recorder = newEventRecorder()
		tailCtx, stopTail := context.WithCancel(context.Background())
		tailDone := make(chan struct{})
		go func() {
			defer close(tailDone)
			tailEvents(tailCtx, cfg.eventFile, recorder, out)
		}()
		defer func() { stopTail(); <-tailDone }()
	}

	var voidWindows int
	var cpuS cpuSampler
	defer func() { printVoidSummary(out, voidWindows) }()

	var seq atomic.Uint64
	for stage, target := range cfg.stages {
		if ctx.Err() != nil {
			return nil
		}
		fmt.Fprintf(out, "stage %d: %.0f req/s for %s across %d keys\n", stage+1, target, cfg.stageDur, len(cfg.keys))
		t := newTally()
		window := newTally()
		sctx, cancel := context.WithTimeout(ctx, cfg.stageDur)
		start := time.Now()
		var wg sync.WaitGroup
		// Each key gets its share of the target on its own ticker, and the tickers are PHASED: key
		// i fires at offset i/N of the period, so N keys tick at N evenly spaced instants and the
		// cell sees one smooth stream at the target rate whatever N is. Until 2026-09-06 every
		// ticker was created in the same instant and they all fired together, so N keys meant a
		// burst of N simultaneous requests every N/target seconds: at 400 keys and 100 req/s the
		// cell drained a burst of 400 every 4 s, which read as a cost per key (CLO-184: p50 336 ms
		// through the router and 48 ms direct, where 4 keys cost 7 ms, at the same offered load).
		perKey := target / float64(len(cfg.keys))
		period := time.Duration(float64(time.Second) / perKey)
		for i, c := range clients {
			permits := make(chan struct{}, cfg.workers)
			phase := period * time.Duration(i) / time.Duration(len(clients))
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer close(permits)
				select {
				case <-sctx.Done():
					return
				case <-time.After(phase):
				}
				tick := time.NewTicker(period)
				defer tick.Stop()
				for {
					select {
					case permits <- struct{}{}:
					default: // every worker busy: the cell is slower than the rate, and that is measured, not queued
					}
					select {
					case <-sctx.Done():
						return
					case <-tick.C:
					}
				}
			}()
			for j := 0; j < cfg.workers; j++ {
				wg.Add(1)
				account := accounts[i][j%numAccounts]
				market := markets[(i*cfg.workers+j)%numMarkets]
				go func(c *client, account, market string, n uint64, private bool) {
					defer wg.Done()
					w := &worker{c: c, account: account, market: market, mix: mix,
						rng: rand.New(rand.NewPCG(n, n^0x9e3779b97f4a7c15))}
					if private && fw != nil {
						w.acks = fw.acks
					}
					for range permits {
						if sctx.Err() != nil {
							return
						}
						s := w.op(sctx)
						if sctx.Err() != nil && s.out == outTransport {
							return // the stage ended mid-request; not the cell's fault
						}
						t.add(s)
						window.add(s)
						if recorder != nil {
							recorder.add(time.Now(), s)
						}
					}
				}(c, account, market, seq.Add(1), i == 0)
			}
		}

		// The abort watch: every 10 s, the last window's error share and p99.
		var aborted string
		watch := time.NewTicker(10 * time.Second)
	watching:
		for {
			select {
			case <-sctx.Done():
				break watching
			case <-watch.C:
				sent, counts, _, durs, _ := window.snapshot()
				window.reset()
				if sent == 0 {
					continue
				}
				bad := float64(counts[outServer]+counts[outTransport]) / float64(sent)
				p99 := percentile(durs, 0.99)
				load1, cpuPct := genLoad(), cpuS.sample()
				prefix, void := voidPrefix(cpuPct)
				if void {
					voidWindows++
				}
				fmt.Fprintf(out, "  %st+%3.0fs: %d req, p50 %.1f ms, p99 %.1f ms, 429 %d, refused %d, 5xx %d, transport %d, genload=%.2f gencpu=%.1f%%\n",
					prefix, time.Since(start).Seconds(), sent, ms(percentile(durs, 0.5)), ms(p99),
					counts[outRateLimited], counts[outRefused], counts[outServer], counts[outTransport], load1, cpuPct)
				if bad > cfg.errAbort {
					aborted = fmt.Sprintf("error share %.1f%% over %.1f%% in a 10 s window", bad*100, cfg.errAbort*100)
				} else if p99 > cfg.p99Abort {
					aborted = fmt.Sprintf("p99 %.1f ms over the %s bound in a 10 s window", ms(p99), cfg.p99Abort)
				}
				if aborted != "" {
					cancel()
					break watching
				}
			}
		}
		watch.Stop()
		cancel()
		wg.Wait()
		elapsed := time.Since(start)
		r := report(stage+1, target, elapsed, t, fw.stageReport(elapsed), aborted)
		line, _ := json.Marshal(r)
		fmt.Fprintf(out, "RESULT %s\n", line)
		if aborted != "" {
			fmt.Fprintf(out, "ABORT stage %d: %s\n", stage+1, aborted)
			return nil
		}
		if ctx.Err() != nil {
			fmt.Fprintln(out, "STOPPED by signal")
			return nil
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(cfg.pause):
		}
	}
	fmt.Fprintln(out, "DONE all stages")
	return nil
}
