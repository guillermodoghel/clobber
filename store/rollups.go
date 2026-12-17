package store

// Per market minute rollups: the projection-side half of M5.4's metrics pipeline. Prometheus
// stays tenant scoped (the cardinality rule: no per-market label ever reaches a scrape), so a
// per-market number that customers and the usage meters read lives here instead, one row per
// market per UTC minute, filled from the same event stream every other projection table reads.
//
// Idempotency follows the collect/flush split the rest of the projector uses: collect only sees
// events whose seq is past the durable watermark (the gate in catchUp), so within one process a
// command's events are folded into a minute's pending deltas at most once, ever. flush then adds
// those deltas to the stored row in the same transaction as everything else, guarded by last_seq
// exactly like the mutable snapshot tables (orders, markets) guard their upserts: a write only
// lands if it carries a higher seq than what is already stored, so a stale or duplicate batch (a
// second projector of the same cell mid overlap, a retried flush) changes nothing. Unlike orders
// and markets, though, a minute's row is not a snapshot to overwrite: it is a sum, so the update
// adds the batch's counts to what is already there rather than replacing it.

import (
	"context"
	"fmt"
	"time"

	"github.com/clobberhq/clobber/engine"
)

// minuteKey names one market's one UTC minute of rollup.
type minuteKey struct {
	tenant engine.TenantID
	market engine.MarketID
	minute int64 // unix seconds, minute-aligned (bucketOf)
}

// minuteRow is one batch's contribution to a minute: counts and sums to add to whatever is
// already stored, plus the highest seq counted into it, which is the idempotency guard.
type minuteRow struct {
	orders, cancels, trades int64
	volumeLots              int64
	notionalMinor           int64
	// bookLevelsEnd stays nil always today: no event kind carries a total resting level count.
	// BookDelta reports only the levels a command changed, not the book's size, so there is
	// nothing here to derive it from without reading engine state outside the event stream,
	// which the card asks not to do. Left wired so a future event that does carry it needs only
	// to set this field.
	bookLevelsEnd *int32
	lastSeq       uint64
}

// addMinute folds one event into the minute bucket its timestamp falls in, creating the pending
// row on first touch.
func (p *pending) addMinute(tenant engine.TenantID, market engine.MarketID, atNanos int64, seq uint64, f func(*minuteRow)) {
	if p.minutes == nil {
		p.minutes = map[minuteKey]minuteRow{}
	}
	key := minuteKey{tenant, market, bucketOf(atNanos)}
	row := p.minutes[key]
	f(&row)
	if seq > row.lastSeq {
		row.lastSeq = seq
	}
	p.minutes[key] = row
}

// minuteTime turns a minute-aligned unix second bucket into the timestamptz the table stores.
func minuteTime(bucket int64) time.Time {
	return time.Unix(bucket, 0).UTC()
}

// Hourly rollups: the retention sweep's own half of M5.4's billing window (raw minutes 30
// days, hourly rollups 13 months). Unlike market_minutes, which the projector folds
// incrementally off the event stream, market_hours is built entirely from market_minutes: a
// full recompute of every complete hour still present there, upserted so a stale rerun changes
// nothing once that hour's minute rows are gone (see rollHoursSQL). This keeps the whole thing
// out of the collect/flush path: no new event kind, no new idempotency guard, just a batch job
// that reads one projection table and writes another.

// rollHoursSQL recomputes market_hours from every market_minutes row whose hour is complete:
// the caller passes rollCutoff = now - 1h1m, and an hour with start H is complete exactly when
// H + 1h < now - 1m, i.e. H < rollCutoff. The WHERE clause filters on the hour's own start
// (date_trunc('hour', minute)), not on each minute's own timestamp, so every minute belonging
// to a complete hour is included regardless of where in that hour it falls. Grouping by
// date_trunc('hour', minute) and upserting the full recompute is what makes rerunning this
// idempotent: once an hour's minute rows are deleted, the GROUP BY simply stops producing that
// hour and the existing market_hours row is left exactly as it was.
const rollHoursSQL = `
	INSERT INTO market_hours (tenant_id, market_id, hour, orders, cancels, trades, volume_lots,
		notional_minor, book_levels_end, ws_subs_end, minutes_rolled)
	SELECT tenant_id, market_id, date_trunc('hour', minute) AS hour,
	       SUM(orders), SUM(cancels), SUM(trades), SUM(volume_lots), SUM(notional_minor),
	       (array_agg(book_levels_end ORDER BY minute DESC)
	           FILTER (WHERE book_levels_end IS NOT NULL))[1],
	       (array_agg(ws_subs_end ORDER BY minute DESC)
	           FILTER (WHERE ws_subs_end IS NOT NULL))[1],
	       COUNT(*)::int
	  FROM market_minutes
	 WHERE date_trunc('hour', minute) < $1
	 GROUP BY tenant_id, market_id, date_trunc('hour', minute)
	ON CONFLICT (tenant_id, market_id, hour) DO UPDATE SET
		orders         = excluded.orders,
		cancels        = excluded.cancels,
		trades         = excluded.trades,
		volume_lots    = excluded.volume_lots,
		notional_minor = excluded.notional_minor,
		book_levels_end = excluded.book_levels_end,
		ws_subs_end     = excluded.ws_subs_end,
		minutes_rolled  = excluded.minutes_rolled`

// deleteRolledMinutesSQL deletes market_minutes rows past the minutes retention window, but
// only the ones whose hour already has a market_hours row: a minute is never trimmed ahead of
// the rollup that is its only remaining record.
const deleteRolledMinutesSQL = `
	DELETE FROM market_minutes WHERE ctid IN
		(SELECT mm.ctid FROM market_minutes mm
		   JOIN market_hours mh ON mh.tenant_id = mm.tenant_id AND mh.market_id = mm.market_id
		    AND mh.hour = date_trunc('hour', mm.minute)
		  WHERE mm.minute < $1 LIMIT 10000)`

// deleteOldHoursSQL deletes market_hours rows past the hours retention window (default 395
// days, the "13 months" M5.4 promises billing).
const deleteOldHoursSQL = `
	DELETE FROM market_hours WHERE ctid IN
		(SELECT ctid FROM market_hours WHERE hour < $1 LIMIT 10000)`

// rollHours upserts market_hours for every hour whose start is before cutoff (the caller passes
// now - 1h1m, so an hour counts as complete once its own end is more than a minute in the
// past). It reports the rows the upsert touched (insert or update alike); zero is not an error,
// just nothing new to roll.
func (r *Retention) rollHours(ctx context.Context, cutoff time.Time) (int64, error) {
	tag, err := r.store.pool.Exec(ctx, rollHoursSQL, cutoff)
	if err != nil {
		return 0, fmt.Errorf("store: retention rolling market_hours: %w", err)
	}
	return tag.RowsAffected(), nil
}

// deleteRolledMinutes trims market_minutes rows older than cutoff whose hour is already rolled,
// in batches of sweepBatch, exactly like every other retention delete.
func (r *Retention) deleteRolledMinutes(ctx context.Context, cutoff time.Time) (int64, error) {
	var total int64
	for {
		tag, err := r.store.pool.Exec(ctx, deleteRolledMinutesSQL, cutoff)
		if err != nil {
			return total, fmt.Errorf("store: retention on market_minutes: %w", err)
		}
		total += tag.RowsAffected()
		if tag.RowsAffected() < sweepBatch {
			return total, nil
		}
		if ctx.Err() != nil {
			return total, ctx.Err()
		}
	}
}

// deleteOldHours trims market_hours rows older than cutoff, in batches of sweepBatch.
func (r *Retention) deleteOldHours(ctx context.Context, cutoff time.Time) (int64, error) {
	var total int64
	for {
		tag, err := r.store.pool.Exec(ctx, deleteOldHoursSQL, cutoff)
		if err != nil {
			return total, fmt.Errorf("store: retention on market_hours: %w", err)
		}
		total += tag.RowsAffected()
		if tag.RowsAffected() < sweepBatch {
			return total, nil
		}
		if ctx.Err() != nil {
			return total, ctx.Err()
		}
	}
}
