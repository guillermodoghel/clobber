package engine

import (
	"testing"

	"github.com/clobberhq/clobber/errors"
)

// The order modifiers: post_only rejects instead of taking, reduce_only trims instead of
// flipping, max_slippage_bps caps a market order's sweep.

func TestPostOnlyRestsOrRejects(t *testing.T) {
	s := tradingState(t, quickstartMarket())

	// Bob's ask at 0.60 is the touch.
	mustApply(t, s, cmd(tenant, "req_ask", 10, place(PlaceOrder{
		Order: "ord_ask", Account: bob, Side: SideSell, Price: 60, Qty: 100,
	})))

	// Behind the touch: rests like any maker.
	events := mustApply(t, s, cmd(tenant, "req_po1", 11, place(PlaceOrder{
		Order: "ord_po1", Account: alice, Side: SideBuy, Price: 59, Qty: 50, PostOnly: true,
	})))
	for _, ev := range events {
		if _, ok := ev.Body.(Trade); ok {
			t.Fatal("a post_only order traded")
		}
	}
	if o, _ := s.Order(tenant, "ord_po1"); !o.IsResting() {
		t.Fatalf("post_only behind the touch did not rest: %+v", o)
	}

	// At the touch: would take, rejected with the contract's code, nothing reserved.
	_, err := s.Apply(cmd(tenant, "req_po2", 12, place(PlaceOrder{
		Order: "ord_po2", Account: alice, Side: SideBuy, Price: 60, Qty: 50, PostOnly: true,
	})))
	if errors.CodeOf(err) != errors.CodeWouldTakeLiquidity {
		t.Fatalf("post_only at the touch: %v", err)
	}
	if b := s.Ledger().Balance(tenant, alice, Cash(usdc)); b.Held != 2950 {
		// Only ord_po1's hold (59 x 50) survives; the rejected order left nothing.
		t.Fatalf("holds after the rejection: %+v", b)
	}
}

func TestReduceOnlySellTrimsToThePosition(t *testing.T) {
	s := tradingState(t, quickstartMarket())

	// Alice gets long 10 by crossing Bob's short.
	mustApply(t, s, cmd(tenant, "req_b", 10, place(PlaceOrder{
		Order: "o_b", Account: alice, Side: SideBuy, Price: 61, Qty: 10,
	})))
	mustApply(t, s, cmd(tenant, "req_s", 11, place(PlaceOrder{
		Order: "o_s", Account: bob, Side: SideSell, Price: 61, Qty: 10,
	})))
	if pos := s.Ledger().Balance(tenant, alice, Contract(market)).Total; pos != 10 {
		t.Fatalf("alice's position: %d", pos)
	}

	// A reduce_only sell of 25 trims to the 10 the position can absorb.
	events := mustApply(t, s, cmd(tenant, "req_ro", 12, place(PlaceOrder{
		Order: "o_ro", Account: alice, Side: SideSell, Price: 70, Qty: 25, ReduceOnly: true,
	})))
	var accepted OrderAccepted
	for _, ev := range events {
		if b, ok := ev.Body.(OrderAccepted); ok {
			accepted = b
		}
	}
	if accepted.Qty != 10 {
		t.Fatalf("trimmed qty = %d, want 10", accepted.Qty)
	}

	// A second reduce_only sell finds nothing left to reduce: the resting one has the whole
	// position spoken for.
	_, err := s.Apply(cmd(tenant, "req_ro2", 13, place(PlaceOrder{
		Order: "o_ro2", Account: alice, Side: SideSell, Price: 70, Qty: 5, ReduceOnly: true,
	})))
	if errors.CodeOf(err) != errors.CodeInvalidRequest {
		t.Fatalf("reduce_only over a spoken-for position: %v", err)
	}
}

func TestReduceOnlyBuyCoversAShort(t *testing.T) {
	s := tradingState(t, quickstartMarket())

	// Bob goes short 10 against Alice.
	mustApply(t, s, cmd(tenant, "req_b", 10, place(PlaceOrder{
		Order: "o_b", Account: alice, Side: SideBuy, Price: 61, Qty: 10,
	})))
	mustApply(t, s, cmd(tenant, "req_s", 11, place(PlaceOrder{
		Order: "o_s", Account: bob, Side: SideSell, Price: 61, Qty: 10,
	})))
	if pos := s.Ledger().Balance(tenant, bob, Contract(market)).Total; pos != -10 {
		t.Fatalf("bob's position: %d", pos)
	}

	// A resting buy of 4 already commits part of the cover.
	mustApply(t, s, cmd(tenant, "req_rest", 12, place(PlaceOrder{
		Order: "o_rest", Account: bob, Side: SideBuy, Price: 30, Qty: 4,
	})))

	// The reduce_only buy of 25 trims to the 6 still uncovered.
	events := mustApply(t, s, cmd(tenant, "req_ro", 13, place(PlaceOrder{
		Order: "o_ro", Account: bob, Side: SideBuy, Price: 31, Qty: 25, ReduceOnly: true,
	})))
	for _, ev := range events {
		if b, ok := ev.Body.(OrderAccepted); ok && b.Qty != 6 {
			t.Fatalf("trimmed qty = %d, want 6", b.Qty)
		}
	}

	// With no position at all, reduce_only refuses.
	_, err := s.Apply(cmd(tenant, "req_ro2", 14, place(PlaceOrder{
		Order: "o_ro2", Account: alice, Side: SideBuy, Price: 31, Qty: 5, ReduceOnly: true,
	})))
	if errors.CodeOf(err) != errors.CodeInvalidRequest {
		t.Fatalf("reduce_only buy with a long position: %v", err)
	}
}

func TestMaxSlippageCapsTheSweep(t *testing.T) {
	s := tradingState(t, quickstartMarket())

	// Asks at 0.40, 0.41 and 0.50: a thin book with a gap.
	for i, p := range []Price{40, 41, 50} {
		mustApply(t, s, cmd(tenant, CommandID("req_a"+string(rune('0'+i))), int64(10+i), place(PlaceOrder{
			Order: OrderID("o_a" + string(rune('0'+i))), Account: bob, Side: SideSell, Price: p, Qty: 10,
		})))
	}

	// A capped market buy: 250 bps over the 0.40 touch is 0.41, so 0.50 is out of reach and
	// the remainder expires instead of paying through.
	events := mustApply(t, s, cmd(tenant, "req_mkt", 20, PlaceOrder{
		Order: "o_mkt", Account: alice, Market: market, Side: SideBuy,
		OrderTp: OrderTypeMarket, Qty: 30, MaxSlippageBps: 250,
	}))
	var fills []Fill
	var expired bool
	for _, ev := range events {
		switch b := ev.Body.(type) {
		case Fill:
			if b.Account == alice {
				fills = append(fills, b)
				if b.Price > 41 {
					t.Fatalf("a capped sweep paid %d", b.Price)
				}
			}
		case OrderExpired:
			if b.Order == "o_mkt" && b.RemainingQty == 10 {
				expired = true
			}
		}
	}
	if len(fills) != 2 || !expired {
		t.Fatalf("capped sweep: %d fills, expired %v", len(fills), expired)
	}

	// The uncapped version pays through to 0.50.
	events = mustApply(t, s, cmd(tenant, "req_mkt2", 21, PlaceOrder{
		Order: "o_mkt2", Account: alice, Market: market, Side: SideBuy,
		OrderTp: OrderTypeMarket, Qty: 10,
	}))
	for _, ev := range events {
		if b, ok := ev.Body.(Fill); ok && b.Account == alice && b.Price != 50 {
			t.Fatalf("the uncapped sweep filled at %d, want 50", b.Price)
		}
	}
}

func TestReduceOnlyRefusedOnPairMarkets(t *testing.T) {
	s := NewState()
	mustApply(t, s, cmd(tenant, "req_m", 1, CreateMarket{
		Market: market, Symbol: "BTC-USDC", MarketKd: MarketKindPair,
		Status: MarketStatusOpen, SettlementCurrency: usdc, BaseCurrency: "BTC",
		TickSize: 1, LotSize: 1, MinPrice: 1, MaxPrice: 10000,
	}))
	mustApply(t, s, cmd(tenant, "req_a", 2, CreateAccount{Account: alice, Reference: "a"}))
	_, err := s.Apply(cmd(tenant, "req_o", 3, place(PlaceOrder{
		Order: "o1", Account: alice, Side: SideBuy, Price: 3000, Qty: 1, ReduceOnly: true,
	})))
	if errors.CodeOf(err) != errors.CodeInvalidRequest {
		t.Fatalf("reduce_only on a pair market: %v", err)
	}
}

// The cost basis follows the position: increases add at the fill price, reductions release
// proportionally, a flip re-opens at the flip price.
func TestPositionBasisTracksTheLifecycle(t *testing.T) {
	s := tradingState(t, quickstartMarket())
	cross := func(id string, at int64, buyer, seller AccountID, price Price, qty Qty) {
		t.Helper()
		mustApply(t, s, cmd(tenant, CommandID(id+"b"), at, place(PlaceOrder{
			Order: OrderID(id + "b"), Account: buyer, Side: SideBuy, Price: price, Qty: qty,
		})))
		mustApply(t, s, cmd(tenant, CommandID(id+"s"), at+1, place(PlaceOrder{
			Order: OrderID(id + "s"), Account: seller, Side: SideSell, Price: price, Qty: qty,
		})))
	}

	// Build long 15 for alice: 10 at 0.40 plus 5 at 0.46. Basis 400+230=630.
	cross("c1", 10, alice, bob, 40, 10)
	cross("c2", 12, alice, bob, 46, 5)
	views := s.Positions(tenant, alice)
	if len(views) != 1 || views[0].Qty != 15 || views[0].Basis != 630 || views[0].LastTrade != 46 {
		t.Fatalf("after building: %+v", views)
	}

	// Reduce by 5: a third comes off the basis. 630 - 210 = 420.
	cross("c3", 14, bob, alice, 50, 5)
	if v := s.Positions(tenant, alice)[0]; v.Qty != 10 || v.Basis != 420 {
		t.Fatalf("after reducing: %+v", v)
	}

	// Flip: sell 25 against a long 10 leaves short 15, opened clean at the flip price.
	cross("c4", 16, bob, alice, 44, 25)
	if v := s.Positions(tenant, alice)[0]; v.Qty != -15 || v.Basis != 660 {
		t.Fatalf("after flipping: %+v", v)
	}

	// Closing flat removes the row and the basis with it.
	cross("c5", 18, alice, bob, 44, 15)
	if views := s.Positions(tenant, alice); len(views) != 0 {
		t.Fatalf("after closing: %+v", views)
	}
}
