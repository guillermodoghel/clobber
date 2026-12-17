package main

// The corridor bootstrap's tests: a fake Clobber API it can be driven against (first run
// creates, second run finds everything and writes nothing, third run collides with a concurrent
// bootstrap and verifies instead of failing), and the same thing against a real cell, which is
// the only proof that clobberd accepts the corridor as specified. No network.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/gateway"
)

// --- the fake Clobber API: enough surface for the bootstrap and the cross maker ---

type fakeAPI struct {
	mu         sync.Mutex
	currencies map[string]int              // code -> scale
	markets    map[string]wireMarket       // symbol -> market
	accounts   map[string]string           // reference -> id
	balances   map[string]map[string]int64 // account id -> currency -> minor units
	held       map[string]map[string]int64
	// positions is the positions surface: account id -> market symbol -> signed qty string.
	// A market absent from an account's map is a market that account is flat in, exactly as
	// the real endpoint reports it, and pair markets never belong here at all.
	positions map[string]map[string]string
	// positionsDown, when set, makes the positions endpoint answer with this error, which is
	// how a test drives a wallet whose view can never go fresh.
	positionsDown *apiError
	calls         []string   // "METHOD /path" for every request served
	orders        []orderReq // every order placed
	cancels       int
	batches       int
	// hideOnce makes one GET report absence before the object appears: the shape of a racing
	// second run, where our GET misses and our POST collides.
	hideOnce map[string]bool
	// refuse, when set, answers an order the way the engine would refuse it. The order is
	// recorded either way, so a test can count attempts and not just placements.
	refuse func(orderReq) *apiError
}

func newFakeAPI() *fakeAPI {
	return &fakeAPI{
		currencies: map[string]int{},
		markets:    map[string]wireMarket{},
		accounts:   map[string]string{},
		balances:   map[string]map[string]int64{},
		held:       map[string]map[string]int64{},
		positions:  map[string]map[string]string{},
		hideOnce:   map[string]bool{},
	}
}

// countCalls counts requests to exactly one route, "METHOD /path".
func (f *fakeAPI) countCalls(call string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if c == call {
			n++
		}
	}
	return n
}

// setPosition puts one open position on an account, in the market's own quantity units, signed.
func (f *fakeAPI) setPosition(account, market, qty string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.positions[account] == nil {
		f.positions[account] = map[string]string{}
	}
	f.positions[account][market] = qty
}

// setHeld reserves part of an account's balance, so available and total differ the way they do
// under a resting ladder.
func (f *fakeAPI) setHeld(account, currency string, minor int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.held[account] == nil {
		f.held[account] = map[string]int64{}
	}
	f.held[account][currency] = minor
}

func (f *fakeAPI) setBalance(account, currency string, minor int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.balances[account] == nil {
		f.balances[account] = map[string]int64{}
	}
	f.balances[account][currency] = minor
}

func (f *fakeAPI) hidden(key string) bool {
	if f.hideOnce[key] {
		delete(f.hideOnce, key)
		return true
	}
	return false
}

func fakeError(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	fmt.Fprintf(w, `{"error":{"code":%q,"message":%q,"request_id":"req_fake"}}`, code, message)
}

func (f *fakeAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, r.Method+" "+r.URL.Path)
	body := map[string]any{}
	if r.Body != nil {
		json.NewDecoder(r.Body).Decode(&body)
	}
	str := func(k string) string {
		s, _ := body[k].(string)
		return s
	}
	w.Header().Set("Content-Type", "application/json")

	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/v1/currencies":
		rows := []map[string]any{}
		if !f.hidden("currencies") {
			for code, scale := range f.currencies {
				rows = append(rows, map[string]any{"code": code, "scale": scale})
			}
		}
		json.NewEncoder(w).Encode(map[string]any{"data": rows})

	case r.Method == http.MethodPost && r.URL.Path == "/v1/currencies":
		code := str("code")
		scale := 0
		if n, ok := body["scale"].(float64); ok {
			scale = int(n)
		}
		if _, exists := f.currencies[code]; exists {
			fakeError(w, http.StatusConflict, "already_exists",
				"currency "+code+" is already configured in this environment")
			return
		}
		f.currencies[code] = scale
		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(map[string]any{"code": code, "scale": scale})

	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/markets/"):
		symbol := strings.TrimPrefix(r.URL.Path, "/v1/markets/")
		m, ok := f.markets[symbol]
		if !ok || f.hidden("market:"+symbol) {
			fakeError(w, http.StatusNotFound, "not_found", "no such market: "+symbol)
			return
		}
		json.NewEncoder(w).Encode(m)

	case r.Method == http.MethodPost && r.URL.Path == "/v1/markets":
		symbol := str("symbol")
		if _, exists := f.markets[symbol]; exists {
			fakeError(w, http.StatusConflict, "already_exists", "symbol "+symbol+" is already taken")
			return
		}
		scale := f.currencies[str("settlement_currency")]
		render := func(s string) string {
			v, err := parseDec(s, scale)
			if err != nil {
				return s
			}
			return formatDec(v, scale)
		}
		maker, _ := body["maker_fee_bps"].(float64)
		taker, _ := body["taker_fee_bps"].(float64)
		m := wireMarket{
			Symbol: symbol, Kind: str("kind"), Status: "open",
			TickSize: render(str("tick_size")), LotSize: str("lot_size"),
			MinPrice: render(str("min_price")), MaxPrice: render(str("max_price")),
			SettlementCurrency: str("settlement_currency"), BaseCurrency: str("base_currency"),
			MakerFeeBps: int32(maker), TakerFeeBps: int32(taker),
		}
		f.markets[symbol] = m
		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(m)

	case r.Method == http.MethodGet && r.URL.Path == "/v1/accounts":
		rows := []map[string]any{}
		ref := r.URL.Query().Get("reference")
		if id, ok := f.accounts[ref]; ok && !f.hidden("account:"+ref) {
			rows = append(rows, map[string]any{"id": id, "reference": ref})
		}
		json.NewEncoder(w).Encode(map[string]any{"data": rows})

	case r.Method == http.MethodPost && r.URL.Path == "/v1/accounts":
		ref := str("reference")
		if _, exists := f.accounts[ref]; exists {
			fakeError(w, http.StatusConflict, "already_exists",
				"reference "+ref+" is already used by another account")
			return
		}
		id := fmt.Sprintf("acc_fake%d", len(f.accounts)+1)
		f.accounts[ref] = id
		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(map[string]any{"id": id, "reference": ref})

	case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/positions"):
		if f.positionsDown != nil {
			fakeError(w, f.positionsDown.Status, f.positionsDown.Code, f.positionsDown.Message)
			return
		}
		id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v1/accounts/"), "/positions")
		rows := []map[string]any{}
		for market, qty := range f.positions[id] {
			rows = append(rows, map[string]any{"market": market, "qty": qty, "currency": "USDC"})
		}
		json.NewEncoder(w).Encode(map[string]any{"account": id, "positions": rows})

	case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/balances"):
		id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v1/accounts/"), "/balances")
		rows := []wireBalance{}
		for cur, total := range f.balances[id] {
			scale := f.currencies[cur]
			held := f.held[id][cur]
			rows = append(rows, wireBalance{
				Currency:  cur,
				Total:     formatDec(total, scale),
				Held:      formatDec(held, scale),
				Available: formatDec(total-held, scale),
			})
		}
		json.NewEncoder(w).Encode(map[string]any{"account": id, "balances": rows})

	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/credits"):
		id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v1/accounts/"), "/credits")
		cur := str("currency")
		amount, err := parseDec(str("amount"), f.currencies[cur])
		if err != nil {
			fakeError(w, http.StatusBadRequest, "invalid_request", err.Error())
			return
		}
		if f.balances[id] == nil {
			f.balances[id] = map[string]int64{}
		}
		f.balances[id][cur] += amount
		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(map[string]any{"account": id, "currency": cur})

	case r.Method == http.MethodPost && r.URL.Path == "/v1/orders":
		var o orderReq
		raw, _ := json.Marshal(body)
		json.Unmarshal(raw, &o)
		f.orders = append(f.orders, o)
		if f.refuse != nil {
			if e := f.refuse(o); e != nil {
				fakeError(w, e.Status, e.Code, e.Message)
				return
			}
		}
		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(map[string]any{
			"id": fmt.Sprintf("ord_fake%d", len(f.orders)), "status": "open",
		})

	// The maker places its whole ladder here since 2026-09-06. The fake answers it the way the
	// gateway does: one entry per order, positional, an ack or a refusal, and a refused entry
	// never stops the ones after it. It records the same f.orders the single endpoint does, so
	// the tests that count what was attempted did not have to learn a new shape.
	case r.Method == http.MethodPost && r.URL.Path == "/v1/orders/batch":
		if r.Header.Get("Idempotency-Key") != "" {
			fakeError(w, http.StatusBadRequest, "invalid_request",
				"the batch endpoint does not accept an Idempotency-Key")
			return
		}
		var req struct {
			Orders []orderReq `json:"orders"`
		}
		raw, _ := json.Marshal(body)
		json.Unmarshal(raw, &req)
		f.batches++
		entries := make([]map[string]any, 0, len(req.Orders))
		for _, o := range req.Orders {
			f.orders = append(f.orders, o)
			if f.refuse != nil {
				if e := f.refuse(o); e != nil {
					entries = append(entries, map[string]any{
						"error": map[string]any{"code": e.Code, "message": e.Message},
					})
					continue
				}
			}
			entries = append(entries, map[string]any{
				"id": fmt.Sprintf("ord_fake%d", len(f.orders)), "status": "open",
			})
		}
		json.NewEncoder(w).Encode(map[string]any{"data": entries})

	case r.Method == http.MethodPost && r.URL.Path == "/v1/orders/cancel_all":
		f.cancels++
		json.NewEncoder(w).Encode(map[string]any{"cancelled": []string{}})

	default:
		fakeError(w, http.StatusNotFound, "not_found", "the fake does not serve "+r.URL.Path)
	}
}

// soladaTestConfig is the corridor as the tests drive it: the plan's numbers, with the base
// scale the pair grid rules allow (see TestBootstrapExplainsThePairGridRefusal).
func soladaTestConfig(baseURL string) config {
	return config{
		baseURL: baseURL, key: "ck_test_solada", rate: 500,
		solada: soladaConfig{
			market: "SOL-ADA", base: "SOL", baseScale: 3, quote: "ADA", quoteScale: 6,
			tick: "0.01", lot: "0.001", minPrice: "0.01", maxPrice: "10000",
			takerFee: 20, makerFee: -5,
			accounts: "solada-mm", stockBase: "100", stockQuote: "25000",
		},
	}
}

func TestBootstrapSoladaIsIdempotentAgainstAFakeAPI(t *testing.T) {
	fake := newFakeAPI()
	ts := httptest.NewServer(fake)
	defer ts.Close()
	cfg := soladaTestConfig(ts.URL)
	var lines []string
	logf := func(format string, args ...any) { lines = append(lines, fmt.Sprintf(format, args...)) }

	if err := bootstrapSolada(context.Background(), cfg, logf); err != nil {
		t.Fatalf("first run: %v", err)
	}
	if fake.currencies["SOL"] != 3 || fake.currencies["ADA"] != 6 {
		t.Fatalf("currencies after the first run: %v", fake.currencies)
	}
	m, ok := fake.markets["SOL-ADA"]
	if !ok {
		t.Fatal("the first run created no market")
	}
	if m.Kind != "pair" || m.BaseCurrency != "SOL" || m.SettlementCurrency != "ADA" ||
		m.TickSize != "0.010000" || m.LotSize != "0.001" || m.MaxPrice != "10000.000000" ||
		m.TakerFeeBps != 20 || m.MakerFeeBps != -5 {
		t.Fatalf("the market does not match the corridor spec: %+v", m)
	}
	id, ok := fake.accounts["solada-mm"]
	if !ok {
		t.Fatal("the first run created no market maker account")
	}
	if got := fake.balances[id]["SOL"]; got != 100_000 {
		t.Fatalf("SOL stock after the first run: %d, want 100.000", got)
	}
	if got := fake.balances[id]["ADA"]; got != 25000_000000 {
		t.Fatalf("ADA stock after the first run: %d, want 25000.000000", got)
	}
	creates := fake.countCalls("POST /v1/currencies") + fake.countCalls("POST /v1/markets") +
		fake.countCalls("POST /v1/accounts")
	if creates != 4 { // two currencies, one market, one account
		t.Fatalf("the first run made %d creation calls, want 4", creates)
	}

	// The second run: everything is there, so it creates nothing and credits nothing.
	before := len(fake.calls)
	if err := bootstrapSolada(context.Background(), cfg, logf); err != nil {
		t.Fatalf("second run: %v", err)
	}
	for _, c := range fake.calls[before:] {
		if strings.HasPrefix(c, "POST ") {
			t.Errorf("the second run wrote: %s", c)
		}
	}
	if got := fake.balances[id]["SOL"]; got != 100_000 {
		t.Fatalf("the second run moved the SOL stock to %d", got)
	}

	// A third run colliding with a concurrent one: every read misses, every write answers 409,
	// and the bootstrap verifies and carries on rather than failing the daily reset.
	fake.hideOnce["currencies"] = true
	fake.hideOnce["market:SOL-ADA"] = true
	fake.hideOnce["account:solada-mm"] = true
	if err := bootstrapSolada(context.Background(), cfg, logf); err != nil {
		t.Fatalf("third run (racing a concurrent bootstrap): %v", err)
	}
	if len(fake.markets) != 1 || len(fake.accounts) != 1 {
		t.Fatalf("the racing run duplicated objects: %d markets, %d accounts",
			len(fake.markets), len(fake.accounts))
	}
	if !strings.Contains(strings.Join(lines, "\n"), "created by another run") {
		t.Errorf("the racing run said nothing about the collision:\n%s", strings.Join(lines, "\n"))
	}
}

func TestBootstrapRefusesAnEnvironmentThatDisagrees(t *testing.T) {
	fake := newFakeAPI()
	ts := httptest.NewServer(fake)
	defer ts.Close()
	cfg := soladaTestConfig(ts.URL)
	logf := func(string, ...any) {}
	if err := bootstrapSolada(context.Background(), cfg, logf); err != nil {
		t.Fatalf("first run: %v", err)
	}

	// A currency at the wrong scale is not fixable: scale is immutable in the engine.
	wrongScale := cfg
	wrongScale.solada.baseScale = 8
	if err := bootstrapSolada(context.Background(), wrongScale, logf); err == nil ||
		!strings.Contains(err.Error(), "scale is immutable") {
		t.Fatalf("a scale mismatch gave %v, want a refusal naming the immutability", err)
	}

	// Neither is a market grid: same symbol, different tick.
	wrongTick := cfg
	wrongTick.solada.tick = "0.05"
	if err := bootstrapSolada(context.Background(), wrongTick, logf); err == nil ||
		!strings.Contains(err.Error(), "tick_size") {
		t.Fatalf("a tick mismatch gave %v, want a refusal naming tick_size", err)
	}

	// A fee mismatch is a warning, not a refusal: fees are patchable.
	var lines []string
	wrongFee := cfg
	wrongFee.solada.takerFee = 30
	if err := bootstrapSolada(context.Background(), wrongFee,
		func(f string, a ...any) { lines = append(lines, fmt.Sprintf(f, a...)) }); err != nil {
		t.Fatalf("a fee mismatch refused the bootstrap: %v", err)
	}
	if !strings.Contains(strings.Join(lines, "\n"), "fix them by hand") {
		t.Errorf("the fee mismatch was not reported:\n%s", strings.Join(lines, "\n"))
	}
}

// --- the bootstrap against a real cell, which is the only test that proves the corridor is
// something clobberd will actually accept ---

func cellFixture(t *testing.T) (string, string) {
	t.Helper()
	cell, err := gateway.Open(t.TempDir())
	if err != nil {
		t.Fatalf("cell: %v", err)
	}
	t.Cleanup(func() { cell.Close() })
	key, err := cell.Bootstrap("ten_solada")
	if err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	if _, err := cell.Submit(context.Background(), engine.Command{
		Tenant: "ten_solada", Body: engine.ConfigureCurrency{Code: "USDC", Scale: 2},
	}); err != nil {
		t.Fatalf("seed currency: %v", err)
	}
	srv := gateway.NewServer(cell)
	gateway.RegisterV1(srv, cell)
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	return ts.URL, key
}

func TestBootstrapSoladaAgainstACell(t *testing.T) {
	url, key := cellFixture(t)
	cfg := soladaTestConfig(url)
	cfg.key = key
	logf := func(string, ...any) {}

	for run := 1; run <= 2; run++ {
		if err := bootstrapSolada(context.Background(), cfg, logf); err != nil {
			t.Fatalf("run %d: %v", run, err)
		}
	}

	c := newClient(url, key, 500)
	ctx := context.Background()
	m, found, err := c.market(ctx, "SOL-ADA")
	if err != nil || !found {
		t.Fatalf("reading the market back: %v (found %v)", err, found)
	}
	if m.Kind != "pair" || m.BaseCurrency != "SOL" || m.SettlementCurrency != "ADA" ||
		m.LotSize != "0.001" || m.TakerFeeBps != 20 || m.MakerFeeBps != -5 {
		t.Fatalf("the cell built a different market: %+v", m)
	}
	if same, err := sameDecimal(m.TickSize, "0.01"); err != nil || !same {
		t.Fatalf("tick_size came back %s", m.TickSize)
	}
	account, found, err := c.accountByReference(ctx, "solada-mm")
	if err != nil || !found {
		t.Fatalf("reading the account back: %v (found %v)", err, found)
	}
	balances, err := c.balances(ctx, account)
	if err != nil {
		t.Fatalf("balances: %v", err)
	}
	// Twice through the bootstrap, one stock: the top-up credits a difference, never the target.
	if got := balances["SOL"].Total; got != "100.000" {
		t.Errorf("SOL stock after two runs: %s, want 100.000", got)
	}
	if got := balances["ADA"].Total; got != "25000.000000" {
		t.Errorf("ADA stock after two runs: %s, want 25000.000000", got)
	}
	// Nothing else was touched: the environment still holds only what it started with plus the
	// corridor.
	scales, err := c.currencyScales(ctx)
	if err != nil {
		t.Fatalf("currencies: %v", err)
	}
	if len(scales) != 3 { // USDC from the fixture, plus SOL and ADA
		t.Errorf("the bootstrap left %d currencies behind: %v", len(scales), scales)
	}
	markets, err := c.openMarkets(ctx)
	if err != nil {
		t.Fatalf("markets: %v", err)
	}
	if len(markets) != 1 {
		t.Errorf("the bootstrap created %d markets, want 1", len(markets))
	}
}

// The corridor as the plan first wrote it (SOL at scale 8, lot "0.001") cannot exist:
// a pair market's lot_size must carry exactly the base currency's decimals, and then tick times
// lot has to land on the settlement grid. This test freezes both the refusal and the sentence
// the operator gets, which names the flag that resolves it. If the core ever relaxes the rule,
// this test fails and the corridor can move back to scale 8.
func TestBootstrapExplainsThePairGridRefusal(t *testing.T) {
	url, key := cellFixture(t)
	cfg := soladaTestConfig(url)
	cfg.key = key
	cfg.solada.baseScale = 8 // the plan's number

	err := bootstrapSolada(context.Background(), cfg, func(string, ...any) {})
	if err == nil {
		t.Fatal("SOL at scale 8 with lot 0.001 was accepted: the pair grid rule changed, revisit the corridor spec")
	}
	for _, want := range []string{"lot_size", "-solada-base-scale 3"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal does not mention %q:\n%v", want, err)
		}
	}
}
