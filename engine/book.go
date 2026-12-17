package engine

import "sort"

// The order book: two sides, each an ordered list of price levels, each level a FIFO queue. That
// shape is the contract's promise made concrete, "best price wins; at equal price, whoever arrived
// first is filled first".
//
// Levels are a sorted slice rather than a tree. A binary market has at most 99 usable price levels
// (0.01 to 0.99 on a one cent tick), and at that size a contiguous slice beats a tree on cache
// locality by more than it loses on asymptotics. engine/book_bench_test.go measures both shapes so
// the choice can be revisited with a number rather than an opinion; see docs/DECISIONS.md.

// Book is one market's resting interest.
type Book struct {
	bids side
	asks side
}

// NewBook returns an empty book.
func NewBook() *Book {
	return &Book{
		bids: side{descending: true},
		asks: side{descending: false},
	}
}

// side is one half of the book. Bids sort descending (best is highest), asks ascending (best is
// lowest), so index 0 is always the top of that side.
type side struct {
	levels     []*level
	descending bool
	// count is how many orders are resting on this side. Maintained by add and remove, which are
	// the only two places an order joins or leaves, so it cannot drift without one of them being
	// wrong. Walking the levels to answer the same question is what Len used to do, and Len is
	// read on every order placement now that admission caps exist.
	count int
	// levelCount is how many price levels are live on this side: incremented in add when a new
	// level is created, decremented in remove when the last order at a level leaves it. Same
	// pattern as count, and for the same reason (KNOWN-ISSUES.md 12, T23): a cached number is
	// worth having and worth proving, so book_test.go's property test walks the levels slice and
	// checks it agrees. Purely a read-only observability signal: nothing in matching, holds, or
	// event emission consults it.
	levelCount int
	// dirty remembers which prices changed since the last delta was taken, so the feed can be
	// told about exactly those, in absolute sizes, as the contract requires.
	dirty map[Price]struct{}
}

type level struct {
	price Price
	size  Qty
	// orders is the FIFO queue at this price, oldest first.
	orders []*Order
}

// Add puts an order at the back of its price level, creating the level if needed.
func (b *Book) Add(o *Order) {
	b.sideFor(o.Side).add(o)
}

// Remove takes an order off the book. It reports whether the order was actually resting.
func (b *Book) Remove(o *Order) bool {
	return b.sideFor(o.Side).remove(o)
}

// Reduce records that an order at the top of a level traded some quantity, and drops it from the
// book once nothing is left.
func (b *Book) Reduce(o *Order, qty Qty) {
	s := b.sideFor(o.Side)
	s.markDirty(o.Price)
	if lvl, _, ok := s.find(o.Price); ok {
		lvl.size -= qty
	}
	if o.Remaining() == 0 {
		s.remove(o)
	}
}

// Best returns the top of one side, or nil when that side is empty.
func (b *Book) Best(sd Side) *Order {
	s := b.sideFor(sd)
	if len(s.levels) == 0 {
		return nil
	}
	lvl := s.levels[0]
	if len(lvl.orders) == 0 {
		return nil
	}
	return lvl.orders[0]
}

// BestPrice returns the top price of one side and whether there is one.
func (b *Book) BestPrice(sd Side) (Price, bool) {
	s := b.sideFor(sd)
	if len(s.levels) == 0 {
		return 0, false
	}
	return s.levels[0].price, true
}

// Depth returns up to n levels per side, best first, as the book endpoint and the feed snapshot
// need them. n of zero means every level.
func (b *Book) Depth(n int) (bids, asks []Level) {
	return b.bids.snapshot(n), b.asks.snapshot(n)
}

// Crossed reports whether the best bid is at or above the best ask. A book at rest is never
// crossed: if this is ever true after a command, matching stopped early and the M0 property test
// says so.
func (b *Book) Crossed() bool {
	bid, okBid := b.BestPrice(SideBuy)
	ask, okAsk := b.BestPrice(SideSell)
	return okBid && okAsk && bid >= ask
}

// Orders returns every resting order, best price first and FIFO within a price. Used by cancel
// sweeps (resolution, and later cancel_all) where the order of cancellation has to be
// deterministic.
func (b *Book) Orders() []*Order {
	out := make([]*Order, 0, b.Len())
	for _, s := range []*side{&b.bids, &b.asks} {
		for _, lvl := range s.levels {
			out = append(out, lvl.orders...)
		}
	}
	return out
}

// Len is the number of resting orders. Open orders are book memory, which is the resource per
// plan caps are enforced against, so it is read on every placement and is O(1).
// Levels reports how many price levels are live on both sides. Cost per command scales with
// levels, not orders (docs/KNOWN-ISSUES.md 12), so this is the number honest placement and the
// M5.3 circuit breaker want, and the metrics gauge samples it. Backed by levelCount, maintained
// by add and remove exactly like count backs Len, so this read is O(1) rather than a walk.
func (b *Book) Levels() int {
	return b.bids.levelCount + b.asks.levelCount
}

func (b *Book) Len() int { return b.bids.count + b.asks.count }

// walkLen recounts by walking every level, which is what Len must agree with. Used only by the
// invariant checker: a cached count is worth having and is worth proving.
func (b *Book) walkLen() int {
	n := 0
	for _, s := range []*side{&b.bids, &b.asks} {
		for _, lvl := range s.levels {
			n += len(lvl.orders)
		}
	}
	return n
}

// walkLevels recounts the live price levels by taking the length of each side's levels slice,
// which is what Levels (backed by levelCount) must agree with. Used only by tests: a cached
// count is worth having and worth proving, same reasoning as walkLen.
func (b *Book) walkLevels() int {
	return len(b.bids.levels) + len(b.asks.levels)
}

// TakeDelta returns the levels that changed since the last call, with their current absolute
// sizes, and clears the record. A level that is gone reports size zero, which is exactly what the
// contract tells clients to expect: "a delta of zero means gone", and every delta is an
// assignment rather than an increment.
func (b *Book) TakeDelta() (bids, asks []Level) {
	return b.bids.takeDelta(), b.asks.takeDelta()
}

// resetDirty forgets which levels have changed, without emitting anything. Rebuilding a book from
// a snapshot goes through Add for every resting order, which marks every level dirty; a restored
// cell has to start with nothing pending, or its first command would emit a delta describing a
// book that never changed. Found by the replay test.
func (b *Book) resetDirty() {
	b.bids.dirty = nil
	b.asks.dirty = nil
}

func (b *Book) sideFor(sd Side) *side {
	if sd == SideBuy {
		return &b.bids
	}
	return &b.asks
}

func (s *side) add(o *Order) {
	s.markDirty(o.Price)
	lvl, idx, ok := s.find(o.Price)
	if !ok {
		lvl = &level{price: o.Price}
		s.levels = append(s.levels, nil)
		copy(s.levels[idx+1:], s.levels[idx:])
		s.levels[idx] = lvl
		s.levelCount++
	}
	lvl.orders = append(lvl.orders, o)
	lvl.size += o.Remaining()
	s.count++
}

func (s *side) remove(o *Order) bool {
	lvl, idx, ok := s.find(o.Price)
	if !ok {
		return false
	}
	for i, resting := range lvl.orders {
		if resting != o {
			continue
		}
		s.markDirty(o.Price)
		lvl.orders = append(lvl.orders[:i], lvl.orders[i+1:]...)
		lvl.size -= o.Remaining()
		if len(lvl.orders) == 0 {
			s.levels = append(s.levels[:idx], s.levels[idx+1:]...)
			s.levelCount--
		}
		s.count--
		return true
	}
	return false
}

// find locates a price level, or the index where it would be inserted to keep the side sorted.
func (s *side) find(p Price) (*level, int, bool) {
	idx := sort.Search(len(s.levels), func(i int) bool {
		if s.descending {
			return s.levels[i].price <= p
		}
		return s.levels[i].price >= p
	})
	if idx < len(s.levels) && s.levels[idx].price == p {
		return s.levels[idx], idx, true
	}
	return nil, idx, false
}

func (s *side) markDirty(p Price) {
	if s.dirty == nil {
		s.dirty = make(map[Price]struct{})
	}
	s.dirty[p] = struct{}{}
}

func (s *side) snapshot(n int) []Level {
	if n <= 0 || n > len(s.levels) {
		n = len(s.levels)
	}
	out := make([]Level, 0, n)
	for _, lvl := range s.levels[:n] {
		out = append(out, Level{Price: lvl.price, Size: lvl.size})
	}
	return out
}

func (s *side) takeDelta() []Level {
	if len(s.dirty) == 0 {
		return nil
	}
	out := make([]Level, 0, len(s.dirty))
	for p := range s.dirty {
		size := Qty(0)
		if lvl, _, ok := s.find(p); ok {
			size = lvl.size
		}
		out = append(out, Level{Price: p, Size: size})
	}
	// Map iteration is random, so sort before emitting: the event stream is part of
	// deterministic state and two replays have to produce the same bytes.
	sort.Slice(out, func(i, j int) bool {
		if s.descending {
			return out[i].Price > out[j].Price
		}
		return out[i].Price < out[j].Price
	})
	// Cleared rather than dropped. Setting it to nil made markDirty allocate a fresh map on the
	// next command that touched the book, so every such command built a map and threw it away:
	// 13.5% of the engine's allocations, for nothing. The map is transient and never snapshotted,
	// so keeping the buckets cannot change state, a hash or an emitted byte. What it does keep is
	// the capacity of the largest delta this side has ever produced, which is bounded by the
	// levels one command can touch, except after a resolution sweep marks the whole book, and that
	// market is settled immediately afterwards.
	clear(s.dirty)
	return out
}
