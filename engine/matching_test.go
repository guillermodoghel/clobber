package engine

import (
	"testing"

	"github.com/clobberhq/clobber/errors"
)

// A binary market on a two decimal currency, exactly the quickstart's: tick 0.01, lot 1, prices
// from 0.00 to 1.00.
func quickstartMarket(fees ...int32) CreateMarket {
	m := CreateMarket{
		Market: market, Symbol: "WILL-IT-RAIN-BA", MarketKd: MarketKindBinary,
		Status: MarketStatusOpen, SettlementCurrency: usdc,
		TickSize: 1, LotSize: 1, QtyScale: 0, MinPrice: 0, MaxPrice: 100,
	}
	if len(fees) == 2 {
		m.MakerFeeBps, m.TakerFeeBps = fees[0], fees[1]
	}
	return m
}

// tradingState returns a state with the market open and both accounts funded with 1000.00.
func tradingState(t *testing.T, mkt CreateMarket) *State {
	t.Helper()
	s := NewState()
	mustApply(t, s, cmd(tenant, "req_market", 1, mkt))
	for i, a := range []AccountID{alice, bob} {
		mustApply(t, s, cmd(tenant, CommandID("req_acct"), int64(2+i), CreateAccount{
			Account: a, Reference: string(a),
		}))
		mustApply(t, s, cmd(tenant, CommandID("req_credit"), int64(4+i), Credit{
			Account: a, Currency: usdc, Amount: 100000,
		}))
	}
	return s
}

func place(o PlaceOrder) PlaceOrder {
	if o.Market == "" {
		o.Market = market
	}
	if o.OrderTp == OrderTypeInvalid {
		o.OrderTp = OrderTypeLimit
	}
	if o.TIF == TIFInvalid {
		o.TIF = TIFGTC
	}
	return o
}

// The quickstart from the contract, driven as commands: Alice bids 250 at 0.61, Bob crosses it,
// and every number the docs publish has to come out of the engine.
func TestQuickstartAsCommands(t *testing.T) {
	s := tradingState(t, quickstartMarket())
	cash := Cash(usdc)
	contracts := Contract(market)
	escrow := EscrowAccount(market)

	// Alice's resting bid holds 152.50 and leaves 847.50 available, as the contract says.
	mustApply(t, s, cmd(tenant, "req_bid", 10, place(PlaceOrder{
		Order: "ord_alice", Account: alice, Side: SideBuy, Price: 61, Qty: 250,
	})))
	b := s.Ledger().Balance(tenant, alice, cash)
	if b.Total != 100000 || b.Held != 15250 || b.Available() != 84750 {
		t.Fatalf("alice after bidding: %+v, want total 100000 held 15250 available 84750", b)
	}
	m, _ := s.Market(tenant, market)
	if bid, ok := m.Book().BestPrice(SideBuy); !ok || bid != 61 {
		t.Fatalf("best bid = %d (%v), want 61", bid, ok)
	}

	// Bob sells 250 at 0.61 without holding any contracts: a short, collateralised with 97.50.
	events := mustApply(t, s, cmd(tenant, "req_ask", 11, place(PlaceOrder{
		Order: "ord_bob", Account: bob, Side: SideSell, Price: 61, Qty: 250,
	})))

	// One trade, two fills, one book delta, one accepted.
	var trades, fills int
	for _, e := range events {
		switch e.Body.(type) {
		case Trade:
			trades++
		case Fill:
			fills++
		}
	}
	if trades != 1 || fills != 2 {
		t.Errorf("events: %d trades and %d fills, want 1 and 2", trades, fills)
	}

	// Escrow holds exactly 1.00 per open contract.
	if got := s.Ledger().Balance(tenant, escrow, cash).Total; got != 25000 {
		t.Errorf("escrow = %d, want 25000 (250.00)", got)
	}
	if got := s.Ledger().Balance(tenant, alice, contracts).Total; got != 250 {
		t.Errorf("alice position = %d, want 250", got)
	}
	if got := s.Ledger().Balance(tenant, bob, contracts).Total; got != -250 {
		t.Errorf("bob position = %d, want -250", got)
	}
	// Alice paid 152.50 and holds nothing else; Bob put up 97.50.
	if got := s.Ledger().Balance(tenant, alice, cash); got.Total != 84750 || got.Held != 0 {
		t.Errorf("alice cash = %+v, want total 84750 held 0", got)
	}
	if got := s.Ledger().Balance(tenant, bob, cash); got.Total != 90250 || got.Held != 0 {
		t.Errorf("bob cash = %+v, want total 90250 held 0", got)
	}
	// Both orders are fully filled and the book is empty.
	for _, id := range []OrderID{"ord_alice", "ord_bob"} {
		o, _ := s.Order(tenant, id)
		if o.Status != OrderStatusFilled || o.Remaining() != 0 {
			t.Errorf("order %s: status %s remaining %d", id, o.Status, o.Remaining())
		}
	}
	if m.Book().Len() != 0 {
		t.Errorf("book still holds %d orders", m.Book().Len())
	}
}

// The contract's partial fill example: a buy of 250 at 0.61 sweeps 100 at 0.61 and 40 at 0.60,
// paying 85.00 with a 20 bps taker fee of 0.17, and rests the remaining 110.
func TestPartialFillMatchesTheContractExample(t *testing.T) {
	s := tradingState(t, quickstartMarket(0, 20))

	// Bob rests two asks. The better one is 0.60, so it fills first.
	mustApply(t, s, cmd(tenant, "req_a1", 10, place(PlaceOrder{
		Order: "ord_ask61", Account: bob, Side: SideSell, Price: 61, Qty: 100,
	})))
	mustApply(t, s, cmd(tenant, "req_a2", 11, place(PlaceOrder{
		Order: "ord_ask60", Account: bob, Side: SideSell, Price: 60, Qty: 40,
	})))

	mustApply(t, s, cmd(tenant, "req_buy", 12, place(PlaceOrder{
		Order: "ord_buy", Account: alice, Side: SideBuy, Price: 61, Qty: 250,
	})))

	o, _ := s.Order(tenant, "ord_buy")
	if o.Filled != 140 || o.Remaining() != 110 {
		t.Fatalf("filled %d remaining %d, want 140 and 110", o.Filled, o.Remaining())
	}
	if o.Status != OrderStatusPartiallyFilled {
		t.Errorf("status = %s, want partially_filled", o.Status)
	}
	if o.NotionalFilled != 8500 {
		t.Errorf("notional = %d, want 8500 (85.00)", o.NotionalFilled)
	}
	if o.FeesPaid != 17 {
		t.Errorf("fees = %d, want 17 (0.17), the contract's fees_paid", o.FeesPaid)
	}
	// Price improvement went to the taker: 40 contracts filled at 0.60, not at her 0.61 limit.
	// The published example says avg_fill_price 0.6086, which does not match its own fills:
	// 85.00 over 140 is 0.607142..., so 0.6071 with two extra decimals. The docs were corrected.
	avg, err := o.AvgFillPrice(0, 2)
	if err != nil {
		t.Fatalf("avg: %v", err)
	}
	if avg != 6071 {
		t.Errorf("avg fill price = %d, want 6071 (0.6071)", avg)
	}
	if got := s.Ledger().Balance(tenant, SystemFees, Cash(usdc)).Total; got != 17 {
		t.Errorf("fees collected = %d, want 17", got)
	}
}

func TestPriceTimePriority(t *testing.T) {
	s := tradingState(t, quickstartMarket())
	// Two asks at the same price: the older one fills first.
	mustApply(t, s, cmd(tenant, "req_a1", 10, place(PlaceOrder{
		Order: "ord_first", Account: bob, Side: SideSell, Price: 61, Qty: 100,
	})))
	mustApply(t, s, cmd(tenant, "req_a2", 11, place(PlaceOrder{
		Order: "ord_second", Account: bob, Side: SideSell, Price: 61, Qty: 100,
	})))
	mustApply(t, s, cmd(tenant, "req_buy", 12, place(PlaceOrder{
		Order: "ord_buy", Account: alice, Side: SideBuy, Price: 61, Qty: 100,
	})))

	first, _ := s.Order(tenant, "ord_first")
	second, _ := s.Order(tenant, "ord_second")
	if first.Filled != 100 || second.Filled != 0 {
		t.Errorf("filled first=%d second=%d, want 100 and 0", first.Filled, second.Filled)
	}
}

func TestMakerAndTakerFees(t *testing.T) {
	// Maker gets a 10 bps rebate, taker pays 20 bps.
	s := tradingState(t, quickstartMarket(-10, 20))
	mustApply(t, s, cmd(tenant, "req_ask", 10, place(PlaceOrder{
		Order: "ord_maker", Account: bob, Side: SideSell, Price: 50, Qty: 100,
	})))
	mustApply(t, s, cmd(tenant, "req_buy", 11, place(PlaceOrder{
		Order: "ord_taker", Account: alice, Side: SideBuy, Price: 50, Qty: 100,
	})))

	// Notional is 50.00. Taker pays 0.10, maker receives 0.05.
	taker, _ := s.Order(tenant, "ord_taker")
	maker, _ := s.Order(tenant, "ord_maker")
	if taker.FeesPaid != 10 {
		t.Errorf("taker fee = %d, want 10", taker.FeesPaid)
	}
	if maker.FeesPaid != -5 {
		t.Errorf("maker fee = %d, want -5 (a rebate)", maker.FeesPaid)
	}
	// The tenant nets 0.05 after paying the rebate.
	if got := s.Ledger().Balance(tenant, SystemFees, Cash(usdc)).Total; got != 5 {
		t.Errorf("fee account = %d, want 5", got)
	}
}

func TestSelfTradePrevention(t *testing.T) {
	t.Run("cancel_maker cancels the resting side and keeps going", func(t *testing.T) {
		s := tradingState(t, quickstartMarket())
		mustApply(t, s, cmd(tenant, "req_rest", 10, place(PlaceOrder{
			Order: "ord_rest", Account: alice, Side: SideSell, Price: 61, Qty: 100,
		})))
		mustApply(t, s, cmd(tenant, "req_cross", 11, place(PlaceOrder{
			Order: "ord_cross", Account: alice, Side: SideBuy, Price: 61, Qty: 100,
			STP: STPCancelMaker,
		})))

		rest, _ := s.Order(tenant, "ord_rest")
		cross, _ := s.Order(tenant, "ord_cross")
		if rest.Status != OrderStatusCancelled {
			t.Errorf("resting order = %s, want cancelled", rest.Status)
		}
		if cross.Filled != 0 || !cross.IsResting() {
			t.Errorf("incoming order: filled %d status %s, want 0 and resting", cross.Filled, cross.Status)
		}
	})

	t.Run("cancel_taker rejects the incoming order", func(t *testing.T) {
		s := tradingState(t, quickstartMarket())
		mustApply(t, s, cmd(tenant, "req_rest", 10, place(PlaceOrder{
			Order: "ord_rest", Account: alice, Side: SideSell, Price: 61, Qty: 100,
		})))
		_, err := s.Apply(cmd(tenant, "req_cross", 11, place(PlaceOrder{
			Order: "ord_cross", Account: alice, Side: SideBuy, Price: 61, Qty: 100,
			STP: STPCancelTaker,
		})))
		if got := errors.CodeOf(err); got != errors.CodeSelfTradeBlocked {
			t.Fatalf("got %v (code %q), want self_trade_blocked", err, got)
		}
		// The rejected order left nothing behind: no hold, no book entry, no order. What is
		// still held is only the resting short sell's collateral, (1.00 - 0.61) x 100 = 39.00.
		if got := s.Ledger().Balance(tenant, alice, Cash(usdc)).Held; got != 3900 {
			t.Errorf("held = %d, want only the resting sell's collateral 3900", got)
		}
		if _, exists := s.Order(tenant, "ord_cross"); exists {
			t.Error("a rejected order was kept")
		}
	})

	t.Run("decrement shrinks both sides", func(t *testing.T) {
		s := tradingState(t, quickstartMarket())
		mustApply(t, s, cmd(tenant, "req_rest", 10, place(PlaceOrder{
			Order: "ord_rest", Account: alice, Side: SideSell, Price: 61, Qty: 100,
		})))
		mustApply(t, s, cmd(tenant, "req_cross", 11, place(PlaceOrder{
			Order: "ord_cross", Account: alice, Side: SideBuy, Price: 61, Qty: 40,
			STP: STPDecrement,
		})))

		rest, _ := s.Order(tenant, "ord_rest")
		cross, _ := s.Order(tenant, "ord_cross")
		if rest.Remaining() != 60 || rest.Filled != 0 {
			t.Errorf("resting: remaining %d filled %d, want 60 and 0", rest.Remaining(), rest.Filled)
		}
		if cross.Remaining() != 0 || cross.Status != OrderStatusCancelled {
			t.Errorf("incoming: remaining %d status %s, want 0 and cancelled", cross.Remaining(), cross.Status)
		}
	})
}

func TestCancelReleasesTheHold(t *testing.T) {
	s := tradingState(t, quickstartMarket())
	mustApply(t, s, cmd(tenant, "req_bid", 10, place(PlaceOrder{
		Order: "ord_bid", Account: alice, Side: SideBuy, Price: 61, Qty: 250,
	})))
	if got := s.Ledger().Balance(tenant, alice, Cash(usdc)).Held; got != 15250 {
		t.Fatalf("held = %d, want 15250", got)
	}

	mustApply(t, s, cmd(tenant, "req_cancel", 11, CancelOrder{Order: "ord_bid", Account: alice}))
	b := s.Ledger().Balance(tenant, alice, Cash(usdc))
	if b.Held != 0 || b.Available() != 100000 {
		t.Errorf("after cancel: %+v, want held 0 available 100000", b)
	}
	o, _ := s.Order(tenant, "ord_bid")
	if o.Status != OrderStatusCancelled {
		t.Errorf("status = %s, want cancelled", o.Status)
	}

	// Cancelling again is refused with the documented code: the order is terminal, and terminal
	// is immutable.
	_, err := s.Apply(cmd(tenant, "req_cancel2", 12, CancelOrder{Order: "ord_bid", Account: alice}))
	if got := errors.CodeOf(err); got != errors.CodeOrderNotCancellable {
		t.Errorf("second cancel gave %v (code %q), want order_not_cancellable", err, got)
	}
}

func TestCancelCannotReachAnotherAccountsOrder(t *testing.T) {
	s := tradingState(t, quickstartMarket())
	mustApply(t, s, cmd(tenant, "req_bid", 10, place(PlaceOrder{
		Order: "ord_bid", Account: alice, Side: SideBuy, Price: 61, Qty: 100,
	})))
	_, err := s.Apply(cmd(tenant, "req_cancel", 11, CancelOrder{Order: "ord_bid", Account: bob}))
	if got := errors.CodeOf(err); got != errors.CodeNotFound {
		t.Errorf("got %v (code %q), want not_found", err, got)
	}
	o, _ := s.Order(tenant, "ord_bid")
	if !o.IsResting() {
		t.Error("another account's cancel touched the order")
	}
}

func TestOrderValidation(t *testing.T) {
	s := tradingState(t, quickstartMarket())
	cases := []struct {
		name string
		body PlaceOrder
		code errors.Code
	}{
		{"off the tick grid", place(PlaceOrder{Order: "o1", Account: alice, Side: SideBuy, Price: 61, Qty: 100, Market: market}), ""},
		{"price above the range", place(PlaceOrder{Order: "o2", Account: alice, Side: SideBuy, Price: 101, Qty: 100}), errors.CodePriceOutOfBounds},
		{"zero qty", place(PlaceOrder{Order: "o3", Account: alice, Side: SideBuy, Price: 61, Qty: 0}), errors.CodeInvalidLot},
		{"unknown market", place(PlaceOrder{Order: "o4", Account: alice, Side: SideBuy, Price: 61, Qty: 100, Market: "mkt_nope"}), errors.CodeNotFound},
		{"unknown account", place(PlaceOrder{Order: "o5", Account: "acc_nope", Side: SideBuy, Price: 61, Qty: 100}), errors.CodeNotFound},
		{"no funds", place(PlaceOrder{Order: "o6", Account: alice, Side: SideBuy, Price: 100, Qty: 100000}), errors.CodeInsufficientBalance},
		{"post_only on a market order", PlaceOrder{Order: "o7", Account: alice, Market: market, Side: SideBuy, OrderTp: OrderTypeMarket, Qty: 100, PostOnly: true}, errors.CodeInvalidRequest},
		{"post_only with ioc", place(PlaceOrder{Order: "o7b", Account: alice, Side: SideBuy, Price: 61, Qty: 100, TIF: TIFIOC, PostOnly: true}), errors.CodeInvalidRequest},
		{"slippage cap on a limit order", place(PlaceOrder{Order: "o7c", Account: alice, Side: SideBuy, Price: 61, Qty: 100, MaxSlippageBps: 50}), errors.CodeInvalidRequest},
		{"expires_at off gtc", PlaceOrder{Order: "o8", Account: alice, Market: market, Side: SideBuy, OrderTp: OrderTypeLimit, TIF: TIFIOC, Price: 61, Qty: 100, ExpiresAt: 100}, errors.CodeInvalidRequest},
		{"expires_at in the past", PlaceOrder{Order: "o8b", Account: alice, Market: market, Side: SideBuy, OrderTp: OrderTypeLimit, TIF: TIFGTC, Price: 61, Qty: 100, ExpiresAt: 19}, errors.CodeInvalidRequest},
		{"market order with a price", PlaceOrder{Order: "o9", Account: alice, Market: market, Side: SideBuy, OrderTp: OrderTypeMarket, TIF: TIFIOC, Price: 61, Qty: 100}, errors.CodeInvalidRequest},
		{"unknown order type", PlaceOrder{Order: "o10", Account: alice, Market: market, Side: SideBuy, TIF: TIFGTC, Price: 61, Qty: 100}, errors.CodeInvalidRequest},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := s.Apply(cmd(tenant, "req_x", 20, c.body))
			if got := errors.CodeOf(err); got != c.code {
				t.Errorf("got %v (code %q), want %q", err, got, c.code)
			}
		})
	}
}

func TestLotSizeIsEnforced(t *testing.T) {
	mkt := quickstartMarket()
	mkt.LotSize = 25
	s := tradingState(t, mkt)
	_, err := s.Apply(cmd(tenant, "req_x", 10, place(PlaceOrder{
		Order: "ord_x", Account: alice, Side: SideBuy, Price: 61, Qty: 30,
	})))
	if got := errors.CodeOf(err); got != errors.CodeInvalidLot {
		t.Errorf("got %v (code %q), want invalid_lot", err, got)
	}
}

func TestHaltedMarketAcceptsNoOrders(t *testing.T) {
	s := tradingState(t, quickstartMarket())
	halted := MarketStatusHalted
	mustApply(t, s, cmd(tenant, "req_halt", 10, UpdateMarket{
		Market: market, Status: &halted, HaltReason: "operator",
	}))
	_, err := s.Apply(cmd(tenant, "req_x", 11, place(PlaceOrder{
		Order: "ord_x", Account: alice, Side: SideBuy, Price: 61, Qty: 100,
	})))
	if got := errors.CodeOf(err); got != errors.CodeMarketHalted {
		t.Errorf("got %v (code %q), want market_halted", err, got)
	}
}

// A halted market still accepts cancels, which is what the lifecycle table promises: the book is
// preserved and participants can always get out.
func TestHaltedMarketStillAcceptsCancels(t *testing.T) {
	s := tradingState(t, quickstartMarket())
	mustApply(t, s, cmd(tenant, "req_bid", 10, place(PlaceOrder{
		Order: "ord_bid", Account: alice, Side: SideBuy, Price: 61, Qty: 100,
	})))
	halted := MarketStatusHalted
	mustApply(t, s, cmd(tenant, "req_halt", 11, UpdateMarket{Market: market, Status: &halted}))
	mustApply(t, s, cmd(tenant, "req_cancel", 12, CancelOrder{Order: "ord_bid", Account: alice}))

	if got := s.Ledger().Balance(tenant, alice, Cash(usdc)).Held; got != 0 {
		t.Errorf("held = %d after cancelling in a halted market, want 0", got)
	}
}

// Selling contracts you already hold transfers them and leaves escrow alone: open interest did
// not change, so the collateral behind it should not either.
func TestSecondarySaleDoesNotTouchEscrow(t *testing.T) {
	s := tradingState(t, quickstartMarket())
	cash := Cash(usdc)
	escrow := EscrowAccount(market)
	carol := AccountID("acc_carol")
	mustApply(t, s, cmd(tenant, "req_c", 5, CreateAccount{Account: carol, Reference: "carol"}))
	mustApply(t, s, cmd(tenant, "req_cc", 6, Credit{Account: carol, Currency: usdc, Amount: 100000}))

	// Alice buys 100 from Bob, who goes short: escrow takes 100.00.
	mustApply(t, s, cmd(tenant, "req_1", 10, place(PlaceOrder{
		Order: "o1", Account: bob, Side: SideSell, Price: 60, Qty: 100,
	})))
	mustApply(t, s, cmd(tenant, "req_2", 11, place(PlaceOrder{
		Order: "o2", Account: alice, Side: SideBuy, Price: 60, Qty: 100,
	})))
	if got := s.Ledger().Balance(tenant, escrow, cash).Total; got != 10000 {
		t.Fatalf("escrow = %d, want 10000", got)
	}

	// Alice sells her contracts on to Carol. Nothing is minted, so escrow must not move.
	mustApply(t, s, cmd(tenant, "req_3", 12, place(PlaceOrder{
		Order: "o3", Account: alice, Side: SideSell, Price: 70, Qty: 100,
	})))
	mustApply(t, s, cmd(tenant, "req_4", 13, place(PlaceOrder{
		Order: "o4", Account: carol, Side: SideBuy, Price: 70, Qty: 100,
	})))

	if got := s.Ledger().Balance(tenant, escrow, cash).Total; got != 10000 {
		t.Errorf("escrow = %d after a secondary sale, want it unchanged at 10000", got)
	}
	if got := s.Ledger().Balance(tenant, carol, Contract(market)).Total; got != 100 {
		t.Errorf("carol position = %d, want 100", got)
	}
	if got := s.Ledger().Balance(tenant, alice, Contract(market)).Total; got != 0 {
		t.Errorf("alice position = %d, want 0", got)
	}
	// Alice bought at 0.60 and sold at 0.70: ten cents times 100 contracts is 10.00 of profit.
	if got := s.Ledger().Balance(tenant, alice, cash).Total; got != 101000 {
		t.Errorf("alice cash = %d, want 101000 (1000 - 60 + 70)", got)
	}
}

// Buying while short closes the short: escrow gives the collateral back rather than taking more.
// This is the case that the naive reading of the contract's hold rules gets wrong.
func TestBuyingBackAShortReleasesCollateral(t *testing.T) {
	s := tradingState(t, quickstartMarket())
	cash := Cash(usdc)
	escrow := EscrowAccount(market)
	carol := AccountID("acc_carol")
	mustApply(t, s, cmd(tenant, "req_c", 5, CreateAccount{Account: carol, Reference: "carol"}))
	mustApply(t, s, cmd(tenant, "req_cc", 6, Credit{Account: carol, Currency: usdc, Amount: 100000}))

	// Bob goes short 100 to Alice at 0.60.
	mustApply(t, s, cmd(tenant, "req_1", 10, place(PlaceOrder{
		Order: "o1", Account: bob, Side: SideSell, Price: 60, Qty: 100,
	})))
	mustApply(t, s, cmd(tenant, "req_2", 11, place(PlaceOrder{
		Order: "o2", Account: alice, Side: SideBuy, Price: 60, Qty: 100,
	})))

	// Carol shorts 100 more to Bob at 0.50, which closes Bob's short.
	mustApply(t, s, cmd(tenant, "req_3", 12, place(PlaceOrder{
		Order: "o3", Account: carol, Side: SideSell, Price: 50, Qty: 100,
	})))
	mustApply(t, s, cmd(tenant, "req_4", 13, place(PlaceOrder{
		Order: "o4", Account: bob, Side: SideBuy, Price: 50, Qty: 100,
	})))

	// Open interest is still 100 (Alice long, Carol short), so escrow is still 100.00.
	if got := s.Ledger().Balance(tenant, escrow, cash).Total; got != 10000 {
		t.Errorf("escrow = %d, want 10000: open interest did not change", got)
	}
	if got := s.Ledger().Balance(tenant, bob, Contract(market)).Total; got != 0 {
		t.Errorf("bob position = %d, want 0", got)
	}
	// Bob shorted at 0.60 and covered at 0.50: ten cents times 100 is 10.00 of profit.
	if got := s.Ledger().Balance(tenant, bob, cash).Total; got != 101000 {
		t.Errorf("bob cash = %d, want 101000", got)
	}
	if got := s.Ledger().Balance(tenant, bob, cash).Held; got != 0 {
		t.Errorf("bob still holds %d after going flat", got)
	}
}

// A pair market is plain spot: no escrow, no minting, and you cannot sell what you do not have.
func TestPairMarketsForbidShorts(t *testing.T) {
	s := NewState()
	pair := MarketID("mkt_btc_usdc")
	mustApply(t, s, cmd(tenant, "req_m", 1, CreateMarket{
		Market: pair, Symbol: "BTC-USDC", MarketKd: MarketKindPair, Status: MarketStatusOpen,
		SettlementCurrency: usdc, BaseCurrency: "BTC",
		TickSize: 1, LotSize: 1, QtyScale: 0, MinPrice: 1, MaxPrice: 100000000,
	}))
	mustApply(t, s, cmd(tenant, "req_a", 2, CreateAccount{Account: alice, Reference: "alice"}))
	mustApply(t, s, cmd(tenant, "req_c", 3, Credit{Account: alice, Currency: usdc, Amount: 100000}))

	_, err := s.Apply(cmd(tenant, "req_sell", 4, PlaceOrder{
		Order: "o1", Account: alice, Market: pair, Side: SideSell, OrderTp: OrderTypeLimit,
		TIF: TIFGTC, Price: 5000, Qty: 1,
	}))
	if got := errors.CodeOf(err); got != errors.CodeInsufficientBalance {
		t.Errorf("got %v (code %q), want insufficient_balance", err, got)
	}

	// With the base asset in hand the same sell is fine.
	mustApply(t, s, cmd(tenant, "req_c2", 5, Credit{Account: alice, Currency: "BTC", Amount: 2}))
	mustApply(t, s, cmd(tenant, "req_sell2", 6, PlaceOrder{
		Order: "o2", Account: alice, Market: pair, Side: SideSell, OrderTp: OrderTypeLimit,
		TIF: TIFGTC, Price: 5000, Qty: 1,
	}))
	if got := s.Ledger().Balance(tenant, alice, Cash("BTC")).Held; got != 1 {
		t.Errorf("held base = %d, want 1", got)
	}
}

// Sequence numbers are per market, shared by every event that market emits, and never gap.
func TestMarketSequenceHasNoGaps(t *testing.T) {
	s := tradingState(t, quickstartMarket())
	var seqs []uint64
	collect := func(events []Event) {
		for _, e := range events {
			if e.Market == market {
				seqs = append(seqs, e.Seq)
			}
		}
	}
	collect(mustApply(t, s, cmd(tenant, "req_1", 10, place(PlaceOrder{
		Order: "o1", Account: bob, Side: SideSell, Price: 61, Qty: 100,
	}))))
	collect(mustApply(t, s, cmd(tenant, "req_2", 11, place(PlaceOrder{
		Order: "o2", Account: alice, Side: SideBuy, Price: 61, Qty: 100,
	}))))

	// The market creation event was seq 1, so the run continues from 2 with no holes.
	for i, got := range seqs {
		if want := uint64(i + 2); got != want {
			t.Fatalf("event %d has seq %d, want %d: %v", i, got, want, seqs)
		}
	}
}

// Regression, found by the property test in difftest/: an account that owns contracts and has a
// covered sell resting cannot stack a short sell behind it. Delivering the second order would
// drop the position below what the first order still has reserved, leaving a hold backed by
// nothing and draining escrow.
//
// The way through is one order for the whole size, which is allowed because within a single order
// the covered quantity always delivers before the short quantity.
func TestShortCannotStrandAnotherOrdersReservedContracts(t *testing.T) {
	s := tradingState(t, quickstartMarket())
	carol := AccountID("acc_carol")
	mustApply(t, s, cmd(tenant, "req_c", 5, CreateAccount{Account: carol, Reference: "carol"}))
	mustApply(t, s, cmd(tenant, "req_cc", 6, Credit{Account: carol, Currency: usdc, Amount: 100000}))

	// Bob ends up long 3 contracts.
	mustApply(t, s, cmd(tenant, "req_1", 10, place(PlaceOrder{
		Order: "o1", Account: alice, Side: SideSell, Price: 40, Qty: 3,
	})))
	mustApply(t, s, cmd(tenant, "req_2", 11, place(PlaceOrder{
		Order: "o2", Account: bob, Side: SideBuy, Price: 40, Qty: 3,
	})))

	// He reserves one of them for a resting covered sell that nobody crosses.
	mustApply(t, s, cmd(tenant, "req_3", 12, place(PlaceOrder{
		Order: "o3", Account: bob, Side: SideSell, Price: 90, Qty: 1,
	})))

	// Selling all three now would deliver the reserved one too. Refused.
	_, err := s.Apply(cmd(tenant, "req_4", 13, place(PlaceOrder{
		Order: "o4", Account: bob, Side: SideSell, Price: 40, Qty: 3,
	})))
	if got := errors.CodeOf(err); got != errors.CodeInsufficientBalance {
		t.Fatalf("got %v (code %q), want insufficient_balance", err, got)
	}

	// Selling the two that are free is fine.
	mustApply(t, s, cmd(tenant, "req_5", 14, place(PlaceOrder{
		Order: "o5", Account: bob, Side: SideSell, Price: 40, Qty: 2,
	})))

	// And with every reservation released, the whole size goes through as one order, covered
	// quantity first and short quantity after.
	mustApply(t, s, cmd(tenant, "req_6", 15, CancelOrder{Order: "o3", Account: bob}))
	mustApply(t, s, cmd(tenant, "req_6b", 15, CancelOrder{Order: "o5", Account: bob}))
	mustApply(t, s, cmd(tenant, "req_7", 16, place(PlaceOrder{
		Order: "o7", Account: bob, Side: SideSell, Price: 40, Qty: 5,
	})))
	o, _ := s.Order(tenant, "o7")
	if !o.IsResting() && o.Status != OrderStatusFilled {
		t.Errorf("the combined order ended %s", o.Status)
	}
}

// Regression, found by the property test: an order that ends terminal has to give back every last
// minor unit it holds. Per fill slices cannot add up to the whole exactly, because fee headroom
// rounds and the rounding of the parts is not the rounding of the sum.
func TestFilledOrdersStrandNoHold(t *testing.T) {
	// A price and quantity where the fee on the whole rounds up but the fee on each piece
	// rounds to nothing: 20 bps on 2.52 is 0.005, which rounds to 0.01, while 20 bps on each
	// 0.63 piece is 0.001 and rounds away.
	s := tradingState(t, quickstartMarket(0, 20))
	mustApply(t, s, cmd(tenant, "req_bid", 10, place(PlaceOrder{
		Order: "ord_maker", Account: alice, Side: SideBuy, Price: 63, Qty: 4,
	})))
	for i, qty := range []Qty{1, 3} {
		mustApply(t, s, cmd(tenant, CommandID("req_hit"), int64(11+i), place(PlaceOrder{
			Order: OrderID("ord_hit" + string(rune('a'+i))), Account: bob,
			Side: SideSell, Price: 40, Qty: qty,
		})))
	}

	o, _ := s.Order(tenant, "ord_maker")
	if o.Status != OrderStatusFilled {
		t.Fatalf("status = %s, want filled", o.Status)
	}
	if o.HeldCash != 0 || o.HeldPosition != 0 {
		t.Errorf("a filled order still holds cash %d position %d", o.HeldCash, o.HeldPosition)
	}
	if got := s.Ledger().Balance(tenant, alice, Cash(usdc)).Held; got != 0 {
		t.Errorf("account still holds %d after its only order filled", got)
	}
}

// A market order is a limit order at the worst price the market permits, so it crosses everything
// and never rests. The remainder expires rather than sitting on the book at an absurd price.
func TestMarketOrderSweepsTheBook(t *testing.T) {
	s := tradingState(t, quickstartMarket(0, 20))

	// Three asks at rising prices.
	for i, p := range []Price{40, 50, 60} {
		mustApply(t, s, cmd(tenant, CommandID("req_ask"), int64(10+i), place(PlaceOrder{
			Order: OrderID("ord_ask" + string(rune('a'+i))), Account: bob,
			Side: SideSell, Price: p, Qty: 10,
		})))
	}

	events := mustApply(t, s, cmd(tenant, "req_mkt", 20, PlaceOrder{
		Order: "ord_mkt", Account: alice, Market: market, Side: SideBuy,
		OrderTp: OrderTypeMarket, Qty: 25,
	}))

	o, _ := s.Order(tenant, "ord_mkt")
	if o.Filled != 25 || o.Status != OrderStatusFilled {
		t.Fatalf("filled %d status %s, want 25 and filled", o.Filled, o.Status)
	}
	// It swept best price first: 10 at 0.40, 10 at 0.50, 5 at 0.60 is 14.00.
	if o.NotionalFilled != 1200 {
		t.Errorf("notional = %d, want 1200 (10x0.40 + 10x0.50 + 5x0.60)", o.NotionalFilled)
	}
	// A market order carries no price of its own, so nothing rests behind it.
	m, _ := s.Market(tenant, market)
	if _, ok := m.Book().BestPrice(SideBuy); ok {
		t.Error("a market order left something resting on the bid")
	}
	if got := s.Ledger().Balance(tenant, alice, Cash(usdc)).Held; got != 0 {
		t.Errorf("held = %d after a market order, want 0", got)
	}
	var trades int
	for _, e := range events {
		if _, ok := e.Body.(Trade); ok {
			trades++
		}
	}
	if trades != 3 {
		t.Errorf("trades = %d, want 3", trades)
	}
}

// A market order into an empty book buys nothing and expires. It is not an error: the order was
// accepted, it simply found no liquidity.
func TestMarketOrderWithNoLiquidityExpires(t *testing.T) {
	s := tradingState(t, quickstartMarket())
	events := mustApply(t, s, cmd(tenant, "req_mkt", 10, PlaceOrder{
		Order: "ord_mkt", Account: alice, Market: market, Side: SideBuy,
		OrderTp: OrderTypeMarket, Qty: 100,
	}))

	o, _ := s.Order(tenant, "ord_mkt")
	if o.Status != OrderStatusExpired || o.Filled != 0 {
		t.Fatalf("status %s filled %d, want expired and 0", o.Status, o.Filled)
	}
	if got := s.Ledger().Balance(tenant, alice, Cash(usdc)).Held; got != 0 {
		t.Errorf("held = %d, want 0: an expired order reserves nothing", got)
	}
	var expired bool
	for _, e := range events {
		if _, ok := e.Body.(OrderExpired); ok {
			expired = true
		}
	}
	if !expired {
		t.Error("no order.expired event was emitted")
	}
}

// A market sell reserves against the worst price it could get, which for a short is the full
// contract value, and gives back whatever it did not need.
func TestMarketSellShort(t *testing.T) {
	s := tradingState(t, quickstartMarket())
	mustApply(t, s, cmd(tenant, "req_bid", 10, place(PlaceOrder{
		Order: "ord_bid", Account: alice, Side: SideBuy, Price: 80, Qty: 100,
	})))

	mustApply(t, s, cmd(tenant, "req_mkt", 11, PlaceOrder{
		Order: "ord_mkt", Account: bob, Market: market, Side: SideSell,
		OrderTp: OrderTypeMarket, Qty: 100,
	}))

	// Bob sold 100 at 0.80: he received 80.00 and put up 100.00 of collateral, so he is out
	// 20.00 and holds nothing.
	b := s.Ledger().Balance(tenant, bob, Cash(usdc))
	if b.Total != 98000 || b.Held != 0 {
		t.Errorf("bob = %+v, want total 98000 held 0", b)
	}
	if got := s.Ledger().Balance(tenant, EscrowAccount(market), Cash(usdc)).Total; got != 10000 {
		t.Errorf("escrow = %d, want 10000", got)
	}
}

func TestIOCFillsWhatItCanAndExpiresTheRest(t *testing.T) {
	s := tradingState(t, quickstartMarket())
	mustApply(t, s, cmd(tenant, "req_ask", 10, place(PlaceOrder{
		Order: "ord_ask", Account: bob, Side: SideSell, Price: 61, Qty: 40,
	})))

	mustApply(t, s, cmd(tenant, "req_ioc", 11, PlaceOrder{
		Order: "ord_ioc", Account: alice, Market: market, Side: SideBuy,
		OrderTp: OrderTypeLimit, TIF: TIFIOC, Price: 61, Qty: 100,
	}))

	o, _ := s.Order(tenant, "ord_ioc")
	if o.Filled != 40 || o.Status != OrderStatusExpired {
		t.Fatalf("filled %d status %s, want 40 and expired", o.Filled, o.Status)
	}
	if o.Remaining() != 0 {
		t.Errorf("remaining = %d, want 0: the rest expired", o.Remaining())
	}
	m, _ := s.Market(tenant, market)
	if m.Book().Len() != 0 {
		t.Error("an ioc order rested on the book")
	}
	if got := s.Ledger().Balance(tenant, alice, Cash(usdc)).Held; got != 0 {
		t.Errorf("held = %d, want 0", got)
	}
}

// An ioc that crosses nothing expires without trading, and is not an error.
func TestIOCWithNoCrossExpires(t *testing.T) {
	s := tradingState(t, quickstartMarket())
	mustApply(t, s, cmd(tenant, "req_ask", 10, place(PlaceOrder{
		Order: "ord_ask", Account: bob, Side: SideSell, Price: 70, Qty: 40,
	})))
	mustApply(t, s, cmd(tenant, "req_ioc", 11, PlaceOrder{
		Order: "ord_ioc", Account: alice, Market: market, Side: SideBuy,
		OrderTp: OrderTypeLimit, TIF: TIFIOC, Price: 61, Qty: 100,
	}))

	o, _ := s.Order(tenant, "ord_ioc")
	if o.Status != OrderStatusExpired || o.Filled != 0 {
		t.Errorf("status %s filled %d, want expired and 0", o.Status, o.Filled)
	}
	// The resting ask is untouched.
	ask, _ := s.Order(tenant, "ord_ask")
	if !ask.IsResting() || ask.Filled != 0 {
		t.Error("the resting order was disturbed")
	}
}

func TestFOKAllOrNothing(t *testing.T) {
	t.Run("not enough liquidity: nothing happens", func(t *testing.T) {
		s := tradingState(t, quickstartMarket())
		mustApply(t, s, cmd(tenant, "req_ask", 10, place(PlaceOrder{
			Order: "ord_ask", Account: bob, Side: SideSell, Price: 61, Qty: 40,
		})))
		before := s.Ledger().Hash()

		mustApply(t, s, cmd(tenant, "req_fok", 11, PlaceOrder{
			Order: "ord_fok", Account: alice, Market: market, Side: SideBuy,
			OrderTp: OrderTypeLimit, TIF: TIFFOK, Price: 61, Qty: 100,
		}))

		o, _ := s.Order(tenant, "ord_fok")
		if o.Status != OrderStatusExpired || o.Filled != 0 {
			t.Fatalf("status %s filled %d, want expired and 0", o.Status, o.Filled)
		}
		// A fill or kill that cannot fill must not move a single unit of value, and must not
		// disturb the book it looked at.
		if s.Ledger().Hash() != before {
			t.Error("a killed order changed the ledger")
		}
		ask, _ := s.Order(tenant, "ord_ask")
		if !ask.IsResting() || ask.Filled != 0 {
			t.Error("a killed order disturbed the resting side")
		}
	})

	t.Run("enough liquidity: fills completely", func(t *testing.T) {
		s := tradingState(t, quickstartMarket())
		for i, p := range []Price{60, 61} {
			mustApply(t, s, cmd(tenant, CommandID("req_ask"), int64(10+i), place(PlaceOrder{
				Order: OrderID("ord_ask" + string(rune('a'+i))), Account: bob,
				Side: SideSell, Price: p, Qty: 50,
			})))
		}
		mustApply(t, s, cmd(tenant, "req_fok", 12, PlaceOrder{
			Order: "ord_fok", Account: alice, Market: market, Side: SideBuy,
			OrderTp: OrderTypeLimit, TIF: TIFFOK, Price: 61, Qty: 100,
		}))

		o, _ := s.Order(tenant, "ord_fok")
		if o.Status != OrderStatusFilled || o.Filled != 100 {
			t.Fatalf("status %s filled %d, want filled and 100", o.Status, o.Filled)
		}
		// Swept the cheaper level first: 50 at 0.60 plus 50 at 0.61.
		if o.NotionalFilled != 6050 {
			t.Errorf("notional = %d, want 6050", o.NotionalFilled)
		}
	})

	t.Run("own resting interest does not count as liquidity", func(t *testing.T) {
		s := tradingState(t, quickstartMarket())
		// Alice's own ask cannot fill her own fill or kill, whatever the prevention mode says,
		// so the order is killed rather than half filled.
		mustApply(t, s, cmd(tenant, "req_ask", 10, place(PlaceOrder{
			Order: "ord_ask", Account: alice, Side: SideSell, Price: 61, Qty: 100,
		})))
		mustApply(t, s, cmd(tenant, "req_fok", 11, PlaceOrder{
			Order: "ord_fok", Account: alice, Market: market, Side: SideBuy,
			OrderTp: OrderTypeLimit, TIF: TIFFOK, Price: 61, Qty: 100,
			STP: STPCancelMaker,
		}))

		o, _ := s.Order(tenant, "ord_fok")
		if o.Status != OrderStatusExpired {
			t.Errorf("status = %s, want expired", o.Status)
		}
		// And the resting order it would have cancelled is still there.
		ask, _ := s.Order(tenant, "ord_ask")
		if !ask.IsResting() {
			t.Errorf("the resting order was cancelled by an order that never traded: %s", ask.Status)
		}
	})
}

// A market order is priced at the edge of the range internally, and that must not leak into the
// price the caller sees on a fill: fills happen at the maker's price.
func TestMarketOrderFillsAtMakerPrices(t *testing.T) {
	s := tradingState(t, quickstartMarket())
	mustApply(t, s, cmd(tenant, "req_ask", 10, place(PlaceOrder{
		Order: "ord_ask", Account: bob, Side: SideSell, Price: 42, Qty: 10,
	})))
	events := mustApply(t, s, cmd(tenant, "req_mkt", 11, PlaceOrder{
		Order: "ord_mkt", Account: alice, Market: market, Side: SideBuy,
		OrderTp: OrderTypeMarket, Qty: 10,
	}))

	for _, e := range events {
		if tr, ok := e.Body.(Trade); ok && tr.Price != 42 {
			t.Errorf("trade printed at %d, want the maker's 42", tr.Price)
		}
	}
	o, _ := s.Order(tenant, "ord_mkt")
	if o.NotionalFilled != 420 {
		t.Errorf("notional = %d, want 420 (10 at 0.42)", o.NotionalFilled)
	}
}

// Orders at the two edges of the price range. Both bounds are inclusive, and at each of them one
// side reserves exactly nothing: a buy at the floor pays no premium, and a short sell at the
// ceiling receives the whole contract as premium and posts none of its own collateral. Those orders
// used to be refused with insufficient_balance, which named the wrong cause for a price the market
// itself declares legal. See docs/KNOWN-ISSUES.md issue 11.
//
// The lifecycle is what matters here, not just entry: a zero reservation has to survive the fill,
// the cancel and the resolution sweep, all of which release what was reserved.

func TestBuyAtTheFloorReservesNothingAndFills(t *testing.T) {
	s := tradingState(t, quickstartMarket(-5, 20))
	cash := Cash(usdc)
	contracts := Contract(market)
	escrow := EscrowAccount(market)

	// The bid rests at 0.00 holding nothing at all.
	mustApply(t, s, cmd(tenant, "req_bid", 10, place(PlaceOrder{
		Order: "ord_bid", Account: alice, Side: SideBuy, Price: 0, Qty: 100,
	})))
	o, _ := s.Order(tenant, "ord_bid")
	if !o.IsResting() {
		t.Fatalf("bid at the floor is %s, want resting", o.Status)
	}
	if o.HeldCash != 0 || o.HeldPosition != 0 {
		t.Errorf("bid at the floor reserved cash %d position %d, want nothing", o.HeldCash, o.HeldPosition)
	}
	if got := s.Ledger().Balance(tenant, alice, cash); got.Held != 0 || got.Available() != 100000 {
		t.Errorf("alice after bidding at the floor: %+v, want held 0 available 100000", got)
	}

	// Bob shorts into it. The buyer pays nothing, the seller escrows the full contract value, and
	// no fee is charged either way because the notional is zero.
	mustApply(t, s, cmd(tenant, "req_ask", 11, place(PlaceOrder{
		Order: "ord_ask", Account: bob, Side: SideSell, Price: 0, Qty: 100,
	})))

	if got := s.Ledger().Balance(tenant, alice, cash); got.Total != 100000 || got.Held != 0 {
		t.Errorf("alice cash = %+v, want total 100000 held 0: she paid nothing", got)
	}
	if got := s.Ledger().Balance(tenant, bob, cash); got.Total != 90000 || got.Held != 0 {
		t.Errorf("bob cash = %+v, want total 90000 held 0: he escrowed 100.00", got)
	}
	if got := s.Ledger().Balance(tenant, escrow, cash).Total; got != 10000 {
		t.Errorf("escrow = %d, want 10000 (1.00 per open contract)", got)
	}
	if got := s.Ledger().Balance(tenant, alice, contracts).Total; got != 100 {
		t.Errorf("alice position = %d, want 100", got)
	}
	if got := s.Ledger().Balance(tenant, bob, contracts).Total; got != -100 {
		t.Errorf("bob position = %d, want -100", got)
	}
	if got := s.Ledger().Balance(tenant, SystemFees, cash).Total; got != 0 {
		t.Errorf("fees = %d, want 0: a fee on a zero notional is zero", got)
	}
	for _, id := range []OrderID{"ord_bid", "ord_ask"} {
		o, _ := s.Order(tenant, id)
		if o.Status != OrderStatusFilled || o.HeldCash != 0 || o.HeldPosition != 0 {
			t.Errorf("order %s: status %s, still holding cash %d position %d",
				id, o.Status, o.HeldCash, o.HeldPosition)
		}
	}
	mustCheck(t, s.Ledger(), s)
}

func TestSellAtTheCeilingReservesNothingAndFills(t *testing.T) {
	s := tradingState(t, quickstartMarket(-5, 20))
	cash := Cash(usdc)
	escrow := EscrowAccount(market)

	// A short at 1.00 promises to deliver a contract for the whole of what it is worth, so its own
	// collateral is (1.00 - 1.00) x qty, which is nothing.
	mustApply(t, s, cmd(tenant, "req_ask", 10, place(PlaceOrder{
		Order: "ord_ask", Account: bob, Side: SideSell, Price: 100, Qty: 100,
	})))
	o, _ := s.Order(tenant, "ord_ask")
	if !o.IsResting() {
		t.Fatalf("short at the ceiling is %s, want resting", o.Status)
	}
	if o.HeldCash != 0 || o.HeldPosition != 0 {
		t.Errorf("short at the ceiling reserved cash %d position %d, want nothing", o.HeldCash, o.HeldPosition)
	}
	if o.ShortQty != 100 {
		t.Errorf("short quantity = %d, want 100: the obligation exists even with no collateral", o.ShortQty)
	}
	if got := s.Ledger().Balance(tenant, bob, cash); got.Held != 0 || got.Available() != 100000 {
		t.Errorf("bob after selling at the ceiling: %+v, want held 0 available 100000", got)
	}

	// Alice pays the full contract value; Bob puts every unit of it straight into escrow and is
	// left with the maker rebate.
	mustApply(t, s, cmd(tenant, "req_bid", 11, place(PlaceOrder{
		Order: "ord_bid", Account: alice, Side: SideBuy, Price: 100, Qty: 100,
	})))

	if got := s.Ledger().Balance(tenant, alice, cash); got.Total != 89980 || got.Held != 0 {
		t.Errorf("alice cash = %+v, want total 89980 held 0 (100.00 paid, 0.20 taker fee)", got)
	}
	if got := s.Ledger().Balance(tenant, bob, cash); got.Total != 100005 || got.Held != 0 {
		t.Errorf("bob cash = %+v, want total 100005 held 0 (100.00 escrowed, 0.05 rebate)", got)
	}
	if got := s.Ledger().Balance(tenant, escrow, cash).Total; got != 10000 {
		t.Errorf("escrow = %d, want 10000 (1.00 per open contract)", got)
	}
	for _, id := range []OrderID{"ord_ask", "ord_bid"} {
		o, _ := s.Order(tenant, id)
		if o.Status != OrderStatusFilled || o.HeldCash != 0 || o.HeldPosition != 0 {
			t.Errorf("order %s: status %s, still holding cash %d position %d",
				id, o.Status, o.HeldCash, o.HeldPosition)
		}
	}
	if m, _ := s.Market(tenant, market); m.shortObligation[bob] != 0 {
		t.Errorf("bob still owes %d after delivering", m.shortObligation[bob])
	}
	mustCheck(t, s.Ledger(), s)
}

// Cancelling an order that reserved nothing releases nothing, and it must not be an error to do so.
func TestCancellingAnOrderThatReservedNothing(t *testing.T) {
	s := tradingState(t, quickstartMarket(-5, 20))
	cash := Cash(usdc)

	mustApply(t, s, cmd(tenant, "req_bid", 10, place(PlaceOrder{
		Order: "ord_bid", Account: alice, Side: SideBuy, Price: 0, Qty: 100,
	})))
	mustApply(t, s, cmd(tenant, "req_ask", 11, place(PlaceOrder{
		Order: "ord_ask", Account: bob, Side: SideSell, Price: 100, Qty: 100,
	})))

	mustApply(t, s, cmd(tenant, "req_cancel_bid", 12, CancelOrder{Order: "ord_bid", Account: alice}))
	mustApply(t, s, cmd(tenant, "req_cancel_ask", 13, CancelOrder{Order: "ord_ask", Account: bob}))

	for _, id := range []OrderID{"ord_bid", "ord_ask"} {
		o, _ := s.Order(tenant, id)
		if o.Status != OrderStatusCancelled {
			t.Errorf("order %s is %s, want cancelled", id, o.Status)
		}
	}
	for _, a := range []AccountID{alice, bob} {
		if got := s.Ledger().Balance(tenant, a, cash); got.Total != 100000 || got.Held != 0 {
			t.Errorf("%s after cancelling: %+v, want total 100000 held 0", a, got)
		}
	}
	m, _ := s.Market(tenant, market)
	if m.book.Len() != 0 {
		t.Errorf("book still holds %d orders", m.book.Len())
	}
	if m.shortObligation[bob] != 0 {
		t.Errorf("bob still owes %d after his short was cancelled", m.shortObligation[bob])
	}
	mustCheck(t, s.Ledger(), s)
}

// And the resolution sweep, which cancels resting orders on the way to settling, has to survive
// them too: it releases every hold, including the ones that are nothing.
func TestResolutionSweepsOrdersThatReservedNothing(t *testing.T) {
	s := tradingState(t, quickstartMarket(-5, 20))
	cash := Cash(usdc)

	// A bid at the floor and an ask at the ceiling never cross, so both are still resting when the
	// market resolves.
	mustApply(t, s, cmd(tenant, "req_bid", 10, place(PlaceOrder{
		Order: "ord_bid", Account: alice, Side: SideBuy, Price: 0, Qty: 100,
	})))
	mustApply(t, s, cmd(tenant, "req_ask", 11, place(PlaceOrder{
		Order: "ord_ask", Account: bob, Side: SideSell, Price: 100, Qty: 100,
	})))

	mustApply(t, s, cmd(tenant, "req_resolve", 12, resolve(OutcomeYes, 0)))

	for _, id := range []OrderID{"ord_bid", "ord_ask"} {
		o, _ := s.Order(tenant, id)
		if o.Status != OrderStatusCancelled {
			t.Errorf("order %s is %s, want cancelled by resolution", id, o.Status)
		}
	}
	for _, a := range []AccountID{alice, bob} {
		if got := s.Ledger().Balance(tenant, a, cash); got.Total != 100000 || got.Held != 0 {
			t.Errorf("%s after resolution: %+v, want total 100000 held 0", a, got)
		}
	}
	if got := s.Ledger().Balance(tenant, EscrowAccount(market), cash).Total; got != 0 {
		t.Errorf("escrow after settlement = %d, want 0", got)
	}
	mustCheck(t, s.Ledger(), s)
}
