package itch

// The reference book builder: the displayed book rebuilt by arithmetic alone.
//
// This is the independent half of the end of day comparison, so it shares nothing with the
// translator or the engine beyond the parsed message structs. No matching, no accounts, no holds:
// an add puts shares on a price level, an execute or cancel takes them off, a delete removes the
// order, a replace is a delete plus an add. If the engine's resting book at end of stream does
// not equal this one, either the engine mismanaged its book or one of the counted approximations
// touched the symbol, and the report separates those two cases.
//
// It applies the messages the translator excludes from the engine (nothing: P, Q and B do not
// touch the displayed book, which is exactly why they are excluded there too), so both sides of
// the comparison see the same stream.

type refOrder struct {
	locate uint16
	side   byte // 'B' or 'S'
	price  uint32
	shares int64
}

type refSym struct {
	symbol string
	bids   map[uint32]int64
	asks   map[uint32]int64
}

// RefBook is the displayed book of every symbol, keyed by stock locate code.
type RefBook struct {
	orders map[uint64]refOrder
	syms   map[uint16]*refSym
}

func NewRefBook() *RefBook {
	return &RefBook{
		orders: make(map[uint64]refOrder, 1<<20),
		syms:   make(map[uint16]*refSym),
	}
}

// RestingOrders is how many displayed orders remain at end of stream, per ITCH itself.
func (rb *RefBook) RestingOrders() int { return len(rb.orders) }

func (rb *RefBook) sym(m *Msg) *refSym {
	s, ok := rb.syms[m.Locate]
	if !ok {
		s = &refSym{
			symbol: m.StockString(),
			bids:   make(map[uint32]int64),
			asks:   make(map[uint32]int64),
		}
		rb.syms[m.Locate] = s
	}
	return s
}

func (s *refSym) level(side byte) map[uint32]int64 {
	if side == 'S' {
		return s.asks
	}
	return s.bids
}

// Apply advances the book by one message. Unknown references are ignored silently here: the
// translator already counts them, and counting twice would suggest two problems where there is
// one.
func (rb *RefBook) Apply(m *Msg) {
	switch m.Type {
	case 'R':
		rb.sym(m)
	case 'A', 'F':
		s := rb.sym(m)
		rb.orders[m.OrderRef] = refOrder{
			locate: m.Locate, side: m.Side, price: m.Price, shares: int64(m.Shares),
		}
		s.level(m.Side)[m.Price] += int64(m.Shares)
	case 'E', 'C', 'X':
		rb.reduce(m.OrderRef, int64(m.Shares))
	case 'D':
		if o, ok := rb.orders[m.OrderRef]; ok {
			rb.reduce(m.OrderRef, o.shares)
		}
	case 'U':
		o, ok := rb.orders[m.OrderRef]
		if !ok {
			return
		}
		rb.reduce(m.OrderRef, o.shares)
		rb.orders[m.NewOrderRef] = refOrder{
			locate: o.locate, side: o.side, price: m.Price, shares: int64(m.Shares),
		}
		if s := rb.syms[o.locate]; s != nil {
			s.level(o.side)[m.Price] += int64(m.Shares)
		}
	}
}

// reduce takes shares off an order and its price level, dropping both when nothing is left.
// Dropping the empty level matters: the comparison treats a level at zero and no level as
// different shapes, and the engine's book never keeps an empty level either.
func (rb *RefBook) reduce(ref uint64, by int64) {
	o, ok := rb.orders[ref]
	if !ok {
		return
	}
	if by > o.shares {
		by = o.shares
	}
	o.shares -= by
	if o.shares <= 0 {
		delete(rb.orders, ref)
	} else {
		rb.orders[ref] = o
	}
	s := rb.syms[o.locate]
	if s == nil {
		return
	}
	lvl := s.level(o.side)
	left := lvl[o.price] - by
	if left <= 0 {
		delete(lvl, o.price)
	} else {
		lvl[o.price] = left
	}
}
