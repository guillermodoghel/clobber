package feed

// The renderer: one goroutine per connection that owns every piece of subscription state and
// turns engine events into wire frames. It is the only place the prev chain lives, so the chain
// invariant is easy to state: last[stream] advances exactly when a gap-checked frame for that
// stream is enqueued, and every such frame carries the previous value as prev. A frame with no
// prev is the first on its stream for this connection: its own anchor.
//
// Subscription anchoring reuses the fanout's one guarantee: Gateway.SubscribeAnchored registers
// the Sub at the exact position on the engine's stream where the anchor (gateway.FeedAnchor: the
// snapshot and the seq anchors captured for every market, one consistent cut) was taken, so
// the first delta after the snapshot is the snapshot's seq plus one. Later subscribes are a
// plain FeedAnchor read: the stream is already flowing, the anchor read is still a consistent
// cut, and events queued from before the cut are discarded by the seq check (an event at or
// below last[market] is already inside the snapshot or before the anchor).

import (
	"time"

	"github.com/coder/websocket"

	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/gateway"
)

// marketMeta is what rendering a market's events needs: the symbol frames carry and the two
// scales that turn integers into decimal strings.
type marketMeta struct {
	symbol     string
	priceScale uint8
	qtyScale   uint8
}

// renderState is owned by the renderer goroutine, exclusively.
type renderState struct {
	perMarket  map[engine.MarketID]map[string]bool // named subscriptions
	allChans   map[string]bool                     // subscriptions with no markets array
	balancesOn bool                                // any balances subscription admits env frames

	last    map[engine.MarketID]uint64 // prev chain per market stream
	lastEnv uint64                     // prev chain for the environment stream

	info     map[engine.MarketID]marketMeta
	curScale map[engine.CurrencyCode]uint8
	outcome  map[engine.MarketID]string // resolved outcome, for the settled frame

	// Derived channel state (derived.go), swept on the throttle cadence.
	tickers map[engine.MarketID]*tickerAgg
	candles map[engine.MarketID]map[int64]*candleAgg
}

func newRenderState() *renderState {
	return &renderState{
		perMarket: make(map[engine.MarketID]map[string]bool),
		allChans:  make(map[string]bool),
		last:      make(map[engine.MarketID]uint64),
		info:      make(map[engine.MarketID]marketMeta),
		curScale:  make(map[engine.CurrencyCode]uint8),
		outcome:   make(map[engine.MarketID]string),
		tickers:   make(map[engine.MarketID]*tickerAgg),
		candles:   make(map[engine.MarketID]map[int64]*candleAgg),
	}
}

func (rs *renderState) on(market engine.MarketID, channel string) bool {
	return rs.allChans[channel] || rs.perMarket[market][channel]
}

// render is the renderer goroutine.
func (c *conn) render() {
	rs := newRenderState()
	var sub *gateway.Sub
	var events chan []engine.Event // nil until the first subscribe; nil blocks in select
	defer func() {
		if sub != nil {
			c.s.cell.Unsubscribe(sub)
		}
	}()

	derived := time.NewTicker(c.s.derivedEvery)
	defer derived.Stop()

	for {
		select {
		case <-c.ctx.Done():
			return
		case op := <-c.subOps:
			created, ok := c.subscribe(rs, sub, op)
			if !ok {
				return
			}
			if sub == nil && created != nil {
				sub, events = created, created.C
			}
		case <-derived.C:
			c.sweepDerived(rs)
		case batch, ok := <-events:
			if !ok {
				// The fanout closed the channel: either this connection stopped draining (the
				// drop, our 4009) or the cell is shutting down.
				if sub.Dropped() {
					c.close(closeSlowConsumer, "client too slow")
				} else {
					c.close(websocket.StatusGoingAway, "shutting down")
				}
				return
			}
			for i := range batch {
				c.renderEvent(rs, &batch[i])
			}
		}
	}
}

// pendingSnapshot is a book snapshot captured inside the subscribe closure, rendered after.
type pendingSnapshot struct {
	market     engine.MarketID
	seq        uint64
	bids, asks []engine.Level
}

// subscribe processes one subscribe op: validates, resolves, anchors, acks. The returned Sub is
// non-nil when this call created the connection's subscription. False means the connection is
// finished (a 4003 was sent).
func (c *conn) subscribe(rs *renderState, sub *gateway.Sub, op clientOp) (*gateway.Sub, bool) {
	channels := make([]string, 0, len(op.Channels))
	seen := map[string]bool{}
	for _, ch := range op.Channels {
		if !c.s.knownChannel(ch) || seen[ch] {
			continue // not accepted; the ack says so by omission
		}
		if privateChannel(ch) && c.grant.account == "" {
			c.close(closePrivateNoAcc, "private channel requires an authenticated account")
			return nil, false
		}
		seen[ch] = true
		channels = append(channels, ch)
	}

	wantsBook := seen[chanBook]
	wantsTicker := seen[chanTicker]
	var (
		accepted  []engine.MarketID
		symbols   []string
		snapshots []pendingSnapshot
	)

	// The anchor: resolve names, capture metadata, seq anchors and book snapshots, all in one
	// consistent cut of engine state (gateway.FeedAnchor), taken at the position on the stream
	// where the subscription registers when this is the connection's first subscribe.
	req := gateway.FeedAnchorReq{
		Tenant:      c.grant.tenant,
		GrantMarket: c.grant.market,
		Refs:        op.Markets,
		WantBook:    wantsBook,
	}
	var created *gateway.Sub
	var anchored gateway.FeedAnchorResp
	var err error
	if sub == nil {
		created = &gateway.Sub{
			Tenant:       c.grant.tenant,
			Account:      c.grant.account,
			TenantStream: true,
		}
		if c.grant.market != "" {
			created.Markets = []engine.MarketID{c.grant.market}
		} else {
			created.AllMarkets = true
		}
		anchored, err = c.s.cell.SubscribeAnchored(created, req)
	} else {
		anchored, err = c.s.cell.FeedAnchor(req)
	}
	if err != nil {
		c.close(websocket.StatusGoingAway, "shutting down")
		return nil, false
	}
	for _, m := range anchored.Markets {
		if wantsTicker {
			// Prime the first sweep: a fresh ticker subscriber gets the current top of book
			// within one cadence instead of waiting for the market to move.
			if rs.tickers[m.ID] == nil {
				rs.tickers[m.ID] = &tickerAgg{}
			}
			rs.tickers[m.ID].dirty = true
		}
		if _, ok := rs.info[m.ID]; !ok {
			rs.info[m.ID] = marketMeta{symbol: m.Symbol, priceScale: m.PriceScale, qtyScale: m.QtyScale}
		}
		if wantsBook {
			// A snapshot re-anchors the chain at its own seq, including on a REPEATED
			// subscribe: that is the WebSocket-native resync, and the one a client holding
			// only a publishable key has (REST refuses pk_). Events between the old anchor
			// and the new one are inside the snapshot and the seq check discards them.
			// Monotone by construction: last only ever held delivered seqs, all <= Seq.
			rs.last[m.ID] = m.Seq
			snapshots = append(snapshots, pendingSnapshot{m.ID, m.Seq, m.Bids, m.Asks})
		} else if _, ok := rs.last[m.ID]; !ok {
			rs.last[m.ID] = m.Seq
		}
		if m.Named {
			accepted = append(accepted, m.ID)
			symbols = append(symbols, m.Symbol)
		}
	}

	// Record what the accepted subscription covers.
	if len(op.Markets) == 0 {
		for _, ch := range channels {
			rs.allChans[ch] = true
		}
	} else {
		for _, id := range accepted {
			set := rs.perMarket[id]
			if set == nil {
				set = make(map[string]bool)
				rs.perMarket[id] = set
			}
			for _, ch := range channels {
				set[ch] = true
			}
		}
	}
	if seen[chanBalances] {
		rs.balancesOn = true
	}

	c.enqueue(subscribedFrame{Type: "subscribed", Channels: channels, Markets: symbols})
	now := rfc3339(time.Now().UnixNano())
	for _, snap := range snapshots {
		meta := rs.info[snap.market]
		c.enqueue(snapshotFrame{
			Channel: chanBook,
			Type:    "snapshot",
			Market:  meta.symbol,
			Symbol:  meta.symbol,
			Seq:     snap.seq,
			Bids:    renderLevels(snap.bids, meta),
			Asks:    renderLevels(snap.asks, meta),
			AsOf:    now,
		})
	}
	return created, true
}

func renderLevels(levels []engine.Level, meta marketMeta) []bookLevel {
	out := make([]bookLevel, 0, len(levels))
	for _, l := range levels {
		out = append(out, bookLevel{
			gateway.FormatPrice(l.Price, meta.priceScale),
			gateway.FormatQty(l.Size, meta.qtyScale),
		})
	}
	return out
}

// renderEvent turns one engine event into zero or more frames.
func (c *conn) renderEvent(rs *renderState, ev *engine.Event) {
	// Tenant-scoped events ride the environment stream.
	if ev.Market == "" {
		c.renderEnvEvent(rs, ev)
		return
	}

	// A market event at or below the anchor predates the subscription (or is inside the
	// snapshot); the chain only moves forward.
	if last, ok := rs.last[ev.Market]; ok && ev.Seq <= last {
		return
	}

	switch body := ev.Body.(type) {
	case engine.MarketCreated:
		// No frame (the markets channel carries transitions), but the new market starts its
		// chain here and its metadata comes free with the event.
		if _, ok := rs.info[ev.Market]; !ok {
			rs.info[ev.Market] = marketMeta{
				symbol:     body.Symbol,
				priceScale: c.currencyScale(rs, body.SettlementCurrency),
				qtyScale:   body.QtyScale,
			}
		}
		if _, ok := rs.last[ev.Market]; !ok {
			rs.last[ev.Market] = ev.Seq
		}

	case engine.Trade:
		c.observeTrade(rs, ev, body)
		if !rs.on(ev.Market, chanTrades) {
			return
		}
		meta, ok := c.meta(rs, ev.Market)
		if !ok {
			return
		}
		c.deliver(rs, ev, &tradeFrame{
			Channel:   chanTrades,
			Market:    meta.symbol,
			Seq:       ev.Seq,
			Prev:      rs.last[ev.Market],
			Price:     gateway.FormatPrice(body.Price, meta.priceScale),
			Qty:       gateway.FormatQty(body.Qty, meta.qtyScale),
			TakerSide: body.TakerSide.String(),
			TS:        rfc3339(ev.At),
		})

	case engine.BookDelta:
		c.observeBook(rs, ev)
		if !rs.on(ev.Market, chanBook) {
			return
		}
		meta, ok := c.meta(rs, ev.Market)
		if !ok {
			return
		}
		c.deliver(rs, ev, &deltaFrame{
			Channel: chanBook,
			Market:  meta.symbol,
			Seq:     ev.Seq,
			Prev:    rs.last[ev.Market],
			Bids:    renderLevels(body.Bids, meta),
			Asks:    renderLevels(body.Asks, meta),
		})

	case engine.Fill:
		if !rs.on(ev.Market, chanOrders) {
			return
		}
		meta, ok := c.meta(rs, ev.Market)
		if !ok {
			return
		}
		c.deliver(rs, ev, &orderFrame{
			Channel:      chanOrders,
			Event:        "fill",
			Market:       meta.symbol,
			Seq:          ev.Seq,
			Prev:         rs.last[ev.Market],
			Order:        string(body.Order),
			Price:        gateway.FormatPrice(body.Price, meta.priceScale),
			Qty:          gateway.FormatQty(body.Qty, meta.qtyScale),
			RemainingQty: gateway.FormatQty(body.RemainingQty, meta.qtyScale),
			Liquidity:    body.Liquidity.String(),
			Fee:          gateway.FormatAmount(body.Fee, meta.priceScale),
			TS:           rfc3339(ev.At),
		})

	case engine.OrderAccepted:
		if !rs.on(ev.Market, chanOrders) {
			return
		}
		meta, ok := c.meta(rs, ev.Market)
		if !ok {
			return
		}
		f := &orderFrame{
			Channel:       chanOrders,
			Event:         "accepted",
			Market:        meta.symbol,
			Seq:           ev.Seq,
			Prev:          rs.last[ev.Market],
			Order:         string(body.Order),
			ClientOrderID: body.ClientOrderID,
			Side:          body.Side.String(),
			Type:          body.OrderTp.String(),
			Qty:           gateway.FormatQty(body.Qty, meta.qtyScale),
			Status:        body.Status.String(),
			TS:            rfc3339(ev.At),
		}
		if body.OrderTp == engine.OrderTypeLimit {
			f.Price = gateway.FormatPrice(body.Price, meta.priceScale)
		}
		c.deliver(rs, ev, f)

	case engine.OrderCancelled:
		if !rs.on(ev.Market, chanOrders) {
			return
		}
		meta, ok := c.meta(rs, ev.Market)
		if !ok {
			return
		}
		c.deliver(rs, ev, &orderFrame{
			Channel:       chanOrders,
			Event:         "cancelled",
			Market:        meta.symbol,
			Seq:           ev.Seq,
			Prev:          rs.last[ev.Market],
			Order:         string(body.Order),
			ClientOrderID: body.ClientOrderID,
			RemainingQty:  gateway.FormatQty(body.RemainingQty, meta.qtyScale),
			Reason:        cancelReasonWire(body.Reason),
			TS:            rfc3339(ev.At),
		})

	case engine.OrderExpired:
		if !rs.on(ev.Market, chanOrders) {
			return
		}
		meta, ok := c.meta(rs, ev.Market)
		if !ok {
			return
		}
		c.deliver(rs, ev, &orderFrame{
			Channel:       chanOrders,
			Event:         "expired",
			Market:        meta.symbol,
			Seq:           ev.Seq,
			Prev:          rs.last[ev.Market],
			Order:         string(body.Order),
			ClientOrderID: body.ClientOrderID,
			RemainingQty:  gateway.FormatQty(body.RemainingQty, meta.qtyScale),
			TS:            rfc3339(ev.At),
		})

	case engine.OrderRejected:
		// The engine today refuses orders with an error rather than emitting this event, but
		// the contract publishes the frame, so the rendering exists. No seq, no prev, no chain
		// movement: a rejected order never reached the book.
		if !rs.on(ev.Market, chanOrders) {
			return
		}
		meta, ok := c.meta(rs, ev.Market)
		if !ok {
			return
		}
		c.enqueue(&orderFrame{
			Channel:       chanOrders,
			Event:         "rejected",
			Market:        meta.symbol,
			Order:         string(body.Order),
			ClientOrderID: body.ClientOrderID,
			RejectReason:  body.Reason,
			TS:            rfc3339(ev.At),
		})

	case engine.BalanceChanged:
		if !rs.on(ev.Market, chanBalances) {
			return
		}
		// The balances channel speaks money, like the REST endpoint it mirrors: position
		// (contract asset) changes are visible through fills and order events instead.
		if !body.Asset.IsCurrency() {
			return
		}
		meta, ok := c.meta(rs, ev.Market)
		if !ok {
			return
		}
		scale := c.currencyScale(rs, body.Asset.Currency)
		c.deliver(rs, ev, &balanceFrame{
			Channel:   chanBalances,
			Account:   string(body.Account),
			Market:    meta.symbol,
			Seq:       ev.Seq,
			Prev:      rs.last[ev.Market],
			Event:     balanceReasonWire(body.Reason),
			Currency:  string(body.Asset.Currency),
			Total:     gateway.FormatAmount(body.Total, scale),
			Held:      gateway.FormatAmount(body.Held, scale),
			Available: gateway.FormatAmount(body.Total-body.Held, scale),
			TS:        rfc3339(ev.At),
		})

	case engine.MarketUpdated:
		if !rs.on(ev.Market, chanMarkets) {
			return
		}
		meta, ok := c.meta(rs, ev.Market)
		if !ok {
			return
		}
		c.deliver(rs, ev, &marketFrame{
			Channel: chanMarkets,
			Market:  meta.symbol,
			Seq:     ev.Seq,
			Prev:    rs.last[ev.Market],
			Event:   statusTransitionWire(body.Status),
			Status:  body.Status.String(),
			TS:      rfc3339(ev.At),
		})

	case engine.MarketResolved:
		rs.outcome[ev.Market] = outcomeWire(body.Outcome, rs, c, ev.Market)
		if !rs.on(ev.Market, chanMarkets) {
			return
		}
		meta, ok := c.meta(rs, ev.Market)
		if !ok {
			return
		}
		c.deliver(rs, ev, &marketFrame{
			Channel: chanMarkets,
			Market:  meta.symbol,
			Seq:     ev.Seq,
			Prev:    rs.last[ev.Market],
			Event:   "resolved",
			Status:  "resolved",
			Outcome: rs.outcome[ev.Market],
			TS:      rfc3339(ev.At),
		})

	case engine.MarketSettled:
		if !rs.on(ev.Market, chanMarkets) {
			return
		}
		meta, ok := c.meta(rs, ev.Market)
		if !ok {
			return
		}
		c.deliver(rs, ev, &marketFrame{
			Channel: chanMarkets,
			Market:  meta.symbol,
			Seq:     ev.Seq,
			Prev:    rs.last[ev.Market],
			Event:   "settled",
			Status:  "settled",
			Outcome: rs.outcome[ev.Market], // empty (omitted) when resolution predates us
			TS:      rfc3339(ev.At),
		})
	}
}

// renderEnvEvent handles the tenant-scoped stream: balance changes with no market, accounts
// being created, currencies being configured. Delivered on balances whatever the market filter
// says, per the contract.
func (c *conn) renderEnvEvent(rs *renderState, ev *engine.Event) {
	switch body := ev.Body.(type) {
	case engine.CurrencyConfigured:
		rs.curScale[body.Code] = body.Scale

	case engine.BalanceChanged:
		if !rs.balancesOn || !body.Asset.IsCurrency() {
			return
		}
		scale := c.currencyScale(rs, body.Asset.Currency)
		f := &balanceFrame{
			Channel:   chanBalances,
			Account:   string(body.Account),
			Seq:       ev.Seq,
			Prev:      rs.lastEnv,
			Event:     balanceReasonWire(body.Reason),
			Currency:  string(body.Asset.Currency),
			Total:     gateway.FormatAmount(body.Total, scale),
			Held:      gateway.FormatAmount(body.Held, scale),
			Available: gateway.FormatAmount(body.Total-body.Held, scale),
			TS:        rfc3339(ev.At),
		}
		rs.lastEnv = ev.Seq
		c.enqueue(f)

	case engine.AccountCreated:
		if !rs.balancesOn {
			return
		}
		f := &balanceFrame{
			Channel: chanBalances,
			Account: string(body.Account),
			Seq:     ev.Seq,
			Prev:    rs.lastEnv,
			Event:   "account_created",
			TS:      rfc3339(ev.At),
		}
		rs.lastEnv = ev.Seq
		c.enqueue(f)
	}
}

// deliver enqueues a gap-checked market frame and advances the chain. The frame's Prev was
// filled from rs.last before this call; the order matters and lives in one place on purpose.
func (c *conn) deliver(rs *renderState, ev *engine.Event, frame any) {
	rs.last[ev.Market] = ev.Seq
	c.enqueue(frame)
}

// meta returns a market's rendering metadata, lazily loading it for markets that existed before
// this connection subscribed via an all-markets filter. The load is a cold path: subscribe
// anchors populate everything they cover.
func (c *conn) meta(rs *renderState, id engine.MarketID) (marketMeta, bool) {
	if m, ok := rs.info[id]; ok {
		return m, true
	}
	got, err := c.s.reads().MarketScales(gateway.MarketScalesReq{Tenant: c.grant.tenant, Markets: []engine.MarketID{id}})
	if err != nil || len(got.Scales) == 0 {
		return marketMeta{}, false
	}
	sc := got.Scales[0]
	meta := marketMeta{symbol: sc.Symbol, priceScale: sc.Scale, qtyScale: sc.QtyScale}
	rs.info[id] = meta
	return meta, true
}

// currencyScale resolves a currency's scale from the cache, loading it once when cold.
func (c *conn) currencyScale(rs *renderState, code engine.CurrencyCode) uint8 {
	if s, ok := rs.curScale[code]; ok {
		return s
	}
	scale := uint8(2) // the gateway's own legacy fallback for pre-configuration currencies
	if got, err := c.s.reads().CurrencyScale(gateway.CurrencyScaleReq{Tenant: c.grant.tenant, Code: code}); err == nil && got.Found {
		scale = got.Scale
	}
	rs.curScale[code] = scale
	return scale
}

// currencyScaleIn is currencyScale for callers already inside a read closure.
func currencyScaleIn(st *engine.State, t engine.TenantID, code engine.CurrencyCode) uint8 {
	if s, ok := st.CurrencyScale(t, code); ok {
		return s
	}
	return 2
}

// cancelReasonWire maps the engine's cancel reasons to the contract's vocabulary.
func cancelReasonWire(r engine.CancelReason) string {
	switch r {
	case engine.CancelByUser:
		return "requested"
	case engine.CancelBySelfTrade:
		return "self_trade_prevention"
	case engine.CancelByResolution:
		return "market_resolved"
	default:
		return r.String()
	}
}

// balanceReasonWire maps ledger reasons to the contract's balances-frame vocabulary, which the
// engine owns (the ledger endpoint speaks the same names).
func balanceReasonWire(r engine.BalanceChangeReason) string { return r.Wire() }

// statusTransitionWire names a status change the way the contract's markets channel does:
// opened, halted, closed. resolved and settled arrive as their own events.
func statusTransitionWire(s engine.MarketStatus) string {
	if s == engine.MarketStatusOpen {
		return "opened"
	}
	return s.String()
}

// outcomeWire renders an outcome: yes/no/void by name, scalar by its settlement value in the
// market's own price scale.
func outcomeWire(o engine.Outcome, rs *renderState, c *conn, market engine.MarketID) string {
	if o.Kind == engine.OutcomeScalar {
		if meta, ok := c.meta(rs, market); ok {
			return gateway.FormatPrice(o.Value, meta.priceScale)
		}
		return gateway.FormatPrice(o.Value, 2)
	}
	return o.Kind.String()
}

// rfc3339 renders unix nanoseconds the way the contract speaks time, matching the gateway's own
// rendering so one parser serves REST and feed alike.
func rfc3339(unixNanos int64) string {
	return time.Unix(0, unixNanos).UTC().Format(time.RFC3339Nano)
}
