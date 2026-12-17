package engine

import "fmt"

// Order is one instruction from one account, and the accounting that goes with it while it lives.
//
// The engine keeps orders after they reach a terminal state so that a lookup by id, or by client
// order id, still answers. Terminal orders are immutable: that is one of the properties the M0
// gate tests, and every mutator here goes through methods that refuse to touch a terminal order.
type Order struct {
	ID            OrderID
	Account       AccountID
	Market        MarketID
	ClientOrderID string

	Side      Side
	Type      OrderType
	Price     Price
	Qty       Qty
	TIF       TimeInForce
	STP       SelfTradePrevention
	CreatedAt int64
	// ExpiresAt is unix nanoseconds, or zero for no expiry. Only a gtc order may carry one, and
	// it is enforced by Tick commands, never by a timer: time enters the engine as input.
	ExpiresAt int64

	// Filled is how much has traded. Cancelled is quantity taken off the order without
	// trading, which today only self trade prevention in decrement mode produces. Remaining is
	// Qty minus both.
	Filled    Qty
	Cancelled Qty
	Status    OrderStatus

	// HeldCash and HeldPosition are what this order still has on hold, in settlement currency
	// minor units and in position units. They are tracked per order because a cancel has to
	// release exactly what this order reserved, no more and no less: releasing by recomputation
	// would drift the moment fees or prices changed underneath.
	HeldCash     Amount
	HeldPosition Amount

	// ShortQty is how much of this order still has to be delivered from a short rather than
	// from contracts the account owns. It is what the market's short obligation counter is
	// built from, and it has to come back off that counter when the order fills or cancels.
	ShortQty Qty

	// FeesPaid and NotionalFilled accumulate across fills. NotionalFilled divided by Filled is
	// the avg_fill_price the contract reports.
	FeesPaid       Amount
	NotionalFilled Amount
}

// Remaining is the quantity still working.
func (o *Order) Remaining() Qty { return o.Qty - o.Filled - o.Cancelled }

// IsResting reports whether the order is on the book and can still trade.
func (o *Order) IsResting() bool {
	return o.Status == OrderStatusOpen || o.Status == OrderStatusPartiallyFilled
}

// setStatus is the only place Order.Status is ever written. It refuses to change an order that is
// already terminal, and reports whether the write happened.
//
// Routing every write through one guard is what makes "terminal order states are immutable" a
// property of the type rather than of the paths that happen to reach it today. It used to rest on
// a reachability argument: only book residents are ever filled, and a resident satisfies IsResting,
// so fill could write the status directly. That argument was true and is worth nothing, because it
// has to be re-derived by hand every time a caller is added.
func (o *Order) setStatus(status OrderStatus) bool {
	if o.Status.Terminal() {
		return false
	}
	o.Status = status
	return true
}

// terminate moves an order to a terminal state. State.retire is its only caller, so that the
// status change and the eviction queue stay in one place.
func (o *Order) terminate(status OrderStatus) bool { return o.setStatus(status) }

// fill records a trade against the order and returns the notional that changed hands.
//
// A terminal order cannot fill. Nothing can reach this with one, since a terminal order has left
// the book, but the check is what makes that a guarantee rather than an argument. It comes first,
// so a caller that got it wrong is refused before any counter moves.
func (o *Order) fill(qty Qty, price Price, qtyScale uint8) (Amount, error) {
	if o.Status.Terminal() {
		return 0, fmt.Errorf("%w: order %s is %s and cannot fill", ErrInvalidOperation, o.ID, o.Status)
	}
	notional, err := Notional(price, qty, qtyScale)
	if err != nil {
		return 0, err
	}
	o.Filled += qty
	o.NotionalFilled += notional
	status := OrderStatusPartiallyFilled
	if o.Remaining() == 0 {
		status = OrderStatusFilled
	}
	o.setStatus(status)
	return notional, nil
}

// AvgFillPrice is the volume weighted average price of everything this order traded: the notional
// it moved divided by the quantity it moved, per whole contract. The result carries extraDecimals
// beyond the settlement currency's own scale, because the average of several prices on the tick
// grid is usually not itself on the grid. No fills gives zero.
//
// The contract renders this as avg_fill_price. Rounding is half away from zero, the same rule
// fees use, so there is one rounding convention in the system and not two.
func (o *Order) AvgFillPrice(qtyScale, extraDecimals uint8) (Amount, error) {
	if o.Filled == 0 {
		return 0, nil
	}
	return MulDivRound(o.NotionalFilled, Amount(pow10(qtyScale+extraDecimals)), uint64(o.Filled))
}
