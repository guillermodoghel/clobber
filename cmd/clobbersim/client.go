package main

// The REST client, written the way the docs tell a customer to write one: bearer auth,
// Clobber-Account per call, an Idempotency-Key on every POST, and rate limiting driven by the
// server's own headers. It keeps a local token bucket well under the environment's budget, reads
// Clobber-RateLimit-Remaining and sleeps out the reset when the server says it is nearly dry,
// and a 429 logs a warning, honours Retry-After and halves the local rate. This is the paying
// half of dogfooding: it proves those headers are usable by a machine.

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type client struct {
	base    string
	key     string
	http    *http.Client
	logf    func(string, ...any)
	idemRun string       // per-run prefix: reruns must never replay a previous run's records
	idemN   atomic.Int64 // per-request counter under the prefix
	// stats is the per market activity window every order goes into. Nil is fine and means
	// nobody is reporting, which is what the tests want.
	stats *stats

	mu       sync.Mutex
	rate     float64 // current budget, halved on 429, healing toward configured
	maxRate  float64
	tokens   float64
	last     time.Time
	sleepTil time.Time // server-imposed pause (Retry-After, or Remaining hitting zero)
}

func newClient(base, key string, rate float64) *client {
	var runID [8]byte
	rand.Read(runID[:])
	return &client{
		base:    strings.TrimRight(base, "/"),
		key:     key,
		http:    &http.Client{Timeout: 10 * time.Second},
		logf:    func(string, ...any) {},
		idemRun: hex.EncodeToString(runID[:]),
		rate:    rate,
		maxRate: rate,
		tokens:  rate,
		last:    time.Now(),
	}
}

// take blocks until the local bucket grants one request, honouring any server-imposed pause.
func (c *client) take(ctx context.Context) error {
	for {
		c.mu.Lock()
		now := time.Now()
		if now.Before(c.sleepTil) {
			wait := time.Until(c.sleepTil)
			c.mu.Unlock()
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(wait):
			}
			continue
		}
		c.tokens += now.Sub(c.last).Seconds() * c.rate
		// The bucket heals toward the configured rate at 10% per second of elapsed time, so a
		// halving is felt for a while and then forgotten.
		if c.rate < c.maxRate {
			c.rate += now.Sub(c.last).Seconds() * c.maxRate * 0.1
			if c.rate > c.maxRate {
				c.rate = c.maxRate
			}
		}
		if c.tokens > c.rate {
			c.tokens = c.rate
		}
		c.last = now
		if c.tokens >= 1 {
			c.tokens--
			c.mu.Unlock()
			return nil
		}
		need := time.Duration((1 - c.tokens) / c.rate * float64(time.Second))
		c.mu.Unlock()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(need):
		}
	}
}

// apiError is the documented error shape plus the status it arrived with.
type apiError struct {
	Status  int
	Code    string
	Message string
}

func (e *apiError) Error() string {
	return fmt.Sprintf("%d %s: %s", e.Status, e.Code, e.Message)
}

func isCode(err error, code string) bool {
	ae, ok := err.(*apiError)
	return ok && ae.Code == code
}

// do runs one request. POST bodies carry an Idempotency-Key and are retried once across a 429 or
// a transport error, which is exactly what the key is for.
func (c *client) do(ctx context.Context, method, path, account string, body, out any) error {
	var idem string
	if method == http.MethodPost {
		idem = fmt.Sprintf("sim_%s_%d", c.idemRun, c.idemN.Add(1))
	}
	return c.send(ctx, method, path, account, idem, true, body, out)
}

// doBatch is the one POST that must not carry an Idempotency-Key. The batch endpoint refuses
// one on purpose (it journals a command per entry, and the record machinery holds one command's
// events), so this sends without it, and without the transport retry the key is what makes safe:
// a batch that may or may not have landed is swept by listing open orders, which is what the
// maker already does for an ack lost the same way. A 429 is still retried, because a refusal
// means nothing reached the engine.
func (c *client) doBatch(ctx context.Context, path, account string, body, out any) error {
	return c.send(ctx, http.MethodPost, path, account, "", false, body, out)
}

// send is the request loop both of them share. retryTransport is false only where a repeat could
// place an order twice.
func (c *client) send(ctx context.Context, method, path, account, idem string, retryTransport bool, body, out any) error {
	for attempt := 0; ; attempt++ {
		if err := c.take(ctx); err != nil {
			return err
		}
		var rd io.Reader
		if body != nil {
			raw, err := json.Marshal(body)
			if err != nil {
				return err
			}
			rd = bytes.NewReader(raw)
		}
		req, err := http.NewRequestWithContext(ctx, method, c.base+path, rd)
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+c.key)
		if account != "" {
			req.Header.Set("Clobber-Account", account)
		}
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if idem != "" {
			req.Header.Set("Idempotency-Key", idem)
		}

		resp, err := c.http.Do(req)
		if err != nil {
			if attempt == 0 && retryTransport && ctx.Err() == nil {
				continue // the idempotency key makes this retry safe
			}
			return err
		}
		data, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			return err
		}
		c.observeLimits(resp)

		if resp.StatusCode == http.StatusTooManyRequests {
			c.backOff(resp)
			if attempt == 0 {
				continue
			}
		}
		if resp.StatusCode >= 400 {
			var e struct {
				Error struct {
					Code    string `json:"code"`
					Message string `json:"message"`
				} `json:"error"`
			}
			json.Unmarshal(data, &e)
			return &apiError{Status: resp.StatusCode, Code: e.Error.Code, Message: e.Error.Message}
		}
		if out != nil {
			if err := json.Unmarshal(data, out); err != nil {
				return fmt.Errorf("decoding %s %s: %w", method, path, err)
			}
		}
		return nil
	}
}

// observeLimits reads the rate limit headers off every response and pauses before the server
// would have to refuse: when Remaining hits zero, the next request waits out Reset.
func (c *client) observeLimits(resp *http.Response) {
	rem, err1 := strconv.Atoi(resp.Header.Get("Clobber-RateLimit-Remaining"))
	reset, err2 := strconv.ParseFloat(resp.Header.Get("Clobber-RateLimit-Reset"), 64)
	if err1 != nil || err2 != nil {
		return
	}
	if rem < 1 && reset > 0 {
		c.mu.Lock()
		til := time.Now().Add(time.Duration(reset * float64(time.Second)))
		if til.After(c.sleepTil) {
			c.sleepTil = til
		}
		c.mu.Unlock()
	}
}

// backOff is the 429 path: warn, halve the local rate, honour Retry-After.
func (c *client) backOff(resp *http.Response) {
	c.mu.Lock()
	c.rate = c.rate / 2
	if c.rate < 1 {
		c.rate = 1
	}
	if s, err := strconv.ParseFloat(resp.Header.Get("Retry-After"), 64); err == nil && s > 0 {
		til := time.Now().Add(time.Duration(s * float64(time.Second)))
		if til.After(c.sleepTil) {
			c.sleepTil = til
		}
	}
	rate := c.rate
	c.mu.Unlock()
	c.logf("rate limited (429): local budget halved to %.1f/s", rate)
}

// --- the calls the bots make, all documented surface ---

type wireMarket struct {
	Symbol             string `json:"symbol"`
	Kind               string `json:"kind"`
	Status             string `json:"status"`
	TickSize           string `json:"tick_size"`
	LotSize            string `json:"lot_size"`
	MinPrice           string `json:"min_price"`
	MaxPrice           string `json:"max_price"`
	SettlementCurrency string `json:"settlement_currency"`
	BaseCurrency       string `json:"base_currency"`
	MakerFeeBps        int32  `json:"maker_fee_bps"`
	TakerFeeBps        int32  `json:"taker_fee_bps"`
}

func (c *client) openMarkets(ctx context.Context) ([]wireMarket, error) {
	var out []wireMarket
	cursor := ""
	for {
		path := "/v1/markets?status=open&limit=200"
		if cursor != "" {
			path += "&cursor=" + cursor
		}
		var page struct {
			Data       []wireMarket `json:"data"`
			NextCursor string       `json:"next_cursor"`
		}
		if err := c.do(ctx, http.MethodGet, path, "", nil, &page); err != nil {
			return nil, err
		}
		out = append(out, page.Data...)
		if page.NextCursor == "" {
			return out, nil
		}
		cursor = page.NextCursor
	}
}

func (c *client) currencyScales(ctx context.Context) (map[string]int, error) {
	var page struct {
		Data []struct {
			Code  string `json:"code"`
			Scale int    `json:"scale"`
		} `json:"data"`
	}
	if err := c.do(ctx, http.MethodGet, "/v1/currencies", "", nil, &page); err != nil {
		return nil, err
	}
	scales := map[string]int{}
	for _, cur := range page.Data {
		scales[cur.Code] = cur.Scale
	}
	return scales, nil
}

func (c *client) createAccount(ctx context.Context, reference string) (string, error) {
	var resp struct {
		ID string `json:"id"`
	}
	err := c.do(ctx, http.MethodPost, "/v1/accounts", "",
		map[string]string{"reference": reference}, &resp)
	return resp.ID, err
}

func (c *client) credit(ctx context.Context, account, currency, amount string) error {
	return c.do(ctx, http.MethodPost, "/v1/accounts/"+account+"/credits", "",
		map[string]string{"currency": currency, "amount": amount}, nil)
}

type wireBook struct {
	Bids [][2]string `json:"bids"`
	Asks [][2]string `json:"asks"`
}

func (c *client) book(ctx context.Context, symbol string, depth int) (wireBook, error) {
	var b wireBook
	err := c.do(ctx, http.MethodGet,
		fmt.Sprintf("/v1/markets/%s/book?depth=%d", symbol, depth), "", nil, &b)
	return b, err
}

type orderReq struct {
	Market      string `json:"market"`
	Side        string `json:"side"`
	Type        string `json:"type"`
	Price       string `json:"price,omitempty"`
	Qty         string `json:"qty"`
	TimeInForce string `json:"time_in_force,omitempty"`
	// PostOnly is omitempty on purpose: the bots that never set it send exactly the body they
	// sent before this field existed.
	PostOnly bool `json:"post_only,omitempty"`
}

type orderAck struct {
	ID     string     `json:"id"`
	Status string     `json:"status"`
	Fills  []wireFill `json:"fills"`
}

type wireFill struct {
	Qty string `json:"qty"`
	// Price is read by the flow crowd only (flow.go): a fill's price is the last trade the crowd
	// saw in that market and, on a buy, what the trader paid.
	Price string `json:"price"`
}

func (c *client) place(ctx context.Context, account string, o orderReq) (orderAck, error) {
	var ack orderAck
	err := c.do(ctx, http.MethodPost, "/v1/orders", account, o, &ack)
	// Every order any bot places funnels through here, which is why the counting lives here and
	// not in four bots that would each have to remember to do it (stats.go).
	c.stats.record(o.Market, ack, err)
	return ack, err
}

// batchEntry mirrors one element of the batch response: the ack fields when the entry was
// accepted, an error object when it was refused. The array is positional, so an entry is read
// against the order that produced it.
type batchEntry struct {
	orderAck
	Error *struct {
		Code    string `json:"code"`
		Message string `json:"message"`
		Param   string `json:"param,omitempty"`
	} `json:"error,omitempty"`
}

// err turns a refused entry into the same *apiError a single placement would have returned, so
// callers keep one error vocabulary whichever endpoint they used.
func (e batchEntry) err() error {
	if e.Error == nil {
		return nil
	}
	return &apiError{Status: http.StatusOK, Code: e.Error.Code, Message: e.Error.Message}
}

// batch places a whole ladder in one request. A maker quoting three levels a side used to spend
// six placements plus a cancel per requote per market, which at three markets did not fit the
// request budget, so the ladder was rebuilt slower than it was consumed and the book spent much
// of its time half empty (measured 2026-09-06: two sides in 5 of 12 samples a minute apart).
// This makes a requote two requests whatever the ladder's depth.
func (c *client) batch(ctx context.Context, account string, orders []orderReq) ([]batchEntry, error) {
	if len(orders) == 0 {
		return nil, nil
	}
	var out struct {
		Data []batchEntry `json:"data"`
	}
	body := struct {
		Orders []orderReq `json:"orders"`
	}{orders}
	if err := c.doBatch(ctx, "/v1/orders/batch", account, body, &out); err != nil {
		return nil, err
	}
	// Positional by contract; a short answer is a broken one and is not guessed at.
	if len(out.Data) != len(orders) {
		return nil, fmt.Errorf("batch answered %d entries for %d orders", len(out.Data), len(orders))
	}
	for i, entry := range out.Data {
		c.stats.record(orders[i].Market, entry.orderAck, entry.err())
	}
	return out.Data, nil
}

func (c *client) cancel(ctx context.Context, account, orderID string) error {
	return c.do(ctx, http.MethodDelete, "/v1/orders/"+orderID, account, nil, nil)
}

// wireOrder is the part of an order body the flow crowd reads back from a cancel.
type wireOrder struct {
	ID        string `json:"id"`
	Status    string `json:"status"`
	Side      string `json:"side"`
	Price     string `json:"price"`
	FilledQty string `json:"filled_qty"`
}

// cancelOrder is cancel for a caller that wants to know how the order ended: the contract
// answers a cancel of an order that already reached a terminal state with 200 and the order
// unchanged, so a resting bid that filled comes back with its filled_qty.
func (c *client) cancelOrder(ctx context.Context, account, orderID string) (wireOrder, error) {
	var o wireOrder
	err := c.do(ctx, http.MethodDelete, "/v1/orders/"+orderID, account, nil, &o)
	return o, err
}

// cancelAllFor drops every resting order the account holds in every market: the flow crowd's
// way out, one request per trader, stragglers included.
func (c *client) cancelAllFor(ctx context.Context, account string) error {
	return c.do(ctx, http.MethodPost, "/v1/orders/cancel_all", account, map[string]string{}, nil)
}

// openOrders lists the account's live orders in one market, for the straggler sweep: an ack
// lost to a transport error leaves an order resting that the bot never learned the id of.
func (c *client) openOrders(ctx context.Context, account, market string) ([]string, error) {
	var page struct {
		Data []struct {
			ID     string `json:"id"`
			Market string `json:"market"`
			Status string `json:"status"`
		} `json:"data"`
	}
	if err := c.do(ctx, http.MethodGet, "/v1/orders?limit=200", account, nil, &page); err != nil {
		return nil, err
	}
	var ids []string
	for _, o := range page.Data {
		if o.Market != market {
			continue
		}
		if o.Status == "open" || o.Status == "partially_filled" {
			ids = append(ids, o.ID)
		}
	}
	return ids, nil
}

// wirePosition is one row of GET /v1/accounts/{id}/positions. Qty is signed: negative is short.
// A market the account is flat in is omitted, and a pair market never appears at all, because
// what a pair moves is the base currency and the balances surface already reports that.
type wirePosition struct {
	Market string `json:"market"`
	Qty    string `json:"qty"`
}

// positions reads the account's open positions across every market of the environment. One call
// answers for all of them, which is the whole reason the maker can stop polling fills per market:
// the endpoint is per account, and the bots share one maker account.
func (c *client) positions(ctx context.Context, account string) ([]wirePosition, error) {
	var body struct {
		Positions []wirePosition `json:"positions"`
	}
	if err := c.do(ctx, http.MethodGet, "/v1/accounts/"+account+"/positions", "", nil, &body); err != nil {
		return nil, err
	}
	return body.Positions, nil
}

// target is one environment the fleet should animate, as the control plane's
// targets endpoint lists them.
type target struct {
	Env string `json:"env"`
	Key string `json:"key"`
	// Rate is the pace the environment's panel asked for, taker arrivals per second per market
	// (pace.go); zero when the panel never set one, which means the -taker-rate default.
	Rate float64 `json:"rate,omitempty"`
	// Mode is how the environment is animated (CLO-286, flow.go): "maker_taker", today's bots
	// and the meaning of an absent field, or "flow", a crowd acting against the book the
	// environment already has. In flow mode Rate is actions per second across the whole
	// environment, not per market.
	Mode string `json:"mode,omitempty"`
	// Traders is the flow crowd's size; zero means -flow-traders.
	Traders int `json:"traders,omitempty"`
	// MaxLots is the largest order a flow trader places, in lots; zero means -flow-max-lots
	// (default 1: every crowd order is one unit).
	MaxLots int `json:"max_lots,omitempty"`
	// MintBase says whether the faucet stocks a pair market's base currency; absent follows
	// the mode (maker_taker mints, flow does not).
	MintBase *bool `json:"mint_base,omitempty"`
}

// fetchTargets polls the control plane's simulate_activity listing. Plain
// one-shot GET with the fleet token; the caller owns retry cadence.
func fetchTargets(ctx context.Context, url, token string) ([]target, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("targets endpoint answered %d", resp.StatusCode)
	}
	var body struct {
		Targets []target `json:"targets"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return nil, err
	}
	return body.Targets, nil
}

// --- the calls the Solada corridor adds: setup reads and writes, balances, cancel_all ---

// createCurrency configures one currency. A second call for the same code answers 409
// already_exists, which the bootstrap treats as success after verifying the scale.
func (c *client) createCurrency(ctx context.Context, code string, scale int) error {
	return c.do(ctx, http.MethodPost, "/v1/currencies", "",
		struct {
			Code  string `json:"code"`
			Scale int    `json:"scale"`
		}{code, scale}, nil)
}

// marketReq is the market creation body, the corridor's fields only: the bootstrap never sets
// closes_at, status or metadata, so a pair market it did not create is a market it leaves alone.
type marketReq struct {
	Symbol             string `json:"symbol"`
	Kind               string `json:"kind"`
	BaseCurrency       string `json:"base_currency"`
	SettlementCurrency string `json:"settlement_currency"`
	TickSize           string `json:"tick_size"`
	LotSize            string `json:"lot_size"`
	MinPrice           string `json:"min_price,omitempty"`
	MaxPrice           string `json:"max_price"`
	MakerFeeBps        int32  `json:"maker_fee_bps"`
	TakerFeeBps        int32  `json:"taker_fee_bps"`
}

func (c *client) createMarket(ctx context.Context, req marketReq) (wireMarket, error) {
	var m wireMarket
	err := c.do(ctx, http.MethodPost, "/v1/markets", "", req, &m)
	return m, err
}

// market reads one market by symbol. A missing market is (zero, false, nil): absence is an
// answer here, not a failure, because the bootstrap asks before it creates.
func (c *client) market(ctx context.Context, symbol string) (wireMarket, bool, error) {
	var m wireMarket
	err := c.do(ctx, http.MethodGet, "/v1/markets/"+symbol, "", nil, &m)
	if isCode(err, "not_found") {
		return wireMarket{}, false, nil
	}
	if err != nil {
		return wireMarket{}, false, err
	}
	return m, true, nil
}

// accountByReference resolves an account reference to its id, the lookup the bootstrap needs to
// stay idempotent: an account it created yesterday is found today instead of re-created.
func (c *client) accountByReference(ctx context.Context, reference string) (string, bool, error) {
	var page struct {
		Data []struct {
			ID        string `json:"id"`
			Reference string `json:"reference"`
		} `json:"data"`
	}
	path := "/v1/accounts?limit=200&reference=" + url.QueryEscape(reference)
	if err := c.do(ctx, http.MethodGet, path, "", nil, &page); err != nil {
		return "", false, err
	}
	for _, a := range page.Data {
		if a.Reference == reference {
			return a.ID, true, nil
		}
	}
	return "", false, nil
}

type wireBalance struct {
	Currency  string `json:"currency"`
	Total     string `json:"total"`
	Held      string `json:"held"`
	Available string `json:"available"`
}

func (c *client) balances(ctx context.Context, account string) (map[string]wireBalance, error) {
	var body struct {
		Balances []wireBalance `json:"balances"`
	}
	if err := c.do(ctx, http.MethodGet, "/v1/accounts/"+account+"/balances", "", nil, &body); err != nil {
		return nil, err
	}
	out := map[string]wireBalance{}
	for _, b := range body.Balances {
		out[b.Currency] = b
	}
	return out, nil
}

// cancelAllIn drops every resting order the account holds in one market, tracked or not: one
// request instead of one per quote, and the straggler sweep for free. The cross maker cancels
// this way because the box it runs on counts requests and idempotency records.
func (c *client) cancelAllIn(ctx context.Context, account, market string) error {
	return c.do(ctx, http.MethodPost, "/v1/orders/cancel_all", account,
		map[string]string{"market": market}, nil)
}
