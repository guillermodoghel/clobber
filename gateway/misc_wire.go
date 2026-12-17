package gateway

import (
	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/internal/wire"
)

// The typed reads of gateway/positions.go, gateway/ledger_endpoint.go and
// gateway/webhooks_endpoints.go, plus the one read cmd/clobberd/main.go makes from the webhook
// dispatcher (is this registration still alive). Two interfaces, because the process split
// composes them into two different owners: the account reads belong to the request path, the
// webhook reads to the dispatcher goroutine as well. Same shape as reads_wire.go otherwise:
// implemented on *Cell, closure bodies unchanged under Cell.Read, handlers going through
// e.accountReads() and e.webhookReads(), main.go through a gateway.WebhookReads value.
// accountLedger's account check is history_wire.go's AccountExists: same read, same method.
// Query kind numbers are not assigned here.

// AccountReads is the read interface of positions.go and ledger_endpoint.go.
type AccountReads interface {
	Positions(PositionsReq) (PositionsResp, error)
	ListAccounts(ListAccountsReq) (ListAccountsResp, error)
	LedgerScales(LedgerScalesReq) (LedgerScalesResp, error)
}

// WebhookReads is the read interface of webhooks_endpoints.go and of the webhook dispatcher.
type WebhookReads interface {
	ListWebhooks(ListWebhooksReq) (ListWebhooksResp, error)
	WebhookByID(WebhookByIDReq) (WebhookByIDResp, error)
}

var (
	_ AccountReads = (*Cell)(nil)
	_ WebhookReads = (*Cell)(nil)
)

func (e *endpoints) accountReads() AccountReads { return e.cell }
func (e *endpoints) webhookReads() WebhookReads { return e.cell }

// PositionsReq is GET /v1/accounts/{id}/positions: the account's open positions and the scale
// of each settlement currency they render at.
type PositionsReq struct {
	Tenant  engine.TenantID
	Account engine.AccountID
}

// ScaleRow is one currency's configured scale.
type ScaleRow struct {
	Currency engine.CurrencyCode
	Scale    uint8
}

// PositionsResp: Found is false when the account does not exist. Scales carries each currency
// the views name, once, in first-seen order.
type PositionsResp struct {
	Found  bool
	Views  []engine.PositionView
	Scales []ScaleRow
}

// ListAccountsReq is GET /v1/accounts: every account of the tenant, or the one with the given
// reference when Reference is set.
type ListAccountsReq struct {
	Tenant    engine.TenantID
	Reference string
}

type ListAccountsResp struct {
	Accounts []engine.Account
}

// LedgerScalesReq resolves what a ledger page renders with: the symbol of each market named and
// the scale of each currency named, in one read.
type LedgerScalesReq struct {
	Tenant     engine.TenantID
	Markets    []engine.MarketID
	Currencies []engine.CurrencyCode
}

// MarketSymbol is one market's symbol, for a market the engine knows; an unknown one is absent.
type MarketSymbol struct {
	Market engine.MarketID
	Symbol string
}

// LedgerScalesResp: every requested currency gets a scale (the legacy default when nobody
// configured it, as scaleIn has always answered), every requested market that exists gets its
// symbol.
type LedgerScalesResp struct {
	Symbols []MarketSymbol
	Scales  []ScaleRow
}

// ListWebhooksReq is GET /v1/webhooks: the tenant's registrations, sorted by id.
type ListWebhooksReq struct {
	Tenant engine.TenantID
}

type ListWebhooksResp struct {
	Webhooks []engine.Webhook
}

// WebhookByIDReq is one registration by id, for the delete response and for the dispatcher's
// liveness check before a delivery.
type WebhookByIDReq struct {
	Tenant  engine.TenantID
	Webhook engine.WebhookID
}

type WebhookByIDResp struct {
	Found   bool
	Webhook engine.Webhook
}

// The in-process implementation: the closure bodies the handlers used to inline, unchanged.

func (c *Cell) Positions(req PositionsReq) (PositionsResp, error) {
	var resp PositionsResp
	err := c.Read(func(st *engine.State) {
		if _, ok := st.Account(req.Tenant, req.Account); !ok {
			return
		}
		resp.Found = true
		resp.Views = st.Positions(req.Tenant, req.Account)
		seen := make(map[engine.CurrencyCode]bool, 2)
		for _, v := range resp.Views {
			if !seen[v.Currency] {
				seen[v.Currency] = true
				resp.Scales = append(resp.Scales, ScaleRow{Currency: v.Currency, Scale: scaleIn(st, req.Tenant, v.Currency)})
			}
		}
	})
	return resp, err
}

func (c *Cell) ListAccounts(req ListAccountsReq) (ListAccountsResp, error) {
	var resp ListAccountsResp
	err := c.Read(func(st *engine.State) {
		if req.Reference != "" {
			if a, ok := st.AccountByReference(req.Tenant, req.Reference); ok {
				resp.Accounts = append(resp.Accounts, a)
			}
			return
		}
		resp.Accounts = st.Accounts(req.Tenant)
	})
	return resp, err
}

func (c *Cell) LedgerScales(req LedgerScalesReq) (LedgerScalesResp, error) {
	var resp LedgerScalesResp
	err := c.Read(func(st *engine.State) {
		for _, id := range req.Markets {
			if m, ok := st.Market(req.Tenant, id); ok {
				resp.Symbols = append(resp.Symbols, MarketSymbol{Market: id, Symbol: m.Symbol})
			}
		}
		for _, cur := range req.Currencies {
			resp.Scales = append(resp.Scales, ScaleRow{Currency: cur, Scale: scaleIn(st, req.Tenant, cur)})
		}
	})
	return resp, err
}

func (c *Cell) ListWebhooks(req ListWebhooksReq) (ListWebhooksResp, error) {
	var resp ListWebhooksResp
	err := c.Read(func(st *engine.State) {
		resp.Webhooks = st.Webhooks(req.Tenant)
	})
	return resp, err
}

func (c *Cell) WebhookByID(req WebhookByIDReq) (WebhookByIDResp, error) {
	var resp WebhookByIDResp
	err := c.Read(func(st *engine.State) {
		resp.Webhook, resp.Found = st.WebhookByID(req.Tenant, req.Webhook)
	})
	return resp, err
}

// The codec. Same conventions as reads_wire.go (encodeTo/decodeFrom live there).

func EncodePositionsReq(dst []byte, r PositionsReq) []byte {
	return encodeTo(dst, r, encodePositionsReq)
}

func DecodePositionsReq(src []byte) (PositionsReq, error) {
	return decodeFrom(src, "PositionsReq", decodePositionsReq)
}

func EncodePositionsResp(dst []byte, r PositionsResp) []byte {
	return encodeTo(dst, r, encodePositionsResp)
}

func DecodePositionsResp(src []byte) (PositionsResp, error) {
	return decodeFrom(src, "PositionsResp", decodePositionsResp)
}

func EncodeListAccountsReq(dst []byte, r ListAccountsReq) []byte {
	return encodeTo(dst, r, encodeListAccountsReq)
}

func DecodeListAccountsReq(src []byte) (ListAccountsReq, error) {
	return decodeFrom(src, "ListAccountsReq", decodeListAccountsReq)
}

func EncodeListAccountsResp(dst []byte, r ListAccountsResp) []byte {
	return encodeTo(dst, r, encodeListAccountsResp)
}

func DecodeListAccountsResp(src []byte) (ListAccountsResp, error) {
	return decodeFrom(src, "ListAccountsResp", decodeListAccountsResp)
}

func EncodeLedgerScalesReq(dst []byte, r LedgerScalesReq) []byte {
	return encodeTo(dst, r, encodeLedgerScalesReq)
}

func DecodeLedgerScalesReq(src []byte) (LedgerScalesReq, error) {
	return decodeFrom(src, "LedgerScalesReq", decodeLedgerScalesReq)
}

func EncodeLedgerScalesResp(dst []byte, r LedgerScalesResp) []byte {
	return encodeTo(dst, r, encodeLedgerScalesResp)
}

func DecodeLedgerScalesResp(src []byte) (LedgerScalesResp, error) {
	return decodeFrom(src, "LedgerScalesResp", decodeLedgerScalesResp)
}

func EncodeListWebhooksReq(dst []byte, r ListWebhooksReq) []byte {
	return encodeTo(dst, r, encodeListWebhooksReq)
}

func DecodeListWebhooksReq(src []byte) (ListWebhooksReq, error) {
	return decodeFrom(src, "ListWebhooksReq", decodeListWebhooksReq)
}

func EncodeListWebhooksResp(dst []byte, r ListWebhooksResp) []byte {
	return encodeTo(dst, r, encodeListWebhooksResp)
}

func DecodeListWebhooksResp(src []byte) (ListWebhooksResp, error) {
	return decodeFrom(src, "ListWebhooksResp", decodeListWebhooksResp)
}

func EncodeWebhookByIDReq(dst []byte, r WebhookByIDReq) []byte {
	return encodeTo(dst, r, encodeWebhookByIDReq)
}

func DecodeWebhookByIDReq(src []byte) (WebhookByIDReq, error) {
	return decodeFrom(src, "WebhookByIDReq", decodeWebhookByIDReq)
}

func EncodeWebhookByIDResp(dst []byte, r WebhookByIDResp) []byte {
	return encodeTo(dst, r, encodeWebhookByIDResp)
}

func DecodeWebhookByIDResp(src []byte) (WebhookByIDResp, error) {
	return decodeFrom(src, "WebhookByIDResp", decodeWebhookByIDResp)
}

func encodePositionsReq(e *wire.Encoder, r PositionsReq) {
	e.Str(string(r.Tenant))
	e.Str(string(r.Account))
}

func decodePositionsReq(d *wire.Decoder) PositionsReq {
	var r PositionsReq
	r.Tenant = engine.TenantID(d.Str())
	r.Account = engine.AccountID(d.Str())
	return r
}

func encodePositionsResp(e *wire.Encoder, r PositionsResp) {
	e.Bool(r.Found)
	e.Uint(uint64(len(r.Views)))
	for _, v := range r.Views {
		e.Str(string(v.Market))
		e.Str(v.Symbol)
		e.Int(int64(v.Qty))
		e.Int(int64(v.Basis))
		e.Int(int64(v.LastTrade))
		e.Uint(uint64(v.QtyScale))
		e.Str(string(v.Currency))
		e.Int(int64(v.MinPrice))
		e.Int(int64(v.MaxPrice))
	}
	encodeScaleRows(e, r.Scales)
}

func decodePositionsResp(d *wire.Decoder) PositionsResp {
	var r PositionsResp
	r.Found = d.Bool()
	n := d.Count()
	if d.Err != nil {
		return r
	}
	if n > 0 {
		r.Views = make([]engine.PositionView, 0, wire.PreallocClamp(n))
		for i := uint64(0); i < n && d.Err == nil; i++ {
			var v engine.PositionView
			v.Market = engine.MarketID(d.Str())
			v.Symbol = d.Str()
			v.Qty = engine.Amount(d.Int())
			v.Basis = engine.Amount(d.Int())
			v.LastTrade = engine.Price(d.Int())
			v.QtyScale = d.Byte()
			v.Currency = engine.CurrencyCode(d.Str())
			v.MinPrice = engine.Price(d.Int())
			v.MaxPrice = engine.Price(d.Int())
			r.Views = append(r.Views, v)
		}
	}
	r.Scales = decodeScaleRows(d)
	return r
}

func encodeListAccountsReq(e *wire.Encoder, r ListAccountsReq) {
	e.Str(string(r.Tenant))
	e.Str(r.Reference)
}

func decodeListAccountsReq(d *wire.Decoder) ListAccountsReq {
	var r ListAccountsReq
	r.Tenant = engine.TenantID(d.Str())
	r.Reference = d.Str()
	return r
}

func encodeListAccountsResp(e *wire.Encoder, r ListAccountsResp) {
	e.Uint(uint64(len(r.Accounts)))
	for _, a := range r.Accounts {
		e.Str(string(a.ID))
		e.Str(a.Reference)
		e.Int(a.CreatedAt)
	}
}

func decodeListAccountsResp(d *wire.Decoder) ListAccountsResp {
	var r ListAccountsResp
	n := d.Count()
	if d.Err != nil || n == 0 {
		return r
	}
	r.Accounts = make([]engine.Account, 0, wire.PreallocClamp(n))
	for i := uint64(0); i < n && d.Err == nil; i++ {
		var a engine.Account
		a.ID = engine.AccountID(d.Str())
		a.Reference = d.Str()
		a.CreatedAt = d.Int()
		r.Accounts = append(r.Accounts, a)
	}
	return r
}

func encodeLedgerScalesReq(e *wire.Encoder, r LedgerScalesReq) {
	e.Str(string(r.Tenant))
	e.Uint(uint64(len(r.Markets)))
	for _, m := range r.Markets {
		e.Str(string(m))
	}
	e.Uint(uint64(len(r.Currencies)))
	for _, c := range r.Currencies {
		e.Str(string(c))
	}
}

func decodeLedgerScalesReq(d *wire.Decoder) LedgerScalesReq {
	var r LedgerScalesReq
	r.Tenant = engine.TenantID(d.Str())
	if n := d.Count(); d.Err == nil && n > 0 {
		r.Markets = make([]engine.MarketID, 0, wire.PreallocClamp(n))
		for i := uint64(0); i < n && d.Err == nil; i++ {
			r.Markets = append(r.Markets, engine.MarketID(d.Str()))
		}
	}
	if n := d.Count(); d.Err == nil && n > 0 {
		r.Currencies = make([]engine.CurrencyCode, 0, wire.PreallocClamp(n))
		for i := uint64(0); i < n && d.Err == nil; i++ {
			r.Currencies = append(r.Currencies, engine.CurrencyCode(d.Str()))
		}
	}
	return r
}

func encodeLedgerScalesResp(e *wire.Encoder, r LedgerScalesResp) {
	e.Uint(uint64(len(r.Symbols)))
	for _, s := range r.Symbols {
		e.Str(string(s.Market))
		e.Str(s.Symbol)
	}
	encodeScaleRows(e, r.Scales)
}

func decodeLedgerScalesResp(d *wire.Decoder) LedgerScalesResp {
	var r LedgerScalesResp
	if n := d.Count(); d.Err == nil && n > 0 {
		r.Symbols = make([]MarketSymbol, 0, wire.PreallocClamp(n))
		for i := uint64(0); i < n && d.Err == nil; i++ {
			var s MarketSymbol
			s.Market = engine.MarketID(d.Str())
			s.Symbol = d.Str()
			r.Symbols = append(r.Symbols, s)
		}
	}
	r.Scales = decodeScaleRows(d)
	return r
}

func encodeListWebhooksReq(e *wire.Encoder, r ListWebhooksReq) {
	e.Str(string(r.Tenant))
}

func decodeListWebhooksReq(d *wire.Decoder) ListWebhooksReq {
	return ListWebhooksReq{Tenant: engine.TenantID(d.Str())}
}

func encodeListWebhooksResp(e *wire.Encoder, r ListWebhooksResp) {
	e.Uint(uint64(len(r.Webhooks)))
	for _, h := range r.Webhooks {
		encodeWebhook(e, h)
	}
}

func decodeListWebhooksResp(d *wire.Decoder) ListWebhooksResp {
	var r ListWebhooksResp
	n := d.Count()
	if d.Err != nil || n == 0 {
		return r
	}
	r.Webhooks = make([]engine.Webhook, 0, wire.PreallocClamp(n))
	for i := uint64(0); i < n && d.Err == nil; i++ {
		r.Webhooks = append(r.Webhooks, decodeWebhook(d))
	}
	return r
}

func encodeWebhookByIDReq(e *wire.Encoder, r WebhookByIDReq) {
	e.Str(string(r.Tenant))
	e.Str(string(r.Webhook))
}

func decodeWebhookByIDReq(d *wire.Decoder) WebhookByIDReq {
	var r WebhookByIDReq
	r.Tenant = engine.TenantID(d.Str())
	r.Webhook = engine.WebhookID(d.Str())
	return r
}

func encodeWebhookByIDResp(e *wire.Encoder, r WebhookByIDResp) {
	e.Bool(r.Found)
	encodeWebhook(e, r.Webhook)
}

func decodeWebhookByIDResp(d *wire.Decoder) WebhookByIDResp {
	var r WebhookByIDResp
	r.Found = d.Bool()
	r.Webhook = decodeWebhook(d)
	return r
}

// The shared shapes. Field order is the declaration order at the time each codec was written,
// and it is frozen: append, never reorder.

func encodeWebhook(e *wire.Encoder, h engine.Webhook) {
	e.Str(string(h.ID))
	e.Str(h.URL)
	e.Uint(uint64(len(h.Events)))
	for _, ev := range h.Events {
		e.Str(ev)
	}
	e.Str(h.Description)
	e.Int(h.CreatedAt)
}

func decodeWebhook(d *wire.Decoder) engine.Webhook {
	var h engine.Webhook
	h.ID = engine.WebhookID(d.Str())
	h.URL = d.Str()
	if n := d.Count(); d.Err == nil && n > 0 {
		h.Events = make([]string, 0, wire.PreallocClamp(n))
		for i := uint64(0); i < n && d.Err == nil; i++ {
			h.Events = append(h.Events, d.Str())
		}
	}
	h.Description = d.Str()
	h.CreatedAt = d.Int()
	return h
}

func encodeScaleRows(e *wire.Encoder, rows []ScaleRow) {
	e.Uint(uint64(len(rows)))
	for _, s := range rows {
		e.Str(string(s.Currency))
		e.Uint(uint64(s.Scale))
	}
}

func decodeScaleRows(d *wire.Decoder) []ScaleRow {
	n := d.Count()
	if d.Err != nil || n == 0 {
		return nil
	}
	out := make([]ScaleRow, 0, wire.PreallocClamp(n))
	for i := uint64(0); i < n && d.Err == nil; i++ {
		var s ScaleRow
		s.Currency = engine.CurrencyCode(d.Str())
		s.Scale = d.Byte()
		out = append(out, s)
	}
	return out
}
