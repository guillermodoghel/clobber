// Package naive is a second implementation of the Clobber engine, written to be obviously correct
// rather than fast, and used only as a test oracle.
//
// The point is not to have a spare engine. It is that a property test can only check the
// properties its author thought to write down: if the author misunderstood something, the property
// is wrong in the same direction as the code and the test passes happily. A second implementation
// with a different shape does not share the first one's shortcuts, so a disagreement between them
// is a real signal.
//
// The rule that makes it worth having: where the real engine keeps incremental state, this one
// recomputes from scratch. The real engine maintains price levels with running sizes, a set of
// dirty prices, per account short obligations, per account net cash and per order hold slices.
// Every one of those is a place where an update can be missed. Here there are no levels (one list
// of orders, scanned), no dirty set (the book is rebuilt on demand), no maintained obligations
// (recomputed by walking the orders), and collateral is recalculated from the position rather than
// adjusted by a delta.
//
// It is deliberately slow. It never runs in production and it never needs to be fast.
package naive

import (
	"fmt"

	"github.com/clobberhq/clobber/engine"
)

// Engine is the whole reference implementation: markets, accounts, orders and balances.
type Engine struct {
	markets  map[engine.MarketID]*Market
	accounts map[engine.AccountID]bool
	orders   map[engine.OrderID]*Order
	// balances is account, then asset, to total. Holds are kept separately so that the two can
	// never be confused for one another.
	balances map[engine.AccountID]map[engine.Asset]engine.Amount
	holds    map[engine.AccountID]map[engine.Asset]engine.Amount
	// placed remembers the order in which orders arrived, which is the only thing that decides
	// time priority here. The real engine gets that from the position of an order in a FIFO
	// queue; getting it from an explicit counter is a different mechanism for the same rule.
	placed []engine.OrderID
	seq    uint64
}

// Market is a book's parameters. There is no book: the resting orders are found by filtering.
type Market struct {
	ID       engine.MarketID
	Kind     engine.MarketKind
	Status   engine.MarketStatus
	Currency engine.CurrencyCode
	Base     engine.CurrencyCode
	Tick     engine.Price
	Lot      engine.Qty
	QtyScale uint8
	Min, Max engine.Price
	MakerBps int32
	TakerBps int32
	// paid is what each account has put into this market, rebuilt from the fill log rather than
	// accumulated, which is what a void has to give back.
	fills []fill
}

type fill struct {
	account engine.AccountID
	// cash is positive when the account paid and negative when it received.
	cash engine.Amount
	fee  engine.Amount
}

// Order is one instruction. Everything about it is recomputed rather than cached.
type Order struct {
	ID      engine.OrderID
	Account engine.AccountID
	Market  engine.MarketID
	Side    engine.Side
	Type    engine.OrderType
	Price   engine.Price
	Qty     engine.Qty
	Filled  engine.Qty
	Killed  engine.Qty
	// Covered is how much of this order was backed by contracts the account already owned, decided
	// once when the order was placed and never revisited.
	//
	// That stickiness is a property of the real engine, not an accident: a reservation is taken
	// when an order arrives and is consumed as it fills, so an account that buys more contracts
	// later does not retroactively turn its resting short into a covered sell. An oracle that
	// recomputed the split on every question would be modelling a different product, and it
	// disagreed with the engine constantly until this field existed.
	Covered engine.Qty
	Status  engine.OrderStatus
	TIF     engine.TimeInForce
	STP     engine.SelfTradePrevention
	Seq     uint64
}

func (o *Order) remaining() engine.Qty { return o.Qty - o.Filled - o.Killed }

func (o *Order) resting() bool {
	return o.Status == engine.OrderStatusOpen || o.Status == engine.OrderStatusPartiallyFilled
}

// New returns an empty reference engine.
func New() *Engine {
	return &Engine{
		markets:  map[engine.MarketID]*Market{},
		accounts: map[engine.AccountID]bool{},
		orders:   map[engine.OrderID]*Order{},
		balances: map[engine.AccountID]map[engine.Asset]engine.Amount{},
		holds:    map[engine.AccountID]map[engine.Asset]engine.Amount{},
	}
}

// Apply mirrors engine.State.Apply. It returns an error whenever the real engine would reject,
// though the messages are its own: the comparison is about state, not about wording.
//
// This oracle is single tenant. Cross tenant isolation is checked by adversarial tests in the
// engine package, and giving the oracle a tenant dimension would only copy the real engine's
// structure, which is the one thing an oracle must not do.
func (e *Engine) Apply(cmd engine.Command) error {
	switch body := cmd.Body.(type) {
	case engine.CreateAccount:
		if e.accounts[body.Account] {
			return fmt.Errorf("account exists")
		}
		e.accounts[body.Account] = true
		return nil

	case engine.Credit:
		if !e.accounts[body.Account] {
			return fmt.Errorf("no such account")
		}
		if body.Amount == 0 {
			return fmt.Errorf("zero credit")
		}
		asset := engine.Cash(body.Currency)
		if body.Amount < 0 && e.available(body.Account, asset) < -body.Amount {
			return fmt.Errorf("insufficient balance")
		}
		e.add(body.Account, asset, body.Amount)
		return nil

	case engine.CreateMarket:
		if _, exists := e.markets[body.Market]; exists {
			return fmt.Errorf("market exists")
		}
		e.markets[body.Market] = &Market{
			ID: body.Market, Kind: body.MarketKd, Status: body.Status,
			Currency: body.SettlementCurrency, Base: body.BaseCurrency,
			Tick: body.TickSize, Lot: body.LotSize, QtyScale: body.QtyScale,
			Min: body.MinPrice, Max: body.MaxPrice,
			MakerBps: body.MakerFeeBps, TakerBps: body.TakerFeeBps,
		}
		return nil

	case engine.UpdateMarket:
		m, ok := e.markets[body.Market]
		if !ok {
			return fmt.Errorf("no such market")
		}
		if body.Status != nil {
			m.Status = *body.Status
		}
		if body.MakerFeeBps != nil {
			m.MakerBps = *body.MakerFeeBps
		}
		if body.TakerFeeBps != nil {
			m.TakerBps = *body.TakerFeeBps
		}
		return nil

	case engine.PlaceOrder:
		return e.place(body)

	case engine.CancelOrder:
		o, ok := e.orders[body.Order]
		if !ok || (body.Account != "" && o.Account != body.Account) {
			return fmt.Errorf("no such order")
		}
		if !o.resting() {
			return fmt.Errorf("not cancellable")
		}
		o.Killed += o.remaining()
		o.Status = engine.OrderStatusCancelled
		return nil

	case engine.ResolveMarket:
		return e.resolve(body)
	}
	return fmt.Errorf("unsupported command")
}
