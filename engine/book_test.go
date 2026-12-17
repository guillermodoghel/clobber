package engine

import (
	"math/rand"
	"testing"
)

func order(id OrderID, side Side, price Price, qty Qty) *Order {
	return &Order{ID: id, Side: side, Price: price, Qty: qty, Status: OrderStatusOpen}
}

func TestBookSortsBestFirst(t *testing.T) {
	b := NewBook()
	for _, p := range []Price{60, 62, 61} {
		b.Add(order(OrderID("bid"+string(rune(p))), SideBuy, p, 10))
		b.Add(order(OrderID("ask"+string(rune(p))), SideSell, p, 10))
	}

	// Bids descend from the best, asks ascend.
	bids, asks := b.Depth(0)
	wantBids := []Price{62, 61, 60}
	wantAsks := []Price{60, 61, 62}
	for i, lvl := range bids {
		if lvl.Price != wantBids[i] {
			t.Errorf("bid level %d = %d, want %d", i, lvl.Price, wantBids[i])
		}
	}
	for i, lvl := range asks {
		if lvl.Price != wantAsks[i] {
			t.Errorf("ask level %d = %d, want %d", i, lvl.Price, wantAsks[i])
		}
	}
	if p, _ := b.BestPrice(SideBuy); p != 62 {
		t.Errorf("best bid = %d, want 62", p)
	}
	if p, _ := b.BestPrice(SideSell); p != 60 {
		t.Errorf("best ask = %d, want 60", p)
	}
}

func TestBookIsFIFOWithinAPrice(t *testing.T) {
	b := NewBook()
	first, second, third := order("a", SideBuy, 61, 10), order("b", SideBuy, 61, 10), order("c", SideBuy, 61, 10)
	b.Add(first)
	b.Add(second)
	b.Add(third)

	if got := b.Best(SideBuy); got != first {
		t.Fatalf("best = %v, want the oldest order", got.ID)
	}
	// Filling the oldest completely takes it off, and the next oldest surfaces.
	first.Filled = 10
	b.Reduce(first, 10)
	if got := b.Best(SideBuy); got != second {
		t.Fatalf("best = %v, want the second order", got.ID)
	}
	// A level's size tracks what is actually resting.
	bids, _ := b.Depth(0)
	if len(bids) != 1 || bids[0].Size != 20 {
		t.Fatalf("level = %+v, want one level sized 20", bids)
	}
}

func TestBookRemove(t *testing.T) {
	b := NewBook()
	o := order("a", SideBuy, 61, 10)
	b.Add(o)
	b.Add(order("b", SideBuy, 60, 10))

	if !b.Remove(o) {
		t.Fatal("removing a resting order reported false")
	}
	if b.Remove(o) {
		t.Error("removing the same order twice reported true")
	}
	if p, _ := b.BestPrice(SideBuy); p != 60 {
		t.Errorf("best bid = %d, want 60: the emptied level should be gone", p)
	}
	if b.Len() != 1 {
		t.Errorf("len = %d, want 1", b.Len())
	}
}

func TestEmptyBook(t *testing.T) {
	b := NewBook()
	if b.Best(SideBuy) != nil || b.Best(SideSell) != nil {
		t.Error("an empty book has no best order")
	}
	if _, ok := b.BestPrice(SideBuy); ok {
		t.Error("an empty book has no best price")
	}
	if b.Crossed() {
		t.Error("an empty book cannot be crossed")
	}
	bids, asks := b.Depth(10)
	if len(bids) != 0 || len(asks) != 0 {
		t.Error("an empty book has no depth")
	}
}

func TestBookCrossed(t *testing.T) {
	b := NewBook()
	b.Add(order("bid", SideBuy, 61, 10))
	b.Add(order("ask", SideSell, 62, 10))
	if b.Crossed() {
		t.Error("61 bid against a 62 ask is not crossed")
	}
	b.Add(order("ask2", SideSell, 61, 10))
	if !b.Crossed() {
		t.Error("a 61 bid against a 61 ask is crossed")
	}
}

func TestDepthCap(t *testing.T) {
	b := NewBook()
	for p := Price(1); p <= 50; p++ {
		b.Add(order(OrderID(string(rune(p))), SideBuy, p, 10))
	}
	bids, _ := b.Depth(20)
	if len(bids) != 20 {
		t.Fatalf("depth = %d levels, want the cap of 20", len(bids))
	}
	if bids[0].Price != 50 {
		t.Errorf("first level = %d, want the best bid 50", bids[0].Price)
	}
}

// Deltas carry absolute sizes, and a level that is gone reports zero. The contract is explicit
// that clients treat every delta as an assignment, which is what stops a book from drifting.
func TestDeltasAreAbsoluteAndZeroMeansGone(t *testing.T) {
	b := NewBook()
	o := order("a", SideBuy, 61, 10)
	b.Add(o)
	bids, asks := b.TakeDelta()
	if len(bids) != 1 || bids[0].Price != 61 || bids[0].Size != 10 || len(asks) != 0 {
		t.Fatalf("delta = %+v / %+v, want one bid level of 10", bids, asks)
	}

	// Nothing changed since, so there is nothing to say.
	if bids, asks := b.TakeDelta(); bids != nil || asks != nil {
		t.Fatalf("delta after no change = %+v / %+v, want nothing", bids, asks)
	}

	b.Remove(o)
	bids, _ = b.TakeDelta()
	if len(bids) != 1 || bids[0].Size != 0 {
		t.Fatalf("delta = %+v, want the level reported at size 0", bids)
	}
}

// Two runs over the same book must emit the same delta in the same order: the event stream is
// part of deterministic state, and map iteration is not deterministic.
func TestDeltaOrderIsDeterministic(t *testing.T) {
	build := func() []Level {
		b := NewBook()
		for _, p := range []Price{55, 61, 58, 60, 57, 62, 56} {
			b.Add(order(OrderID(string(rune(p))), SideBuy, p, 10))
		}
		bids, _ := b.TakeDelta()
		return bids
	}
	first := build()
	for i := 0; i < 50; i++ {
		got := build()
		for j := range got {
			if got[j] != first[j] {
				t.Fatalf("run %d differs at level %d: %+v vs %+v", i, j, got, first)
			}
		}
	}
	// Best price first, as the feed sends it.
	if first[0].Price != 62 {
		t.Errorf("first delta level = %d, want the best bid 62", first[0].Price)
	}
}

// TestLevelsMatchesAWalk is the property test T23 asks for (docs/KNOWN-ISSUES.md 12): Levels is
// a cached counter, maintained incrementally by add and remove exactly like Len is, and a cached
// number is only worth having if something proves it agrees with a full recount. Random adds,
// cancels and reduces (a mixed price range so levels are created and destroyed repeatedly, not
// just grown) are checked against walkLevels, which counts by taking the length of each side's
// levels slice directly, after every single command.
func TestLevelsMatchesAWalk(t *testing.T) {
	b := NewBook()
	rng := rand.New(rand.NewSource(7))
	resting := make([]*Order, 0, 256)

	check := func(step int) {
		if got, want := b.Levels(), b.walkLevels(); got != want {
			t.Fatalf("step %d: Levels() = %d, walking the book finds %d", step, got, want)
		}
	}

	for i := 0; i < 5000; i++ {
		switch {
		case len(resting) == 0 || rng.Intn(3) != 0:
			// Add: a narrow price range (1..40) so levels collide and get reused, not just
			// grown, and a wide one (1..4000) so single-order levels dominate at other times.
			priceRange := Price(40)
			if rng.Intn(2) == 0 {
				priceRange = 4000
			}
			side := SideBuy
			if rng.Intn(2) == 0 {
				side = SideSell
			}
			o := order(OrderID(rune(i+1)), side, Price(rng.Intn(int(priceRange))+1), Qty(rng.Intn(20)+1))
			b.Add(o)
			resting = append(resting, o)
		case rng.Intn(2) == 0:
			// Remove a random resting order outright.
			idx := rng.Intn(len(resting))
			o := resting[idx]
			b.Remove(o)
			resting = append(resting[:idx], resting[idx+1:]...)
		default:
			// Reduce a random resting order, sometimes down to nothing, which drops it (and
			// possibly its level) the same way a fill does. Filled is advanced directly rather
			// than through fill: only the book's own bookkeeping is under test here.
			idx := rng.Intn(len(resting))
			o := resting[idx]
			qty := Qty(rng.Intn(int(o.Remaining())) + 1)
			o.Filled += qty
			b.Reduce(o, qty)
			if o.Remaining() == 0 {
				resting = append(resting[:idx], resting[idx+1:]...)
			}
		}
		check(i)
	}
}
