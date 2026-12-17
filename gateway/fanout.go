package gateway

// The event seam. Every event the engine emits already flows to exactly one place: the reply
// channel of whoever submitted the command. This file adds the second consumer, a broadcast that
// runs inside Cell.loop, so the WebSocket feed and the projection can observe events without the
// engine changing at all. engine/ stays at zero lines changed; the seam lives here on purpose.
//
// The one rule this file exists to keep: publishing NEVER blocks the engine goroutine, and it
// never panics (a panic here kills the engine goroutine and the cell with it, so: no map writes
// on the publish path beyond the fanout's own, no user callbacks, nothing that can throw). The
// only channel operation is a non-blocking send; a subscriber whose buffer is full is marked
// dropped and skipped forever, and its channel is closed so the consumer learns immediately.
// Whether a drop means "close the connection with 4009" (a feed conn) or "fall back to journal
// catch-up" (the projector) is the subscriber's policy, never the fanout's.
//
// Buffers are per subscriber, not a shared relay, so one slow consumer's drop is its own and
// never anybody else's: 4009 is a per-connection close code and the mechanism has to match. If
// profiling ever shows the per-subscriber loop is too hot, the escape hatch is a relay PER
// MARKET, never a single global one (a global relay moves the drop decision into a shared
// buffer, and one slow client would cause drops for everyone). Written down here so it is
// designed when needed rather than reinvented worse.
//
// The fanout is owned by the boundary client's reader goroutine, the one place the engine's
// stream is seen in order: publish runs there for every ack (before the submitter's waiter is
// released), and every mutation of the routing table arrives as a query callback on that same
// goroutine (Gateway.Subscribe / Gateway.Unsubscribe), positioned in the stream by the query's
// own response. No mutex, no atomics, and none needed. When the connection ends, the reader's
// last act closes every subscriber: the stream they were anchored on is over, and the WS resync
// path is how they come back.
//
// Encoding to JSON, decimal formatting, ticker throttling, heartbeats: all of that belongs in
// each connection's own goroutine, never here. The fanout hands out raw engine events.

import (
	"context"

	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/internal/boundary"
)

// Sub is one subscription: a filter plus the channel batches are delivered on. Fill in the
// filter fields, then hand the Sub to Cell.Subscribe; none of them may change afterwards.
type Sub struct {
	// Tenant scopes the subscription. The routing table is indexed by tenant first, so a Sub is
	// structurally outside every other tenant's candidate list: isolation by construction, not
	// by filtering.
	Tenant engine.TenantID

	// Account admits private events (fills, order lifecycle, balance changes, account creation)
	// whose subject is this account. A Sub with an empty Account receives no private events at
	// all, which is what makes a pk_ credential incapable of reading private data by type.
	Account engine.AccountID

	// Markets are the market streams this Sub follows. AllMarkets follows every market of the
	// tenant instead, which is how the feed serves a markets-channel subscription without a
	// markets array, and how orders/balances follow every market the account touches.
	Markets    []engine.MarketID
	AllMarkets bool

	// TenantStream admits tenant-scoped events, the ones with ev.Market == "" (credits landing,
	// accounts created, currencies configured). Private ones still require Account to match.
	TenantStream bool

	// Firehose admits every event of every tenant and exists for the projector, which is
	// trusted infrastructure inside this process. Nothing reachable from a network request may
	// ever construct a firehose Sub.
	Firehose bool

	// C receives event batches. The slice is shared with the submitting caller's reply and with
	// every other subscriber: read-only, never mutate (see cellResult). A closed C means the Sub
	// is finished: either Unsubscribe returned, or the Sub was dropped; Dropped() tells them
	// apart once C is closed.
	C chan []engine.Event

	// dropped and gen are owned by the engine goroutine. dropped may be read by the consumer
	// only after C is closed (the close is the happens-before edge). gen dedupes delivery when
	// one batch reaches the Sub through several indexes.
	dropped bool
	gen     uint64
}

// Dropped reports whether the fanout dropped this Sub because its buffer was full. Valid only
// after C is closed; before that the answer races with the engine goroutine.
func (s *Sub) Dropped() bool { return s.dropped }

// defaultSubBuffer is the per-subscriber batch buffer when the caller does not size C itself.
// Each entry is one command's worth of events, so 256 commands of headroom; a consumer that
// falls further behind than that is not keeping up, and the policy for that is the drop.
const defaultSubBuffer = 256

// fanout is the routing table. All fields are touched only on the engine goroutine.
type fanout struct {
	// byMarket[tenant][market], allMarkets[tenant] and byTenant[tenant] index the three ways a
	// Sub can match an event; a Sub can sit in several at once, and gen-based dedupe keeps one
	// batch from being delivered twice.
	byMarket   map[engine.TenantID]map[engine.MarketID][]*Sub
	allMarkets map[engine.TenantID][]*Sub
	byTenant   map[engine.TenantID][]*Sub
	firehose   []*Sub

	total int
	gen   uint64
}

func newFanout() *fanout {
	return &fanout{
		byMarket:   make(map[engine.TenantID]map[engine.MarketID][]*Sub),
		allMarkets: make(map[engine.TenantID][]*Sub),
		byTenant:   make(map[engine.TenantID][]*Sub),
	}
}

// publish routes one command's events to every matching subscriber. Runs on the engine
// goroutine, after a successful Apply, before the submitter's reply. Must never block and must
// never panic; the fast path with no subscribers is a counter check and a return.
func (f *fanout) publish(events []engine.Event) {
	if f.total == 0 || len(events) == 0 {
		return
	}
	f.gen++
	for _, s := range f.firehose {
		f.offer(s, events)
	}
	// All events of one batch share the command's tenant; markets can vary (and be empty), so
	// candidates are gathered per event. offer dedupes, so repeats are one comparison each.
	tenant := events[0].Tenant
	markets := f.byMarket[tenant]
	for i := range events {
		if events[i].Market == "" {
			for _, s := range f.byTenant[tenant] {
				f.offer(s, events)
			}
			continue
		}
		for _, s := range f.allMarkets[tenant] {
			f.offer(s, events)
		}
		if markets != nil {
			for _, s := range markets[events[i].Market] {
				f.offer(s, events)
			}
		}
	}
}

// offer delivers the batch to one Sub: dedupe, filter, non-blocking send. When every event is
// visible the shared slice is delivered as is; when only some are, a filtered copy is built,
// which is the one allocation on this path and only happens for mixed batches.
func (f *fanout) offer(s *Sub, events []engine.Event) {
	if s.gen == f.gen || s.dropped {
		return
	}
	s.gen = f.gen

	batch := events
	if !s.Firehose {
		visible := 0
		for i := range events {
			if s.sees(&events[i]) {
				visible++
			}
		}
		if visible == 0 {
			return
		}
		if visible != len(events) {
			filtered := make([]engine.Event, 0, visible)
			for i := range events {
				if s.sees(&events[i]) {
					filtered = append(filtered, events[i])
				}
			}
			batch = filtered
		}
	}

	select {
	case s.C <- batch:
	default:
		// The send would have blocked the engine. The Sub is finished: skipped by every future
		// publish, channel closed so the consumer finds out now rather than at its next read.
		s.dropped = true
		close(s.C)
	}
}

// sees decides one event's visibility to one Sub. Tenant first (structural, but rechecked here
// so a mixed batch can never leak), then market scope, then the private-event account match.
func (s *Sub) sees(ev *engine.Event) bool {
	if ev.Tenant != s.Tenant {
		return false
	}
	if ev.Market == "" {
		if !s.TenantStream {
			return false
		}
	} else if !s.AllMarkets && !s.follows(ev.Market) {
		return false
	}
	owner, vis := eventVisibility(ev.Body)
	switch vis {
	case visPublic:
		return true
	case visPrivate:
		return s.Account != "" && owner == s.Account
	default: // visInternal: operator surface, firehose only.
		return false
	}
}

func (s *Sub) follows(m engine.MarketID) bool {
	for _, mm := range s.Markets {
		if mm == m {
			return true
		}
	}
	return false
}

// Event visibility classes. Public events go to anyone subscribed to the stream they ride;
// private events additionally require the Sub's account to be the event's subject; internal
// events (key management, admission caps) reach only the firehose, because no feed channel
// carries them and a tenant-stream subscriber has no business seeing credential traffic.
const (
	visPublic = iota
	visPrivate
	visInternal
)

func eventVisibility(body engine.EventBody) (engine.AccountID, int) {
	switch b := body.(type) {
	case engine.Fill:
		return b.Account, visPrivate
	case engine.OrderAccepted:
		return b.Account, visPrivate
	case engine.OrderRejected:
		return b.Account, visPrivate
	case engine.OrderCancelled:
		return b.Account, visPrivate
	case engine.OrderExpired:
		return b.Account, visPrivate
	case engine.BalanceChanged:
		return b.Account, visPrivate
	case engine.AccountCreated:
		return b.Account, visPrivate
	case engine.APIKeyCreated, engine.APIKeyRevoked, engine.LimitsChanged,
		engine.WebhookCreated, engine.WebhookDeleted,
		engine.TenantMerged, engine.TenantEvicted:
		return "", visInternal
	default:
		// Market lifecycle, trades, book deltas, currency configuration: the public surface.
		return "", visPublic
	}
}

// add registers a Sub in every index its filter names. Engine goroutine only.
func (f *fanout) add(s *Sub) {
	f.total++
	if s.Firehose {
		f.firehose = append(f.firehose, s)
		return
	}
	if s.TenantStream {
		f.byTenant[s.Tenant] = append(f.byTenant[s.Tenant], s)
	}
	if s.AllMarkets {
		f.allMarkets[s.Tenant] = append(f.allMarkets[s.Tenant], s)
	}
	if len(s.Markets) > 0 {
		mkts := f.byMarket[s.Tenant]
		if mkts == nil {
			mkts = make(map[engine.MarketID][]*Sub)
			f.byMarket[s.Tenant] = mkts
		}
		for _, m := range s.Markets {
			mkts[m] = append(mkts[m], s)
		}
	}
}

// remove unregisters a Sub and closes its channel unless the drop already did. Engine goroutine
// only. Removing a Sub that was never added is a no-op with a closed channel, so Unsubscribe is
// idempotent.
func (f *fanout) remove(s *Sub) {
	removed := false
	if s.Firehose {
		f.firehose, removed = cut(f.firehose, s)
	} else {
		var r bool
		if s.TenantStream {
			f.byTenant[s.Tenant], r = cut(f.byTenant[s.Tenant], s)
			removed = removed || r
		}
		if s.AllMarkets {
			f.allMarkets[s.Tenant], r = cut(f.allMarkets[s.Tenant], s)
			removed = removed || r
		}
		if mkts := f.byMarket[s.Tenant]; mkts != nil {
			for _, m := range s.Markets {
				mkts[m], r = cut(mkts[m], s)
				removed = removed || r
			}
		}
	}
	if removed {
		f.total--
	}
	safeClose(s.C)
}

// closeAll closes every remaining subscriber channel and empties the table. Called when the
// engine connection ends, on its reader goroutine, so feed connections see end-of-stream
// instead of blocking forever on a stream that is gone; the next connection starts with an
// empty table.
func (f *fanout) closeAll() {
	defer func() {
		f.byMarket = make(map[engine.TenantID]map[engine.MarketID][]*Sub)
		f.allMarkets = make(map[engine.TenantID][]*Sub)
		f.byTenant = make(map[engine.TenantID][]*Sub)
		f.firehose = nil
		f.total = 0
	}()
	for _, s := range f.firehose {
		safeClose(s.C)
	}
	for _, subs := range f.byTenant {
		for _, s := range subs {
			safeClose(s.C)
		}
	}
	for _, subs := range f.allMarkets {
		for _, s := range subs {
			safeClose(s.C)
		}
	}
	for _, mkts := range f.byMarket {
		for _, subs := range mkts {
			for _, s := range subs {
				safeClose(s.C)
			}
		}
	}
}

// safeClose closes a channel exactly once. The fanout can reach one Sub through several indexes
// and remove/closeAll must not double-close; recover is cheaper and simpler than a per-Sub
// bookkeeping bit for a path this cold.
func safeClose(c chan []engine.Event) {
	defer func() { _ = recover() }()
	close(c)
}

func cut(subs []*Sub, s *Sub) ([]*Sub, bool) {
	for i, x := range subs {
		if x == s {
			return append(subs[:i], subs[i+1:]...), true
		}
	}
	return subs, false
}

// Subscribe registers s at a position on the engine's stream: it rides the boundary's ping, and
// the registration happens on the reader goroutine as that ping's response is processed, so
// every ack after it reaches s and none before it does. Nothing is anchored; SubscribeAnchored
// is the feed's version, with the snapshot taken at the same position.
func (g *Gateway) Subscribe(s *Sub) error {
	if s.C == nil {
		s.C = make(chan []engine.Event, defaultSubBuffer)
	}
	_, err := g.link.queryThen(context.Background(), boundary.QueryPing, nil, func(_ []byte, err error) {
		if err == nil {
			g.fan.add(s)
		}
	})
	return err
}

// SubscribeAnchored registers s and takes the feed's anchor (FeedAnchor: metadata, seq anchors
// and book snapshots for the subscription's markets) as ONE record on the engine's stream. That
// is the whole snapshot-anchoring design of M2 carried across the process boundary:
// registration and the snapshot are one position, so the first delta s receives after the
// snapshot is exactly snapshot.seq + 1. No server-side buffering, no client-side "buffer while
// the snapshot is in flight" dance, no gap and no overlap, by construction.
func (g *Gateway) SubscribeAnchored(s *Sub, req FeedAnchorReq) (FeedAnchorResp, error) {
	if s.C == nil {
		s.C = make(chan []engine.Event, defaultSubBuffer)
	}
	out, err := g.link.queryThen(context.Background(), boundary.QueryFeedAnchor, EncodeFeedAnchorReq(nil, req),
		func(_ []byte, err error) {
			if err == nil {
				g.fan.add(s)
			}
		})
	if err != nil {
		return FeedAnchorResp{}, err
	}
	return DecodeFeedAnchorResp(out)
}

// Unsubscribe removes s from the routing table and closes its channel, on the reader goroutine
// that owns the table, at the position of a ping. After it returns no further batches are
// delivered. Idempotent, and safe after a drop. When there is no stream to position the removal
// on (the connection that carried s has ended), nothing is done here on purpose: that
// connection's reader closed every subscriber as its last act, and closing s.C from this
// goroutine could race a publish still finishing on that reader.
func (g *Gateway) Unsubscribe(s *Sub) error {
	_, _ = g.link.queryThen(context.Background(), boundary.QueryPing, nil, func(_ []byte, err error) {
		if err == nil {
			g.fan.remove(s)
		}
	})
	return nil
}
