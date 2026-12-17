package feed

// The derived channels: ticker and candles.{interval}. Both are computed rather than emitted by
// the engine, throttled on the server's cadence (the contract publishes once per second), exempt
// from gap checking, and carry no prev; the seq each frame carries is an anchor, not a counter.
//
// The mechanics live on the renderer goroutine, which already sees every event of the tenant, so
// no shared state exists between connections. Per throttle tick the renderer sweeps what turned
// dirty since the last tick: for the ticker, one read closure captures top of book for every
// dirty market at a consistent cut, and the projection contributes volume_24h (omitted, never
// guessed, when the projection is absent or does not answer); for candles, the forming bucket is
// re-read from the projection's candles_1m and the trades this connection observed but the
// projector has not flushed yet are folded on top, with the same integer arithmetic the store
// uses, so the frame is the projection's own candle plus a sub-second fresh tail.
//
// The honest edge of that design: trades that landed in the forming bucket before this
// connection's subscribe anchor AND after the projector's watermark (a window of one projector
// flush, sub-second) are in neither the base nor the tail, so a frame emitted in that window can
// undercount briefly. It converges as soon as the projector flushes, because the base row then
// covers everything up to the anchor. Recorded in DECISIONS rather than fixed: closing it needs
// a journal-seq handshake between feed and store that no chart can see the absence of.
//
// If profiling ever shows the per-connection sweep queries hurting (many connections watching
// the same busy market), the escape hatch is one shared per-market sweep owned by the Server,
// fanning rendered frames to subscribed connections. Not built: connections are few and the
// queries are one indexed row each.

import (
	"context"
	"time"

	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/gateway"
)

// derivedQueryTimeout bounds a sweep's projection queries so a slow database stalls derived
// frames, never the connection: the renderer keeps draining events after at most this long.
const derivedQueryTimeout = 2 * time.Second

// tickerAgg is one market's between-sweeps ticker state.
type tickerAgg struct {
	dirty     bool
	lastPrice engine.Price
	hasLast   bool
}

// candleAgg is one (market, interval)'s forming bucket: the trades observed on this connection
// that may not be in the projection yet. tail is pruned every sweep against the base row's
// last_seq, so it holds at most one projector flush worth of trades.
type candleAgg struct {
	bucket int64 // unix second of the forming bucket's open
	tail   []tailTrade
	dirty  bool
}

type tailTrade struct {
	seq   uint64
	price engine.Price
	qty   engine.Qty
	at    int64
}

// observeTrade folds one trade event into the derived state. Called by the renderer for every
// trade of the tenant, before any channel filtering: a ticker subscriber needs last_price even
// when trades is not subscribed.
func (c *conn) observeTrade(rs *renderState, ev *engine.Event, body engine.Trade) {
	if rs.on(ev.Market, chanTicker) {
		ta := rs.tickers[ev.Market]
		if ta == nil {
			ta = &tickerAgg{}
			rs.tickers[ev.Market] = ta
		}
		ta.lastPrice, ta.hasLast, ta.dirty = body.Price, true, true
	}
	for name, secs := range candleChannels {
		if !rs.on(ev.Market, name) {
			continue
		}
		bucket := ev.At / int64(time.Second)
		bucket -= bucket % secs
		aggs := rs.candles[ev.Market]
		if aggs == nil {
			aggs = make(map[int64]*candleAgg)
			rs.candles[ev.Market] = aggs
		}
		agg := aggs[secs]
		if agg == nil {
			agg = &candleAgg{bucket: bucket}
			aggs[secs] = agg
		}
		if agg.bucket != bucket {
			// Rollover: the previous bucket's final frame went out on the last sweep that saw it;
			// the new bucket starts its own tail.
			agg.bucket, agg.tail = bucket, agg.tail[:0]
		}
		agg.tail = append(agg.tail, tailTrade{ev.Seq, body.Price, body.Qty, ev.At})
		agg.dirty = true
	}
}

// observeBook marks a market's ticker dirty on any book movement, so best bid and ask stay live
// between trades.
func (c *conn) observeBook(rs *renderState, ev *engine.Event) {
	if !rs.on(ev.Market, chanTicker) {
		return
	}
	ta := rs.tickers[ev.Market]
	if ta == nil {
		ta = &tickerAgg{}
		rs.tickers[ev.Market] = ta
	}
	ta.dirty = true
}

// sweepDerived runs once per throttle tick and emits one frame per dirty market or bucket.
func (c *conn) sweepDerived(rs *renderState) {
	c.sweepTickers(rs)
	c.sweepCandles(rs)
}

func (c *conn) sweepTickers(rs *renderState) {
	var dirty []engine.MarketID
	for id, ta := range rs.tickers {
		if ta.dirty {
			dirty = append(dirty, id)
		}
	}
	if len(dirty) == 0 {
		return
	}

	// One consistent cut for every dirty market's top of book.
	cut, err := c.s.reads().TopOfBook(gateway.TopOfBookReq{Tenant: c.grant.tenant, Markets: dirty})
	if err != nil {
		return // shutting down
	}
	tops := make(map[engine.MarketID]gateway.MarketTop, len(cut.Tops))
	for _, t := range cut.Tops {
		tops[t.Market] = t
	}

	now := time.Now()
	for _, id := range dirty {
		ta := rs.tickers[id]
		ta.dirty = false
		t, ok := tops[id]
		if !ok {
			continue
		}
		meta, ok := c.meta(rs, id)
		if !ok {
			continue
		}
		f := &tickerFrame{
			Channel: chanTicker,
			Market:  meta.symbol,
			Seq:     t.Seq,
			TS:      rfc3339(now.UnixNano()),
		}
		if t.HasBid {
			f.BestBid = gateway.FormatPrice(t.Bid.Price, meta.priceScale)
			f.BidQty = gateway.FormatQty(t.Bid.Size, meta.qtyScale)
		}
		if t.HasAsk {
			f.BestAsk = gateway.FormatPrice(t.Ask.Price, meta.priceScale)
			f.AskQty = gateway.FormatQty(t.Ask.Size, meta.qtyScale)
		}
		if ta.hasLast {
			f.LastPrice = gateway.FormatPrice(ta.lastPrice, meta.priceScale)
		}
		if c.s.history != nil {
			ctx, cancel := context.WithTimeout(c.ctx, derivedQueryTimeout)
			stats, err := c.s.history.MarketStats(ctx, c.grant.tenant, id, now.Add(-24*time.Hour).UnixNano())
			cancel()
			if err == nil {
				f.Volume24h = gateway.FormatQty(stats.Volume24h, meta.qtyScale)
				if !ta.hasLast && stats.HasLast {
					f.LastPrice = gateway.FormatPrice(stats.LastPrice, meta.priceScale)
				}
			}
		}
		c.enqueue(f)
	}
}

func (c *conn) sweepCandles(rs *renderState) {
	for id, aggs := range rs.candles {
		for secs, agg := range aggs {
			if !agg.dirty {
				continue
			}
			agg.dirty = false
			meta, ok := c.meta(rs, id)
			if !ok {
				continue
			}

			// The base: the projection's own row for the forming bucket. knownChannel refused
			// candle subscriptions on a history-less server, so history is non-nil here; a query
			// that fails leaves the base empty and the frame still goes out from the tail, which
			// is the same degradation direction as everything projection-backed.
			var base gateway.HistCandle
			hasBase := false
			ctx, cancel := context.WithTimeout(c.ctx, derivedQueryTimeout)
			rows, err := c.s.history.Candles(ctx, c.grant.tenant, id, secs, agg.bucket, agg.bucket+secs)
			cancel()
			if err == nil && len(rows) > 0 {
				base, hasBase = rows[0], true
			}
			if hasBase {
				keep := agg.tail[:0]
				for _, tt := range agg.tail {
					if tt.seq > base.LastSeq {
						keep = append(keep, tt)
					}
				}
				agg.tail = keep
			}

			cd := base
			cd.Bucket = agg.bucket
			for _, tt := range agg.tail {
				if cd.Trades == 0 {
					cd.Open, cd.High, cd.Low, cd.FirstSeq = tt.price, tt.price, tt.price, tt.seq
				}
				if tt.price > cd.High {
					cd.High = tt.price
				}
				if tt.price < cd.Low {
					cd.Low = tt.price
				}
				cd.Close, cd.LastSeq = tt.price, tt.seq
				cd.Volume += tt.qty
				cd.Trades++
			}
			if cd.Trades == 0 {
				continue
			}
			c.enqueue(&candleFrame{
				Channel: candleChanName(secs),
				Market:  meta.symbol,
				Seq:     cd.LastSeq,
				Time:    time.Unix(cd.Bucket, 0).UTC().Format(time.RFC3339),
				Open:    gateway.FormatPrice(cd.Open, meta.priceScale),
				High:    gateway.FormatPrice(cd.High, meta.priceScale),
				Low:     gateway.FormatPrice(cd.Low, meta.priceScale),
				Close:   gateway.FormatPrice(cd.Close, meta.priceScale),
				Volume:  gateway.FormatQty(cd.Volume, meta.qtyScale),
				Trades:  cd.Trades,
				Closed:  time.Now().Unix() >= cd.Bucket+secs,
			})
		}
	}
}
