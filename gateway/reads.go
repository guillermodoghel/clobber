package gateway

import (
	"fmt"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/errors"
)

// The remaining M1 REST surface: market reads, the book snapshot, order reads, cancel, and market
// updates. Every handler keeps the two rules the write endpoints established: the tenant comes
// from AuthedKey and from nothing else, and ids resolve inside that tenant or answer not_found.
// Engine state is only ever reached through the typed reads of reads_wire.go (MarketOrderReads):
// a handler builds a request from what it already parsed, gets plain values back and formats
// after, and nothing it holds ever pointed into the engine.

// listEnvelope is the contract's list shape, as the fills example shows it: a data array plus
// next_cursor when more rows exist.
type listEnvelope[T any] struct {
	Data       []T    `json:"data"`
	NextCursor string `json:"next_cursor,omitempty"`
}

// GET /v1/markets. Filters per the contract: status, kind, symbol_prefix. Listed in symbol order,
// which is the stable total order pagination needs (the contract says "newest first"; created_at
// can tie inside one command batch and would not survive as a cursor key, recorded as a
// deviation).
func (e *endpoints) listMarkets(w http.ResponseWriter, r *http.Request) {
	limit, err := parseLimit(r)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	cursorKey, err := parseCursor(r)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	q := r.URL.Query()
	var statusFilter engine.MarketStatus
	if s := q.Get("status"); s != "" {
		st, ok := parseMarketStatus(s)
		if !ok {
			WriteError(w, r, errors.New(errors.CodeInvalidRequest,
				"status must be draft, open, halted, closed, resolved or settled").WithParam("status"))
			return
		}
		statusFilter = st
	}
	var kindFilter engine.MarketKind
	if k := q.Get("kind"); k != "" {
		if kindFilter = parseMarketKind(k); kindFilter == engine.MarketKindInvalid {
			WriteError(w, r, errors.New(errors.CodeInvalidRequest,
				"kind must be binary, scalar or pair").WithParam("kind"))
			return
		}
	}
	prefix := q.Get("symbol_prefix")

	listed, err := e.reads().ListMarkets(ListMarketsReq{
		Tenant: tenantOf(r), Status: statusFilter, Kind: kindFilter, SymbolPrefix: prefix,
	})
	if err != nil {
		WriteError(w, r, err)
		return
	}

	page, next := paginate(listed.Markets, func(i marketInfo) string { return i.Symbol }, cursorKey, limit)
	out := listEnvelope[marketBody]{Data: []marketBody{}, NextCursor: next}
	for _, info := range page {
		out.Data = append(out.Data, marketBodyOf(info, info.CreatedAt, nil))
	}
	WriteJSON(w, http.StatusOK, out)
}

// marketDetailBody is the market object plus the top of book the contract's GET detail promises.
// last_price and volume_24h come from the trades projection; on a cell without one, or while the
// history store is unreachable, they are omitted rather than guessed at: the book fields come
// from the engine and stay authoritative either way.
type marketDetailBody struct {
	marketBody
	BestBid   string `json:"best_bid,omitempty"`
	BestAsk   string `json:"best_ask,omitempty"`
	LastPrice string `json:"last_price,omitempty"`
	Volume24h string `json:"volume_24h,omitempty"`
}

// GET /v1/markets/{symbol}, by symbol or id.
func (e *endpoints) getMarket(w http.ResponseWriter, r *http.Request) {
	ref := chi.URLParam(r, "symbol")
	det, err := e.reads().MarketDetail(MarketDetailReq{Tenant: tenantOf(r), Ref: ref})
	if err != nil {
		WriteError(w, r, err)
		return
	}
	if !det.Found {
		WriteError(w, r, errors.New(errors.CodeNotFound,
			"no such market: %s", ref).WithParam("market"))
		return
	}
	info := det.Info
	scale := info.Scale
	body := marketDetailBody{marketBody: marketBodyOf(info, info.CreatedAt, nil)}
	if det.HasBid {
		body.BestBid = FormatPrice(det.BestBid, scale)
	}
	if det.HasAsk {
		body.BestAsk = FormatPrice(det.BestAsk, scale)
	}
	if e.history != nil {
		since := time.Now().Add(-24 * time.Hour).UnixNano()
		if stats, err := e.history.MarketStats(r.Context(), tenantOf(r), info.ID, since); err == nil {
			if stats.HasLast {
				body.LastPrice = FormatPrice(stats.LastPrice, scale)
			}
			body.Volume24h = FormatQty(stats.Volume24h, info.QtyScale)
		}
	}
	WriteJSON(w, http.StatusOK, body)
}

// Book depth per the contract: default 20 levels per side, max 500.
const (
	bookDepthDefault = 20
	bookDepthMax     = 500
)

func parseDepth(r *http.Request) (int, error) {
	raw := r.URL.Query().Get("depth")
	if raw == "" {
		return bookDepthDefault, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return 0, errors.New(errors.CodeInvalidRequest,
			"depth must be a positive integer, at most %d", bookDepthMax).WithParam("depth")
	}
	if n > bookDepthMax {
		n = bookDepthMax
	}
	return n, nil
}

// bookLevelBody is one aggregated price level as the contract renders it: a two element array of
// decimal strings, price then size.
type bookLevelBody [2]string

// GET /v1/markets/{symbol}/book: a point-in-time snapshot aggregated by level, with the market's
// event seq as the anchor a feed subscriber resyncs from.
func (e *endpoints) getBook(w http.ResponseWriter, r *http.Request) {
	depth, err := parseDepth(r)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	ref := chi.URLParam(r, "symbol")
	book, err := e.reads().BookSnapshot(BookSnapshotReq{Tenant: tenantOf(r), Ref: ref, Depth: depth})
	if err != nil {
		WriteError(w, r, err)
		return
	}
	if !book.Found {
		WriteError(w, r, errors.New(errors.CodeNotFound,
			"no such market: %s", ref).WithParam("market"))
		return
	}
	render := func(levels []engine.Level) []bookLevelBody {
		out := make([]bookLevelBody, 0, len(levels))
		for _, l := range levels {
			out = append(out, bookLevelBody{FormatPrice(l.Price, book.Scale), FormatQty(l.Size, book.QtyScale)})
		}
		return out
	}
	WriteJSON(w, http.StatusOK, struct {
		Symbol string          `json:"symbol"`
		Seq    uint64          `json:"seq"`
		Bids   []bookLevelBody `json:"bids"`
		Asks   []bookLevelBody `json:"asks"`
		AsOf   string          `json:"as_of"`
	}{book.Symbol, book.Seq, render(book.Bids), render(book.Asks), rfc3339(time.Now().UnixNano())})
}

// orderSnap is the copy of an order a handler keeps past the read closure: plain values only,
// formatted after.
type orderSnap struct {
	ID            engine.OrderID
	ClientOrderID string
	Account       engine.AccountID
	MarketSymbol  string
	Side          string
	Type          string
	HasPrice      bool
	Price         engine.Price
	Qty           engine.Qty
	Filled        engine.Qty
	Remaining     engine.Qty
	Status        string
	TIF           string
	FeesPaid      engine.Amount
	ExpiresAt     int64
	CreatedAt     int64
	QtyScale      uint8
	PriceScale    uint8
	AvgFill       engine.Amount
	HasAvgFill    bool
}

func snapOf(o *engine.Order, m *engine.Market, priceScale uint8) orderSnap {
	s := orderSnap{
		ID:            o.ID,
		ClientOrderID: o.ClientOrderID,
		Account:       o.Account,
		MarketSymbol:  m.Symbol,
		Side:          o.Side.String(),
		Type:          o.Type.String(),
		ExpiresAt:     o.ExpiresAt,
		HasPrice:      o.Type == engine.OrderTypeLimit,
		Price:         o.Price,
		Qty:           o.Qty,
		Filled:        o.Filled,
		Remaining:     o.Remaining(),
		Status:        o.Status.String(),
		TIF:           o.TIF.String(),
		FeesPaid:      o.FeesPaid,
		CreatedAt:     o.CreatedAt,
		QtyScale:      m.QtyScale,
		PriceScale:    priceScale,
	}
	if o.Filled > 0 {
		// Two decimals beyond the currency scale, the same convention the placement ack uses.
		if avg, err := o.AvgFillPrice(m.QtyScale, avgFillExtraDecimals); err == nil {
			s.AvgFill, s.HasAvgFill = avg, true
		}
	}
	return s
}

// avgFillExtraDecimals matches the placement ack's rendering of avg_fill_price.
const avgFillExtraDecimals = 2

// orderReadBody renders a snap in the contract's order shape. Two knowing gaps against the
// placement ack: the per-execution fills array is empty (the engine keeps aggregates, the fills
// detail is the projection's job, docs/GAPS.md) and seq is omitted (a read consumes no sequence
// and the engine does not store the order's last one).
func orderReadBody(s orderSnap) orderBody {
	body := orderBody{
		ID:            string(s.ID),
		ClientOrderID: s.ClientOrderID,
		Account:       string(s.Account),
		Market:        s.MarketSymbol,
		Side:          s.Side,
		Type:          s.Type,
		Qty:           FormatQty(s.Qty, s.QtyScale),
		FilledQty:     FormatQty(s.Filled, s.QtyScale),
		RemainingQty:  FormatQty(s.Remaining, s.QtyScale),
		Status:        s.Status,
		TimeInForce:   s.TIF,
		FeesPaid:      FormatAmount(s.FeesPaid, s.PriceScale),
		ExpiresAt:     rfc3339OrEmpty(s.ExpiresAt),
		CreatedAt:     rfc3339(s.CreatedAt),
		Fills:         []fillBody{},
	}
	if s.HasPrice {
		body.Price = FormatPrice(s.Price, s.PriceScale)
	}
	if s.HasAvgFill {
		body.AvgFillPrice = FormatScaled(int64(s.AvgFill), s.PriceScale+avgFillExtraDecimals)
	}
	return body
}

// orderSortKey is the pagination key for order listings: newest first, id as the tiebreak, encoded
// so that ascending string order is exactly that presentation order (created_at inverted into a
// fixed width decimal).
func orderSortKey(createdAt int64, id engine.OrderID) string {
	return fmt.Sprintf("%020d|%s", uint64(math.MaxInt64-createdAt), id)
}

// parseOrderSortKey inverts orderSortKey back into the (created_at, id) keyset position the
// projection's SQL cursor wants.
func parseOrderSortKey(key string) (createdAt int64, id string, ok bool) {
	inv, id, found := strings.Cut(key, "|")
	if !found {
		return 0, "", false
	}
	v, err := strconv.ParseUint(inv, 10, 64)
	if err != nil || v > math.MaxInt64 {
		return 0, "", false
	}
	return math.MaxInt64 - int64(v), id, true
}

// histToSnap adapts one projected order row into the listing's snapshot shape. Only evicted
// orders arrive here (the engine's copy wins for anything it still holds), and evicted means
// terminal, so nothing remains working.
func histToSnap(ho HistOrder, symbol string, scale, qtyScale uint8) orderSnap {
	remaining := engine.Qty(0)
	switch ho.Status {
	case "open", "partially_filled":
		remaining = ho.Qty - ho.Filled
	}
	return orderSnap{
		ID: ho.ID, ClientOrderID: ho.ClientOrderID, Account: ho.Account,
		MarketSymbol: symbol, Side: ho.Side, Type: ho.Type,
		HasPrice: ho.HasPrice, Price: ho.Price,
		Qty: ho.Qty, Filled: ho.Filled, Remaining: remaining,
		Status: ho.Status, TIF: ho.TIF, FeesPaid: ho.FeesPaid,
		CreatedAt: ho.CreatedAt, QtyScale: qtyScale, PriceScale: scale,
	}
}

func parseOrderStatus(s string) bool {
	switch s {
	case "open", "partially_filled", "filled", "cancelled", "rejected", "expired":
		return true
	}
	return false
}

// GET /v1/orders: the orders of the account in the Clobber-Account header, newest first, filtered
// by market, status or client_order_id per the contract. An admin key may omit the header to list
// across every account. Served from engine state, which holds resting orders plus the retained
// window of finished ones; the full history endpoint is the projection's job (docs/GAPS.md).
func (e *endpoints) listOrders(w http.ResponseWriter, r *http.Request) {
	limit, err := parseLimit(r)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	cursorKey, err := parseCursor(r)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	account := engine.AccountID(r.Header.Get("Clobber-Account"))
	if account == "" && AuthedKey(r).Role < RoleAdmin {
		WriteError(w, r, errors.New(errors.CodeAccountRequired,
			"Order endpoints require the Clobber-Account header naming the account, "+
				"unless an admin key queries across all accounts."))
		return
	}
	q := r.URL.Query()
	statusFilter := q.Get("status")
	if statusFilter != "" && !parseOrderStatus(statusFilter) {
		WriteError(w, r, errors.New(errors.CodeInvalidRequest,
			"status must be open, partially_filled, filled, cancelled, rejected or expired").
			WithParam("status"))
		return
	}
	cidFilter := q.Get("client_order_id")

	var marketFilter engine.MarketID
	if m := q.Get("market"); m != "" {
		info, found, err := e.lookupMarket(tenantOf(r), m)
		if err != nil {
			WriteError(w, r, err)
			return
		}
		if !found {
			WriteError(w, r, errors.New(errors.CodeNotFound,
				"no such market: %s", m).WithParam("market"))
			return
		}
		marketFilter = info.ID
	}

	listed, err := e.reads().ListOrders(ListOrdersReq{
		Tenant: tenantOf(r), Account: account, Market: marketFilter,
		Status: statusFilter, ClientOrderID: cidFilter,
	})
	if err != nil {
		WriteError(w, r, err)
		return
	}
	snaps := listed.Orders
	if !listed.AccountFound {
		WriteError(w, r, errors.New(errors.CodeNotFound,
			"no such account: %s", account).WithParam("account"))
		return
	}

	// With a projection, the listing reaches past the engine's retention window: the projected
	// history joins the merge, the engine's copy winning per id because it is the authority for
	// everything it still holds. History trouble costs depth, never the listing itself.
	if e.history != nil {
		q := OrdersQuery{
			Account: account, Market: marketFilter, Status: statusFilter,
			ClientOrderID: cidFilter, Limit: limit + 1,
		}
		if cursorKey != "" {
			if at, id, ok := parseOrderSortKey(cursorKey); ok {
				q.BeforeAt, q.BeforeID = at, id
			}
		}
		if hist, herr := e.history.Orders(r.Context(), tenantOf(r), q); herr == nil {
			seen := make(map[engine.OrderID]bool, len(snaps))
			for _, sn := range snaps {
				seen[sn.ID] = true
			}
			// One read resolves every market the history rows name, each once.
			var markets []engine.MarketID
			asked := map[engine.MarketID]bool{}
			for _, ho := range hist {
				if !asked[ho.Market] {
					asked[ho.Market] = true
					markets = append(markets, ho.Market)
				}
			}
			if got, rerr := e.reads().MarketScales(MarketScalesReq{Tenant: tenantOf(r), Markets: markets}); rerr == nil {
				scales := make(map[engine.MarketID]MarketScale, len(got.Scales))
				for _, sc := range got.Scales {
					scales[sc.Market] = sc
				}
				for _, ho := range hist {
					if seen[ho.ID] {
						continue
					}
					sc, ok := scales[ho.Market]
					if !ok {
						continue
					}
					snaps = append(snaps, histToSnap(ho, sc.Symbol, sc.Scale, sc.QtyScale))
				}
			}
		}
	}

	sort.Slice(snaps, func(i, j int) bool {
		return orderSortKey(snaps[i].CreatedAt, snaps[i].ID) < orderSortKey(snaps[j].CreatedAt, snaps[j].ID)
	})
	page, next := paginate(snaps,
		func(s orderSnap) string { return orderSortKey(s.CreatedAt, s.ID) }, cursorKey, limit)
	out := listEnvelope[orderBody]{Data: []orderBody{}, NextCursor: next}
	for _, s := range page {
		out.Data = append(out.Data, orderReadBody(s))
	}
	WriteJSON(w, http.StatusOK, out)
}

// readOrder copies one order out of engine state, inside the tenant.
func (e *endpoints) readOrder(t engine.TenantID, id engine.OrderID) (orderSnap, bool, error) {
	got, err := e.reads().ReadOrder(ReadOrderReq{Tenant: t, Order: id})
	return got.Order, got.Found, err
}

// GET /v1/orders/{id}. Engine first, projection second: the engine holds resting orders plus the
// retention window of finished ones, and eviction only ever removes TERMINAL orders, which never
// change again, so the projection's copy of an evicted order can never be stale. With a
// projection attached the response also carries the per-execution fills array; without one it
// stays empty, the pre-projection behaviour, recorded in docs/GAPS.md.
//
// The cid: prefix resolves the caller's own identifier through the engine's per-account index,
// which answers for exactly the orders the engine retains; it needs the account header, because
// a client_order_id only means something inside one account.
func (e *endpoints) getOrder(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	tenant := tenantOf(r)
	if cid, isCid := strings.CutPrefix(id, "cid:"); isCid {
		account := engine.AccountID(r.Header.Get("Clobber-Account"))
		if account == "" {
			WriteError(w, r, errors.New(errors.CodeAccountRequired,
				"cid: lookup needs the Clobber-Account header: a client_order_id is scoped to its account"))
			return
		}
		got, err := e.reads().OrderByClientID(OrderByClientIDReq{
			Tenant: tenant, Account: account, ClientOrderID: cid,
		})
		if err != nil {
			WriteError(w, r, err)
			return
		}
		if !got.Found {
			WriteError(w, r, errors.New(errors.CodeNotFound,
				"no such order: %s", id).WithParam("id"))
			return
		}
		id = string(got.Order)
	}
	snap, found, err := e.readOrder(tenant, engine.OrderID(id))
	if err != nil {
		WriteError(w, r, err)
		return
	}
	if found {
		body := orderReadBody(snap)
		if e.history != nil && snap.Filled > 0 {
			// Best effort: the order itself came from the engine, so a history hiccup costs
			// the fills detail, never the read.
			if fills, err := e.history.OrderFills(r.Context(), tenant, snap.ID); err == nil {
				body.Fills = orderFillBodies(fills, snap.PriceScale, snap.QtyScale)
			}
		}
		WriteJSON(w, http.StatusOK, body)
		return
	}

	if e.history != nil {
		ho, ok, herr := e.history.Order(r.Context(), tenant, engine.OrderID(id))
		if herr != nil {
			WriteError(w, r, historyUnavailable(herr))
			return
		}
		if ok {
			var symbol string
			var scale, qtyScale uint8
			got, err := e.reads().MarketScales(MarketScalesReq{
				Tenant: tenant, Markets: []engine.MarketID{ho.Market},
			})
			if err != nil {
				WriteError(w, r, err)
				return
			}
			for _, sc := range got.Scales {
				symbol, scale, qtyScale = sc.Symbol, sc.Scale, sc.QtyScale
			}
			fills, herr := e.history.OrderFills(r.Context(), tenant, ho.ID)
			if herr != nil {
				WriteError(w, r, historyUnavailable(herr))
				return
			}
			body, berr := histOrderBody(ho, fills, symbol, scale, qtyScale)
			if berr != nil {
				WriteError(w, r, berr)
				return
			}
			WriteJSON(w, http.StatusOK, body)
			return
		}
	}
	WriteError(w, r, errors.New(errors.CodeNotFound,
		"no such order: %s", id).WithParam("id"))
}

// DELETE /v1/orders/{id}: cancel, idempotent at the API boundary exactly as the contract words it.
// The engine reports order_not_cancellable for an already terminal order; the contract says a
// retry is benign, so that one code maps to 200 with the order unchanged. Every other refusal
// passes through, and a foreign id reads not_found. The Clobber-Account header, when present,
// scopes the cancel to that account; an id outside it reads not_found too.
//
// The cancel DECISION asks only the engine, always: the projection is eventually consistent and
// must never decide whether an order dies. What the projection covers is the response for an
// order the engine already evicted: evicted means terminal, terminal means the retry is the
// contract's benign 200, and a terminal order never changes, so the projected copy cannot be
// stale. This closes KNOWN-ISSUES 3.
func (e *endpoints) cancelOrder(w http.ResponseWriter, r *http.Request) {
	id := engine.OrderID(chi.URLParam(r, "id"))
	account := engine.AccountID(r.Header.Get("Clobber-Account"))
	tenant := tenantOf(r)

	_, err := e.cell.Submit(r.Context(), engine.Command{
		Tenant: tenant,
		Body:   engine.CancelOrder{Order: id, Account: account},
	})
	if err != nil && errors.CodeOf(err) != errors.CodeOrderNotCancellable {
		if errors.CodeOf(err) == errors.CodeNotFound && e.history != nil {
			if body, ok := e.evictedTerminalOrder(w, r, tenant, id, account); ok {
				WriteJSON(w, http.StatusOK, body)
			}
			return
		}
		WriteError(w, r, err)
		return
	}

	// Cancelled just now, or already terminal: either way the answer is the order as it stands.
	snap, found, rerr := e.readOrder(tenantOf(r), id)
	if rerr != nil {
		WriteError(w, r, rerr)
		return
	}
	if !found {
		WriteError(w, r, errors.New(errors.CodeNotFound,
			"no such order: %s", id).WithParam("id"))
		return
	}
	WriteJSON(w, http.StatusOK, orderReadBody(snap))
}

func parseMarketStatus(s string) (engine.MarketStatus, bool) {
	switch s {
	case "draft":
		return engine.MarketStatusDraft, true
	case "open":
		return engine.MarketStatusOpen, true
	case "halted":
		return engine.MarketStatusHalted, true
	case "closed":
		return engine.MarketStatusClosed, true
	case "resolved":
		return engine.MarketStatusResolved, true
	case "settled":
		return engine.MarketStatusSettled, true
	}
	return engine.MarketStatusInvalid, false
}

type patchMarketRequest struct {
	Status      *string           `json:"status"`
	ClosesAt    *string           `json:"closes_at"`
	MakerFeeBps *int32            `json:"maker_fee_bps"`
	TakerFeeBps *int32            `json:"taker_fee_bps"`
	Metadata    map[string]string `json:"metadata"`

	// The draft-only configuration edits: the contract's lifecycle table says a draft market's
	// configuration is still editable. The engine judges draftness; the edge parses.
	Symbol             *string `json:"symbol"`
	Kind               *string `json:"kind"`
	TickSize           *string `json:"tick_size"`
	LotSize            *string `json:"lot_size"`
	MinPrice           *string `json:"min_price"`
	MaxPrice           *string `json:"max_price"`
	SettlementCurrency *string `json:"settlement_currency"`
	BaseCurrency       *string `json:"base_currency"`
}

// PATCH /v1/markets/{symbol}: the always-mutable fields (status, closes_at, fees, metadata),
// the lifecycle transitions judged by the engine's transition table, and, while the market is
// still a draft, the configuration itself (symbol, kind, currencies, grids, bounds), which the
// contract's lifecycle table has always called editable. Changing settlement_currency changes
// what every price decimal means, so the grid restates with it: tick_size is required, and min
// and max too unless the merged kind is binary, whose defaults re-derive at the new scale. The
// engine answers an illegal transition with invalid_request (400); the contract's status table
// files illegal state transitions under 409 without naming a code, recorded in docs/GAPS.md.
func (e *endpoints) patchMarket(w http.ResponseWriter, r *http.Request) {
	var req patchMarketRequest
	raw, ok := decode(w, r, &req)
	if !ok {
		return
	}
	var closesAt *int64
	if req.ClosesAt != nil {
		// The empty string clears the deadline; anything else must parse. A past time is legal
		// here and means "close at the next tick": an update is an instruction, where a market
		// created already due would be a configuration mistake.
		if *req.ClosesAt == "" {
			zero := int64(0)
			closesAt = &zero
		} else {
			ts, terr := time.Parse(time.RFC3339, *req.ClosesAt)
			if terr != nil {
				WriteError(w, r, errors.New(errors.CodeInvalidRequest,
					"closes_at must be an RFC 3339 timestamp, or empty to clear it").WithParam("closes_at"))
				return
			}
			ns := ts.UnixNano()
			closesAt = &ns
		}
	}
	if len(req.Metadata) > 16 {
		WriteError(w, r, errors.New(errors.CodeInvalidRequest,
			"metadata holds up to 16 key/value pairs").WithParam("metadata"))
		return
	}
	var status *engine.MarketStatus
	if req.Status != nil {
		st, ok := parseMarketStatus(*req.Status)
		if !ok {
			WriteError(w, r, errors.New(errors.CodeInvalidRequest,
				"status must be one of the market lifecycle states").WithParam("status"))
			return
		}
		status = &st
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

	body := engine.UpdateMarket{
		Market:      info.ID,
		Status:      status,
		ClosesAt:    closesAt,
		MakerFeeBps: req.MakerFeeBps,
		TakerFeeBps: req.TakerFeeBps,
		Metadata:    req.Metadata,
	}
	if err := e.parseDraftConfig(r, &req, info, &body); err != nil {
		WriteError(w, r, err)
		return
	}

	events, err := e.submit(w, r, raw, engine.Command{
		Tenant: tenantOf(r),
		Body:   body,
	})
	if err != nil {
		WriteError(w, r, err)
		return
	}
	for _, ev := range events {
		if updated, ok := ev.Body.(engine.MarketUpdated); ok {
			info.Status = updated.Status
			info.MakerFeeBps = updated.MakerFeeBps
			info.TakerFeeBps = updated.TakerFeeBps
			info.ClosesAt = updated.ClosesAt
			if body.Symbol != nil || body.MarketKd != nil || body.SettlementCurrency != nil ||
				body.BaseCurrency != nil || body.TickSize != nil || body.LotSize != nil ||
				body.MinPrice != nil || body.MaxPrice != nil {
				// A config edit changed fields the update event does not carry; re-read the
				// market so the response reflects what the engine now holds.
				got, rerr := e.reads().MarketByID(MarketByIDReq{Tenant: tenantOf(r), Market: info.ID})
				if rerr != nil {
					WriteError(w, r, rerr)
					return
				}
				if got.Found {
					info = got.Info
				}
			}
			WriteJSON(w, http.StatusOK, marketBodyOf(info, info.CreatedAt, updated.Metadata))
			return
		}
	}
	WriteError(w, r, errors.New(errors.CodeInternal, "the engine emitted no market update"))
}

// parseDraftConfig converts a PATCH's draft-only configuration fields into the command's
// scaled integers. The parsing scale is the merged settlement currency's, resolved before any
// decimal is read, which is the same one-conversion-at-the-edge rule creation follows.
func (e *endpoints) parseDraftConfig(r *http.Request, req *patchMarketRequest, info marketInfo, body *engine.UpdateMarket) error {
	if req.Symbol == nil && req.Kind == nil && req.TickSize == nil && req.LotSize == nil &&
		req.MinPrice == nil && req.MaxPrice == nil && req.SettlementCurrency == nil &&
		req.BaseCurrency == nil {
		return nil
	}

	scale := info.Scale
	if req.SettlementCurrency != nil {
		newScale, configured, err := e.currencyScale(tenantOf(r), engine.CurrencyCode(*req.SettlementCurrency))
		if err != nil {
			return err
		}
		if !configured {
			return notConfigured(*req.SettlementCurrency, "settlement_currency")
		}
		scale = newScale
		cur := engine.CurrencyCode(*req.SettlementCurrency)
		body.SettlementCurrency = &cur
	}

	mergedKind := info.Kind
	if req.Kind != nil {
		mergedKind = parseMarketKind(*req.Kind) // invalid passes through: the engine names the rule
		body.MarketKd = &mergedKind
	}

	// A currency change re-denominates every price field, so the grid restates with it.
	if req.SettlementCurrency != nil {
		if req.TickSize == nil {
			return errors.New(errors.CodeInvalidRequest,
				"changing settlement_currency changes what every price means: restate tick_size with it").
				WithParam("tick_size")
		}
		if mergedKind != engine.MarketKindBinary && (req.MinPrice == nil || req.MaxPrice == nil) {
			return errors.New(errors.CodeInvalidRequest,
				"changing settlement_currency changes what every price means: restate min_price and max_price with it").
				WithParam("min_price")
		}
		if mergedKind == engine.MarketKindBinary {
			// Binary's defaults re-derive at the new scale, exactly as creation would.
			if req.MinPrice == nil {
				zero := "0"
				req.MinPrice = &zero
			}
			if req.MaxPrice == nil {
				one := "1"
				req.MaxPrice = &one
			}
		}
	}

	if req.Symbol != nil {
		body.Symbol = req.Symbol
	}
	if req.BaseCurrency != nil {
		if *req.BaseCurrency != "" {
			if _, configured, err := e.currencyScale(tenantOf(r), engine.CurrencyCode(*req.BaseCurrency)); err != nil {
				return err
			} else if !configured {
				return notConfigured(*req.BaseCurrency, "base_currency")
			}
		}
		cur := engine.CurrencyCode(*req.BaseCurrency)
		body.BaseCurrency = &cur
	}
	if req.TickSize != nil {
		tick, err := ParsePrice(*req.TickSize, scale, "tick_size")
		if err != nil {
			return err
		}
		body.TickSize = &tick
	}
	if req.LotSize != nil {
		lot, qtyScale, err := ParseLot(*req.LotSize, "lot_size")
		if err != nil {
			return err
		}
		body.LotSize = &lot
		body.QtyScale = &qtyScale
	}
	if req.MinPrice != nil {
		v, err := ParsePrice(*req.MinPrice, scale, "min_price")
		if err != nil {
			return err
		}
		body.MinPrice = &v
	}
	if req.MaxPrice != nil {
		v, err := ParsePrice(*req.MaxPrice, scale, "max_price")
		if err != nil {
			return err
		}
		body.MaxPrice = &v
	}

	// The pair grid rule (KNOWN-ISSUES 13) judged on the merged shape, exactly as creation
	// judges it: the lot's decimals must be the base currency's.
	if mergedKind == engine.MarketKindPair {
		mergedBase := info.BaseCurrency
		if body.BaseCurrency != nil {
			mergedBase = *body.BaseCurrency
		}
		mergedQtyScale := info.QtyScale
		if body.QtyScale != nil {
			mergedQtyScale = *body.QtyScale
		}
		if mergedBase != "" {
			baseScale, _, berr := e.currencyScale(tenantOf(r), mergedBase)
			if berr != nil {
				return berr
			}
			if mergedQtyScale != baseScale {
				return errors.New(errors.CodeInvalidRequest,
					"a pair market's lot_size must carry exactly the base currency's %d decimals, "+
						"so a fill moves whole minor units of the asset", baseScale).WithParam("lot_size")
			}
		}
	}
	return nil
}
