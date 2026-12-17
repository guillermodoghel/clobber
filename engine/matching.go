package engine

import (
	"strconv"

	"github.com/clobberhq/clobber/errors"
)

// Matching: strict price time priority, deterministic, integer only.
//
// The money choreography of a fill is the general form of the contract's hold rules, worked out in
// docs/DECISIONS.md after a property test found the naive reading over collateralises escrow:
//
//  1. Release what each order reserved for this quantity, so the value is spendable again.
//  2. Refund collateral to whichever side is reducing its short.
//  3. The cash leg: the buyer pays the seller price times quantity.
//  4. The position leg: contracts move from seller to buyer, which mints when the seller goes short.
//  5. Post collateral for whichever side increased its short.
//  6. Fees: taker bps from the aggressor, maker bps from the resting side, rebates allowed.
//
// The order matters. Refunds and proceeds have to land before postings, so an account closing a
// short can pay with the collateral coming back, and a short seller can post full collateral out
// of the proceeds it just received.

func (s *State) applyPlaceOrder(cmd Command, body PlaceOrder) ([]Event, error) {
	ts := s.tenants[cmd.Tenant]
	if ts == nil {
		return nil, errors.New(errors.CodeNotFound, "no such market: %s", body.Market).WithParam("market")
	}
	m, ok := ts.markets[body.Market]
	if !ok {
		return nil, errors.New(errors.CodeNotFound, "no such market: %s", body.Market).WithParam("market")
	}
	if _, ok := ts.accounts[body.Account]; !ok {
		return nil, errors.New(errors.CodeNotFound, "no such account: %s", body.Account).WithParam("account")
	}
	if !m.Status.AcceptsOrders() {
		return nil, errors.New(errors.CodeMarketHalted,
			"market %s is %s and accepts cancels only", m.Symbol, m.Status).WithParam("market")
	}
	if err := s.validateOrder(m, body, cmd.IssuedAt); err != nil {
		return nil, err
	}
	if _, exists := ts.orders[body.Order]; exists {
		return nil, errors.New(errors.CodeAlreadyExists,
			"order %s already exists", body.Order).WithParam("id")
	}
	if body.ClientOrderID != "" {
		if _, taken := ts.byClientOrder[clientOrderKey{body.Account, body.ClientOrderID}]; taken {
			return nil, errors.New(errors.CodeAlreadyExists,
				"client_order_id %q is already in use by this account", body.ClientOrderID).
				WithParam("client_order_id")
		}
	}
	// Open orders are book memory, so the caps are on orders that can rest. An order that cannot
	// join the book cannot grow it, and refusing one would be worse than pointless: at the cap the
	// only ways down are cancels and orders that consume resting liquidity, so blocking an
	// immediate or cancel order would take away the customer's way out of the state it is in.
	//
	// A gtc order that would have partly filled and rested for less than it took is still refused.
	// That is the conservative direction, and it is the only one available: how much of an order
	// will rest is known after matching, and by then value has moved and there is no unwinding it.
	if body.TIF != TIFIOC && body.TIF != TIFFOK {
		if err := ts.limits.check(ts.openOrders, ts.limits.MaxOpenOrders,
			"open orders", "open_orders"); err != nil {
			return nil, err
		}
		if err := ts.limits.check(m.book.Len(), ts.limits.MaxOpenOrdersPerMarket,
			"open orders in one market", "open_orders_per_market"); err != nil {
			return nil, err
		}
	}

	o := &Order{
		ID:            body.Order,
		Account:       body.Account,
		Market:        m.ID,
		ClientOrderID: body.ClientOrderID,
		Side:          body.Side,
		Type:          body.OrderTp,
		Price:         body.Price,
		Qty:           body.Qty,
		TIF:           body.TIF,
		STP:           body.STP,
		CreatedAt:     cmd.IssuedAt,
		ExpiresAt:     body.ExpiresAt,
		Status:        OrderStatusOpen,
	}
	if o.STP == STPInvalid {
		o.STP = STPCancelMaker // the contract's default
	}
	if o.Type == OrderTypeMarket {
		// A market order is a limit order at the worst price the market permits: a buy at
		// max_price crosses every ask, a sell at min_price crosses every bid. Saying it this
		// way means the reserve, the release and the crossing test all work unchanged, and the
		// only real difference left is that the remainder never rests.
		o.Price = m.MaxPrice
		if o.Side == SideSell {
			o.Price = m.MinPrice
		}
		// The contract: a market order is implicitly ioc. That has to hold whatever time in
		// force the caller sent, because the synthetic price above is the edge of the range and
		// an order resting there would sit in front of the whole book at a price nobody asked
		// for. Fill or kill is the one variation that still means something.
		if o.TIF != TIFFOK {
			o.TIF = TIFIOC
		}
	}
	if o.TIF == TIFInvalid {
		o.TIF = TIFGTC
	}

	// A slippage cap turns the market order's synthetic edge price into a bound derived from
	// the top of book as the order arrives. An empty opposite side needs no cap: there is
	// nothing to sweep and the order expires taking nothing, cap or no cap.
	if o.Type == OrderTypeMarket && body.MaxSlippageBps > 0 {
		if best := m.book.Best(o.Side.Opposite()); best != nil {
			o.Price = slippageCap(m, best.Price, o.Side, body.MaxSlippageBps)
		}
	}

	// post_only: reject rather than take. The first maker this order would meet is the best
	// crossing one, so the answer is known before anything is reserved. Meeting the account's
	// own order is still taking liquidity, so this fires ahead of self trade prevention.
	if body.PostOnly {
		if best := m.book.Best(o.Side.Opposite()); best != nil && crosses(o, best) {
			return nil, errors.New(errors.CodeWouldTakeLiquidity,
				"a post_only order at this price would take liquidity; re-price behind the touch").
				WithParam("price")
		}
	}

	// reduce_only: trim to what the position can absorb without flipping, before anything is
	// reserved or matched, so the fill or kill decision and the reserve both see the real size.
	if body.ReduceOnly {
		trimmed, err := s.reduceOnlyQty(cmd.Tenant, m, o)
		if err != nil {
			return nil, err
		}
		o.Qty = trimmed
	}

	// Fill or kill decides before it touches anything. Walking the book first costs a scan, and
	// it is the only way to avoid trading part of an order that must not trade at all.
	if o.TIF == TIFFOK && s.fillableQty(m, o) < o.Qty {
		return s.expireImmediately(cmd, ts, m, o), nil
	}

	// Reserve first. An order that cannot fund itself never reaches the book, so matching never
	// has to unwind a trade it should not have made.
	if err := s.reserve(cmd.Tenant, m, o); err != nil {
		return nil, err
	}

	// Self trade prevention in cancel_taker mode refuses the whole order before anything
	// trades, and the refusal is decided here rather than inside matching: the first maker this
	// order would meet is the best crossing one, and if that is the account's own the outcome is
	// already known. Deciding it while the command can still change nothing is what lets the
	// hold announce itself as an event below, because after this point the matching path cannot
	// refuse. The reserve stays first so the error precedence a caller sees is unchanged:
	// an order that can neither fund itself nor avoid itself is refused for the funding.
	if o.STP == STPCancelTaker {
		if best := m.book.Best(o.Side.Opposite()); best != nil &&
			best.Account == o.Account && crosses(o, best) {
			s.releaseAll(cmd.Tenant, m, o)
			return nil, errors.New(errors.CodeSelfTradeBlocked,
				"order would cross the account's own resting order").WithParam("price")
		}
	}

	ts.orders[o.ID] = o
	if o.ClientOrderID != "" {
		ts.byClientOrder[clientOrderKey{o.Account, o.ClientOrderID}] = o.ID
	}
	events := s.holdEvents(cmd, m, o)
	matched, err := s.match(cmd, ts, m, o)
	if err != nil {
		// The one refusal matching used to raise from here (cancel_taker before any fill) is
		// now decided above, before the hold consumed a sequence number. An error at this
		// point means a release or a fill tore mid-flight, and by then value has moved. Stop
		// the cell rather than leave a torn command behind, the same answer the invariant
		// checker gives.
		panic("engine: matching failed after the hold was placed: " + err.Error())
	}
	events = append(events, matched...)

	switch {
	case o.Remaining() == 0:
		posRel, cashRel := s.releaseAll(cmd.Tenant, m, o)
		events = append(events, s.releaseEvents(cmd, m, o.Account, cashRel, posRel)...)
	case o.TIF == TIFIOC || o.TIF == TIFFOK:
		// Immediate or cancel, and a market order, take what is there and give up the rest.
		// The contract's status table calls this expired rather than cancelled: cancelled is
		// what a caller, an expiry time or self trade prevention does, expired is what running
		// out of time in force does.
		remaining := o.Remaining()
		o.Cancelled += remaining
		s.retire(ts, o, OrderStatusExpired)
		posRel, cashRel := s.releaseAll(cmd.Tenant, m, o)
		events = append(events, s.marketEvent(cmd, m, OrderExpired{
			Order: o.ID, Account: o.Account, ClientOrderID: o.ClientOrderID,
			RemainingQty: remaining,
		}))
		events = append(events, s.releaseEvents(cmd, m, o.Account, cashRel, posRel)...)
	default:
		s.rest(ts, m, o)
	}

	events = append(events, s.bookDelta(cmd, m)...)
	events = append(events, s.marketEvent(cmd, m, OrderAccepted{
		Order:         o.ID,
		Account:       o.Account,
		ClientOrderID: o.ClientOrderID,
		Side:          o.Side,
		OrderTp:       o.Type,
		Price:         o.Price,
		Qty:           o.Qty,
		FilledQty:     o.Filled,
		Status:        o.Status,
		TIF:           o.TIF,
	}))
	return events, nil
}

func (s *State) validateOrder(m *Market, body PlaceOrder, issuedAt int64) error {
	// What is not built yet is refused explicitly rather than silently ignored, which is what
	// docs/GAPS.md tracks.
	if body.OrderTp != OrderTypeLimit && body.OrderTp != OrderTypeMarket {
		return errors.New(errors.CodeInvalidRequest, "type must be limit or market").WithParam("type")
	}
	if body.PostOnly {
		// post_only exists to rest; the combinations that can only take are refused as the
		// contradictions they are rather than becoming orders that always reject.
		if body.OrderTp == OrderTypeMarket {
			return errors.New(errors.CodeInvalidRequest,
				"a market order always takes liquidity, so post_only cannot apply").WithParam("post_only")
		}
		if body.TIF == TIFIOC || body.TIF == TIFFOK {
			return errors.New(errors.CodeInvalidRequest,
				"post_only only rests and %s only takes", body.TIF).WithParam("post_only")
		}
	}
	if body.ReduceOnly && m.Kind == MarketKindPair {
		return errors.New(errors.CodeInvalidRequest,
			"reduce_only needs a position, and a pair market holds assets rather than positions").
			WithParam("reduce_only")
	}
	if body.MaxSlippageBps != 0 {
		if body.OrderTp != OrderTypeMarket {
			return errors.New(errors.CodeInvalidRequest,
				"max_slippage_bps caps a market order's sweep; a limit order already has its price").
				WithParam("max_slippage_bps")
		}
		if body.MaxSlippageBps < 0 || body.MaxSlippageBps > maxFeeBps {
			return errors.New(errors.CodeInvalidRequest,
				"max_slippage_bps must be between 0 and %d", maxFeeBps).WithParam("max_slippage_bps")
		}
	}
	if body.ExpiresAt != 0 {
		// The contract: expires_at is only valid with gtc. The check runs against the tif the
		// order will actually have (the field defaults to gtc, and a market order is ioc
		// whatever the caller sent), so the refusal matches the behaviour, not the spelling.
		effective := body.TIF
		if body.OrderTp == OrderTypeMarket {
			effective = TIFIOC
		} else if effective == TIFInvalid {
			effective = TIFGTC
		}
		if effective != TIFGTC {
			return errors.New(errors.CodeInvalidRequest,
				"expires_at is only valid with gtc").WithParam("expires_at")
		}
		if body.ExpiresAt <= issuedAt {
			return errors.New(errors.CodeInvalidRequest,
				"expires_at is in the past").WithParam("expires_at")
		}
	}
	if body.Side != SideBuy && body.Side != SideSell {
		return errors.New(errors.CodeInvalidRequest, "side must be buy or sell").WithParam("side")
	}
	if body.Order == "" {
		return errors.New(errors.CodeInvalidRequest, "order id is required").WithParam("id")
	}
	if body.Qty <= 0 || !IsMultiple(int64(body.Qty), int64(m.LotSize)) {
		return errors.New(errors.CodeInvalidLot,
			"qty must be a positive multiple of the lot size").WithParam("qty")
	}
	// A quantity whose value at this market's ceiling cannot be represented has to be refused
	// here, with a code, rather than deeper down where the only answer left is an arithmetic
	// error the gateway can report as nothing but a 500. Too large is the caller's mistake, and
	// they should be told so.
	if _, err := Notional(m.MaxPrice, body.Qty, m.QtyScale); err != nil {
		return errors.New(errors.CodeInvalidRequest,
			"qty is too large for this market: its value at the maximum price is not representable").
			WithParam("qty")
	}
	// The contract: price is required for a limit order and forbidden for a market one. A market
	// order that carried a price would read as a limit order to whoever wrote it, and it is
	// better to say no than to guess which one they meant.
	if body.OrderTp == OrderTypeMarket {
		if body.Price != 0 {
			return errors.New(errors.CodeInvalidRequest,
				"a market order takes no price").WithParam("price")
		}
		return nil
	}
	if !IsMultiple(int64(body.Price), int64(m.TickSize)) {
		return errors.New(errors.CodeInvalidTick,
			"price must sit on the tick grid").WithParam("price")
	}
	if body.Price < m.MinPrice || body.Price > m.MaxPrice {
		return errors.New(errors.CodePriceOutOfBounds,
			"price is outside the market's range").WithParam("price")
	}
	return nil
}

// fillableQty is how much of an order could trade right now, walking the opposite side in priority
// order. Only the account's own resting interest is excluded: under every self trade prevention
// mode, meeting yourself does not produce a fill.
//
// Fill or kill needs this because it must decide before it changes anything. Nothing else does:
// ordinary matching learns the same thing by doing.
func (s *State) fillableQty(m *Market, taker *Order) Qty {
	var total Qty
	for _, maker := range m.book.Orders() {
		if maker.Side == taker.Side || maker.Account == taker.Account {
			continue
		}
		if !crosses(taker, maker) {
			continue
		}
		total += maker.Remaining()
		if total >= taker.Qty {
			return total
		}
	}
	return total
}

// expireImmediately records an order that never traded and never rested: a fill or kill that could
// not be filled. It is not an error, it is an order that reached the expired state on entry, which
// is what the contract's status table describes.
func (s *State) expireImmediately(cmd Command, ts *tenantState, m *Market, o *Order) []Event {
	o.Cancelled = o.Qty
	ts.orders[o.ID] = o
	if o.ClientOrderID != "" {
		ts.byClientOrder[clientOrderKey{o.Account, o.ClientOrderID}] = o.ID
	}
	s.retire(ts, o, OrderStatusExpired)

	return []Event{
		s.marketEvent(cmd, m, OrderExpired{
			Order: o.ID, Account: o.Account, ClientOrderID: o.ClientOrderID,
			RemainingQty: o.Qty,
		}),
		s.marketEvent(cmd, m, OrderAccepted{
			Order: o.ID, Account: o.Account, ClientOrderID: o.ClientOrderID,
			Side: o.Side, OrderTp: o.Type, Price: o.Price, Qty: o.Qty,
			FilledQty: 0, Status: o.Status, TIF: o.TIF,
		}),
	}
}

// reserve puts the order's collateral on hold, per the contract: a buy holds price times quantity
// of settlement currency, a sell holds the contracts it owns, or the short side's collateral for
// whatever it does not own.
//
// A buy also reserves headroom for the worst fee it could pay, because a buyer pays cash and
// receives contracts, so a fee charged at fill has nothing else to come out of. A seller needs no
// headroom: the fee is a fraction of proceeds that arrive in the same fill. Recorded in
// docs/DECISIONS.md.
//
// At the edges of the price range the reservation is legitimately nothing: a buy at the floor pays
// no premium, and a short sell at the ceiling receives the whole contract as premium and so posts
// none of its own. Those orders are admissible by every other rule the market declares, and the
// ledger's primitives treat a zero amount as a no operation so that they stay admissible all the
// way through the fill, the cancel and the resolution sweep.
func (s *State) reserve(t TenantID, m *Market, o *Order) error {
	notional, err := Notional(m.Premium(o.Price), o.Qty, m.QtyScale)
	if err != nil {
		return err
	}

	if o.Side == SideBuy {
		headroom, err := Fee(notional, worstFeeBps(m))
		if err != nil {
			return err
		}
		o.HeldCash = notional + headroom
		return s.ledger.Hold(t, o.Account, Cash(m.SettlementCurrency), o.HeldCash)
	}

	// Sell: cover with the position first, collateralise whatever is left.
	//
	// What can be covered is not simply what is available. Resting short sells have already
	// promised to deliver contracts this account does not own, and when they do, the position
	// falls. Contracts owed to those deliveries cannot also be reserved by a covered sell, or
	// the first one to fill leaves the other holding contracts that are no longer there.
	asset := m.PositionAsset()
	bal := s.ledger.Balance(t, o.Account, asset)
	obligation := m.shortObligation[o.Account]

	coverable := max(0, bal.Total-bal.Held-Amount(obligation))
	covered := Qty(min(Amount(o.Qty), coverable))
	short := o.Qty - covered
	if short > 0 && !m.AllowsShort() {
		return errors.New(errors.CodeInsufficientBalance,
			"selling %d needs %d of %s, the account has %d available and this market does not allow shorts",
			o.Qty, o.Qty, asset, coverable).WithParam("qty")
	}
	// The rule this keeps true, whatever order the fills arrive in: contracts reserved by other
	// resting orders are still there after everything this account has promised to deliver has
	// been delivered.
	//
	// The quantity that matters is the whole order, not just its short part. Delivering the
	// covered part also lowers the position, and it releases only this order's own reservation,
	// so another order's hold can be left stranded by it just as easily.
	//
	// Within one order the covered quantity always delivers before the short quantity, which is
	// why a single order may mix the two freely while stacking a short behind a resting covered
	// sell is refused. The way through is one order for the whole size. The general answer is
	// margin on the committed position instead of holds on the settled one, which is a design
	// of its own, recorded in docs/DECISIONS.md rather than smuggled in here.
	if short > 0 && bal.Held > max(0, bal.Total-Amount(obligation)-Amount(o.Qty)) {
		return errors.New(errors.CodeInsufficientBalance,
			"selling %d short would leave %d of %s reserved by resting orders unbacked; "+
				"cancel those first, or place one order for the whole size",
			o.Qty, bal.Held, asset).WithParam("qty")
	}

	if covered > 0 {
		o.HeldPosition = Amount(covered)
		if err := s.ledger.Hold(t, o.Account, asset, o.HeldPosition); err != nil {
			return err
		}
	}
	if short > 0 {
		collateral, err := Notional(m.MaxPrice-o.Price, short, m.QtyScale)
		if err != nil {
			return err
		}
		o.HeldCash = collateral
		if err := s.ledger.Hold(t, o.Account, Cash(m.SettlementCurrency), o.HeldCash); err != nil {
			// Undo the position hold: a rejected command leaves nothing behind.
			if o.HeldPosition > 0 {
				_ = s.ledger.Release(t, o.Account, asset, o.HeldPosition)
				o.HeldPosition = 0
			}
			o.HeldCash = 0
			return err
		}
		o.ShortQty = short
		m.shortObligation[o.Account] += short
	}
	return nil
}

// dropShortObligation takes quantity off the account's outstanding delivery promise, and forgets
// the account entirely when it owes nothing: an empty entry left behind would grow the map for
// every account that ever traded, and engine state is what has to fit in memory.
func (m *Market) dropShortObligation(account AccountID, qty Qty) {
	if qty <= 0 {
		return
	}
	left := m.shortObligation[account] - qty
	if left <= 0 {
		delete(m.shortObligation, account)
		return
	}
	m.shortObligation[account] = left
}

// slippageCap is the synthetic limit a capped market order sweeps to: the top of book plus (for
// a buy) or minus (for a sell) the permitted drift, rounded toward the caller onto the tick
// grid and clamped to the market's range. Rounding toward the caller is the conservative
// direction: a cap is a promise about the worst price, and rounding must tighten it, never
// loosen it.
func slippageCap(m *Market, best Price, side Side, bps int32) Price {
	// Overflow safe for any representable price: the split keeps every product under
	// best plus 10^8.
	drift := Price(int64(best)/10_000*int64(bps) + int64(best)%10_000*int64(bps)/10_000)
	if side == SideBuy {
		if drift > m.MaxPrice-best {
			return m.MaxPrice
		}
		capped := best + drift
		capped -= capped % m.TickSize
		return capped
	}
	if drift >= best-m.MinPrice {
		return m.MinPrice
	}
	capped := best - drift
	if r := capped % m.TickSize; r != 0 {
		capped += m.TickSize - r
	}
	return capped
}

// reduceOnlyQty trims a reduce_only order to what the account's position can absorb without
// flipping, net of what its other resting orders in this market already commit. For a sell that
// is the coverable quantity, the same number reserve computes (contracts held, minus holds,
// minus outstanding short deliveries), so a reduce_only sell is exactly a covered sell that
// trims instead of going short. For a buy it is the short position minus the account's resting
// buys, each of which will also raise the position when it fills. The trim lands on the lot
// grid, and a trim to nothing is refused: an order with nothing to reduce is a mistake the
// caller wants to hear about.
func (s *State) reduceOnlyQty(t TenantID, m *Market, o *Order) (Qty, error) {
	bal := s.ledger.Balance(t, o.Account, m.PositionAsset())
	var capacity Amount
	if o.Side == SideSell {
		capacity = bal.Total - bal.Held - Amount(m.shortObligation[o.Account])
	} else {
		var restingBuys Qty
		for _, r := range m.book.Orders() {
			if r.Account == o.Account && r.Side == SideBuy {
				restingBuys += r.Remaining()
			}
		}
		capacity = -bal.Total - Amount(restingBuys)
	}
	if capacity > Amount(o.Qty) {
		capacity = Amount(o.Qty)
	}
	capacity -= capacity % Amount(m.LotSize)
	if capacity <= 0 {
		return 0, errors.New(errors.CodeInvalidRequest,
			"reduce_only: the account has no position this order could shrink").WithParam("reduce_only")
	}
	return Qty(capacity), nil
}

// worstFeeBps is the largest fee this market could charge one side, whichever role the order ends
// up playing. Reserving for the worst case means a resting order can always pay its own fee.
func worstFeeBps(m *Market) int32 {
	worst := m.MakerFeeBps
	if m.TakerFeeBps > worst {
		worst = m.TakerFeeBps
	}
	if worst < 0 {
		return 0
	}
	return worst
}

// The balances channel speaks money. Every hold, release, fill and fee below announces itself
// as a BalanceChanged on the market's own sequence, per the contract's balances frame, and only
// for currency assets: a contract position is not a balance, it is visible through fills and the
// positions surface. A movement of zero announces nothing, the same identity rule the ledger
// primitives follow. See docs/DECISIONS.md, "The trading causes join the balances stream".

// balanceBody builds a BalanceChanged for an account's current balance in one asset, with the
// deltas the caller just applied. The triple is read at call time, so callers capture it at the
// moment the movement lands, not when the event list is assembled.
func (s *State) balanceBody(t TenantID, account AccountID, asset Asset,
	reason BalanceChangeReason, totalDelta, heldDelta Amount,
) BalanceChanged {
	b := s.ledger.Balance(t, account, asset)
	return BalanceChanged{
		Account: account, Asset: asset, Reason: reason,
		TotalDelta: totalDelta, HeldDelta: heldDelta,
		Total: b.Total, Held: b.Held,
	}
}

// holdEvents announces what reserve just locked: the settlement currency hold first, then a pair
// market's base currency hold, a fixed order because events are deterministic state.
func (s *State) holdEvents(cmd Command, m *Market, o *Order) []Event {
	var events []Event
	if o.HeldCash > 0 {
		events = append(events, s.marketEvent(cmd, m, s.balanceBody(
			cmd.Tenant, o.Account, Cash(m.SettlementCurrency), ReasonHold, 0, o.HeldCash)))
	}
	if o.HeldPosition > 0 {
		if asset := m.PositionAsset(); asset.IsCurrency() {
			events = append(events, s.marketEvent(cmd, m, s.balanceBody(
				cmd.Tenant, o.Account, asset, ReasonHold, 0, o.HeldPosition)))
		}
	}
	return events
}

// releaseEvents announces collateral handed back, in the same fixed order holdEvents uses.
func (s *State) releaseEvents(cmd Command, m *Market, account AccountID, cashAmt, posAmt Amount) []Event {
	var events []Event
	if cashAmt > 0 {
		events = append(events, s.marketEvent(cmd, m, s.balanceBody(
			cmd.Tenant, account, Cash(m.SettlementCurrency), ReasonRelease, 0, -cashAmt)))
	}
	if posAmt > 0 {
		if asset := m.PositionAsset(); asset.IsCurrency() {
			events = append(events, s.marketEvent(cmd, m, s.balanceBody(
				cmd.Tenant, account, asset, ReasonRelease, 0, -posAmt)))
		}
	}
	return events
}

// match sweeps the opposite side while it crosses, newest taker against oldest maker.
func (s *State) match(cmd Command, ts *tenantState, m *Market, taker *Order) ([]Event, error) {
	var events []Event

	for taker.Remaining() > 0 {
		maker := m.book.Best(taker.Side.Opposite())
		if maker == nil || !crosses(taker, maker) {
			break
		}

		if maker.Account == taker.Account {
			stopped, stpEvents, err := s.preventSelfTrade(cmd, ts, m, taker, maker)
			if err != nil {
				return nil, err
			}
			events = append(events, stpEvents...)
			if stopped {
				break
			}
			continue
		}

		qty := min(taker.Remaining(), maker.Remaining())
		fillEvents, err := s.executeFill(cmd, ts, m, taker, maker, qty, maker.Price)
		if err != nil {
			// Everything a fill needs was checked when the orders reserved their collateral,
			// so an error here means a precondition is wrong, and by then value has already
			// moved. A torn fill is worse than a stopped cell: this is the same answer the
			// invariant checker gives, for the same reason.
			panic("engine: fill failed after value moved: " + err.Error())
		}
		events = append(events, fillEvents...)
	}
	return events, nil
}

// crosses reports whether the resting order's price is acceptable to the incoming one. A buy
// crosses an ask at or below its limit, a sell crosses a bid at or above it.
func crosses(taker, maker *Order) bool {
	if taker.Side == SideBuy {
		return maker.Price <= taker.Price
	}
	return maker.Price >= taker.Price
}

// executeFill trades qty between two orders at price. The fill happens at the maker's price, so
// price improvement goes to the taker, which is what the contract's own partial fill example
// shows: a buy limit at 0.61 filling 40 at 0.60.
func (s *State) executeFill(cmd Command, ts *tenantState, m *Market, taker, maker *Order, qty Qty, price Price) ([]Event, error) {
	t := cmd.Tenant
	cash := Cash(m.SettlementCurrency)
	position := m.PositionAsset()

	// The cash that changes hands is the premium; the price the trade prints at is the absolute
	// one. They differ only for a scalar market with a floor above zero.
	notional, err := Notional(m.Premium(price), qty, m.QtyScale)
	if err != nil {
		return nil, err
	}

	buy, sell := taker, maker
	if taker.Side == SideSell {
		buy, sell = maker, taker
	}

	// What each account's money looks like before anything moves. The fill's balances frame is
	// the net of the whole choreography below (the slice released, the cash leg, the collateral
	// refund or posting), read per currency: the settlement currency for both sides, plus the
	// base currency when the position asset is money (pair markets). Taker before maker, the
	// same order the fill events take. The two accounts are distinct (matching never fills an
	// account against itself) and the two assets are distinct by construction, so there are no
	// duplicate probes to collapse.
	type balProbe struct {
		account AccountID
		asset   Asset
		before  Balance
	}
	probes := make([]balProbe, 0, 4)
	for _, acct := range []AccountID{taker.Account, maker.Account} {
		for _, asset := range []Asset{cash, position} {
			if !asset.IsCurrency() {
				continue
			}
			probes = append(probes, balProbe{acct, asset, s.ledger.Balance(t, acct, asset)})
		}
	}

	// 1. Give both orders back what they reserved for this quantity.
	if err := s.releaseSlice(t, m, buy, qty); err != nil {
		return nil, err
	}
	if err := s.releaseSlice(t, m, sell, qty); err != nil {
		return nil, err
	}

	// 2. Collateral deltas, computed from the positions as they stand right now.
	buyerPos := s.ledger.Balance(t, buy.Account, position).Total
	sellerPos := s.ledger.Balance(t, sell.Account, position).Total
	buyerDelta, err := collateralDelta(m, buyerPos, Amount(qty))
	if err != nil {
		return nil, err
	}
	sellerDelta, err := collateralDelta(m, sellerPos, -Amount(qty))
	if err != nil {
		return nil, err
	}

	escrow := m.EscrowAccount()
	if buyerDelta < 0 {
		if err := s.ledger.Transfer(t, escrow, buy.Account, cash, -buyerDelta); err != nil {
			return nil, err
		}
	}
	if sellerDelta < 0 {
		if err := s.ledger.Transfer(t, escrow, sell.Account, cash, -sellerDelta); err != nil {
			return nil, err
		}
	}

	// 3. Cash, then 4. position, then 5. collateral postings.
	if err := s.ledger.Transfer(t, buy.Account, sell.Account, cash, notional); err != nil {
		return nil, err
	}
	if err := s.ledger.Transfer(t, sell.Account, buy.Account, position, Amount(qty)); err != nil {
		return nil, err
	}
	if buyerDelta > 0 {
		if err := s.ledger.Transfer(t, buy.Account, escrow, cash, buyerDelta); err != nil {
			return nil, err
		}
	}
	if sellerDelta > 0 {
		if err := s.ledger.Transfer(t, sell.Account, escrow, cash, sellerDelta); err != nil {
			return nil, err
		}
	}

	// The trading movement is complete: capture each side's fill frame before the fee lands,
	// so every frame's triple is the balance exactly after its own cause and a client applying
	// deltas in sequence never double counts.
	var pend []BalanceChanged
	for _, p := range probes {
		now := s.ledger.Balance(t, p.account, p.asset)
		if now == p.before {
			continue
		}
		pend = append(pend, BalanceChanged{
			Account: p.account, Asset: p.asset, Reason: ReasonTrade,
			TotalDelta: now.Total - p.before.Total, HeldDelta: now.Held - p.before.Held,
			Total: now.Total, Held: now.Held,
		})
	}

	// 6. Fees.
	takerFee, err := Fee(notional, m.TakerFeeBps)
	if err != nil {
		return nil, err
	}
	makerFee, err := Fee(notional, m.MakerFeeBps)
	if err != nil {
		return nil, err
	}
	if err := s.ledger.ChargeFee(t, taker.Account, m.SettlementCurrency, takerFee); err != nil {
		return nil, err
	}
	if takerFee != 0 {
		pend = append(pend, s.balanceBody(t, taker.Account, cash, ReasonFee, -takerFee, 0))
	}
	if err := s.ledger.ChargeFee(t, maker.Account, m.SettlementCurrency, makerFee); err != nil {
		return nil, err
	}
	if makerFee != 0 {
		pend = append(pend, s.balanceBody(t, maker.Account, cash, ReasonFee, -makerFee, 0))
	}

	if _, err := taker.fill(qty, price, m.QtyScale); err != nil {
		return nil, err
	}
	if _, err := maker.fill(qty, price, m.QtyScale); err != nil {
		return nil, err
	}
	taker.FeesPaid += takerFee
	maker.FeesPaid += makerFee
	s.reduceRest(ts, m, maker, qty)

	// A fill can be what finishes an order, and a finished order joins the eviction queue like any
	// other. fill() already set the status, so this only enqueues.
	for _, o := range []*Order{taker, maker} {
		if o.Status == OrderStatusFilled {
			ts.retired = append(ts.retired, o.ID)
		}
	}
	s.evictRetired(ts)

	// Remember what each side has put into this market, net. Summed over every account this
	// equals escrow plus the fees the market collected, which is what lets a void refund
	// everybody exactly what they paid and still balance to the last minor unit.
	if m.Kind != MarketKindPair {
		buyFee, sellFee := takerFee, makerFee
		if taker.Side == SideSell {
			buyFee, sellFee = makerFee, takerFee
		}
		m.netCash[buy.Account] += notional + buyerDelta + buyFee
		m.netCash[sell.Account] += -notional + sellerDelta + sellFee
		m.feesCollected += takerFee + makerFee
	}

	// An order that is done gives back everything it still holds. Per fill slices cannot add up
	// to the whole exactly: fee headroom is rounded, and the rounding of the parts is not the
	// rounding of the sum, so a fully filled order can be left holding a minor unit or two. The
	// taker is handled again by the caller when it never rests; the maker is only ever released
	// here.
	type leftoverRelease struct {
		account   AccountID
		cash, pos Amount
	}
	var leftovers []leftoverRelease
	for _, o := range []*Order{taker, maker} {
		if o.Remaining() == 0 {
			posRel, cashRel := s.releaseAll(cmd.Tenant, m, o)
			if cashRel > 0 || posRel > 0 {
				leftovers = append(leftovers, leftoverRelease{o.Account, cashRel, posRel})
			}
		}
	}

	m.lastTrade = price
	m.updateBasis(buy.Account, buyerPos, Amount(qty), price)
	m.updateBasis(sell.Account, sellerPos, -Amount(qty), price)

	tradeID := m.nextTradeID()
	events := []Event{
		s.marketEvent(cmd, m, Trade{
			Trade: tradeID, Price: price, Qty: qty, TakerSide: taker.Side,
		}),
		s.marketEvent(cmd, m, Fill{
			Fill: tradeID + ":t", Trade: tradeID, Order: taker.ID, Account: taker.Account,
			Side: taker.Side, Price: price, Qty: qty, Liquidity: LiquidityTaker,
			Fee: takerFee, RemainingQty: taker.Remaining(),
		}),
		s.marketEvent(cmd, m, Fill{
			Fill: tradeID + ":m", Trade: tradeID, Order: maker.ID, Account: maker.Account,
			Side: maker.Side, Price: maker.Price, Qty: qty, Liquidity: LiquidityMaker,
			Fee: makerFee, RemainingQty: maker.Remaining(),
		}),
	}
	for _, b := range pend {
		events = append(events, s.marketEvent(cmd, m, b))
	}
	for _, lo := range leftovers {
		events = append(events, s.releaseEvents(cmd, m, lo.account, lo.cash, lo.pos)...)
	}
	return events, nil
}

// collateralDelta is how much more, or less, collateral an account must have in escrow after its
// position moves by delta. Full collateral on the short side, nothing on the long side: a long
// already paid for what it holds.
func collateralDelta(m *Market, position, delta Amount) (Amount, error) {
	if !m.AllowsShort() {
		return 0, nil // pair markets mint nothing and escrow nothing
	}
	before, err := shortCollateral(m, position)
	if err != nil {
		return 0, err
	}
	after, err := shortCollateral(m, position+delta)
	if err != nil {
		return 0, err
	}
	return after - before, nil
}

func shortCollateral(m *Market, position Amount) (Amount, error) {
	if position >= 0 {
		return 0, nil
	}
	return Notional(Price(m.ContractValue()), Qty(-position), m.QtyScale)
}

// releaseSlice hands back the part of an order's hold that belongs to qty. Position holds are
// consumed first, so a partly covered sell spends its contracts before its collateral.
func (s *State) releaseSlice(t TenantID, m *Market, o *Order, qty Qty) error {
	remaining := Amount(qty)

	if o.HeldPosition > 0 {
		n := min(o.HeldPosition, remaining)
		if err := s.ledger.Release(t, o.Account, m.PositionAsset(), n); err != nil {
			return err
		}
		o.HeldPosition -= n
		remaining -= n
	}
	// Whatever this quantity did not cover with contracts is delivered from the short, so that
	// much of the promise is now kept and comes off the account's obligation.
	if delivered := min(Qty(remaining), o.ShortQty); delivered > 0 {
		o.ShortQty -= delivered
		m.dropShortObligation(o.Account, delivered)
	}
	if remaining == 0 || o.HeldCash == 0 {
		return nil
	}

	// The cash slice for this quantity, at the order's own price: what it reserved per unit
	// times the units being filled, capped by what is actually still held.
	perUnit := m.Premium(o.Price)
	if o.Side == SideSell {
		// What a short reserves is the rest of the contract: full collateral minus the premium
		// it will receive, which is max_price minus its own price whatever the floor is.
		perUnit = m.MaxPrice - o.Price
	}
	slice, err := Notional(perUnit, Qty(remaining), m.QtyScale)
	if err != nil {
		return err
	}
	if o.Side == SideBuy {
		headroom, err := Fee(slice, worstFeeBps(m))
		if err != nil {
			return err
		}
		slice += headroom
	}
	slice = min(slice, o.HeldCash)
	if slice == 0 {
		return nil
	}
	if err := s.ledger.Release(t, o.Account, Cash(m.SettlementCurrency), slice); err != nil {
		return err
	}
	o.HeldCash -= slice
	return nil
}

// releaseAll returns everything an order still holds, which is what a cancel, or a remainder that
// never rests, has to do. It reports what it released, position then cash, so callers can emit
// the balances events the feed serves.
func (s *State) releaseAll(t TenantID, m *Market, o *Order) (posReleased, cashReleased Amount) {
	if o.ShortQty > 0 {
		m.dropShortObligation(o.Account, o.ShortQty)
		o.ShortQty = 0
	}
	posReleased, cashReleased = o.HeldPosition, o.HeldCash
	if o.HeldPosition > 0 {
		_ = s.ledger.Release(t, o.Account, m.PositionAsset(), o.HeldPosition)
		o.HeldPosition = 0
	}
	if o.HeldCash > 0 {
		_ = s.ledger.Release(t, o.Account, Cash(m.SettlementCurrency), o.HeldCash)
		o.HeldCash = 0
	}
	return posReleased, cashReleased
}

// preventSelfTrade applies the mode the order asked for when it meets its own resting interest. It
// reports whether matching must stop.
func (s *State) preventSelfTrade(cmd Command, ts *tenantState, m *Market, taker, maker *Order) (bool, []Event, error) {
	switch taker.STP {
	case STPCancelTaker:
		// An order that would meet itself before trading anything is refused up in
		// applyPlaceOrder, before its hold is placed. Reaching this branch with nothing filled
		// would mean that check and this one disagree about the book, which is a torn engine;
		// the error propagates into applyPlaceOrder's panic.
		if taker.Filled == 0 {
			return true, nil, errors.New(errors.CodeSelfTradeBlocked,
				"order would cross the account's own resting order").WithParam("price")
		}
		// Once something has traded there is nothing to roll back (the journal cannot express
		// half a command), so the remainder is cancelled instead.
		taker.Cancelled += taker.Remaining()
		s.retire(ts, taker, OrderStatusCancelled)
		posRel, cashRel := s.releaseAll(cmd.Tenant, m, taker)
		events := []Event{s.marketEvent(cmd, m, OrderCancelled{
			Order: taker.ID, Account: taker.Account, ClientOrderID: taker.ClientOrderID,
			RemainingQty: 0, Reason: CancelBySelfTrade,
		})}
		events = append(events, s.releaseEvents(cmd, m, taker.Account, cashRel, posRel)...)
		return true, events, nil

	case STPDecrement:
		// Both sides give up the overlap without trading.
		n := min(taker.Remaining(), maker.Remaining())
		tCash, tPos := taker.HeldCash, taker.HeldPosition
		mCash, mPos := maker.HeldCash, maker.HeldPosition
		if err := s.releaseSlice(cmd.Tenant, m, taker, n); err != nil {
			return true, nil, err
		}
		if err := s.releaseSlice(cmd.Tenant, m, maker, n); err != nil {
			return true, nil, err
		}
		taker.Cancelled += n
		maker.Cancelled += n
		s.reduceRest(ts, m, maker, n)
		// Whichever side is used up gives back everything it still holds. Per quantity slices
		// cannot add up to the whole exactly, because fee headroom rounds, so a leftover minor
		// unit would otherwise stay locked on a terminal order forever.
		if maker.Remaining() == 0 {
			s.retire(ts, maker, OrderStatusCancelled)
			s.releaseAll(cmd.Tenant, m, maker)
		}
		stop := false
		if taker.Remaining() == 0 {
			s.retire(ts, taker, OrderStatusCancelled)
			s.releaseAll(cmd.Tenant, m, taker)
			stop = true
		}
		events := []Event{s.marketEvent(cmd, m, OrderCancelled{
			Order: maker.ID, Account: maker.Account, ClientOrderID: maker.ClientOrderID,
			RemainingQty: maker.Remaining(), Reason: CancelBySelfTrade,
		})}
		// One release frame per currency for both sides together: the two orders belong to the
		// same account (that is what self trade means), and one frame whose delta is the sum is
		// what keeps the per account chain of triples consistent. What the per order held
		// fields lost, slices and leftovers combined, is exactly what went back to available.
		relCash := (tCash - taker.HeldCash) + (mCash - maker.HeldCash)
		relPos := (tPos - taker.HeldPosition) + (mPos - maker.HeldPosition)
		events = append(events, s.releaseEvents(cmd, m, taker.Account, relCash, relPos)...)
		return stop, events, nil

	default: // STPCancelMaker, the contract's default
		remaining := maker.Remaining()
		s.unrest(ts, m, maker)
		maker.Cancelled += remaining
		s.retire(ts, maker, OrderStatusCancelled)
		posRel, cashRel := s.releaseAll(cmd.Tenant, m, maker)
		events := []Event{s.marketEvent(cmd, m, OrderCancelled{
			Order: maker.ID, Account: maker.Account, ClientOrderID: maker.ClientOrderID,
			RemainingQty: 0, Reason: CancelBySelfTrade,
		})}
		events = append(events, s.releaseEvents(cmd, m, maker.Account, cashRel, posRel)...)
		return false, events, nil
	}
}

func (s *State) applyCancelOrder(cmd Command, body CancelOrder) ([]Event, error) {
	ts := s.tenants[cmd.Tenant]
	if ts == nil {
		return nil, errors.New(errors.CodeNotFound, "no such order: %s", body.Order).WithParam("id")
	}
	o, ok := ts.orders[body.Order]
	if !ok || (body.Account != "" && o.Account != body.Account) {
		return nil, errors.New(errors.CodeNotFound, "no such order: %s", body.Order).WithParam("id")
	}
	if o.Status.Terminal() {
		return nil, errors.New(errors.CodeOrderNotCancellable,
			"order %s is %s", o.ID, o.Status).WithParam("id")
	}
	m, ok := ts.markets[o.Market]
	if !ok {
		return nil, errors.New(errors.CodeNotFound, "no such market: %s", o.Market).WithParam("market")
	}

	remaining := o.Remaining()
	s.unrest(ts, m, o)
	posRel, cashRel := s.releaseAll(cmd.Tenant, m, o)
	o.Cancelled += remaining
	s.retire(ts, o, OrderStatusCancelled)

	events := []Event{s.marketEvent(cmd, m, OrderCancelled{
		Order: o.ID, Account: o.Account, ClientOrderID: o.ClientOrderID,
		RemainingQty: remaining, Reason: CancelByUser,
	})}
	events = append(events, s.releaseEvents(cmd, m, o.Account, cashRel, posRel)...)
	return append(events, s.bookDelta(cmd, m)...), nil
}

// bookDelta emits the levels this command changed, in absolute sizes. No changes, no event: a feed
// that emits empty deltas trains its readers to ignore them.
func (s *State) bookDelta(cmd Command, m *Market) []Event {
	bids, asks := m.book.TakeDelta()
	if len(bids) == 0 && len(asks) == 0 {
		return nil
	}
	return []Event{s.marketEvent(cmd, m, BookDelta{Bids: bids, Asks: asks})}
}

// nextTradeID mints an id that depends only on state the journal replays, never on a clock or a
// random source, so the same log produces the same trade ids.
func (m *Market) nextTradeID() string {
	m.trades++
	return "trd_" + string(m.ID) + "_" + strconv.FormatUint(m.trades, 10)
}
