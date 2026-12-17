package main

// The planner's tests. All pure: no server, no clock, no goroutines, so the collateral arithmetic
// can be written out and compared against the engine's own formulas by hand.
//
// The market these use is the demo's binary one, RAIN-BA: a one cent tick over a zero to one
// range, a hundred ticks, PLAY at scale 2, one lot per contract, no fees. It is the market whose
// book the landing's hero was reading as three bids and one ask.

import (
	"strings"
	"testing"
)

func binaryGrid() *marketMath {
	return &marketMath{
		symbol: "RAIN-BA", kind: "binary", priceScale: 2, qtyScale: 0,
		tick: 1, lot: 1, min: 0, max: 100, settlement: "PLAY",
	}
}

func pairGrid() *marketMath {
	return &marketMath{
		symbol: "GEMS-PLAY", kind: "pair", priceScale: 2, qtyScale: 0, baseScale: 2,
		tick: 1, lot: 1, min: 1, max: 10000, settlement: "PLAY", base: "GEMS",
	}
}

func lotsOn(levels []planLevel) []int64 {
	out := make([]int64, 0, len(levels))
	for _, l := range levels {
		out = append(out, l.lots)
	}
	return out
}

func sumLots(levels []planLevel) int64 {
	var n int64
	for _, l := range levels {
		n += l.lots
	}
	return n
}

// A flat maker lays the whole ladder of pure shorts, and this is the arithmetic that says it can
// afford to. The engine reserves premium x qty on a bid and (max_price - price) x qty on a short
// sell (engine/matching.go, reserve); at a centre of 50 with a half spread of one tick, the two
// sides of a five deep ladder are mirror images, and they come to 69.50 PLAY together. That is the
// number the funding arithmetic in deploy/sandbox/clobbersim.service starts from.
func TestAFlatMakerLaysTheWholeShortLadder(t *testing.T) {
	mk := binaryGrid()
	plan := planLadder(ladderInput{
		mk: mk, centre: 50, half: 1, levels: 5, baseLots: 5,
		pos: positionView{lots: 0, known: true}, budget: budgetUnbounded,
	})

	if plan.mode != askShort {
		t.Fatalf("a flat maker planned a %s ask side, want short", plan.mode)
	}
	if plan.reason != "" {
		t.Errorf("the full ladder was reported as shortened: %s", plan.reason)
	}
	if len(plan.bids) != 5 || len(plan.asks) != 5 {
		t.Fatalf("laid %d bids and %d asks, want five a side", len(plan.bids), len(plan.asks))
	}

	// Bids walk down from one tick under the centre, asks up from one tick over it, both
	// growing by the base size per level.
	for i, want := range []int64{49, 48, 47, 46, 45} {
		if plan.bids[i].ticks != want {
			t.Errorf("bid %d is at tick %d, want %d", i, plan.bids[i].ticks, want)
		}
	}
	for i, want := range []int64{51, 52, 53, 54, 55} {
		if plan.asks[i].ticks != want {
			t.Errorf("ask %d is at tick %d, want %d", i, plan.asks[i].ticks, want)
		}
	}
	for _, side := range [][]planLevel{plan.bids, plan.asks} {
		for i, want := range []int64{5, 10, 15, 20, 25} {
			if side[i].lots != want {
				t.Errorf("level %d carries %d lots, want %d", i, side[i].lots, want)
			}
		}
	}

	// The collateral, written out. Bids hold the premium they would pay:
	//   0.49 x 5 = 2.45   0.48 x 10 = 4.80   0.47 x 15 = 7.05
	//   0.46 x 20 = 9.20  0.45 x 25 = 11.25          = 34.75 PLAY
	// Short asks hold the far side of the contract, (1.00 - price) x qty:
	//   0.49 x 5 = 2.45   0.48 x 10 = 4.80   0.47 x 15 = 7.05
	//   0.46 x 20 = 9.20  0.45 x 25 = 11.25          = 34.75 PLAY
	// 69.50 PLAY together, in minor units 6950. No fee headroom: this market charges none.
	const wantCost = 6950
	if plan.cost != wantCost {
		t.Errorf("the plan holds %d minor units, want %d (34.75 of bids plus 34.75 of short collateral)",
			plan.cost, wantCost)
	}

	// And the same numbers through the per level helpers, so a change to either side of the
	// arithmetic has to change this test too.
	var bidHolds, askHolds int64
	for _, l := range plan.bids {
		h, err := mk.bidHold(l.ticks, l.lots)
		if err != nil {
			t.Fatalf("bid hold: %v", err)
		}
		bidHolds += h
	}
	for _, l := range plan.asks {
		h, err := mk.askHold(l.ticks, l.lots)
		if err != nil {
			t.Fatalf("ask hold: %v", err)
		}
		askHolds += h
	}
	if bidHolds != 3475 || askHolds != 3475 {
		t.Errorf("bids hold %d and short asks hold %d, want 3475 each", bidHolds, askHolds)
	}
}

// The rule the whole file exists for: the engine refuses a short stacked behind a resting covered
// sell, so a maker holding contracts may ladder only up to what it holds. A covered plan never
// asks for more than the position, and every lot of it is therefore covered.
func TestACoveredLadderNeverMixesCoveredAndShort(t *testing.T) {
	mk := binaryGrid()
	for _, position := range []int64{2, 3, 4, 6, 7, 40, 400} {
		plan := planLadder(ladderInput{
			mk: mk, centre: 50, half: 1, levels: 5, baseLots: 5,
			pos: positionView{lots: position, known: true}, budget: budgetUnbounded,
		})
		// Two shapes are legal against a long position and there is no third. A LADDER, whose
		// cumulative quantity stays inside the position so every lot of it is covered; or ONE
		// order, which may mix freely because within one order the covered quantity always
		// delivers first. Anything else strands a resting order's cover and is refused.
		switch plan.mode {
		case askCovered:
			if laid := sumLots(plan.asks); laid > position {
				t.Errorf("a %d lot position laid %d lots of asks: the tail would be a short the engine refuses",
					position, laid)
			}
			if len(plan.asks) < 2 {
				t.Errorf("a %d lot position laid %d ask levels as a ladder, want at least two",
					position, len(plan.asks))
			}
		case askConsolidated:
			if len(plan.asks) != 1 {
				t.Errorf("a %d lot position consolidated into %d orders, want one",
					position, len(plan.asks))
			}
		default:
			t.Errorf("a %d lot position planned a %s ask side, want covered or consolidated",
				position, plan.mode)
		}
	}

	// Six lots is the smallest position that can carry a ladder inside its haircut: three lots
	// of room, laid as one and two.
	small := planLadder(ladderInput{
		mk: mk, centre: 50, half: 1, levels: 5, baseLots: 5,
		pos: positionView{lots: 6, known: true}, budget: budgetUnbounded,
	})
	if small.mode != askCovered || len(small.asks) != 2 || sumLots(small.asks) != 3 {
		t.Errorf("a six lot position laid %v as %s, want a two level covered ladder of 1 and 2",
			lotsOn(small.asks), small.mode)
	}
	// Five lots cannot: two lots of room will not carry a two level ladder, so it consolidates.
	tiny := planLadder(ladderInput{
		mk: mk, centre: 50, half: 1, levels: 5, baseLots: 5,
		pos: positionView{lots: 5, known: true}, budget: budgetUnbounded,
	})
	if tiny.mode != askConsolidated || len(tiny.asks) != 1 {
		t.Errorf("a five lot position laid %v as %s, want one consolidated ask",
			lotsOn(tiny.asks), tiny.mode)
	}
	if !strings.Contains(tiny.reason, "too few to ladder") {
		t.Errorf("a position too small to ladder did not say so: %q", tiny.reason)
	}
}

// The haircut, pinned. A covered ladder lays at most coveredHaircutPct of the snapshot, so a fill
// landing between the position read and the batch cannot push the tail into a short.
func TestTheCoveredLadderStaysInsideTheHaircut(t *testing.T) {
	if coveredHaircutPct >= 100 || coveredHaircutPct <= 0 {
		t.Fatalf("the haircut is %d%%: a covered ladder must lay strictly less than the position",
			coveredHaircutPct)
	}
	plan := planLadder(ladderInput{
		mk: binaryGrid(), centre: 50, half: 1, levels: 5, baseLots: 5,
		pos: positionView{lots: 40, known: true}, budget: budgetUnbounded,
	})
	// 40 lots, haircut to 20, and the deepest ladder whose 1:2:3:4:5 shape sums inside 20 is
	// five levels at one lot: 1 + 2 + 3 + 4 + 5 = 15, since two lots a level would be 30.
	if got := lotsOn(plan.asks); len(got) != 5 || sumLots(plan.asks) != 15 {
		t.Fatalf("the covered ladder is %v, want five levels summing inside the 20 lot haircut", got)
	}
	if got := coveredCap(40); got != 20 {
		t.Errorf("the cap on a 40 lot position is %d, want 20", got)
	}
	// The margin the haircut buys, stated: a fill landing between the snapshot and the batch has
	// this much room before the tail of the ladder becomes a short.
	if margin := 40 - sumLots(plan.asks); margin < 20 {
		t.Errorf("a 40 lot position laid its ladder with %d lots of margin, want at least 20", margin)
	}
	if plan.reason == "" || !strings.Contains(plan.reason, "covered") {
		t.Errorf("a haircut ladder did not say why it is shorter than asked: %q", plan.reason)
	}
}

// One lot is the shape that admits exactly one order: the first ask covers the lot and shorts the
// rest, which is legal WITHIN one order, and a second ask then meets a nonzero held cover and is
// refused. Same answer for a position nobody could read.
func TestOneLotAndAnUnknownPositionBothConsolidate(t *testing.T) {
	mk := binaryGrid()
	for _, tc := range []struct {
		name string
		pos  positionView
	}{
		{"one lot", positionView{lots: 1, known: true}},
		{"unknown", positionView{}},
	} {
		plan := planLadder(ladderInput{
			mk: mk, centre: 50, half: 1, levels: 5, baseLots: 5,
			pos: tc.pos, budget: budgetUnbounded,
		})
		if plan.mode != askConsolidated {
			t.Errorf("%s planned a %s ask side, want consolidated", tc.name, plan.mode)
		}
		if len(plan.asks) != 1 {
			t.Fatalf("%s laid %d asks, want one order for the whole size", tc.name, len(plan.asks))
		}
		if plan.asks[0].lots != 75 {
			t.Errorf("%s consolidated to %d lots, want the ladder's whole 75", tc.name, plan.asks[0].lots)
		}
		// The bids are untouched: an ask side that has to consolidate is not a reason to stop
		// showing depth on the side that can.
		if len(plan.bids) != 5 {
			t.Errorf("%s laid %d bids, want the full ladder", tc.name, len(plan.bids))
		}
	}
}

// A pair market is plain spot: you must hold what you sell, so it never lays a short ladder, and
// its covered asks cost no settlement cash at all.
func TestAPairMarketNeverPlansAShortLadder(t *testing.T) {
	mk := pairGrid()
	flat := planLadder(ladderInput{
		mk: mk, centre: 5000, half: 25, levels: 5, baseLots: 5,
		pos: positionView{lots: 0, known: true}, budget: budgetUnbounded,
	})
	if flat.mode == askShort {
		t.Error("a pair market planned a short ladder, which the engine refuses outright")
	}
	stocked := planLadder(ladderInput{
		mk: mk, centre: 5000, half: 25, levels: 5, baseLots: 5,
		pos: positionView{lots: 100000, known: true}, budget: budgetUnbounded,
	})
	if stocked.mode != askCovered || len(stocked.asks) != 5 {
		t.Fatalf("a stocked pair maker planned %s with %d asks, want a five level covered ladder",
			stocked.mode, len(stocked.asks))
	}
	// A large stock must not make a large ladder: the haircut is a ceiling, never a target.
	if got := lotsOn(stocked.asks); sumLots(stocked.asks) != 75 {
		t.Errorf("a maker holding 100,000 lots laid %v: the ladder is sized by baseLots, not by the stock", got)
	}
	// Covered asks reserve contracts, not cash, so only the bid side is priced.
	var bids int64
	for _, l := range stocked.bids {
		h, err := mk.bidHold(l.ticks, l.lots)
		if err != nil {
			t.Fatalf("bid hold: %v", err)
		}
		bids += h
	}
	if stocked.cost != bids {
		t.Errorf("a covered plan costs %d, want the %d of its bids alone", stocked.cost, bids)
	}
}

// The budget shrinks the plan, in the order that keeps a book looking like a book: the lots scale
// first, then the deepest level goes. It never goes below two levels a side, which is the landing
// hero's own gate.
func TestThePlanShrinksToFitTheBudgetAndNeverBelowTwoLevels(t *testing.T) {
	mk := binaryGrid()
	full := planLadder(ladderInput{
		mk: mk, centre: 50, half: 1, levels: 5, baseLots: 5,
		pos: positionView{known: true}, budget: budgetUnbounded,
	})
	if full.cost != 6950 {
		t.Fatalf("the unshrunk plan holds %d, want 6950", full.cost)
	}

	// Half the money: the lots scale down before any level is dropped.
	scaled := planLadder(ladderInput{
		mk: mk, centre: 50, half: 1, levels: 5, baseLots: 5,
		pos: positionView{known: true}, budget: 3500,
	})
	if len(scaled.bids) != 5 || len(scaled.asks) != 5 {
		t.Errorf("a budget of 3500 dropped levels before scaling: %d bids, %d asks",
			len(scaled.bids), len(scaled.asks))
	}
	if scaled.cost > 3500 {
		t.Errorf("the scaled plan holds %d, over its budget of 3500", scaled.cost)
	}
	if scaled.unit >= 5 {
		t.Errorf("the scaled plan kept a unit of %d, so it did not scale at all", scaled.unit)
	}

	// Little enough that even one lot a level does not fit five: levels go, two at a time never.
	tight := planLadder(ladderInput{
		mk: mk, centre: 50, half: 1, levels: 5, baseLots: 5,
		pos: positionView{known: true}, budget: 300,
	})
	if len(tight.bids) != 2 || len(tight.asks) != 2 {
		t.Errorf("a budget of 300 planned %d bids and %d asks, want the two level floor",
			len(tight.bids), len(tight.asks))
	}
	if tight.cost > 300 {
		t.Errorf("the tight plan holds %d, over its budget of 300", tight.cost)
	}
	if tight.reason == "" {
		t.Error("a shrunk plan has to say why it is shorter than asked")
	}

	// And a budget that covers nothing at all still quotes the floor, because the refusals it
	// earns are what ask the faucet for money. A maker that quotes nothing asks for nothing.
	broke := planLadder(ladderInput{
		mk: mk, centre: 50, half: 1, levels: 5, baseLots: 5,
		pos: positionView{known: true}, budget: 1,
	})
	if len(broke.bids) != 2 || len(broke.asks) != 2 {
		t.Errorf("an empty budget planned %d bids and %d asks, want the two level floor anyway",
			len(broke.bids), len(broke.asks))
	}
	if !strings.Contains(broke.reason, "does not cover") {
		t.Errorf("an unaffordable floor did not say so: %q", broke.reason)
	}
}

// The clamp that CLO-194 widened: the old one left room for the half spread alone, which is enough
// for one level and not for five, so a centre near a wall silently lost ask levels and the book
// read as one sided for a reason that had nothing to do with the position.
func TestTheLadderStaysInsideTheGridAtBothWalls(t *testing.T) {
	mk := binaryGrid()
	total := mk.ticksTotal()
	for _, want := range []int64{-500, 0, 1, 2, 50, 98, 99, 100, 5000} {
		centre := centreFor(want, 1, 5, total)
		plan := planLadder(ladderInput{
			mk: mk, centre: centre, half: 1, levels: 5, baseLots: 5,
			pos: positionView{known: true}, budget: budgetUnbounded,
		})
		if len(plan.bids) != 5 || len(plan.asks) != 5 {
			t.Errorf("a fair of %d clamped to %d laid %d bids and %d asks, want five a side",
				want, centre, len(plan.bids), len(plan.asks))
		}
		for _, l := range append(append([]planLevel{}, plan.bids...), plan.asks...) {
			if l.ticks < 1 || l.ticks > total-1 {
				t.Errorf("a fair of %d put a level at tick %d, outside [1, %d]", want, l.ticks, total-1)
			}
		}
	}

	// A grid too narrow to hold the whole ladder falls back rather than refusing to quote: what
	// fits is laid, and nothing lands off the grid.
	narrow := &marketMath{symbol: "TINY", kind: "binary", priceScale: 2, qtyScale: 0,
		tick: 1, lot: 1, min: 0, max: 6, settlement: "PLAY"}
	for _, want := range []int64{-10, 0, 3, 6, 60} {
		centre := centreFor(want, 2, 5, narrow.ticksTotal())
		plan := planLadder(ladderInput{
			mk: narrow, centre: centre, half: 2, levels: 5, baseLots: 5,
			pos: positionView{known: true}, budget: budgetUnbounded,
		})
		for _, l := range append(append([]planLevel{}, plan.bids...), plan.asks...) {
			if l.ticks < 1 || l.ticks > narrow.ticksTotal()-1 {
				t.Errorf("a narrow grid put a level at tick %d, outside [1, %d]",
					l.ticks, narrow.ticksTotal()-1)
			}
		}
	}
}

// The mode table, on its own, because it is the piece that is read off the engine's rule and every
// other decision hangs from it.
func TestTheAskModeIsReadOffThePosition(t *testing.T) {
	binary, pair := binaryGrid(), pairGrid()
	for _, tc := range []struct {
		name string
		mk   *marketMath
		pos  positionView
		want askMode
	}{
		{"flat", binary, positionView{lots: 0, known: true}, askShort},
		{"short", binary, positionView{lots: -12, known: true}, askShort},
		{"one lot", binary, positionView{lots: 1, known: true}, askConsolidated},
		{"two lots", binary, positionView{lots: 2, known: true}, askCovered},
		{"six lots", binary, positionView{lots: 6, known: true}, askCovered},
		{"unknown", binary, positionView{}, askConsolidated},
		{"pair, flat", pair, positionView{lots: 0, known: true}, askConsolidated},
		{"pair, stocked", pair, positionView{lots: 500, known: true}, askCovered},
	} {
		if got := askModeFor(tc.mk, tc.pos); got != tc.want {
			t.Errorf("%s: mode %s, want %s", tc.name, got, tc.want)
		}
	}
}

// The bid's fee headroom is the engine's, not an approximation of it: a buyer pays cash and
// receives contracts, so the worst fee it could be charged is reserved up front.
func TestABidReservesHeadroomForTheWorstFee(t *testing.T) {
	mk := binaryGrid()
	mk.makerFeeBps, mk.takerFeeBps = -5, 20 // a rebate one side, 20 bps the other

	if got := mk.worstFeeBps(); got != 20 {
		t.Fatalf("the worst fee is %d bps, want 20", got)
	}
	// 0.50 x 100 lots = 50.00 PLAY, 5000 minor; 20 bps of that is 10 minor, rounded half away
	// from zero exactly as engine.Fee does.
	hold, err := mk.bidHold(50, 100)
	if err != nil {
		t.Fatalf("bid hold: %v", err)
	}
	if hold != 5010 {
		t.Errorf("a 50.00 bid holds %d, want 5010 (5000 plus 10 of headroom)", hold)
	}

	// A rebate on both sides needs no headroom at all.
	mk.takerFeeBps = -5
	hold, err = mk.bidHold(50, 100)
	if err != nil {
		t.Fatalf("bid hold: %v", err)
	}
	if hold != 5000 {
		t.Errorf("a rebate market reserved %d of headroom", hold-5000)
	}
}

// A scalar market's premium is measured from min_price, not from zero, which is where the demo's
// TEMP-BA differs from its RAIN-BA and where an approximation would have overcharged the plan.
func TestAScalarPremiumIsMeasuredFromTheFloor(t *testing.T) {
	sc := &marketMath{symbol: "TEMP-BA", kind: "scalar", priceScale: 2, qtyScale: 0,
		tick: 50, lot: 1, min: 1000, max: 2000, settlement: "PLAY"}
	// Tick 3 is 10.00 + 1.50 = 11.50, and the premium above the floor is 1.50.
	if got := sc.premiumMinor(3); got != 150 {
		t.Errorf("the premium at tick 3 is %d, want 150", got)
	}
	// The same tick on a pair market is the price itself: a pair pays what it says.
	pr := pairGrid()
	if got := pr.premiumMinor(3); got != 4 {
		t.Errorf("a pair's premium at tick 3 is %d, want the price 0.04", got)
	}
}
