package naive

import (
	"fmt"
	"sort"

	"github.com/clobberhq/clobber/engine"
)

// Matching, the slow and obvious way. There is no book: the resting orders are found by filtering
// every order the engine has ever seen, and the best one is found by sorting. That is O(n) per
// fill and would be absurd in production, which is exactly why it is safe here: there is no
// incremental state to get wrong.
//
// Nothing reserves or releases either. Holds are derived from whichever orders are resting right
// now (see Held in balances.go), so an order stops reserving the instant its status says it is
// done, and a reservation cannot be leaked because there is nothing to leak.

func (e *Engine) place(body engine.PlaceOrder) error {
	m, ok := e.markets[body.Market]
	if !ok {
		return fmt.Errorf("no such market")
	}
	if !e.accounts[body.Account] {
		return fmt.Errorf("no such account")
	}
	if m.Status != engine.MarketStatusOpen {
		return fmt.Errorf("market not open")
	}
	if _, exists := e.orders[body.Order]; exists {
		return fmt.Errorf("order exists")
	}
	if body.Qty <= 0 || int64(body.Qty)%int64(m.Lot) != 0 {
		return fmt.Errorf("bad lot")
	}

	price := body.Price
	tif := body.TIF
	if body.OrderTp == engine.OrderTypeMarket {
		if body.Price != 0 {
			return fmt.Errorf("market order with a price")
		}
		// A market order is the worst price the market allows, and never rests.
		price = m.Max
		if body.Side == engine.SideSell {
			price = m.Min
		}
		if tif != engine.TIFFOK {
			tif = engine.TIFIOC
		}
	} else {
		if int64(price)%int64(m.Tick) != 0 {
			return fmt.Errorf("bad tick")
		}
		if price < m.Min || price > m.Max {
			return fmt.Errorf("price out of bounds")
		}
		if tif == engine.TIFInvalid {
			tif = engine.TIFGTC
		}
	}
	stp := body.STP
	if stp == engine.STPInvalid {
		stp = engine.STPCancelMaker
	}

	o := &Order{
		ID: body.Order, Account: body.Account, Market: body.Market,
		Side: body.Side, Type: body.OrderTp, Price: price, Qty: body.Qty,
		Status: engine.OrderStatusOpen, TIF: tif, STP: stp,
	}

	// Fill or kill decides before it changes anything, by asking how much could trade.
	if tif == engine.TIFFOK && e.fillable(m, o) < o.Qty {
		o.Killed = o.Qty
		o.Status = engine.OrderStatusExpired
		e.record(o)
		return nil
	}
	if err := e.canAfford(m, o); err != nil {
		return err
	}

	e.record(o)
	if err := e.match(m, o); err != nil {
		// Self trade prevention in cancel_taker mode, before anything traded: the real engine
		// refuses the order outright, so the order never existed.
		e.unrecord(o)
		return err
	}
	if o.remaining() > 0 && (tif == engine.TIFIOC || tif == engine.TIFFOK) {
		o.Killed += o.remaining()
		o.Status = engine.OrderStatusExpired
	}
	return nil
}

// record puts an order in the engine and stamps its arrival, which is all that time priority is.
func (e *Engine) record(o *Order) {
	e.seq++
	o.Seq = e.seq
	e.orders[o.ID] = o
	e.placed = append(e.placed, o.ID)
}

// unrecord takes an order back out, for the two cases where an order turns out never to have
// happened: one that cannot fund itself, and one that self trade prevention refuses before
// anything traded.
func (e *Engine) unrecord(o *Order) {
	delete(e.orders, o.ID)
	for i, id := range e.placed {
		if id == o.ID {
			e.placed = append(e.placed[:i], e.placed[i+1:]...)
			break
		}
	}
	e.seq--
}

// opposing returns every order that could fill this one, best first, oldest first at equal price.
// It sorts on every call rather than keeping anything ordered.
func (e *Engine) opposing(m *Market, taker *Order) []*Order {
	var out []*Order
	for _, id := range e.placed {
		o := e.orders[id]
		if o.Market != m.ID || !o.resting() || o.Side == taker.Side || o.remaining() == 0 {
			continue
		}
		if taker.Side == engine.SideBuy && o.Price > taker.Price {
			continue
		}
		if taker.Side == engine.SideSell && o.Price < taker.Price {
			continue
		}
		out = append(out, o)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Price != out[j].Price {
			if taker.Side == engine.SideBuy {
				return out[i].Price < out[j].Price // cheapest ask first
			}
			return out[i].Price > out[j].Price // highest bid first
		}
		return out[i].Seq < out[j].Seq // oldest first
	})
	return out
}

// fillable is how much of an order could trade right now. Own resting interest never counts: under
// every prevention mode, meeting yourself does not produce a fill.
func (e *Engine) fillable(m *Market, taker *Order) engine.Qty {
	var total engine.Qty
	for _, maker := range e.opposing(m, taker) {
		if maker.Account == taker.Account {
			continue
		}
		total += maker.remaining()
	}
	return total
}

func (e *Engine) match(m *Market, taker *Order) error {
	for taker.remaining() > 0 {
		makers := e.opposing(m, taker)
		if len(makers) == 0 {
			return nil
		}
		maker := makers[0]

		if maker.Account == taker.Account {
			switch taker.STP {
			case engine.STPCancelTaker:
				if taker.Filled == 0 {
					// Nothing traded, so the order can be refused as if it never arrived.
					return fmt.Errorf("self trade blocked")
				}
				// Something already traded and cannot be unwound, so the rest is cancelled.
				taker.Killed += taker.remaining()
				taker.Status = engine.OrderStatusCancelled
				return nil
			case engine.STPDecrement:
				n := min(taker.remaining(), maker.remaining())
				taker.Killed += n
				maker.Killed += n
				if maker.remaining() == 0 {
					maker.Status = engine.OrderStatusCancelled
				}
				if taker.remaining() == 0 {
					taker.Status = engine.OrderStatusCancelled
					return nil
				}
				continue
			default: // cancel_maker
				maker.Killed += maker.remaining()
				maker.Status = engine.OrderStatusCancelled
				continue
			}
		}

		qty := min(taker.remaining(), maker.remaining())
		e.execute(m, taker, maker, qty, maker.Price)
	}
	return nil
}

// execute settles one fill. Every amount is computed from the position as it stands, never from a
// running total, and the collateral each side owes is recalculated in full and the difference
// moved. That is the same arithmetic the real engine does with deltas, arrived at differently.
func (e *Engine) execute(m *Market, taker, maker *Order, qty engine.Qty, price engine.Price) {
	buy, sell := taker, maker
	if taker.Side == engine.SideSell {
		buy, sell = maker, taker
	}
	cash := engine.Cash(m.Currency)
	position := e.positionAsset(m)
	notional := mul(e.premium(m, price), qty, m.QtyScale)

	beforeBuy := e.balance(buy.Account, position)
	beforeSell := e.balance(sell.Account, position)

	// Collateral each side should have posted, before and after. Recomputed in full rather than
	// adjusted, which is the difference that makes this worth comparing against.
	oldBuy := e.collateral(m, beforeBuy)
	oldSell := e.collateral(m, beforeSell)
	newBuy := e.collateral(m, beforeBuy+engine.Amount(qty))
	newSell := e.collateral(m, beforeSell-engine.Amount(qty))

	escrow := engine.EscrowAccount(m.ID)
	// Refunds first, so an account closing a short can pay with what comes back.
	if newBuy < oldBuy {
		e.move(escrow, buy.Account, cash, oldBuy-newBuy)
	}
	if newSell < oldSell {
		e.move(escrow, sell.Account, cash, oldSell-newSell)
	}
	e.move(buy.Account, sell.Account, cash, notional)
	e.move(sell.Account, buy.Account, position, engine.Amount(qty))
	if newBuy > oldBuy {
		e.move(buy.Account, escrow, cash, newBuy-oldBuy)
	}
	if newSell > oldSell {
		e.move(sell.Account, escrow, cash, newSell-oldSell)
	}

	takerFee := bps(notional, m.TakerBps)
	makerFee := bps(notional, m.MakerBps)
	e.chargeFee(taker.Account, cash, takerFee)
	e.chargeFee(maker.Account, cash, makerFee)

	taker.Filled += qty
	maker.Filled += qty
	for _, o := range []*Order{taker, maker} {
		if o.remaining() == 0 {
			o.Status = engine.OrderStatusFilled
		} else {
			o.Status = engine.OrderStatusPartiallyFilled
		}
	}

	// The fill log is what a void reads. Nothing is accumulated per account: the totals are
	// summed out of this list at the moment they are needed.
	buyFee, sellFee := takerFee, makerFee
	if taker.Side == engine.SideSell {
		buyFee, sellFee = makerFee, takerFee
	}
	if m.Kind != engine.MarketKindPair {
		m.fills = append(m.fills,
			fill{account: buy.Account, cash: notional + (newBuy - oldBuy), fee: buyFee},
			fill{account: sell.Account, cash: -notional + (newSell - oldSell), fee: sellFee},
		)
	}
}

// Depth aggregates the resting orders into price levels, best first. The real engine maintains
// this as it goes; here it is computed from the orders every time it is asked for, which is what
// makes it a check on the maintained version rather than a copy of it.
func (e *Engine) Depth(id engine.MarketID) (bids, asks []engine.Level) {
	sizes := map[engine.Side]map[engine.Price]engine.Qty{
		engine.SideBuy:  {},
		engine.SideSell: {},
	}
	for _, oid := range e.placed {
		o := e.orders[oid]
		if o.Market == id && o.resting() && o.remaining() > 0 {
			sizes[o.Side][o.Price] += o.remaining()
		}
	}
	collect := func(side engine.Side, descending bool) []engine.Level {
		out := make([]engine.Level, 0, len(sizes[side]))
		for p, s := range sizes[side] {
			out = append(out, engine.Level{Price: p, Size: s})
		}
		sort.Slice(out, func(i, j int) bool {
			if descending {
				return out[i].Price > out[j].Price
			}
			return out[i].Price < out[j].Price
		})
		return out
	}
	return collect(engine.SideBuy, true), collect(engine.SideSell, false)
}

// Order exposes an order for comparison.
func (e *Engine) Order(id engine.OrderID) (*Order, bool) {
	o, ok := e.orders[id]
	return o, ok
}
