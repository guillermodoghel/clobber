package store

// The reads the gateway serves from the projection, behind gateway.History. Every query leads
// with tenant_id, the same isolation-by-key rule as everything else; the values cross the seam
// as scaled int64 and get formatted at the HTTP edge.

import (
	"context"
	stderrors "errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/gateway"
)

var _ gateway.History = (*Store)(nil)
var _ gateway.ReplayReader = (*Store)(nil)

// IdemReplay serves the idempotency window's cold half: the events a keyed command produced,
// once the projector has written them (idem_replays). The engine has already decided this IS
// a replay; the projection only says what the answer was. Behind gateway.ReplayReader.
func (s *Store) IdemReplay(ctx context.Context, tenant engine.TenantID, key [32]byte) ([]engine.Event, bool, error) {
	var n int
	var enc []byte
	err := s.pool.QueryRow(ctx, `
		SELECT num_events, events FROM idem_replays
		WHERE tenant_id = $1 AND key_hash = $2`, tenant, key[:]).Scan(&n, &enc)
	if stderrors.Is(err, pgx.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("store: reading a stored response: %w", err)
	}
	events, err := engine.DecodeEvents(enc, n)
	if err != nil {
		return nil, false, fmt.Errorf("store: a stored response of %s does not decode: %w", tenant, err)
	}
	return events, true, nil
}

func (s *Store) Trades(ctx context.Context, tenant engine.TenantID, market engine.MarketID, before uint64, limit int) ([]gateway.HistTrade, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT seq, trade_id, price, qty, taker_side, at FROM trades
		WHERE tenant_id = $1 AND market_id = $2 AND ($3::bigint = 0 OR seq < $3)
		ORDER BY seq DESC LIMIT $4`,
		tenant, market, int64(before), limit)
	if err != nil {
		return nil, fmt.Errorf("store: reading trades: %w", err)
	}
	defer rows.Close()
	out := []gateway.HistTrade{}
	for rows.Next() {
		var (
			t          gateway.HistTrade
			seq, price int64
			qty        int64
			side       string
		)
		if err := rows.Scan(&seq, &t.TradeID, &price, &qty, &side, &t.At); err != nil {
			return nil, fmt.Errorf("store: scanning trade: %w", err)
		}
		t.Seq, t.Price, t.Qty, t.TakerSide = uint64(seq), engine.Price(price), engine.Qty(qty), parseSide(side)
		out = append(out, t)
	}
	return out, rows.Err()
}

func (s *Store) Fills(ctx context.Context, tenant engine.TenantID, q gateway.FillsQuery) ([]gateway.HistFill, error) {
	var curAt, curSeq int64
	var curMarket string
	hasCursor := q.Before != nil
	if hasCursor {
		curAt, curMarket, curSeq = q.Before.At, string(q.Before.Market), int64(q.Before.Seq)
	}
	rows, err := s.pool.Query(ctx, `
		SELECT seq, fill_id, trade_id, order_id, account_id, market_id, side, price, qty,
		       liquidity, fee, at
		FROM fills
		WHERE tenant_id = $1 AND account_id = $2
		  AND ($3 = '' OR market_id = $3)
		  AND ($4 = '' OR order_id = $4)
		  AND ($5::bigint = 0 OR at >= $5)
		  AND (NOT $6::boolean OR (at, market_id, seq) < ($7, $8, $9))
		ORDER BY at DESC, market_id DESC, seq DESC LIMIT $10`,
		tenant, q.Account, q.Market, q.Order, q.Since,
		hasCursor, curAt, curMarket, curSeq, q.Limit)
	if err != nil {
		return nil, fmt.Errorf("store: reading fills: %w", err)
	}
	defer rows.Close()
	return scanFills(rows)
}

func (s *Store) OrderFills(ctx context.Context, tenant engine.TenantID, order engine.OrderID) ([]gateway.HistFill, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT seq, fill_id, trade_id, order_id, account_id, market_id, side, price, qty,
		       liquidity, fee, at
		FROM fills WHERE tenant_id = $1 AND order_id = $2 ORDER BY seq`,
		tenant, order)
	if err != nil {
		return nil, fmt.Errorf("store: reading an order's fills: %w", err)
	}
	defer rows.Close()
	return scanFills(rows)
}

func scanFills(rows pgx.Rows) ([]gateway.HistFill, error) {
	out := []gateway.HistFill{}
	for rows.Next() {
		var (
			f                    gateway.HistFill
			seq, price, qty, fee int64
			side, liquidity      string
		)
		if err := rows.Scan(&seq, &f.FillID, &f.TradeID, &f.Order, &f.Account, &f.Market,
			&side, &price, &qty, &liquidity, &fee, &f.At); err != nil {
			return nil, fmt.Errorf("store: scanning fill: %w", err)
		}
		f.Seq, f.Price, f.Qty, f.Fee = uint64(seq), engine.Price(price), engine.Qty(qty), engine.Amount(fee)
		f.Side, f.Liquidity = parseSide(side), parseLiquidity(liquidity)
		out = append(out, f)
	}
	return out, rows.Err()
}

func (s *Store) Order(ctx context.Context, tenant engine.TenantID, order engine.OrderID) (gateway.HistOrder, bool, error) {
	var (
		o                              gateway.HistOrder
		price, qty, filled, fees       int64
		createdAt, updatedAt, ignoreSq int64
	)
	err := s.pool.QueryRow(ctx, `
		SELECT order_id, market_id, account_id, client_order_id, side, order_type, price, qty,
		       filled_qty, status, tif, fees_paid, created_at, updated_at, seq
		FROM orders WHERE tenant_id = $1 AND order_id = $2`,
		tenant, order).Scan(
		&o.ID, &o.Market, &o.Account, &o.ClientOrderID, &o.Side, &o.Type, &price, &qty,
		&filled, &o.Status, &o.TIF, &fees, &createdAt, &updatedAt, &ignoreSq)
	if err == pgx.ErrNoRows {
		return gateway.HistOrder{}, false, nil
	}
	if err != nil {
		return gateway.HistOrder{}, false, fmt.Errorf("store: reading order: %w", err)
	}
	o.Price, o.Qty, o.Filled = engine.Price(price), engine.Qty(qty), engine.Qty(filled)
	o.FeesPaid, o.CreatedAt, o.UpdatedAt = engine.Amount(fees), createdAt, updatedAt
	o.HasPrice = o.Type == "limit"
	return o, true, nil
}

func (s *Store) MarketStats(ctx context.Context, tenant engine.TenantID, market engine.MarketID, since int64) (gateway.MarketStats, error) {
	var (
		stats  gateway.MarketStats
		volume int64
		trades int64
		last   *int64
	)
	err := s.pool.QueryRow(ctx, `
		SELECT COALESCE(SUM(qty), 0)::bigint, COUNT(*),
		       (SELECT price FROM trades WHERE tenant_id = $1 AND market_id = $2
		        ORDER BY seq DESC LIMIT 1)
		FROM trades WHERE tenant_id = $1 AND market_id = $2 AND at >= $3`,
		tenant, market, since).Scan(&volume, &trades, &last)
	if err != nil {
		return stats, fmt.Errorf("store: reading market stats: %w", err)
	}
	stats.Volume24h, stats.Trades24h = engine.Qty(volume), trades
	if last != nil {
		stats.LastPrice, stats.HasLast = engine.Price(*last), true
	}
	return stats, nil
}

// parseSide and parseLiquidity read back the wire words the projector stored. The projection is
// written by this same package, so anything else in the column is corruption; the invalid value
// surfaces as "invalid" at the edge rather than panicking a read path.
func parseSide(s string) engine.Side {
	switch s {
	case "buy":
		return engine.SideBuy
	case "sell":
		return engine.SideSell
	}
	return engine.SideInvalid
}

func parseLiquidity(s string) engine.Liquidity {
	switch s {
	case "maker":
		return engine.LiquidityMaker
	case "taker":
		return engine.LiquidityTaker
	}
	return engine.LiquidityInvalid
}

// Ledger lists an account's double entry history, newest first under the same (at, market, seq)
// total order the fills listing uses, spanning the market scoped and environment scoped rows in
// one page.
func (s *Store) Ledger(ctx context.Context, tenant engine.TenantID, q gateway.LedgerQuery) ([]gateway.HistLedgerEntry, error) {
	var curAt, curSeq int64
	var curMarket string
	hasCursor := q.Before != nil
	if hasCursor {
		curAt, curMarket, curSeq = q.Before.At, string(q.Before.Market), int64(q.Before.Seq)
	}
	rows, err := s.pool.Query(ctx, `
		SELECT seq, market_id, currency, reason, total_delta, held_delta, total, held, note, at
		FROM ledger_entries
		WHERE tenant_id = $1 AND account_id = $2
		  AND ($3 = '' OR market_id = $3)
		  AND ($4 = '' OR currency = $4)
		  AND (NOT $5::boolean OR (at, market_id, seq) < ($6, $7, $8))
		ORDER BY at DESC, market_id DESC, seq DESC LIMIT $9`,
		tenant, q.Account, q.Market, q.Currency,
		hasCursor, curAt, curMarket, curSeq, q.Limit)
	if err != nil {
		return nil, fmt.Errorf("store: reading the ledger: %w", err)
	}
	defer rows.Close()

	out := []gateway.HistLedgerEntry{}
	for rows.Next() {
		var (
			e                                  gateway.HistLedgerEntry
			seq, totalDelta, heldDelta, tt, hh int64
			market, reason                     string
		)
		if err := rows.Scan(&seq, &market, &e.Currency, &reason,
			&totalDelta, &heldDelta, &tt, &hh, &e.Note, &e.At); err != nil {
			return nil, fmt.Errorf("store: scanning a ledger row: %w", err)
		}
		e.Seq = uint64(seq)
		e.Market = engine.MarketID(market)
		e.Account = q.Account
		e.Reason = parseReason(reason)
		e.TotalDelta, e.HeldDelta = engine.Amount(totalDelta), engine.Amount(heldDelta)
		e.Total, e.Held = engine.Amount(tt), engine.Amount(hh)
		out = append(out, e)
	}
	return out, rows.Err()
}

// parseReason inverts engine.BalanceChangeReason.String, the vocabulary the rows store.
func parseReason(s string) engine.BalanceChangeReason {
	for r := engine.ReasonCredit; r <= engine.ReasonVoidRefund; r++ {
		if r.String() == s {
			return r
		}
	}
	return engine.ReasonInvalid
}

// Orders lists projected orders newest first under (created_at DESC, order_id ASC), the same
// presentation order the gateway's in-memory listing uses, so the two merge under one cursor.
func (s *Store) Orders(ctx context.Context, tenant engine.TenantID, q gateway.OrdersQuery) ([]gateway.HistOrder, error) {
	hasCursor := q.BeforeAt != 0 || q.BeforeID != ""
	rows, err := s.pool.Query(ctx, `
		SELECT order_id, market_id, account_id, client_order_id, side, order_type, price, qty,
		       filled_qty, status, tif, fees_paid, created_at, updated_at
		FROM orders
		WHERE tenant_id = $1
		  AND ($2 = '' OR account_id = $2)
		  AND ($3 = '' OR market_id = $3)
		  AND ($4 = '' OR status = $4)
		  AND ($5 = '' OR client_order_id = $5)
		  AND (NOT $6::boolean OR created_at < $7 OR (created_at = $7 AND order_id > $8))
		ORDER BY created_at DESC, order_id ASC LIMIT $9`,
		tenant, q.Account, q.Market, q.Status, q.ClientOrderID,
		hasCursor, q.BeforeAt, q.BeforeID, q.Limit)
	if err != nil {
		return nil, fmt.Errorf("store: listing orders: %w", err)
	}
	defer rows.Close()

	out := []gateway.HistOrder{}
	for rows.Next() {
		var (
			o                        gateway.HistOrder
			price, qty, filled, fees int64
		)
		if err := rows.Scan(&o.ID, &o.Market, &o.Account, &o.ClientOrderID, &o.Side, &o.Type,
			&price, &qty, &filled, &o.Status, &o.TIF, &fees, &o.CreatedAt, &o.UpdatedAt); err != nil {
			return nil, fmt.Errorf("store: scanning an order row: %w", err)
		}
		o.HasPrice = o.Type == "limit"
		o.Price, o.Qty, o.Filled = engine.Price(price), engine.Qty(qty), engine.Qty(filled)
		o.FeesPaid = engine.Amount(fees)
		out = append(out, o)
	}
	return out, rows.Err()
}

// webhookDeliveryCols is the shape of a published delivery row, shared by the listing and by the
// two reads inside RetryWebhookDelivery so a customer sees one consistent object whichever call
// produced it. The payload column is never here: it is the customer's own event body, and
// echoing it would be a second copy of the tape with none of its guarantees (CLO-268 is the card
// that argues with that, on purpose and under a query param).
//
// last_status stays raw rather than coalesced, because NULL and 0 are different answers: NULL is
// "no attempt has been recorded on this row", 0 is "we attempted and nothing answered".
const webhookDeliveryCols = `event_id, event_type, status, attempts, created_at, next_at,
	       COALESCE(delivered_at, 0), last_status, COALESCE(last_duration_ms, 0),
	       last_error, last_body`

// scanDelivery reads one row in webhookDeliveryCols order. It takes the interface both pgx.Row
// and pgx.Rows satisfy, so the listing's loop and the retry's single reads cannot drift apart.
func scanDelivery(src interface{ Scan(...any) error }, d *gateway.HistWebhookDelivery) error {
	var status *int32
	if err := src.Scan(&d.EventID, &d.EventType, &d.Status, &d.Attempts, &d.CreatedAt,
		&d.NextAt, &d.DeliveredAt, &status, &d.LastDurationMS, &d.LastError, &d.LastBody); err != nil {
		return err
	}
	if status != nil {
		d.HasResponse, d.LastStatus = true, int(*status)
	}
	return nil
}

// WebhookDelivery reads one delivery by event id, inside the tenant. The primary key is
// (tenant_id, webhook_id, event_id), so this is the cheapest read in the package and the reason
// following one delivery does not have to walk the listing.
func (s *Store) WebhookDelivery(ctx context.Context, tenant engine.TenantID,
	webhook engine.WebhookID, event string) (gateway.HistWebhookDelivery, bool, error) {
	var d gateway.HistWebhookDelivery
	err := scanDelivery(s.pool.QueryRow(ctx, `
		SELECT `+webhookDeliveryCols+`
		FROM webhook_deliveries
		WHERE tenant_id = $1 AND webhook_id = $2 AND event_id = $3`,
		tenant, webhook, event), &d)
	if stderrors.Is(err, pgx.ErrNoRows) {
		return gateway.HistWebhookDelivery{}, false, nil
	}
	if err != nil {
		return gateway.HistWebhookDelivery{}, false, fmt.Errorf("store: reading a webhook delivery: %w", err)
	}
	return d, true, nil
}

// WebhookDeliveries lists one registration's attempts, newest first under (created_at,
// event_id), which is the same total order the cursor encodes.
func (s *Store) WebhookDeliveries(ctx context.Context, tenant engine.TenantID, q gateway.WebhookDeliveriesQuery) ([]gateway.HistWebhookDelivery, error) {
	var curAt int64
	var curEvent string
	hasCursor := q.Before != nil
	if hasCursor {
		curAt, curEvent = q.Before.CreatedAt, q.Before.EventID
	}
	rows, err := s.pool.Query(ctx, `
		SELECT `+webhookDeliveryCols+`
		FROM webhook_deliveries
		WHERE tenant_id = $1 AND webhook_id = $2
		  AND ($3 = '' OR status = $3)
		  AND ($4 = 0 OR created_at >= $4)
		  AND (NOT $5::boolean OR (created_at, event_id) < ($6, $7))
		ORDER BY created_at DESC, event_id DESC LIMIT $8`,
		tenant, q.Webhook, q.Status, q.Since, hasCursor, curAt, curEvent, q.Limit)
	if err != nil {
		return nil, fmt.Errorf("store: reading webhook deliveries: %w", err)
	}
	defer rows.Close()

	out := []gateway.HistWebhookDelivery{}
	for rows.Next() {
		var d gateway.HistWebhookDelivery
		if err := scanDelivery(rows, &d); err != nil {
			return nil, fmt.Errorf("store: scanning a webhook delivery row: %w", err)
		}
		out = append(out, d)
	}
	return out, rows.Err()
}
