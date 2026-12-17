package gateway

// The endpoints served from the projection: the public tape and the fills history, plus the
// history-backed pieces of existing reads (last_price / volume_24h on the market detail, the
// fills array and the post-eviction fallback on order reads). All of it is eventually consistent
// by design; none of it can gate trading. A projection query that fails answers the read with
// 500 internal, and the caller retries against a database that is somebody's operational problem,
// never the engine's.

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/errors"
)

func historyUnavailable(err error) error {
	return errors.New(errors.CodeInternal, "the history store did not answer: %v", err)
}

// GET /v1/markets/{symbol}/trades: the public tape, newest first. No account information exists
// on this surface by construction (the projection's trades table has no account column). The
// cursor wraps the seq of the last row, exactly the contract's cur_MTQ4MjEx example.
func (e *endpoints) listTrades(w http.ResponseWriter, r *http.Request) {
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
	var before uint64
	if cursorKey != "" {
		if before, err = strconv.ParseUint(cursorKey, 10, 64); err != nil {
			WriteError(w, r, errors.New(errors.CodeInvalidRequest,
				"cursor is not a cursor this API produced").WithParam("cursor"))
			return
		}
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

	trades, err := e.history.Trades(r.Context(), tenantOf(r), info.ID, before, limit+1)
	if err != nil {
		WriteError(w, r, historyUnavailable(err))
		return
	}
	next := ""
	if len(trades) > limit {
		trades = trades[:limit]
		next = encodeCursor(strconv.FormatUint(trades[len(trades)-1].Seq, 10))
	}
	type tradeBody struct {
		ID        string `json:"id"`
		Price     string `json:"price"`
		Qty       string `json:"qty"`
		Side      string `json:"side"`
		Seq       uint64 `json:"seq"`
		CreatedAt string `json:"created_at"`
	}
	out := listEnvelope[tradeBody]{Data: []tradeBody{}, NextCursor: next}
	for _, t := range trades {
		out.Data = append(out.Data, tradeBody{
			ID:        t.TradeID,
			Price:     FormatPrice(t.Price, info.Scale),
			Qty:       FormatQty(t.Qty, info.QtyScale),
			Side:      t.TakerSide.String(),
			Seq:       t.Seq,
			CreatedAt: rfc3339(t.At),
		})
	}
	WriteJSON(w, http.StatusOK, out)
}

// fillsCursor round-trips the fills listing's keyset position: at, market and seq, pipe joined,
// inside the standard opaque cursor wrapper.
func encodeFillsCursor(f HistFill) string {
	return encodeCursor(fmt.Sprintf("%d|%s|%d", f.At, f.Market, f.Seq))
}

func parseFillsCursor(key string) (*FillsCursor, error) {
	if key == "" {
		return nil, nil
	}
	parts := strings.SplitN(key, "|", 3)
	if len(parts) != 3 {
		return nil, errors.New(errors.CodeInvalidRequest,
			"cursor is not a cursor this API produced").WithParam("cursor")
	}
	at, err1 := strconv.ParseInt(parts[0], 10, 64)
	seq, err2 := strconv.ParseUint(parts[2], 10, 64)
	if err1 != nil || err2 != nil {
		return nil, errors.New(errors.CodeInvalidRequest,
			"cursor is not a cursor this API produced").WithParam("cursor")
	}
	return &FillsCursor{At: at, Market: engine.MarketID(parts[1]), Seq: seq}, nil
}

// GET /v1/fills: the account's side of the tape, newest first, filtered by market, order or a
// since timestamp per the contract.
func (e *endpoints) listFills(w http.ResponseWriter, r *http.Request) {
	account := engine.AccountID(r.Header.Get("Clobber-Account"))
	if account == "" {
		WriteError(w, r, errors.New(errors.CodeAccountRequired,
			"GET /v1/fills lists the fills of the account named by the Clobber-Account header."))
		return
	}
	// The account resolves inside the authed tenant or reads not_found, same as balances and
	// the orders listing: a foreign account must be indistinguishable from a nonexistent one.
	exists, err := e.historyReads().AccountExists(AccountExistsReq{Tenant: tenantOf(r), Account: account})
	if err != nil {
		WriteError(w, r, err)
		return
	}
	if !exists.Found {
		WriteError(w, r, errors.New(errors.CodeNotFound,
			"no such account: %s", account).WithParam("account"))
		return
	}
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
	before, err := parseFillsCursor(cursorKey)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	q := FillsQuery{Account: account, Before: before, Limit: limit + 1}
	query := r.URL.Query()
	if m := query.Get("market"); m != "" {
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
		q.Market = info.ID
	}
	if o := query.Get("order"); o != "" {
		q.Order = engine.OrderID(o)
	}
	if s := query.Get("since"); s != "" {
		ts, err := time.Parse(time.RFC3339, s)
		if err != nil {
			WriteError(w, r, errors.New(errors.CodeInvalidRequest,
				"since must be an RFC 3339 timestamp").WithParam("since"))
			return
		}
		q.Since = ts.UnixNano()
	}

	fills, err := e.history.Fills(r.Context(), tenantOf(r), q)
	if err != nil {
		WriteError(w, r, historyUnavailable(err))
		return
	}
	next := ""
	if len(fills) > limit {
		fills = fills[:limit]
		next = encodeFillsCursor(fills[len(fills)-1])
	}

	// The rows carry market ids and scaled integers; the response wants symbols and decimal
	// strings. Market configuration is immutable and the engine holds every market ever
	// created, so one typed read resolves the whole page.
	var markets []engine.MarketID
	asked := map[engine.MarketID]bool{}
	for _, f := range fills {
		if !asked[f.Market] {
			asked[f.Market] = true
			markets = append(markets, f.Market)
		}
	}
	resolved, err := e.reads().MarketScales(MarketScalesReq{Tenant: tenantOf(r), Markets: markets})
	if err != nil {
		WriteError(w, r, err)
		return
	}
	scales := make(map[engine.MarketID]MarketScale, len(resolved.Scales))
	for _, sc := range resolved.Scales {
		scales[sc.Market] = sc
	}

	type fillListBody struct {
		ID        string `json:"id"`
		Trade     string `json:"trade"`
		Order     string `json:"order"`
		Market    string `json:"market"`
		Side      string `json:"side"`
		Price     string `json:"price"`
		Qty       string `json:"qty"`
		Liquidity string `json:"liquidity"`
		Fee       string `json:"fee"`
		Seq       uint64 `json:"seq"`
		CreatedAt string `json:"created_at"`
	}
	out := listEnvelope[fillListBody]{Data: []fillListBody{}, NextCursor: next}
	for _, f := range fills {
		sc := scales[f.Market]
		out.Data = append(out.Data, fillListBody{
			ID:        f.FillID,
			Trade:     f.TradeID,
			Order:     string(f.Order),
			Market:    sc.Symbol,
			Side:      f.Side.String(),
			Price:     FormatPrice(f.Price, sc.Scale),
			Qty:       FormatQty(f.Qty, sc.QtyScale),
			Liquidity: f.Liquidity.String(),
			Fee:       FormatAmount(f.Fee, sc.Scale),
			Seq:       f.Seq,
			CreatedAt: rfc3339(f.At),
		})
	}
	WriteJSON(w, http.StatusOK, out)
}

// evictedTerminalOrder builds the idempotent-cancel response for an order the engine evicted. It
// answers false after writing the refusal itself when the projection cannot vouch for the order:
// unknown, another account's, or (a projector-lag corner) not terminal yet, in which case
// not_found is the honest answer because the true current state is not in hand.
func (e *endpoints) evictedTerminalOrder(w http.ResponseWriter, r *http.Request,
	tenant engine.TenantID, id engine.OrderID, account engine.AccountID) (orderBody, bool) {
	notFound := func() (orderBody, bool) {
		WriteError(w, r, errors.New(errors.CodeNotFound,
			"no such order: %s", id).WithParam("id"))
		return orderBody{}, false
	}
	ho, ok, err := e.history.Order(r.Context(), tenant, id)
	if err != nil {
		WriteError(w, r, historyUnavailable(err))
		return orderBody{}, false
	}
	if !ok || (account != "" && ho.Account != account) {
		return notFound()
	}
	switch ho.Status {
	case "filled", "cancelled", "rejected", "expired":
	default:
		return notFound()
	}
	var symbol string
	var scale, qtyScale uint8
	resolved, rerr := e.reads().MarketScales(MarketScalesReq{Tenant: tenant, Markets: []engine.MarketID{ho.Market}})
	if rerr != nil {
		WriteError(w, r, rerr)
		return orderBody{}, false
	}
	for _, sc := range resolved.Scales {
		symbol, scale, qtyScale = sc.Symbol, sc.Scale, sc.QtyScale
	}
	fills, err := e.history.OrderFills(r.Context(), tenant, ho.ID)
	if err != nil {
		WriteError(w, r, historyUnavailable(err))
		return orderBody{}, false
	}
	body, berr := histOrderBody(ho, fills, symbol, scale, qtyScale)
	if berr != nil {
		WriteError(w, r, berr)
		return orderBody{}, false
	}
	return body, true
}

// orderFillBodies renders an order's executions for the fills array of the order object.
func orderFillBodies(fills []HistFill, scale, qtyScale uint8) []fillBody {
	out := make([]fillBody, 0, len(fills))
	for _, f := range fills {
		out = append(out, fillBody{
			ID:        f.FillID,
			Price:     FormatPrice(f.Price, scale),
			Qty:       FormatQty(f.Qty, qtyScale),
			Liquidity: f.Liquidity.String(),
		})
	}
	return out
}

// histOrderBody renders a projected order in the contract's order shape, with its fills. The
// average fill price is recomputed from the fills' notional, the same integer arithmetic the
// placement ack used, so the two never disagree in the last digit.
func histOrderBody(o HistOrder, fills []HistFill, symbol string, scale, qtyScale uint8) (orderBody, error) {
	remaining := engine.Qty(0)
	switch o.Status {
	case "open", "partially_filled":
		remaining = o.Qty - o.Filled
	}
	body := orderBody{
		ID:            string(o.ID),
		ClientOrderID: o.ClientOrderID,
		Account:       string(o.Account),
		Market:        symbol,
		Side:          o.Side,
		Type:          o.Type,
		Qty:           FormatQty(o.Qty, qtyScale),
		FilledQty:     FormatQty(o.Filled, qtyScale),
		RemainingQty:  FormatQty(remaining, qtyScale),
		Status:        o.Status,
		TimeInForce:   o.TIF,
		FeesPaid:      FormatAmount(o.FeesPaid, scale),
		CreatedAt:     rfc3339(o.CreatedAt),
		Fills:         orderFillBodies(fills, scale, qtyScale),
	}
	if o.HasPrice {
		body.Price = FormatPrice(o.Price, scale)
	}
	if o.Filled > 0 {
		var notional engine.Amount
		for _, f := range fills {
			n, err := engine.Notional(f.Price, f.Qty, qtyScale)
			if err != nil {
				return orderBody{}, errors.New(errors.CodeInternal, "unrepresentable fill notional")
			}
			notional += n
		}
		mult := int64(1)
		for i := 0; i < int(qtyScale)+avgFillExtraDecimals; i++ {
			mult *= 10
		}
		avg, err := engine.MulDivRound(notional, engine.Amount(mult), uint64(o.Filled))
		if err != nil {
			return orderBody{}, errors.New(errors.CodeInternal, "unrepresentable average fill price")
		}
		body.AvgFillPrice = FormatScaled(int64(avg), scale+avgFillExtraDecimals)
	}
	return body, nil
}
