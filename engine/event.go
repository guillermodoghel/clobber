package engine

// Events are what the engine emits when it processes a command. They are the input of the
// WebSocket feed, of the Postgres projections and of the webhooks, and they are part of
// deterministic state: the same journal must produce the same events, in the same order, with the
// same sequence numbers.
//
// Sequencing, from the contract: "Every event the engine emits for a market carries a
// monotonically increasing seq, with no gaps. Book deltas, trades and your own fills all share
// one sequence per market." Events that belong to no market (an account was created, a credit
// landed) cannot share that stream, so they carry a per tenant sequence instead. See
// docs/DECISIONS.md for why, and note that a balance change caused by trading in a market travels
// on that market's sequence, because a client reading one market must be able to order its own
// fills against its own balance changes.

// EventKind identifies an event body. Like CommandKind, these values are append only: a feed
// client and a projection both switch on them.
type EventKind uint16

const (
	EvInvalid EventKind = iota
	EvMarketCreated
	EvMarketUpdated
	EvMarketResolved
	EvMarketSettled
	EvAccountCreated
	EvBalanceChanged
	EvOrderAccepted
	EvOrderRejected
	EvOrderCancelled
	EvOrderExpired
	EvFill
	EvTrade
	EvBookDelta
	EvLimitsChanged
	EvAPIKeyCreated
	EvAPIKeyRevoked
	EvCurrencyConfigured
	EvWebhookCreated
	EvWebhookDeleted
	EvTenantMerged
	EvTenantEvicted

	// evKindMax is one past the last kind, mirrors cmdKindMax: never encoded, it exists so a test
	// can walk every kind and prove each one is named, wired and given a wire codec.
	evKindMax
)

func (k EventKind) String() string {
	switch k {
	case EvMarketCreated:
		return "market.created"
	case EvMarketUpdated:
		return "market.updated"
	case EvMarketResolved:
		return "market.resolved"
	case EvMarketSettled:
		return "market.settled"
	case EvAccountCreated:
		return "account.created"
	case EvBalanceChanged:
		return "account.balance_changed"
	case EvOrderAccepted:
		return "order.accepted"
	case EvOrderRejected:
		return "order.rejected"
	case EvOrderCancelled:
		return "order.cancelled"
	case EvOrderExpired:
		return "order.expired"
	case EvFill:
		return "order.fill"
	case EvTrade:
		return "trade"
	case EvBookDelta:
		return "book.delta"
	case EvLimitsChanged:
		return "limits.changed"
	case EvAPIKeyCreated:
		return "api_key.created"
	case EvAPIKeyRevoked:
		return "api_key.revoked"
	case EvCurrencyConfigured:
		return "currency.configured"
	case EvWebhookCreated:
		return "webhook.created"
	case EvWebhookDeleted:
		return "webhook.deleted"
	case EvTenantMerged:
		return "tenant.merged"
	case EvTenantEvicted:
		return "tenant.evicted"
	default:
		return "invalid"
	}
}

// Event is one emission: a header the engine fills in, plus a typed body.
type Event struct {
	// Seq is the contract's seq. It counts per market for market scoped events, and per tenant
	// for the rest. The engine assigns it at emission, so it is part of deterministic state.
	Seq uint64
	// Tenant scopes every event, always.
	Tenant TenantID
	// Market is empty for tenant scoped events (account created, credit).
	Market MarketID
	// Cause is the id of the command that produced this event. It is what lets a caller match
	// an ack to the events it caused, and what makes at-least-once webhook delivery
	// deduplicable.
	Cause CommandID
	// At is the IssuedAt of the causing command, carried through so consumers get a timestamp
	// without the engine ever reading a clock.
	At   int64
	Body EventBody
}

// Kind reports the kind of the body, or EvInvalid if there is none.
func (e Event) Kind() EventKind {
	if e.Body == nil {
		return EvInvalid
	}
	return e.Body.Kind()
}

// EventBody is the sealed set of event payloads.
type EventBody interface {
	Kind() EventKind
	sealedEvent()
}

// MarketCreated reports a new market. Metadata rides along for the projection; engine state does
// not keep it.
type MarketCreated struct {
	Market   MarketID
	Symbol   string
	MarketKd MarketKind
	Status   MarketStatus

	SettlementCurrency CurrencyCode
	TickSize           Price
	LotSize            Qty
	QtyScale           uint8
	MinPrice           Price
	MaxPrice           Price
	MakerFeeBps        int32
	TakerFeeBps        int32
	ClosesAt           int64
	Metadata           map[string]string
}

func (MarketCreated) Kind() EventKind { return EvMarketCreated }
func (MarketCreated) sealedEvent()    {}

// MarketUpdated reports a change to a market, including status transitions. The feed's markets
// channel is built from these.
type MarketUpdated struct {
	Market      MarketID
	Status      MarketStatus
	ClosesAt    int64
	MakerFeeBps int32
	TakerFeeBps int32
	Metadata    map[string]string
	HaltReason  string
}

func (MarketUpdated) Kind() EventKind { return EvMarketUpdated }
func (MarketUpdated) sealedEvent()    {}

// MarketResolved reports the declared outcome, before payouts are written.
type MarketResolved struct {
	Market      MarketID
	Outcome     Outcome
	EvidenceURL string
}

func (MarketResolved) Kind() EventKind { return EvMarketResolved }
func (MarketResolved) sealedEvent()    {}

// MarketSettled reports that every position paid out. Terminal for the market.
type MarketSettled struct {
	Market MarketID
	// PaidOut is the total moved out of escrow, in settlement currency minor units. Escrow is
	// exactly zero afterwards, which the invariant checker verifies.
	PaidOut Amount
	// Positions is how many accounts were paid.
	Positions int
}

func (MarketSettled) Kind() EventKind { return EvMarketSettled }
func (MarketSettled) sealedEvent()    {}

// AccountCreated reports a new account.
type AccountCreated struct {
	Account   AccountID
	Reference string
}

func (AccountCreated) Kind() EventKind { return EvAccountCreated }
func (AccountCreated) sealedEvent()    {}

// BalanceChangeReason says what moved a balance. It is what the account ledger endpoint renders,
// so it is customer visible vocabulary.
type BalanceChangeReason uint8

const (
	ReasonInvalid BalanceChangeReason = iota
	ReasonCredit
	ReasonHold
	ReasonRelease
	ReasonTrade
	ReasonFee
	ReasonSettlement
	ReasonVoidRefund
)

func (r BalanceChangeReason) String() string {
	switch r {
	case ReasonCredit:
		return "credit"
	case ReasonHold:
		return "hold"
	case ReasonRelease:
		return "release"
	case ReasonTrade:
		return "trade"
	case ReasonFee:
		return "fee"
	case ReasonSettlement:
		return "settlement"
	case ReasonVoidRefund:
		return "void_refund"
	default:
		return "invalid"
	}
}

// Wire is the published name of a cause: the balances channel and the account ledger endpoint
// both speak it, so it lives here with the vocabulary instead of being duplicated at each edge.
func (r BalanceChangeReason) Wire() string {
	switch r {
	case ReasonTrade:
		return "fill"
	case ReasonSettlement:
		return "payout"
	case ReasonVoidRefund:
		return "refund"
	default:
		return r.String()
	}
}

// BalanceChanged reports one account's balance after a change, with the deltas that produced it.
// Absolute values plus deltas, so a consumer can either track state or audit the movement without
// having to replay everything.
type BalanceChanged struct {
	Account AccountID
	Asset   Asset
	Reason  BalanceChangeReason

	TotalDelta Amount
	HeldDelta  Amount
	Total      Amount
	Held       Amount

	// Note carries the free text of a manual credit or debit, when there was one.
	Note string
}

func (BalanceChanged) Kind() EventKind { return EvBalanceChanged }
func (BalanceChanged) sealedEvent()    {}

// OrderAccepted reports an order that passed validation, after any fills it took on entry.
type OrderAccepted struct {
	Order         OrderID
	Account       AccountID
	ClientOrderID string
	Side          Side
	OrderTp       OrderType
	Price         Price
	Qty           Qty
	FilledQty     Qty
	Status        OrderStatus
	TIF           TimeInForce
}

func (OrderAccepted) Kind() EventKind { return EvOrderAccepted }
func (OrderAccepted) sealedEvent()    {}

// OrderRejected reports an order the engine refused, with the catalog code that explains it.
type OrderRejected struct {
	Order         OrderID
	Account       AccountID
	ClientOrderID string
	// Reason is a code from the errors package, never free text.
	Reason string
}

func (OrderRejected) Kind() EventKind { return EvOrderRejected }
func (OrderRejected) sealedEvent()    {}

// CancelReason distinguishes the ways an order can leave the book.
type CancelReason uint8

const (
	CancelInvalid CancelReason = iota
	// CancelByUser is an explicit cancel or cancel_all.
	CancelByUser
	// CancelBySelfTrade is self trade prevention cancelling the resting side.
	CancelBySelfTrade
	// CancelByResolution is the sweep that clears the book before settlement.
	CancelByResolution
	// CancelByTimeInForce is an ioc or fok remainder that could not rest.
	CancelByTimeInForce
)

func (r CancelReason) String() string {
	switch r {
	case CancelByUser:
		return "user"
	case CancelBySelfTrade:
		return "self_trade_prevention"
	case CancelByResolution:
		return "resolution"
	case CancelByTimeInForce:
		return "time_in_force"
	default:
		return "invalid"
	}
}

// OrderCancelled reports an order leaving the book, with the quantity that never filled.
type OrderCancelled struct {
	Order         OrderID
	Account       AccountID
	ClientOrderID string
	RemainingQty  Qty
	Reason        CancelReason
}

func (OrderCancelled) Kind() EventKind { return EvOrderCancelled }
func (OrderCancelled) sealedEvent()    {}

// OrderExpired reports an order that ran out of time: expires_at passed, or a day order's market
// closed. Always caused by a Tick command, never by a timer.
type OrderExpired struct {
	Order         OrderID
	Account       AccountID
	ClientOrderID string
	RemainingQty  Qty
}

func (OrderExpired) Kind() EventKind { return EvOrderExpired }
func (OrderExpired) sealedEvent()    {}

// Fill is one side's private view of an execution. Every trade produces exactly two.
type Fill struct {
	Fill      string // fill id
	Trade     string // the trade both fills belong to
	Order     OrderID
	Account   AccountID
	Side      Side
	Price     Price
	Qty       Qty
	Liquidity Liquidity
	Fee       Amount
	// RemainingQty is what is left of the order after this fill.
	RemainingQty Qty
}

func (Fill) Kind() EventKind { return EvFill }
func (Fill) sealedEvent()    {}

// Trade is the public view of an execution: the tape. No account information, ever.
type Trade struct {
	Trade     string
	Price     Price
	Qty       Qty
	TakerSide Side
}

func (Trade) Kind() EventKind { return EvTrade }
func (Trade) sealedEvent()    {}

// BookDelta reports new absolute sizes at price levels. Absolute, not differences: a level with
// size zero has been removed. The contract is explicit about this, and it is what lets a client
// treat every delta as an assignment and never drift.
type BookDelta struct {
	Bids []Level
	Asks []Level
}

func (BookDelta) Kind() EventKind { return EvBookDelta }
func (BookDelta) sealedEvent()    {}

// Level is a price and the total quantity resting there. Size zero means the level is gone.
type Level struct {
	Price Price
	Size  Qty
}

// LimitsChanged records a change to a tenant's admission caps. It is a tenant scoped event, not a
// market one: the caps apply to the environment as a whole.
//
// It is emitted so the change has a position in the event stream, which is what lets the dashboard
// show when a plan changed and lets a projection answer "what were the limits when this order was
// refused". Not in the published contract yet, see docs/GAPS.md.
type LimitsChanged struct {
	Limits Limits
}

func (LimitsChanged) Kind() EventKind { return EvLimitsChanged }
func (LimitsChanged) sealedEvent()    {}

// APIKeyCreated reports a new credential. Tenant scoped, like AccountCreated: keys belong to no
// market. The hash is deliberately absent: events feed the gateway's key view, projections and
// webhooks, and only the engine state needs the hash to compare against.
type APIKeyCreated struct {
	Key  KeyID
	Role KeyRole
	Live bool
}

func (APIKeyCreated) Kind() EventKind { return EvAPIKeyCreated }
func (APIKeyCreated) sealedEvent()    {}

// APIKeyRevoked reports a credential retired. The gateway's key view must drop it on sight.
type APIKeyRevoked struct {
	Key KeyID
}

func (APIKeyRevoked) Kind() EventKind { return EvAPIKeyRevoked }
func (APIKeyRevoked) sealedEvent()    {}

// CurrencyConfigured reports a currency defined in this environment. Tenant scoped, like
// AccountCreated: a currency belongs to no market. The configured-at timestamp is the event
// header's At, the IssuedAt of the causing command.
type CurrencyConfigured struct {
	Code  CurrencyCode
	Scale uint8
	Name  string
}

func (CurrencyConfigured) Kind() EventKind { return EvCurrencyConfigured }
func (CurrencyConfigured) sealedEvent()    {}

// WebhookCreated reports a delivery endpoint registered. Tenant scoped; the projection's
// dispatcher reads registrations from replayed state, not from this event, so it carries the
// registration only for audit surfaces.
type WebhookCreated struct {
	Webhook     WebhookID
	URL         string
	Events      []string
	Description string
}

func (WebhookCreated) Kind() EventKind { return EvWebhookCreated }
func (WebhookCreated) sealedEvent()    {}

// WebhookDeleted reports a registration removed.
type WebhookDeleted struct {
	Webhook WebhookID
}

func (WebhookDeleted) Kind() EventKind { return EvWebhookDeleted }
func (WebhookDeleted) sealedEvent()    {}

// TenantMerged reports a migrated tenant arriving on this cell. Tenant scoped, operator
// visible, never on a customer channel.
type TenantMerged struct {
	Tenant TenantID
}

func (TenantMerged) Kind() EventKind { return EvTenantMerged }
func (TenantMerged) sealedEvent()    {}

// TenantEvicted reports a migrated-away tenant leaving the source cell.
type TenantEvicted struct {
	Tenant TenantID
}

func (TenantEvicted) Kind() EventKind { return EvTenantEvicted }
func (TenantEvicted) sealedEvent()    {}
