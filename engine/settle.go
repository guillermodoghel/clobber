package engine

import (
	"sort"

	"github.com/clobberhq/clobber/errors"
)

// Resolution and settlement: one command, one atomic step, no partial state.
//
// The contract is explicit that there is no un-resolve endpoint, because reversing one would mean
// debiting users who have already withdrawn. So this path validates everything it possibly can
// before it moves the first unit of value, and it ends with escrow at exactly zero, which the
// invariant checker verifies on the way out.

func (s *State) applyResolveMarket(cmd Command, body ResolveMarket) ([]Event, error) {
	ts := s.tenants[cmd.Tenant]
	if ts == nil {
		return nil, errors.New(errors.CodeNotFound, "no such market: %s", body.Market).WithParam("market")
	}
	m, ok := ts.markets[body.Market]
	if !ok {
		return nil, errors.New(errors.CodeNotFound, "no such market: %s", body.Market).WithParam("market")
	}
	if err := m.checkResolvable(body); err != nil {
		return nil, err
	}

	// Everything below this line is validated first and applied second. The payouts are computed
	// from the positions as they stand, and a void's debits are checked against real balances,
	// before anything moves.
	positions := s.positions(cmd.Tenant, m)
	plan, err := s.settlementPlan(cmd.Tenant, m, body.Outcome, positions)
	if err != nil {
		return nil, err
	}

	events := s.cancelBook(cmd, ts, m)
	events = append(events, s.marketEvent(cmd, m, MarketResolved{
		Market: m.ID, Outcome: body.Outcome, EvidenceURL: body.EvidenceURL,
	}))
	m.Status = MarketStatusResolved

	payouts, paid, err := s.applySettlement(cmd, m, plan, positions, body.Outcome)
	if err != nil {
		// Nothing above this point can fail on a validated plan, so if it does, value has
		// already moved and the ledger cannot be trusted. Same answer as everywhere else.
		panic("engine: settlement failed after value moved: " + err.Error())
	}

	m.Status = MarketStatusSettled
	m.netCash = nil
	m.shortObligation = nil
	m.basis = nil

	events = append(events, payouts...)
	events = append(events, s.marketEvent(cmd, m, MarketSettled{
		Market: m.ID, PaidOut: paid, Positions: len(positions),
	}))
	return events, nil
}

// checkResolvable applies the contract's rules about when a market may be resolved and what an
// outcome may say.
func (m *Market) checkResolvable(body ResolveMarket) error {
	if m.Kind == MarketKindPair {
		return errors.New(errors.CodeMarketNotResolvable,
			"a pair market never resolves").WithParam("market")
	}
	if m.Status != MarketStatusOpen && m.Status != MarketStatusClosed {
		return errors.New(errors.CodeMarketNotResolvable,
			"market %s is %s: resolution needs open or closed", m.Symbol, m.Status).WithParam("market")
	}
	switch body.Outcome.Kind {
	case OutcomeYes, OutcomeNo, OutcomeVoid:
		if m.Kind == MarketKindScalar && body.Outcome.Kind != OutcomeVoid {
			return errors.New(errors.CodeInvalidRequest,
				"a scalar market settles to a value, not %s", body.Outcome.Kind).WithParam("outcome")
		}
	case OutcomeScalar:
		if m.Kind != MarketKindScalar {
			return errors.New(errors.CodeInvalidRequest,
				"only a scalar market settles to a value").WithParam("outcome")
		}
		v := body.Outcome.Value
		if v < m.MinPrice || v > m.MaxPrice {
			return errors.New(errors.CodePriceOutOfBounds,
				"outcome is outside the market's range").WithParam("outcome")
		}
		// On the tick grid, for the same reason prices are: off the grid, some payout would not
		// be a whole number of minor units and settlement would have to round.
		if !IsMultiple(int64(v), int64(m.TickSize)) {
			return errors.New(errors.CodeInvalidTick,
				"outcome must sit on the tick grid").WithParam("outcome")
		}
	default:
		return errors.New(errors.CodeInvalidRequest,
			"outcome must be yes, no, void or a value").WithParam("outcome")
	}

	// cancel_resting defaults to true. Passing false is read as a safety catch, not as an
	// instruction to strand the holds behind resting orders: a settled market can never fill
	// them, and quietly locking a customer's collateral forever is the worst of the readings.
	// See docs/DECISIONS.md.
	if !body.CancelResting && m.book.Len() > 0 {
		return errors.New(errors.CodeMarketNotResolvable,
			"%d orders are still resting and cancel_resting is false", m.book.Len()).WithParam("cancel_resting")
	}
	return nil
}

// position is one account's stake in the market being settled.
type position struct {
	account AccountID
	qty     Amount // positive long, negative short
}

// positions lists every account holding the market's contracts, in a fixed order. Sorted, because
// the payouts below are emitted as events and the event stream is part of deterministic state.
//
// It walks the tenant's own accounts rather than the ledger. Walking the ledger meant sorting every
// balance of every tenant on the cell on each settlement, so one customer's settlement cost grew
// with another customer's account count: a performance coupling straight through the isolation
// boundary the rest of the design is built on. Measured before the change, settling one small
// market took 4.6ms with ten thousand accounts present, and the engine is a single goroutine, so
// that time is charged to everybody.
func (s *State) positions(t TenantID, m *Market) []position {
	ts, ok := s.tenants[t]
	if !ok {
		return nil
	}
	asset := m.PositionAsset()
	out := make([]position, 0, 8)
	for id := range ts.accounts {
		if b := s.ledger.Balance(t, id, asset); b.Total != 0 {
			out = append(out, position{account: id, qty: b.Total})
		}
	}
	// Map iteration is unordered and these become events, so the order has to be imposed here.
	sort.Slice(out, func(i, j int) bool { return out[i].account < out[j].account })
	return out
}

// settlementPlan is what each account is owed, worked out before anything is written. A negative
// amount is a debit, which only a void produces.
type settlementPlan map[AccountID]Amount

// settlementPlan computes the payouts and checks that every debit can actually be collected.
func (s *State) settlementPlan(t TenantID, m *Market, outcome Outcome, positions []position) (settlementPlan, error) {
	plan := make(settlementPlan, len(positions))

	if outcome.Kind == OutcomeVoid {
		// A void unwinds the market: every account gets back exactly what it put in, fees
		// included, which is what netCash has been accumulating on every fill. Summed over all
		// accounts that is escrow plus the fees this market collected, so the refunds balance
		// to the last minor unit by construction.
		for account, net := range m.netCash {
			if net != 0 {
				plan[account] = net
			}
		}
		// An account that took profit out of this market owes it back, and it may have spent
		// it. Checking now means a void either happens completely or does not happen at all,
		// rather than failing halfway with some accounts paid.
		for _, account := range plan.accounts() {
			if owed := -plan[account]; owed > 0 {
				if avail := s.ledger.Available(t, account, Cash(m.SettlementCurrency)); avail < owed {
					return nil, errors.New(errors.CodeInsufficientBalance,
						"account %s realised %d from this market and has %d available, "+
							"so the void cannot be unwound", account, owed, avail).WithParam("outcome")
				}
			}
		}
		return plan, nil
	}

	value := m.settlementValue(outcome)
	for _, p := range positions {
		var amount Amount
		var err error
		if p.qty > 0 {
			// A long is paid the settled value above the floor.
			amount, err = Notional(value-m.MinPrice, Qty(p.qty), m.QtyScale)
		} else {
			// A short keeps whatever the value did not reach.
			amount, err = Notional(m.MaxPrice-value, Qty(-p.qty), m.QtyScale)
		}
		if err != nil {
			return nil, err
		}
		if amount != 0 {
			plan[p.account] += amount
		}
	}
	return plan, nil
}

// settlementValue is the price the market settled at, in absolute units.
func (m *Market) settlementValue(outcome Outcome) Price {
	switch outcome.Kind {
	case OutcomeYes:
		return m.MaxPrice
	case OutcomeNo:
		return m.MinPrice
	default:
		return outcome.Value
	}
}

// accounts returns the plan's accounts in a fixed order.
func (p settlementPlan) accounts() []AccountID {
	out := make([]AccountID, 0, len(p))
	for a := range p {
		out = append(out, a)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// applySettlement writes the payouts and burns every position. Escrow must end at exactly zero,
// which the invariant checker confirms on the way out of the command.
func (s *State) applySettlement(cmd Command, m *Market, plan settlementPlan, positions []position, outcome Outcome) ([]Event, Amount, error) {
	t := cmd.Tenant
	cash := Cash(m.SettlementCurrency)
	escrow := m.EscrowAccount()

	// A void gives the fees back too. They move to escrow first so that every account is paid
	// from one place and escrow lands on zero.
	if outcome.Kind == OutcomeVoid && m.feesCollected != 0 {
		if err := s.ledger.Transfer(t, SystemFees, escrow, cash, m.feesCollected); err != nil {
			return nil, 0, err
		}
		m.feesCollected = 0
	}

	reason := ReasonSettlement
	if outcome.Kind == OutcomeVoid {
		reason = ReasonVoidRefund
	}

	var paid Amount
	var events []Event
	for _, account := range plan.accounts() {
		amount := plan[account]
		var err error
		if amount > 0 {
			err = s.ledger.Transfer(t, escrow, account, cash, amount)
			paid += amount
		} else {
			err = s.ledger.Transfer(t, account, escrow, cash, -amount)
		}
		if err != nil {
			return nil, 0, err
		}
		events = append(events, s.emitBalance(cmd, m, account, cash, reason, amount,
			s.ledger.Balance(t, account, cash)))
	}

	// Burn the positions: contracts flow from the longs back to the shorts until both sides are
	// flat. Positions sum to zero, so this always lands exactly.
	if err := s.burnPositions(t, m, positions); err != nil {
		return nil, 0, err
	}
	return events, paid, nil
}

func (s *State) burnPositions(t TenantID, m *Market, positions []position) error {
	asset := m.PositionAsset()
	var longs, shorts []position
	for _, p := range positions {
		// Resolution cancelled every resting order, so nothing is on hold any more.
		if p.qty > 0 {
			longs = append(longs, p)
		} else if p.qty < 0 {
			shorts = append(shorts, position{p.account, -p.qty})
		}
	}

	li, si := 0, 0
	for li < len(longs) && si < len(shorts) {
		n := min(longs[li].qty, shorts[si].qty)
		if err := s.ledger.Transfer(t, longs[li].account, shorts[si].account, asset, n); err != nil {
			return err
		}
		longs[li].qty -= n
		shorts[si].qty -= n
		if longs[li].qty == 0 {
			li++
		}
		if shorts[si].qty == 0 {
			si++
		}
	}
	return nil
}

// cancelBook clears every resting order and releases its holds, which the contract calls the first
// step of resolution.
func (s *State) cancelBook(cmd Command, ts *tenantState, m *Market) []Event {
	resting := m.book.Orders()
	events := make([]Event, 0, len(resting)+1)
	for _, o := range resting {
		remaining := o.Remaining()
		s.unrest(ts, m, o)
		posRel, cashRel := s.releaseAll(cmd.Tenant, m, o)
		o.Cancelled += remaining
		s.retire(ts, o, OrderStatusCancelled)
		events = append(events, s.marketEvent(cmd, m, OrderCancelled{
			Order: o.ID, Account: o.Account, ClientOrderID: o.ClientOrderID,
			RemainingQty: remaining, Reason: CancelByResolution,
		}))
		events = append(events, s.releaseEvents(cmd, m, o.Account, cashRel, posRel)...)
	}
	return append(events, s.bookDelta(cmd, m)...)
}

// emitBalance is a balance change event for a settlement payout. It travels on the market's own
// sequence, because a client watching this market has to be able to order it against the fills
// that led to it.
func (s *State) emitBalance(cmd Command, m *Market, account AccountID, asset Asset,
	reason BalanceChangeReason, delta Amount, after Balance,
) Event {
	return s.marketEvent(cmd, m, BalanceChanged{
		Account: account, Asset: asset, Reason: reason,
		TotalDelta: delta, Total: after.Total, Held: after.Held,
	})
}
