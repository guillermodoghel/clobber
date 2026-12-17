package gateway

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	stderrors "errors"
	"io"
	"math"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/errors"
)

// The five quickstart endpoints plus the balances read, wired per the contract. Every handler
// derives the tenant from AuthedKey and from nothing else, so a request cannot name another
// tenant's objects: an id from elsewhere simply does not resolve, and the answer is not_found,
// never 403.
//
// Idempotency-Key is honoured on every mutating POST, uniformly, per the contract's "supply a
// unique key on every POST". The mechanics live in submit below and in the engine's arbitration
// (docs/DECISIONS.md, M1 slice 3); the rule the handlers must keep is that every mutating
// response is built from the events the command produced and from nothing else, so a replayed
// response is byte-identical by construction.

// V1Option configures the mounted surface.
type V1Option func(*endpoints)

// WithHistory attaches the projection's reads. The endpoints that cannot exist without it (the
// public tape, the fills history) are only mounted when it is present, so a cell without a
// projection keeps answering the documented 501 through the catch-all instead of failing.
func WithHistory(h History) V1Option {
	return func(e *endpoints) { e.history = h }
}

// RegisterV1 mounts the implemented surface on the server. Everything else keeps answering the
// documented 501 through the catch-all.
func RegisterV1(s *Server, c *Gateway, opts ...V1Option) {
	e := &endpoints{cell: c}
	for _, opt := range opts {
		opt(e)
	}
	if e.replays == nil {
		// No projection to serve the window's cold half: the ack path keeps the responses
		// in process instead (see memReplays), which is the dev and test topology, never a
		// deployed cell's.
		e.replayMem = newMemReplays()
		e.replays = e.replayMem
	}
	s.Mount(func(r chi.Router) {
		r.Post("/currencies", RequireRole(RoleAdmin, e.createCurrency))
		r.Get("/currencies", RequireRole(RoleReadOnly, e.listCurrencies))
		r.Post("/markets", RequireRole(RoleAdmin, e.createMarket))
		r.Get("/markets", RequireRole(RoleReadOnly, e.listMarkets))
		r.Get("/markets/{symbol}", RequireRole(RoleReadOnly, e.getMarket))
		r.Patch("/markets/{symbol}", RequireRole(RoleAdmin, e.patchMarket))
		r.Get("/markets/{symbol}/book", RequireRole(RoleReadOnly, e.getBook))
		r.Post("/markets/{symbol}/resolve", RequireRole(RoleAdmin, e.resolveMarket))
		r.Post("/accounts", RequireRole(RoleAdmin, e.createAccount))
		r.Get("/accounts", RequireRole(RoleReadOnly, e.listAccounts))
		r.Post("/accounts/{id}/credits", RequireRole(RoleAdmin, e.credit))
		r.Get("/accounts/{id}/balances", RequireRole(RoleReadOnly, e.balances))
		r.Get("/accounts/{id}/positions", RequireRole(RoleReadOnly, e.positions))
		r.Post("/orders", RequireRole(RoleTrading, e.placeOrder))
		r.Post("/orders/cancel_all", RequireRole(RoleTrading, e.cancelAll))
		r.Post("/orders/batch", RequireRole(RoleTrading, e.batchOrders))
		r.Get("/orders", RequireRole(RoleTrading, e.listOrders))
		r.Get("/orders/{id}", RequireRole(RoleTrading, e.getOrder))
		r.Delete("/orders/{id}", RequireRole(RoleTrading, e.cancelOrder))
		if e.mintFeedToken != nil {
			r.Post("/feed_tokens", RequireRole(RoleReadOnly, e.feedTokens))
		}
		if e.history != nil && e.webhookRoot != nil {
			r.Post("/webhooks", RequireRole(RoleAdmin, e.createWebhook))
			r.Get("/webhooks", RequireRole(RoleReadOnly, e.listWebhooks))
			r.Delete("/webhooks/{id}", RequireRole(RoleAdmin, e.deleteWebhook))
			r.Get("/webhooks/{id}/deliveries", RequireRole(RoleReadOnly, e.listWebhookDeliveries))
			r.Get("/webhooks/{id}/deliveries/{event}", RequireRole(RoleReadOnly, e.getWebhookDelivery))
			r.Post("/webhooks/{id}/deliveries/{event}/retry",
				RequireRole(RoleAdmin, e.retryWebhookDelivery))
			r.Post("/webhooks/{id}/resume", RequireRole(RoleAdmin, e.resumeWebhook))
		}
		if e.history != nil {
			r.Get("/markets/{symbol}/trades", RequireRole(RoleReadOnly, e.listTrades))
			r.Get("/markets/{symbol}/candles", RequireRole(RoleReadOnly, e.listCandles))
			r.Get("/fills", RequireRole(RoleTrading, e.listFills))
			r.Get("/accounts/{id}/ledger", RequireRole(RoleReadOnly, e.accountLedger))
		}
	})
}

type endpoints struct {
	cell          *Gateway
	history       History         // nil when the cell runs without a projection
	replays       ReplayReader    // the projection's, or the in-process one when there is none
	replayMem     *memReplays     // set only when replays is the in-process reader, which the ack path feeds
	mintFeedToken FeedTokenMinter // nil when no feed token secret is configured
	webhookRoot   []byte          // nil when webhooks are not configured
}

// decode reads a JSON body strictly: an unknown field is the contract's 400, because a silently
// dropped field is an order someone meant differently. It returns the raw bytes it consumed,
// because the idempotency request hash is computed over exactly what arrived, never over a
// re-serialisation.
func decode(w http.ResponseWriter, r *http.Request, dst any) ([]byte, bool) {
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		WriteError(w, r, errors.New(errors.CodeInvalidRequest,
			"the request body could not be read: %v", err))
		return nil, false
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		WriteError(w, r, errors.New(errors.CodeInvalidRequest,
			"the request body is not valid for this endpoint: %v", err))
		return nil, false
	}
	return raw, true
}

// requestHash fingerprints a request for idempotency arbitration: SHA-256 over the method, the
// canonical path, the Clobber-Account header value and the raw body bytes, newline separated.
// One helper, one place; the engine only ever compares these, never recomputes them.
func requestHash(r *http.Request, body []byte) [32]byte {
	h := sha256.New()
	io.WriteString(h, r.Method)
	h.Write([]byte{'\n'})
	io.WriteString(h, r.URL.Path)
	h.Write([]byte{'\n'})
	io.WriteString(h, r.Header.Get("Clobber-Account"))
	h.Write([]byte{'\n'})
	h.Write(body)
	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out
}

// replayHeader marks a response as served from the idempotency record, per the contract.
func replayHeader(w http.ResponseWriter) {
	w.Header().Set("Clobber-Idempotent-Replay", "true")
}

// submit runs a mutating command through the idempotency machinery and the cell.
//
// Without an Idempotency-Key header it is exactly cell.Submit. With one, the key and the request
// hash ride the command, and three outcomes exist: a pre-check hit answers from the stored events
// without a journal write; a race that defeats the pre-check is arbitrated by the engine, which
// returns the stored events with the ErrIdemReplay sentinel; and a hash mismatch is the
// contract's 409, from either place. Replayed events flow back through the same response builder
// the original used, so the body is byte-identical; the replay header is set here, before the
// handler writes.
func (e *endpoints) submit(w http.ResponseWriter, r *http.Request, raw []byte, cmd engine.Command) ([]engine.Event, error) {
	key := r.Header.Get("Idempotency-Key")
	if key == "" {
		return e.cell.Submit(r.Context(), cmd)
	}
	cmd.IdemKey = key
	cmd.RequestHash = requestHash(r, raw)

	// The pre-check: an optimisation only, saving the journal write on the obvious retry. The
	// engine's arbitration below remains the authority when two requests race past this.
	looked, err := e.endpointReads().IdemLookup(IdemLookupReq{Tenant: cmd.Tenant, Key: key})
	if err != nil {
		return nil, err
	}
	look := looked.Look
	if look.Found {
		if look.RequestHash != cmd.RequestHash {
			return nil, errors.New(errors.CodeIdempotencyKeyReused,
				"this idempotency key was already used with a different request; "+
					"generate a fresh key per logical request")
		}
		if look.Cold {
			return e.coldReplay(w, r, cmd)
		}
		replayHeader(w)
		return look.Events, nil
	}

	events, err := e.cell.Submit(r.Context(), cmd)
	switch {
	case stderrors.Is(err, engine.ErrIdemReplay):
		replayHeader(w)
		return events, nil
	case stderrors.Is(err, engine.ErrIdemReplayCold):
		return e.coldReplay(w, r, cmd)
	case err == nil && e.replayMem != nil:
		// The original occurrence, on a cell with no projection: the in-process reader is
		// what will answer once the engine lets the bytes go.
		e.replayMem.put(cmd.Tenant, engine.IdemKeyHash(key), events)
	}
	return events, err
}

func tenantOf(r *http.Request) engine.TenantID {
	return engine.TenantID(AuthedKey(r).TenantID)
}

// rfc3339 renders the engine's unix nanoseconds the way the contract speaks time.
func rfc3339(unixNanos int64) string {
	return time.Unix(0, unixNanos).UTC().Format(time.RFC3339Nano)
}

// notImplementedField is the M3 rule applied early: a documented field this slice does not serve
// is refused loudly, never accepted and ignored.
func notImplementedField(w http.ResponseWriter, r *http.Request, field string) {
	WriteError(w, r, errors.New(errors.CodeNotImplemented,
		"%s is documented and not implemented yet", field).WithParam(field))
}

// scaleIn resolves a currency's configured scale inside a read closure, where the engine state is
// already in hand: nested Read calls would deadlock the engine goroutine, so anything that is
// already inside a closure resolves scale this way. Every currency that reaches engine state
// passed the edge configuration check, so a miss can only mean pre-configuration state; see
// legacyCurrencyScale.
func scaleIn(st *engine.State, t engine.TenantID, c engine.CurrencyCode) uint8 {
	if sc, ok := st.CurrencyScale(t, c); ok {
		return sc
	}
	return legacyCurrencyScale
}

// currencyScale resolves the tenant's configured scale for a code, for handlers that need it
// BEFORE journaling anything: parsing a credit amount, parsing a new market's prices. The bool is
// strict, no legacy fallback: an unconfigured code on a write path is the caller's 400, per the
// contract's "define your own before referencing them".
func (e *endpoints) currencyScale(t engine.TenantID, code engine.CurrencyCode) (uint8, bool, error) {
	got, err := e.endpointReads().CurrencyScale(CurrencyScaleReq{Tenant: t, Code: code})
	return got.Scale, got.Found, err
}

// notConfigured is the contract's refusal for a currency nobody defined: 400 invalid_request
// naming the field that carried the code.
func notConfigured(code, param string) error {
	return errors.New(errors.CodeInvalidRequest,
		"currency %s is not configured in this environment; define it with POST /v1/currencies first",
		code).WithParam(param)
}

// marketInfo is the copy of a market a handler may keep: plain values extracted inside the read
// closure, because nothing the closure is given survives its return. Scale is the settlement
// currency's configured scale, resolved in the same closure that read the market.
type marketInfo struct {
	ID                 engine.MarketID
	Symbol             string
	Kind               engine.MarketKind
	Status             engine.MarketStatus
	SettlementCurrency engine.CurrencyCode
	BaseCurrency       engine.CurrencyCode
	TickSize           engine.Price
	LotSize            engine.Qty
	QtyScale           uint8
	Scale              uint8
	MinPrice           engine.Price
	MaxPrice           engine.Price
	MakerFeeBps        int32
	TakerFeeBps        int32
	ClosesAt           int64
	HaltReason         string
	CreatedAt          int64
}

func infoOf(st *engine.State, t engine.TenantID, m *engine.Market) marketInfo {
	return marketInfo{
		ID:                 m.ID,
		Symbol:             m.Symbol,
		Kind:               m.Kind,
		Status:             m.Status,
		SettlementCurrency: m.SettlementCurrency,
		BaseCurrency:       m.BaseCurrency,
		TickSize:           m.TickSize,
		LotSize:            m.LotSize,
		QtyScale:           m.QtyScale,
		Scale:              scaleIn(st, t, m.SettlementCurrency),
		MinPrice:           m.MinPrice,
		MaxPrice:           m.MaxPrice,
		MakerFeeBps:        m.MakerFeeBps,
		TakerFeeBps:        m.TakerFeeBps,
		ClosesAt:           m.ClosesAt,
		HaltReason:         m.HaltReason,
		CreatedAt:          m.CreatedAt,
	}
}

// lookupMarket resolves a symbol or a market id, inside the authed tenant, per the contract's
// "symbol or market id" rule.
func (e *endpoints) lookupMarket(t engine.TenantID, ref string) (marketInfo, bool, error) {
	got, err := e.endpointReads().LookupMarket(LookupMarketReq{Tenant: t, Ref: ref})
	return got.Info, got.Found, err
}

// marketBody is the contract's market object. metadata is echoed at creation and empty
// elsewhere until the projection stores it (the engine deliberately forgets it).
type marketBody struct {
	ID                 string            `json:"id"`
	Symbol             string            `json:"symbol"`
	Kind               string            `json:"kind"`
	Status             string            `json:"status"`
	TickSize           string            `json:"tick_size"`
	LotSize            string            `json:"lot_size"`
	MinPrice           string            `json:"min_price"`
	MaxPrice           string            `json:"max_price"`
	SettlementCurrency string            `json:"settlement_currency"`
	BaseCurrency       string            `json:"base_currency,omitempty"`
	MakerFeeBps        int32             `json:"maker_fee_bps"`
	TakerFeeBps        int32             `json:"taker_fee_bps"`
	ClosesAt           string            `json:"closes_at,omitempty"`
	HaltReason         string            `json:"halt_reason,omitempty"`
	CreatedAt          string            `json:"created_at"`
	Metadata           map[string]string `json:"metadata"`
}

func marketBodyOf(info marketInfo, createdAt int64, metadata map[string]string) marketBody {
	if metadata == nil {
		metadata = map[string]string{}
	}
	return marketBody{
		ID:                 string(info.ID),
		Symbol:             info.Symbol,
		Kind:               info.Kind.String(),
		Status:             info.Status.String(),
		TickSize:           FormatPrice(info.TickSize, info.Scale),
		LotSize:            FormatQty(info.LotSize, info.QtyScale),
		MinPrice:           FormatPrice(info.MinPrice, info.Scale),
		MaxPrice:           FormatPrice(info.MaxPrice, info.Scale),
		SettlementCurrency: string(info.SettlementCurrency),
		BaseCurrency:       string(info.BaseCurrency),
		MakerFeeBps:        info.MakerFeeBps,
		TakerFeeBps:        info.TakerFeeBps,
		ClosesAt:           rfc3339OrEmpty(info.ClosesAt),
		HaltReason:         info.HaltReason,
		CreatedAt:          rfc3339(createdAt),
		Metadata:           metadata,
	}
}

// rfc3339OrEmpty renders a nanosecond timestamp, or nothing for the zero a field like
// closes_at uses to mean "not set".
func rfc3339OrEmpty(ns int64) string {
	if ns == 0 {
		return ""
	}
	return rfc3339(ns)
}

type createMarketRequest struct {
	Symbol             string            `json:"symbol"`
	Kind               string            `json:"kind"`
	TickSize           string            `json:"tick_size"`
	SettlementCurrency string            `json:"settlement_currency"`
	BaseCurrency       string            `json:"base_currency"`
	LotSize            string            `json:"lot_size"`
	MinPrice           string            `json:"min_price"`
	MaxPrice           string            `json:"max_price"`
	MakerFeeBps        int32             `json:"maker_fee_bps"`
	TakerFeeBps        int32             `json:"taker_fee_bps"`
	ClosesAt           string            `json:"closes_at"`
	Status             string            `json:"status"`
	Metadata           map[string]string `json:"metadata"`
}

func (e *endpoints) createMarket(w http.ResponseWriter, r *http.Request) {
	var req createMarketRequest
	raw, ok := decode(w, r, &req)
	if !ok {
		return
	}
	var closesAt int64
	if req.ClosesAt != "" {
		ts, err := time.Parse(time.RFC3339, req.ClosesAt)
		if err != nil {
			WriteError(w, r, errors.New(errors.CodeInvalidRequest,
				"closes_at must be an RFC 3339 timestamp").WithParam("closes_at"))
			return
		}
		closesAt = ts.UnixNano()
	}
	if len(req.Metadata) > 16 {
		WriteError(w, r, errors.New(errors.CodeInvalidRequest,
			"metadata holds up to 16 key/value pairs").WithParam("metadata"))
		return
	}
	if req.SettlementCurrency == "" {
		WriteError(w, r, errors.New(errors.CodeInvalidRequest,
			"settlement_currency is required").WithParam("settlement_currency"))
		return
	}
	// The edge rule from docs/DECISIONS.md 2026-08-06: an unconfigured currency never reaches
	// the log. The scale is the tenant's own configuration, resolved before anything is parsed.
	scale, configured, err := e.currencyScale(tenantOf(r), engine.CurrencyCode(req.SettlementCurrency))
	if err != nil {
		WriteError(w, r, err)
		return
	}
	if !configured {
		WriteError(w, r, notConfigured(req.SettlementCurrency, "settlement_currency"))
		return
	}
	if req.BaseCurrency != "" {
		// The same edge rule, for the pair leg: an unconfigured currency never reaches the
		// log. This closes docs/KNOWN-ISSUES.md issue 14.
		if _, baseConfigured, berr := e.currencyScale(tenantOf(r), engine.CurrencyCode(req.BaseCurrency)); berr != nil {
			WriteError(w, r, berr)
			return
		} else if !baseConfigured {
			WriteError(w, r, notConfigured(req.BaseCurrency, "base_currency"))
			return
		}
	}

	tick, err := ParsePrice(req.TickSize, scale, "tick_size")
	if err != nil {
		WriteError(w, r, err)
		return
	}
	lotStr := req.LotSize
	if lotStr == "" {
		lotStr = "1" // the contract's default
	}
	lot, qtyScale, err := ParseLot(lotStr, "lot_size")
	if err != nil {
		WriteError(w, r, err)
		return
	}

	kind := parseMarketKind(req.Kind) // invalid passes through: the engine names the rule
	if kind == engine.MarketKindPair && req.BaseCurrency != "" {
		// KNOWN-ISSUES 13: the asset leg of a pair fill transfers lot units into a balance
		// denominated in the base currency's minor units, so the two grids must be the same
		// grid. Refusing here costs nothing at runtime and matches how every other scale rule
		// is enforced, once, at the edge.
		baseScale, _, berr := e.currencyScale(tenantOf(r), engine.CurrencyCode(req.BaseCurrency))
		if berr != nil {
			WriteError(w, r, berr)
			return
		}
		if qtyScale != baseScale {
			WriteError(w, r, errors.New(errors.CodeInvalidRequest,
				"a pair market's lot_size must carry exactly the base currency's %d decimals, "+
					"so a fill moves whole minor units of the asset", baseScale).WithParam("lot_size"))
			return
		}
	}
	minStr, maxStr := req.MinPrice, req.MaxPrice
	if kind == engine.MarketKindBinary {
		// The contract's defaults are binary's: floor 0, ceiling 1. Other kinds must say.
		if minStr == "" {
			minStr = "0"
		}
		if maxStr == "" {
			maxStr = "1"
		}
	}
	var minPrice, maxPrice engine.Price
	if minStr != "" {
		if minPrice, err = ParsePrice(minStr, scale, "min_price"); err != nil {
			WriteError(w, r, err)
			return
		}
	}
	if maxStr != "" {
		if maxPrice, err = ParsePrice(maxStr, scale, "max_price"); err != nil {
			WriteError(w, r, err)
			return
		}
	}

	status := engine.MarketStatusOpen
	switch req.Status {
	case "", "open":
	case "draft":
		status = engine.MarketStatusDraft
	default:
		status = engine.MarketStatusInvalid // the engine answers with the allowed values
	}

	id := engine.MarketID(newID("mkt"))
	events, err := e.submit(w, r, raw, engine.Command{
		Tenant: tenantOf(r),
		Body: engine.CreateMarket{
			Market:             id,
			Symbol:             req.Symbol,
			MarketKd:           kind,
			Status:             status,
			SettlementCurrency: engine.CurrencyCode(req.SettlementCurrency),
			BaseCurrency:       engine.CurrencyCode(req.BaseCurrency),
			TickSize:           tick,
			LotSize:            lot,
			QtyScale:           qtyScale,
			MinPrice:           minPrice,
			MaxPrice:           maxPrice,
			MakerFeeBps:        req.MakerFeeBps,
			TakerFeeBps:        req.TakerFeeBps,
			ClosesAt:           closesAt,
			Metadata:           req.Metadata,
		},
	})
	if err != nil {
		WriteError(w, r, err)
		return
	}

	for _, ev := range events {
		if created, ok := ev.Body.(engine.MarketCreated); ok {
			info := marketInfo{
				ID: created.Market, Symbol: created.Symbol, Kind: created.MarketKd,
				Status: created.Status, SettlementCurrency: created.SettlementCurrency,
				TickSize: created.TickSize, LotSize: created.LotSize, QtyScale: created.QtyScale,
				Scale:    scale,
				MinPrice: created.MinPrice, MaxPrice: created.MaxPrice,
				MakerFeeBps: created.MakerFeeBps, TakerFeeBps: created.TakerFeeBps,
				ClosesAt: created.ClosesAt,
			}
			info.BaseCurrency = engine.CurrencyCode(req.BaseCurrency)
			WriteJSON(w, http.StatusCreated, marketBodyOf(info, ev.At, created.Metadata))
			return
		}
	}
	WriteError(w, r, errors.New(errors.CodeInternal, "the engine emitted no market"))
}

func parseMarketKind(s string) engine.MarketKind {
	switch s {
	case "binary":
		return engine.MarketKindBinary
	case "scalar":
		return engine.MarketKindScalar
	case "pair":
		return engine.MarketKindPair
	}
	return engine.MarketKindInvalid
}

type createAccountRequest struct {
	Reference   string            `json:"reference"`
	DisplayName string            `json:"display_name"`
	Metadata    map[string]string `json:"metadata"`
}

func (e *endpoints) createAccount(w http.ResponseWriter, r *http.Request) {
	var req createAccountRequest
	raw, ok := decode(w, r, &req)
	if !ok {
		return
	}
	if req.DisplayName != "" {
		notImplementedField(w, r, "display_name")
		return
	}
	if req.Metadata != nil {
		notImplementedField(w, r, "metadata")
		return
	}

	events, err := e.submit(w, r, raw, engine.Command{
		Tenant: tenantOf(r),
		Body:   engine.CreateAccount{Account: engine.AccountID(newID("acc")), Reference: req.Reference},
	})
	if err != nil {
		WriteError(w, r, err)
		return
	}
	// The response is a pure function of the events, id included: a replayed request minted a
	// fresh id above, and the stored events carry the one that counts.
	for _, ev := range events {
		if created, ok := ev.Body.(engine.AccountCreated); ok {
			WriteJSON(w, http.StatusCreated, struct {
				ID        string `json:"id"`
				Reference string `json:"reference"`
				CreatedAt string `json:"created_at"`
			}{string(created.Account), created.Reference, rfc3339(ev.At)})
			return
		}
	}
	WriteError(w, r, errors.New(errors.CodeInternal, "the engine emitted no account"))
}

type creditRequest struct {
	Currency string `json:"currency"`
	Amount   string `json:"amount"`
	Reason   string `json:"reason"`
}

// creditCeiling caps a single credit, and a credit added to an account's current balance, well
// short of the int64 range that scaled currency amounts live in. It exists to keep arithmetic
// paths elsewhere (fees, holds, transfers) from having to reason about values near overflow: see
// docs/KNOWN-ISSUES.md issue 6.
const creditCeiling engine.Amount = math.MaxInt64 / 4

func (e *endpoints) credit(w http.ResponseWriter, r *http.Request) {
	var req creditRequest
	raw, ok := decode(w, r, &req)
	if !ok {
		return
	}
	if req.Currency == "" {
		WriteError(w, r, errors.New(errors.CodeInvalidRequest,
			"currency is required").WithParam("currency"))
		return
	}
	// Same edge rule as market creation: the amount of an unconfigured currency is refused
	// before it is parsed, and long before it is journaled.
	scale, configured, err := e.currencyScale(tenantOf(r), engine.CurrencyCode(req.Currency))
	if err != nil {
		WriteError(w, r, err)
		return
	}
	if !configured {
		WriteError(w, r, notConfigured(req.Currency, "currency"))
		return
	}
	amount, err := ParseAmount(req.Amount, scale, "amount")
	if err != nil {
		WriteError(w, r, err)
		return
	}

	account := engine.AccountID(chi.URLParam(r, "id"))

	// A sanity ceiling on credits belongs here, where the tenant's plan is known, not in the
	// engine (KNOWN-ISSUES.md issue 6). A credit whose amount, or whose amount plus the
	// account's current balance in this currency, would exceed the ceiling is refused before
	// it ever reaches the journal: nothing downstream has to keep behaving at that scale.
	if amount > creditCeiling {
		WriteError(w, r, errors.New(errors.CodeInvalidRequest,
			"amount exceeds the maximum allowed credit").WithParam("amount"))
		return
	}
	if amount > 0 {
		bal, err := e.endpointReads().CashBalance(CashBalanceReq{
			Tenant: tenantOf(r), Account: account, Currency: engine.CurrencyCode(req.Currency),
		})
		if err != nil {
			WriteError(w, r, err)
			return
		}
		if bal.Total > creditCeiling-amount {
			WriteError(w, r, errors.New(errors.CodeInvalidRequest,
				"amount would push the balance over the maximum allowed").WithParam("amount"))
			return
		}
	}

	events, err := e.submit(w, r, raw, engine.Command{
		Tenant: tenantOf(r),
		Body: engine.Credit{
			Account:  account,
			Currency: engine.CurrencyCode(req.Currency),
			Amount:   amount,
			Reason:   req.Reason,
		},
	})
	if err != nil {
		WriteError(w, r, err)
		return
	}

	changed, ok := firstBalanceChanged(events)
	if !ok {
		WriteError(w, r, errors.New(errors.CodeInternal, "the engine emitted no balance change"))
		return
	}
	WriteJSON(w, http.StatusCreated, struct {
		Account   string      `json:"account"`
		Currency  string      `json:"currency"`
		Amount    string      `json:"amount"`
		Reason    string      `json:"reason,omitempty"`
		Balance   balanceBody `json:"balance"`
		CreatedAt string      `json:"created_at"`
	}{
		Account:   string(account),
		Currency:  req.Currency,
		Amount:    FormatAmount(changed.TotalDelta, scale),
		Reason:    req.Reason,
		Balance:   balanceBodyOf(req.Currency, changed.Total, changed.Held, scale),
		CreatedAt: rfc3339(events[0].At),
	})
}

func firstBalanceChanged(events []engine.Event) (engine.BalanceChanged, bool) {
	for _, ev := range events {
		if b, ok := ev.Body.(engine.BalanceChanged); ok {
			return b, true
		}
	}
	return engine.BalanceChanged{}, false
}

type balanceBody struct {
	Currency  string `json:"currency"`
	Total     string `json:"total"`
	Held      string `json:"held"`
	Available string `json:"available"`
}

func balanceBodyOf(currency string, total, held engine.Amount, scale uint8) balanceBody {
	return balanceBody{
		Currency:  currency,
		Total:     FormatAmount(total, scale),
		Held:      FormatAmount(held, scale),
		Available: FormatAmount(total-held, scale),
	}
}

func (e *endpoints) balances(w http.ResponseWriter, r *http.Request) {
	tenant := tenantOf(r)
	account := engine.AccountID(chi.URLParam(r, "id"))

	got, err := e.endpointReads().Balances(BalancesReq{Tenant: tenant, Account: account})
	if err != nil {
		WriteError(w, r, err)
		return
	}
	var rows []balanceBody
	for _, b := range got.Rows {
		rows = append(rows, balanceBodyOf(string(b.Currency), b.Total, b.Held, b.Scale))
	}
	if !got.Found {
		WriteError(w, r, errors.New(errors.CodeNotFound,
			"no such account: %s", account).WithParam("account"))
		return
	}
	if rows == nil {
		rows = []balanceBody{}
	}
	WriteJSON(w, http.StatusOK, struct {
		Account  string        `json:"account"`
		Balances []balanceBody `json:"balances"`
	}{string(account), rows})
}

type placeOrderRequest struct {
	Market              string `json:"market"`
	Side                string `json:"side"`
	Type                string `json:"type"`
	Price               string `json:"price"`
	Qty                 string `json:"qty"`
	TimeInForce         string `json:"time_in_force"`
	PostOnly            bool   `json:"post_only"`
	ReduceOnly          bool   `json:"reduce_only"`
	ClientOrderID       string `json:"client_order_id"`
	ExpiresAt           string `json:"expires_at"`
	SelfTradePrevention string `json:"self_trade_prevention"`
	MaxSlippageBps      int32  `json:"max_slippage_bps"`
}

type fillBody struct {
	ID        string `json:"id"`
	Price     string `json:"price"`
	Qty       string `json:"qty"`
	Liquidity string `json:"liquidity"`
}

type orderBody struct {
	ID            string `json:"id"`
	ClientOrderID string `json:"client_order_id,omitempty"`
	Account       string `json:"account"`
	Market        string `json:"market"`
	Side          string `json:"side"`
	Type          string `json:"type"`
	Price         string `json:"price,omitempty"`
	Qty           string `json:"qty"`
	FilledQty     string `json:"filled_qty"`
	RemainingQty  string `json:"remaining_qty"`
	AvgFillPrice  string `json:"avg_fill_price,omitempty"`
	Status        string `json:"status"`
	TimeInForce   string `json:"time_in_force"`
	FeesPaid      string `json:"fees_paid"`
	// Seq is the placement ack's event sequence. Read endpoints omit it: a read consumes no
	// sequence and the engine does not store an order's last one (docs/GAPS.md).
	Seq       uint64     `json:"seq,omitempty"`
	ExpiresAt string     `json:"expires_at,omitempty"`
	CreatedAt string     `json:"created_at"`
	Fills     []fillBody `json:"fills"`
}

func (e *endpoints) placeOrder(w http.ResponseWriter, r *http.Request) {
	account := engine.AccountID(r.Header.Get("Clobber-Account"))
	if account == "" {
		WriteError(w, r, errors.New(errors.CodeAccountRequired,
			"Order endpoints require the Clobber-Account header naming the account that trades."))
		return
	}
	var req placeOrderRequest
	raw, ok := decode(w, r, &req)
	if !ok {
		return
	}
	body, info, err := e.parsePlaceOrder(tenantOf(r), account, req)
	if err != nil {
		WriteError(w, r, err)
		return
	}

	events, err := e.submit(w, r, raw, engine.Command{Tenant: tenantOf(r), Body: body})
	if err != nil {
		WriteError(w, r, err)
		return
	}

	ack, err := orderBodyOf(info, info.Scale, events)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	// The ack echoes the expiry the engine accepted. It comes from the request rather than the
	// events because the accepted event does not carry it, and an idempotent replay re-renders
	// from the identical request, so the echo is stable.
	ack.ExpiresAt = rfc3339OrEmpty(body.ExpiresAt)
	if body.OrderTp == engine.OrderTypeLimit {
		ack.Price = FormatPrice(body.Price, info.Scale)
	}
	WriteJSON(w, http.StatusCreated, ack)
}

// parsePlaceOrder turns one request entry into the engine command, resolving the market and
// converting every decimal exactly once. It is shared by the single order endpoint and the
// batch, which is why it returns errors instead of writing them.
func (e *endpoints) parsePlaceOrder(tenant engine.TenantID, account engine.AccountID, req placeOrderRequest) (engine.PlaceOrder, marketInfo, error) {
	var zero engine.PlaceOrder
	// Enum spellings are checked here because the engine's zero values mean "apply the
	// default", which must never be what a typo gets.
	side, ok := parseSide(req.Side)
	if !ok {
		return zero, marketInfo{}, errors.New(errors.CodeInvalidRequest,
			"side must be buy or sell").WithParam("side")
	}
	orderType, ok := parseOrderType(req.Type)
	if !ok {
		return zero, marketInfo{}, errors.New(errors.CodeInvalidRequest,
			"type must be limit or market").WithParam("type")
	}
	tif, ok := parseTIF(req.TimeInForce)
	if !ok {
		return zero, marketInfo{}, errors.New(errors.CodeInvalidRequest,
			"time_in_force must be gtc, ioc, fok or day").WithParam("time_in_force")
	}
	stp, ok := parseSTP(req.SelfTradePrevention)
	if !ok {
		return zero, marketInfo{}, errors.New(errors.CodeInvalidRequest,
			"self_trade_prevention must be cancel_maker, cancel_taker or decrement").
			WithParam("self_trade_prevention")
	}
	var expiresAt int64
	if req.ExpiresAt != "" {
		ts, err := time.Parse(time.RFC3339, req.ExpiresAt)
		if err != nil {
			return zero, marketInfo{}, errors.New(errors.CodeInvalidRequest,
				"expires_at must be an RFC 3339 timestamp").WithParam("expires_at")
		}
		expiresAt = ts.UnixNano()
	}

	info, foundMarket, err := e.lookupMarket(tenant, req.Market)
	if err != nil {
		return zero, marketInfo{}, err
	}
	if !foundMarket {
		return zero, marketInfo{}, errors.New(errors.CodeNotFound,
			"no such market: %s", req.Market).WithParam("market")
	}

	var price engine.Price
	if orderType == engine.OrderTypeLimit {
		if req.Price == "" {
			return zero, marketInfo{}, errors.New(errors.CodeInvalidRequest,
				"price is required for a limit order").WithParam("price")
		}
		if price, err = ParsePrice(req.Price, info.Scale, "price"); err != nil {
			return zero, marketInfo{}, err
		}
	} else if req.Price != "" {
		return zero, marketInfo{}, errors.New(errors.CodeInvalidRequest,
			"a market order takes no price").WithParam("price")
	}
	if req.Qty == "" {
		return zero, marketInfo{}, errors.New(errors.CodeInvalidRequest,
			"qty is required").WithParam("qty")
	}
	qty, err := ParseQty(req.Qty, info.QtyScale, "qty")
	if err != nil {
		return zero, marketInfo{}, err
	}

	return engine.PlaceOrder{
		Order:          engine.OrderID(newID("ord")),
		Account:        account,
		Market:         info.ID,
		Side:           side,
		OrderTp:        orderType,
		Price:          price,
		Qty:            qty,
		TIF:            tif,
		PostOnly:       req.PostOnly,
		ReduceOnly:     req.ReduceOnly,
		STP:            stp,
		ClientOrderID:  req.ClientOrderID,
		ExpiresAt:      expiresAt,
		MaxSlippageBps: req.MaxSlippageBps,
	}, info, nil
}

// orderBodyOf builds the ack from the events the command produced, never from a later read:
// another command may already have touched the order by the time the response is serialised, and
// the contract's promise is that the ack reflects entry, not the future. The order id comes from
// the OrderAccepted event, not from the caller: on an idempotent replay the stored events carry
// the original id, and the response must too.
func orderBodyOf(info marketInfo, scale uint8, events []engine.Event) (orderBody, error) {
	var (
		id          engine.OrderID
		accepted    engine.OrderAccepted
		hasAccepted bool
		seq         uint64
		at          int64
		fills       []fillBody
		feesPaid    engine.Amount
		notional    engine.Amount
		filled      engine.Qty
	)
	// One command places one order, so the events hold exactly one OrderAccepted; it names the
	// order whose fills belong in the ack (a cross also fills the maker, whose events these are
	// not).
	for _, ev := range events {
		if b, ok := ev.Body.(engine.OrderAccepted); ok {
			id, accepted, hasAccepted, seq, at = b.Order, b, true, ev.Seq, ev.At
			break
		}
	}
	if !hasAccepted {
		return orderBody{}, errors.New(errors.CodeInternal, "the engine emitted no order ack")
	}
	for _, ev := range events {
		switch b := ev.Body.(type) {
		case engine.Fill:
			if b.Order != id {
				continue
			}
			fills = append(fills, fillBody{
				ID:        b.Fill,
				Price:     FormatPrice(b.Price, scale),
				Qty:       FormatQty(b.Qty, info.QtyScale),
				Liquidity: b.Liquidity.String(),
			})
			feesPaid += b.Fee
			n, err := engine.Notional(b.Price, b.Qty, info.QtyScale)
			if err != nil {
				return orderBody{}, errors.New(errors.CodeInternal, "unrepresentable fill notional")
			}
			notional += n
			filled += b.Qty
		}
	}
	if fills == nil {
		fills = []fillBody{}
	}

	remaining := engine.Qty(0)
	if !accepted.Status.Terminal() {
		remaining = accepted.Qty - accepted.FilledQty
	}
	body := orderBody{
		ID:            string(id),
		ClientOrderID: accepted.ClientOrderID,
		Account:       string(accepted.Account),
		Market:        info.Symbol,
		Side:          accepted.Side.String(),
		Type:          accepted.OrderTp.String(),
		Qty:           FormatQty(accepted.Qty, info.QtyScale),
		FilledQty:     FormatQty(accepted.FilledQty, info.QtyScale),
		RemainingQty:  FormatQty(remaining, info.QtyScale),
		Status:        accepted.Status.String(),
		TimeInForce:   accepted.TIF.String(),
		FeesPaid:      FormatAmount(feesPaid, scale),
		Seq:           seq,
		CreatedAt:     rfc3339(at),
		Fills:         fills,
	}
	if filled > 0 {
		// Two decimals beyond the currency scale, the engine's own avg_fill_price convention
		// (engine.Order.AvgFillPrice): the average of on-grid prices is usually off the grid.
		const extraDecimals = 2
		mult := int64(1)
		for i := 0; i < int(info.QtyScale)+extraDecimals; i++ {
			mult *= 10
		}
		avg, err := engine.MulDivRound(notional, engine.Amount(mult), uint64(filled))
		if err != nil {
			return orderBody{}, errors.New(errors.CodeInternal, "unrepresentable average fill price")
		}
		body.AvgFillPrice = FormatScaled(int64(avg), scale+extraDecimals)
	}
	return body, nil
}

func parseSide(s string) (engine.Side, bool) {
	switch s {
	case "buy":
		return engine.SideBuy, true
	case "sell":
		return engine.SideSell, true
	}
	return engine.SideInvalid, false
}

func parseOrderType(s string) (engine.OrderType, bool) {
	switch s {
	case "limit":
		return engine.OrderTypeLimit, true
	case "market":
		return engine.OrderTypeMarket, true
	}
	return engine.OrderTypeInvalid, false
}

func parseTIF(s string) (engine.TimeInForce, bool) {
	switch s {
	case "":
		return engine.TIFGTC, true // the contract's default
	case "gtc":
		return engine.TIFGTC, true
	case "ioc":
		return engine.TIFIOC, true
	case "fok":
		return engine.TIFFOK, true
	case "day":
		return engine.TIFDay, true // the engine answers not_implemented
	}
	return engine.TIFInvalid, false
}

func parseSTP(s string) (engine.SelfTradePrevention, bool) {
	switch s {
	case "", "cancel_maker":
		return engine.STPCancelMaker, true // the contract's default
	case "cancel_taker":
		return engine.STPCancelTaker, true
	case "decrement":
		return engine.STPDecrement, true
	}
	return engine.STPInvalid, false
}

type resolveRequest struct {
	Outcome       string `json:"outcome"`
	EvidenceURL   string `json:"evidence_url"`
	CancelResting *bool  `json:"cancel_resting"`
}

func (e *endpoints) resolveMarket(w http.ResponseWriter, r *http.Request) {
	var req resolveRequest
	raw, ok := decode(w, r, &req)
	if !ok {
		return
	}

	info, found, err := e.lookupMarket(tenantOf(r), chi.URLParam(r, "symbol"))
	if err != nil {
		WriteError(w, r, err)
		return
	}
	if !found {
		WriteError(w, r, errors.New(errors.CodeNotFound,
			"no such market: %s", chi.URLParam(r, "symbol")).WithParam("market"))
		return
	}
	scale := info.Scale

	var outcome engine.Outcome
	switch req.Outcome {
	case "yes":
		outcome = engine.Outcome{Kind: engine.OutcomeYes}
	case "no":
		outcome = engine.Outcome{Kind: engine.OutcomeNo}
	case "void":
		outcome = engine.Outcome{Kind: engine.OutcomeVoid}
	default:
		// The contract: for scalar, a decimal inside the market's range. The engine judges the
		// range and the grid; here it only has to be a decimal at all.
		value, perr := ParsePrice(req.Outcome, scale, "outcome")
		if perr != nil {
			WriteError(w, r, errors.New(errors.CodeInvalidRequest,
				"outcome must be yes, no, void or a decimal value").WithParam("outcome"))
			return
		}
		outcome = engine.Outcome{Kind: engine.OutcomeScalar, Value: value}
	}

	cancelResting := true // the contract's default
	if req.CancelResting != nil {
		cancelResting = *req.CancelResting
	}

	if _, err := e.submit(w, r, raw, engine.Command{
		Tenant: tenantOf(r),
		Body: engine.ResolveMarket{
			Market:        info.ID,
			Outcome:       outcome,
			CancelResting: cancelResting,
			EvidenceURL:   req.EvidenceURL,
		},
	}); err != nil {
		WriteError(w, r, err)
		return
	}

	// Success means the settlement ran to completion: the market object comes back settled. The
	// contract shows no response body for resolve, so the market object is the reading; it is
	// what every other market endpoint answers with. Every field below is immutable market
	// configuration or the settled status itself, so an idempotent replay serialises the same
	// bytes without consulting anything that could have moved.
	info.Status = engine.MarketStatusSettled
	WriteJSON(w, http.StatusOK, marketBodyOf(info, info.CreatedAt, nil))
}

// The currencies endpoints, per docs/DECISIONS.md 2026-08-06 and its same-day correction: a
// currency is a code plus an immutable scale, sandbox and production tenants start with zero of
// them, and there is no DELETE and no PATCH. Configuration is a journaled command like every
// other mutation, so Idempotency-Key works uniformly and replay, snapshots and migration carry
// the records for free.

type createCurrencyRequest struct {
	Code string `json:"code"`
	// Scale is a pointer because zero is a legal value (a whole-unit currency like GEMS) and a
	// missing field must not silently mean it.
	Scale *int   `json:"scale"`
	Name  string `json:"name"`
}

type currencyBody struct {
	Code      string `json:"code"`
	Scale     int    `json:"scale"`
	Name      string `json:"name,omitempty"`
	CreatedAt string `json:"created_at"`
}

// maxCurrencyNameLen bounds the optional display name. The contract does not name a limit, but a
// name is journaled tenant state and an unbounded string field in the log is a mistake waiting
// for a customer to make; recorded as a shape decision, same spirit as the metadata cap.
const maxCurrencyNameLen = 128

func (e *endpoints) createCurrency(w http.ResponseWriter, r *http.Request) {
	var req createCurrencyRequest
	raw, ok := decode(w, r, &req)
	if !ok {
		return
	}
	// The engine owns the code and scale rules; the gateway checks only what the wire shape
	// forces it to: presence and integer range, because the command's field is a uint8 and a
	// missing or negative JSON number has to be refused before the cast.
	if req.Scale == nil || *req.Scale < 0 || *req.Scale > 8 {
		WriteError(w, r, errors.New(errors.CodeInvalidRequest,
			"scale must be an integer between 0 and 8").WithParam("scale"))
		return
	}
	if len(req.Name) > maxCurrencyNameLen {
		WriteError(w, r, errors.New(errors.CodeInvalidRequest,
			"name holds up to %d characters", maxCurrencyNameLen).WithParam("name"))
		return
	}

	events, err := e.submit(w, r, raw, engine.Command{
		Tenant: tenantOf(r),
		Body: engine.ConfigureCurrency{
			Code:  engine.CurrencyCode(req.Code),
			Scale: uint8(*req.Scale),
			Name:  req.Name,
		},
	})
	if err != nil {
		WriteError(w, r, err)
		return
	}
	for _, ev := range events {
		if c, ok := ev.Body.(engine.CurrencyConfigured); ok {
			WriteJSON(w, http.StatusCreated, currencyBody{
				Code:      string(c.Code),
				Scale:     int(c.Scale),
				Name:      c.Name,
				CreatedAt: rfc3339(ev.At),
			})
			return
		}
	}
	WriteError(w, r, errors.New(errors.CodeInternal, "the engine emitted no currency"))
}

func (e *endpoints) listCurrencies(w http.ResponseWriter, r *http.Request) {
	tenant := tenantOf(r)
	got, err := e.endpointReads().ListCurrencies(ListCurrenciesReq{Tenant: tenant})
	if err != nil {
		WriteError(w, r, err)
		return
	}
	rows := []currencyBody{}
	for _, c := range got.Currencies {
		rows = append(rows, currencyBody{
			Code:      string(c.Code),
			Scale:     int(c.Scale),
			Name:      c.Name,
			CreatedAt: rfc3339(c.CreatedAt),
		})
	}
	WriteJSON(w, http.StatusOK, listEnvelope[currencyBody]{Data: rows})
}
