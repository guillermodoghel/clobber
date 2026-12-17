package engine

// The enums of the domain. Their string forms are the contract's own wire values, so these
// String methods are not a debugging convenience: they are the API. Changing one is a breaking
// change to customers.

// Side is the direction of an order.
type Side uint8

const (
	SideInvalid Side = iota
	SideBuy
	SideSell
)

func (s Side) String() string {
	switch s {
	case SideBuy:
		return "buy"
	case SideSell:
		return "sell"
	default:
		return "invalid"
	}
}

// Opposite returns the other side. Handy in matching; the invalid side has no opposite.
func (s Side) Opposite() Side {
	switch s {
	case SideBuy:
		return SideSell
	case SideSell:
		return SideBuy
	default:
		return SideInvalid
	}
}

// OrderType is limit or market. A market order is implicitly immediate or cancel.
type OrderType uint8

const (
	OrderTypeInvalid OrderType = iota
	OrderTypeLimit
	OrderTypeMarket
)

func (t OrderType) String() string {
	switch t {
	case OrderTypeLimit:
		return "limit"
	case OrderTypeMarket:
		return "market"
	default:
		return "invalid"
	}
}

// TimeInForce is how long an order lives.
type TimeInForce uint8

const (
	TIFInvalid TimeInForce = iota
	// TIFGTC rests until filled or cancelled. The default.
	TIFGTC
	// TIFIOC fills what it can immediately and cancels the rest.
	TIFIOC
	// TIFFOK fills entirely and immediately or not at all.
	TIFFOK
	// TIFDay rests until filled, cancelled, or the market closes.
	TIFDay
)

func (t TimeInForce) String() string {
	switch t {
	case TIFGTC:
		return "gtc"
	case TIFIOC:
		return "ioc"
	case TIFFOK:
		return "fok"
	case TIFDay:
		return "day"
	default:
		return "invalid"
	}
}

// SelfTradePrevention decides what happens when an account would cross its own resting order.
type SelfTradePrevention uint8

const (
	STPInvalid SelfTradePrevention = iota
	// STPCancelMaker cancels the resting order and lets the incoming one continue. The
	// contract's default.
	STPCancelMaker
	// STPCancelTaker rejects the incoming order with self_trade_blocked.
	STPCancelTaker
	// STPDecrement reduces both orders by the overlapping quantity.
	STPDecrement
)

func (s SelfTradePrevention) String() string {
	switch s {
	case STPCancelMaker:
		return "cancel_maker"
	case STPCancelTaker:
		return "cancel_taker"
	case STPDecrement:
		return "decrement"
	default:
		return "invalid"
	}
}

// MarketKind is what a market settles to.
type MarketKind uint8

const (
	MarketKindInvalid MarketKind = iota
	// MarketKindBinary trades contracts between 0.00 and 1.00 that settle at one or zero.
	MarketKindBinary
	// MarketKindScalar settles to a number inside [min_price, max_price].
	MarketKindScalar
	// MarketKindPair is plain spot: it trades one asset against another and never resolves.
	MarketKindPair
)

func (k MarketKind) String() string {
	switch k {
	case MarketKindBinary:
		return "binary"
	case MarketKindScalar:
		return "scalar"
	case MarketKindPair:
		return "pair"
	default:
		return "invalid"
	}
}

// MarketStatus is the market lifecycle from the contract's table.
type MarketStatus uint8

const (
	MarketStatusInvalid MarketStatus = iota
	// MarketStatusDraft is created but not open. Configuration is still editable, no orders.
	MarketStatusDraft
	// MarketStatusOpen is trading normally.
	MarketStatusOpen
	// MarketStatusHalted is paused, book preserved, cancels only.
	MarketStatusHalted
	// MarketStatusClosed has stopped trading and awaits an outcome.
	MarketStatusClosed
	// MarketStatusResolved has an outcome declared and settlement running.
	MarketStatusResolved
	// MarketStatusSettled has paid out every position. Terminal.
	MarketStatusSettled
)

func (s MarketStatus) String() string {
	switch s {
	case MarketStatusDraft:
		return "draft"
	case MarketStatusOpen:
		return "open"
	case MarketStatusHalted:
		return "halted"
	case MarketStatusClosed:
		return "closed"
	case MarketStatusResolved:
		return "resolved"
	case MarketStatusSettled:
		return "settled"
	default:
		return "invalid"
	}
}

// AcceptsOrders reports whether new orders may enter in this state. Cancels are accepted in more
// states than entries are, so this is deliberately not "is the market alive".
func (s MarketStatus) AcceptsOrders() bool { return s == MarketStatusOpen }

// OrderStatus is the order lifecycle from the contract's table.
type OrderStatus uint8

const (
	OrderStatusInvalid OrderStatus = iota
	// OrderStatusOpen is resting on the book, unfilled.
	OrderStatusOpen
	// OrderStatusPartiallyFilled has executed some quantity, the remainder rests.
	OrderStatusPartiallyFilled
	// OrderStatusFilled is fully executed. Terminal.
	OrderStatusFilled
	// OrderStatusCancelled was cancelled by the user, by expiry, or by self trade prevention.
	// Terminal.
	OrderStatusCancelled
	// OrderStatusRejected failed validation or a risk check. Terminal.
	OrderStatusRejected
	// OrderStatusExpired ran out of time (ioc, fok, day). Terminal.
	OrderStatusExpired
)

func (s OrderStatus) String() string {
	switch s {
	case OrderStatusOpen:
		return "open"
	case OrderStatusPartiallyFilled:
		return "partially_filled"
	case OrderStatusFilled:
		return "filled"
	case OrderStatusCancelled:
		return "cancelled"
	case OrderStatusRejected:
		return "rejected"
	case OrderStatusExpired:
		return "expired"
	default:
		return "invalid"
	}
}

// Terminal reports whether the order can never change again. Terminal states are immutable: that
// is one of the properties the M0 gate tests.
func (s OrderStatus) Terminal() bool {
	switch s {
	case OrderStatusFilled, OrderStatusCancelled, OrderStatusRejected, OrderStatusExpired:
		return true
	default:
		return false
	}
}

// Liquidity says which side of a fill an account was on. It decides which fee applies.
type Liquidity uint8

const (
	LiquidityInvalid Liquidity = iota
	LiquidityMaker
	LiquidityTaker
)

func (l Liquidity) String() string {
	switch l {
	case LiquidityMaker:
		return "maker"
	case LiquidityTaker:
		return "taker"
	default:
		return "invalid"
	}
}

// OutcomeKind is how a market resolved.
type OutcomeKind uint8

const (
	OutcomeInvalid OutcomeKind = iota
	// OutcomeYes pays 1.00 per long contract.
	OutcomeYes
	// OutcomeNo pays 0.00 per long contract.
	OutcomeNo
	// OutcomeVoid refunds what each account paid and reverses the fees it was charged.
	OutcomeVoid
	// OutcomeScalar pays a value inside [min_price, max_price].
	OutcomeScalar
)

func (o OutcomeKind) String() string {
	switch o {
	case OutcomeYes:
		return "yes"
	case OutcomeNo:
		return "no"
	case OutcomeVoid:
		return "void"
	case OutcomeScalar:
		return "scalar"
	default:
		return "invalid"
	}
}

// Outcome is the resolution of a market: a kind, plus a value when the kind is scalar.
type Outcome struct {
	Kind OutcomeKind
	// Value is the settlement price for scalar markets, in the same units as Price. Ignored
	// for the other kinds.
	Value Price
}
