package main

// Planning the two sided quote, before a single request goes out.
//
// The whole file is pure: no IO, no clock, no randomness, integer arithmetic only, in the shape
// of the math section of crossmm.go and tested the same way. What it decides is what the maker
// then places with one batch.
//
// # The rule this exists to obey
//
// The engine requires an ask ladder to be entirely covered or entirely short, never mixed ACROSS
// orders (engine/matching.go, reserve, with its own regression test
// TestShortCannotStrandAnotherOrdersReservedContracts). Reading that rule from the outside, which
// is all this binary is allowed to do:
//
//   - Flat (position 0). Every ask is a pure short. Each one reserves cash collateral and nothing
//     of the position, so a second, a third and a fifth are all admissible: the check only refuses
//     a short that would strand contracts ANOTHER resting order has reserved, and a flat account
//     has reserved none. A flat maker may lay the whole ladder.
//   - Long (position P >= 2 lots). The engine covers a sell with the position FIRST, so the first
//     ask is covered whether the maker meant it that way or not, and its cover becomes held. The
//     next ask can be covered too, as long as the CUMULATIVE quantity stays inside P. The moment
//     the cumulative quantity passes P the tail order carries a short part, the held cover of the
//     orders in front of it is nonzero, and the refusal fires. So a long maker may ladder, up to
//     its position.
//   - Long by exactly one lot. The first ask covers that lot and the rest of it is short, which is
//     legal WITHIN one order (covered quantity always delivers before short quantity). The second
//     ask then meets a nonzero held cover and is refused. One order, whatever the depth.
//
// That is why this file has three ask modes rather than a size calculation. It is also why the
// old maker collapsed: it started flat, laid five legal shorts, got one bid hit, and from the
// next requote its first ask was covered and its second was refused forever.
//
// # Why a haircut
//
// The position a plan is built on is a snapshot, seconds old by construction (see wallet.go). A
// fill landing between the read and the batch lowers the position, and a covered ladder sized to
// the position exactly would then overshoot it and have its tail refused, which is the same
// failure in a slower costume. So a covered ladder lays at most coveredHaircutPct of what the
// snapshot said.
//
// # Why a budget
//
// A bid reserves the premium it would pay plus headroom for the worst fee it could be charged; a
// pure short ask reserves (max_price - price) x qty of settlement currency; a covered ask
// reserves contracts and no cash at all. Those are the engine's own formulas, read off
// engine/matching.go, reserve. Costing the plan before placing it is what turns "the deepest
// level was refused" into "the plan was shorter, and here is why".

import "fmt"

// askMode is how the ask side of one ladder may legally be laid, given what the maker knows about
// its position in this market.
type askMode int

const (
	// askShort lays the full ladder of pure shorts. Legal at any depth while the position is at
	// or below zero, and priced against a cash budget.
	askShort askMode = iota
	// askCovered ladders cumulative quantities up to a haircut of the position, taking no
	// settlement cash at all.
	askCovered
	// askConsolidated is one order for the whole size: the fallback that is legal under every
	// position, and the only shape a one lot position admits.
	askConsolidated
)

func (a askMode) String() string {
	switch a {
	case askShort:
		return "short"
	case askCovered:
		return "covered"
	default:
		return "consolidated"
	}
}

// coveredHaircutPct is how much of a known position a covered ask ladder may lay. The rest is the
// margin for a fill that lands between the position snapshot and the batch that reads it: without
// it the tail of the ladder becomes a short the engine refuses, which is exactly the failure the
// mode exists to avoid. Pinned by TestTheCoveredLadderStaysInsideTheHaircut.
//
// Half, and the number was measured rather than chosen. The gap a fill can land in is one wallet
// refresh plus one requote, five seconds on the demo's settings, and the taker takes on the order
// of one and a half lots a second, so the drift is up to about seven lots. A quarter of the
// position covers that only from thirty lots up, and the maker's ordinary long is well under
// thirty; at half it is covered from fifteen, which is where a ladder starts being worth laying
// anyway. The end to end run is what said so: at a quarter it spent its whole life consolidated.
const coveredHaircutPct = 50

// defaultBudgetPct is the share of a bot account's AVAILABLE settlement balance that one market's
// ladder may hold before the plan is shrunk to fit. The bots share one maker account across every
// market of an environment, so this is per market and not per account: three markets at a quarter
// each commit three quarters of what is free, and each one reads a balance the previous ones have
// already reduced, so the last to plan is the one that gives way.
//
// Sized against the demo cell's own worst case, which is written out in full in
// deploy/sandbox/clobbersim.service: at five levels and five base lots the three markets together
// hold about 10,625 PLAY, the largest single one being GEMS-PLAY's bid side at about 7,457 with
// its fair near the ceiling. With the faucet holding 100,000 and refilling under half of it
// (faucetBand), the tightest moment a maker ever sees is about 39,000 available, and a quarter of
// that is 9,844: still above 7,457, so the demo's ladder is never shrunk by this and the budget
// does what it is for, which is to stop a genuinely dry account from spraying refusals.
const defaultBudgetPct = 25

// positionView is what the maker knows about its stake in one market. known is false for a stale
// or failed read, which is a different thing from a position of zero and must never be confused
// with it: zero means lay shorts, unknown means consolidate.
type positionView struct {
	lots  int64
	known bool
}

// ladderInput is everything a plan is decided from. No pointers to mutable state beyond the
// market's own grid, no clock, no randomness.
type ladderInput struct {
	mk       *marketMath
	centre   int64 // ticks above min_price, already clamped by centreFor
	half     int64 // half the quoted spread, in ticks
	levels   int   // levels a side asked for
	baseLots int64 // lots at the first level; level i carries unit x (i+1)
	pos      positionView
	budget   int64 // settlement minor units this plan may hold
}

type planLevel struct {
	ticks int64
	lots  int64
}

// ladderPlan is one requote, decided. cost is what the whole plan reserves in settlement minor
// units; reason is empty when the plan is the one that was asked for and says what shortened it
// otherwise, so a shallow book in the log explains itself instead of being counted by hand.
type ladderPlan struct {
	bids   []planLevel
	asks   []planLevel
	mode   askMode
	levels int
	unit   int64
	cost   int64
	reason string
}

// orders turns a plan into the batch that carries it, bids first: a ladder placed bid side first
// puts the side a visitor is most likely to hit up before the side that costs collateral.
func (p ladderPlan) orders(mk *marketMath) []orderReq {
	out := make([]orderReq, 0, len(p.bids)+len(p.asks))
	for _, l := range p.bids {
		out = append(out, orderReq{
			Market: mk.symbol, Side: "buy", Type: "limit",
			Price: mk.priceStr(l.ticks), Qty: mk.qtyStr(l.lots),
		})
	}
	for _, l := range p.asks {
		out = append(out, orderReq{
			Market: mk.symbol, Side: "sell", Type: "limit",
			Price: mk.priceStr(l.ticks), Qty: mk.qtyStr(l.lots),
		})
	}
	return out
}

// centreFor clamps the quote centre so a ladder of this depth fits inside the grid on both sides.
//
// The old clamp left room for the half spread alone, which is enough for the one level the maker
// used to lay past it and not for five: a centre near a wall put the deepest ask levels past
// ticksTotal-1, they were dropped silently, and the book read as one sided for a reason that had
// nothing to do with the position. A grid too narrow to hold the whole ladder falls back to the
// old bounds and lets the plan drop what does not fit, with the reason recorded.
func centreFor(want, half int64, levels int, ticksTotal int64) int64 {
	if levels < 1 {
		levels = 1
	}
	room := half + int64(levels) - 1
	lo, hi := 1+room, ticksTotal-1-room
	if lo > hi {
		lo, hi = 1, ticksTotal-1
	}
	if lo > hi {
		lo, hi = 1, 1
	}
	return clamp(want, lo, hi)
}

// askModeFor reads the legal shape of the ask side off the position.
func askModeFor(mk *marketMath, pos positionView) askMode {
	switch {
	case !pos.known:
		// A stale or failed read. One order is legal under every position there is, so this is
		// what the maker quotes rather than guessing and being refused.
		return askConsolidated
	case pos.lots <= 0:
		if !mk.allowsShort() {
			// A pair market is plain spot: you must hold what you sell, so there is no short
			// ladder to lay. One ask is attempted anyway, and its refusal is what tells the
			// faucet to stock the base currency.
			return askConsolidated
		}
		return askShort
	case pos.lots == 1:
		return askConsolidated
	default:
		return askCovered
	}
}

// coveredCap is the most a covered ask ladder may lay, cumulatively.
func coveredCap(lots int64) int64 {
	if lots <= 0 {
		return 0
	}
	return lots * coveredHaircutPct / 100
}

// planLadder decides the whole quote: the mode from the position, then the deepest ladder at the
// largest size that fits both the cash budget and, in covered mode, the haircut.
//
// It shrinks in the order that keeps a book looking like a book: scale the lots first, so the
// shape survives, and only then drop the deepest level. It never goes below two levels a side,
// which is the card's own done criterion and the landing hero's gate; if even two levels at one
// lot do not fit, it quotes them anyway and says so, because the refusals that follow are what
// ask the faucet for money, and a maker that quotes nothing asks for nothing.
func planLadder(in ladderInput) ladderPlan {
	mode := askModeFor(in.mk, in.pos)
	p, ok := planAs(in, mode)
	if ok || mode != askCovered {
		// Either it fit, or nothing fit and the mode is one whose floor is safe to quote anyway:
		// a short ladder and a single order are both legal whatever the budget says, and the
		// refusals an unaffordable one earns are what ask the faucet for money.
		return p
	}
	// Covered, and not even two levels of one lot fit inside the haircut: three lots of ladder
	// against a position that small is a tail the engine refuses. One order for the whole size is
	// legal under every position, so that is the answer, and it is the answer rather than a
	// shorter ladder because there is no shorter ladder: one level is not a ladder.
	q, qok := planAs(in, askConsolidated)
	if qok {
		q.reason = fmt.Sprintf("a %d lot position leaves %d lots after the %d%% haircut, too few to ladder: one ask for the whole size",
			in.pos.lots, coveredCap(in.pos.lots), coveredHaircutPct)
	}
	return q
}

// planAs is planLadder for one fixed mode: the deepest ladder at the largest size that fits, or
// the two level floor with a reason when nothing does. The bool says which of the two it returned.
func planAs(in ladderInput, mode askMode) (ladderPlan, bool) {
	floor := 2
	if in.levels < floor {
		floor = in.levels
	}
	if floor < 1 {
		floor = 1
	}
	for n := in.levels; n >= floor; n-- {
		unit, ok := fittingUnit(in, mode, n)
		if !ok {
			continue
		}
		p, _ := buildPlan(in, mode, n, unit)
		p.reason = shrinkReason(in, mode, n, unit)
		return p, true
	}
	p, _ := buildPlan(in, mode, floor, 1)
	p.reason = fmt.Sprintf("a budget of %s %s does not cover %d levels at one lot, quoting them anyway",
		formatDec(in.budget, in.mk.priceScale), in.mk.settlement, floor)
	return p, false
}

// fittingUnit is the largest first level size in [1, baseLots] whose ladder fits. Cost and
// quantity both rise with the unit, so the predicate is monotone and a binary search is exact.
func fittingUnit(in ladderInput, mode askMode, n int) (int64, bool) {
	if in.baseLots < 1 {
		return 0, false
	}
	lo, hi, best := int64(1), in.baseLots, int64(0)
	for lo <= hi {
		mid := lo + (hi-lo)/2
		if fits(in, mode, n, mid) {
			best, lo = mid, mid+1
		} else {
			hi = mid - 1
		}
	}
	return best, best > 0
}

// fits answers whether one candidate ladder is admissible: it can be costed at all (an overflow
// is a plan we decline to reason about), it stays inside the cash budget, and in covered mode its
// cumulative ask quantity stays inside the haircut.
func fits(in ladderInput, mode askMode, n int, unit int64) bool {
	p, ok := buildPlan(in, mode, n, unit)
	if !ok || p.cost > in.budget {
		return false
	}
	if mode != askCovered {
		return true
	}
	var laid int64
	for _, l := range p.asks {
		laid += l.lots
	}
	return laid <= coveredCap(in.pos.lots)
}

// buildPlan lays one candidate out and prices it. The bool is false when a level could not be
// costed at all, which only an overflowing grid produces and which fits() reads as "does not fit".
func buildPlan(in ladderInput, mode askMode, n int, unit int64) (ladderPlan, bool) {
	p := ladderPlan{mode: mode, levels: n, unit: unit}
	total := in.mk.ticksTotal()
	priced := true

	var whole int64
	for i := 0; i < n; i++ {
		lots := unit * int64(i+1)
		whole += lots
		t := in.centre - in.half - int64(i)
		if t < 1 {
			continue
		}
		p.bids = append(p.bids, planLevel{ticks: t, lots: lots})
		hold, err := in.mk.bidHold(t, lots)
		if err != nil {
			priced = false
			continue
		}
		p.cost += hold
	}

	if mode == askConsolidated {
		// One order for the whole ladder's size. Costed as if it were entirely short, which is
		// the worst case and the only honest one: the position that would cover part of it is
		// exactly what this mode does not know.
		if t := in.centre + in.half; t <= total-1 && whole > 0 {
			p.asks = append(p.asks, planLevel{ticks: t, lots: whole})
			if in.mk.allowsShort() {
				hold, err := in.mk.askHold(t, whole)
				if err != nil {
					priced = false
				} else {
					p.cost += hold
				}
			}
		}
		return p, priced
	}

	for i := 0; i < n; i++ {
		lots := unit * int64(i+1)
		t := in.centre + in.half + int64(i)
		if t > total-1 {
			continue
		}
		p.asks = append(p.asks, planLevel{ticks: t, lots: lots})
		if mode != askShort {
			continue // a covered ask reserves contracts, never settlement cash
		}
		hold, err := in.mk.askHold(t, lots)
		if err != nil {
			priced = false
			continue
		}
		p.cost += hold
	}
	return p, priced
}

// shrinkReason says why the plan is not the one that was asked for, naming the constraint that
// bound it rather than leaving an operator to compare row counts.
func shrinkReason(in ladderInput, mode askMode, n int, unit int64) string {
	if n == in.levels && unit == in.baseLots {
		return ""
	}
	asked, ok := buildPlan(in, mode, in.levels, in.baseLots)
	if ok && asked.cost > in.budget {
		return fmt.Sprintf("%d levels at %d lots would hold %s %s of a budget of %s, quoting %d at %d",
			in.levels, in.baseLots, formatDec(asked.cost, in.mk.priceScale), in.mk.settlement,
			formatDec(in.budget, in.mk.priceScale), n, unit)
	}
	if mode == askCovered {
		return fmt.Sprintf("a covered ladder may lay %d lots (%d%% of a %d lot position), which fits %d levels at %d, not %d at %d",
			coveredCap(in.pos.lots), coveredHaircutPct, in.pos.lots, n, unit, in.levels, in.baseLots)
	}
	return fmt.Sprintf("quoting %d levels at %d lots, not the %d at %d asked",
		n, unit, in.levels, in.baseLots)
}

// --- the cost model: the engine's own reservation formulas, read from the outside ---

// allowsShort mirrors engine.Market.AllowsShort: binary and scalar markets let an account sell
// what it does not hold, fully collateralised; a pair market is plain spot.
func (mk *marketMath) allowsShort() bool { return mk.kind != "pair" }

// premiumMinor mirrors engine.Market.Premium: what one whole unit of quantity costs at this
// price, in settlement minor units. A pair market pays the price itself; a binary or a scalar
// pays the distance above min_price, because min_price is the floor of the payout, not a discount.
func (mk *marketMath) premiumMinor(ticks int64) int64 {
	p := mk.min + ticks*mk.tick
	if mk.kind == "pair" {
		return p
	}
	return p - mk.min
}

// worstFeeBps mirrors engine's worstFeeBps: the worse of the two rates, and never negative, since
// a rebate needs no headroom.
func (mk *marketMath) worstFeeBps() int32 {
	worst := mk.makerFeeBps
	if mk.takerFeeBps > worst {
		worst = mk.takerFeeBps
	}
	if worst < 0 {
		return 0
	}
	return worst
}

// bidHold is what a bid of this many lots at this tick reserves: the premium plus headroom for
// the worst fee it could be charged. A buyer pays cash and receives contracts, so the fee has
// nothing else to come out of and the engine reserves it up front.
func (mk *marketMath) bidHold(ticks, lots int64) (int64, error) {
	notional, err := mk.notionalMinor(mk.premiumMinor(ticks), lots)
	if err != nil {
		return 0, err
	}
	fee, err := feeMinor(notional, mk.worstFeeBps())
	if err != nil {
		return 0, err
	}
	return notional + fee, nil
}

// askHold is what a PURE SHORT ask reserves: (max_price - price) x qty of settlement currency,
// which is the other end of the contract it is promising to deliver. A covered ask reserves
// contracts instead and costs no cash at all, which is why askCovered plans price out at zero.
func (mk *marketMath) askHold(ticks, lots int64) (int64, error) {
	return mk.notionalMinor(mk.max-(mk.min+ticks*mk.tick), lots)
}

// feeMinor mirrors engine.Fee for the non negative rates a hold reserves against: rounding half
// away from zero, which for a positive notional is the nearest of mulDiv.
func feeMinor(notional int64, bps int32) (int64, error) {
	if bps <= 0 || notional <= 0 {
		return 0, nil
	}
	return mulDiv(notional, int64(bps), 10000, roundNearest)
}
