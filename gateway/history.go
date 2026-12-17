package gateway

// The seam between the gateway and the query side. The engine keeps the present (resting orders
// plus a bounded window of finished ones); everything older, and everything per-execution, lives
// in the projection. The gateway consumes it through this interface so that store/ carries the
// Postgres dependency and gateway/ carries none: a cell with no projection configured serves the
// same surface it does today, and the endpoints that cannot exist without history stay on the
// documented 501 catch-all.
//
// The values crossing this seam are scaled int64, exactly as the engine speaks them, never
// decimal strings: formatting stays at the HTTP edge where the market's scales are in hand.
// The lookup rule (DECISIONS, "the projection database is regional"): engine first, projection
// second, and DELETE asks only the engine. The projection is eventually consistent; nothing on
// this interface is allowed to gate a trading decision.

import (
	"context"

	"github.com/clobberhq/clobber/engine"
)

// History is what the projection can answer. Every method scopes by tenant as its first
// argument, mirroring every other key in the system.
type History interface {
	// Trades is the public tape of one market, newest first by seq. before is an exclusive
	// upper bound for pagination; zero means from the top.
	Trades(ctx context.Context, tenant engine.TenantID, market engine.MarketID, before uint64, limit int) ([]HistTrade, error)

	// Fills lists an account's executions, newest first by (time, market, seq).
	Fills(ctx context.Context, tenant engine.TenantID, q FillsQuery) ([]HistFill, error)

	// OrderFills lists one order's executions, oldest first, the shape the order object's
	// fills array wants.
	OrderFills(ctx context.Context, tenant engine.TenantID, order engine.OrderID) ([]HistFill, error)

	// Order fetches one projected order, the fallback when the engine has evicted it.
	Order(ctx context.Context, tenant engine.TenantID, order engine.OrderID) (HistOrder, bool, error)

	// MarketStats answers last_price and the volume since a caller-chosen cutoff (unix nanos),
	// which the market detail endpoint sets to now minus 24 hours.
	MarketStats(ctx context.Context, tenant engine.TenantID, market engine.MarketID, since int64) (MarketStats, error)

	// Orders lists projected orders newest first by (created_at, id), the full history behind
	// the engine's retention window. Account empty means across every account (the admin
	// listing); Before is the keyset position of the last row of the previous page.
	Orders(ctx context.Context, tenant engine.TenantID, q OrdersQuery) ([]HistOrder, error)

	// Ledger lists an account's double entry history, newest first by (time, market, seq).
	Ledger(ctx context.Context, tenant engine.TenantID, q LedgerQuery) ([]HistLedgerEntry, error)

	// Candles reads the 1m materialization rolled up to intervalSec (60, 300, 3600 or 86400),
	// over buckets in [fromSec, toSec), both aligned to the interval and in unix seconds. Rows
	// come back oldest first; empty buckets are omitted, never zero-filled. All aggregation is
	// integer arithmetic so two computations of the same candle are byte-identical.
	Candles(ctx context.Context, tenant engine.TenantID, market engine.MarketID, intervalSec, fromSec, toSec int64) ([]HistCandle, error)

	// WebhookDeliveries lists one registration's delivery attempts, newest first by
	// (created_at, event_id). It is the answer to the only question a customer has about a
	// webhook that never arrived: was it ever queued, how many times has it been tried, and
	// what is it waiting for.
	WebhookDeliveries(ctx context.Context, tenant engine.TenantID, q WebhookDeliveriesQuery) ([]HistWebhookDelivery, error)

	// WebhookDelivery reads one delivery by its event id. found false is a delivery this tenant
	// does not have, which includes one the 3 day sweep has already deleted.
	//
	// The listing cannot stand in for it: it walks newest first, so a row queued yesterday is
	// pages deep, and anybody following one delivery (a customer polling after a retry, the
	// dashboard's own panel) would have to walk the whole queue to find it.
	WebhookDelivery(ctx context.Context, tenant engine.TenantID, webhook engine.WebhookID, event string) (HistWebhookDelivery, bool, error)

	// RetryWebhookDelivery puts one finished delivery back in the queue, due at now (unix
	// nanos), and answers with the row as it now stands.
	//
	// It is the one write on this seam, and it is here rather than behind the engine because
	// the queue is the one table in the projection the projector does not own: the dispatcher
	// writes every status transition on it, and a hand retry is the same transition made by a
	// person instead of by a timer. Nothing about it touches engine state, so replay is
	// unaffected: a rebuilt projection re-enqueues the delivery from the event and the retry
	// is forgotten, which is the correct outcome for an operational nudge.
	RetryWebhookDelivery(ctx context.Context, tenant engine.TenantID, webhook engine.WebhookID, event string, now int64) (WebhookRetry, error)

	// WebhookEndpoints is the breaker's state for one tenant's registrations: which ones this
	// cell has stopped queueing for, and what that has cost them in dropped events.
	WebhookEndpoints(ctx context.Context, tenant engine.TenantID) ([]WebhookEndpointState, error)

	// ResumeWebhookEndpoint puts a suspended endpoint back in service. Idempotent: resuming a
	// live one leaves it live, because the postcondition the caller wants is the same either way.
	ResumeWebhookEndpoint(ctx context.Context, tenant engine.TenantID, webhook engine.WebhookID, now int64) (WebhookEndpointState, error)
}

// WebhookEndpointState is the breaker's view of one registration (store/webhook_endpoints.go):
// whether the cell has stopped queueing for it, since when, why, and how many events it dropped
// while suspended. A registration the breaker has never touched has no state, which is the
// ordinary case and reads as an enabled endpoint.
type WebhookEndpointState struct {
	Webhook   engine.WebhookID
	Suspended bool
	Since     int64
	Reason    string
	Dropped   int64
}

// WebhookRetry is what a hand retry found and did. Found false is a delivery this tenant does
// not have: another tenant's, or one the 3 day sweep already deleted. There is no second failure
// mode, because every state a row can be in is retryable, a pending one included: for that one
// the retry is what pulls its next attempt forward off the backoff ladder.
type WebhookRetry struct {
	Found    bool
	Delivery HistWebhookDelivery
}

// WebhookDeliveriesQuery filters and paginates one registration's queue. Webhook is mandatory;
// Status narrows to one of the four the queue uses; Since is a created_at floor in unix nanos;
// Before is the keyset cursor under (created_at, event_id) descending.
type WebhookDeliveriesQuery struct {
	Webhook engine.WebhookID
	Status  string
	Since   int64
	Before  *WebhookDeliveryCursor
	Limit   int
}

// WebhookDeliveryCursor is the position of the last row of the previous page.
type WebhookDeliveryCursor struct {
	CreatedAt int64
	EventID   string
}

// HistWebhookDelivery is one attempted delivery. The payload is deliberately absent: it is the
// customer's own event, they received it or they will, and a listing that echoed every body
// would be a second copy of the tape with none of its guarantees.
//
// The Last fields are what the endpoint answered on the most recent attempt that reached the
// wire (CLO-266). HasResponse false is a row nothing has been recorded against: it has not been
// attempted yet, or it predates the columns. With HasResponse true, LastStatus 0 means the
// request never got a response at all and LastError says why, which is the difference between
// "your server refused us" and "your server was not there".
type HistWebhookDelivery struct {
	EventID        string
	EventType      string
	Status         string
	Attempts       int
	CreatedAt      int64
	NextAt         int64
	DeliveredAt    int64
	HasResponse    bool
	LastStatus     int
	LastDurationMS int
	LastError      string
	LastBody       string
}

// LedgerQuery filters and paginates the account ledger. Account is mandatory; Market and
// Currency narrow it; Before is the keyset cursor under (at, market, seq) descending, the same
// total order the fills listing uses.
type LedgerQuery struct {
	Account  engine.AccountID
	Market   engine.MarketID // optional
	Currency string          // optional
	Before   *FillsCursor
	Limit    int
}

// HistLedgerEntry is one double entry movement as the projection stored it: the engine's own
// reason vocabulary, scaled integers, the triple after the movement.
type HistLedgerEntry struct {
	Seq        uint64
	Market     engine.MarketID // empty for environment scoped entries (credits)
	Account    engine.AccountID
	Currency   string
	Reason     engine.BalanceChangeReason
	TotalDelta engine.Amount
	HeldDelta  engine.Amount
	Total      engine.Amount
	Held       engine.Amount
	Note       string
	At         int64
}

// HistCandle is one OHLCV bucket in the engine's scaled integers. Bucket is the unix second of
// its open; LastSeq is the market seq of the last trade included, the anchor a candle frame on
// the feed carries (a candle is derived, it has no sequence of its own).
type HistCandle struct {
	Bucket   int64
	Open     engine.Price
	High     engine.Price
	Low      engine.Price
	Close    engine.Price
	Volume   engine.Qty
	Trades   int64
	FirstSeq uint64
	LastSeq  uint64
}

// HistTrade is one public trade: no account information by construction, matching the contract's
// "no account information is exposed".
type HistTrade struct {
	Seq       uint64
	TradeID   string
	Price     engine.Price
	Qty       engine.Qty
	TakerSide engine.Side
	At        int64
}

// HistFill is one execution from one account's point of view.
type HistFill struct {
	Seq       uint64
	FillID    string
	TradeID   string
	Order     engine.OrderID
	Account   engine.AccountID
	Market    engine.MarketID
	Side      engine.Side
	Price     engine.Price
	Qty       engine.Qty
	Liquidity engine.Liquidity
	Fee       engine.Amount
	At        int64
}

// FillsQuery filters and paginates the fills listing. Account is mandatory: the endpoint is "your
// side of the tape" and an account-less query has no side.
type FillsQuery struct {
	Account engine.AccountID
	Market  engine.MarketID // optional
	Order   engine.OrderID  // optional
	Since   int64           // optional, unix nanos, inclusive
	Before  *FillsCursor    // pagination: strictly older than this position
	Limit   int
}

// FillsCursor is the keyset position of the last row of the previous page, under the listing's
// total order (at, market, seq) descending.
type FillsCursor struct {
	At     int64
	Market engine.MarketID
	Seq    uint64
}

// OrdersQuery filters and paginates the projected order listing.
type OrdersQuery struct {
	Account       engine.AccountID // optional: empty lists across accounts
	Market        engine.MarketID  // optional
	Status        string           // optional
	ClientOrderID string           // optional
	BeforeAt      int64            // keyset cursor, with BeforeID; zero means from the top
	BeforeID      string
	Limit         int
}

// HistOrder is a projected order, carrying the engine's scaled integers and the wire spellings of
// its enums (the projection stores words, not internal enum values, so a database dump reads).
type HistOrder struct {
	ID            engine.OrderID
	ClientOrderID string
	Account       engine.AccountID
	Market        engine.MarketID
	Side          string
	Type          string
	HasPrice      bool
	Price         engine.Price
	Qty           engine.Qty
	Filled        engine.Qty
	Status        string
	TIF           string
	FeesPaid      engine.Amount
	CreatedAt     int64
	UpdatedAt     int64
}

// MarketStats is the projection's contribution to the market detail: the last traded price and
// the quantity traded since the cutoff, both in the market's own scaled units.
type MarketStats struct {
	LastPrice engine.Price
	HasLast   bool
	Volume24h engine.Qty
	Trades24h int64
}
