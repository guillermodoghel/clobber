package engine

import (
	"fmt"
	"math/rand"
	"testing"
)

// CLAUDE.md asks for the price level structure to be chosen with a number rather than an opinion:
// sorted slice or btree. These benchmarks measure the sorted slice at the three shapes that
// matter, so the comparison can be made against real figures when a tree is written.
//
//	10 levels    a binary market in practice: everything sits within a few ticks of the touch
//	100 levels   a binary market at its theoretical maximum, 0.01 to 0.99 on a one cent tick
//	1000 levels  a pair market, where prices are unbounded and depth spreads out
//
// The results land in docs/DECISIONS.md. What matters is the mix: adds and cancels dominate real
// order flow (cancels outnumber trades by a wide margin on any venue), so an add plus a cancel at
// a random price is the honest workload, not a best case sweep.

func benchBook(b *testing.B, levels int) {
	book := NewBook()
	rng := rand.New(rand.NewSource(1))
	orders := make([]*Order, 0, levels)
	for i := 0; i < levels; i++ {
		o := order(OrderID(rune(i)), SideBuy, Price(i+1), 10)
		book.Add(o)
		orders = append(orders, o)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		idx := rng.Intn(levels)
		o := orders[idx]
		book.Remove(o)
		book.Add(o)
	}
}

func BenchmarkBookAddCancel10(b *testing.B)   { benchBook(b, 10) }
func BenchmarkBookAddCancel100(b *testing.B)  { benchBook(b, 100) }
func BenchmarkBookAddCancel1000(b *testing.B) { benchBook(b, 1000) }

// The three benchmarks above vary two things at once, which is why the claim they were quoted for
// ("flat from ten resting orders to a hundred thousand") reads as broader than what was measured.
// They put exactly one order on each level, so going from 10 to 1000 raises the order count and the
// LEVEL count together, and the two are not the same cost at all:
//
//   - the queue at a level is a slice, so an order joins at the back in constant time and is found
//     for cancellation by walking the queue, which is linear in the orders at that price;
//   - the levels themselves are a sorted slice, so creating or destroying a level shifts the array,
//     which is linear in the number of levels.
//
// A cancel that empties its level pays both, and that is what benchBook does on every iteration.
// The next two benchmarks separate the variables: one holds the level count fixed and grows the
// queues, the other holds the queue depth at one and grows the level count.
//
// This matters unevenly across market kinds, which is the reason to write it down. A binary market
// has at most 99 usable levels and the level term can never grow. A pair market has unbounded
// prices, so the level term is the one that gets away.

// BenchmarkBookLevels grows the number of price levels with one order on each, so every iteration
// destroys and recreates a level. This is the pure level term.
func BenchmarkBookLevels(b *testing.B) {
	for _, levels := range []int{10, 100, 1_000, 10_000, 100_000} {
		b.Run(fmt.Sprintf("levels=%d", levels), func(b *testing.B) {
			benchBookShape(b, levels, 1)
		})
	}
}

// BenchmarkBookQueue holds the book at ten levels and grows the queue at each one, so a level is
// never created or destroyed and the only thing growing is the FIFO walk inside remove. This is
// the pure queue term, and it is the one a busy touch actually produces.
func BenchmarkBookQueue(b *testing.B) {
	for _, perLevel := range []int{1, 10, 100, 1_000, 10_000} {
		b.Run(fmt.Sprintf("orders_per_level=%d", perLevel), func(b *testing.B) {
			benchBookShape(b, 10, perLevel)
		})
	}
}

// benchBookShape builds a book of levels x perLevel orders and then removes and re-adds one order
// at random, which is the add plus cancel pair that dominates real flow. The order chosen is random
// across the whole book, so the queue walk cost is averaged over its position rather than measured
// at its best case.
func benchBookShape(b *testing.B, levels, perLevel int) {
	book := NewBook()
	rng := rand.New(rand.NewSource(1))
	orders := make([]*Order, 0, levels*perLevel)
	for i := 0; i < levels; i++ {
		for j := 0; j < perLevel; j++ {
			o := order(OrderID(fmt.Sprintf("o%d_%d", i, j)), SideBuy, Price(i+1), 10)
			book.Add(o)
			orders = append(orders, o)
		}
	}
	if got := book.Len(); got != levels*perLevel {
		b.Fatalf("book holds %d orders, want %d", got, levels*perLevel)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		o := orders[rng.Intn(len(orders))]
		book.Remove(o)
		book.Add(o)
	}
}

// BenchmarkBookBestPrice measures the read the matching loop makes on every single iteration.
// With a sorted slice it is an index into position zero, which is the reason the slice is hard to
// beat at these sizes.
func BenchmarkBookBestPrice(b *testing.B) {
	book := NewBook()
	for i := 0; i < 100; i++ {
		book.Add(order(OrderID(rune(i)), SideBuy, Price(i+1), 10))
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, ok := book.BestPrice(SideBuy); !ok {
			b.Fatal("empty book")
		}
	}
}
