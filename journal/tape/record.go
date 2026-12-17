// Package tape is the read side of the command log: the journal as a browsable, filterable
// sequence of JSON records, served from the cell's own disk while the records are still there
// and from the shipped epochs in the bucket once local retention has moved them out. It is an
// operator's instrument and the audit story made visible; it never writes, never touches the
// engine goroutine, and never holds more than a window of a segment in memory.
package tape

import (
	"crypto/sha256"
	"encoding/hex"
	"time"

	"github.com/clobberhq/clobber/engine"
)

// Record is the JSON view of one journaled command. Numbers are the engine's own integers
// (prices in minor units of the settlement currency, quantities in lot-scaled units): the tape
// shows what the bytes say, and decimal rendering is the edge's job, as everywhere else.
type Record struct {
	Seq      uint64 `json:"seq"`
	Tenant   string `json:"tenant"`
	IssuedAt string `json:"issued_at"`
	// IssuedAtNs is the raw stamp, unix nanoseconds, for anyone who wants to sort or diff
	// without parsing a string.
	IssuedAtNs int64  `json:"issued_at_ns"`
	ID         string `json:"id"`
	// IdemKey and RequestHash are present exactly when the request carried an Idempotency-Key.
	IdemKey     string `json:"idem_key,omitempty"`
	RequestHash string `json:"request_hash,omitempty"`
	Kind        string `json:"kind"`
	Body        any    `json:"body"`
}

// Encode renders a command. Every command kind the codec knows has a body shape here; a kind
// this build does not know cannot reach it, because the decoder refuses to guess.
func Encode(c engine.Command) Record {
	r := Record{
		Seq:        c.Seq,
		Tenant:     string(c.Tenant),
		IssuedAt:   time.Unix(0, c.IssuedAt).UTC().Format(time.RFC3339Nano),
		IssuedAtNs: c.IssuedAt,
		ID:         string(c.ID),
		Kind:       c.Kind().String(),
	}
	if c.IdemKey != "" {
		r.IdemKey = c.IdemKey
		r.RequestHash = hex.EncodeToString(c.RequestHash[:])
	}
	r.Body = encodeBody(c.Body)
	return r
}

func nanosOrEmpty(ns int64) string {
	if ns == 0 {
		return ""
	}
	return time.Unix(0, ns).UTC().Format(time.RFC3339Nano)
}

type createMarketBody struct {
	Market             string            `json:"market"`
	Symbol             string            `json:"symbol"`
	MarketKind         string            `json:"market_kind"`
	Status             string            `json:"status"`
	SettlementCurrency string            `json:"settlement_currency"`
	BaseCurrency       string            `json:"base_currency,omitempty"`
	TickSize           int64             `json:"tick_size"`
	LotSize            int64             `json:"lot_size"`
	QtyScale           uint8             `json:"qty_scale"`
	MinPrice           int64             `json:"min_price"`
	MaxPrice           int64             `json:"max_price"`
	MakerFeeBps        int32             `json:"maker_fee_bps"`
	TakerFeeBps        int32             `json:"taker_fee_bps"`
	ClosesAt           string            `json:"closes_at,omitempty"`
	Metadata           map[string]string `json:"metadata,omitempty"`
}

type updateMarketBody struct {
	Market             string            `json:"market"`
	Status             *string           `json:"status,omitempty"`
	ClosesAt           *string           `json:"closes_at,omitempty"`
	MakerFeeBps        *int32            `json:"maker_fee_bps,omitempty"`
	TakerFeeBps        *int32            `json:"taker_fee_bps,omitempty"`
	Metadata           map[string]string `json:"metadata,omitempty"`
	HaltReason         string            `json:"halt_reason,omitempty"`
	Symbol             *string           `json:"symbol,omitempty"`
	MarketKind         *string           `json:"market_kind,omitempty"`
	SettlementCurrency *string           `json:"settlement_currency,omitempty"`
	BaseCurrency       *string           `json:"base_currency,omitempty"`
	TickSize           *int64            `json:"tick_size,omitempty"`
	LotSize            *int64            `json:"lot_size,omitempty"`
	QtyScale           *uint8            `json:"qty_scale,omitempty"`
	MinPrice           *int64            `json:"min_price,omitempty"`
	MaxPrice           *int64            `json:"max_price,omitempty"`
}

type createAccountBody struct {
	Account   string `json:"account"`
	Reference string `json:"reference,omitempty"`
}

type creditBody struct {
	Account  string `json:"account"`
	Currency string `json:"currency"`
	Amount   int64  `json:"amount"`
	Reason   string `json:"reason,omitempty"`
}

type placeOrderBody struct {
	Order          string `json:"order"`
	Account        string `json:"account"`
	Market         string `json:"market"`
	Side           string `json:"side"`
	Type           string `json:"type"`
	Price          int64  `json:"price"`
	Qty            int64  `json:"qty"`
	TimeInForce    string `json:"time_in_force"`
	PostOnly       bool   `json:"post_only"`
	ReduceOnly     bool   `json:"reduce_only"`
	STP            string `json:"stp"`
	ClientOrderID  string `json:"client_order_id,omitempty"`
	ExpiresAt      string `json:"expires_at,omitempty"`
	MaxSlippageBps int32  `json:"max_slippage_bps,omitempty"`
}

type cancelOrderBody struct {
	Order   string `json:"order"`
	Account string `json:"account"`
}

type cancelAllBody struct {
	Account string `json:"account"`
	Market  string `json:"market,omitempty"`
}

type resolveMarketBody struct {
	Market        string `json:"market"`
	Outcome       string `json:"outcome"`
	Value         int64  `json:"value,omitempty"`
	CancelResting bool   `json:"cancel_resting"`
	EvidenceURL   string `json:"evidence_url,omitempty"`
}

type setLimitsBody struct {
	MaxMarkets             int `json:"max_markets"`
	MaxAccounts            int `json:"max_accounts"`
	MaxOpenOrders          int `json:"max_open_orders"`
	MaxOpenOrdersPerMarket int `json:"max_open_orders_per_market"`
}

type createAPIKeyBody struct {
	Key  string `json:"key"`
	Hash string `json:"hash"`
	Role string `json:"role"`
	Live bool   `json:"live"`
}

type revokeAPIKeyBody struct {
	Key string `json:"key"`
}

type configureCurrencyBody struct {
	Code  string `json:"code"`
	Scale uint8  `json:"scale"`
	Name  string `json:"name,omitempty"`
}

type createWebhookBody struct {
	Webhook     string   `json:"webhook"`
	URL         string   `json:"url"`
	Events      []string `json:"events"`
	Description string   `json:"description,omitempty"`
}

type deleteWebhookBody struct {
	Webhook string `json:"webhook"`
}

// mergeTenantBody never inlines the snapshot: it is the whole tenant, megabytes of it, and a
// viewer wants to know it was there, how big, and which bytes, not to page through it.
type mergeTenantBody struct {
	SnapshotBytes  int    `json:"snapshot_bytes"`
	SnapshotSHA256 string `json:"snapshot_sha256"`
}

type evictTenantBody struct {
	Tenant string `json:"tenant"`
}

func strp(s string) *string { return &s }

func encodeBody(b engine.CommandBody) any {
	switch b := b.(type) {
	case engine.CreateMarket:
		return createMarketBody{
			Market: string(b.Market), Symbol: b.Symbol, MarketKind: b.MarketKd.String(),
			Status: b.Status.String(), SettlementCurrency: string(b.SettlementCurrency),
			BaseCurrency: string(b.BaseCurrency), TickSize: int64(b.TickSize),
			LotSize: int64(b.LotSize), QtyScale: b.QtyScale, MinPrice: int64(b.MinPrice),
			MaxPrice: int64(b.MaxPrice), MakerFeeBps: b.MakerFeeBps, TakerFeeBps: b.TakerFeeBps,
			ClosesAt: nanosOrEmpty(b.ClosesAt), Metadata: b.Metadata,
		}
	case engine.UpdateMarket:
		out := updateMarketBody{
			Market: string(b.Market), MakerFeeBps: b.MakerFeeBps, TakerFeeBps: b.TakerFeeBps,
			Metadata: b.Metadata, HaltReason: b.HaltReason, Symbol: b.Symbol,
			SettlementCurrency: (*string)(b.SettlementCurrency),
			BaseCurrency:       (*string)(b.BaseCurrency),
			TickSize:           (*int64)(b.TickSize), LotSize: (*int64)(b.LotSize),
			QtyScale: b.QtyScale, MinPrice: (*int64)(b.MinPrice), MaxPrice: (*int64)(b.MaxPrice),
		}
		if b.Status != nil {
			out.Status = strp(b.Status.String())
		}
		if b.ClosesAt != nil {
			out.ClosesAt = strp(nanosOrEmpty(*b.ClosesAt))
		}
		if b.MarketKd != nil {
			out.MarketKind = strp(b.MarketKd.String())
		}
		return out
	case engine.CreateAccount:
		return createAccountBody{Account: string(b.Account), Reference: b.Reference}
	case engine.Credit:
		return creditBody{Account: string(b.Account), Currency: string(b.Currency),
			Amount: int64(b.Amount), Reason: b.Reason}
	case engine.PlaceOrder:
		return placeOrderBody{
			Order: string(b.Order), Account: string(b.Account), Market: string(b.Market),
			Side: b.Side.String(), Type: b.OrderTp.String(), Price: int64(b.Price),
			Qty: int64(b.Qty), TimeInForce: b.TIF.String(), PostOnly: b.PostOnly,
			ReduceOnly: b.ReduceOnly, STP: b.STP.String(), ClientOrderID: b.ClientOrderID,
			ExpiresAt: nanosOrEmpty(b.ExpiresAt), MaxSlippageBps: b.MaxSlippageBps,
		}
	case engine.CancelOrder:
		return cancelOrderBody{Order: string(b.Order), Account: string(b.Account)}
	case engine.CancelAll:
		return cancelAllBody{Account: string(b.Account), Market: string(b.Market)}
	case engine.ResolveMarket:
		return resolveMarketBody{Market: string(b.Market), Outcome: b.Outcome.Kind.String(),
			Value: int64(b.Outcome.Value), CancelResting: b.CancelResting, EvidenceURL: b.EvidenceURL}
	case engine.Tick:
		return struct{}{}
	case engine.SetLimits:
		return setLimitsBody{MaxMarkets: b.Limits.MaxMarkets, MaxAccounts: b.Limits.MaxAccounts,
			MaxOpenOrders: b.Limits.MaxOpenOrders, MaxOpenOrdersPerMarket: b.Limits.MaxOpenOrdersPerMarket}
	case engine.CreateAPIKey:
		return createAPIKeyBody{Key: string(b.Key), Hash: hex.EncodeToString(b.Hash[:]),
			Role: b.Role.String(), Live: b.Live}
	case engine.RevokeAPIKey:
		return revokeAPIKeyBody{Key: string(b.Key)}
	case engine.ConfigureCurrency:
		return configureCurrencyBody{Code: string(b.Code), Scale: b.Scale, Name: b.Name}
	case engine.CreateWebhook:
		events := b.Events
		if events == nil {
			events = []string{}
		}
		return createWebhookBody{Webhook: string(b.Webhook), URL: b.URL, Events: events,
			Description: b.Description}
	case engine.DeleteWebhook:
		return deleteWebhookBody{Webhook: string(b.Webhook)}
	case engine.MergeTenant:
		sum := sha256.Sum256(b.Snapshot)
		return mergeTenantBody{SnapshotBytes: len(b.Snapshot), SnapshotSHA256: hex.EncodeToString(sum[:])}
	case engine.EvictTenant:
		return evictTenantBody{Tenant: string(b.Tenant)}
	default:
		return nil
	}
}

// Filter narrows a page to the commands an operator is looking for. Empty fields match
// everything. Market and Account match the commands that name them: a cancel_order names only
// its order id, so a market filter does not see it, and the tape says so rather than guessing.
type Filter struct {
	Tenant  engine.TenantID
	Market  engine.MarketID
	Account engine.AccountID
	Kind    engine.CommandKind
}

// IsZero reports a filter that matches every command.
func (f Filter) IsZero() bool {
	return f.Tenant == "" && f.Market == "" && f.Account == "" && f.Kind == engine.CmdInvalid
}

// Match applies the filter to one command.
func (f Filter) Match(c engine.Command) bool {
	if f.Tenant != "" && c.Tenant != f.Tenant {
		return false
	}
	if f.Kind != engine.CmdInvalid && c.Kind() != f.Kind {
		return false
	}
	if f.Market != "" && marketOf(c.Body) != f.Market {
		return false
	}
	if f.Account != "" && accountOf(c.Body) != f.Account {
		return false
	}
	return true
}

func marketOf(b engine.CommandBody) engine.MarketID {
	switch b := b.(type) {
	case engine.CreateMarket:
		return b.Market
	case engine.UpdateMarket:
		return b.Market
	case engine.PlaceOrder:
		return b.Market
	case engine.CancelAll:
		return b.Market
	case engine.ResolveMarket:
		return b.Market
	}
	return ""
}

func accountOf(b engine.CommandBody) engine.AccountID {
	switch b := b.(type) {
	case engine.CreateAccount:
		return b.Account
	case engine.Credit:
		return b.Account
	case engine.PlaceOrder:
		return b.Account
	case engine.CancelOrder:
		return b.Account
	case engine.CancelAll:
		return b.Account
	}
	return ""
}

// KindOf parses a kind name the way the tape prints it. CmdInvalid for an unknown name.
func KindOf(name string) engine.CommandKind {
	for k := engine.CommandKind(1); k.String() != "invalid"; k++ {
		if k.String() == name {
			return k
		}
	}
	return engine.CmdInvalid
}
