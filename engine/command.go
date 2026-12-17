package engine

// Commands are the only way state changes. Everything the engine will ever do arrives as one of
// these, from a totally ordered log, and replaying the same commands in the same order rebuilds
// the same state byte for byte.
//
// Two consequences shape every type in this file:
//
//   - Nothing here may be a pointer to mutable shared data or a map with an undefined iteration
//     order that affects results. What the engine reads must be exactly what the journal stored.
//   - The current time is a field on the command (IssuedAt), stamped by the gateway before
//     journaling. The engine never reads a clock, which is why CmdTick exists: anything that
//     happens "when a time is reached" (expires_at, closes_at, day orders) happens because a
//     Tick command carrying that time was journaled, not because a timer fired.
//
// The full vocabulary is defined now even though this slice only handles account creation and
// credits. The journal serialises these types, so adding a field later is cheap and changing the
// shape of the log is not.

// CommandKind identifies a command body. It is part of the journal format: values are append only
// and never reused, and a kind is never renumbered.
type CommandKind uint16

const (
	CmdInvalid CommandKind = iota
	CmdCreateMarket
	CmdUpdateMarket
	CmdCreateAccount
	CmdCredit
	CmdPlaceOrder
	CmdCancelOrder
	CmdCancelAll
	CmdResolveMarket
	CmdTick
	CmdSetLimits
	CmdCreateAPIKey
	CmdRevokeAPIKey
	CmdConfigureCurrency
	CmdCreateWebhook
	CmdDeleteWebhook
	CmdMergeTenant
	CmdEvictTenant

	// cmdKindMax is one past the last kind. It is not a command and is never encoded: it exists so
	// a test can walk every kind and prove each one is registered, wired and named. Adding a kind
	// above this line and forgetting the rest of the wiring is exactly the mistake it catches.
	cmdKindMax
)

func (k CommandKind) String() string {
	switch k {
	case CmdCreateMarket:
		return "create_market"
	case CmdUpdateMarket:
		return "update_market"
	case CmdCreateAccount:
		return "create_account"
	case CmdCredit:
		return "credit"
	case CmdPlaceOrder:
		return "place_order"
	case CmdCancelOrder:
		return "cancel_order"
	case CmdCancelAll:
		return "cancel_all"
	case CmdResolveMarket:
		return "resolve_market"
	case CmdTick:
		return "tick"
	case CmdSetLimits:
		return "set_limits"
	case CmdCreateAPIKey:
		return "create_api_key"
	case CmdRevokeAPIKey:
		return "revoke_api_key"
	case CmdConfigureCurrency:
		return "configure_currency"
	case CmdCreateWebhook:
		return "create_webhook"
	case CmdDeleteWebhook:
		return "delete_webhook"
	case CmdMergeTenant:
		return "merge_tenant"
	case CmdEvictTenant:
		return "evict_tenant"
	default:
		return "invalid"
	}
}

// CommandID correlates a command with the ack the caller is waiting on, and with the events the
// command produced. The gateway generates it; the engine only carries it.
type CommandID string

// Command is the journal record: a header the gateway fills in, plus a typed body.
type Command struct {
	// Seq is the position in the journal, assigned by the journal writer. It is global to the
	// cell and strictly increasing, and it is what replay follows.
	Seq uint64
	// Tenant owns everything this command can touch. The engine resolves every id inside the
	// tenant, so a command can never reach across tenants even if an id from another one is
	// somehow supplied.
	Tenant TenantID
	// IssuedAt is unix nanoseconds, read from the clock by the gateway before journaling. It
	// is the only notion of "now" the engine has.
	IssuedAt int64
	// ID correlates the ack and the resulting events.
	ID CommandID
	// IdemKey is the caller's Idempotency-Key, or empty when the request carried none. It rides
	// the journaled command so the engine can arbitrate duplicates deterministically: two racing
	// requests with the same key both journal, and whichever applies second is answered from the
	// record the first one left in tenant state. See docs/DECISIONS.md, M1 slice 3.
	IdemKey string
	// RequestHash fingerprints the request the key arrived on (method, path, account header,
	// body), computed by the gateway. A repeat of the same key with a different hash is the
	// contract's idempotency_key_reused. Meaningless when IdemKey is empty.
	RequestHash [32]byte
	// Body is the typed payload.
	Body CommandBody
}

// Kind reports the kind of the body, or CmdInvalid if there is none.
func (c Command) Kind() CommandKind {
	if c.Body == nil {
		return CmdInvalid
	}
	return c.Body.Kind()
}

// CommandBody is the sealed set of command payloads. The unexported method means only this
// package can add a member, so the journal format cannot grow a case behind the engine's back.
type CommandBody interface {
	Kind() CommandKind
	sealedCommand()
}

// CreateMarket opens a book. Ids and validated parameters arrive already converted from the
// decimal strings the API speaks.
type CreateMarket struct {
	Market   MarketID
	Symbol   string
	MarketKd MarketKind
	// Status is draft or open. The contract defaults it to open.
	Status MarketStatus

	SettlementCurrency CurrencyCode
	// BaseCurrency is what a pair market trades against the settlement currency. Required for
	// kind pair, forbidden otherwise. The published contract has no such field even though pair
	// markets need one, see docs/GAPS.md.
	BaseCurrency CurrencyCode
	// TickSize is in minor units of the settlement currency, LotSize in scaled quantity units,
	// and QtyScale is the number of decimals the lot size implies. The gateway must have
	// checked GridIsExact before journaling this.
	TickSize Price
	LotSize  Qty
	QtyScale uint8
	MinPrice Price
	MaxPrice Price

	MakerFeeBps int32
	TakerFeeBps int32
	// ClosesAt is unix nanoseconds, or zero for no automatic close.
	ClosesAt int64

	// Metadata is the customer's opaque key/value bag. The engine carries it to the created
	// event and forgets it: it never affects matching, and keeping it out of engine state
	// keeps that state small enough to be snapshotted often. The projection stores it.
	//
	// A map is the one place in this file where iteration order could leak into output, so the
	// journal and event codecs must serialise these keys sorted. The determinism test compares
	// event stream hashes and would catch a codec that forgets.
	Metadata map[string]string
}

func (CreateMarket) Kind() CommandKind { return CmdCreateMarket }
func (CreateMarket) sealedCommand()    {}

// UpdateMarket changes the mutable fields of an open market. A nil pointer means "leave this
// alone", which keeps a partial update from silently resetting a field.
type UpdateMarket struct {
	Market      MarketID
	Status      *MarketStatus
	ClosesAt    *int64
	MakerFeeBps *int32
	TakerFeeBps *int32
	Metadata    map[string]string
	// HaltReason explains an automatic halt (the circuit breaker of M5.3). Empty for operator
	// halts.
	HaltReason string

	// The draft-only configuration edits: the contract's lifecycle table says a draft market's
	// configuration is still editable, and these are the fields that stop being mutable the
	// moment the market opens. All pointers: nil leaves the field alone. QtyScale travels with
	// LotSize because the two are one decision at the decimal edge.
	Symbol             *string
	MarketKd           *MarketKind
	SettlementCurrency *CurrencyCode
	BaseCurrency       *CurrencyCode
	TickSize           *Price
	LotSize            *Qty
	QtyScale           *uint8
	MinPrice           *Price
	MaxPrice           *Price
}

func (UpdateMarket) Kind() CommandKind { return CmdUpdateMarket }
func (UpdateMarket) sealedCommand()    {}

// CreateAccount registers an end user's account inside the tenant.
type CreateAccount struct {
	Account AccountID
	// Reference is the customer's own user identifier, unique per tenant.
	Reference string
}

func (CreateAccount) Kind() CommandKind { return CmdCreateAccount }
func (CreateAccount) sealedCommand()    {}

// Credit moves value into an account (positive) or out of it (negative), against the external
// counterparty account. It is the seam between Clobber's ledger and the customer's funding rails:
// the contract is explicit that a credit only asserts that value exists elsewhere.
type Credit struct {
	Account  AccountID
	Currency CurrencyCode
	Amount   Amount
	// Reason is free text kept with the ledger entry, for the manual credit and debit flow the
	// dashboard needs. Not in the published contract yet, see docs/GAPS.md.
	Reason string
}

func (Credit) Kind() CommandKind { return CmdCredit }
func (Credit) sealedCommand()    {}

// PlaceOrder submits an order. Everything the contract lets a caller set is here; the engine
// applies them in the order the contract documents.
type PlaceOrder struct {
	Order   OrderID
	Account AccountID
	Market  MarketID

	Side       Side
	OrderTp    OrderType
	Price      Price // zero for market orders
	Qty        Qty
	TIF        TimeInForce
	PostOnly   bool
	ReduceOnly bool
	STP        SelfTradePrevention

	ClientOrderID string
	// ExpiresAt is unix nanoseconds, or zero. Enforced by Tick commands, never by a timer.
	ExpiresAt int64
	// MaxSlippageBps caps how far a market order may sweep from the top of book. Zero means no
	// cap.
	MaxSlippageBps int32
}

func (PlaceOrder) Kind() CommandKind { return CmdPlaceOrder }
func (PlaceOrder) sealedCommand()    {}

// CancelOrder cancels one resting order. Cancelling an already terminal order is not an error at
// the API boundary (the contract makes it idempotent), but the engine still reports
// order_not_cancellable and lets the gateway decide.
type CancelOrder struct {
	Order   OrderID
	Account AccountID
}

func (CancelOrder) Kind() CommandKind { return CmdCancelOrder }
func (CancelOrder) sealedCommand()    {}

// CancelAll is the kill switch: every resting order of an account, optionally scoped to one
// market.
type CancelAll struct {
	Account AccountID
	// Market is empty to cancel across every market.
	Market MarketID
}

func (CancelAll) Kind() CommandKind { return CmdCancelAll }
func (CancelAll) sealedCommand()    {}

// ResolveMarket declares an outcome and settles every position in one atomic step.
type ResolveMarket struct {
	Market  MarketID
	Outcome Outcome
	// CancelResting cancels resting orders and releases their holds before settling. The
	// contract defaults it to true.
	CancelResting bool
	// EvidenceURL is carried to the event for the audit trail and the projection. The engine
	// does not interpret it.
	EvidenceURL string
}

func (ResolveMarket) Kind() CommandKind { return CmdResolveMarket }
func (ResolveMarket) sealedCommand()    {}

// Tick is how time enters the engine. The gateway emits one periodically; the engine processes
// everything whose deadline has passed as of Command.IssuedAt: expired orders, day orders in a
// market that closed, markets reaching closes_at.
//
// Without this, the engine would have to read a clock, and two replays of the same journal could
// produce different states. With it, time is just another journaled input.
type Tick struct{}

func (Tick) Kind() CommandKind { return CmdTick }
func (Tick) sealedCommand()    {}

// KeyRole is what an API key may do: the machine credential roles from the contract, distinct
// from the dashboard's user roles. The zero value is deliberately the least privileged role
// rather than an invalid marker: a forgotten field must yield the weakest key, never the
// strongest.
type KeyRole uint8

const (
	KeyRoleReadOnly KeyRole = 0
	KeyRoleTrading  KeyRole = 1
	KeyRoleAdmin    KeyRole = 2
)

func (r KeyRole) String() string {
	switch r {
	case KeyRoleReadOnly:
		return "read_only"
	case KeyRoleTrading:
		return "trading"
	case KeyRoleAdmin:
		return "admin"
	default:
		return "invalid"
	}
}

// CreateAPIKey registers a credential in tenant state, per docs/DECISIONS.md M1 slice 1: keys
// are journaled engine state, so replay, snapshots and migration carry a tenant's credentials
// with zero extra machinery.
type CreateAPIKey struct {
	Key KeyID
	// Hash is the salted hash of the secret, computed by the gateway before journaling. The
	// plaintext exists only in the one response that showed it: the journal must be unable to
	// leak a credential.
	Hash [32]byte
	Role KeyRole
	// Live distinguishes a ck_live_ key from a ck_test_ one.
	Live bool
}

func (CreateAPIKey) Kind() CommandKind { return CmdCreateAPIKey }
func (CreateAPIKey) sealedCommand()    {}

// RevokeAPIKey retires a key. The record stays in tenant state, marked revoked, so the id can
// never be minted twice and an audit can still see what the key was.
type RevokeAPIKey struct {
	Key KeyID
}

func (RevokeAPIKey) Kind() CommandKind { return CmdRevokeAPIKey }
func (RevokeAPIKey) sealedCommand()    {}

// ConfigureCurrency defines a currency in tenant state: a code and the scale every decimal
// conversion for that code uses from then on. Currencies are journaled engine state, because scale
// drives every integer conversion and replay, snapshots and migration must reproduce them; the
// engine does NOT enforce currency existence on markets or credits, that check lives at the
// gateway edge, pre journal. See docs/DECISIONS.md 2026-08-06.
//
// Scale is immutable forever and there is no delete: a currency with ledger history is part of the
// audit trail, so a wrong scale means a new code.
type ConfigureCurrency struct {
	Code CurrencyCode
	// Scale is the number of decimal places: minor units per whole unit are 10^Scale. 0 to 8.
	Scale uint8
	// Name is a display name for the customer's own surfaces. Optional.
	Name string
}

func (ConfigureCurrency) Kind() CommandKind { return CmdConfigureCurrency }
func (ConfigureCurrency) sealedCommand()    {}

// CreateWebhook registers a delivery endpoint in tenant state. The signing secret is not here
// and never will be: it derives at the edge from a region root and this registration's
// identity, so the journal cannot leak it. See engine/webhooks.go.
type CreateWebhook struct {
	Webhook     WebhookID
	URL         string
	Events      []string
	Description string
}

func (CreateWebhook) Kind() CommandKind { return CmdCreateWebhook }
func (CreateWebhook) sealedCommand()    {}

// DeleteWebhook stops deliveries: the registration leaves state, so nothing enqueues for it
// again, and the dispatcher rechecks liveness before every send.
type DeleteWebhook struct {
	Webhook WebhookID
}

func (DeleteWebhook) Kind() CommandKind { return CmdDeleteWebhook }
func (DeleteWebhook) sealedCommand()    {}

// MergeTenant splices a migrated tenant into this cell. The tenant snapshot rides the command,
// so the journal holds everything the tenant was at the moment it arrived and a replay
// reproduces the merge at the same sequence. Issued by the migration runbook through the admin
// surface, never by tenants.
type MergeTenant struct {
	// Snapshot is a one-tenant snapshot in the ordinary container (State.SnapshotTenant).
	Snapshot []byte
	// Prepared is Snapshot already restored, by the caller, off the engine goroutine. It is
	// in-process only: the journal codec writes Snapshot and nothing else, so a replayed or
	// restored cell decodes the bytes itself and lands in the identical state, decoding
	// being deterministic. The engine uses it when set and decodes Snapshot otherwise; the
	// point is that a 38 MB tenant's decode (hundreds of milliseconds) happens on the admin
	// handler's goroutine, not on the one every other tenant of the cell is waiting for.
	// The migration's hash step is what proves the two paths agree, on every merge.
	Prepared *State
}

func (MergeTenant) Kind() CommandKind { return CmdMergeTenant }
func (MergeTenant) sealedCommand()    {}

// EvictTenant removes a migrated-away tenant from the source cell, state and ledger together.
// Strictly after the target's merge verified, per the runbook.
type EvictTenant struct {
	Tenant TenantID
}

func (EvictTenant) Kind() CommandKind { return CmdEvictTenant }
func (EvictTenant) sealedCommand()    {}
