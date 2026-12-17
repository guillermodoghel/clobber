package main

// The cross maker's tests: the quoting math as pure functions (cross, half spread, tick and lot
// grids, inventory bands), then the loop itself against the fake API and a real cell, with the
// reference exchange an httptest server so nothing here touches the network.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

// --- the pure math ---

func TestReferenceMidRefusesABookItCannotTrust(t *testing.T) {
	mid, err := refMid("199.99000000", "200.01000000")
	if err != nil || mid != 20000000000 {
		t.Fatalf("mid of 199.99/200.01 = %d (%v), want 200.00 at scale 8", mid, err)
	}
	if mid, err := refMid("0.39990000", "0.40010000"); err != nil || mid != 40000000 {
		t.Fatalf("mid of the ADA book = %d (%v), want 0.40 at scale 8", mid, err)
	}
	for _, c := range []struct{ name, bid, ask string }{
		{"empty side", "0", "200.01"},
		{"crossed", "200.02", "200.01"},
		{"absurd spread", "190.00", "200.00"},
		{"not a decimal", "one hundred", "200.00"},
	} {
		if _, err := refMid(c.bid, c.ask); err == nil {
			t.Errorf("%s: a %s/%s book was accepted", c.name, c.bid, c.ask)
		}
	}
}

func TestTheCrossIsTheRatioOfTheTwoReferences(t *testing.T) {
	sol, err := refMid("199.99000000", "200.01000000")
	if err != nil {
		t.Fatalf("SOLUSDT: %v", err)
	}
	ada, err := refMid("0.39990000", "0.40010000")
	if err != nil {
		t.Fatalf("ADAUSDT: %v", err)
	}
	// 200 USDT per SOL over 0.40 USDT per ADA is 500 ADA per SOL, in ADA minor units (scale 6).
	cross, err := crossMinor(sol, ada, 6)
	if err != nil || cross != 500_000000 {
		t.Fatalf("cross = %d (%v), want 500.000000", cross, err)
	}
	// A ratio that does not divide evenly rounds to the nearest minor unit and no further: this
	// is where a float would start drifting.
	sol, _ = refMid("100.00000000", "100.00000000")
	ada, _ = refMid("0.30000000", "0.30000000")
	cross, err = crossMinor(sol, ada, 6)
	if err != nil || cross != 333_333333 {
		t.Fatalf("100/0.3 = %d (%v), want 333.333333", cross, err)
	}
	if _, err := crossMinor(sol, 0, 6); err == nil {
		t.Error("a zero denominator produced a cross")
	}
}

func TestTheHalfSpreadStraddlesTheCross(t *testing.T) {
	bid, ask, err := spreadQuotes(500_000000, 40)
	if err != nil || bid != 498_000000 || ask != 502_000000 {
		t.Fatalf("40 bps around 500 = %d/%d (%v), want 498.000000/502.000000", bid, ask, err)
	}
	// Rounding widens, never narrows: the bid floors, the ask ceils.
	bid, ask, err = spreadQuotes(333_333333, 40)
	if err != nil {
		t.Fatalf("spread: %v", err)
	}
	if bid != 331_999999 || ask != 334_666667 {
		t.Fatalf("40 bps around 333.333333 = %d/%d, want 331.999999/334.666667", bid, ask)
	}
	if _, _, err := spreadQuotes(500_000000, 10000); err == nil {
		t.Error("a 100 percent half spread was accepted")
	}
	if _, _, err := spreadQuotes(0, 40); err == nil {
		t.Error("a zero cross was accepted")
	}
}

// corridorMath is the SOL-ADA grid the plan specifies, with the base scale the pair rule forces
// (see TestBootstrapExplainsThePairGridRefusal): tick 0.01 ADA, lot 0.001 SOL.
func corridorMath(t *testing.T) *marketMath {
	t.Helper()
	mk, err := newMarketMath(wireMarket{
		Symbol: "SOL-ADA", Kind: "pair", Status: "open",
		TickSize: "0.010000", LotSize: "0.001",
		MinPrice: "0.010000", MaxPrice: "10000.000000",
		SettlementCurrency: "ADA", BaseCurrency: "SOL",
	}, map[string]int{"ADA": 6, "SOL": 3})
	if err != nil {
		t.Fatalf("corridor math: %v", err)
	}
	return mk
}

func TestQuotesLandOnTheTickAndLotGrid(t *testing.T) {
	mk := corridorMath(t)

	// A price between two ticks: the bid falls to the tick below, the ask climbs to the one
	// above, so the quoted spread is never thinner than asked for.
	bidT, ok := mk.bidTicks(498_004999)
	if !ok || mk.priceStr(bidT) != "498.000000" {
		t.Fatalf("bid ticks for 498.004999: %s (ok %v), want 498.000000", mk.priceStr(bidT), ok)
	}
	askT, ok := mk.askTicks(502_004999)
	if !ok || mk.priceStr(askT) != "502.010000" {
		t.Fatalf("ask ticks for 502.004999: %s (ok %v), want 502.010000", mk.priceStr(askT), ok)
	}
	// Exactly on a tick stays where it is, both ways.
	bidT, _ = mk.bidTicks(498_000000)
	askT, _ = mk.askTicks(498_000000)
	if mk.priceStr(bidT) != "498.000000" || mk.priceStr(askT) != "498.000000" {
		t.Fatalf("an on-grid price moved: %s / %s", mk.priceStr(bidT), mk.priceStr(askT))
	}
	// Outside the market's bounds, no quote at all rather than a clamped one.
	if _, ok := mk.bidTicks(0); ok {
		t.Error("a bid below min_price was accepted")
	}
	if _, ok := mk.askTicks(10_001_000000); ok {
		t.Error("an ask above max_price was accepted")
	}

	// Size lots to the 0.001 grid.
	lots, err := mk.lotsOf("0.5")
	if err != nil || lots != 500 || mk.qtyStr(lots) != "0.500" {
		t.Fatalf("0.5 SOL = %d lots (%s), %v", lots, mk.qtyStr(lots), err)
	}
	if lots, err := mk.lotsOf("0.0015"); err == nil {
		t.Errorf("a size finer than the lot grid parsed as %d lots", lots)
	}
	if _, err := mk.lotsOf("0.0009"); err == nil {
		t.Error("a size below one lot was accepted")
	}

	// The notional of a quote, exact on this grid: 498 ADA times 0.5 SOL.
	cost, err := mk.notionalMinor(498_000000, 500)
	if err != nil || cost != 249_000000 {
		t.Fatalf("notional = %d (%v), want 249.000000 ADA", cost, err)
	}
}

func TestBaseMinorConversion(t *testing.T) {
	// The usual case: the lot grid is the base currency's own grid.
	if got, err := baseMinorOf(500, 1, 3, 3); err != nil || got != 500 {
		t.Fatalf("same grid: %d (%v), want 500", got, err)
	}
	// A finer currency than the lot grid: 0.5 SOL at scale 8 is 50000000 minor units.
	if got, err := baseMinorOf(500, 1, 3, 8); err != nil || got != 50_000_000 {
		t.Fatalf("finer currency: %d (%v), want 50000000", got, err)
	}
	// A coarser currency than the lot grid, and a lot that does not survive the conversion.
	if _, err := baseMinorOf(1, 1, 3, 0); err == nil {
		t.Error("a lot of 0.001 in a whole-unit currency converted without complaint")
	}
}

func TestInventoryBandsQuoteOnlyTheRecoveringSide(t *testing.T) {
	b := band{baseMin: 10_000, baseMax: 400_000, quoteMin: 2500_000000, quoteMax: 100000_000000}
	for _, c := range []struct {
		name             string
		base, quote      int64
		wantBid, wantAsk bool
	}{
		{"inside the band", 100_000, 25000_000000, true, true},
		{"short of base", 5_000, 25000_000000, true, false},
		{"long of base", 500_000, 25000_000000, false, true},
		{"short of settlement", 100_000, 100_000000, false, true},
		{"long of settlement", 100_000, 200000_000000, true, false},
		{"out of everything", 5_000, 100_000000, false, false},
		{"at the floor, still both", 10_000, 2500_000000, true, true},
	} {
		bid, ask := b.sides(c.base, c.quote)
		if bid != c.wantBid || ask != c.wantAsk {
			t.Errorf("%s: bid %v ask %v, want bid %v ask %v", c.name, bid, ask, c.wantBid, c.wantAsk)
		}
	}
	// A zero ceiling means no ceiling.
	open := band{baseMin: 10_000, quoteMin: 2500_000000}
	if bid, ask := open.sides(9_000_000, 9_000_000_000000); !bid || !ask {
		t.Errorf("an open ended band refused a fat balance: bid %v ask %v", bid, ask)
	}
}

func TestTheRefreshCadenceIsClampedToTheFloor(t *testing.T) {
	if got := clampRefresh(time.Second); got != minRefresh {
		t.Errorf("a one second cadence became %s, want %s", got, minRefresh)
	}
	if got := clampRefresh(0); got != minRefresh {
		t.Errorf("an unset cadence became %s, want %s", got, minRefresh)
	}
	if got := clampRefresh(30 * time.Second); got != 30*time.Second {
		t.Errorf("a slower cadence was changed to %s", got)
	}
}

// --- the cross maker's loop ---

// fakeTicker is the reference exchange: two symbols, prices the test moves, and a switch that
// takes it down.
type fakeTicker struct {
	mu     sync.Mutex
	prices map[string][2]string // symbol -> bid, ask
	down   bool
}

func (f *fakeTicker) set(symbol, bid, ask string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.prices[symbol] = [2]string{bid, ask}
}

func (f *fakeTicker) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.down {
		http.Error(w, "service unavailable", http.StatusServiceUnavailable)
		return
	}
	if r.URL.Path != "/api/v3/ticker/bookTicker" {
		http.NotFound(w, r)
		return
	}
	symbol := r.URL.Query().Get("symbol")
	p, ok := f.prices[symbol]
	if !ok {
		http.Error(w, "unknown symbol", http.StatusBadRequest)
		return
	}
	fmt.Fprintf(w, `{"symbol":%q,"bidPrice":%q,"bidQty":"1","askPrice":%q,"askQty":"1"}`,
		symbol, p[0], p[1])
}

func crossFixture(t *testing.T) (*fakeAPI, *fakeTicker, *crossMaker) {
	t.Helper()
	fake := newFakeAPI()
	fake.currencies["SOL"], fake.currencies["ADA"] = 3, 6
	fake.accounts["solada-mm"] = "acc_mm"
	fake.setBalance("acc_mm", "SOL", 100_000)
	fake.setBalance("acc_mm", "ADA", 25000_000000)
	api := httptest.NewServer(fake)
	t.Cleanup(api.Close)

	ticker := &fakeTicker{prices: map[string][2]string{
		"SOLUSDT": {"199.99000000", "200.01000000"},
		"ADAUSDT": {"0.39990000", "0.40010000"},
	}}
	ref := httptest.NewServer(ticker)
	t.Cleanup(ref.Close)

	c := newClient(api.URL, "ck_test_solada", 500)
	cc := crossConfig{
		market: "SOL-ADA", account: "solada-mm", numer: "SOLUSDT", denom: "ADAUSDT",
		refURL: ref.URL, halfSpreadBps: 40, size: "0.5", refresh: time.Minute,
		baseMin: "10", baseMax: "400", quoteMin: "2500", quoteMax: "100000",
	}
	mk := corridorMath(t)
	bnd, err := parseBand(cc, 3, 6)
	if err != nil {
		t.Fatalf("band: %v", err)
	}
	lots, err := mk.lotsOf(cc.size)
	if err != nil {
		t.Fatalf("lots: %v", err)
	}
	x := newCrossMaker(c, mk, "acc_mm", newBinanceRef(cc.refURL, cc.numer, cc.denom), cc, lots, 3, bnd,
		func(string, ...any) {})
	return fake, ticker, x
}

func TestCrossMakerQuotesRefreshesAndPullsWhenTheReferenceFails(t *testing.T) {
	fake, ticker, x := crossFixture(t)
	ctx := context.Background()

	// One cycle: a bid and an ask around the 500 ADA cross, at 40 bps either side, post_only.
	x.cycle(ctx)
	if len(fake.orders) != 2 {
		t.Fatalf("the first cycle placed %d orders, want 2: %+v", len(fake.orders), fake.orders)
	}
	bid, ask := fake.orders[0], fake.orders[1]
	if bid.Side != "buy" || bid.Price != "498.000000" || bid.Qty != "0.500" || !bid.PostOnly {
		t.Errorf("the bid is %+v, want buy 0.500 at 498.000000, post_only", bid)
	}
	if ask.Side != "sell" || ask.Price != "502.000000" || ask.Qty != "0.500" || !ask.PostOnly {
		t.Errorf("the ask is %+v, want sell 0.500 at 502.000000, post_only", ask)
	}
	// The first cycle cancels before it quotes: a previous process may have left orders resting.
	if fake.cancels != 1 {
		t.Errorf("the first cycle cancelled %d times, want 1", fake.cancels)
	}

	// The reference moves: cancel and replace at the new cross (210 / 0.40 = 525).
	ticker.set("SOLUSDT", "209.99000000", "210.01000000")
	x.cycle(ctx)
	if len(fake.orders) != 4 {
		t.Fatalf("the refresh placed %d orders in total, want 4", len(fake.orders))
	}
	if fake.cancels != 2 {
		t.Errorf("the refresh cancelled %d times in total, want 2", fake.cancels)
	}
	if got := fake.orders[2].Price; got != "522.900000" {
		t.Errorf("the refreshed bid is %s, want 522.900000", got)
	}
	if got := fake.orders[3].Price; got != "527.100000" {
		t.Errorf("the refreshed ask is %s, want 527.100000", got)
	}

	// The reference goes down: the quotes come off and nothing replaces them. An absent maker is
	// honest, a stale quote is not.
	ticker.mu.Lock()
	ticker.down = true
	ticker.mu.Unlock()
	x.cycle(ctx)
	if len(fake.orders) != 4 {
		t.Errorf("a cycle with no reference placed orders: %d in total", len(fake.orders))
	}
	if fake.cancels != 3 {
		t.Errorf("the quotes were not pulled: %d cancels in total, want 3", fake.cancels)
	}
	// Still down: nothing left to cancel, so no further requests are spent on it.
	x.cycle(ctx)
	if fake.cancels != 3 {
		t.Errorf("a second dark cycle cancelled again: %d in total, want 3", fake.cancels)
	}

	// The reference comes back: quoting resumes.
	ticker.mu.Lock()
	ticker.down = false
	ticker.mu.Unlock()
	x.cycle(ctx)
	if len(fake.orders) != 6 {
		t.Errorf("quoting did not resume: %d orders in total, want 6", len(fake.orders))
	}
}

func TestCrossMakerQuotesOneSideWhenInventoryLeavesTheBand(t *testing.T) {
	fake, _, x := crossFixture(t)
	ctx := context.Background()

	// Short of SOL: the recovering side is the bid, so the ask stays home.
	fake.setBalance("acc_mm", "SOL", 5_000)
	x.cycle(ctx)
	if len(fake.orders) != 1 || fake.orders[0].Side != "buy" {
		t.Fatalf("short of base, the maker placed %+v, want one buy", fake.orders)
	}

	// Short of ADA instead: the ask is what earns it back.
	fake.setBalance("acc_mm", "SOL", 100_000)
	fake.setBalance("acc_mm", "ADA", 100_000000)
	x.cycle(ctx)
	if len(fake.orders) != 2 || fake.orders[1].Side != "sell" {
		t.Fatalf("short of settlement, the maker placed %+v, want one sell", fake.orders)
	}

	// Out of both: no quotes at all, and the ones on the book come off.
	fake.setBalance("acc_mm", "SOL", 0)
	cancels := fake.cancels
	x.cycle(ctx)
	if len(fake.orders) != 2 {
		t.Errorf("a broke maker quoted: %+v", fake.orders)
	}
	if fake.cancels != cancels+1 {
		t.Errorf("a broke maker left its quotes on the book")
	}
}

// The fake API accepts anything; a real cell does not. This is the one that proves the quotes
// are placeable: on the grid, in lots, inside the bounds, post_only accepted, and cancel and
// replace leaving exactly one price per side on the book.
func TestCrossMakerQuotesARealCell(t *testing.T) {
	url, key := cellFixture(t)
	cfg := soladaTestConfig(url)
	cfg.key = key
	if err := bootstrapSolada(context.Background(), cfg, func(string, ...any) {}); err != nil {
		t.Fatalf("bootstrap: %v", err)
	}

	ticker := &fakeTicker{prices: map[string][2]string{
		"SOLUSDT": {"199.99000000", "200.01000000"},
		"ADAUSDT": {"0.39990000", "0.40010000"},
	}}
	ref := httptest.NewServer(ticker)
	defer ref.Close()
	cfg.cross = crossConfig{
		on: true, market: "SOL-ADA", account: "solada-mm",
		numer: "SOLUSDT", denom: "ADAUSDT", refURL: ref.URL,
		halfSpreadBps: 40, size: "0.5", refresh: time.Minute,
		baseMin: "10", baseMax: "400", quoteMin: "2500", quoteMax: "100000",
	}
	ctx := context.Background()
	x, err := newCrossMakerFor(ctx, cfg, func(f string, a ...any) { t.Logf(f, a...) })
	if err != nil {
		t.Fatalf("assembling the cross maker: %v", err)
	}
	c := newClient(url, key, 500)

	x.cycle(ctx)
	book, err := c.book(ctx, "SOL-ADA", 5)
	if err != nil {
		t.Fatalf("book: %v", err)
	}
	if len(book.Bids) != 1 || book.Bids[0][0] != "498.000000" || book.Bids[0][1] != "0.500" {
		t.Fatalf("bids after one cycle: %v, want one level of 0.500 at 498.000000", book.Bids)
	}
	if len(book.Asks) != 1 || book.Asks[0][0] != "502.000000" || book.Asks[0][1] != "0.500" {
		t.Fatalf("asks after one cycle: %v, want one level of 0.500 at 502.000000", book.Asks)
	}

	// The reference moves: the old quotes are gone, not stacked under the new ones.
	ticker.set("SOLUSDT", "209.99000000", "210.01000000")
	x.cycle(ctx)
	book, err = c.book(ctx, "SOL-ADA", 5)
	if err != nil {
		t.Fatalf("book: %v", err)
	}
	if len(book.Bids) != 1 || book.Bids[0][0] != "522.900000" {
		t.Fatalf("bids after the refresh: %v, want one level at 522.900000", book.Bids)
	}
	if len(book.Asks) != 1 || book.Asks[0][0] != "527.100000" {
		t.Fatalf("asks after the refresh: %v, want one level at 527.100000", book.Asks)
	}

	// The reference goes dark: the book empties.
	ticker.mu.Lock()
	ticker.down = true
	ticker.mu.Unlock()
	x.cycle(ctx)
	book, err = c.book(ctx, "SOL-ADA", 5)
	if err != nil {
		t.Fatalf("book: %v", err)
	}
	if len(book.Bids) != 0 || len(book.Asks) != 0 {
		t.Fatalf("the book still holds stale quotes: %v / %v", book.Bids, book.Asks)
	}
}

// A maker whose own resting quotes hold most of its inventory must still be able to requote:
// the cancel comes before the balances read, so the band and the affordability check measure
// what is free after the old quotes come off, not while they are still holding it.
func TestCrossMakerRequotesWhenItsOwnQuotesHoldTheInventory(t *testing.T) {
	url, key := cellFixture(t)
	cfg := soladaTestConfig(url)
	cfg.key = key
	// Stock for exactly one quote a side: 0.5 SOL, and 300 ADA against a 249 ADA bid.
	cfg.solada.stockBase, cfg.solada.stockQuote = "0.5", "300"
	if err := bootstrapSolada(context.Background(), cfg, func(string, ...any) {}); err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	ticker := &fakeTicker{prices: map[string][2]string{
		"SOLUSDT": {"199.99000000", "200.01000000"},
		"ADAUSDT": {"0.39990000", "0.40010000"},
	}}
	ref := httptest.NewServer(ticker)
	defer ref.Close()
	cfg.cross = crossConfig{
		on: true, market: "SOL-ADA", account: "solada-mm",
		numer: "SOLUSDT", denom: "ADAUSDT", refURL: ref.URL,
		halfSpreadBps: 40, size: "0.5", refresh: time.Minute,
		baseMin: "0", baseMax: "0", quoteMin: "0", quoteMax: "0",
	}
	ctx := context.Background()
	x, err := newCrossMakerFor(ctx, cfg, func(f string, a ...any) { t.Logf(f, a...) })
	if err != nil {
		t.Fatalf("assembling the cross maker: %v", err)
	}
	c := newClient(url, key, 500)

	x.cycle(ctx)
	ticker.set("SOLUSDT", "201.99000000", "202.01000000")
	x.cycle(ctx)
	book, err := c.book(ctx, "SOL-ADA", 5)
	if err != nil {
		t.Fatalf("book: %v", err)
	}
	if len(book.Bids) != 1 || len(book.Asks) != 1 {
		t.Fatalf("the maker locked itself out of requoting: bids %v, asks %v", book.Bids, book.Asks)
	}
	if book.Bids[0][0] != "502.980000" || book.Asks[0][0] != "507.020000" {
		t.Errorf("requoted at %s / %s, want 502.980000 / 507.030000", book.Bids[0][0], book.Asks[0][0])
	}
}

// The order body the existing bots send must not have changed shape: post_only is omitempty, so
// a maker or taker order serialises to exactly the bytes it did before the cross maker existed.
func TestOrderBodiesWithoutPostOnlyAreUnchanged(t *testing.T) {
	raw, err := json.Marshal(orderReq{Market: "SIM-RAIN", Side: "buy", Type: "limit", Price: "0.61", Qty: "15"})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	const want = `{"market":"SIM-RAIN","side":"buy","type":"limit","price":"0.61","qty":"15"}`
	if string(raw) != want {
		t.Errorf("the order body changed:\n got %s\nwant %s", raw, want)
	}
}

// The cross maker must never quote a market whose bounds cannot express the reference price:
// that is where a clamped quote would become a gift.
func TestCrossMakerStaysOutOfAMarketThatCannotHoldTheCross(t *testing.T) {
	fake, ticker, x := crossFixture(t)
	ticker.set("SOLUSDT", "9999999.00000000", "9999999.00000000")
	x.cycle(context.Background())
	if len(fake.orders) != 0 {
		t.Errorf("a cross outside the market's range was quoted anyway: %+v", fake.orders)
	}
}
