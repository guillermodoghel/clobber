package naive

import (
	"fmt"
	"sort"

	"github.com/clobberhq/clobber/engine"
)

// Balances and reservations, recomputed rather than maintained.
//
// Nothing here stores a hold. Held is a pure function of the orders that are resting right now:
// walk them in arrival order, work out what each one needs, add it up. That makes a whole class of
// bug structurally impossible, the one where a reservation is taken and not given back, which is
// exactly the class the real engine is exposed to because it carves holds into slices as fills
// arrive. If the two disagree, the real engine leaked.

// Balance is what an account holds in an asset. Missing means zero.
func (e *Engine) Balance(a engine.AccountID, asset engine.Asset) engine.Amount {
	return e.balance(a, asset)
}

// Held is what an account's resting orders require, derived from those orders every time it is
// asked. A covered sell reserves contracts, a short sell reserves the rest of the contract value in
// cash, a buy reserves what it will pay plus the worst fee it could be charged.
//
// The account's own contracts are claimed by its sells in arrival order, which is the same rule
// the real engine applies when it decides how much of an order is covered.
func (e *Engine) Held(a engine.AccountID, asset engine.Asset) engine.Amount {
	var total engine.Amount
	for _, m := range e.sortedMarkets() {
		position := e.positionAsset(m)
		cash := engine.Cash(m.Currency)
		if asset != position && asset != cash {
			continue
		}
		for _, o := range e.restingOf(m, a) {
			if o.Side == engine.SideBuy {
				if asset == cash {
					notional := mul(e.premium(m, o.Price), o.remaining(), m.QtyScale)
					total += notional + bps(notional, worst(m))
				}
				continue
			}
			covered, short := o.split()
			if asset == position {
				total += engine.Amount(covered)
			}
			if short > 0 && asset == cash {
				total += mul(m.Max-o.Price, short, m.QtyScale)
			}
		}
	}
	return total
}

// split is how much of an order is still backed by contracts and how much is still a promise to
// deliver from a short. The covered part is consumed first, which is the same order the real engine
// consumes its reservations in.
func (o *Order) split() (covered, short engine.Qty) {
	consumed := o.Qty - o.remaining()
	covered = max(0, o.Covered-consumed)
	return covered, o.remaining() - covered
}

// obligation is how much an account's resting sells still have to deliver from a short.
func (e *Engine) obligation(m *Market, a engine.AccountID) engine.Qty {
	var total engine.Qty
	for _, o := range e.restingOf(m, a) {
		if o.Side == engine.SideSell {
			_, short := o.split()
			total += short
		}
	}
	return total
}

// coverable is how many contracts an account still has free to back a new sell: what it owns, less
// what its resting orders have reserved, less what it has already promised to deliver short.
func (e *Engine) coverable(m *Market, a engine.AccountID) engine.Amount {
	position := e.positionAsset(m)
	return max(0, e.balance(a, position)-e.Held(a, position)-engine.Amount(e.obligation(m, a)))
}

// restingOf is an account's live orders in one market, in arrival order.
func (e *Engine) restingOf(m *Market, a engine.AccountID) []*Order {
	var out []*Order
	for _, id := range e.placed {
		if o := e.orders[id]; o.Market == m.ID && o.Account == a && o.resting() && o.remaining() > 0 {
			out = append(out, o)
		}
	}
	return out
}

func (e *Engine) sortedMarkets() []*Market {
	out := make([]*Market, 0, len(e.markets))
	for _, m := range e.markets {
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// Accounts lists every account that has ever existed, in a fixed order.
func (e *Engine) Accounts() []engine.AccountID {
	out := make([]engine.AccountID, 0, len(e.accounts))
	for a := range e.accounts {
		out = append(out, a)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// MarketStatus reports where a market is in its lifecycle.
func (e *Engine) MarketStatus(id engine.MarketID) engine.MarketStatus {
	if m, ok := e.markets[id]; ok {
		return m.Status
	}
	return engine.MarketStatusInvalid
}

func (e *Engine) balance(a engine.AccountID, asset engine.Asset) engine.Amount {
	if m, ok := e.balances[a]; ok {
		return m[asset]
	}
	return 0
}

func (e *Engine) available(a engine.AccountID, asset engine.Asset) engine.Amount {
	return e.balance(a, asset) - e.Held(a, asset)
}

func (e *Engine) add(a engine.AccountID, asset engine.Asset, amount engine.Amount) {
	if e.balances[a] == nil {
		e.balances[a] = map[engine.Asset]engine.Amount{}
	}
	e.balances[a][asset] += amount
}

func (e *Engine) move(from, to engine.AccountID, asset engine.Asset, amount engine.Amount) {
	if amount == 0 {
		return
	}
	e.add(from, asset, -amount)
	e.add(to, asset, amount)
}

func (e *Engine) chargeFee(a engine.AccountID, asset engine.Asset, fee engine.Amount) {
	if fee == 0 {
		return
	}
	e.move(a, engine.SystemFees, asset, fee)
}

// positionAsset is what trading a market moves. A pair market moves its base currency; anything
// that settles moves contracts.
func (e *Engine) positionAsset(m *Market) engine.Asset {
	if m.Kind == engine.MarketKindPair {
		return engine.Cash(m.Base)
	}
	return engine.Contract(m.ID)
}

// premium is the cash that changes hands per contract: the price above the floor, except on a pair
// market where the price is the rate in full.
func (e *Engine) premium(m *Market, p engine.Price) engine.Price {
	if m.Kind == engine.MarketKindPair {
		return p
	}
	return p - m.Min
}

// collateral is what a position requires in escrow: full contract value on the short side, nothing
// on the long side. Recomputed from the position every time, never adjusted by a delta.
func (e *Engine) collateral(m *Market, position engine.Amount) engine.Amount {
	if m.Kind == engine.MarketKindPair || position >= 0 {
		return 0
	}
	return mul(m.Max-m.Min, engine.Qty(-position), m.QtyScale)
}

// canAfford decides whether an order may be accepted, by asking what the account would look like
// with it resting. Two things have to hold: no available balance goes negative, and the contracts
// other orders have reserved survive everything this account has promised to deliver.
//
// The order has to be in place for the question to be answerable, so it is recorded first and
// taken back out if the answer is no.
func (e *Engine) canAfford(m *Market, o *Order) error {
	cash := engine.Cash(m.Currency)
	position := e.positionAsset(m)

	// The stranding rule is about what is already committed, so it is asked before this order
	// joins them: the contracts other orders have reserved have to still be there after every
	// short the account has promised, this one included, has been delivered.
	if o.Side == engine.SideSell {
		o.Covered = engine.Qty(min(engine.Amount(o.Qty), e.coverable(m, o.Account)))
		if short := o.Qty - o.Covered; short > 0 {
			if m.Kind == engine.MarketKindPair {
				return fmt.Errorf("pair markets forbid shorts")
			}
			held := e.Held(o.Account, position)
			room := max(0, e.balance(o.Account, position)-
				engine.Amount(e.obligation(m, o.Account))-engine.Amount(o.Qty))
			if held > room {
				return fmt.Errorf("short would strand another order's contracts")
			}
		}
	}

	// Affordability is about the order itself, so for that one it has to be in place: what is
	// being asked is whether the account can still cover everything it is committed to.
	e.record(o)
	defer e.unrecord(o)
	if e.available(o.Account, cash) < 0 {
		return fmt.Errorf("insufficient balance")
	}
	return nil
}

// resolve settles a market: cancel what is resting, pay everyone, burn the positions.
func (e *Engine) resolve(body engine.ResolveMarket) error {
	m, ok := e.markets[body.Market]
	if !ok {
		return fmt.Errorf("no such market")
	}
	if m.Kind == engine.MarketKindPair {
		return fmt.Errorf("pair markets never resolve")
	}
	if m.Status != engine.MarketStatusOpen && m.Status != engine.MarketStatusClosed {
		return fmt.Errorf("not resolvable")
	}
	if !body.CancelResting && e.restingCount(m) > 0 {
		return fmt.Errorf("orders are resting and cancel_resting is false")
	}

	cash := engine.Cash(m.Currency)
	escrow := engine.EscrowAccount(m.ID)
	position := e.positionAsset(m)

	// What each account is owed, worked out before anything moves.
	payouts := map[engine.AccountID]engine.Amount{}
	if body.Outcome.Kind == engine.OutcomeVoid {
		// Everything this market ever took from an account, summed out of the fill log rather
		// than accumulated as it went.
		for _, f := range m.fills {
			payouts[f.account] += f.cash + f.fee
		}
		for _, a := range e.Accounts() {
			// Cancelling the resting orders comes first and frees their reservations, so the
			// balance that matters is the one after that.
			if owed := -payouts[a]; owed > 0 && e.availableAfterCancel(m, a, cash) < owed {
				return fmt.Errorf("void cannot claw back spent profit")
			}
		}
	} else {
		value := body.Outcome.Value
		switch body.Outcome.Kind {
		case engine.OutcomeYes:
			value = m.Max
		case engine.OutcomeNo:
			value = m.Min
		}
		for _, a := range e.Accounts() {
			switch p := e.balance(a, position); {
			case p > 0:
				payouts[a] += mul(value-m.Min, engine.Qty(p), m.QtyScale)
			case p < 0:
				payouts[a] += mul(m.Max-value, engine.Qty(-p), m.QtyScale)
			}
		}
	}

	for _, id := range e.placed {
		o := e.orders[id]
		if o.Market == m.ID && o.resting() {
			o.Killed += o.remaining()
			o.Status = engine.OrderStatusCancelled
		}
	}
	m.Status = engine.MarketStatusResolved

	if body.Outcome.Kind == engine.OutcomeVoid {
		var fees engine.Amount
		for _, f := range m.fills {
			fees += f.fee
		}
		e.move(engine.SystemFees, escrow, cash, fees)
	}
	for _, a := range e.Accounts() {
		switch amount := payouts[a]; {
		case amount > 0:
			e.move(escrow, a, cash, amount)
		case amount < 0:
			e.move(a, escrow, cash, -amount)
		}
	}
	// Burn: every position goes back to zero.
	for _, a := range e.Accounts() {
		if p := e.balance(a, position); p != 0 {
			e.add(a, position, -p)
		}
	}
	m.Status = engine.MarketStatusSettled
	return nil
}

func (e *Engine) restingCount(m *Market) int {
	n := 0
	for _, id := range e.placed {
		if o := e.orders[id]; o.Market == m.ID && o.resting() {
			n++
		}
	}
	return n
}

// availableAfterCancel is what an account could pay once resolution has cancelled its orders in
// this market and given the reservations back.
func (e *Engine) availableAfterCancel(m *Market, a engine.AccountID, cash engine.Asset) engine.Amount {
	free := e.available(a, cash)
	for _, o := range e.restingOf(m, a) {
		if o.Side != engine.SideBuy {
			continue
		}
		notional := mul(e.premium(m, o.Price), o.remaining(), m.QtyScale)
		free += notional + bps(notional, worst(m))
	}
	return free
}

// worst is the largest fee this market could charge one side, whichever role an order ends up in.
func worst(m *Market) int32 {
	w := m.MakerBps
	if m.TakerBps > w {
		w = m.TakerBps
	}
	if w < 0 {
		return 0
	}
	return w
}

// mul is price times quantity, scaled. It uses the engine's own helper on purpose: reimplementing
// 128 bit arithmetic here would test the arithmetic rather than the matching, and the arithmetic
// has its own tests.
func mul(p engine.Price, q engine.Qty, scale uint8) engine.Amount {
	v, err := engine.Notional(p, q, scale)
	if err != nil {
		panic("naive: " + err.Error())
	}
	return v
}

func bps(notional engine.Amount, rate int32) engine.Amount {
	v, err := engine.Fee(notional, rate)
	if err != nil {
		panic("naive: " + err.Error())
	}
	return v
}
