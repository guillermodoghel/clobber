package store

// The candles read: 1m rows served as stored, wider intervals aggregated at read time from the
// same rows (DECISIONS, "Candles: the published readings"). The rollup's open comes from the row
// with the smallest first_seq and its close from the row with the largest last_seq, so it never
// depends on arrival or storage order; everything is integer arithmetic on the scaled values the
// engine produced.

import (
	"context"
	"fmt"

	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/gateway"
)

func (s *Store) Candles(ctx context.Context, tenant engine.TenantID, market engine.MarketID, intervalSec, fromSec, toSec int64) ([]gateway.HistCandle, error) {
	// One query serves every interval: for 60 the GROUP BY collapses to the row itself and the
	// aggregates are identities over one row.
	rows, err := s.pool.Query(ctx, `
		SELECT (bucket - (bucket % $3)) AS rb,
		       (array_agg(open ORDER BY first_seq ASC))[1],
		       MAX(high), MIN(low),
		       (array_agg(close ORDER BY last_seq DESC))[1],
		       SUM(volume)::bigint, SUM(trades)::bigint, MIN(first_seq), MAX(last_seq)
		FROM candles_1m
		WHERE tenant_id = $1 AND market_id = $2 AND bucket >= $4 AND bucket < $5
		GROUP BY rb ORDER BY rb`,
		tenant, market, intervalSec, fromSec, toSec)
	if err != nil {
		return nil, fmt.Errorf("store: reading candles: %w", err)
	}
	defer rows.Close()
	out := []gateway.HistCandle{}
	for rows.Next() {
		var (
			c                      gateway.HistCandle
			open, high, low, close int64
			volume                 int64
			firstSeq, lastSeq      int64
		)
		if err := rows.Scan(&c.Bucket, &open, &high, &low, &close,
			&volume, &c.Trades, &firstSeq, &lastSeq); err != nil {
			return nil, fmt.Errorf("store: scanning candle: %w", err)
		}
		c.Open, c.High, c.Low, c.Close = engine.Price(open), engine.Price(high), engine.Price(low), engine.Price(close)
		c.Volume = engine.Qty(volume)
		c.FirstSeq, c.LastSeq = uint64(firstSeq), uint64(lastSeq)
		out = append(out, c)
	}
	return out, rows.Err()
}
