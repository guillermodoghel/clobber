package main

// Three things are load-bearing here: the import test that keeps clobbersim an honest public-API
// client (the deletability guarantee), the guards that keep it out of production, and a short
// end-to-end run against a real cell proving the bots put up a two-sided book and cross it.

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/gateway"
)

// TestSpeaksOnlyThePublicAPI is the mechanical form of the dogfooding rule: the binary may
// depend on nothing of the platform except feed/feedclient, which is itself wire-only by its own
// test. If this fails, someone reached into the core, and the sim stopped being evidence.
func TestSpeaksOnlyThePublicAPI(t *testing.T) {
	out, err := exec.Command("go", "list", "-deps", ".").Output()
	if err != nil {
		t.Fatalf("go list -deps: %v", err)
	}
	const module = "github.com/clobberhq/clobber"
	for _, dep := range strings.Fields(string(out)) {
		if !strings.HasPrefix(dep, module+"/") {
			continue
		}
		switch dep {
		case module + "/cmd/clobbersim", module + "/feed/feedclient":
			continue
		}
		t.Errorf("clobbersim depends on %s; it may only speak the public API", dep)
	}
}

func TestGuards(t *testing.T) {
	base := config{baseURL: "https://api-sandbox.clobberhq.com", key: "ck_test_abc"}
	if err := checkGuards(base); err != nil {
		t.Fatalf("sandbox host with a test key must run: %v", err)
	}
	local := base
	local.baseURL = "http://127.0.0.1:8080"
	if err := checkGuards(local); err != nil {
		t.Fatalf("localhost must run: %v", err)
	}

	live := base
	live.key = "ck_live_abc"
	if err := checkGuards(live); err == nil {
		t.Fatal("a live key must refuse to start")
	}
	live.allowProd = true
	if err := checkGuards(live); err == nil {
		t.Fatal("a live key must refuse to start even with -allow-production")
	}

	prod := base
	prod.baseURL = "https://api.clobberhq.com"
	if err := checkGuards(prod); err == nil {
		t.Fatal("the production host must refuse to start")
	}
	prod.allowProd = true
	if err := checkGuards(prod); err != nil {
		t.Fatalf("-allow-production must override the host guard: %v", err)
	}
}

func TestDecimalGrid(t *testing.T) {
	mk, err := newMarketMath(wireMarket{
		Symbol: "X", Kind: "binary", TickSize: "0.01", LotSize: "1",
		MinPrice: "0.00", MaxPrice: "1.00", SettlementCurrency: "USDC",
	}, map[string]int{"USDC": 2})
	if err != nil {
		t.Fatalf("market math: %v", err)
	}
	if mk.ticksTotal() != 100 {
		t.Fatalf("ticks in 0..1 by 0.01: %d", mk.ticksTotal())
	}
	if got := mk.priceStr(61); got != "0.61" {
		t.Fatalf("priceStr(61): %s", got)
	}
	if got := mk.qtyStr(15); got != "15" {
		t.Fatalf("qtyStr(15): %s", got)
	}
	ticks, err := mk.priceTicks("0.61")
	if err != nil || ticks != 61 {
		t.Fatalf("priceTicks: %d %v", ticks, err)
	}
	if _, err := mk.priceTicks("0.615"); err == nil {
		t.Fatal("an off-scale price parsed")
	}

	// A scalar-style grid with a nonzero floor and a coarse tick.
	sc, err := newMarketMath(wireMarket{
		Symbol: "S", Kind: "scalar", TickSize: "0.50", LotSize: "0.1",
		MinPrice: "10.00", MaxPrice: "20.00", SettlementCurrency: "USDC",
	}, map[string]int{"USDC": 2})
	if err != nil {
		t.Fatalf("scalar math: %v", err)
	}
	if sc.ticksTotal() != 20 {
		t.Fatalf("ticks in 10..20 by 0.5: %d", sc.ticksTotal())
	}
	if got := sc.priceStr(3); got != "11.50" {
		t.Fatalf("scalar priceStr(3): %s", got)
	}
	if got := sc.qtyStr(7); got != "0.7" {
		t.Fatalf("scalar qtyStr(7): %s", got)
	}
	if _, err := sc.priceTicks("11.25"); err == nil {
		t.Fatal("an off-grid price parsed")
	}
}

// The fair value walk has to actually go somewhere on a fine grid: GEMS-PLAY is ten thousand
// ticks wide, and a walk of one tick per requote drew a flat line on the demo's chart. It also
// has to stay inside the market's bounds, whatever the volatility regime does.
func TestTheFairValueWalkCoversGroundAndStaysInBounds(t *testing.T) {
	mk, err := newMarketMath(wireMarket{
		Symbol: "GEMS-PLAY", Kind: "pair", TickSize: "0.01", LotSize: "1",
		MinPrice: "0.01", MaxPrice: "100.00", SettlementCurrency: "PLAY",
		BaseCurrency: "GEMS",
	}, map[string]int{"PLAY": 2, "GEMS": 2})
	if err != nil {
		t.Fatalf("market math: %v", err)
	}
	total := mk.ticksTotal()

	m := newMaker(nil, mk, "acc_x", 3, time.Second, 7, func(string, ...any) {})
	lo, hi := m.fair, m.fair
	var biggest int64
	for i := 0; i < 5000; i++ {
		before := m.fair
		m.walkFair()
		if m.fair < 1 || m.fair > total-1 {
			t.Fatalf("the fair left the market's range: %d not in [1, %d]", m.fair, total-1)
		}
		if m.vol < 0.4 || m.vol > 3 {
			t.Fatalf("the volatility regime left its band: %f", m.vol)
		}
		if step := m.fair - before; step > biggest {
			biggest = step
		}
		if m.fair < lo {
			lo = m.fair
		}
		if m.fair > hi {
			hi = m.fair
		}
	}
	if span := hi - lo; span < total/20 {
		t.Errorf("the fair covered %d ticks of %d: the chart would read as a flat line", span, total)
	}
	if biggest <= 1 {
		t.Errorf("the biggest single step was %d tick: steps are not scaled to the grid", biggest)
	}
}

// The end-to-end run: against a fresh cell, the bots discover the market, fund themselves, put
// up a two-sided book and cross it, all through the public surface, inside seconds.
func TestBotsMakeALivelyBook(t *testing.T) {
	cell, err := gateway.Open(t.TempDir())
	if err != nil {
		t.Fatalf("cell: %v", err)
	}
	defer cell.Close()
	key, err := cell.Bootstrap("ten_sim")
	if err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	if _, err := cell.Submit(context.Background(), engine.Command{
		Tenant: "ten_sim",
		Body:   engine.ConfigureCurrency{Code: "USDC", Scale: 2},
	}); err != nil {
		t.Fatalf("currency: %v", err)
	}
	if _, err := cell.Submit(context.Background(), engine.Command{
		Tenant: "ten_sim",
		Body: engine.CreateMarket{
			Market: "mkt_sim", Symbol: "SIM-RAIN", MarketKd: engine.MarketKindBinary,
			Status: engine.MarketStatusOpen, SettlementCurrency: "USDC",
			TickSize: 1, LotSize: 1, QtyScale: 0, MinPrice: 0, MaxPrice: 100,
		},
	}); err != nil {
		t.Fatalf("market: %v", err)
	}
	srv := gateway.NewServer(cell)
	gateway.RegisterV1(srv, cell)
	ts := httptest.NewServer(srv)
	defer ts.Close()

	// Count trades straight off the fanout, the same seam the feed uses.
	trades := make(chan struct{}, 1024)
	sub := &gateway.Sub{Tenant: "ten_sim", AllMarkets: true}
	if err := cell.Subscribe(sub); err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	defer cell.Unsubscribe(sub)
	go func() {
		for batch := range sub.C {
			for i := range batch {
				if _, ok := batch[i].Body.(engine.Trade); ok {
					select {
					case trades <- struct{}{}:
					default:
					}
				}
			}
		}
	}()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, config{
			baseURL: ts.URL, key: key, rate: 500, seed: 42,
			bankroll: "100000", levels: 5, budgetPct: defaultBudgetPct,
			requote: 100 * time.Millisecond, takerRate: 10,
			// The wallet's cadence compresses with everything else here. In production it is
			// three seconds against a two second requote; at a hundred millisecond requote a
			// three second position would be thirty cycles old, which is not the ratio the
			// design is tuned for and not what this test is meant to exercise.
			position: 200 * time.Millisecond,
			discover: 500 * time.Millisecond,
			out:      testWriter{t},
		})
	}()

	deadline := time.After(20 * time.Second)
	select {
	case <-trades:
	case <-deadline:
		t.Fatal("no trade in 20s: the bots never crossed")
	case err := <-done:
		t.Fatalf("run returned early: %v", err)
	}

	// With a trade seen, the book should be two sided within a couple of requotes, and DEEP on
	// both sides: two levels each, which is CLO-194's own done criterion and the shape the
	// landing's hero needs. One level a side, which is what this asserted until 2026-09-08, was
	// satisfied by a maker quoting a single ask forever, which is exactly the bug that card
	// was filed for.
	deep := func() (bids, asks int) {
		cell.LocalCell().Read(func(st *engine.State) {
			if m, found := st.Market("ten_sim", "mkt_sim"); found {
				b, a := m.Book().Depth(5)
				bids, asks = len(b), len(a)
			}
		})
		return bids, asks
	}
	for i := 0; i < 100; i++ {
		if bids, asks := deep(); bids >= 2 && asks >= 2 {
			cancel()
			<-done
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	bids, asks := deep()
	t.Fatalf("the book never reached two levels a side: %d bids, %d asks", bids, asks)
}

type testWriter struct{ t *testing.T }

func (w testWriter) Write(p []byte) (int, error) {
	w.t.Logf("%s", strings.TrimRight(string(p), "\n"))
	return len(p), nil
}

// The fleet mode is the simulate_activity toggle's other half: environments
// appear in the targets listing and gain bots, disappear and lose them, with
// the maker's resting orders cancelled on the way out.
func TestFleetFollowsTheTargetsListing(t *testing.T) {
	cell, err := gateway.Open(t.TempDir())
	if err != nil {
		t.Fatalf("cell: %v", err)
	}
	defer cell.Close()
	key, err := cell.Bootstrap("ten_fleet")
	if err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	if _, err := cell.Submit(context.Background(), engine.Command{
		Tenant: "ten_fleet",
		Body:   engine.ConfigureCurrency{Code: "USDC", Scale: 2},
	}); err != nil {
		t.Fatalf("currency: %v", err)
	}
	if _, err := cell.Submit(context.Background(), engine.Command{
		Tenant: "ten_fleet",
		Body: engine.CreateMarket{
			Market: "mkt_fleet", Symbol: "FLEET-MKT", MarketKd: engine.MarketKindBinary,
			Status: engine.MarketStatusOpen, SettlementCurrency: "USDC",
			TickSize: 1, LotSize: 1, QtyScale: 0, MinPrice: 0, MaxPrice: 100,
		},
	}); err != nil {
		t.Fatalf("market: %v", err)
	}
	srv := gateway.NewServer(cell)
	gateway.RegisterV1(srv, cell)
	api := httptest.NewServer(srv)
	defer api.Close()

	// The control plane stand-in: one toggle we flip mid-test.
	var on atomic.Bool
	on.Store(true)
	targets := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok_fleet" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if on.Load() {
			fmt.Fprintf(w, `{"targets":[{"env":"e1","key":%q}]}`, key)
		} else {
			fmt.Fprint(w, `{"targets":[]}`)
		}
	}))
	defer targets.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	t.Setenv("CLOBBERSIM_TARGETS_TOKEN", "tok_fleet")
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, config{
			baseURL: api.URL, rate: 500, seed: 7,
			bankroll: "100000", levels: 2,
			requote: 100 * time.Millisecond, takerRate: 5,
			discover:     200 * time.Millisecond,
			out:          testWriter{t},
			targetsURL:   targets.URL,
			targetsToken: "tok_fleet",
		})
	}()

	bookState := func() (bids, asks int) {
		cell.LocalCell().Read(func(st *engine.State) {
			if m, ok := st.Market("ten_fleet", "mkt_fleet"); ok {
				b, a := m.Book().Depth(1)
				bids, asks = len(b), len(a)
			}
		})
		return
	}
	deadline := time.Now().Add(20 * time.Second)
	for {
		if b, a := bookState(); b > 0 && a > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the fleet never animated the toggled environment")
		}
		time.Sleep(100 * time.Millisecond)
	}

	// Toggle off: the bots wind down and the maker cancels its resting orders.
	on.Store(false)
	deadline = time.Now().Add(20 * time.Second)
	for {
		if b, a := bookState(); b == 0 && a == 0 {
			break
		}
		if time.Now().After(deadline) {
			b, a := bookState()
			t.Fatalf("the book did not empty after the toggle went off (bids %d asks %d)", b, a)
		}
		time.Sleep(100 * time.Millisecond)
	}
	cancel()
	<-done
}
