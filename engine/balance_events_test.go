package engine

import "testing"

// The contract's balances channel names eight causes. Four of them (hold, release, fill, fee)
// are produced by trading, and this file is their spec: what each cause announces, in what
// order, and the one property that makes the stream usable at all, that every frame's triple
// extends the previous one for that account and currency by exactly its own deltas.

// balanceChain replays BalanceChanged events the way a feed client applies balances frames:
// each one is an assignment, and each one must equal the previous triple plus its own deltas.
// It covers market scoped and environment scoped events alike, because the triple is absolute
// per account and currency whichever sequence the event rides.
type balanceChain struct {
	last map[BalanceKey]Balance
}

func newBalanceChain() *balanceChain { return &balanceChain{last: map[BalanceKey]Balance{}} }

// prime seeds the chain from the ledger as it stands, the way a client seeds its view from
// GET balances before subscribing. Fixture credits applied before the chain existed are not
// breaks, they are the starting point.
func (c *balanceChain) prime(s *State) {
	for _, k := range s.Ledger().Keys() {
		if !k.Asset.IsCurrency() {
			continue
		}
		c.last[k] = s.Ledger().Balance(k.Tenant, k.Account, k.Asset)
	}
}

func (c *balanceChain) observe(t *testing.T, events []Event) {
	t.Helper()
	for _, ev := range events {
		b, ok := ev.Body.(BalanceChanged)
		if !ok {
			continue
		}
		if !b.Asset.IsCurrency() {
			t.Fatalf("a contract asset reached the balances stream: %+v", b)
		}
		k := BalanceKey{ev.Tenant, b.Account, b.Asset}
		prev := c.last[k]
		if prev.Total+b.TotalDelta != b.Total || prev.Held+b.HeldDelta != b.Held {
			t.Fatalf("balance chain broke for %s in %s on %s: prev (%d, %d) + deltas (%d, %d) != frame (%d, %d)",
				b.Account, b.Asset, b.Reason,
				prev.Total, prev.Held, b.TotalDelta, b.HeldDelta, b.Total, b.Held)
		}
		c.last[k] = Balance{Total: b.Total, Held: b.Held}
	}
}

// verifyAgainst proves the announced stream ends where the ledger stands: a client that only
// ever applied frames holds the same numbers the engine does.
func (c *balanceChain) verifyAgainst(t *testing.T, s *State) {
	t.Helper()
	for k, want := range c.last {
		if got := s.Ledger().Balance(k.Tenant, k.Account, k.Asset); got != want {
			t.Errorf("stream says %s holds (%d, %d) of %s, the ledger says (%d, %d)",
				k.Account, want.Total, want.Held, k.Asset, got.Total, got.Held)
		}
	}
}

// reasonsOf projects the BalanceChanged events out of a batch, in order.
func reasonsOf(events []Event) []BalanceChangeReason {
	var out []BalanceChangeReason
	for _, ev := range events {
		if b, ok := ev.Body.(BalanceChanged); ok {
			out = append(out, b.Reason)
		}
	}
	return out
}

func balancesOf(events []Event) []BalanceChanged {
	var out []BalanceChanged
	for _, ev := range events {
		if b, ok := ev.Body.(BalanceChanged); ok {
			out = append(out, b)
		}
	}
	return out
}

// The quickstart cross, with fees on: every cause a binary market cross produces, with the
// numbers checked by hand. Maker 10 bps, taker 20 bps.
func TestBalancesStreamOnABinaryCross(t *testing.T) {
	s := tradingState(t, quickstartMarket(10, 20))
	cash := Cash(usdc)

	// Alice's resting bid announces its hold: 152.50 of premium plus 0.31 of fee headroom
	// (20 bps of 152.50, rounded half away from zero), exactly what reserve locks.
	events := mustApply(t, s, cmd(tenant, "req_bid", 10, place(PlaceOrder{
		Order: "ord_alice", Account: alice, Side: SideBuy, Price: 61, Qty: 250,
	})))
	bals := balancesOf(events)
	if len(bals) != 1 || bals[0].Reason != ReasonHold {
		t.Fatalf("a resting bid announces one hold, got %+v", bals)
	}
	if b := bals[0]; b.Account != alice || b.Asset != cash ||
		b.TotalDelta != 0 || b.HeldDelta != 15281 || b.Total != 100000 || b.Held != 15281 {
		t.Fatalf("hold frame: %+v, want held delta 15281 on an untouched total", b)
	}

	// Bob's short crosses it. The stream: bob's own hold first (39 x 250 of collateral),
	// then the trade's consequences, taker before maker, fills before fees.
	events = mustApply(t, s, cmd(tenant, "req_ask", 11, place(PlaceOrder{
		Order: "ord_bob", Account: bob, Side: SideSell, Price: 61, Qty: 250,
	})))
	want := []BalanceChangeReason{ReasonHold, ReasonTrade, ReasonTrade, ReasonFee, ReasonFee}
	got := reasonsOf(events)
	if len(got) != len(want) {
		t.Fatalf("causes %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("causes %v, want %v", got, want)
		}
	}

	bals = balancesOf(events)
	// Bob, the taker: his hold of 9750 converts into escrowed collateral (25000) net of the
	// premium received (15250), so total falls by exactly the hold and nothing stays held.
	if b := bals[1]; b.Account != bob || b.TotalDelta != -9750 || b.HeldDelta != -9750 ||
		b.Total != 90250 || b.Held != 0 {
		t.Fatalf("bob's fill frame: %+v", b)
	}
	// Alice, the maker: paid 152.50 from a hold of 152.81, the headroom back to available.
	if b := bals[2]; b.Account != alice || b.TotalDelta != -15250 || b.HeldDelta != -15281 ||
		b.Total != 84750 || b.Held != 0 {
		t.Fatalf("alice's fill frame: %+v", b)
	}
	// Fees: taker 20 bps of 152.50 is 0.31 (rounded half away), maker 10 bps is 0.15.
	if b := bals[3]; b.Account != bob || b.Reason != ReasonFee || b.TotalDelta != -31 || b.Total != 90219 {
		t.Fatalf("bob's fee frame: %+v", b)
	}
	if b := bals[4]; b.Account != alice || b.Reason != ReasonFee || b.TotalDelta != -15 || b.Total != 84735 {
		t.Fatalf("alice's fee frame: %+v", b)
	}

	// And the frames ride the market's sequence: every one carries the market id.
	for _, ev := range events {
		if ev.Market != market {
			t.Fatalf("a trading balance event left the market's sequence: %+v", ev)
		}
	}
}

// A cancel announces the release, and the released amount is exactly the hold that was
// announced when the order was placed.
func TestBalancesStreamOnCancel(t *testing.T) {
	s := tradingState(t, quickstartMarket(10, 20))

	events := mustApply(t, s, cmd(tenant, "req_bid", 10, place(PlaceOrder{
		Order: "ord_alice", Account: alice, Side: SideBuy, Price: 40, Qty: 100,
	})))
	hold := balancesOf(events)[0]

	events = mustApply(t, s, cmd(tenant, "req_cxl", 11, CancelOrder{Order: "ord_alice"}))
	bals := balancesOf(events)
	if len(bals) != 1 || bals[0].Reason != ReasonRelease {
		t.Fatalf("a cancel announces one release, got %+v", bals)
	}
	if r := bals[0]; r.HeldDelta != -hold.HeldDelta || r.TotalDelta != 0 ||
		r.Total != 100000 || r.Held != 0 {
		t.Fatalf("release frame %+v does not undo hold frame %+v", r, hold)
	}
}

// A pair market moves two currencies, and both sides of both accounts announce: the seller's
// hold is the base currency itself, and a fill changes base and quote for both parties.
func TestBalancesStreamOnAPairMarket(t *testing.T) {
	s := NewState()
	btc := CurrencyCode("BTC")
	mkt := CreateMarket{
		Market: market, Symbol: "BTC-USDC", MarketKd: MarketKindPair,
		Status: MarketStatusOpen, SettlementCurrency: usdc, BaseCurrency: btc,
		TickSize: 1, LotSize: 1, QtyScale: 0, MinPrice: 1, MaxPrice: 10000,
	}
	mustApply(t, s, cmd(tenant, "req_mkt", 1, mkt))
	for i, a := range []AccountID{alice, bob} {
		mustApply(t, s, cmd(tenant, "req_acct", int64(2+i), CreateAccount{Account: a, Reference: string(a)}))
	}
	mustApply(t, s, cmd(tenant, "req_c1", 4, Credit{Account: alice, Currency: usdc, Amount: 100000}))
	mustApply(t, s, cmd(tenant, "req_c2", 5, Credit{Account: bob, Currency: btc, Amount: 50}))

	chain := newBalanceChain()
	chain.prime(s)
	chain.observe(t, mustApply(t, s, cmd(tenant, "req_ask", 10, place(PlaceOrder{
		Order: "ord_bob", Account: bob, Side: SideSell, Price: 3000, Qty: 10,
	}))))
	// Bob's hold is denominated in the base currency: 10 BTC out of his 50.
	if b := s.Ledger().Balance(tenant, bob, Cash(btc)); b.Held != 10 {
		t.Fatalf("bob's base hold: %+v", b)
	}

	events := mustApply(t, s, cmd(tenant, "req_bid", 11, place(PlaceOrder{
		Order: "ord_alice", Account: alice, Side: SideBuy, Price: 3000, Qty: 10,
	})))
	chain.observe(t, events)

	// Alice: hold on the quote, then her fill touches both currencies. Bob: his fill touches
	// both. Four fill frames in all, taker's currencies before maker's.
	var fills []BalanceChanged
	for _, b := range balancesOf(events) {
		if b.Reason == ReasonTrade {
			fills = append(fills, b)
		}
	}
	if len(fills) != 4 {
		t.Fatalf("a pair fill announces four currency movements, got %+v", fills)
	}
	if fills[0].Account != alice || fills[0].Asset != Cash(usdc) || fills[0].TotalDelta != -30000 {
		t.Fatalf("taker quote frame: %+v", fills[0])
	}
	if fills[1].Account != alice || fills[1].Asset != Cash(btc) || fills[1].TotalDelta != 10 {
		t.Fatalf("taker base frame: %+v", fills[1])
	}
	if fills[2].Account != bob || fills[2].Asset != Cash(usdc) || fills[2].TotalDelta != 30000 {
		t.Fatalf("maker quote frame: %+v", fills[2])
	}
	if fills[3].Account != bob || fills[3].Asset != Cash(btc) || fills[3].TotalDelta != -10 {
		t.Fatalf("maker base frame: %+v", fills[3])
	}
	chain.verifyAgainst(t, s)
}

// The whole life of a market, streamed: partial fills, a self trade decrement, a cancel, the
// resolution sweep and the payouts. The chain must never break and must end exactly where the
// ledger stands, which is the property a feed client's balance view rests on.
func TestBalancesStreamChainAcrossALifecycle(t *testing.T) {
	s := tradingState(t, quickstartMarket(10, 20))
	chain := newBalanceChain()
	chain.prime(s)
	apply := func(id CommandID, at int64, body CommandBody) []Event {
		t.Helper()
		events := mustApply(t, s, cmd(tenant, id, at, body))
		chain.observe(t, events)
		return events
	}

	apply("req_1", 10, place(PlaceOrder{Order: "o1", Account: alice, Side: SideBuy, Price: 60, Qty: 100}))
	apply("req_2", 11, place(PlaceOrder{Order: "o2", Account: bob, Side: SideSell, Price: 60, Qty: 40}))
	apply("req_3", 12, place(PlaceOrder{Order: "o3", Account: bob, Side: SideSell, Price: 70, Qty: 30}))
	// Alice lifts part of her own side's opposite: a self trade in decrement mode, which
	// coalesces both sides' releases into one frame per currency.
	apply("req_4", 13, place(PlaceOrder{
		Order: "o4", Account: bob, Side: SideBuy, Price: 70, Qty: 10, STP: STPDecrement,
	}))
	apply("req_5", 14, place(PlaceOrder{Order: "o5", Account: alice, Side: SideBuy, Price: 70, Qty: 5}))
	apply("req_6", 15, CancelOrder{Order: "o1"})
	// An ioc that only partly fills: the remainder's release follows the expiry.
	apply("req_7", 16, place(PlaceOrder{
		Order: "o7", Account: alice, Side: SideBuy, Price: 70, Qty: 500, TIF: TIFIOC,
	}))
	events := apply("req_8", 17, ResolveMarket{Market: market, Outcome: Outcome{Kind: OutcomeYes}})

	// The sweep's releases arrive before the payouts, and every payout is a settlement.
	reasons := reasonsOf(events)
	seenPayout := false
	for _, r := range reasons {
		if r == ReasonSettlement {
			seenPayout = true
		}
		if seenPayout && r == ReasonRelease {
			t.Fatalf("a release after a payout: %v", reasons)
		}
	}
	if !seenPayout {
		t.Fatalf("a yes resolution with open interest paid nobody: %v", reasons)
	}

	chain.verifyAgainst(t, s)
}

// A void refunds through the same stream, and the chain holds through it.
func TestBalancesStreamChainThroughAVoid(t *testing.T) {
	s := tradingState(t, quickstartMarket(10, 20))
	chain := newBalanceChain()
	chain.prime(s)
	apply := func(id CommandID, at int64, body CommandBody) []Event {
		t.Helper()
		events := mustApply(t, s, cmd(tenant, id, at, body))
		chain.observe(t, events)
		return events
	}

	apply("req_1", 10, place(PlaceOrder{Order: "o1", Account: alice, Side: SideBuy, Price: 61, Qty: 250}))
	apply("req_2", 11, place(PlaceOrder{Order: "o2", Account: bob, Side: SideSell, Price: 61, Qty: 250}))
	apply("req_3", 12, ResolveMarket{Market: market, Outcome: Outcome{Kind: OutcomeVoid}})

	chain.verifyAgainst(t, s)
	// A void gives back exactly what each side put in, fees included.
	for _, a := range []AccountID{alice, bob} {
		if b := s.Ledger().Balance(tenant, a, Cash(usdc)); b.Total != 100000 || b.Held != 0 {
			t.Errorf("%s after the void: %+v, want the funded 100000 back", a, b)
		}
	}
}
