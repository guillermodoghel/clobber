package engine

import (
	"fmt"
	"testing"

	"github.com/clobberhq/clobber/errors"
)

func resolve(outcome OutcomeKind, value Price) ResolveMarket {
	return ResolveMarket{
		Market:        market,
		Outcome:       Outcome{Kind: outcome, Value: value},
		CancelResting: true,
	}
}

// The quickstart's last step: Alice bought 250 at 0.61, the market resolves yes, and she receives
// 250.00, exactly as the contract says.
func TestResolveYesPaysTheContractsNumbers(t *testing.T) {
	s := tradingState(t, quickstartMarket())
	cash := Cash(usdc)
	escrow := EscrowAccount(market)

	mustApply(t, s, cmd(tenant, "req_bid", 10, place(PlaceOrder{
		Order: "ord_bid", Account: alice, Side: SideBuy, Price: 61, Qty: 250,
	})))
	mustApply(t, s, cmd(tenant, "req_ask", 11, place(PlaceOrder{
		Order: "ord_ask", Account: bob, Side: SideSell, Price: 61, Qty: 250,
	})))

	events := mustApply(t, s, cmd(tenant, "req_resolve", 12, resolve(OutcomeYes, 0)))

	// Alice paid 152.50 and receives 250.00: 1000 - 152.50 + 250 = 1097.50.
	if got := s.Ledger().Balance(tenant, alice, cash).Total; got != 109750 {
		t.Errorf("alice = %d, want 109750", got)
	}
	// Bob put up 97.50 and gets nothing back.
	if got := s.Ledger().Balance(tenant, bob, cash).Total; got != 90250 {
		t.Errorf("bob = %d, want 90250", got)
	}
	if got := s.Ledger().Balance(tenant, escrow, cash).Total; got != 0 {
		t.Errorf("escrow after settlement = %d, want exactly 0", got)
	}
	// Positions are burned: no contract balances survive.
	for _, a := range []AccountID{alice, bob} {
		if got := s.Ledger().Balance(tenant, a, Contract(market)); !got.IsZero() {
			t.Errorf("%s still holds %+v", a, got)
		}
	}

	m, _ := s.Market(tenant, market)
	if m.Status != MarketStatusSettled {
		t.Errorf("status = %s, want settled", m.Status)
	}

	var resolved, settled bool
	for _, e := range events {
		switch b := e.Body.(type) {
		case MarketResolved:
			resolved = true
			if b.Outcome.Kind != OutcomeYes {
				t.Errorf("resolved with %s", b.Outcome.Kind)
			}
		case MarketSettled:
			settled = true
			if b.PaidOut != 25000 {
				t.Errorf("paid out %d, want 25000", b.PaidOut)
			}
			if b.Positions != 2 {
				t.Errorf("positions = %d, want 2", b.Positions)
			}
		}
	}
	if !resolved || !settled {
		t.Error("resolution must emit both a resolved and a settled event")
	}
}

func TestResolveNoPaysTheShort(t *testing.T) {
	s := tradingState(t, quickstartMarket())
	cash := Cash(usdc)

	mustApply(t, s, cmd(tenant, "req_bid", 10, place(PlaceOrder{
		Order: "ord_bid", Account: alice, Side: SideBuy, Price: 61, Qty: 250,
	})))
	mustApply(t, s, cmd(tenant, "req_ask", 11, place(PlaceOrder{
		Order: "ord_ask", Account: bob, Side: SideSell, Price: 61, Qty: 250,
	})))
	mustApply(t, s, cmd(tenant, "req_resolve", 12, resolve(OutcomeNo, 0)))

	// Alice loses her 152.50, Bob collects the whole 250.00 escrow: 1000 - 97.50 + 250.
	if got := s.Ledger().Balance(tenant, alice, cash).Total; got != 84750 {
		t.Errorf("alice = %d, want 84750", got)
	}
	if got := s.Ledger().Balance(tenant, bob, cash).Total; got != 115250 {
		t.Errorf("bob = %d, want 115250", got)
	}
	if got := s.Ledger().Balance(tenant, EscrowAccount(market), cash).Total; got != 0 {
		t.Errorf("escrow = %d, want 0", got)
	}
}

// Resolution cancels what is resting first and gives the collateral back, which the contract calls
// the first step of settlement.
func TestResolveCancelsRestingOrders(t *testing.T) {
	s := tradingState(t, quickstartMarket())
	mustApply(t, s, cmd(tenant, "req_bid", 10, place(PlaceOrder{
		Order: "ord_resting", Account: alice, Side: SideBuy, Price: 30, Qty: 100,
	})))
	if got := s.Ledger().Balance(tenant, alice, Cash(usdc)).Held; got == 0 {
		t.Fatal("the resting order reserved nothing")
	}

	events := mustApply(t, s, cmd(tenant, "req_resolve", 11, resolve(OutcomeYes, 0)))

	o, _ := s.Order(tenant, "ord_resting")
	if o.Status != OrderStatusCancelled {
		t.Errorf("status = %s, want cancelled", o.Status)
	}
	if got := s.Ledger().Balance(tenant, alice, Cash(usdc)); got.Held != 0 || got.Total != 100000 {
		t.Errorf("alice = %+v, want her collateral back and nothing held", got)
	}
	var cancelled bool
	for _, e := range events {
		if c, ok := e.Body.(OrderCancelled); ok && c.Reason == CancelByResolution {
			cancelled = true
		}
	}
	if !cancelled {
		t.Error("no cancellation event with reason resolution")
	}
}

// cancel_resting is false and orders are resting: refuse rather than strand their collateral in a
// market that can never fill them again.
func TestResolveRefusesToStrandRestingOrders(t *testing.T) {
	s := tradingState(t, quickstartMarket())
	mustApply(t, s, cmd(tenant, "req_bid", 10, place(PlaceOrder{
		Order: "ord_resting", Account: alice, Side: SideBuy, Price: 30, Qty: 100,
	})))

	body := resolve(OutcomeYes, 0)
	body.CancelResting = false
	_, err := s.Apply(cmd(tenant, "req_resolve", 11, body))
	if got := errors.CodeOf(err); got != errors.CodeMarketNotResolvable {
		t.Fatalf("got %v (code %q), want market_not_resolvable", err, got)
	}

	// With an empty book the same call is fine.
	mustApply(t, s, cmd(tenant, "req_cancel", 12, CancelOrder{Order: "ord_resting", Account: alice}))
	mustApply(t, s, cmd(tenant, "req_resolve2", 13, body))
}

func TestResolveIsIrreversibleAndOnlyFromTheRightStates(t *testing.T) {
	s := tradingState(t, quickstartMarket())
	mustApply(t, s, cmd(tenant, "req_resolve", 10, resolve(OutcomeYes, 0)))

	// Settled is terminal: no second resolution, no orders, no reopening.
	_, err := s.Apply(cmd(tenant, "req_again", 11, resolve(OutcomeNo, 0)))
	if got := errors.CodeOf(err); got != errors.CodeMarketNotResolvable {
		t.Errorf("second resolve gave %v (code %q), want market_not_resolvable", err, got)
	}
	_, err = s.Apply(cmd(tenant, "req_order", 12, place(PlaceOrder{
		Order: "ord_x", Account: alice, Side: SideBuy, Price: 61, Qty: 10,
	})))
	if got := errors.CodeOf(err); got != errors.CodeMarketHalted {
		t.Errorf("order into a settled market gave %v (code %q), want market_halted", err, got)
	}
	open := MarketStatusOpen
	_, err = s.Apply(cmd(tenant, "req_reopen", 13, UpdateMarket{Market: market, Status: &open}))
	if got := errors.CodeOf(err); got != errors.CodeInvalidRequest {
		t.Errorf("reopening a settled market gave %v (code %q), want invalid_request", err, got)
	}
}

// A closed market resolves too: closed is the state a market waits for its outcome in.
func TestResolveFromClosed(t *testing.T) {
	s := tradingState(t, quickstartMarket())
	closed := MarketStatusClosed
	mustApply(t, s, cmd(tenant, "req_close", 10, UpdateMarket{Market: market, Status: &closed}))
	mustApply(t, s, cmd(tenant, "req_resolve", 11, resolve(OutcomeYes, 0)))

	m, _ := s.Market(tenant, market)
	if m.Status != MarketStatusSettled {
		t.Errorf("status = %s, want settled", m.Status)
	}
}

func TestPairMarketsNeverResolve(t *testing.T) {
	s := NewState()
	pair := quickstartMarket()
	pair.Market, pair.Symbol, pair.MarketKd, pair.BaseCurrency = "mkt_pair", "BTC-USDC", MarketKindPair, "BTC"
	mustApply(t, s, cmd(tenant, "req_m", 1, pair))

	_, err := s.Apply(cmd(tenant, "req_r", 2, ResolveMarket{
		Market: "mkt_pair", Outcome: Outcome{Kind: OutcomeYes}, CancelResting: true,
	}))
	if got := errors.CodeOf(err); got != errors.CodeMarketNotResolvable {
		t.Errorf("got %v (code %q), want market_not_resolvable", err, got)
	}
}

func TestOutcomeValidation(t *testing.T) {
	cases := []struct {
		name    string
		scalar  bool
		outcome Outcome
		code    errors.Code
	}{
		{"binary settles yes", false, Outcome{Kind: OutcomeYes}, ""},
		{"binary cannot settle to a value", false, Outcome{Kind: OutcomeScalar, Value: 50}, errors.CodeInvalidRequest},
		{"binary needs an outcome", false, Outcome{}, errors.CodeInvalidRequest},
		{"scalar settles to a value", true, Outcome{Kind: OutcomeScalar, Value: 2500}, ""},
		{"scalar cannot settle yes", true, Outcome{Kind: OutcomeYes}, errors.CodeInvalidRequest},
		{"scalar can be voided", true, Outcome{Kind: OutcomeVoid}, ""},
		{"scalar value below the floor", true, Outcome{Kind: OutcomeScalar, Value: 900}, errors.CodePriceOutOfBounds},
		{"scalar value above the ceiling", true, Outcome{Kind: OutcomeScalar, Value: 4100}, errors.CodePriceOutOfBounds},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			mkt := quickstartMarket()
			if c.scalar {
				mkt.MarketKd = MarketKindScalar
				mkt.MinPrice, mkt.MaxPrice = 1000, 4000
			}
			s := tradingState(t, mkt)
			_, err := s.Apply(cmd(tenant, "req_r", 10, ResolveMarket{
				Market: market, Outcome: c.outcome, CancelResting: true,
			}))
			if got := errors.CodeOf(err); got != c.code {
				t.Errorf("got %v (code %q), want %q", err, got, c.code)
			}
		})
	}
}

// A scalar market on [10.00, 40.00]: the cash that changes hands is the price above the floor, and
// escrow holds the width of the range. This is the case the previous slice had wrong.
func TestScalarMarketSettlesInsideItsRange(t *testing.T) {
	mkt := quickstartMarket()
	mkt.MarketKd = MarketKindScalar
	mkt.MinPrice, mkt.MaxPrice = 1000, 4000
	s := tradingState(t, mkt)
	cash := Cash(usdc)
	escrow := EscrowAccount(market)

	// Alice buys 10 at 25.00. The premium is 15.00 per contract, so she pays 150.00, and Bob
	// puts up the rest of the 300.00 that escrow needs: 150.00.
	mustApply(t, s, cmd(tenant, "req_bid", 10, place(PlaceOrder{
		Order: "ord_bid", Account: alice, Side: SideBuy, Price: 2500, Qty: 10,
	})))
	if got := s.Ledger().Balance(tenant, alice, cash).Held; got != 15000 {
		t.Fatalf("alice held %d, want 15000 (the premium, not the full price)", got)
	}
	mustApply(t, s, cmd(tenant, "req_ask", 11, place(PlaceOrder{
		Order: "ord_ask", Account: bob, Side: SideSell, Price: 2500, Qty: 10,
	})))
	if got := s.Ledger().Balance(tenant, escrow, cash).Total; got != 30000 {
		t.Fatalf("escrow = %d, want 30000 (the width of the range times 10)", got)
	}

	// It settles at 30.00: Alice is paid 20.00 per contract, Bob keeps 10.00 per contract.
	mustApply(t, s, cmd(tenant, "req_resolve", 12, resolve(OutcomeScalar, 3000)))

	if got := s.Ledger().Balance(tenant, escrow, cash).Total; got != 0 {
		t.Errorf("escrow = %d, want 0", got)
	}
	// Alice paid 150.00 and received 200.00: up 50.00, which is 5.00 per contract, exactly the
	// difference between the trade at 25.00 and the settlement at 30.00.
	if got := s.Ledger().Balance(tenant, alice, cash).Total; got != 105000 {
		t.Errorf("alice = %d, want 105000", got)
	}
	if got := s.Ledger().Balance(tenant, bob, cash).Total; got != 95000 {
		t.Errorf("bob = %d, want 95000", got)
	}
}

// A void gives everyone back exactly what they put in, fees included.
func TestVoidRefundsEverythingIncludingFees(t *testing.T) {
	s := tradingState(t, quickstartMarket(0, 20))
	cash := Cash(usdc)

	mustApply(t, s, cmd(tenant, "req_bid", 10, place(PlaceOrder{
		Order: "ord_bid", Account: alice, Side: SideBuy, Price: 61, Qty: 250,
	})))
	mustApply(t, s, cmd(tenant, "req_ask", 11, place(PlaceOrder{
		Order: "ord_ask", Account: bob, Side: SideSell, Price: 61, Qty: 250,
	})))
	// The taker paid a fee, so the fee account is not empty going in.
	if got := s.Ledger().Balance(tenant, SystemFees, cash).Total; got == 0 {
		t.Fatal("no fee was charged, the test proves nothing")
	}

	mustApply(t, s, cmd(tenant, "req_void", 12, resolve(OutcomeVoid, 0)))

	// Both accounts are exactly where they started, and the fee was reversed.
	for _, a := range []AccountID{alice, bob} {
		if got := s.Ledger().Balance(tenant, a, cash).Total; got != 100000 {
			t.Errorf("%s = %d, want 100000: a void returns what was paid", a, got)
		}
	}
	if got := s.Ledger().Balance(tenant, SystemFees, cash).Total; got != 0 {
		t.Errorf("fee account = %d, want 0: a void reverses fees", got)
	}
	if got := s.Ledger().Balance(tenant, EscrowAccount(market), cash).Total; got != 0 {
		t.Errorf("escrow = %d, want 0", got)
	}
}

// A void after someone has traded out at a profit has to claw that profit back, or the refunds
// would not add up to what escrow holds.
func TestVoidUnwindsRealisedProfit(t *testing.T) {
	s := tradingState(t, quickstartMarket())
	cash := Cash(usdc)
	carol := AccountID("acc_carol")
	mustApply(t, s, cmd(tenant, "req_c", 5, CreateAccount{Account: carol, Reference: "carol"}))
	mustApply(t, s, cmd(tenant, "req_cc", 6, Credit{Account: carol, Currency: usdc, Amount: 100000}))

	// Bob shorts 100 to Alice at 0.40.
	mustApply(t, s, cmd(tenant, "req_1", 10, place(PlaceOrder{
		Order: "o1", Account: bob, Side: SideSell, Price: 40, Qty: 100,
	})))
	mustApply(t, s, cmd(tenant, "req_2", 11, place(PlaceOrder{
		Order: "o2", Account: alice, Side: SideBuy, Price: 40, Qty: 100,
	})))
	// Alice sells on to Carol at 0.70, taking 30.00 of profit out of the market.
	mustApply(t, s, cmd(tenant, "req_3", 12, place(PlaceOrder{
		Order: "o3", Account: alice, Side: SideSell, Price: 70, Qty: 100,
	})))
	mustApply(t, s, cmd(tenant, "req_4", 13, place(PlaceOrder{
		Order: "o4", Account: carol, Side: SideBuy, Price: 70, Qty: 100,
	})))
	if got := s.Ledger().Balance(tenant, alice, cash).Total; got != 103000 {
		t.Fatalf("alice = %d, want 103000 after taking profit", got)
	}

	mustApply(t, s, cmd(tenant, "req_void", 14, resolve(OutcomeVoid, 0)))

	// Everyone ends where they started: Alice gives the 30.00 back, Carol gets her 70.00, Bob
	// gets his 60.00 of collateral.
	for _, a := range []AccountID{alice, bob, carol} {
		if got := s.Ledger().Balance(tenant, a, cash).Total; got != 100000 {
			t.Errorf("%s = %d, want 100000", a, got)
		}
	}
	if got := s.Ledger().Balance(tenant, EscrowAccount(market), cash).Total; got != 0 {
		t.Errorf("escrow = %d, want 0", got)
	}
}

// If the account that took profit cannot give it back, the void is refused rather than half
// applied. Nothing moves.
func TestVoidRefusedWhenProfitWasSpent(t *testing.T) {
	s := tradingState(t, quickstartMarket())
	carol := AccountID("acc_carol")
	mustApply(t, s, cmd(tenant, "req_c", 5, CreateAccount{Account: carol, Reference: "carol"}))
	mustApply(t, s, cmd(tenant, "req_cc", 6, Credit{Account: carol, Currency: usdc, Amount: 100000}))

	mustApply(t, s, cmd(tenant, "req_1", 10, place(PlaceOrder{
		Order: "o1", Account: bob, Side: SideSell, Price: 40, Qty: 100,
	})))
	mustApply(t, s, cmd(tenant, "req_2", 11, place(PlaceOrder{
		Order: "o2", Account: alice, Side: SideBuy, Price: 40, Qty: 100,
	})))
	mustApply(t, s, cmd(tenant, "req_3", 12, place(PlaceOrder{
		Order: "o3", Account: alice, Side: SideSell, Price: 70, Qty: 100,
	})))
	mustApply(t, s, cmd(tenant, "req_4", 13, place(PlaceOrder{
		Order: "o4", Account: carol, Side: SideBuy, Price: 70, Qty: 100,
	})))

	// Alice withdraws everything.
	mustApply(t, s, cmd(tenant, "req_w", 14, Credit{
		Account: alice, Currency: usdc, Amount: -103000,
	}))

	before := s.Ledger().Hash()
	_, err := s.Apply(cmd(tenant, "req_void", 15, resolve(OutcomeVoid, 0)))
	if got := errors.CodeOf(err); got != errors.CodeInsufficientBalance {
		t.Fatalf("got %v (code %q), want insufficient_balance", err, got)
	}
	if s.Ledger().Hash() != before {
		t.Error("a refused void moved value")
	}
	m, _ := s.Market(tenant, market)
	if m.Status != MarketStatusOpen {
		t.Errorf("status = %s, want the market left open", m.Status)
	}
}

// Settling a market nobody traded is a no-op that still reaches settled.
func TestResolveWithNoPositions(t *testing.T) {
	s := tradingState(t, quickstartMarket())
	before := s.Ledger().Hash()
	events := mustApply(t, s, cmd(tenant, "req_resolve", 10, resolve(OutcomeYes, 0)))

	if s.Ledger().Hash() != before {
		t.Error("settling an untraded market moved value")
	}
	m, _ := s.Market(tenant, market)
	if m.Status != MarketStatusSettled {
		t.Errorf("status = %s, want settled", m.Status)
	}
	for _, e := range events {
		if b, ok := e.Body.(MarketSettled); ok && b.Positions != 0 {
			t.Errorf("positions = %d, want 0", b.Positions)
		}
	}
}

// One market settling must not touch another market's escrow or positions.
func TestSettlementIsScopedToOneMarket(t *testing.T) {
	s := tradingState(t, quickstartMarket())
	other := quickstartMarket()
	other.Market, other.Symbol = "mkt_other", "OTHER-MARKET"
	mustApply(t, s, cmd(tenant, "req_m2", 6, other))

	for i, mid := range []MarketID{market, "mkt_other"} {
		mustApply(t, s, cmd(tenant, CommandID("req_a"), int64(10+i), PlaceOrder{
			Order: OrderID("ask" + string(rune('a'+i))), Account: bob, Market: mid,
			Side: SideSell, OrderTp: OrderTypeLimit, TIF: TIFGTC, Price: 50, Qty: 100,
		}))
		mustApply(t, s, cmd(tenant, CommandID("req_b"), int64(20+i), PlaceOrder{
			Order: OrderID("bid" + string(rune('a'+i))), Account: alice, Market: mid,
			Side: SideBuy, OrderTp: OrderTypeLimit, TIF: TIFGTC, Price: 50, Qty: 100,
		}))
	}

	mustApply(t, s, cmd(tenant, "req_resolve", 30, resolve(OutcomeYes, 0)))

	// The other market is untouched: escrow still full, positions still open.
	if got := s.Ledger().Balance(tenant, EscrowAccount("mkt_other"), Cash(usdc)).Total; got != 10000 {
		t.Errorf("the other market's escrow = %d, want 10000", got)
	}
	if got := s.Ledger().Balance(tenant, alice, Contract("mkt_other")).Total; got != 100 {
		t.Errorf("the other market's position = %d, want 100", got)
	}
	other2, _ := s.Market(tenant, "mkt_other")
	if other2.Status != MarketStatusOpen {
		t.Errorf("the other market is %s, want open", other2.Status)
	}
}

// Settling one tenant's market must not get slower because another tenant on the same cell has
// many accounts. The engine is a single goroutine, so time spent here is charged to everybody, and
// a performance coupling across the tenant boundary is a real one even though no data crosses.
//
// Before this was fixed, settlement sorted every balance of every tenant on the cell: settling a
// two order market took 4.6ms with ten thousand accounts present, against 39us with a hundred.
func TestSettlementCostIsScopedToTheTenant(t *testing.T) {
	s := tradingState(t, quickstartMarket())

	// A busy neighbour: many accounts, many balances, none of it ours.
	neighbour := TenantID("env_neighbour")
	const neighbours = 300
	for i := 0; i < neighbours; i++ {
		id := AccountID(fmt.Sprintf("acc_n%04d", i))
		mustApply(t, s, cmd(neighbour, "req_n", int64(i), CreateAccount{
			Account: id, Reference: string(id),
		}))
		mustApply(t, s, cmd(neighbour, "req_c", int64(i), Credit{
			Account: id, Currency: usdc, Amount: 1000,
		}))
	}

	// Our market has exactly two positions, so settlement should look at almost nothing.
	mustApply(t, s, cmd(tenant, "req_ask", 10, place(PlaceOrder{
		Order: "ask", Account: bob, Side: SideSell, Price: 50, Qty: 10,
	})))
	mustApply(t, s, cmd(tenant, "req_bid", 11, place(PlaceOrder{
		Order: "bid", Account: alice, Side: SideBuy, Price: 50, Qty: 10,
	})))

	m, _ := s.Market(tenant, market)
	got := s.positions(tenant, m)
	if len(got) != 2 {
		t.Fatalf("settlement found %d positions, want 2: it is looking outside the tenant", len(got))
	}
	for _, p := range got {
		if p.account != alice && p.account != bob {
			t.Errorf("settlement found a position for %s, which is not in this tenant", p.account)
		}
	}

	// And it still settles correctly with all that noise present.
	mustApply(t, s, cmd(tenant, "req_resolve", 20, resolve(OutcomeYes, 0)))
	if got := s.Ledger().Balance(tenant, EscrowAccount(market), Cash(usdc)).Total; got != 0 {
		t.Errorf("escrow = %d after settlement, want 0", got)
	}
	// The neighbour is untouched.
	if got := s.Ledger().Balance(neighbour, "acc_n0000", Cash(usdc)).Total; got != 1000 {
		t.Errorf("the neighbour's balance changed to %d", got)
	}
}
